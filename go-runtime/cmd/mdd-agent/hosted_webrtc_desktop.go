package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/webrtc/v4"
)

const (
	defaultWebRTCPreflightTimeout    = 12 * time.Second
	defaultWebRTCLivenessReportEvery = 2 * time.Second
	hostedAudioModePipe              = 1
	hostedAudioModeWebRTC            = 2
)

// --- Switchable Headless Audio Endpoint (Zero WASAPI, Zero-Redial WebRTC <-> PCM Pipe) ---

// hostedSwitchableAudioEndpoint implements telephony.AudioEndpoint (8 kHz mono
// S16LE 320B 20 ms) for the interactive hosting Agent's headlessAudioPump. It
// keeps the exact same VoWiFi carrier helper call alive while switching
// transport legs between DTLS-SRTP G.711 WebRTC and Session-0's binary PCM
// pipe (zero WASAPI opens, zero carrier redial on fallback_wss!).
type hostedSwitchableAudioEndpoint struct {
	mode       atomic.Int32 // hostedAudioModePipe or hostedAudioModeWebRTC
	epoch      atomic.Uint64
	toHelper   *boundedPCMQueue // remote caller voice -> helper ReadUplinkFrame
	fromHelper *boundedPCMQueue // helper carrier voice -> active transport

	mu         sync.Mutex
	pipeEp     *hostedPCMPipeEndpoint
	pipeCancel context.CancelFunc
	pipeWG     sync.WaitGroup
	onPipeRx   func(now time.Time)
	ctx        context.Context
	cancel     context.CancelFunc
	closed     bool
	closeOnce  sync.Once
}

func newHostedSwitchableAudioEndpoint(pipeEp *hostedPCMPipeEndpoint, initialMode int32, onPipeRx func(now time.Time)) *hostedSwitchableAudioEndpoint {
	if initialMode != hostedAudioModePipe && initialMode != hostedAudioModeWebRTC {
		initialMode = hostedAudioModePipe
	}
	ctx, cancel := context.WithCancel(context.Background())
	ep := &hostedSwitchableAudioEndpoint{
		toHelper:   newBoundedPCMQueue(hostedPCMQueueFrames, 1),
		fromHelper: newBoundedPCMQueue(hostedPCMQueueFrames, 1),
		pipeEp:     pipeEp,
		onPipeRx:   onPipeRx,
		ctx:        ctx,
		cancel:     cancel,
	}
	ep.epoch.Store(1)
	ep.mode.Store(initialMode)
	if initialMode == hostedAudioModePipe && pipeEp != nil {
		ep.startPipePumpsLocked(pipeEp)
	}
	return ep
}

func (s *hostedSwitchableAudioEndpoint) Format() telephony.AudioFormat {
	return telephony.PCM8kMono20ms()
}

func (s *hostedSwitchableAudioEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	if s == nil {
		return nil, errPCMPipeClosed
	}
	frame, _, err := s.toHelper.Dequeue(ctx)
	return frame, err
}

func (s *hostedSwitchableAudioEndpoint) WriteDownlinkFrame(pcm []byte) error {
	if s == nil || len(pcm) != telephony.FrameBytes8kHz {
		return telephony.ErrInvalidPCMFrame
	}
	if ok, _ := s.fromHelper.Enqueue(s.epoch.Load(), pcm); !ok {
		return errPCMPipeClosed
	}
	return nil
}

func (s *hostedSwitchableAudioEndpoint) Mode() int32 {
	if s == nil {
		return 0
	}
	return s.mode.Load()
}

