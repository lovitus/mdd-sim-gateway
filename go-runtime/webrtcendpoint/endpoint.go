package webrtcendpoint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

const (
	// DefaultICERestartTimeout bounds mid-call Wi-Fi <-> 5G ICE restart attempts
	// inside the 8-10 s recovery window prior to the 15 s carrier hangup watchdog.
	DefaultICERestartTimeout = 9 * time.Second

	// Bounded early-candidate buffer caps prevent unbounded memory growth when
	// trickled candidates arrive ahead of SetRemoteDescription.
	maxPendingUfragBuckets       = 4
	maxPendingCandidatesPerUfrag = 64
	maxRetiredRemoteUfrags       = 16
)

// CandidateEnvelope carries a trickled ICE candidate together with its explicit
// SDP username_fragment (since Pion's ICECandidate.ToJSON omits it).
type CandidateEnvelope struct {
	Candidate        string `json:"candidate"`
	SDPMid           string `json:"sdp_mid"`
	SDPMLineIndex    uint16 `json:"sdp_mline_index"`
	UsernameFragment string `json:"username_fragment,omitempty"`
}

// SelectedPairInfo describes the active ICE candidate pair once connected.
type SelectedPairInfo struct {
	LocalType  string `json:"local_type"`
	RemoteType string `json:"remote_type"`
}

// Config configures one pure-Go WebRTC audio Endpoint.
type Config struct {
	Role                   string // "host" (fixed offerer) or "caller"
	MediaPrivacyPolicy     telephony.MediaPrivacyPolicy
	PeerEncryptionRequired bool
	ICEServers             []webrtc.ICEServer
	NetworkPolicy          NetworkPolicy
	Audio                  telephony.AudioEndpoint
	PreferredPayloadType   uint8 // 0 (PCMU, default) or 8 (PCMA)
	PreflightChallenge     string
	LoggerSink             func(scope, level, message string)
	OnLocalCandidate       func(CandidateEnvelope)
	OnConnectionState      func(webrtc.PeerConnectionState)
	// OnPeerMedia is called ONLY when a real remote G.711 RTP audio packet
	// arrives (including valid muted G.711 silence), NEVER on STUN, DataChannel,
	// or local filler. Wire this directly to callsafety.HostLeaseGuard.
	OnPeerMedia func(now time.Time)
	Now         func() time.Time
}

// Endpoint wraps a single G.711-only Pion PeerConnection bridged to a
// telephony.AudioEndpoint (with optional transparent 16 kHz <-> 8 kHz
// resampling via telephony.Resampler16k8k).
type Endpoint struct {
	cfg        Config
	pc         *webrtc.PeerConnection
	localTrack *webrtc.TrackLocalStaticSample
	codecPT    uint8
	codecMime  string
	now        func() time.Time

	descMu sync.Mutex

	mu                  sync.Mutex
	localUfrag          string
	remoteUfrag         string
	remoteDescSet       bool
	applyingRemoteDesc  bool
	retiredRemoteUfrags map[string]struct{}
	retiredOrder        []string
	pendingCandidates   map[string][]CandidateEnvelope
	pendingOrder        []string
	preflightMode       bool
	preflightChallenge  string
	preflightMatched    uint64
	uplinkFrames        uint64
	downlinkFrames      uint64
	preflightReadyCh    chan struct{}
	preflightMinMatch   uint64
	closed              bool
	cancelPump          context.CancelFunc
	pumpWG              sync.WaitGroup

	resampler *telephony.Resampler16k8k
	lastRTPNs atomic.Int64
}

