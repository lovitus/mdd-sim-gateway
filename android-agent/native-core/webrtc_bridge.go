package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/webrtc/v4"
)

const (
	webrtcPCM8kBytes          = 320
	webrtcDropOldestQueueCap  = 5 // ~100 ms bounded low-latency queue
	webrtcDefaultPreflightMS  = 12_000
)

// WebRTCICEServerConfig mirrors Core's short-lived ICE/TURN server descriptor.
type WebRTCICEServerConfig struct {
	URLs       []string `json:"urls"`
	Username   string   `json:"username,omitempty"`
	Credential string   `json:"credential,omitempty"`
}

// WebRTCSessionConfig configures one pure-Go webrtcendpoint session on Android.
type WebRTCSessionConfig struct {
	Role                   string                  `json:"role"` // "host" | "caller"
	MediaPrivacyPolicy     string                  `json:"media_privacy_policy,omitempty"`
	PeerEncryptionRequired bool                    `json:"peer_encryption_required,omitempty"`
	ICEServers             []WebRTCICEServerConfig `json:"ice_servers,omitempty"`
	PreflightChallenge     string                  `json:"preflight_challenge,omitempty"`
	PreferredPayloadType   uint8                   `json:"preferred_payload_type,omitempty"`
	BoundRuntimeHandle     int64                   `json:"bound_runtime_handle,omitempty"`
	NetworkHandle          int64                   `json:"network_handle,omitempty"`
	DnsServers             []string                `json:"dns_servers,omitempty"`
	AllowLoopback          bool                    `json:"allow_loopback,omitempty"`
}

// WebRTCSocketBindFunc binds an OS socket fd to Android's selected Network
// (via android_setsocknetwork or test hook) BEFORE connect/bind/send.
type WebRTCSocketBindFunc func(fd uintptr) error

// WebRTCEventSink receives structured signaling/lifecycle JSON events.
type WebRTCEventSink interface {
	OnEvent(eventJSON string)
}

// WebRTCDownlinkSink receives decoded 320-byte 8 kHz S16LE peer PCM frames.
type WebRTCDownlinkSink interface {
	OnDownlinkPCM(pcm []byte)
}

// dropOldestAudioEndpoint bridges either:
//  1. Headless hosted VoWiFi Runtime <-> webrtcendpoint (directly in Go memory,
//     ZERO VoiceAudioEngine / AudioRecord / AudioTrack / mic FGS!), OR
//  2. Interactive Android caller VoiceAudioEngine <-> webrtcendpoint (separate
//     WebRTC media handle, never colliding with local VoWiFi PushUplinkPCM).
type dropOldestAudioEndpoint struct {
	mu           sync.Mutex
	frames       [][]byte
	notify       chan struct{}
	closed       bool
	dropped      uint64
	carrierRate  int
	resampler    *telephony.Resampler16k8k
	residual     []byte
	boundRuntime *Runtime
	downlinkSink WebRTCDownlinkSink
}

func newDropOldestAudioEndpoint(boundRuntime *Runtime, downlink WebRTCDownlinkSink) *dropOldestAudioEndpoint {
	return &dropOldestAudioEndpoint{
		frames:       make([][]byte, 0, webrtcDropOldestQueueCap),
		notify:       make(chan struct{}, 1),
		carrierRate:  8000,
		boundRuntime: boundRuntime,
		downlinkSink: downlink,
	}
}

func (a *dropOldestAudioEndpoint) Format() telephony.AudioFormat {
	return telephony.PCM8kMono20ms()
}

// OnAudioFormat implements AudioSink for headless hosted carrier attachment.
func (a *dropOldestAudioEndpoint) OnAudioFormat(sampleRate int, _ int) {
	a.mu.Lock()
	if sampleRate == 16000 || sampleRate == 8000 {
		a.carrierRate = sampleRate
		if sampleRate == 16000 && a.resampler == nil {
			a.resampler = telephony.NewResampler16k8k()
		}
	}
	a.mu.Unlock()
}

// OnDownlinkPCM implements AudioSink for headless hosted carrier attachment:
// carrier downlink PCM becomes our WebRTC uplink toward the remote caller.
func (a *dropOldestAudioEndpoint) OnDownlinkPCM(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	a.mu.Lock()
	rate := a.carrierRate
	rs := a.resampler
	a.mu.Unlock()

	pcm8k := pcm
	if rate == 16000 && rs != nil {
		if out, err := rs.Downsample16kTo8k(pcm); err == nil {
			pcm8k = out
		} else {
			return
		}
	}
	a.enqueueFramed8k(pcm8k)
}