// AttachPipeEndpoint binds or replaces the Session-0 binary PCM pipe endpoint
// without disrupting an already-active WebRTC leg.
func (s *hostedSwitchableAudioEndpoint) AttachPipeEndpoint(pipeEp *hostedPCMPipeEndpoint) {
	if s == nil || pipeEp == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = pipeEp.Close()
		return
	}
	old := s.pipeEp
	s.pipeEp = pipeEp
	if s.mode.Load() == hostedAudioModePipe {
		s.stopPipePumpsLocked()
		s.startPipePumpsLocked(pipeEp)
	}
	s.mu.Unlock()
	if old != nil && old != pipeEp {
		_ = old.Close()
	}
}

// UseWebRTC transitions helper audio cleanly to DTLS-SRTP G.711 WebRTC,
// flushing buffered frames across the epoch boundary so zero stale canary/pipe
// PCM frames leak into the live call.
func (s *hostedSwitchableAudioEndpoint) UseWebRTC() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.stopPipePumpsLocked()
	nextEpoch := s.epoch.Add(1)
	s.toHelper.ResetEpoch(nextEpoch)
	s.fromHelper.ResetEpoch(nextEpoch)
	s.mode.Store(hostedAudioModeWebRTC)
	s.mu.Unlock()
}

// SwitchToPipe executes zero-redial fallback_wss on the hosting Agent: flushes
// queues cleanly and switches helper PCM to Session-0's binary PCM pipe while
// keeping the exact same carrier VoWiFi helper call uninterrupted.
func (s *hostedSwitchableAudioEndpoint) SwitchToPipe() error {
	if s == nil {
		return errPCMPipeClosed
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errPCMPipeClosed
	}
	pipeEp := s.pipeEp
	if pipeEp == nil {
		s.mu.Unlock()
		return errors.New("no binary PCM pipe prepared for fallback_wss")
	}
	s.stopPipePumpsLocked()
	nextEpoch := s.epoch.Add(1)
	s.toHelper.ResetEpoch(nextEpoch)
	s.fromHelper.ResetEpoch(nextEpoch)
	pipeEp.EndCanaryAndFlush(nextEpoch)
	if s.onPipeRx != nil {
		cb := s.onPipeRx
		pipeEp.SetOnLiveUplink(func() { cb(time.Now().UTC()) })
	}
	s.mode.Store(hostedAudioModePipe)
	s.startPipePumpsLocked(pipeEp)
	s.mu.Unlock()
	return nil
}

func (s *hostedSwitchableAudioEndpoint) startPipePumpsLocked(pipeEp *hostedPCMPipeEndpoint) {
	if pipeEp == nil || s.closed {
		return
	}
	pCtx, cancel := context.WithCancel(s.ctx)
	s.pipeCancel = cancel
	if s.onPipeRx != nil {
		cb := s.onPipeRx
		pipeEp.SetOnLiveUplink(func() { cb(time.Now().UTC()) })
	}
	s.pipeWG.Add(2)
	// Pipe -> Helper uplink
	go func() {
		defer s.pipeWG.Done()
		for {
			frame, err := pipeEp.ReadUplinkFrame(pCtx)
			if err != nil {
				return
			}
			if s.mode.Load() != hostedAudioModePipe {
				continue
			}
			s.toHelper.Enqueue(s.epoch.Load(), frame)
		}
	}()
	// Helper downlink -> Pipe
	go func() {
		defer s.pipeWG.Done()
		for {
			frame, _, err := s.fromHelper.Dequeue(pCtx)
			if err != nil {
				return
			}
			if s.mode.Load() != hostedAudioModePipe {
				continue
			}
			if err := pipeEp.WriteDownlinkFrame(frame); err != nil {
				return
			}
		}
	}()
}

func (s *hostedSwitchableAudioEndpoint) stopPipePumpsLocked() {
	if s.pipeCancel != nil {
		s.pipeCancel()
		s.pipeCancel = nil
	}
	// Release lock briefly while waiting for pipe pump goroutines to exit.
	s.mu.Unlock()
	s.pipeWG.Wait()
	s.mu.Lock()
}

