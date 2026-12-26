//go:build !darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/webrtc/v4"
)

const (
	defaultWebRTCSignalingReadLimit    = 65536
	defaultWebRTCSignalingWriteTimeout = 5 * time.Second
)

var (
	errWebRTCFallbackRecommended    = errors.New("webrtc preflight or transport failed; zero-redial core_wss fallback recommended")
	errWebRTCPeerEncryptionRequired = errors.New("peer_encryption_required forbids fallback to core_wss")
)

// --- Reattachable AudioDevice Wrapper (Zero WASAPI Double-Open on WebRTC -> WSS Fallback) ---

// reattachableAudioDevice wraps one opened desktopmedia.AudioDevice (WASAPI in
// MDD Agent.exe or a fake AudioDevice in tests) so a desktop caller can detach
// from desktopWebRTCCallerMedia and reattach to hostedBrowserMediaClient during
// zero-redial fallback_wss without closing or reopening the OS audio stream.
type reattachableAudioDevice struct {
	inner desktopmedia.AudioDevice

	mu       sync.Mutex
	started  bool
	detached bool
	closed   bool
	onCap    func([]byte)
	onPlay   func([]byte) int
}

func newReattachableAudioDevice(inner desktopmedia.AudioDevice) *reattachableAudioDevice {
	if existing, ok := inner.(*reattachableAudioDevice); ok {
		return existing
	}
	return &reattachableAudioDevice{inner: inner}
}

func (d *reattachableAudioDevice) Start(onCapture func(pcm []byte), onPlayback func(out []byte) int) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return errors.New("reattachable audio device is closed")
	}
	d.onCap = onCapture
	d.onPlay = onPlayback
	d.detached = false
	alreadyStarted := d.started
	if !alreadyStarted {
		d.started = true
	}
	d.mu.Unlock()

	if alreadyStarted {
		return nil
	}
	if err := d.inner.Start(d.dispatchCapture, d.dispatchPlayback); err != nil {
		d.mu.Lock()
		d.started = false
		d.onCap = nil
		d.onPlay = nil
		d.mu.Unlock()
		return err
	}
	return nil
}

func (d *reattachableAudioDevice) dispatchCapture(pcm []byte) {
	d.mu.Lock()
	cb := d.onCap
	d.mu.Unlock()
	if cb != nil {
		cb(pcm)
	}
}

func (d *reattachableAudioDevice) dispatchPlayback(out []byte) int {
	d.mu.Lock()
	cb := d.onPlay
	d.mu.Unlock()
	if cb != nil {
		return cb(out)
	}
	clear(out)
	return len(out)
}

func (d *reattachableAudioDevice) DetachConsumer() {
	d.mu.Lock()
	d.onCap = nil
	d.onPlay = nil
	d.detached = true
	d.mu.Unlock()
}

func (d *reattachableAudioDevice) Stop() error {
	d.mu.Lock()
	if d.detached {
		d.mu.Unlock()
		return nil
	}
	d.onCap = nil
	d.onPlay = nil
	d.mu.Unlock()
	return d.inner.Stop()
}

func (d *reattachableAudioDevice) Close() error {
	d.mu.Lock()
	if d.detached || d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.onCap = nil
	d.onPlay = nil
	d.mu.Unlock()
	return d.inner.Close()
}

func (d *reattachableAudioDevice) ForceClose() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.detached = false
	d.onCap = nil
	d.onPlay = nil
	d.mu.Unlock()
	return d.inner.Close()
}

// --- Resident Go Desktop Caller WebRTC Media Client (Zero WebView2 Ownership!) ---

type desktopAudioDeviceEndpoint struct {
	dev       *reattachableAudioDevice
	rechunker *desktopmedia.Rechunker
	downlink  *desktopmedia.RingBuffer
	uplink    chan []byte
	muted     atomic.Bool
	active    atomic.Bool

	captureCallbacks     atomic.Uint64
	playbackCallbacks    atomic.Uint64
	playedBytes          atomic.Uint64
	uplinkFrames         atomic.Uint64
	uplinkSignalFrames   atomic.Uint64
	downlinkFrames       atomic.Uint64
	downlinkSignalFrames atomic.Uint64
	inputPeak            atomic.Uint32
	outputPeak           atomic.Uint32

	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
	detachOnC atomic.Bool
}