// New constructs a G.711-only pure-Go WebRTC audio Endpoint enforcing 4G
// isolation, optional dual-endpoint relay_only ICE policy, and redacting logs.
func New(cfg Config) (*Endpoint, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MediaPrivacyPolicy == "" {
		cfg.MediaPrivacyPolicy = telephony.MediaPrivacyDirectAllowed
	}
	if err := cfg.MediaPrivacyPolicy.Validate(); err != nil {
		return nil, err
	}
	pt := cfg.PreferredPayloadType
	if pt == 0 {
		pt = PayloadTypePCMU
	}
	mime := webrtc.MimeTypePCMU
	if pt == PayloadTypePCMA {
		mime = webrtc.MimeTypePCMA
	} else if pt != PayloadTypePCMU {
		return nil, fmt.Errorf("unsupported G.711 payload type %d", pt)
	}

	me, err := NewG711MediaEngine()
	if err != nil {
		return nil, err
	}
	rnet, err := NewRestrictedNet(cfg.NetworkPolicy)
	if err != nil {
		return nil, err
	}

	se := webrtc.SettingEngine{
		LoggerFactory: NewRedactingLoggerFactory(cfg.LoggerSink),
	}
	se.SetNet(rnet)
	se.DisableActiveTCP(true)
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.SetLite(false)
	se.SetICEMaxBindingRequests(32)
	se.SetIncludeLoopbackCandidate(cfg.NetworkPolicy.AllowLoopback)
	if cfg.NetworkPolicy.InterfaceFilter != nil {
		se.SetInterfaceFilter(cfg.NetworkPolicy.InterfaceFilter)
	}
	se.SetIPFilter(func(ip net.IP) bool {
		return rnet.localIPAllowed(ip)
	})
	if cfg.NetworkPolicy.RemoteIPFilter != nil {
		se.SetRemoteIPFilter(cfg.NetworkPolicy.RemoteIPFilter)
	}

	api := webrtc.NewAPI(webrtc.WithMediaEngine(me), webrtc.WithSettingEngine(se))
	rtcCfg := webrtc.Configuration{
		ICEServers: cfg.ICEServers,
	}
	if cfg.MediaPrivacyPolicy == telephony.MediaPrivacyRelayOnly {
		rtcCfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}

	pc, err := api.NewPeerConnection(rtcCfg)
	if err != nil {
		return nil, fmt.Errorf("create peer connection: %w", err)
	}

	track, err := webrtc.NewTrackLocalStaticSample(
		webrtc.RTPCodecCapability{MimeType: mime, ClockRate: 8000, Channels: 1},
		"mdd-voice-audio",
		"mdd-voice-stream",
	)
	if err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("create G.711 local track: %w", err)
	}
	if _, err := pc.AddTrack(track); err != nil {
		_ = pc.Close()
		return nil, fmt.Errorf("add G.711 local track: %w", err)
	}

	var resampler *telephony.Resampler16k8k
	if cfg.Audio != nil && cfg.Audio.Format().SampleRateHz == 16000 {
		resampler = telephony.NewResampler16k8k()
	}

	ep := &Endpoint{
		cfg:                 cfg,
		pc:                  pc,
		localTrack:          track,
		codecPT:             pt,
		codecMime:           mime,
		now:                 cfg.Now,
		retiredRemoteUfrags: make(map[string]struct{}),
		pendingCandidates:   make(map[string][]CandidateEnvelope),
		preflightMode:       cfg.PreflightChallenge != "",
		preflightChallenge:  cfg.PreflightChallenge,
		preflightReadyCh:    make(chan struct{}),
		preflightMinMatch:   3,
		resampler:           resampler,
	}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil || cfg.OnLocalCandidate == nil {
			return
		}
		if cfg.MediaPrivacyPolicy == telephony.MediaPrivacyRelayOnly && c.Typ != webrtc.ICECandidateTypeRelay {
			return
		}
		init := c.ToJSON()
		mid := "0"
		if init.SDPMid != nil {
			mid = *init.SDPMid
		}
		var idx uint16
		if init.SDPMLineIndex != nil {
			idx = *init.SDPMLineIndex
		}
		// Prefer the authoritative ufrag stamped on the candidate by Pion's ICE
		// agent so candidates gathered inside CreateOffer(ICERestart) or
		// SetRemoteDescription(restartOffer) carry the new generation's ufrag.
		ufrag := extractCandidateUfrag(init.Candidate)
		if ufrag == "" && init.UsernameFragment != nil && *init.UsernameFragment != "" {
			ufrag = *init.UsernameFragment
		}
		if ufrag == "" {
			ep.mu.Lock()
			ufrag = ep.localUfrag
			ep.mu.Unlock()
		}
		cfg.OnLocalCandidate(CandidateEnvelope{
			Candidate:        init.Candidate,
			SDPMid:           mid,
			SDPMLineIndex:    idx,
			UsernameFragment: ufrag,
		})
	})

	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if cfg.OnConnectionState != nil {
			cfg.OnConnectionState(st)
		}
	})

	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		ep.pumpWG.Add(1)
		go func() {
			defer ep.pumpWG.Done()
			ep.readRemoteTrack(remote)
		}()
	})

	return ep, nil
}