// WebRTCBridge returns a lightweight telephony.AudioEndpoint view backed by
// this switchable endpoint for go-runtime/webrtcendpoint. Closing the bridge
// does NOT close the parent switchable endpoint (preserving fallback_wss!).
func (s *hostedSwitchableAudioEndpoint) WebRTCBridge() *hostedWebRTCAudioBridge {
	bCtx, cancel := context.WithCancel(s.ctx)
	return &hostedWebRTCAudioBridge{
		parent: s,
		ctx:    bCtx,
		cancel: cancel,
	}
}

func (s *hostedSwitchableAudioEndpoint) Close() error {
	if s == nil {
		return nil
	}
	var pipeErr error
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		if s.pipeCancel != nil {
			s.pipeCancel()
			s.pipeCancel = nil
		}
		pipeEp := s.pipeEp
		s.pipeEp = nil
		s.mu.Unlock()

		s.cancel()
		s.toHelper.Close()
		s.fromHelper.Close()
		if pipeEp != nil {
			pipeErr = pipeEp.Close()
		}
		s.pipeWG.Wait()
	})
	return pipeErr
}

// hostedWebRTCAudioBridge bridges a single webrtcendpoint.Endpoint to a
// hostedSwitchableAudioEndpoint without ever opening WASAPI and without
// tearing down the parent switchable endpoint on WebRTC -> WSS fallback.
type hostedWebRTCAudioBridge struct {
	parent    *hostedSwitchableAudioEndpoint
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	closed    atomic.Bool
}

func (b *hostedWebRTCAudioBridge) Format() telephony.AudioFormat {
	return telephony.PCM8kMono20ms()
}

func (b *hostedWebRTCAudioBridge) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	if b == nil || b.closed.Load() || b.parent == nil {
		return nil, errPCMPipeClosed
	}
	// Combine caller ctx with bridge ctx without spawning a goroutine per 20ms
	// frame so closing WebRTC exits immediately without closing parent.fromHelper.
	mergedCtx, cancel := context.WithCancel(b.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	frame, _, err := b.parent.fromHelper.Dequeue(mergedCtx)
	return frame, err
}

func (b *hostedWebRTCAudioBridge) WriteDownlinkFrame(pcm []byte) error {
	if b == nil || b.closed.Load() || b.parent == nil {
		return errPCMPipeClosed
	}
	if len(pcm) != telephony.FrameBytes8kHz {
		return telephony.ErrInvalidPCMFrame
	}
	if b.parent.mode.Load() != hostedAudioModeWebRTC {
		return nil
	}
	if ok, _ := b.parent.toHelper.Enqueue(b.parent.epoch.Load(), pcm); !ok {
		return errPCMPipeClosed
	}
	return nil
}

func (b *hostedWebRTCAudioBridge) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.closed.Store(true)
		b.cancel()
	})
	return nil
}

// --- Resident Interactive Hosting Agent WebRTC Manager (Fixed Offerer, Zero WASAPI) ---

type hostedWebRTCHostConfig struct {
	NetGuard               *webrtcNetGuard
	NetOpts                webrtcNetGuardOptions
	SendSignal             func(ctx context.Context, sig agentlink.MediaSignalMessage) error
	EnsureSwitchable       func(mediaSessionID, lineID, cardID, callID string, fence agentlink.TelephonyExecutionFence) *hostedSwitchableAudioEndpoint
	OnPeerMedia            func(lineID, callID string, now time.Time)
	OnFallbackWSS          func(callID, mediaSessionID string) error
	ICERestartTimeout      time.Duration
	PreflightTimeout       time.Duration
	LivenessReportInterval time.Duration
	Now                    func() time.Time
}