func newDesktopAudioDeviceEndpoint(dev *reattachableAudioDevice) *desktopAudioDeviceEndpoint {
	ctx, cancel := context.WithCancel(context.Background())
	return &desktopAudioDeviceEndpoint{
		dev:       dev,
		rechunker: desktopmedia.NewRechunker(),
		downlink:  desktopmedia.NewRingBuffer(10 * telephony.FrameBytes8kHz),
		uplink:    make(chan []byte, 32),
		ctx:       ctx,
		cancel:    cancel,
	}
}

func (a *desktopAudioDeviceEndpoint) StartDevice() error {
	return a.dev.Start(a.handleCapture, a.handlePlayback)
}

func (a *desktopAudioDeviceEndpoint) handleCapture(pcm []byte) {
	a.captureCallbacks.Add(1)
	if len(pcm) == 0 {
		return
	}
	a.rechunker.Push(pcm, func(frame []byte) {
		if len(frame) != telephony.FrameBytes8kHz || !a.active.Load() {
			return
		}
		var out []byte
		if a.muted.Load() {
			out = hostedSilenceFrame
		} else {
			out = append([]byte(nil), frame...)
		}
		select {
		case a.uplink <- out:
		default:
		}
	})
}

func (a *desktopAudioDeviceEndpoint) handlePlayback(out []byte) int {
	a.playbackCallbacks.Add(1)
	n := a.downlink.Read(out)
	if n > 0 {
		a.playedBytes.Add(uint64(n))
	}
	return n
}

func (a *desktopAudioDeviceEndpoint) Format() telephony.AudioFormat {
	return telephony.PCM8kMono20ms()
}

func (a *desktopAudioDeviceEndpoint) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-a.uplink:
		a.uplinkFrames.Add(1)
		if sig, peak := observeHostedPCMSignal(frame); sig {
			a.uplinkSignalFrames.Add(1)
			a.inputPeak.Store(peak)
		}
		return frame, nil
	case <-a.ctx.Done():
		return nil, errPCMPipeClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *desktopAudioDeviceEndpoint) WriteDownlinkFrame(pcm []byte) error {
	if len(pcm) != telephony.FrameBytes8kHz {
		return telephony.ErrInvalidPCMFrame
	}
	a.downlinkFrames.Add(1)
	if sig, peak := observeHostedPCMSignal(pcm); sig {
		a.downlinkSignalFrames.Add(1)
		a.outputPeak.Store(peak)
	}
	a.downlink.Write(pcm)
	return nil
}

func (a *desktopAudioDeviceEndpoint) Stats() desktopmedia.AudioStats {
	return desktopmedia.AudioStats{
		CaptureCallbacks:     a.captureCallbacks.Load(),
		PlaybackCallbacks:    a.playbackCallbacks.Load(),
		PlayedFrames:         a.playedBytes.Load() / telephony.FrameBytes8kHz,
		UplinkFrames:         a.uplinkFrames.Load(),
		UplinkSignalFrames:   a.uplinkSignalFrames.Load(),
		DownlinkFrames:       a.downlinkFrames.Load(),
		DownlinkSignalFrames: a.downlinkSignalFrames.Load(),
		InputPeak:            a.inputPeak.Load(),
		OutputPeak:           a.outputPeak.Load(),
	}
}

func (a *desktopAudioDeviceEndpoint) Close() error {
	var err error
	a.closeOnce.Do(func() {
		a.cancel()
		if a.detachOnC.Load() {
			a.dev.DetachConsumer()
			return
		}
		err = a.dev.Close()
	})
	return err
}

