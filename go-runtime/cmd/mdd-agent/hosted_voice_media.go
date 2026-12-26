package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/call"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/messaging"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/vowifi"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	hostedAgentMediaAckMaxBytes = 4096
	hostedAgentMediaAckTimeout  = 10 * time.Second
	hostedPipeAcceptTimeout     = 12 * time.Second
	hostedVoiceWatchdogTick     = 250 * time.Millisecond
)

// localHostedMediaPipeOffer carries ONLY the per-call local named-pipe
// coordinates from Session-0 to interactive MDD Agent.exe during prepare_media.
// Neither Agent Bearer tokens nor Core X-MDD-Media-Token ever appear here.
type localHostedMediaPipeOffer struct {
	MediaSessionID  string                `json:"media_session_id"`
	PipeName        string                `json:"pipe_name"`
	PipeSecretHex   string                `json:"pipe_secret_hex"`
	CanaryChallenge string                `json:"canary_challenge"`
	AudioFormat     telephony.AudioFormat `json:"audio_format"`
}

// --- Session-0 /v1/agent/media/ws <-> Per-Call Binary PCM Pipe Manager ---

type hostedSessionMediaConfig struct {
	ServerURL  string
	Token      string
	AgentID    string
	HTTPClient *http.Client
	// PipeListen optionally overrides the per-call binary pipe listener (defaults
	// to Windows per-SID listenHostedPCMNamedPipe in production; tests inject
	// 127.0.0.1 TCP or in-memory listeners for portable -race verification).
	PipeListen func(sessionID, callerSID string) (pipeName string, listener net.Listener, err error)
}

type hostedSessionMediaRelay struct {
	mediaSessionID string
	callID         string
	pipeName       string
	pipeSecret     []byte
	pipeServer     *hostedPCMPipeServer
	socket         *websocket.Conn
	cancel         context.CancelFunc
	done           chan struct{}
	closeOnce      sync.Once
}

func (r *hostedSessionMediaRelay) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		if r.socket != nil {
			r.socket.CloseNow()
		}
		if r.pipeServer != nil {
			_ = r.pipeServer.Close()
		}
		if r.done != nil {
			<-r.done
		}
	})
}

type hostedSessionMediaManager struct {
	mu       sync.Mutex
	cfg      hostedSessionMediaConfig
	relays   map[string]*hostedSessionMediaRelay // mediaSessionID -> active relay
	byCallID map[string]string                   // callID -> mediaSessionID
	closed   bool
}

func newHostedSessionMediaManager(cfg hostedSessionMediaConfig) *hostedSessionMediaManager {
	return &hostedSessionMediaManager{
		cfg:      cfg,
		relays:   make(map[string]*hostedSessionMediaRelay),
		byCallID: make(map[string]string),
	}
}

func (m *hostedSessionMediaManager) UpdateConfig(cfg hostedSessionMediaConfig) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
}

func deriveAgentMediaWSURL(serverURL string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("invalid Agent ServerURL for media WSS")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "wss":
		parsed.Scheme = "wss"
	case "http", "ws":
		parsed.Scheme = "ws"
	default:
		return "", errors.New("unsupported Agent ServerURL scheme for media WSS")
	}
	if strings.HasSuffix(parsed.Path, "/v1/agent/ws") {
		parsed.Path = strings.TrimSuffix(parsed.Path, "/v1/agent/ws") + "/v1/agent/media/ws"
	} else {
		parsed.Path = strings.TrimRight(parsed.Path, "/") + "/v1/agent/media/ws"
	}
	return parsed.String(), nil
}

func validAgentMediaReadyAck(payload []byte, sessionID string) bool {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	var ack struct {
		Type      string `json:"type"`
		Version   int    `json:"version"`
		SessionID string `json:"session_id"`
	}
	if dec.Decode(&ack) != nil || dec.Decode(&struct{}{}) != io.EOF {
		return false
	}
	return ack.Type == "agent.media.ready" && ack.Version == 1 && ack.SessionID == sessionID
}

type preparedSessionPipe struct {
	mediaSessionID string
	callID         string
	pipeName       string
	secret         []byte
	secretHex      string
	listener       net.Listener
	acceptCh       chan pipeAcceptOutcome
	cancelAccept   context.CancelFunc
}

type pipeAcceptOutcome struct {
	server *hostedPCMPipeServer
	err    error
}

// StartPreparePipe opens a single-use per-call binary PCM pipe listener scoped
// to callerSID and begins accepting the interactive MDD Agent.exe connection in
// parallel with forwarding the token-free prepare_media request.
func (m *hostedSessionMediaManager) StartPreparePipe(req agentlink.TelephonyRequest, callerSID string) (*preparedSessionPipe, localHostedMediaPipeOffer, error) {
	if m == nil {
		return nil, localHostedMediaPipeOffer{}, errors.New("hosted session media manager unavailable")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, localHostedMediaPipeOffer{}, errors.New("hosted session media manager closed")
	}
	listenHook := m.cfg.PipeListen
	m.mu.Unlock()

	relayFmt := telephony.PCM8kMono20ms()
	if req.AudioFormat != nil {
		if err := telephony.ValidateHostedRelayFormat(*req.AudioFormat); err != nil {
			return nil, localHostedMediaPipeOffer{}, err
		}
		relayFmt = *req.AudioFormat
	}

	secret, secretHex, err := generatePCMPipeSecret()
	if err != nil {
		return nil, localHostedMediaPipeOffer{}, err
	}

	var pipeName string
	var listener net.Listener
	if listenHook != nil {
		pipeName, listener, err = listenHook(req.MediaSessionID, callerSID)
	} else {
		pipeName = `\\.\pipe\MDD.Agent.Media.` + newHostedRandomToken("pcm")
		listener, err = defaultHostedPCMPipeListen(pipeName, callerSID)
	}
	if err != nil {
		return nil, localHostedMediaPipeOffer{}, err
	}

	acceptCtx, cancelAccept := context.WithTimeout(context.Background(), hostedPipeAcceptTimeout)
	acceptCh := make(chan pipeAcceptOutcome, 1)
	go func() {
		srv, accErr := acceptHostedPCMPipeServer(acceptCtx, listener, secret, 1)
		acceptCh <- pipeAcceptOutcome{server: srv, err: accErr}
	}()

	prep := &preparedSessionPipe{
		mediaSessionID: req.MediaSessionID,
		callID:         req.CallID,
		pipeName:       pipeName,
		secret:         secret,
		secretHex:      secretHex,
		listener:       listener,
		acceptCh:       acceptCh,
		cancelAccept:   cancelAccept,
	}
	offer := localHostedMediaPipeOffer{
		MediaSessionID:  req.MediaSessionID,
		PipeName:        pipeName,
		PipeSecretHex:   secretHex,
		CanaryChallenge: req.CanaryChallenge,
		AudioFormat:     relayFmt,
	}
	return prep, offer, nil
}

func (p *preparedSessionPipe) Abort() {
	if p == nil {
		return
	}
	if p.cancelAccept != nil {
		p.cancelAccept()
	}
	if p.listener != nil {
		_ = p.listener.Close()
	}
	select {
	case res := <-p.acceptCh:
		if res.server != nil {
			_ = res.server.Close()
		}
	default:
	}
}