type hostedWebRTCSession struct {
	callID                 string
	operationID            string
	lineID                 string
	cardID                 string
	mediaSessionID         string
	fence                  agentlink.TelephonyExecutionFence
	policy                 telephony.MediaPrivacyPolicy
	peerEncryptionRequired bool
	preflightChallenge     string

	mu              sync.Mutex
	mediaEpoch      uint64
	iceRestartEpoch uint64
	endpoint        *webrtcendpoint.Endpoint
	switchable      *hostedSwitchableAudioEndpoint
	bridge          *hostedWebRTCAudioBridge
	preflightActive bool
	closed          bool

	preflightReady     atomic.Bool
	liveRequested      atomic.Bool
	promoted           atomic.Bool
	iceRestarting      atomic.Bool
	lastLivenessSentNs atomic.Int64
	lastTier           atomic.Value // string

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

func (s *hostedWebRTCSession) promoteToLiveLocked() {
	if s.closed || s.endpoint == nil || s.promoted.Load() {
		return
	}
	if s.switchable != nil {
		s.switchable.UseWebRTC()
	}
	s.endpoint.PromoteToLiveCall()
	s.promoted.Store(true)
	_ = s.endpoint.StartUplinkPump(s.ctx)
}

func (s *hostedWebRTCSession) CloseTransportOnly() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		ep := s.endpoint
		s.endpoint = nil
		s.mu.Unlock()
		s.cancel()
		if ep != nil {
			// ep.Close closes the bridge (which does NOT close parent switchable!).
			_ = ep.Close()
		}
	})
}

// hostedWebRTCHostManager runs inside resident interactive MDD Agent.exe
// (pure Go, zero WebView2, zero WASAPI) and manages fixed-offerer
// webrtcendpoint sessions signaled via Session-0's media_signal pipe relay.
type hostedWebRTCHostManager struct {
	cfg hostedWebRTCHostConfig

	mu       sync.Mutex
	byCallID map[string]*hostedWebRTCSession
	byMedia  map[string]*hostedWebRTCSession
	closed   bool
}

func newHostedWebRTCHostManager(cfg hostedWebRTCHostConfig) *hostedWebRTCHostManager {
	if cfg.NetGuard == nil {
		cfg.NetGuard = newPlatformWebRTCNetGuard()
	}
	if cfg.ICERestartTimeout <= 0 {
		cfg.ICERestartTimeout = webrtcendpoint.DefaultICERestartTimeout
	}
	if cfg.PreflightTimeout <= 0 {
		cfg.PreflightTimeout = defaultWebRTCPreflightTimeout
	}
	if cfg.LivenessReportInterval <= 0 {
		cfg.LivenessReportInterval = defaultWebRTCLivenessReportEvery
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &hostedWebRTCHostManager{
		cfg:      cfg,
		byCallID: make(map[string]*hostedWebRTCSession),
		byMedia:  make(map[string]*hostedWebRTCSession),
	}
}

func (m *hostedWebRTCHostManager) now() time.Time {
	return m.cfg.Now().UTC()
}

func (m *hostedWebRTCHostManager) Close() {
	if m == nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	sessions := make([]*hostedWebRTCSession, 0, len(m.byCallID))
	for _, s := range m.byCallID {
		sessions = append(sessions, s)
	}
	m.byCallID = make(map[string]*hostedWebRTCSession)
	m.byMedia = make(map[string]*hostedWebRTCSession)
	m.mu.Unlock()
	for _, s := range sessions {
		s.CloseTransportOnly()
	}
}

func (m *hostedWebRTCHostManager) lookup(callID, mediaSessionID string) *hostedWebRTCSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	if callID != "" {
		if s := m.byCallID[callID]; s != nil {
			return s
		}
	}
	if mediaSessionID != "" {
		return m.byMedia[mediaSessionID]
	}
	return nil
}

// PromoteCallToWebRTC transitions a prepared WebRTC host session into live
// carrier audio streaming once DialHosted/AnswerHosted commits. Returns true
// when a WebRTC session is bound to this call.
func (m *hostedWebRTCHostManager) PromoteCallToWebRTC(mediaSessionID, callID string) bool {
	if m == nil {
		return false
	}
	sess := m.lookup(callID, mediaSessionID)
	if sess == nil {
		return false
	}
	sess.liveRequested.Store(true)
	if sess.preflightReady.Load() {
		sess.mu.Lock()
		sess.promoteToLiveLocked()
		sess.mu.Unlock()
	}
	return true
}