// CreateOffer creates and sets a local SDP offer (used by the fixed hosting
// Agent offerer).
func (ep *Endpoint) CreateOffer(ctx context.Context) (webrtc.SessionDescription, error) {
	return ep.createOffer(ctx, nil)
}

// RestartICE initiates a bounded mid-call ICE restart generating a fresh ICE
// ufrag+pwd without tearing down the call or redialing the carrier.
func (ep *Endpoint) RestartICE(ctx context.Context) (webrtc.SessionDescription, error) {
	return ep.createOffer(ctx, &webrtc.OfferOptions{ICERestart: true})
}

func (ep *Endpoint) createOffer(ctx context.Context, opts *webrtc.OfferOptions) (webrtc.SessionDescription, error) {
	if err := ctx.Err(); err != nil {
		return webrtc.SessionDescription{}, err
	}
	offer, err := ep.pc.CreateOffer(opts)
	if err != nil {
		return webrtc.SessionDescription{}, err
	}
	ep.mu.Lock()
	ep.localUfrag = ExtractICEUfrag(offer.SDP)
	ep.mu.Unlock()
	if err := ep.pc.SetLocalDescription(offer); err != nil {
		return webrtc.SessionDescription{}, err
	}
	return offer, nil
}

// AcceptOfferAndCreateAnswer applies a remote SDP offer, flushes any early
// buffered remote ICE candidates matching the offer's ufrag, and returns the
// local SDP answer.
func (ep *Endpoint) AcceptOfferAndCreateAnswer(ctx context.Context, offer webrtc.SessionDescription) (webrtc.SessionDescription, error) {
	if err := ctx.Err(); err != nil {
		return webrtc.SessionDescription{}, err
	}
	if err := ep.applyRemoteDescription(offer); err != nil {
		return webrtc.SessionDescription{}, err
	}
	answer, err := ep.pc.CreateAnswer(nil)
	if err != nil {
		return webrtc.SessionDescription{}, err
	}
	ep.mu.Lock()
	ep.localUfrag = ExtractICEUfrag(answer.SDP)
	ep.mu.Unlock()
	if err := ep.pc.SetLocalDescription(answer); err != nil {
		return webrtc.SessionDescription{}, err
	}
	return answer, nil
}

// AcceptAnswer applies a remote SDP answer to the offerer and flushes any
// early buffered remote ICE candidates matching the answer's ufrag.
func (ep *Endpoint) AcceptAnswer(answer webrtc.SessionDescription) error {
	return ep.applyRemoteDescription(answer)
}

func (ep *Endpoint) applyRemoteDescription(desc webrtc.SessionDescription) error {
	ep.descMu.Lock()
	defer ep.descMu.Unlock()

	ep.mu.Lock()
	if ep.closed {
		ep.mu.Unlock()
		return errors.New("endpoint closed")
	}
	ep.applyingRemoteDesc = true
	ep.mu.Unlock()

	err := ep.pc.SetRemoteDescription(desc)

	ep.mu.Lock()
	ep.applyingRemoteDesc = false
	if err != nil {
		var fallback []CandidateEnvelope
		if ep.remoteDescSet {
			fallback = ep.popPendingLocked(ep.remoteUfrag)
			if ep.remoteUfrag != "" {
				fallback = append(fallback, ep.popPendingLocked("")...)
			}
		}
		ep.mu.Unlock()
		for _, c := range fallback {
			_ = ep.addCandidateDirect(c)
		}
		return err
	}

	newUfrag := ExtractICEUfrag(desc.SDP)
	if ep.remoteUfrag != "" && newUfrag != "" && ep.remoteUfrag != newUfrag {
		ep.retireRemoteUfragLocked(ep.remoteUfrag)
		ep.deletePendingLocked(ep.remoteUfrag)
	}
	if newUfrag != "" {
		delete(ep.retiredRemoteUfrags, newUfrag)
	}
	ep.remoteUfrag = newUfrag
	ep.remoteDescSet = true

	toFlush := ep.popPendingLocked(newUfrag)
	if newUfrag != "" {
		toFlush = append(toFlush, ep.popPendingLocked("")...)
	}
	ep.mu.Unlock()

	var firstErr error
	for _, c := range toFlush {
		if addErr := ep.addCandidateDirect(c); addErr != nil && firstErr == nil {
			firstErr = addErr
		}
	}
	return firstErr
}