// CompletePrepare dials Core's /v1/agent/media/ws using Session-0's Agent
// Bearer token and Core's private media_token, verifies strict agent.media.ready
// ACK, awaits the interactive binary PCM pipe handshake, verifies pipe canary,
// and starts the duplex 320B PCM bridge.
func (m *hostedSessionMediaManager) CompletePrepare(
	ctx context.Context,
	prep *preparedSessionPipe,
	processGeneration string,
	mediaToken string,
	canaryChallenge string,
) error {
	if m == nil || prep == nil {
		return errors.New("invalid hosted media preparation state")
	}
	var pipeServer *hostedPCMPipeServer
	select {
	case res := <-prep.acceptCh:
		if prep.cancelAccept != nil {
			prep.cancelAccept()
		}
		if res.err != nil {
			return fmt.Errorf("interactive pcm pipe attach failed: %w", res.err)
		}
		pipeServer = res.server
	case <-ctx.Done():
		prep.Abort()
		return ctx.Err()
	}

	// Verify per-call binary PCM pipe canary before dialing Core media WSS.
	if strings.TrimSpace(canaryChallenge) != "" {
		canaryCtx, canaryCancel := context.WithTimeout(ctx, 5*time.Second)
		err := pipeServer.RunCanary(canaryCtx, []byte(canaryChallenge))
		canaryCancel()
		if err != nil {
			_ = pipeServer.Close()
			return fmt.Errorf("interactive pcm pipe canary failed: %w", err)
		}
	}

	m.mu.Lock()
	cfg := m.cfg
	closed := m.closed
	m.mu.Unlock()
	if closed {
		_ = pipeServer.Close()
		return errors.New("hosted session media manager closed")
	}

	wsURL, err := deriveAgentMediaWSURL(cfg.ServerURL)
	if err != nil {
		_ = pipeServer.Close()
		return err
	}
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+cfg.Token)
	headers.Set("X-MDD-Agent-ID", cfg.AgentID)
	headers.Set("X-MDD-Agent-Generation", processGeneration)
	headers.Set("X-MDD-Media-Session", prep.mediaSessionID)
	headers.Set("X-MDD-Media-Token", mediaToken)

	dialCtx, dialCancel := context.WithTimeout(ctx, hostedAgentMediaAckTimeout)
	socket, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient:      cfg.HTTPClient,
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	dialCancel()
	if err != nil {
		_ = pipeServer.Close()
		if resp != nil {
			return fmt.Errorf("connect /v1/agent/media/ws HTTP %d: %w", resp.StatusCode, err)
		}
		return fmt.Errorf("connect /v1/agent/media/ws: %w", err)
	}

	ackCtx, ackCancel := context.WithTimeout(ctx, hostedAgentMediaAckTimeout)
	msgType, ackPayload, err := socket.Read(ackCtx)
	ackCancel()
	if err != nil || msgType != websocket.MessageText || len(ackPayload) > hostedAgentMediaAckMaxBytes || !validAgentMediaReadyAck(ackPayload, prep.mediaSessionID) {
		_ = socket.Close(websocket.StatusPolicyViolation, "invalid media acknowledgement")
		_ = pipeServer.Close()
		return errors.New("Core did not acknowledge exact agent.media.ready session")
	}
	socket.SetReadLimit(telephony.FrameBytes8kHz)

	bridgeCtx, cancel := context.WithCancel(context.Background())
	relay := &hostedSessionMediaRelay{
		mediaSessionID: prep.mediaSessionID,
		callID:         prep.callID,
		pipeName:       prep.pipeName,
		pipeSecret:     prep.secret,
		pipeServer:     pipeServer,
		socket:         socket,
		cancel:         cancel,
		done:           make(chan struct{}),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		socket.CloseNow()
		_ = pipeServer.Close()
		return errors.New("hosted session media manager closed")
	}
	if prev := m.relays[prep.mediaSessionID]; prev != nil {
		delete(m.relays, prep.mediaSessionID)
		go prev.Close()
	}
	m.relays[prep.mediaSessionID] = relay
	if prep.callID != "" {
		m.byCallID[prep.callID] = prep.mediaSessionID
	}
	m.mu.Unlock()

	go m.runBridge(bridgeCtx, relay)
	return nil
}

func (m *hostedSessionMediaManager) runBridge(ctx context.Context, relay *hostedSessionMediaRelay) {
	defer close(relay.done)
	defer func() {
		relay.socket.CloseNow()
		_ = relay.pipeServer.Close()
		m.mu.Lock()
		if m.relays[relay.mediaSessionID] == relay {
			delete(m.relays, relay.mediaSessionID)
		}
		if relay.callID != "" && m.byCallID[relay.callID] == relay.mediaSessionID {
			delete(m.byCallID, relay.callID)
		}
		m.mu.Unlock()
	}()

	errCh := make(chan error, 2)
	// Pump 1: Core /v1/agent/media/ws -> Session-0 -> binary PCM pipe -> interactive host.
	go func() {
		for {
			msgType, payload, err := relay.socket.Read(ctx)
			if err != nil {
				errCh <- err
				return
			}
			if msgType != websocket.MessageBinary || len(payload) != telephony.FrameBytes8kHz {
				errCh <- errors.New("invalid 320B PCM frame from Core media WSS")
				return
			}
			if err := relay.pipeServer.WriteUplinkFrame(payload); err != nil {
				errCh <- err
				return
			}
		}
	}()
	// Pump 2: Interactive host -> binary PCM pipe -> Session-0 -> Core /v1/agent/media/ws.
	go func() {
		for {
			frame, err := relay.pipeServer.ReadDownlinkFrame(ctx)
			if err != nil {
				errCh <- err
				return
			}
			if len(frame) != telephony.FrameBytes8kHz {
				continue
			}
			if err := relay.socket.Write(ctx, websocket.MessageBinary, frame); err != nil {
				errCh <- err
				return
			}
		}
	}()

	select {
	case <-errCh:
	case <-ctx.Done():
	case <-relay.pipeServer.Done():
	}
	relay.cancel()
	relay.socket.CloseNow()
	_ = relay.pipeServer.Close()
	<-errCh
}

// FlushForLiveCall binds callID to mediaSessionID and triggers a bilateral PCM
// pipe flush + epoch advance right before dispatching live dial/answer.
func (m *hostedSessionMediaManager) FlushForLiveCall(mediaSessionID, callID string) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	relay := m.relays[strings.TrimSpace(mediaSessionID)]
	if relay != nil && strings.TrimSpace(callID) != "" {
		relay.callID = strings.TrimSpace(callID)
		m.byCallID[relay.callID] = relay.mediaSessionID
	}
	m.mu.Unlock()
	if relay == nil {
		return errors.New("hosted media session not prepared")
	}
	return relay.pipeServer.SendFlush(0)
}

func (m *hostedSessionMediaManager) StopSession(mediaSessionID, callID string) {
	if m == nil {
		return
	}
	var target *hostedSessionMediaRelay
	m.mu.Lock()
	id := strings.TrimSpace(mediaSessionID)
	if id == "" && strings.TrimSpace(callID) != "" {
		id = m.byCallID[strings.TrimSpace(callID)]
	}
	if id != "" {
		target = m.relays[id]
		delete(m.relays, id)
	}
	if strings.TrimSpace(callID) != "" {
		delete(m.byCallID, strings.TrimSpace(callID))
	}
	m.mu.Unlock()
	if target != nil {
		target.Close()
	}
}

func (m *hostedSessionMediaManager) CloseAll() {
	if m == nil {
		return
	}
	m.mu.Lock()
	relays := make([]*hostedSessionMediaRelay, 0, len(m.relays))
	for id, r := range m.relays {
		relays = append(relays, r)
		delete(m.relays, id)
	}
	m.byCallID = make(map[string]string)
	m.mu.Unlock()
	for _, r := range relays {
		r.Close()
	}
}

// --- Interactive Host Voice Controller (clientcore/call + callsafety) ---

// hostedVoiceCarrier abstracts the local VoWiFi carrier leg (implemented by
// localVoWiFiManager on Windows and fake carrier doubles in portable -race tests).
type hostedVoiceCarrier interface {
	DialHosted(ctx context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.DialResult, error)
	AnswerHosted(ctx context.Context, req agentlink.TelephonyRequest, ep telephony.AudioEndpoint) (telephony.AnswerResult, error)
	RejectHosted(ctx context.Context, req agentlink.TelephonyRequest) error
	HangupHosted(ctx context.Context, lineID, callID, reason string) (endingUnknown bool, err error)
	DTMFHosted(ctx context.Context, lineID, callID, signal string, durationMS int) error
	ProbeCarrierIdle(ctx context.Context, lineID string) (callsafety.CarrierProbeStatus, error)
	ResetScopedCallHandle(ctx context.Context, lineID, callID string) (idleVerified bool, err error)
}

type hostedVoiceControllerConfig struct {
	Carrier           hostedVoiceCarrier
	DialPipe          func(ctx context.Context, pipeName string) (net.Conn, error)
	EmitEvent         func(ev agentlink.TelephonyEvent)
	Guard             callsafety.HostLeaseGuard
	Reconciler        callsafety.QuarantineReconciler
	TickInterval      time.Duration
	Now               func() time.Time
	OnQuarantineDelta func()
}