// CloseCall tears down any WebRTC transport bound to callID/mediaSessionID
// upon hangup, termination, or quarantine.
func (m *hostedWebRTCHostManager) CloseCall(mediaSessionID, callID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	var target *hostedWebRTCSession
	if callID != "" {
		target = m.byCallID[callID]
	}
	if target == nil && mediaSessionID != "" {
		target = m.byMedia[mediaSessionID]
	}
	if target != nil {
		delete(m.byCallID, target.callID)
		delete(m.byMedia, target.mediaSessionID)
	}
	m.mu.Unlock()
	if target != nil {
		target.CloseTransportOnly()
	}
}

// HandleMediaSignal processes one Core -> Session-0 -> interactive host
// MediaSignalMessage (prepare_webrtc, answer, ice_candidate, ice_restart,
// fallback_wss, terminate).
func (m *hostedWebRTCHostManager) HandleMediaSignal(ctx context.Context, sig agentlink.MediaSignalMessage) {
	if m == nil {
		return
	}
	switch sig.Kind {
	case agentlink.MediaSignalPrepareWebRTC:
		m.handlePrepareWebRTC(ctx, sig)

	case agentlink.MediaSignalAnswer:
		sess := m.lookup(sig.CallID, sig.MediaSessionID)
		if sess == nil {
			return
		}
		sess.mu.Lock()
		ep := sess.endpoint
		closed := sess.closed
		sess.mu.Unlock()
		if closed || ep == nil {
			return
		}
		if err := ep.AcceptAnswer(webrtc.SessionDescription{
			Type: webrtc.SDPTypeAnswer,
			SDP:  sig.SDP,
		}); err != nil {
			return
		}
		m.maybeStartPreflight(sess)

	case agentlink.MediaSignalICECandidate:
		sess := m.lookup(sig.CallID, sig.MediaSessionID)
		if sess == nil {
			return
		}
		sess.mu.Lock()
		ep := sess.endpoint
		closed := sess.closed
		sess.mu.Unlock()
		if closed || ep == nil {
			return
		}
		_ = ep.AddRemoteCandidate(webrtcendpoint.CandidateEnvelope{
			Candidate:        sig.Candidate,
			SDPMid:           sig.SDPMid,
			SDPMLineIndex:    sig.SDPMLineIndex,
			UsernameFragment: sig.UsernameFragment,
		})

	case agentlink.MediaSignalICERestart:
		sess := m.lookup(sig.CallID, sig.MediaSessionID)
		if sess == nil {
			return
		}
		m.triggerBoundedICERestart(ctx, sess, sig.ICERestartEpoch, firstNonEmptyHosted(sig.Reason, "caller_ice_restart"))

	case agentlink.MediaSignalFallbackWSS:
		sess := m.lookup(sig.CallID, sig.MediaSessionID)
		if sess == nil {
			return
		}
		if sess.peerEncryptionRequired {
			// NEVER silently downgrade an E2EE-required call to Core WSS!
			m.emitHostSignal(ctx, sess, agentlink.MediaSignalTerminate, func(msg *agentlink.MediaSignalMessage) {
				msg.Reason = "peer_encryption_required"
			})
			return
		}
		m.CloseCall(sess.mediaSessionID, sess.callID)
		if m.cfg.OnFallbackWSS != nil {
			_ = m.cfg.OnFallbackWSS(sess.callID, sess.mediaSessionID)
		}

	case agentlink.MediaSignalTerminate:
		m.CloseCall(sig.MediaSessionID, sig.CallID)
	}
}