type desktopWebRTCCallerConfig struct {
	BaseURL                string
	SignalingWSPath        string
	SignalingGrant         string
	SessionCookie          string
	TLSMode                string
	TLSPin                 string
	HTTPClient             *http.Client
	Device                 desktopmedia.AudioDevice
	MediaPrivacyPolicy     telephony.MediaPrivacyPolicy
	PeerEncryptionRequired bool
	ICEServers             []webrtc.ICEServer
	NetGuard               *webrtcNetGuard
	NetOpts                webrtcNetGuardOptions
	ReadyTimeout           time.Duration
	ICERestartTimeout      time.Duration
	OnEvent                func(desktopmedia.Event)
	Now                    func() time.Time
}

// desktopWebRTCCallerMedia implements desktopCallMediaHandle inside resident Go
// (MDD Agent.exe) over /v1/signaling/ws (NO query params, explicit Origin header,
// signaling.auth first frame) + go-runtime/webrtcendpoint bridged directly to
// WASAPI (zero WebView2 ownership — survives WM_CLOSE to msedgewebview2.exe=0!).
type desktopWebRTCCallerMedia struct {
	cfg        desktopWebRTCCallerConfig
	wsURL      string
	origin     string
	httpClient *http.Client
	reattach   *reattachableAudioDevice
	audioEp    *desktopAudioDeviceEndpoint

	mu              sync.Mutex
	socket          *websocket.Conn
	writeMu         sync.Mutex
	ep              *webrtcendpoint.Endpoint
	policy          telephony.MediaPrivacyPolicy
	peerEncRequired bool
	challenge       string
	tier            telephony.TransportTier
	ready           bool
	readyCh         chan struct{}
	doneCh          chan struct{}
	doneOnce        sync.Once
	err             error
	closed          bool
	runCtx          context.Context
	cancel          context.CancelFunc
	preflightActive bool
	iceRestarting   atomic.Bool
	active          atomic.Bool
	pumpStarted     atomic.Bool
}

func resolveSignalingEndpoint(rawBase, wsPath string) (wsURL, origin string, secure bool, err error) {
	parsed, err := url.Parse(strings.TrimSpace(rawBase))
	if err != nil || parsed.Host == "" {
		return "", "", false, errors.New("desktop WebRTC signaling requires a valid BaseURL")
	}
	var wsScheme, originScheme string
	switch strings.ToLower(parsed.Scheme) {
	case "https", "wss":
		wsScheme, originScheme, secure = "wss", "https", true
	case "http", "ws":
		wsScheme, originScheme, secure = "ws", "http", false
	default:
		return "", "", false, errors.New("invalid BaseURL scheme for signaling")
	}
	clean := strings.TrimSpace(wsPath)
	if clean == "" {
		clean = "/v1/signaling/ws"
	}
	// NEVER allow query parameters or fragments on /v1/signaling/ws!
	if clean != "/v1/signaling/ws" || strings.ContainsAny(clean, "?#") {
		return "", "", false, errors.New("signaling path must be /v1/signaling/ws without query parameters")
	}
	return wsScheme + "://" + parsed.Host + clean, originScheme + "://" + parsed.Host, secure, nil
}