type hostedPreparedEndpoint struct {
	mediaSessionID string
	lineID         string
	cardID         string
	callID         string
	fence          agentlink.TelephonyExecutionFence
	endpoint       *hostedPCMPipeEndpoint
	switchable     *hostedSwitchableAudioEndpoint
}

type hostedVoiceLineRecord struct {
	lineID          string
	cardID          string
	providerKind    string
	fence           agentlink.TelephonyExecutionFence
	state           call.LeaseState
	activeMedia     string // mediaSessionID bound to active call
	lastPeerMediaAt time.Time
}

// hostedVoiceController runs inside the interactive host process and enforces:
//   - headless pre-admission canary echo & bilateral flush on hostedPCMPipeEndpoint;
//   - switchable headless DTLS-SRTP G.711 WebRTC <-> PCM pipe audio (zero WASAPI,
//     zero-redial fallback_wss);
//   - atomic local-vs-remote incoming SIP election via clientcore/call.Reduce;
//   - independent interactive-side callsafety.HostLeaseGuard (15s physical hangup
//     even if Session-0 or the PCM pipe dies);
//   - bounded 3s probe / 45s hard-ceiling callsafety.QuarantineReconciler anchored
//     at peerLostAt (EnterFromPeerLoss) with real carrier-idle probing and scoped
//     call-handle reset.
type hostedVoiceController struct {
	cfg hostedVoiceControllerConfig

	mu       sync.Mutex
	lines    map[string]*hostedVoiceLineRecord  // lineID -> lease/quarantine state
	prepared map[string]*hostedPreparedEndpoint // mediaSessionID -> prepared endpoint(s)
	webrtc   *hostedWebRTCHostManager
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	started  bool
	closed   bool
}

func newHostedVoiceController(cfg hostedVoiceControllerConfig) *hostedVoiceController {
	if cfg.Guard.LeaseTTL <= 0 {
		cfg.Guard = callsafety.NewHostLeaseGuard()
	}
	if cfg.Reconciler.ProbeInterval <= 0 {
		cfg.Reconciler = callsafety.NewQuarantineReconciler()
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = hostedVoiceWatchdogTick
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	return &hostedVoiceController{
		cfg:      cfg,
		lines:    make(map[string]*hostedVoiceLineRecord),
		prepared: make(map[string]*hostedPreparedEndpoint),
	}
}

func (v *hostedVoiceController) now() time.Time {
	return v.cfg.Now().UTC()
}

func (v *hostedVoiceController) Start(parent context.Context) {
	if v == nil {
		return
	}
	v.mu.Lock()
	if v.started || v.closed {
		v.mu.Unlock()
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	v.ctx, v.cancel = context.WithCancel(parent)
	v.started = true
	v.wg.Add(1)
	v.mu.Unlock()
	go v.watchdogLoop()
}

func (v *hostedVoiceController) SetWebRTCHostManager(mgr *hostedWebRTCHostManager) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.webrtc = mgr
	v.mu.Unlock()
}

// EnsureSwitchableEndpoint returns or initializes the headless
// hostedSwitchableAudioEndpoint for mediaSessionID so prepare_webrtc and
// prepare_media share the exact same switchable helper audio path.
func (v *hostedVoiceController) EnsureSwitchableEndpoint(mediaSessionID, lineID, cardID, callID string, fence agentlink.TelephonyExecutionFence) *hostedSwitchableAudioEndpoint {
	if v == nil || strings.TrimSpace(mediaSessionID) == "" {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil
	}
	prep := v.prepared[mediaSessionID]
	if prep == nil {
		sw := newHostedSwitchableAudioEndpoint(nil, hostedAudioModeWebRTC, func(at time.Time) {
			v.recordLivePeerMediaAt(lineID, callID, at)
		})
		prep = &hostedPreparedEndpoint{
			mediaSessionID: mediaSessionID,
			lineID:         lineID,
			cardID:         cardID,
			callID:         callID,
			fence:          fence,
			switchable:     sw,
		}
		v.prepared[mediaSessionID] = prep
	} else {
		if callID != "" && prep.callID == "" {
			prep.callID = callID
		}
		if prep.switchable == nil {
			prep.switchable = newHostedSwitchableAudioEndpoint(prep.endpoint, hostedAudioModeWebRTC, func(at time.Time) {
				v.recordLivePeerMediaAt(lineID, firstNonEmptyHosted(callID, prep.callID), at)
			})
		}
	}
	v.getOrCreateLineLocked(lineID, cardID, fence)
	return prep.switchable
}

// SwitchSessionToPipe switches an active or prepared hosted call seamlessly
// from WebRTC back to Session-0's binary PCM pipe without redialing the carrier.
func (v *hostedVoiceController) SwitchSessionToPipe(callID, mediaSessionID string) error {
	if v == nil {
		return errors.New("hosted voice controller unavailable")
	}
	v.mu.Lock()
	var sw *hostedSwitchableAudioEndpoint
	if mediaSessionID != "" {
		if prep := v.prepared[mediaSessionID]; prep != nil {
			sw = prep.switchable
		}
	}
	if sw == nil && callID != "" {
		for _, prep := range v.prepared {
			if prep != nil && prep.callID == callID {
				sw = prep.switchable
				break
			}
		}
	}
	v.mu.Unlock()
	if sw == nil {
		return errors.New("switchable hosted audio session not found")
	}
	return sw.SwitchToPipe()
}

func (v *hostedVoiceController) Close() {
	if v == nil {
		return
	}
	v.mu.Lock()
	if v.closed {
		v.mu.Unlock()
		return
	}
	v.closed = true
	cancel := v.cancel
	webrtcMgr := v.webrtc
	v.webrtc = nil
	toClose := make([]io.Closer, 0, len(v.prepared))
	for id, p := range v.prepared {
		if p != nil {
			if p.switchable != nil {
				toClose = append(toClose, p.switchable)
			} else if p.endpoint != nil {
				toClose = append(toClose, p.endpoint)
			}
		}
		delete(v.prepared, id)
	}
	v.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if webrtcMgr != nil {
		webrtcMgr.Close()
	}
	for _, c := range toClose {
		_ = c.Close()
	}
	v.wg.Wait()
}

func (v *hostedVoiceController) getOrCreateLineLocked(lineID, cardID string, fence agentlink.TelephonyExecutionFence) *hostedVoiceLineRecord {
	rec := v.lines[lineID]
	if rec == nil {
		rec = &hostedVoiceLineRecord{
			lineID:       lineID,
			cardID:       cardID,
			providerKind: string(telephony.ProviderWindowsLocalVoWiFi),
			fence:        fence,
			state:        call.NewLeaseState(lineID, fence.AgentID, fence.ProcessGeneration, fence.RuntimeID, fence.RuntimeGeneration),
		}
		v.lines[lineID] = rec
	} else {
		if cardID != "" {
			rec.cardID = cardID
		}
		if fence.AgentID != "" {
			rec.fence = fence
			rec.state.AgentID = fence.AgentID
			rec.state.ProcessGeneration = fence.ProcessGeneration
			rec.state.RuntimeID = fence.RuntimeID
			rec.state.RuntimeGeneration = fence.RuntimeGeneration
		}
	}
	return rec
}

func (v *hostedVoiceController) IsLineQuarantined(lineID string) bool {
	if v == nil {
		return false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	rec := v.lines[strings.TrimSpace(lineID)]
	return rec != nil && rec.state.Quarantine != nil && rec.state.Quarantine.LineStatus != callsafety.Ready
}

func (v *hostedVoiceController) emitCallEvent(rec *hostedVoiceLineRecord, kind agentlink.TelephonyEventKind, callID, incomingEventID, caller, callee, callState, diagCode string, reconciled bool) {
	if v == nil || v.cfg.EmitEvent == nil || rec == nil {
		return
	}
	if rec.fence.AgentID == "" || rec.fence.RuntimeID == "" || rec.cardID == "" {
		return
	}
	fence := rec.fence
	if fence.CardID == "" {
		fence.CardID = rec.cardID
	}
	if fence.PublicationRevision == 0 {
		fence.PublicationRevision = 1
	}
	lineID := rec.lineID
	if canonical, err := hosted.CanonicalLineID(rec.cardID); err == nil {
		lineID = canonical
	}
	ev := agentlink.TelephonyEvent{
		SchemaVersion:    agentlink.SchemaVersion,
		OriginEventID:    newHostedRandomToken("vev"),
		OriginProducerID: "win-local-vowifi",
		Kind:             kind,
		LineID:           lineID,
		CardID:           rec.cardID,
		ProviderKind:     firstNonEmptyHosted(rec.providerKind, string(telephony.ProviderWindowsLocalVoWiFi)),
		Fence:            fence,
		ObservedAt:       v.now(),
		CallID:           callID,
		IncomingEventID:  incomingEventID,
		Caller:           caller,
		Callee:           callee,
		CallState:        callState,
		DiagnosticCode:   diagCode,
		Reconciled:       reconciled,
	}
	v.cfg.EmitEvent(ev)
}

// ObserveIncomingRinging registers a host-observed SIP incoming ring in the
// atomic call.LeaseState reducer and emits TelephonyEventIncomingCall to Core.
func (v *hostedVoiceController) ObserveIncomingRinging(lineID, cardID string, fence agentlink.TelephonyExecutionFence, callID, incomingEventID, caller string) {
	if v == nil {
		return
	}
	if strings.TrimSpace(incomingEventID) == "" {
		incomingEventID = callID
	}
	now := v.now()
	v.mu.Lock()
	rec := v.getOrCreateLineLocked(lineID, cardID, fence)
	nextState, dir := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
		Kind:            call.EventIncomingRinging,
		CallID:          callID,
		IncomingEventID: incomingEventID,
	}, now)
	rec.state = nextState
	recCopy := *rec
	v.mu.Unlock()
	if dir.Reason == "incoming_ringing" {
		v.emitCallEvent(&recCopy, agentlink.TelephonyEventIncomingCall, callID, incomingEventID, caller, "", "ringing_in", "", false)
	}
}