func (m *hostedWebRTCHostManager) handlePrepareWebRTC(ctx context.Context, sig agentlink.MediaSignalMessage) {
	policy := telephony.MediaPrivacyPolicy(strings.TrimSpace(sig.MediaPrivacyPolicy))
	if policy == "" {
		policy = telephony.MediaPrivacyDirectAllowed
	}
	if err := policy.Validate(); err != nil {
		return
	}

	var switchable *hostedSwitchableAudioEndpoint
	if m.cfg.EnsureSwitchable != nil {
		switchable = m.cfg.EnsureSwitchable(sig.MediaSessionID, sig.LineID, sig.CardID, sig.CallID, sig.Fence)
	}
	if switchable == nil {
		switchable = newHostedSwitchableAudioEndpoint(nil, hostedAudioModeWebRTC, nil)
	}
	bridge := switchable.WebRTCBridge()

	sessCtx, cancel := context.WithCancel(context.Background())
	sess := &hostedWebRTCSession{
		callID:                 sig.CallID,
		operationID:            sig.OperationID,
		lineID:                 sig.LineID,
		cardID:                 sig.CardID,
		mediaSessionID:         sig.MediaSessionID,
		fence:                  sig.Fence,
		policy:                 policy,
		peerEncryptionRequired: sig.PeerEncryptionRequired,
		preflightChallenge:     sig.PreflightChallenge,
		mediaEpoch:             sig.MediaEpoch,
		iceRestartEpoch:        sig.ICERestartEpoch,
		switchable:             switchable,
		bridge:                 bridge,
		ctx:                    sessCtx,
		cancel:                 cancel,
	}

	iceServers := convertAgentLinkICEServers(sig.ICEServers)
	netPolicy := m.cfg.NetGuard.Policy(m.cfg.NetOpts)

	ep, err := webrtcendpoint.New(webrtcendpoint.Config{
		Role:                   "host",
		MediaPrivacyPolicy:     policy,
		PeerEncryptionRequired: sig.PeerEncryptionRequired,
		ICEServers:             iceServers,
		NetworkPolicy:          netPolicy,
		Audio:                  bridge,
		PreflightChallenge:     sig.PreflightChallenge,
		Now:                    m.now,
		OnLocalCandidate: func(cand webrtcendpoint.CandidateEnvelope) {
			m.emitHostSignal(sess.ctx, sess, agentlink.MediaSignalICECandidate, func(msg *agentlink.MediaSignalMessage) {
				msg.Candidate = cand.Candidate
				msg.SDPMid = cand.SDPMid
				msg.SDPMLineIndex = cand.SDPMLineIndex
				msg.UsernameFragment = cand.UsernameFragment
			})
		},
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			switch st {
			case webrtc.PeerConnectionStateDisconnected:
				if sess.promoted.Load() {
					go m.triggerBoundedICERestart(sess.ctx, sess, 0, "ice_disconnected")
				}
			case webrtc.PeerConnectionStateFailed:
				m.emitHostSignal(sess.ctx, sess, agentlink.MediaSignalTransportState, func(msg *agentlink.MediaSignalMessage) {
					msg.Reason = "ice_failed"
				})
			}
		},
		OnPeerMedia: func(at time.Time) {
			if m.cfg.OnPeerMedia != nil {
				m.cfg.OnPeerMedia(sess.lineID, sess.callID, at)
			}
			// Emit throttled host-verified RTP liveness to Core while live so
			// Core's caller-progress watchdog stays healthy on WebRTC calls.
			if !sess.promoted.Load() {
				return
			}
			nowNs := at.UnixNano()
			prevNs := sess.lastLivenessSentNs.Load()
			if prevNs == 0 || time.Duration(nowNs-prevNs) >= m.cfg.LivenessReportInterval {
				if sess.lastLivenessSentNs.CompareAndSwap(prevNs, nowNs) {
					go m.emitLivenessTransportState(sess)
				}
			}
		},
	})
	if err != nil {
		cancel()
		_ = bridge.Close()
		m.emitHostSignal(ctx, sess, agentlink.MediaSignalTerminate, func(msg *agentlink.MediaSignalMessage) {
			msg.Reason = "webrtc_init_failed"
		})
		return
	}
	sess.endpoint = ep

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		sess.CloseTransportOnly()
		return
	}
	old := m.byCallID[sig.CallID]
	m.byCallID[sig.CallID] = sess
	m.byMedia[sig.MediaSessionID] = sess
	m.mu.Unlock()
	if old != nil && old != sess {
		old.CloseTransportOnly()
	}

	offerCtx, offerCancel := context.WithTimeout(ctx, 5*time.Second)
	offer, err := ep.CreateOffer(offerCtx)
	offerCancel()
	if err != nil {
		m.CloseCall(sess.mediaSessionID, sess.callID)
		m.emitHostSignal(ctx, sess, agentlink.MediaSignalTerminate, func(msg *agentlink.MediaSignalMessage) {
			msg.Reason = "webrtc_offer_failed"
		})
		return
	}

	m.emitHostSignal(ctx, sess, agentlink.MediaSignalOffer, func(msg *agentlink.MediaSignalMessage) {
		msg.SDP = offer.SDP
	})
}