// PushCallerUplinkPCM pushes one interactive caller mic frame into WebRTC uplink.
func (a *dropOldestAudioEndpoint) PushCallerUplinkPCM(pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return io.EOF
	}
	a.mu.Unlock()
	a.enqueueFramed8k(pcm)
	return nil
}

func (a *dropOldestAudioEndpoint) enqueueFramed8k(pcm8k []byte) {
	if len(pcm8k) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	if len(a.residual) == 0 && len(pcm8k) == webrtcPCM8kBytes {
		a.pushFrameLocked(pcm8k)
		return
	}
	a.residual = append(a.residual, pcm8k...)
	for len(a.residual) >= webrtcPCM8kBytes {
		a.pushFrameLocked(a.residual[:webrtcPCM8kBytes])
		a.residual = a.residual[webrtcPCM8kBytes:]
	}
}

func (a *dropOldestAudioEndpoint) pushFrameLocked(frame []byte) {
	copied := append([]byte(nil), frame...)
	if len(a.frames) >= webrtcDropOldestQueueCap {
		copy(a.frames, a.frames[1:])
		a.frames[len(a.frames)-1] = copied
		a.dropped++
	} else {
		a.frames = append(a.frames, copied)
	}
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

func (a *dropOldestAudioEndpoint) Flush() {
	a.mu.Lock()
	for i := range a.frames {
		a.frames[i] = nil
	}
	a.frames = a.frames[:0]
	a.residual = a.residual[:0]
	if a.resampler != nil {
		a.resampler.Reset()
	}
	a.mu.Unlock()
}

// ReadUplinkFrame implements telephony.AudioEndpoint (feeds webrtcendpoint G.711 track).
func (a *dropOldestAudioEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	for {
		a.mu.Lock()
		if len(a.frames) > 0 {
			frame := a.frames[0]
			a.frames[0] = nil
			a.frames = a.frames[1:]
			a.mu.Unlock()
			return frame, nil
		}
		if a.closed {
			a.mu.Unlock()
			return nil, io.EOF
		}
		a.mu.Unlock()

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-a.notify:
		}
	}
}

// WriteDownlinkFrame implements telephony.AudioEndpoint (receives remote peer
// decoded G.711 320B 8 kHz PCM from webrtcendpoint).
func (a *dropOldestAudioEndpoint) WriteDownlinkFrame(pcm []byte) error {
	if len(pcm) != webrtcPCM8kBytes {
		return nil
	}
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return io.EOF
	}
	rt := a.boundRuntime
	rate := a.carrierRate
	rs := a.resampler
	sink := a.downlinkSink
	a.mu.Unlock()

	if rt != nil {
		if rate == 16000 && rs != nil {
			if up16, err := rs.Upsample8kTo16k(pcm); err == nil {
				_ = rt.PushUplinkPCM(16000, up16)
			}
			return nil
		}
		_ = rt.PushUplinkPCM(8000, pcm)
		return nil
	}
	if sink != nil {
		sink.OnDownlinkPCM(pcm)
	}
	return nil
}

func (a *dropOldestAudioEndpoint) Close() error {
	a.mu.Lock()
	a.closed = true
	for i := range a.frames {
		a.frames[i] = nil
	}
	a.frames = nil
	a.residual = nil
	a.mu.Unlock()
	select {
	case a.notify <- struct{}{}:
	default:
	}
	return nil
}

// WebRTCSession owns one pure-Go webrtcendpoint.Endpoint, per-session DnsBridge,
// socket-binding callback, and bounded AudioEndpoint on Android.
type WebRTCSession struct {
	cfg          WebRTCSessionConfig
	ep           *webrtcendpoint.Endpoint
	audio        *dropOldestAudioEndpoint
	dns          *DnsBridge
	lookupIP     func(ctx context.Context, network, host string) ([]net.IP, error)
	events       WebRTCEventSink
	boundRuntime *Runtime

	ctx    context.Context
	cancel context.CancelFunc

	mu         sync.Mutex
	pumpActive bool
	closed     bool
	lastMedia  atomic.Int64
}