// AddRemoteCandidate injects a trickled remote ICE candidate, enforcing
// relay_only policy immediately, buffering early candidates keyed by
// UsernameFragment until the matching remote description is applied, and
// dropping late candidates from retired ICE generations.
func (ep *Endpoint) AddRemoteCandidate(cand CandidateEnvelope) error {
	if ep.cfg.MediaPrivacyPolicy == telephony.MediaPrivacyRelayOnly && !isRelayCandidateLine(cand.Candidate) {
		return errors.New("non-relay ICE candidate rejected under relay_only policy")
	}
	ufrag, err := resolveCandidateUfrag(cand)
	if err != nil {
		return err
	}

	ep.mu.Lock()
	if ep.closed {
		ep.mu.Unlock()
		return errors.New("endpoint closed")
	}
	if ufrag != "" {
		if _, retired := ep.retiredRemoteUfrags[ufrag]; retired {
			ep.mu.Unlock()
			return nil
		}
	}
	if !ep.remoteDescSet || ep.applyingRemoteDesc || (ufrag != "" && ufrag != ep.remoteUfrag) {
		ep.bufferPendingLocked(ufrag, cand)
		ep.mu.Unlock()
		return nil
	}
	ep.mu.Unlock()

	return ep.addCandidateDirect(cand)
}

func (ep *Endpoint) addCandidateDirect(cand CandidateEnvelope) error {
	mid := cand.SDPMid
	idx := cand.SDPMLineIndex
	init := webrtc.ICECandidateInit{
		Candidate:     cand.Candidate,
		SDPMid:        &mid,
		SDPMLineIndex: &idx,
	}
	if cand.UsernameFragment != "" {
		ufrag := cand.UsernameFragment
		init.UsernameFragment = &ufrag
	}
	return ep.pc.AddICECandidate(init)
}

func (ep *Endpoint) bufferPendingLocked(ufrag string, cand CandidateEnvelope) {
	if _, exists := ep.pendingCandidates[ufrag]; !exists {
		if len(ep.pendingOrder) >= maxPendingUfragBuckets {
			oldest := ep.pendingOrder[0]
			ep.pendingOrder = ep.pendingOrder[1:]
			delete(ep.pendingCandidates, oldest)
		}
		ep.pendingOrder = append(ep.pendingOrder, ufrag)
	}
	if len(ep.pendingCandidates[ufrag]) >= maxPendingCandidatesPerUfrag {
		return
	}
	ep.pendingCandidates[ufrag] = append(ep.pendingCandidates[ufrag], cand)
}

func (ep *Endpoint) popPendingLocked(ufrag string) []CandidateEnvelope {
	cands := ep.pendingCandidates[ufrag]
	if len(cands) == 0 {
		return nil
	}
	ep.deletePendingLocked(ufrag)
	return cands
}

func (ep *Endpoint) deletePendingLocked(ufrag string) {
	delete(ep.pendingCandidates, ufrag)
	for i, k := range ep.pendingOrder {
		if k == ufrag {
			ep.pendingOrder = append(ep.pendingOrder[:i], ep.pendingOrder[i+1:]...)
			break
		}
	}
}