// TryClaimLocalIncoming performs atomic local-vs-remote SIP election when the
// physical local user answers an incoming call on the hosting machine. If the
// local user wins, it immediately emits answered_elsewhere to Core so any
// remote browser/desktop claimant stops ringing and never hangs up the local call.
func (v *hostedVoiceController) TryClaimLocalIncoming(lineID, cardID string, fence agentlink.TelephonyExecutionFence, callID, incomingEventID string) (bool, telephony.AnswerOutcomeCode) {
	if v == nil {
		return true, telephony.AnswerOutcomeAccepted
	}
	if strings.TrimSpace(incomingEventID) == "" {
		incomingEventID = callID
	}
	now := v.now()
	v.mu.Lock()
	rec := v.getOrCreateLineLocked(lineID, cardID, fence)
	// Ensure incoming ring is registered if local UI received it slightly before publish.
	if rec.state.ActiveLease == nil && rec.state.IncomingCallID == "" {
		rec.state, _ = call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:            call.EventIncomingRinging,
			CallID:          callID,
			IncomingEventID: incomingEventID,
		}, now)
	}
	nextState, dir := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
		Kind:            call.EventAnswerRequested,
		CallID:          callID,
		OperationID:     newHostedRandomToken("local-ans"),
		IncomingEventID: incomingEventID,
		OwnerScope:      callsafety.OwnerScopeLocalUser,
	}, now)
	rec.state = nextState
	recCopy := *rec
	v.mu.Unlock()

	if dir.Admitted {
		v.emitCallEvent(&recCopy, agentlink.TelephonyEventCallStateChanged, callID, incomingEventID, "", "", "answered_elsewhere", "local_user_answered", false)
		return true, telephony.AnswerOutcomeAccepted
	}
	return false, dir.AnswerCode
}

// ObserveCarrierConnected transitions a dialing/ringing call lease to active
// (stamping ActivatedAt so a 40s-ringing call never triggers false immediate
// media-silence hangup) and notifies Core.
func (v *hostedVoiceController) ObserveCarrierConnected(lineID, callID string) {
	if v == nil {
		return
	}
	now := v.now()
	v.mu.Lock()
	rec := v.lines[lineID]
	if rec == nil {
		v.mu.Unlock()
		return
	}
	nextState, _ := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
		Kind:   call.EventCallConnected,
		CallID: callID,
	}, now)
	rec.state = nextState
	isRemote := rec.state.ActiveLease != nil && rec.state.ActiveLease.OwnerScope == callsafety.OwnerScopeRemoteCore
	recCopy := *rec
	v.mu.Unlock()
	if isRemote {
		v.emitCallEvent(&recCopy, agentlink.TelephonyEventCallStateChanged, callID, "", "", "", "active", "", false)
	}
}

// ObserveCarrierTerminated notifies the lease reducer that the carrier leg
// confirmed clean termination (or remote BYE / missed / rejected).
func (v *hostedVoiceController) ObserveCarrierTerminated(lineID, callID, incomingEventID, callState, diagCode string) {
	if v == nil {
		return
	}
	now := v.now()
	var toClose io.Closer
	var mediaID string
	var webrtcMgr *hostedWebRTCHostManager
	v.mu.Lock()
	rec := v.lines[lineID]
	if rec == nil {
		v.mu.Unlock()
		return
	}
	webrtcMgr = v.webrtc
	if rec.activeMedia != "" {
		mediaID = rec.activeMedia
		if prep := v.prepared[rec.activeMedia]; prep != nil {
			if prep.switchable != nil {
				toClose = prep.switchable
			} else if prep.endpoint != nil {
				toClose = prep.endpoint
			}
			delete(v.prepared, rec.activeMedia)
		}
		rec.activeMedia = ""
	}
	rec.lastPeerMediaAt = time.Time{}
	nextState, _ := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
		Kind:   call.EventTeardownConfirmedIdle,
		CallID: callID,
	}, now)
	rec.state = nextState
	recCopy := *rec
	v.mu.Unlock()

	if webrtcMgr != nil {
		webrtcMgr.CloseCall(mediaID, callID)
	}
	if toClose != nil {
		_ = toClose.Close()
	}
	if callState == "" {
		callState = "ended"
	}
	v.emitCallEvent(&recCopy, agentlink.TelephonyEventCallStateChanged, callID, incomingEventID, "", "", callState, diagCode, false)
	if v.cfg.OnQuarantineDelta != nil {
		v.cfg.OnQuarantineDelta()
	}
}