// NewWebRTCSession builds one pure-Go G.711 WebRTC session bound to Android's
// selected Network socket-bind callback and non-fallback DnsBridge.
func NewWebRTCSession(
	cfg WebRTCSessionConfig,
	downlink WebRTCDownlinkSink,
	events WebRTCEventSink,
	dnsFn DnsResolveFunc,
	bindFn WebRTCSocketBindFunc,
	boundRuntime *Runtime,
) (*WebRTCSession, error) {
	role := strings.TrimSpace(cfg.Role)
	if role == "" {
		role = "host"
	}
	if role != "host" && role != "caller" {
		return nil, fmt.Errorf("invalid webrtc role %q", role)
	}
	policy := telephony.MediaPrivacyPolicy(strings.TrimSpace(cfg.MediaPrivacyPolicy))
	if policy == "" {
		policy = telephony.MediaPrivacyDirectAllowed
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}

	iceServers := make([]webrtc.ICEServer, 0, len(cfg.ICEServers))
	for _, s := range cfg.ICEServers {
		if len(s.URLs) == 0 {
			continue
		}
		iceServers = append(iceServers, webrtc.ICEServer{
			URLs:           append([]string(nil), s.URLs...),
			Username:       s.Username,
			Credential:     s.Credential,
			CredentialType: webrtc.ICECredentialTypePassword,
		})
	}

	var dnsBridge *DnsBridge
	if dnsFn == nil && len(cfg.DnsServers) > 0 {
		dnsBridge = NewDnsBridge(nil, cfg.DnsServers)
	}

	netPolicy := webrtcendpoint.NetworkPolicy{
		AllowLoopback: cfg.AllowLoopback,
	}
	if bindFn != nil {
		netPolicy.BindSocketControl = func(_, _ string, rawConn syscall.RawConn) error {
			var bindErr error
			if err := rawConn.Control(func(fd uintptr) {
				bindErr = bindFn(fd)
			}); err != nil {
				return err
			}
			return bindErr
		}
	}
	if dnsFn != nil {
		// Strict Android active-Network DNS lookup — NEVER fall back to public DNS
		// (8.8.8.8 / 1.1.1.1) or net.DefaultResolver when Network.getAllByName fails!
		netPolicy.LookupIP = func(ctx context.Context, network, host string) ([]net.IP, error) {
			trimmed := strings.TrimSpace(host)
			if trimmed == "" {
				return nil, errors.New("empty hostname")
			}
			if ip := net.ParseIP(strings.Trim(trimmed, "[]")); ip != nil {
				return []net.IP{ip}, nil
			}
			if ctx != nil && ctx.Err() != nil {
				return nil, ctx.Err()
			}
			raw, err := dnsFn(trimmed)
			if err != nil {
				return nil, err
			}
			addrs := filterAddrs(raw, network)
			if len(addrs) == 0 {
				return nil, fmt.Errorf("no IP resolved for host via Android Network DNS")
			}
			ips := make([]net.IP, 0, len(addrs))
			for _, a := range addrs {
				if a.IsValid() {
					ips = append(ips, net.IP(a.AsSlice()))
				}
			}
			return ips, nil
		}
	} else if dnsBridge != nil {
		netPolicy.LookupIP = func(ctx context.Context, network, host string) ([]net.IP, error) {
			addrs, err := dnsBridge.ResolveContext(ctx, network, host)
			if err != nil {
				return nil, err
			}
			ips := make([]net.IP, 0, len(addrs))
			for _, a := range addrs {
				if a.IsValid() {
					ips = append(ips, net.IP(a.AsSlice()))
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("no IP resolved for host via configured DNS servers")
			}
			return ips, nil
		}
	}

	audio := newDropOldestAudioEndpoint(boundRuntime, downlink)
	ctx, cancel := context.WithCancel(context.Background())
	sess := &WebRTCSession{
		cfg:          cfg,
		audio:        audio,
		dns:          dnsBridge,
		lookupIP:     netPolicy.LookupIP,
		events:       events,
		boundRuntime: boundRuntime,
		ctx:          ctx,
		cancel:       cancel,
	}

	ep, err := webrtcendpoint.New(webrtcendpoint.Config{
		Role:                   role,
		MediaPrivacyPolicy:     policy,
		PeerEncryptionRequired: cfg.PeerEncryptionRequired,
		ICEServers:             iceServers,
		NetworkPolicy:          netPolicy,
		Audio:                  audio,
		PreferredPayloadType:   cfg.PreferredPayloadType,
		PreflightChallenge:     strings.TrimSpace(cfg.PreflightChallenge),
		OnLocalCandidate: func(c webrtcendpoint.CandidateEnvelope) {
			sess.emitEvent(map[string]any{
				"kind":              "local_candidate",
				"candidate":         c.Candidate,
				"sdp_mid":           c.SDPMid,
				"sdp_mline_index":   c.SDPMLineIndex,
				"username_fragment": c.UsernameFragment,
			})
		},
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			sess.emitEvent(map[string]any{
				"kind":  "connection_state",
				"state": st.String(),
			})
		},
		OnPeerMedia: func(now time.Time) {
			nowMs := now.UTC().UnixMilli()
			prev := sess.lastMedia.Load()
			// Throttle JNI peer_media notifications to at most 4/sec while keeping exact timestamp.
			if nowMs-prev >= 250 && sess.lastMedia.CompareAndSwap(prev, nowMs) {
				sess.emitEvent(map[string]any{
					"kind":   "peer_media",
					"now_ms": nowMs,
				})
			}
		},
	})
	if err != nil {
		cancel()
		_ = audio.Close()
		if dnsBridge != nil {
			dnsBridge.Close()
		}
		return nil, err
	}
	sess.ep = ep
	return sess, nil
}