func (ep *Endpoint) retireRemoteUfragLocked(ufrag string) {
	if ufrag == "" {
		return
	}
	if _, exists := ep.retiredRemoteUfrags[ufrag]; exists {
		return
	}
	if len(ep.retiredOrder) >= maxRetiredRemoteUfrags {
		oldest := ep.retiredOrder[0]
		ep.retiredOrder = ep.retiredOrder[1:]
		delete(ep.retiredRemoteUfrags, oldest)
	}
	ep.retiredRemoteUfrags[ufrag] = struct{}{}
	ep.retiredOrder = append(ep.retiredOrder, ufrag)
}

// SelectedCandidatePair inspects the currently nominated ICE candidate pair.
func (ep *Endpoint) SelectedCandidatePair() (SelectedPairInfo, bool) {
	sctp := ep.pc.SCTP()
	if sctp != nil && sctp.Transport() != nil && sctp.Transport().ICETransport() != nil {
		if pair, err := sctp.Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil && pair.Local != nil && pair.Remote != nil {
			return SelectedPairInfo{
				LocalType:  pair.Local.Typ.String(),
				RemoteType: pair.Remote.Typ.String(),
			}, true
		}
	}
	for _, sender := range ep.pc.GetSenders() {
		if sender.Transport() != nil && sender.Transport().ICETransport() != nil {
			if pair, err := sender.Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil && pair.Local != nil && pair.Remote != nil {
				return SelectedPairInfo{
					LocalType:  pair.Local.Typ.String(),
					RemoteType: pair.Remote.Typ.String(),
				}, true
			}
		}
	}
	return SelectedPairInfo{}, false
}