func (m *hostedWebRTCHostManager) maybeStartPreflight(sess *hostedWebRTCSession) {
	sess.mu.Lock()
	if sess.closed || sess.endpoint == nil || sess.preflightActive || sess.preflightReady.Load() {
		sess.mu.Unlock()
		return
	}
	sess.preflightActive = true
	ep := sess.endpoint
	challenge := sess.preflightChallenge
	sess.mu.Unlock()

	go func() {
		pfCtx, cancel := context.WithTimeout(sess.ctx, m.cfg.PreflightTimeout)
		defer cancel()
		ev, err := ep.RunPreflight(pfCtx, challenge, 3)
		if err != nil || !ev.Ready {
			m.emitHostSignal(sess.ctx, sess, agentlink.MediaSignalPreflightEvidence, func(msg *agentlink.MediaSignalMessage) {
				msg.PreflightChallenge = challenge
				msg.PreflightReady = false
				msg.SelectedLocalType = ev.SelectedLocalType
				msg.SelectedRemoteType = ev.SelectedRemoteType
				msg.Reason = "preflight_timeout"
			})
			return
		}
		tier := classifyWebRTCTransportTier(sess.policy, ev.SelectedLocalType, ev.SelectedRemoteType)
		sess.lastTier.Store(string(tier))
		sess.preflightReady.Store(true)

		m.emitHostSignal(sess.ctx, sess, agentlink.MediaSignalPreflightEvidence, func(msg *agentlink.MediaSignalMessage) {
			msg.PreflightChallenge = challenge
			msg.PreflightReady = true
			msg.SelectedLocalType = ev.SelectedLocalType
			msg.SelectedRemoteType = ev.SelectedRemoteType
			msg.TransportTier = string(tier)
		})

		if sess.liveRequested.Load() {
			sess.mu.Lock()
			sess.promoteToLiveLocked()
			sess.mu.Unlock()
		}
	}()
}

func (m *hostedWebRTCHostManager) triggerBoundedICERestart(ctx context.Context, sess *hostedWebRTCSession, requestedEpoch uint64, reason string) {
	if !sess.iceRestarting.CompareAndSwap(false, true) {
		return
	}
	defer sess.iceRestarting.Store(false)

	sess.mu.Lock()
	if sess.closed || sess.endpoint == nil {
		sess.mu.Unlock()
		return
	}
	if requestedEpoch > sess.iceRestartEpoch {
		sess.iceRestartEpoch = requestedEpoch
	} else {
		sess.iceRestartEpoch++
	}
	ep := sess.endpoint
	sess.mu.Unlock()

	rCtx, cancel := context.WithTimeout(ctx, m.cfg.ICERestartTimeout)
	defer cancel()
	offer, err := ep.RestartICE(rCtx)
	if err != nil {
		return
	}
	m.emitHostSignal(rCtx, sess, agentlink.MediaSignalOffer, func(msg *agentlink.MediaSignalMessage) {
		msg.SDP = offer.SDP
		msg.Reason = sanitizeHostedErrCode(reason, "ice_restart")
	})
}