func newDesktopWebRTCCallerMedia(cfg desktopWebRTCCallerConfig) (*desktopWebRTCCallerMedia, error) {
	if cfg.Device == nil {
		return nil, errors.New("desktop WebRTC caller media requires an AudioDevice")
	}
	if strings.TrimSpace(cfg.SignalingGrant) == "" {
		return nil, errors.New("desktop WebRTC caller media requires a private signaling_grant")
	}
	wsURL, origin, secure, err := resolveSignalingEndpoint(cfg.BaseURL, cfg.SignalingWSPath)
	if err != nil {
		return nil, err
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		raw := "http://localhost"
		if secure {
			raw = "https://localhost"
		}
		httpClient, _, _, _, err = pintls.NewOriginHTTPClient(raw, cfg.TLSMode, cfg.TLSPin, 10*time.Second)
		if err != nil {
			return nil, err
		}
	}
	if cfg.NetGuard == nil {
		cfg.NetGuard = newPlatformWebRTCNetGuard()
	}
	if cfg.ReadyTimeout <= 0 {
		cfg.ReadyTimeout = defaultWebRTCPreflightTimeout
	}
	if cfg.ICERestartTimeout <= 0 {
		cfg.ICERestartTimeout = webrtcendpoint.DefaultICERestartTimeout
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	policy := cfg.MediaPrivacyPolicy
	if policy == "" {
		policy = telephony.MediaPrivacyDirectAllowed
	}
	reattach := newReattachableAudioDevice(cfg.Device)
	audioEp := newDesktopAudioDeviceEndpoint(reattach)
	return &desktopWebRTCCallerMedia{
		cfg:             cfg,
		wsURL:           wsURL,
		origin:          origin,
		httpClient:      httpClient,
		reattach:        reattach,
		audioEp:         audioEp,
		policy:          policy,
		peerEncRequired: cfg.PeerEncryptionRequired,
		readyCh:         make(chan struct{}),
		doneCh:          make(chan struct{}),
	}, nil
}

func (c *desktopWebRTCCallerMedia) TransportTier() telephony.TransportTier {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tier != "" {
		return c.tier
	}
	if c.policy == telephony.MediaPrivacyRelayOnly {
		return telephony.TransportWebRTCTURN
	}
	return telephony.TransportWebRTCDirect
}

func (c *desktopWebRTCCallerMedia) Start(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return errors.New("desktop WebRTC caller media is closed")
	}
	if c.cancel != nil {
		c.mu.Unlock()
		return errors.New("desktop WebRTC caller media already started")
	}
	runCtx, cancel := context.WithCancel(context.Background())
	c.runCtx = runCtx
	c.cancel = cancel
	c.mu.Unlock()

	if err := c.audioEp.StartDevice(); err != nil {
		c.fail(err)
		_ = c.Close()
		return fmt.Errorf("start audio device: %w", err)
	}

	go c.run(runCtx)

	timer := time.NewTimer(c.cfg.ReadyTimeout)
	defer timer.Stop()
	select {
	case <-c.readyCh:
		return nil
	case <-c.doneCh:
		c.mu.Lock()
		err := c.err
		peerEnc := c.peerEncRequired
		c.mu.Unlock()
		if peerEnc {
			if err != nil {
				return fmt.Errorf("%w: %v", errWebRTCPeerEncryptionRequired, err)
			}
			return errWebRTCPeerEncryptionRequired
		}
		if err != nil {
			return fmt.Errorf("%w: %v", errWebRTCFallbackRecommended, err)
		}
		return errWebRTCFallbackRecommended
	case <-timer.C:
		c.mu.Lock()
		peerEnc := c.peerEncRequired
		c.mu.Unlock()
		if peerEnc {
			c.fail(errWebRTCPeerEncryptionRequired)
			return errWebRTCPeerEncryptionRequired
		}
		c.fail(errWebRTCFallbackRecommended)
		return errWebRTCFallbackRecommended
	case <-ctx.Done():
		_ = c.Close()
		return ctx.Err()
	}
}

func (c *desktopWebRTCCallerMedia) MarkActive() {
	c.active.Store(true)
	c.audioEp.active.Store(true)
	c.mu.Lock()
	ep := c.ep
	runCtx := c.runCtx
	c.mu.Unlock()
	if ep != nil {
		ep.PromoteToLiveCall()
		if runCtx != nil && c.pumpStarted.CompareAndSwap(false, true) {
			_ = ep.StartUplinkPump(runCtx)
		}
	}
	c.emit(desktopmedia.Event{Kind: desktopmedia.EventActive})
}

func (c *desktopWebRTCCallerMedia) SetMuted(muted bool) {
	c.audioEp.muted.Store(muted)
}

func (c *desktopWebRTCCallerMedia) Stats() desktopmedia.AudioStats {
	return c.audioEp.Stats()
}