// WaitConnected waits until PeerConnection reaches PeerConnectionStateConnected
// with a nominated ICE candidate pair (preventing false early returns on stale
// pre-ICE-restart Connected state and verifying relay/relay under relay_only).
func (ep *Endpoint) WaitConnected(ctx context.Context) error {
	if ep.isConnectedWithSelectedPair() {
		return ep.verifyRelayPolicy()
	}
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ep.isConnectedWithSelectedPair() {
			return ep.verifyRelayPolicy()
		}
		switch ep.pc.ConnectionState() {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			return errors.New("peer connection failed before connected")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (ep *Endpoint) isConnectedWithSelectedPair() bool {
	if ep.pc.ConnectionState() != webrtc.PeerConnectionStateConnected {
		return false
	}
	iceState := ep.pc.ICEConnectionState()
	if iceState != webrtc.ICEConnectionStateConnected && iceState != webrtc.ICEConnectionStateCompleted {
		return false
	}
	_, ok := ep.SelectedCandidatePair()
	return ok
}

func (ep *Endpoint) verifyRelayPolicy() error {
	if ep.cfg.MediaPrivacyPolicy != telephony.MediaPrivacyRelayOnly {
		return nil
	}
	pair, ok := ep.SelectedCandidatePair()
	if !ok {
		return errors.New("relay_only policy requires a nominated selected candidate pair")
	}
	if pair.LocalType != webrtc.ICECandidateTypeRelay.String() || pair.RemoteType != webrtc.ICECandidateTypeRelay.String() {
		return fmt.Errorf("relay_only policy violated by selected candidate pair (%s/%s)", pair.LocalType, pair.RemoteType)
	}
	return nil
}

// WritePCM8kFrame encodes and transmits one 320-byte 8 kHz S16LE 20 ms frame
// over the DTLS-SRTP G.711 track.
func (ep *Endpoint) WritePCM8kFrame(pcm320 []byte) error {
	encoded, err := EncodePCM8kToG711(pcm320, ep.codecPT)
	if err != nil {
		return err
	}
	if err := ep.localTrack.WriteSample(media.Sample{
		Data:     encoded,
		Duration: 20 * time.Millisecond,
	}); err != nil {
		return err
	}
	ep.mu.Lock()
	ep.uplinkFrames++
	ep.mu.Unlock()
	return nil
}

// RunPreflight executes M55 challenge-bound bidirectional G.711 RTP preflight
// audio verification (never relying on ICE connected or DataChannel echo alone).
// Upon success it returns verified PreflightEvidence; call PromoteToLiveCall()
// to leave preflight mode and begin streaming live telephony.AudioEndpoint PCM.
func (ep *Endpoint) RunPreflight(ctx context.Context, challenge string, minMatches uint64) (PreflightEvidence, error) {
	if challenge == "" {
		return PreflightEvidence{}, errors.New("preflight challenge is required")
	}
	if minMatches == 0 {
		minMatches = 3
	}
	if err := ep.WaitConnected(ctx); err != nil {
		return PreflightEvidence{}, err
	}

	ep.mu.Lock()
	ep.preflightMode = true
	ep.preflightChallenge = challenge
	ep.preflightMinMatch = minMatches
	if ep.preflightMatched >= minMatches {
		select {
		case <-ep.preflightReadyCh:
		default:
			close(ep.preflightReadyCh)
		}
	}
	readyCh := ep.preflightReadyCh
	ep.mu.Unlock()

	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var seq uint32
	for {
		frame := SynthesizeChallengeFrame(challenge, seq)
		seq++
		_ = ep.WritePCM8kFrame(frame)
		select {
		case <-readyCh:
			// Send 5 paced 20 ms challenge frames (100 ms total) so a staggered peer
			// finishes its own challenge verification cleanly.
			for i := 0; i < 5; i++ {
				select {
				case <-ctx.Done():
					return ep.PreflightStatus(), nil
				case <-ticker.C:
				}
				_ = ep.WritePCM8kFrame(SynthesizeChallengeFrame(challenge, seq))
				seq++
			}
			return ep.PreflightStatus(), nil
		case <-ctx.Done():
			return ep.PreflightStatus(), ctx.Err()
		case <-ticker.C:
		}
	}
}

// PromoteToLiveCall exits preflight mode so live carrier / user audio frames
// flow directly between RTP and cfg.Audio without preflight tones leaking.
func (ep *Endpoint) PromoteToLiveCall() {
	ep.mu.Lock()
	ep.preflightMode = false
	ep.mu.Unlock()
}

// StartUplinkPump reads 20 ms frames from cfg.Audio (transparently downsampling
// 16 kHz -> 8 kHz if configured) and transmits them as DTLS-SRTP G.711 RTP.
func (ep *Endpoint) StartUplinkPump(ctx context.Context) error {
	if ep.cfg.Audio == nil {
		return errors.New("AudioEndpoint is nil")
	}
	pumpCtx, cancel := context.WithCancel(ctx)
	ep.mu.Lock()
	if ep.closed {
		ep.mu.Unlock()
		cancel()
		return errors.New("endpoint closed")
	}
	ep.cancelPump = cancel
	ep.mu.Unlock()

	ep.pumpWG.Add(1)
	go func() {
		defer ep.pumpWG.Done()
		defer cancel()
		is16k := ep.cfg.Audio.Format().SampleRateHz == 16000
		for {
			frame, err := ep.cfg.Audio.ReadUplinkFrame(pumpCtx)
			if err != nil {
				return
			}
			pcm8k := frame
			if is16k && ep.resampler != nil {
				var convErr error
				pcm8k, convErr = ep.resampler.Downsample16kTo8k(frame)
				if convErr != nil {
					continue
				}
			}
			if err := ep.WritePCM8kFrame(pcm8k); err != nil {
				return
			}
		}
	}()
	return nil
}

// PreflightStatus returns a snapshot of M55 RTP preflight counters.
func (ep *Endpoint) PreflightStatus() PreflightEvidence {
	ep.mu.Lock()
	ev := PreflightEvidence{
		Challenge:             ep.preflightChallenge,
		UplinkRTPFrames:       ep.uplinkFrames,
		DownlinkRTPFrames:     ep.downlinkFrames,
		ChallengeMatchedCount: ep.preflightMatched,
		Ready:                 ep.preflightMatched >= ep.preflightMinMatch && ep.uplinkFrames >= ep.preflightMinMatch,
	}
	ep.mu.Unlock()
	if pair, ok := ep.SelectedCandidatePair(); ok {
		ev.SelectedLocalType = pair.LocalType
		ev.SelectedRemoteType = pair.RemoteType
	}
	return ev
}

// LastPeerMediaAt returns the last timestamp when a real remote G.711 RTP
// audio frame arrived (zero if none yet).
func (ep *Endpoint) LastPeerMediaAt() time.Time {
	ns := ep.lastRTPNs.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
}

// Close shuts down the uplink pump, PeerConnection, and underlying AudioEndpoint.
func (ep *Endpoint) Close() error {
	ep.mu.Lock()
	if ep.closed {
		ep.mu.Unlock()
		return nil
	}
	ep.closed = true
	cancel := ep.cancelPump
	ep.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	err := ep.pc.Close()
	ep.pumpWG.Wait()
	if ep.cfg.Audio != nil {
		_ = ep.cfg.Audio.Close()
	}
	return err
}

func (ep *Endpoint) readRemoteTrack(remote *webrtc.TrackRemote) {
	pt := uint8(remote.PayloadType())
	if pt != PayloadTypePCMU && pt != PayloadTypePCMA {
		pt = ep.codecPT
	}
	is16k := ep.cfg.Audio != nil && ep.cfg.Audio.Format().SampleRateHz == 16000
	for {
		pkt, _, err := remote.ReadRTP()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			return
		}
		if len(pkt.Payload) != G711FrameBytes {
			continue
		}
		pcm8k, err := DecodeG711ToPCM8k(pkt.Payload, pt)
		if err != nil {
			continue
		}
		now := ep.now().UTC()
		ep.lastRTPNs.Store(now.UnixNano())
		if ep.cfg.OnPeerMedia != nil {
			ep.cfg.OnPeerMedia(now)
		}

		ep.mu.Lock()
		ep.downlinkFrames++
		inPreflight := ep.preflightMode
		challenge := ep.preflightChallenge
		if inPreflight && challenge != "" && VerifyChallengeFrame(challenge, pcm8k) {
			ep.preflightMatched++
			if ep.preflightMatched >= ep.preflightMinMatch {
				select {
				case <-ep.preflightReadyCh:
				default:
					close(ep.preflightReadyCh)
				}
			}
		}
		ep.mu.Unlock()

		// During M55 preflight, NEVER play preflight tones out to carrier/speaker!
		if inPreflight || ep.cfg.Audio == nil {
			continue
		}
		out := pcm8k
		if is16k && ep.resampler != nil {
			var convErr error
			out, convErr = ep.resampler.Upsample8kTo16k(pcm8k)
			if convErr != nil {
				continue
			}
		}
		_ = ep.cfg.Audio.WriteDownlinkFrame(out)
	}
}

// ExtractICEUfrag returns the first a=ice-ufrag value from an SDP string.
func ExtractICEUfrag(sdp string) string {
	for _, line := range strings.Split(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "a=ice-ufrag:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "a=ice-ufrag:"))
		}
	}
	return ""
}