// HandleVoiceRequest dispatches all Phase 2 voice TelephonyActions on the
// interactive host side.
func (v *hostedVoiceController) HandleVoiceRequest(ctx context.Context, req agentlink.TelephonyRequest, pipeOffer *localHostedMediaPipeOffer) agentlink.TelephonyResponse {
	base := func() agentlink.TelephonyResponse {
		return agentlink.TelephonyResponse{
			SchemaVersion:  agentlink.SchemaVersion,
			OperationID:    req.OperationID,
			Action:         req.Action,
			LineID:         req.LineID,
			CardID:         req.CardID,
			Fence:          req.Fence,
			CallID:         req.CallID,
			MediaSessionID: req.MediaSessionID,
		}
	}
	fail := func(kind, code string) agentlink.TelephonyResponse {
		r := base()
		r.Accepted = false
		r.Failure = &agentlink.RemoteError{Kind: kind, Code: sanitizeHostedErrCode(code, "hosted_voice_failed"), Retryable: false}
		return r
	}
	if v == nil {
		return fail("not_ready", "hosted_voice_unavailable")
	}

	switch req.Action {
	case agentlink.TelephonyPrepareMedia:
		if pipeOffer == nil || strings.TrimSpace(pipeOffer.PipeName) == "" || strings.TrimSpace(pipeOffer.PipeSecretHex) == "" {
			return fail("rejected", "missing_pcm_pipe_offer")
		}
		if err := telephony.ValidateHostedRelayFormat(pipeOffer.AudioFormat); err != nil {
			return fail("rejected", "invalid_audio_format")
		}
		secret, err := hex.DecodeString(strings.TrimSpace(pipeOffer.PipeSecretHex))
		if err != nil || len(secret) != pcmPipeSecretBytes {
			return fail("rejected", "invalid_pcm_pipe_secret")
		}
		dialFn := v.cfg.DialPipe
		if dialFn == nil {
			return fail("not_ready", "pcm_pipe_dialer_unavailable")
		}
		ep, err := connectHostedPCMPipeEndpoint(ctx, func(dCtx context.Context) (net.Conn, error) {
			return dialFn(dCtx, pipeOffer.PipeName)
		}, secret, 1, nil)
		if err != nil {
			return fail("transport", "pcm_pipe_connect_failed")
		}
		// Enter isolated pre-admission canary echo mode until dial/answer arrives!
		ep.SetCanaryEcho(true)

		v.mu.Lock()
		if v.closed {
			v.mu.Unlock()
			_ = ep.Close()
			return fail("not_ready", "host_offline")
		}
		if existing := v.prepared[req.MediaSessionID]; existing != nil {
			oldPipe := existing.endpoint
			existing.endpoint = ep
			if existing.callID == "" {
				existing.callID = req.CallID
			}
			if existing.switchable != nil {
				existing.switchable.AttachPipeEndpoint(ep)
			} else {
				existing.switchable = newHostedSwitchableAudioEndpoint(ep, hostedAudioModePipe, func(at time.Time) {
					v.recordLivePeerMediaAt(req.LineID, firstNonEmptyHosted(req.CallID, existing.callID), at)
				})
			}
			if oldPipe != nil && oldPipe != ep {
				_ = oldPipe.Close()
			}
		} else {
			sw := newHostedSwitchableAudioEndpoint(ep, hostedAudioModePipe, func(at time.Time) {
				v.recordLivePeerMediaAt(req.LineID, req.CallID, at)
			})
			v.prepared[req.MediaSessionID] = &hostedPreparedEndpoint{
				mediaSessionID: req.MediaSessionID,
				lineID:         req.LineID,
				cardID:         req.CardID,
				callID:         req.CallID,
				fence:          req.Fence,
				endpoint:       ep,
				switchable:     sw,
			}
		}
		v.getOrCreateLineLocked(req.LineID, req.CardID, req.Fence)
		v.mu.Unlock()

		r := base()
		r.Accepted = true
		r.CallPhase = "preparing"
		r.VoiceReady = true
		return r

	case agentlink.TelephonyStopMedia:
		v.mu.Lock()
		prep := v.prepared[req.MediaSessionID]
		delete(v.prepared, req.MediaSessionID)
		webrtcMgr := v.webrtc
		if rec := v.lines[req.LineID]; rec != nil && rec.activeMedia == req.MediaSessionID {
			rec.activeMedia = ""
		}
		v.mu.Unlock()
		if webrtcMgr != nil {
			webrtcMgr.CloseCall(req.MediaSessionID, req.CallID)
		}
		if prep != nil {
			if prep.switchable != nil {
				_ = prep.switchable.Close()
			} else if prep.endpoint != nil {
				_ = prep.endpoint.Close()
			}
		}
		r := base()
		r.Accepted = true
		r.CallPhase = "stopped"
		return r

	case agentlink.TelephonyDial:
		now := v.now()
		v.mu.Lock()
		prep := v.prepared[req.MediaSessionID]
		if prep == nil || (prep.endpoint == nil && prep.switchable == nil) {
			v.mu.Unlock()
			return fail("not_ready", "hosted_media_not_prepared")
		}
		rec := v.getOrCreateLineLocked(req.LineID, req.CardID, req.Fence)
		guard := v.effectiveGuard(req.LeaseTTLSeconds)
		nextState, dir := call.Reduce(guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:           call.EventOutboundAdmit,
			CallID:         req.CallID,
			OperationID:    req.OperationID,
			MediaSessionID: req.MediaSessionID,
			OwnerScope:     callsafety.OwnerScopeRemoteCore,
		}, now)
		if !dir.Admitted {
			v.mu.Unlock()
			code := "hosted_line_busy"
			if rec.state.Quarantine != nil {
				code = "hosted_line_quarantined"
			}
			return fail("conflict", code)
		}
		rec.state = nextState
		rec.activeMedia = req.MediaSessionID
		rec.lastPeerMediaAt = time.Time{}
		leaseExp := nextState.ActiveLease.ControlLeaseExpiresAt
		pipeEp := prep.endpoint
		if prep.switchable == nil && pipeEp != nil {
			prep.switchable = newHostedSwitchableAudioEndpoint(pipeEp, hostedAudioModePipe, func(at time.Time) {
				v.recordLivePeerMediaAt(req.LineID, req.CallID, at)
			})
		}
		prep.callID = req.CallID
		audioEp := telephony.AudioEndpoint(prep.switchable)
		webrtcMgr := v.webrtc
		v.mu.Unlock()

		// Prefer DTLS-SRTP G.711 WebRTC when prepared for this call; otherwise
		// run on Session-0's binary PCM pipe (flushing canary frames first).
		usingWebRTC := webrtcMgr != nil && webrtcMgr.PromoteCallToWebRTC(req.MediaSessionID, req.CallID)
		if !usingWebRTC && pipeEp != nil {
			pipeEp.EndCanaryAndFlush(0)
			pipeEp.SetOnLiveUplink(func() {
				v.recordLivePeerMedia(req.LineID, req.CallID)
			})
		}

		if v.cfg.Carrier == nil {
			v.rollbackFailedAdmit(req.LineID, req.CallID, req.MediaSessionID)
			return fail("not_ready", "voice_carrier_unavailable")
		}
		dialRes, err := v.cfg.Carrier.DialHosted(ctx, req, audioEp)
		dialRes.OperationID = telephony.OperationID(req.OperationID)
		if dialRes.CallID == "" {
			dialRes.CallID = telephony.CallID(req.CallID)
		}
		if dialRes.MediaSessionID == "" {
			dialRes.MediaSessionID = telephony.MediaSessionID(req.MediaSessionID)
		}
		if err != nil {
			if dialRes.EndingUnknown || dialRes.Code == telephony.DialOutcomeDispatchedUncertain {
				v.enterQuarantineIfEndingUnknown(req.LineID, req.CallID, dialRes.EndingUnknown, time.Time{})
				r := base()
				r.Accepted = false
				r.CallPhase = "ending_unknown"
				r.DialResult = &dialRes
				r.LeaseExpiresAt = &leaseExp
				r.Failure = &agentlink.RemoteError{Kind: "transport", Code: "dial_uncertain", Retryable: false}
				return r
			}
			v.rollbackFailedAdmit(req.LineID, req.CallID, req.MediaSessionID)
			r := base()
			r.Accepted = false
			r.DialResult = &dialRes
			r.Failure = &agentlink.RemoteError{Kind: "failed", Code: sanitizeHostedErrCode(dialRes.Reason, "dial_failed"), Retryable: false}
			return r
		}

		// Update phase to active if carrier dial returned connected immediately.
		phase := "dialing"
		if dialRes.Code == telephony.DialOutcomeAdmitted {
			phase = "active"
			v.ObserveCarrierConnected(req.LineID, req.CallID)
		}
		r := base()
		r.Accepted = true
		r.CallPhase = phase
		r.DialResult = &dialRes
		r.LeaseExpiresAt = &leaseExp
		return r

	case agentlink.TelephonyAnswer:
		now := v.now()
		v.mu.Lock()
		prep := v.prepared[req.MediaSessionID]
		if prep == nil || (prep.endpoint == nil && prep.switchable == nil) {
			v.mu.Unlock()
			return fail("not_ready", "hosted_media_not_prepared")
		}
		rec := v.getOrCreateLineLocked(req.LineID, req.CardID, req.Fence)
		guard := v.effectiveGuard(req.LeaseTTLSeconds)
		nextState, dir := call.Reduce(guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:            call.EventAnswerRequested,
			CallID:          req.CallID,
			OperationID:     req.OperationID,
			MediaSessionID:  req.MediaSessionID,
			IncomingEventID: req.IncomingEventID,
			OwnerScope:      callsafety.OwnerScopeRemoteCore,
		}, now)
		if !dir.Admitted {
			webrtcMgr := v.webrtc
			delete(v.prepared, req.MediaSessionID)
			v.mu.Unlock()
			if webrtcMgr != nil {
				webrtcMgr.CloseCall(req.MediaSessionID, req.CallID)
			}
			if prep.switchable != nil {
				_ = prep.switchable.Close()
			} else if prep.endpoint != nil {
				_ = prep.endpoint.Close()
			}
			if dir.AnswerCode == telephony.AnswerOutcomeAnsweredElsewhere {
				ansRes := telephony.AnswerResult{
					OperationID:    telephony.OperationID(req.OperationID),
					CallID:         telephony.CallID(req.CallID),
					MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
					Code:           telephony.AnswerOutcomeAnsweredElsewhere,
					Reason:         "incoming call was already answered locally on host",
				}
				r := base()
				r.Accepted = false
				r.CallPhase = "answered_elsewhere"
				r.AnswerResult = &ansRes
				r.Failure = &agentlink.RemoteError{Kind: "conflict", Code: "answered_elsewhere", Retryable: false}
				return r
			}
			return fail("conflict", firstNonEmptyHosted(dir.Reason, "incoming_not_available"))
		}
		rec.state = nextState
		rec.activeMedia = req.MediaSessionID
		rec.lastPeerMediaAt = time.Time{}
		leaseExp := nextState.ActiveLease.ControlLeaseExpiresAt
		pipeEp := prep.endpoint
		if prep.switchable == nil && pipeEp != nil {
			prep.switchable = newHostedSwitchableAudioEndpoint(pipeEp, hostedAudioModePipe, func(at time.Time) {
				v.recordLivePeerMediaAt(req.LineID, req.CallID, at)
			})
		}
		prep.callID = req.CallID
		audioEp := telephony.AudioEndpoint(prep.switchable)
		webrtcMgr := v.webrtc
		v.mu.Unlock()

		usingWebRTC := webrtcMgr != nil && webrtcMgr.PromoteCallToWebRTC(req.MediaSessionID, req.CallID)
		if !usingWebRTC && pipeEp != nil {
			pipeEp.EndCanaryAndFlush(0)
			pipeEp.SetOnLiveUplink(func() {
				v.recordLivePeerMedia(req.LineID, req.CallID)
			})
		}

		if v.cfg.Carrier == nil {
			v.rollbackFailedAdmit(req.LineID, req.CallID, req.MediaSessionID)
			return fail("not_ready", "voice_carrier_unavailable")
		}
		ansRes, err := v.cfg.Carrier.AnswerHosted(ctx, req, audioEp)
		ansRes.OperationID = telephony.OperationID(req.OperationID)
		if ansRes.CallID == "" {
			ansRes.CallID = telephony.CallID(req.CallID)
		}
		if ansRes.MediaSessionID == "" {
			ansRes.MediaSessionID = telephony.MediaSessionID(req.MediaSessionID)
		}
		if err != nil || ansRes.Code != telephony.AnswerOutcomeAccepted {
			if ansRes.Code == telephony.AnswerOutcomeAnsweredElsewhere {
				v.rollbackFailedAdmit(req.LineID, req.CallID, req.MediaSessionID)
				r := base()
				r.Accepted = false
				r.CallPhase = "answered_elsewhere"
				r.AnswerResult = &ansRes
				r.Failure = &agentlink.RemoteError{Kind: "conflict", Code: "answered_elsewhere", Retryable: false}
				return r
			}
			if ansRes.EndingUnknown || ansRes.Code == telephony.AnswerOutcomeEndingUnknown {
				v.enterQuarantineIfEndingUnknown(req.LineID, req.CallID, true, time.Time{})
				r := base()
				r.Accepted = false
				r.CallPhase = "ending_unknown"
				r.AnswerResult = &ansRes
				r.LeaseExpiresAt = &leaseExp
				r.Failure = &agentlink.RemoteError{Kind: "transport", Code: "ending_unknown", Retryable: false}
				return r
			}
			v.rollbackFailedAdmit(req.LineID, req.CallID, req.MediaSessionID)
			r := base()
			r.Accepted = false
			r.AnswerResult = &ansRes
			r.Failure = &agentlink.RemoteError{Kind: "failed", Code: sanitizeHostedErrCode(ansRes.Reason, "answer_failed"), Retryable: false}
			return r
		}

		r := base()
		r.Accepted = true
		r.CallPhase = "active"
		r.AnswerResult = &ansRes
		r.LeaseExpiresAt = &leaseExp
		return r

	case agentlink.TelephonyRenewLease:
		now := v.now()
		v.mu.Lock()
		rec := v.lines[req.LineID]
		if rec == nil {
			v.mu.Unlock()
			r := base()
			r.Accepted = true
			r.CallPhase = "ended"
			r.RenewalSeq = req.RenewalSeq
			return r
		}
		if rec.state.ActiveLease == nil {
			phase := "ended"
			if rec.state.Quarantine != nil {
				phase = "ending_unknown"
			}
			v.mu.Unlock()
			r := base()
			r.Accepted = true
			r.CallPhase = phase
			r.RenewalSeq = req.RenewalSeq
			return r
		}
		if rec.state.ActiveLease.CallID != req.CallID {
			v.mu.Unlock()
			return fail("conflict", "call_id_mismatch")
		}
		if rec.state.ActiveLease.OwnerScope != callsafety.OwnerScopeRemoteCore {
			v.mu.Unlock()
			r := base()
			r.Accepted = true
			r.CallPhase = "answered_elsewhere"
			r.RenewalSeq = req.RenewalSeq
			return r
		}
		guard := v.effectiveGuard(req.LeaseTTLSeconds)
		nextState, dir := call.Reduce(guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:       call.EventLeaseRenewed,
			CallID:     req.CallID,
			RenewalSeq: req.RenewalSeq,
		}, now)
		if dir.Reason != "lease_renewed" {
			v.mu.Unlock()
			return fail("conflict", firstNonEmptyHosted(dir.Reason, "renewal_rejected"))
		}
		rec.state = nextState
		exp := nextState.ActiveLease.ControlLeaseExpiresAt
		phase := string(nextState.ActiveLease.Phase)
		v.mu.Unlock()

		r := base()
		r.Accepted = true
		r.CallPhase = phase
		r.RenewalSeq = req.RenewalSeq
		r.LeaseExpiresAt = &exp
		return r

	case agentlink.TelephonyDTMF:
		v.mu.Lock()
		rec := v.lines[req.LineID]
		valid := rec != nil && rec.state.ActiveLease != nil &&
			rec.state.ActiveLease.CallID == req.CallID &&
			rec.state.ActiveLease.OwnerScope == callsafety.OwnerScopeRemoteCore
		v.mu.Unlock()
		if !valid {
			return fail("conflict", "hosted_call_not_active")
		}
		if v.cfg.Carrier == nil {
			return fail("not_ready", "voice_carrier_unavailable")
		}
		if err := v.cfg.Carrier.DTMFHosted(ctx, req.LineID, req.CallID, req.DTMFSignal, req.DTMFDurationMS); err != nil {
			return fail("failed", "dtmf_failed")
		}
		r := base()
		r.Accepted = true
		r.CallPhase = "active"
		return r

	case agentlink.TelephonyReject:
		v.mu.Lock()
		rec := v.lines[req.LineID]
		if rec != nil && rec.state.ActiveLease != nil && rec.state.ActiveLease.OwnerScope == callsafety.OwnerScopeLocalUser &&
			(rec.state.ActiveLease.CallID == req.CallID || (req.IncomingEventID != "" && rec.state.IncomingEventID == req.IncomingEventID)) {
			v.mu.Unlock()
			return fail("conflict", "answered_elsewhere")
		}
		v.mu.Unlock()
		if v.cfg.Carrier == nil {
			return fail("not_ready", "voice_carrier_unavailable")
		}
		if err := v.cfg.Carrier.RejectHosted(ctx, req); err != nil {
			return fail("failed", "reject_failed")
		}
		v.ObserveCarrierTerminated(req.LineID, req.CallID, req.IncomingEventID, "rejected", req.ReasonCode)
		r := base()
		r.Accepted = true
		r.CallPhase = "rejected"
		return r

	case agentlink.TelephonyHangup:
		now := v.now()
		v.mu.Lock()
		rec := v.lines[req.LineID]
		if rec == nil || rec.state.ActiveLease == nil {
			v.mu.Unlock()
			r := base()
			r.Accepted = true
			r.CallPhase = "ended"
			return r
		}
		if rec.state.ActiveLease.OwnerScope != callsafety.OwnerScopeRemoteCore {
			v.mu.Unlock()
			return fail("conflict", "owner_scope_mismatch")
		}
		nextState, dir := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:       call.EventHangupRequested,
			CallID:     req.CallID,
			OwnerScope: callsafety.OwnerScopeRemoteCore,
		}, now)
		if dir.Action != callsafety.ActionPhysicalCarrierHangup {
			v.mu.Unlock()
			return fail("conflict", firstNonEmptyHosted(dir.Reason, "hangup_rejected"))
		}
		rec.state = nextState
		v.mu.Unlock()

		endingUnknown, err := v.executePhysicalHangup(ctx, req.LineID, req.CallID, firstNonEmptyHosted(req.ReasonCode, "remote_hangup"))
		if err != nil || endingUnknown {
			r := base()
			r.Accepted = false
			r.CallPhase = "ending_unknown"
			r.Failure = &agentlink.RemoteError{Kind: "transport", Code: "ending_unknown", Retryable: false}
			return r
		}
		r := base()
		r.Accepted = true
		r.CallPhase = "ended"
		return r
	}

	return fail("rejected", "unsupported_action")
}