func (s *WebRTCSession) emitEvent(payload map[string]any) {
	if s == nil || s.events == nil {
		return
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	raw, err := json.Marshal(payload)
	if err == nil {
		s.events.OnEvent(string(raw))
	}
}

func (s *WebRTCSession) CreateOffer() (map[string]any, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	offer, err := s.ep.CreateOffer(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":                true,
		"type":              offer.Type.String(),
		"sdp":               offer.SDP,
		"username_fragment": webrtcendpoint.ExtractICEUfrag(offer.SDP),
	}, nil
}

func (s *WebRTCSession) RestartICE() (map[string]any, error) {
	ctx, cancel := context.WithTimeout(s.ctx, webrtcendpoint.DefaultICERestartTimeout)
	defer cancel()
	offer, err := s.ep.RestartICE(ctx)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":                true,
		"type":              offer.Type.String(),
		"sdp":               offer.SDP,
		"username_fragment": webrtcendpoint.ExtractICEUfrag(offer.SDP),
	}, nil
}

func (s *WebRTCSession) AcceptOfferAndCreateAnswer(offerSDP string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
	defer cancel()
	answer, err := s.ep.AcceptOfferAndCreateAnswer(ctx, webrtc.SessionDescription{
		Type: webrtc.SDPTypeOffer,
		SDP:  offerSDP,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":                true,
		"type":              answer.Type.String(),
		"sdp":               answer.SDP,
		"username_fragment": webrtcendpoint.ExtractICEUfrag(answer.SDP),
	}, nil
}

func (s *WebRTCSession) AcceptAnswer(answerSDP string) error {
	return s.ep.AcceptAnswer(webrtc.SessionDescription{
		Type: webrtc.SDPTypeAnswer,
		SDP:  answerSDP,
	})
}

func (s *WebRTCSession) AddRemoteCandidate(cand webrtcendpoint.CandidateEnvelope) error {
	return s.ep.AddRemoteCandidate(cand)
}

func (s *WebRTCSession) RunPreflight(challenge string, timeoutMS int) map[string]any {
	if timeoutMS <= 0 {
		timeoutMS = webrtcDefaultPreflightMS
	}
	if strings.TrimSpace(challenge) == "" {
		challenge = strings.TrimSpace(s.cfg.PreflightChallenge)
	}
	ctx, cancel := context.WithTimeout(s.ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	ev, err := s.ep.RunPreflight(ctx, challenge, 3)
	pair, _ := s.ep.SelectedCandidatePair()
	if err != nil {
		return map[string]any{
			"ok":             false,
			"ready":          false,
			"matched_frames": ev.ChallengeMatchedCount,
			"local_type":     pair.LocalType,
			"remote_type":    pair.RemoteType,
			"error":          err.Error(),
		}
	}
	return map[string]any{
		"ok":             true,
		"ready":          ev.Ready,
		"matched_frames": ev.ChallengeMatchedCount,
		"local_type":     pair.LocalType,
		"remote_type":    pair.RemoteType,
	}
}

func (s *WebRTCSession) PromoteToLiveCall() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("webrtc session closed")
	}
	already := s.pumpActive
	s.pumpActive = true
	s.mu.Unlock()

	s.audio.Flush()
	if s.boundRuntime != nil {
		s.boundRuntime.AttachHostedWebRTCAudio(s.audio)
	}
	s.ep.PromoteToLiveCall()
	if !already {
		if err := s.ep.StartUplinkPump(s.ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *WebRTCSession) PushUplinkPCM(pcm []byte) error {
	if s == nil || s.audio == nil {
		return errors.New("webrtc audio unavailable")
	}
	return s.audio.PushCallerUplinkPCM(pcm)
}

func (s *WebRTCSession) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()

	s.cancel()
	if s.boundRuntime != nil {
		s.boundRuntime.DetachHostedWebRTCAudio(s.audio)
	}
	_ = s.audio.Close()
	if s.ep != nil {
		_ = s.ep.Close()
	}
	if s.dns != nil {
		s.dns.Close()
	}
}