// CloseTransportOnly tears down ONLY the WebRTC PeerConnection & signaling WS
// while detaching and returning the already-open reattachableAudioDevice for
// zero-redial fallback_wss (never closing the OS WASAPI stream!).
func (c *desktopWebRTCCallerMedia) CloseTransportOnly() desktopmedia.AudioDevice {
	c.audioEp.detachOnC.Store(true)
	_ = c.Close()
	return c.reattach
}

func (c *desktopWebRTCCallerMedia) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	cancel := c.cancel
	sock := c.socket
	ep := c.ep
	c.socket = nil
	c.ep = nil
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sock != nil {
		_ = sock.Close(websocket.StatusNormalClosure, "desktop webrtc closed")
	}
	var epErr error
	if ep != nil {
		epErr = ep.Close()
	} else {
		epErr = c.audioEp.Close()
	}
	c.closeDone()
	return epErr
}

func (c *desktopWebRTCCallerMedia) closeDone() {
	c.doneOnce.Do(func() { close(c.doneCh) })
}

func (c *desktopWebRTCCallerMedia) emit(ev desktopmedia.Event) {
	if c.cfg.OnEvent != nil {
		c.cfg.OnEvent(ev)
	}
}

func (c *desktopWebRTCCallerMedia) fail(err error) {
	c.mu.Lock()
	if c.err == nil {
		c.err = err
	}
	c.mu.Unlock()
	c.emit(desktopmedia.Event{Kind: desktopmedia.EventFailed, Detail: err.Error()})
}