func (v *hostedVoiceController) effectiveGuard(leaseTTLSeconds int) callsafety.HostLeaseGuard {
	g := v.cfg.Guard
	if leaseTTLSeconds >= 5 && leaseTTLSeconds <= 120 {
		g.LeaseTTL = time.Duration(leaseTTLSeconds) * time.Second
	}
	return g
}

func (v *hostedVoiceController) recordLivePeerMedia(lineID, callID string) {
	v.recordLivePeerMediaAt(lineID, callID, v.now())
}

func (v *hostedVoiceController) recordLivePeerMediaAt(lineID, callID string, at time.Time) {
	if at.IsZero() {
		at = v.now()
	}
	v.mu.Lock()
	rec := v.lines[lineID]
	if rec != nil && rec.state.ActiveLease != nil && rec.state.ActiveLease.CallID == callID {
		rec.lastPeerMediaAt = at
		rec.state, _ = call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:   call.EventPeerMediaReceived,
			CallID: callID,
		}, at)
	}
	v.mu.Unlock()
}

func (v *hostedVoiceController) rollbackFailedAdmit(lineID, callID, mediaSessionID string) {
	var toClose io.Closer
	var webrtcMgr *hostedWebRTCHostManager
	v.mu.Lock()
	webrtcMgr = v.webrtc
	if prep := v.prepared[mediaSessionID]; prep != nil {
		if prep.switchable != nil {
			toClose = prep.switchable
		} else if prep.endpoint != nil {
			toClose = prep.endpoint
		}
		delete(v.prepared, mediaSessionID)
	}
	if rec := v.lines[lineID]; rec != nil {
		if rec.activeMedia == mediaSessionID {
			rec.activeMedia = ""
		}
		rec.lastPeerMediaAt = time.Time{}
		if rec.state.ActiveLease != nil && rec.state.ActiveLease.CallID == callID {
			rec.state.ActiveLease = nil
		}
	}
	v.mu.Unlock()
	if webrtcMgr != nil {
		webrtcMgr.CloseCall(mediaSessionID, callID)
	}
	if toClose != nil {
		_ = toClose.Close()
	}
}