// ExtractICEPwd returns the first a=ice-pwd value from an SDP string.
func ExtractICEPwd(sdp string) string {
	for _, line := range strings.Split(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "a=ice-pwd:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "a=ice-pwd:"))
		}
	}
	return ""
}

func resolveCandidateUfrag(cand CandidateEnvelope) (string, error) {
	embedded := extractCandidateUfrag(cand.Candidate)
	explicit := strings.TrimSpace(cand.UsernameFragment)
	if explicit != "" && embedded != "" && explicit != embedded {
		return "", fmt.Errorf("candidate username_fragment %q does not match candidate ufrag %q", explicit, embedded)
	}
	if explicit != "" {
		return explicit, nil
	}
	return embedded, nil
}

func extractCandidateUfrag(line string) string {
	fields := strings.Fields(line)
	// RFC 8839 mandatory fields: foundation component protocol priority ip port "typ" type
	if len(fields) < 10 || fields[6] != "typ" {
		return ""
	}
	for i := 8; i+1 < len(fields); i += 2 {
		if fields[i] == "ufrag" {
			return fields[i+1]
		}
	}
	return ""
}

func isRelayCandidateLine(line string) bool {
	fields := strings.Fields(line)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "typ" && fields[i+1] == "relay" {
			return true
		}
	}
	return false
}