func (c *desktopWebRTCCallerMedia) writeSignalJSON(ctx context.Context, msg any) error {
	raw, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.mu.Lock()
	sock := c.socket
	c.mu.Unlock()
	if sock == nil {
		return errors.New("signaling socket closed")
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	wCtx, cancel := context.WithTimeout(ctx, defaultWebRTCSignalingWriteTimeout)
	defer cancel()
	return sock.Write(wCtx, websocket.MessageText, raw)
}

func (c *desktopWebRTCCallerMedia) run(ctx context.Context) {
	defer c.closeDone()

	headers := make(http.Header)
	// Explicit Origin matching Host is strictly required by Core's /v1/signaling/ws!
	headers.Set("Origin", c.origin)
	if c.cfg.SessionCookie != "" {
		headers.Set("Cookie", "mdd_session="+c.cfg.SessionCookie)
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 8*time.Second)
	sock, resp, err := websocket.Dial(dialCtx, c.wsURL, &websocket.DialOptions{
		HTTPClient:      c.httpClient,
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		if resp != nil {
			c.fail(fmt.Errorf("signaling WS HTTP %d: %w", resp.StatusCode, err))
		} else {
			c.fail(err)
		}
		return
	}
	sock.SetReadLimit(defaultWebRTCSignalingReadLimit)

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		sock.CloseNow()
		return
	}
	c.socket = sock
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.socket == sock {
			c.socket = nil
		}
		c.mu.Unlock()
		sock.CloseNow()
	}()

	// First frame MUST be signaling.auth with private signaling_grant (NEVER in URL!).
	if err := c.writeSignalJSON(ctx, map[string]any{
		"type":    "signaling.auth",
		"version": 1,
		"grant":   c.cfg.SignalingGrant,
	}); err != nil {
		c.fail(fmt.Errorf("send signaling.auth: %w", err))
		return
	}

	// Read signaling.ready.
	readyCtx, cancelReady := context.WithTimeout(ctx, 8*time.Second)
	mt, payload, err := sock.Read(readyCtx)
	cancelReady()
	if err != nil || mt != websocket.MessageText {
		c.fail(fmt.Errorf("read signaling.ready: %v", err))
		return
	}
	var readyMsg struct {
		Type                   string                           `json:"type"`
		Version                int                              `json:"version"`
		FixedOfferer           string                           `json:"fixed_offerer"`
		MediaPrivacyPolicy     string                           `json:"media_privacy_policy"`
		PeerEncryptionRequired bool                             `json:"peer_encryption_required"`
		PreflightChallenge     string                           `json:"preflight_challenge"`
		ICEServers             []agentlink.MediaSignalICEServer `json:"ice_servers"`
	}
	if err := json.Unmarshal(payload, &readyMsg); err != nil || readyMsg.Type != "signaling.ready" || readyMsg.Version != 1 {
		c.fail(errors.New("invalid signaling.ready frame"))
		return
	}

	policy := telephony.MediaPrivacyPolicy(strings.TrimSpace(readyMsg.MediaPrivacyPolicy))
	if policy == "" {
		policy = c.policy
	}
	iceServers := convertAgentLinkICEServers(readyMsg.ICEServers)
	if len(iceServers) == 0 {
		iceServers = c.cfg.ICEServers
	}

	netPolicy := c.cfg.NetGuard.Policy(c.cfg.NetOpts)
	ep, err := webrtcendpoint.New(webrtcendpoint.Config{
		Role:                   "caller",
		MediaPrivacyPolicy:     policy,
		PeerEncryptionRequired: readyMsg.PeerEncryptionRequired || c.peerEncRequired,
		ICEServers:             iceServers,
		NetworkPolicy:          netPolicy,
		Audio:                  c.audioEp,
		PreflightChallenge:     readyMsg.PreflightChallenge,
		Now:                    c.cfg.Now,
		OnLocalCandidate: func(cand webrtcendpoint.CandidateEnvelope) {
			_ = c.writeSignalJSON(ctx, map[string]any{
				"type":              "signaling.message",
				"version":           1,
				"kind":              string(agentlink.MediaSignalICECandidate),
				"candidate":         cand.Candidate,
				"sdp_mid":           cand.SDPMid,
				"sdp_mline_index":   cand.SDPMLineIndex,
				"username_fragment": cand.UsernameFragment,
			})
		},
		OnConnectionState: func(st webrtc.PeerConnectionState) {
			switch st {
			case webrtc.PeerConnectionStateDisconnected:
				if c.active.Load() && c.iceRestarting.CompareAndSwap(false, true) {
					c.emit(desktopmedia.Event{Kind: desktopmedia.EventReconnecting, Detail: "webrtc_ice_restart"})
					go func() {
						defer c.iceRestarting.Store(false)
						_ = c.writeSignalJSON(ctx, map[string]any{
							"type":    "signaling.message",
							"version": 1,
							"kind":    string(agentlink.MediaSignalICERestart),
							"reason":  "caller_ice_disconnected",
						})
						waitCtx, cancel := context.WithTimeout(ctx, c.cfg.ICERestartTimeout)
						defer cancel()
						c.mu.Lock()
						curEp := c.ep
						c.mu.Unlock()
						if curEp != nil && curEp.WaitConnected(waitCtx) == nil {
							c.emit(desktopmedia.Event{Kind: desktopmedia.EventReconnected, Purpose: "call"})
						}
					}()
				}
			case webrtc.PeerConnectionStateFailed:
				c.fail(errors.New("webrtc peer connection failed"))
			}
		},
	})
	if err != nil {
		c.fail(err)
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = ep.Close()
		return
	}
	c.ep = ep
	c.policy = policy
	c.peerEncRequired = readyMsg.PeerEncryptionRequired || c.peerEncRequired
	c.challenge = readyMsg.PreflightChallenge
	c.mu.Unlock()
	c.emit(desktopmedia.Event{Kind: desktopmedia.EventClaimed})

	// Signaling receive loop: host is fixed offerer!
	for {
		mt, raw, err := sock.Read(ctx)
		if err != nil {
			if ctx.Err() == nil && !c.ready {
				c.fail(err)
			}
			return
		}
		if mt != websocket.MessageText {
			c.fail(errors.New("signaling expects JSON text frames"))
			return
		}
		var msg struct {
			Type             string `json:"type"`
			Version          int    `json:"version"`
			Kind             string `json:"kind"`
			Code             string `json:"code"`
			SDP              string `json:"sdp"`
			Candidate        string `json:"candidate"`
			SDPMid           string `json:"sdp_mid"`
			SDPMLineIndex    uint16 `json:"sdp_mline_index"`
			UsernameFragment string `json:"username_fragment"`
			PreflightReady   bool   `json:"preflight_ready"`
			Reason           string `json:"reason"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.Type {
		case "signaling.error":
			if msg.Code == "peer_encryption_required" {
				c.mu.Lock()
				c.peerEncRequired = true
				c.mu.Unlock()
				c.fail(errWebRTCPeerEncryptionRequired)
				return
			}
			if !c.ready {
				c.fail(fmt.Errorf("signaling error: %s", msg.Code))
				return
			}

		case "signaling.fallback":
			c.fail(errWebRTCFallbackRecommended)
			return

		case "signaling.message":
			switch agentlink.MediaSignalKind(msg.Kind) {
			case agentlink.MediaSignalOffer:
				ansCtx, cancelAns := context.WithTimeout(ctx, 5*time.Second)
				answer, ansErr := ep.AcceptOfferAndCreateAnswer(ansCtx, webrtc.SessionDescription{
					Type: webrtc.SDPTypeOffer,
					SDP:  msg.SDP,
				})
				cancelAns()
				if ansErr != nil {
					if !c.ready {
						c.fail(ansErr)
						return
					}
					continue
				}
				if err := c.writeSignalJSON(ctx, map[string]any{
					"type":    "signaling.message",
					"version": 1,
					"kind":    string(agentlink.MediaSignalAnswer),
					"sdp":     answer.SDP,
				}); err != nil {
					if !c.ready {
						c.fail(err)
						return
					}
					continue
				}
				c.maybeStartCallerPreflight(ctx, ep)

			case agentlink.MediaSignalICECandidate:
				_ = ep.AddRemoteCandidate(webrtcendpoint.CandidateEnvelope{
					Candidate:        msg.Candidate,
					SDPMid:           msg.SDPMid,
					SDPMLineIndex:    msg.SDPMLineIndex,
					UsernameFragment: msg.UsernameFragment,
				})

			case agentlink.MediaSignalTerminate:
				if !c.ready {
					c.fail(fmt.Errorf("host terminated webrtc signaling: %s", msg.Reason))
				}
				return
			}
		}
	}
}

func (c *desktopWebRTCCallerMedia) maybeStartCallerPreflight(ctx context.Context, ep *webrtcendpoint.Endpoint) {
	c.mu.Lock()
	if c.preflightActive || c.ready || c.closed {
		c.mu.Unlock()
		return
	}
	c.preflightActive = true
	challenge := c.challenge
	policy := c.policy
	c.mu.Unlock()

	go func() {
		pfCtx, cancel := context.WithTimeout(ctx, c.cfg.ReadyTimeout)
		defer cancel()
		ev, err := ep.RunPreflight(pfCtx, challenge, 3)
		if err != nil || !ev.Ready {
			c.fail(fmt.Errorf("webrtc M55 preflight failed: %v", err))
			return
		}
		tier := classifyWebRTCTransportTier(policy, ev.SelectedLocalType, ev.SelectedRemoteType)
		_ = c.writeSignalJSON(ctx, map[string]any{
			"type":                 "signaling.message",
			"version":              1,
			"kind":                 string(agentlink.MediaSignalPreflightEvidence),
			"preflight_ready":      true,
			"selected_local_type":  ev.SelectedLocalType,
			"selected_remote_type": ev.SelectedRemoteType,
			"transport_tier":       string(tier),
		})
		c.mu.Lock()
		c.tier = tier
		already := c.ready
		c.ready = true
		c.mu.Unlock()
		if !already {
			close(c.readyCh)
			c.emit(desktopmedia.Event{Kind: desktopmedia.EventReady})
		}
	}()
}