func (v *hostedVoiceController) enterQuarantineIfEndingUnknown(lineID, callID string, endingUnknown bool, peerLostAt time.Time) {
	if !endingUnknown {
		return
	}
	now := v.now()
	var toClose io.Closer
	var mediaID string
	var webrtcMgr *hostedWebRTCHostManager
	v.mu.Lock()
	rec := v.lines[lineID]
	if rec == nil {
		v.mu.Unlock()
		return
	}
	webrtcMgr = v.webrtc
	if rec.activeMedia != "" {
		mediaID = rec.activeMedia
		if prep := v.prepared[rec.activeMedia]; prep != nil {
			if prep.switchable != nil {
				toClose = prep.switchable
			} else if prep.endpoint != nil {
				toClose = prep.endpoint
			}
			delete(v.prepared, rec.activeMedia)
		}
		rec.activeMedia = ""
	}
	if !peerLostAt.IsZero() && peerLostAt.Before(now) {
		// Unified T+0 -> T+15s -> T+45s P2P peer-loss quarantine budget:
		// anchor the 45 s hard ceiling at peerLostAt (T+0) via EnterFromPeerLoss.
		handleID := fmt.Sprintf("%s:%s:%d", rec.state.LineID, callID, rec.state.HandleGen)
		q := v.cfg.Reconciler.EnterFromPeerLoss(callID, handleID, rec.state.LineID, rec.state.AgentID, rec.state.ProcessGeneration, peerLostAt, now)
		rec.state.ActiveLease = nil
		rec.state.Quarantine = &q
	} else {
		rec.state, _ = call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind:   call.EventTeardownUncertain,
			CallID: callID,
		}, now)
	}
	rec.lastPeerMediaAt = time.Time{}
	recCopy := *rec
	v.mu.Unlock()
	if webrtcMgr != nil {
		webrtcMgr.CloseCall(mediaID, callID)
	}
	if toClose != nil {
		_ = toClose.Close()
	}
	v.emitCallEvent(&recCopy, agentlink.TelephonyEventCallStateChanged, callID, "", "", "", "ending_unknown", "ending_unknown", false)
	if v.cfg.OnQuarantineDelta != nil {
		v.cfg.OnQuarantineDelta()
	}
}

func (v *hostedVoiceController) executePhysicalHangup(ctx context.Context, lineID, callID, reason string) (bool, error) {
	return v.executePhysicalHangupWithPeerLoss(ctx, lineID, callID, reason, time.Time{})
}

func (v *hostedVoiceController) executePhysicalHangupWithPeerLoss(ctx context.Context, lineID, callID, reason string, peerLostAt time.Time) (bool, error) {
	var toClose io.Closer
	var mediaID string
	var webrtcMgr *hostedWebRTCHostManager
	v.mu.Lock()
	webrtcMgr = v.webrtc
	rec := v.lines[lineID]
	if rec != nil && rec.activeMedia != "" {
		mediaID = rec.activeMedia
		if prep := v.prepared[rec.activeMedia]; prep != nil {
			if prep.switchable != nil {
				toClose = prep.switchable
			} else if prep.endpoint != nil {
				toClose = prep.endpoint
			}
			delete(v.prepared, rec.activeMedia)
		}
		rec.activeMedia = ""
	}
	v.mu.Unlock()
	if webrtcMgr != nil {
		webrtcMgr.CloseCall(mediaID, callID)
	}
	if toClose != nil {
		_ = toClose.Close()
	}

	if v.cfg.Carrier == nil {
		v.enterQuarantineIfEndingUnknown(lineID, callID, true, peerLostAt)
		return true, errors.New("voice carrier unavailable")
	}
	endingUnknown, err := v.cfg.Carrier.HangupHosted(ctx, lineID, callID, reason)
	if err != nil || endingUnknown {
		v.enterQuarantineIfEndingUnknown(lineID, callID, true, peerLostAt)
		return true, err
	}
	v.ObserveCarrierTerminated(lineID, callID, "", "ended", reason)
	return false, nil
}

func (v *hostedVoiceController) watchdogLoop() {
	defer v.wg.Done()
	ticker := time.NewTicker(v.cfg.TickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-v.ctx.Done():
			return
		case <-ticker.C:
			v.StepWatchdog(v.ctx)
		}
	}
}