func (m *hostedWebRTCHostManager) emitLivenessTransportState(sess *hostedWebRTCSession) {
	sess.mu.Lock()
	ep := sess.endpoint
	closed := sess.closed
	sess.mu.Unlock()
	if closed || ep == nil {
		return
	}
	pair, _ := ep.SelectedCandidatePair()
	tier := classifyWebRTCTransportTier(sess.policy, pair.LocalType, pair.RemoteType)
	sess.lastTier.Store(string(tier))
	m.emitHostSignal(sess.ctx, sess, agentlink.MediaSignalTransportState, func(msg *agentlink.MediaSignalMessage) {
		msg.TransportTier = string(tier)
		msg.SelectedLocalType = pair.LocalType
		msg.SelectedRemoteType = pair.RemoteType
		msg.Reason = "peer_media_alive"
	})
}

func (m *hostedWebRTCHostManager) emitHostSignal(ctx context.Context, sess *hostedWebRTCSession, kind agentlink.MediaSignalKind, mutate func(*agentlink.MediaSignalMessage)) {
	if m == nil || m.cfg.SendSignal == nil || sess == nil {
		return
	}
	sess.mu.Lock()
	mediaEpoch := sess.mediaEpoch
	iceEpoch := sess.iceRestartEpoch
	sess.mu.Unlock()
	if mediaEpoch == 0 {
		mediaEpoch = 1
	}
	msg := agentlink.MediaSignalMessage{
		SchemaVersion:          agentlink.SchemaVersion,
		SignalID:               newHostedRandomToken("wsig"),
		CallID:                 sess.callID,
		OperationID:            sess.operationID,
		LineID:                 sess.lineID,
		CardID:                 sess.cardID,
		Fence:                  sess.fence,
		MediaSessionID:         sess.mediaSessionID,
		MediaEpoch:             mediaEpoch,
		ICERestartEpoch:        iceEpoch,
		EndpointRole:           "host",
		Kind:                   kind,
		MediaPrivacyPolicy:     string(sess.policy),
		PeerEncryptionRequired: sess.peerEncryptionRequired,
		SentAt:                 m.now(),
	}
	if mutate != nil {
		mutate(&msg)
	}
	sendCtx := ctx
	if sendCtx == nil || sendCtx.Err() != nil {
		var cancel context.CancelFunc
		sendCtx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
	}
	_ = m.cfg.SendSignal(sendCtx, msg)
}

func convertAgentLinkICEServers(in []agentlink.MediaSignalICEServer) []webrtc.ICEServer {
	out := make([]webrtc.ICEServer, 0, len(in))
	for _, s := range in {
		if len(s.URLs) == 0 {
			continue
		}
		srv := webrtc.ICEServer{
			URLs:     append([]string(nil), s.URLs...),
			Username: s.Username,
		}
		if s.Credential != "" {
			srv.Credential = s.Credential
			srv.CredentialType = webrtc.ICECredentialTypePassword
		}
		out = append(out, srv)
	}
	return out
}

func classifyWebRTCTransportTier(policy telephony.MediaPrivacyPolicy, localType, remoteType string) telephony.TransportTier {
	if policy == telephony.MediaPrivacyRelayOnly ||
		strings.EqualFold(localType, "relay") ||
		strings.EqualFold(remoteType, "relay") {
		return telephony.TransportWebRTCTURN
	}
	return telephony.TransportWebRTCDirect
}