// StepWatchdog runs one deterministic interactive-side evaluation pass over all
// active remote leases (15s physical hangup even if Session-0/pipe dies!) and
// quarantined lines (3s probe / 45s hard-ceiling scoped handle reset).
func (v *hostedVoiceController) StepWatchdog(ctx context.Context) {
	if v == nil {
		return
	}
	now := v.now()
	type pendingAction struct {
		lineID     string
		dir        call.Directive
		peerLostAt time.Time
	}
	var actions []pendingAction

	v.mu.Lock()
	for lineID, rec := range v.lines {
		if rec.state.ActiveLease == nil && rec.state.Quarantine == nil {
			continue
		}
		var peerLostAt time.Time
		if rec.state.ActiveLease != nil {
			if !rec.lastPeerMediaAt.IsZero() {
				peerLostAt = rec.lastPeerMediaAt
			} else if !rec.state.ActiveLease.LastPeerMediaAt.IsZero() {
				peerLostAt = rec.state.ActiveLease.LastPeerMediaAt
			} else if !rec.state.ActiveLease.ActivatedAt.IsZero() {
				peerLostAt = rec.state.ActiveLease.ActivatedAt
			} else {
				peerLostAt = rec.state.ActiveLease.CreatedAt
			}
		}
		nextState, dir := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
			Kind: call.EventTick,
		}, now)
		rec.state = nextState
		if dir.Action != callsafety.ActionNone {
			actions = append(actions, pendingAction{lineID: lineID, dir: dir, peerLostAt: peerLostAt})
		}
	}
	v.mu.Unlock()

	for _, act := range actions {
		switch act.dir.Action {
		case callsafety.ActionPhysicalCarrierHangup:
			hCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, _ = v.executePhysicalHangupWithPeerLoss(hCtx, act.lineID, act.dir.CallID, sanitizeHostedErrCode(act.dir.Reason, "lease_expired"), act.peerLostAt)
			cancel()

		case callsafety.ActionProbeCarrierIdle:
			if v.cfg.Carrier == nil {
				continue
			}
			pCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			probeStatus, err := v.cfg.Carrier.ProbeCarrierIdle(pCtx, act.lineID)
			cancel()
			if err != nil {
				probeStatus = callsafety.CarrierProbeIndeterminate
			}
			v.applyProbeOutcome(ctx, act.lineID, probeStatus)

		case callsafety.ActionResetCallHandle:
			if v.cfg.Carrier == nil {
				continue
			}
			rCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			idleOK, err := v.cfg.Carrier.ResetScopedCallHandle(rCtx, act.lineID, act.dir.CallID)
			cancel()
			if err != nil {
				idleOK = false
			}
			v.applyResetOutcome(act.lineID, idleOK)
		}
	}
}

func (v *hostedVoiceController) applyProbeOutcome(ctx context.Context, lineID string, status callsafety.CarrierProbeStatus) {
	now := v.now()
	v.mu.Lock()
	rec := v.lines[lineID]
	if rec == nil || rec.state.Quarantine == nil {
		v.mu.Unlock()
		return
	}
	nextState, dir := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
		Kind:        call.EventCarrierProbeObserved,
		ProbeStatus: status,
	}, now)
	rec.state = nextState
	resolved := dir.LineStatus == callsafety.Ready && rec.state.Quarantine == nil
	recCopy := *rec
	v.mu.Unlock()

	if resolved {
		v.emitCallEvent(&recCopy, agentlink.TelephonyEventCallStateChanged, dir.CallID, "", "", "", "ended_reconciled", dir.DiagnosticCode, true)
		if v.cfg.OnQuarantineDelta != nil {
			v.cfg.OnQuarantineDelta()
		}
		return
	}
	switch dir.Action {
	case callsafety.ActionRetryLocalTeardown:
		if v.cfg.Carrier != nil {
			hCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			_, _ = v.cfg.Carrier.HangupHosted(hCtx, lineID, dir.CallID, "quarantine_retry_teardown")
			cancel()
		}
	case callsafety.ActionResetCallHandle:
		if v.cfg.Carrier != nil {
			rCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			idleOK, err := v.cfg.Carrier.ResetScopedCallHandle(rCtx, lineID, dir.CallID)
			cancel()
			if err != nil {
				idleOK = false
			}
			v.applyResetOutcome(lineID, idleOK)
		}
	}
}

func (v *hostedVoiceController) applyResetOutcome(lineID string, idleVerified bool) {
	now := v.now()
	v.mu.Lock()
	rec := v.lines[lineID]
	if rec == nil || rec.state.Quarantine == nil {
		v.mu.Unlock()
		return
	}
	nextState, dir := call.Reduce(v.cfg.Guard, v.cfg.Reconciler, rec.state, call.Event{
		Kind:            call.EventHandleResetObserved,
		ResetIdleProven: idleVerified,
	}, now)
	rec.state = nextState
	resolved := dir.LineStatus == callsafety.Ready && rec.state.Quarantine == nil
	recCopy := *rec
	v.mu.Unlock()

	if resolved {
		v.emitCallEvent(&recCopy, agentlink.TelephonyEventCallStateChanged, dir.CallID, "", "", "", "ended_reconciled", dir.DiagnosticCode, true)
		if v.cfg.OnQuarantineDelta != nil {
			v.cfg.OnQuarantineDelta()
		}
	}
}

func observeHostedPCMSignal(frame []byte) (bool, uint32) {
	const (
		minSamples   = 8
		minAmplitude = 8
	)
	var peak uint32
	count := 0
	for i := 0; i+1 < len(frame); i += 2 {
		s := int32(int16(binary.LittleEndian.Uint16(frame[i:])))
		if s < 0 {
			s = -s
		}
		if uint32(s) > peak {
			peak = uint32(s)
		}
		if s > minAmplitude {
			count++
		}
	}
	return count >= minSamples, peak
}

// --- Windows clientcore/{vowifi,messaging} Pure Reducer Adapters ---

// windowsVoWiFiSupervisor wraps clientcore/vowifi.Reduce with ProfileWindows,
// deterministic jitter hook, disabled rekey preservation, carrier Retry-After
// holdoff preservation across manual retry, and PIN lock enforcement.
type windowsVoWiFiSupervisor struct {
	cfg   vowifi.Config
	state vowifi.State
}

func newWindowsVoWiFiSupervisor(rekey vowifi.RekeyPolicy, jitter func(attempt uint64) float64) *windowsVoWiFiSupervisor {
	cfg := vowifi.Config{
		Profile:        vowifi.ProfileWindows,
		Rekey:          rekey,
		JitterFraction: jitter,
	}
	return &windowsVoWiFiSupervisor{
		cfg:   cfg,
		state: vowifi.NewState(rekey),
	}
}

func (s *windowsVoWiFiSupervisor) Step(ev vowifi.Event, now time.Time) vowifi.Directive {
	next, dir := vowifi.Reduce(s.cfg, s.state, ev, now)
	s.state = next
	return dir
}

func (s *windowsVoWiFiSupervisor) State() vowifi.State {
	return s.state
}

// newWindowsMessagingReconciler builds a clientcore/messaging.Reconciler backed
// by either a durable DPAPI store adapter or an in-memory reference store.
func newWindowsMessagingReconciler(store messaging.Store) *messaging.Reconciler {
	return messaging.NewReconciler(store)
}

// hostedVoiceRouteDescriptor mirrors Core's VoiceRouteDescriptor JSON schema
// projected in /v1/browser/ws so Windows /desktop caller reads it directly
// without importing Core server internals.
type hostedVoiceRouteDescriptor struct {
	LineID             string                `json:"line_id"`
	CardID             string                `json:"card_id"`
	ExecutionKind      string                `json:"execution_kind"`
	ManagementMode     string                `json:"management_mode"`
	ProviderKind       string                `json:"provider_kind"`
	HostAgentID        string                `json:"host_agent_id,omitempty"`
	HostLabel          string                `json:"host_label,omitempty"`
	PresenceState      string                `json:"presence_state"`
	VoiceReady         bool                  `json:"voice_ready"`
	FullDuplexRequired bool                  `json:"full_duplex_required"`
	BlockingReason     string                `json:"blocking_reason,omitempty"`
	Quarantined        bool                  `json:"quarantined,omitempty"`
	ExecutionRevision  uint64                `json:"execution_revision,omitempty"`
	TransportTiers     []string              `json:"transport_tiers"`
	AdmissionURL       string                `json:"admission_url"`
	MediaFormat        telephony.AudioFormat `json:"media_format"`
}

func extractHostedVoiceRoutes(rawSnapshot []byte) []hostedVoiceRouteDescriptor {
	var env struct {
		VoiceRoutes []hostedVoiceRouteDescriptor `json:"voice_routes"`
	}
	if len(bytes.TrimSpace(rawSnapshot)) == 0 {
		return nil
	}
	if err := json.Unmarshal(rawSnapshot, &env); err != nil {
		return nil
	}
	return env.VoiceRoutes
}
