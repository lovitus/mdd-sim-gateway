package hostedmedia

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/signaling"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

type testClock struct {
	unixNano atomic.Int64
}

func newTestClock(t time.Time) *testClock {
	c := &testClock{}
	c.unixNano.Store(t.UTC().UnixNano())
	return c
}

func (c *testClock) Now() time.Time {
	return time.Unix(0, c.unixNano.Load()).UTC()
}

func (c *testClock) Advance(d time.Duration) time.Time {
	next := c.Now().Add(d)
	c.unixNano.Store(next.UnixNano())
	return next
}

type stubBrowserAuth struct{}

func (stubBrowserAuth) VerifyBrowserSession(_ context.Context, r *http.Request) (string, error) {
	sub := strings.TrimSpace(r.Header.Get("X-Test-Principal"))
	if sub == "" {
		sub = "owner"
	}
	return sub, nil
}

func (stubBrowserAuth) AuthorizeBrowserMutation(r *http.Request) (string, error) {
	return (stubBrowserAuth{}).VerifyBrowserSession(r.Context(), r)
}

type stubCatalog struct {
	lines map[string]linecatalog.Line
}

func (s stubCatalog) Get(id string) (linecatalog.Line, error) {
	if l, ok := s.lines[id]; ok {
		return l, nil
	}
	return linecatalog.Line{}, errors.New("not found")
}

type fakeHostedAgent struct {
	mu           sync.Mutex
	presence     agentlink.HostedLinePresence
	brokerURL    string
	agentToken   string
	echoCanary   bool
	sendHostTone bool
	answerCode   telephony.AnswerOutcomeCode
	hangupPhase  string

	requests  []agentlink.TelephonyRequest
	signals   []agentlink.MediaSignalMessage
	peers     map[string]*websocket.Conn
	peerCancs map[string]context.CancelFunc
	onRequest func(req agentlink.TelephonyRequest) (agentlink.TelephonyResponse, bool)
}

func (a *fakeHostedAgent) SendMediaSignal(_ context.Context, agentID, procGen string, signal agentlink.MediaSignalMessage) error {
	if err := signal.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.presence.AgentID != agentID || a.presence.ProcessGeneration != procGen {
		return agentlink.ErrGenerationMismatch
	}
	a.signals = append(a.signals, signal)
	return nil
}

func (a *fakeHostedAgent) receivedSignals() []agentlink.MediaSignalMessage {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]agentlink.MediaSignalMessage, len(a.signals))
	copy(out, a.signals)
	return out
}

func (a *fakeHostedAgent) ResolveHostedLine(lineID, cardID string) (agentlink.HostedLinePresence, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.presence.LineID != lineID || a.presence.CardID != cardID {
		return agentlink.HostedLinePresence{}, agentlink.ErrAgentOffline
	}
	return a.presence, nil
}

func (a *fakeHostedAgent) ExecuteHostedTelephony(ctx context.Context, agentID, procGen string, req agentlink.TelephonyRequest) (agentlink.TelephonyResponse, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	hook := a.onRequest
	echoCanary := a.echoCanary
	sendHostTone := a.sendHostTone
	answerCode := a.answerCode
	hangupPhase := a.hangupPhase
	brokerURL := a.brokerURL
	agentToken := a.agentToken
	a.mu.Unlock()

	if hook != nil {
		if resp, handled := hook(req); handled {
			return resp, nil
		}
	}

	base := agentlink.TelephonyResponse{
		SchemaVersion:  agentlink.SchemaVersion,
		RequestID:      "req-test",
		OperationID:    req.OperationID,
		Action:         req.Action,
		LineID:         req.LineID,
		CardID:         req.CardID,
		Fence:          req.Fence,
		CallID:         req.CallID,
		MediaSessionID: req.MediaSessionID,
		Accepted:       true,
	}

	switch req.Action {
	case agentlink.TelephonyPrepareMedia:
		go a.attachMediaPeer(brokerURL, agentToken, agentID, procGen, req.MediaSessionID, req.MediaToken, echoCanary, sendHostTone)
		base.CallPhase = "preparing"
		return base, nil
	case agentlink.TelephonyStopMedia:
		a.mu.Lock()
		if cancel, ok := a.peerCancs[req.MediaSessionID]; ok {
			cancel()
			delete(a.peerCancs, req.MediaSessionID)
		}
		if conn, ok := a.peers[req.MediaSessionID]; ok {
			conn.CloseNow()
			delete(a.peers, req.MediaSessionID)
		}
		a.mu.Unlock()
		base.CallPhase = "stopped"
		return base, nil
	case agentlink.TelephonyDial:
		exp := time.Now().UTC().Add(15 * time.Second)
		base.CallPhase = "dialing"
		base.LeaseExpiresAt = &exp
		base.DialResult = &telephony.DialResult{
			OperationID:    telephony.OperationID(req.OperationID),
			CallID:         telephony.CallID(req.CallID),
			MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
			Code:           telephony.DialOutcomeAdmitted,
			Capabilities:   &telephony.VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
		}
		return base, nil
	case agentlink.TelephonyAnswer:
		if answerCode == telephony.AnswerOutcomeAnsweredElsewhere {
			base.Accepted = false
			base.CallPhase = "answered_elsewhere"
			base.AnswerResult = &telephony.AnswerResult{
				OperationID:    telephony.OperationID(req.OperationID),
				CallID:         telephony.CallID(req.CallID),
				MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
				Code:           telephony.AnswerOutcomeAnsweredElsewhere,
			}
			return base, nil
		}
		exp := time.Now().UTC().Add(15 * time.Second)
		base.CallPhase = "active"
		base.LeaseExpiresAt = &exp
		base.AnswerResult = &telephony.AnswerResult{
			OperationID:    telephony.OperationID(req.OperationID),
			CallID:         telephony.CallID(req.CallID),
			MediaSessionID: telephony.MediaSessionID(req.MediaSessionID),
			Code:           telephony.AnswerOutcomeAccepted,
			Capabilities:   &telephony.VoiceCapabilities{DownlinkReady: true, UplinkReady: true},
		}
		return base, nil
	case agentlink.TelephonyRenewLease:
		exp := time.Now().UTC().Add(15 * time.Second)
		base.CallPhase = "active"
		base.RenewalSeq = req.RenewalSeq
		base.LeaseExpiresAt = &exp
		return base, nil
	case agentlink.TelephonyHangup:
		if hangupPhase == "" {
			hangupPhase = "ended"
		}
		base.CallPhase = hangupPhase
		return base, nil
	case agentlink.TelephonyDTMF:
		base.CallPhase = "active"
		return base, nil
	case agentlink.TelephonyReject:
		base.CallPhase = "rejected"
		return base, nil
	default:
		return base, nil
	}
}

func (a *fakeHostedAgent) attachMediaPeer(brokerURL, token, agentID, procGen, sessionID, mediaToken string, echoCanary, sendHostTone bool) {
	ctx, cancel := context.WithCancel(context.Background())
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("X-MDD-Agent-ID", agentID)
	headers.Set("X-MDD-Agent-Generation", procGen)
	headers.Set("X-MDD-Media-Session", sessionID)
	headers.Set("X-MDD-Media-Token", mediaToken)
	conn, _, err := websocket.Dial(ctx, brokerURL, &websocket.DialOptions{
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		cancel()
		return
	}
	a.mu.Lock()
	if a.peers == nil {
		a.peers = make(map[string]*websocket.Conn)
		a.peerCancs = make(map[string]context.CancelFunc)
	}
	a.peers[sessionID] = conn
	a.peerCancs[sessionID] = cancel
	a.mu.Unlock()

	defer func() {
		cancel()
		conn.CloseNow()
	}()

	// Read agent.media.ready text ack.
	mt, _, err := conn.Read(ctx)
	if err != nil || mt != websocket.MessageText {
		return
	}
	if sendHostTone {
		go func() {
			ticker := time.NewTicker(20 * time.Millisecond)
			defer ticker.Stop()
			tone := synthSineFrame(1000, 12000)
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := conn.Write(ctx, websocket.MessageBinary, tone); err != nil {
						return
					}
				}
			}
		}()
	}
	for {
		mt, frame, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if mt == websocket.MessageBinary && len(frame) == PCMFrameBytes && echoCanary {
			_ = conn.Write(ctx, websocket.MessageBinary, frame)
		}
	}
}

func (a *fakeHostedAgent) countAction(action agentlink.TelephonyAction) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, r := range a.requests {
		if r.Action == action {
			n++
		}
	}
	return n
}

func synthSineFrame(freqHz float64, amp int16) []byte {
	buf := make([]byte, PCMFrameBytes)
	for i := 0; i < PCMFrameBytes/2; i++ {
		v := int16(float64(amp) * math.Sin(2*math.Pi*freqHz*float64(i)/8000.0))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func silentFrame() []byte {
	return make([]byte, PCMFrameBytes)
}

type testHarness struct {
	clock   *testClock
	broker  *agentmedia.Broker
	agent   *fakeHostedAgent
	calls   *callhistory.Store
	service *Service
	ts      *httptest.Server
	cardID  string
	lineID  string
}

func newTestHarness(t *testing.T, echoCanary bool, cfgMod func(*Config)) *testHarness {
	t.Helper()
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID
	token := strings.Repeat("z", 32)
	clock := newTestClock(time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC))

	broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(_ context.Context, _ string) (string, error) {
		return token, nil
	}), clock.Now, 64)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := callhistory.Open(filepath.Join(t.TempDir(), "calls.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = calls.Close() })

	fence := agentlink.TelephonyExecutionFence{
		AgentID:                   "agent-win-1",
		ProcessGeneration:         "proc-1",
		RuntimeID:                 "rt-win-1",
		RuntimeGeneration:         "rg-1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      2,
		CardID:                    cardID,
		PublicationRevision:       1,
	}
	agent := &fakeHostedAgent{
		presence: agentlink.HostedLinePresence{
			AgentID:           "agent-win-1",
			ProcessGeneration: "proc-1",
			ConnectionEpoch:   1,
			LineID:            lineID,
			CardID:            cardID,
			ProviderKind:      string(telephony.ProviderWindowsLocalVoWiFi),
			PresenceState:     "ready",
			SMSReady:          true,
			VoiceReady:        true,
			Fence:             fence,
		},
		agentToken: token,
		echoCanary: echoCanary,
	}
	cat := stubCatalog{
		lines: map[string]linecatalog.Line{
			lineID: {
				ID:            lineID,
				CardID:        cardID,
				Enabled:       true,
				ExecutionMode: string(telephony.ExecutionAgentHosted),
				Management:    string(telephony.ManagementHostOnly),
				ProviderKind:  string(telephony.ProviderWindowsLocalVoWiFi),
				HostAgentID:   "agent-win-1",
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := Config{
		Context:                 ctx,
		Auth:                    stubBrowserAuth{},
		Catalog:                 cat,
		Agents:                  agent,
		Broker:                  broker,
		Calls:                   calls,
		Now:                     clock.Now,
		PrepareBrowserAttachTTL: 10 * time.Second,
		PrepareTotalTTL:         20 * time.Second,
		LeaseTTL:                15 * time.Second,
		RenewEvery:              5 * time.Second,
		ProgressTimeout:         10 * time.Second,
		WatchdogEvery:           20 * time.Millisecond,
		DownlinkQueueDepth:      5,
	}
	if cfgMod != nil {
		cfgMod(&cfg)
	}
	svc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	mux := http.NewServeMux()
	mux.Handle("GET /v1/agent/media/ws", broker)
	mux.Handle("GET /api/hosted-browser-media/{sessionID}/ws", svc)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	agent.brokerURL = "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/agent/media/ws"

	return &testHarness{
		clock:   clock,
		broker:  broker,
		agent:   agent,
		calls:   calls,
		service: svc,
		ts:      ts,
		cardID:  cardID,
		lineID:  lineID,
	}
}

func dialBrowserMedia(t *testing.T, tsURL, wsPath, principal string) *websocket.Conn {
	t.Helper()
	wsURL := "ws" + strings.TrimPrefix(tsURL, "http") + wsPath
	headers := make(http.Header)
	headers.Set("Origin", tsURL)
	headers.Set("X-Test-Principal", principal)
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		t.Fatalf("dial browser media %s: %v", wsURL, err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	return conn
}

func completeCanaryHandshake(t *testing.T, conn *websocket.Conn, prep PrepareResult) (challenge string, readyReceived bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	hello, _ := json.Marshal(map[string]any{
		"type":       "browser.media.hello",
		"version":    1,
		"session_id": prep.MediaSessionID,
		"ticket":     prep.InitialTicket,
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	// Expect browser.media.claimed + browser.media.started.
	var claimed struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	for i := 0; i < 2; i++ {
		mt, raw, err := conn.Read(ctx)
		if err != nil || mt != websocket.MessageText {
			t.Fatalf("read handshake msg %d: mt=%v err=%v", i, mt, err)
		}
		var probe map[string]any
		_ = json.Unmarshal(raw, &probe)
		if probe["type"] == "browser.media.claimed" {
			_ = json.Unmarshal(raw, &claimed)
		}
	}
	if claimed.Challenge == "" {
		t.Fatal("missing challenge in browser.media.claimed")
	}

	// Send 6 non-silent 1 kHz sine frames + advancing browser evidence.
	tone := synthSineFrame(1000, 12000)
	for i := 0; i < 6; i++ {
		if err := conn.Write(ctx, websocket.MessageBinary, tone); err != nil {
			t.Fatalf("write canary tone %d: %v", i, err)
		}
	}
	ev, _ := json.Marshal(map[string]any{
		"type":               "browser.media.evidence",
		"version":            1,
		"challenge":          claimed.Challenge,
		"capture_callbacks":  4,
		"playback_callbacks": 4,
		"played_frames":      4,
	})
	if err := conn.Write(ctx, websocket.MessageText, ev); err != nil {
		t.Fatalf("write evidence: %v", err)
	}

	readCtx, cancelRead := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancelRead()
	for {
		mt, raw, err := conn.Read(readCtx)
		if err != nil {
			return claimed.Challenge, false
		}
		if mt == websocket.MessageText {
			var probe map[string]any
			if json.Unmarshal(raw, &probe) == nil && probe["type"] == "browser.media.ready" {
				return claimed.Challenge, true
			}
		}
	}
}

func TestDownlinkQueueBoundedDropOldest(t *testing.T) {
	q := newDownlinkQueue(5)
	for i := 0; i < 12; i++ {
		frame := make([]byte, PCMFrameBytes)
		frame[0] = byte(i)
		if !q.Enqueue(frame) {
			t.Fatalf("Enqueue %d failed", i)
		}
	}
	if got := q.Dropped(); got != 7 {
		t.Fatalf("Dropped() = %d, want 7", got)
	}
	for want := byte(7); want < 12; want++ {
		f, err := q.Dequeue(context.Background())
		if err != nil {
			t.Fatalf("Dequeue(%d) err = %v", want, err)
		}
		if f[0] != want {
			t.Fatalf("Dequeued frame[0] = %d, want %d (drop-oldest)", f[0], want)
		}
	}
}

func TestTrueEndToEndCanaryRejectsCoreLocalEchoAndPrivateTicket(t *testing.T) {
	t.Run("no_agent_loopback_never_passes_canary", func(t *testing.T) {
		h := newTestHarness(t, false, nil) // Agent does NOT echo frames!
		prep, err := h.service.Prepare(context.Background(), PrepareRequest{
			Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550101",
		})
		if err != nil {
			t.Fatalf("Prepare() = %v", err)
		}

		// Guessing call_id instead of private 32B InitialTicket MUST fail!
		badConn := dialBrowserMedia(t, h.ts.URL, prep.WSPath, "owner")
		badHello, _ := json.Marshal(map[string]any{
			"type": "browser.media.hello", "version": 1, "session_id": prep.MediaSessionID, "ticket": prep.CallID,
		})
		_ = badConn.Write(context.Background(), websocket.MessageText, badHello)
		if _, _, err := badConn.Read(context.Background()); err == nil {
			t.Fatal("browser media accepted guessed call_id as ticket instead of private 32B initial_ticket")
		}

		// With valid ticket but NO Agent loopback, canary MUST NOT become ready (proving zero Core-local echo!).
		conn := dialBrowserMedia(t, h.ts.URL, prep.WSPath, "owner")
		_, ready := completeCanaryHandshake(t, conn, prep)
		if ready {
			t.Fatal("canary passed without Agent loopback; Core-local echo leak detected!")
		}
		if _, err := h.service.Commit(context.Background(), CommitRequest{
			Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial", OperationID: "op-dial-fail", OwnerLeaseID: prep.OwnerLeaseID,
		}); !errors.Is(err, ErrMediaNotReady) {
			t.Fatalf("Commit without canary ready err = %v, want ErrMediaNotReady", err)
		}
	})

	t.Run("agent_loopback_passes_canary_and_completes_call", func(t *testing.T) {
		h := newTestHarness(t, true, nil) // Headless Agent canary loopback enabled
		prep, err := h.service.Prepare(context.Background(), PrepareRequest{
			Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550101",
		})
		if err != nil {
			t.Fatalf("Prepare() = %v", err)
		}
		if prep.AudioFormat != telephony.PCM8kMono20ms() {
			t.Fatalf("AudioFormat = %+v, want PCM8kMono20ms", prep.AudioFormat)
		}
		conn := dialBrowserMedia(t, h.ts.URL, prep.WSPath, "owner")
		_, ready := completeCanaryHandshake(t, conn, prep)
		if !ready {
			t.Fatal("true end-to-end canary did not reach browser.media.ready")
		}

		// Commit outbound dial.
		commitRes, err := h.service.Commit(context.Background(), CommitRequest{
			Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial", OperationID: "op-dial-1", OwnerLeaseID: prep.OwnerLeaseID,
		})
		if err != nil || commitRes.State != "active" || commitRes.Code != "admitted" {
			t.Fatalf("Commit(dial) = (%+v, %v)", commitRes, err)
		}
		if err := h.service.UpdateBusy(); err == nil {
			t.Fatal("UpdateBusy() == nil during active hosted call")
		}
		if active, err := h.service.ActiveLine(h.lineID); err != nil || !active {
			t.Fatalf("ActiveLine() = (%t, %v), want true", active, err)
		}

		// Send DTMF & Hangup.
		if _, err := h.service.ExecuteAction(context.Background(), ActionRequest{
			Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dtmf", OperationID: "op-dtmf-1",
			OwnerLeaseID: prep.OwnerLeaseID, DTMFSignal: "5", DTMFDurationMS: 120,
		}); err != nil {
			t.Fatalf("ExecuteAction(dtmf) = %v", err)
		}
		if _, err := h.service.ExecuteAction(context.Background(), ActionRequest{
			Principal: "owner", AdmissionID: prep.AdmissionID, Action: "hangup", OperationID: "op-hangup-1",
			OwnerLeaseID: prep.OwnerLeaseID, ReasonCode: "user_hangup",
		}); err != nil {
			t.Fatalf("ExecuteAction(hangup) = %v", err)
		}
		if err := h.service.UpdateBusy(); err != nil {
			t.Fatalf("UpdateBusy() after hangup = %v, want nil", err)
		}
		if active, _ := h.service.ActiveLine(h.lineID); active {
			t.Fatal("ActiveLine() still true after hangup")
		}
	})
}

func TestPrepareDeadlineExpiresAttachedAgentPeer(t *testing.T) {
	h := newTestHarness(t, true, nil)
	prep, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550101",
	})
	if err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	// Browser never attaches, while agentmedia.Peer IS attached.
	// Advance past 10 s PrepareBrowserAttachTTL -> watchdog MUST revoke broker & send stop_media!
	h.clock.Advance(11 * time.Second)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.service.UpdateBusy() == nil && h.agent.countAction(agentlink.TelephonyStopMedia) >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := h.service.UpdateBusy(); err != nil {
		t.Fatalf("attached Agent peer leaked past PrepareBrowserAttachTTL: UpdateBusy=%v", err)
	}
	if got := h.agent.countAction(agentlink.TelephonyStopMedia); got < 1 {
		t.Fatalf("stop_media count = %d, want >= 1", got)
	}
	if _, err := h.service.Get("owner", prep.AdmissionID); !errors.Is(err, ErrAdmissionNotFound) {
		t.Fatalf("expired admission still present: err=%v", err)
	}
}

func TestDualClientIncomingAnswerElectionRaceAndLoserCannotHangupWinner(t *testing.T) {
	h := newTestHarness(t, true, nil)
	now := h.clock.Now()
	h.service.OnTelephonyEvent(agentlink.AgentEventContext{
		AgentID: "agent-win-1", ProcessGeneration: "proc-1", ConnectionEpoch: 1,
	}, agentlink.TelephonyEvent{
		SchemaVersion:   agentlink.SchemaVersion,
		OriginEventID:   "evt-inc-race-1",
		Kind:            agentlink.TelephonyEventIncomingCall,
		LineID:          h.lineID,
		CardID:          h.cardID,
		ProviderKind:    string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:           h.agent.presence.Fence,
		ObservedAt:      now,
		CallID:          "call-inc-1",
		IncomingEventID: "inc-race-1",
		Caller:          "+10005550199",
		CallState:       "ringing_in",
	})

	// Two racing claimants (alice & bob) both prepare private media sessions.
	prepA, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "alice", ClientInstance: "tab-a", LineID: h.lineID, ExpectedCardID: h.cardID,
		Direction: "in", IncomingEventID: "inc-race-1",
	})
	if err != nil {
		t.Fatalf("Prepare(alice) = %v", err)
	}
	prepB, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "bob", ClientInstance: "tab-b", LineID: h.lineID, ExpectedCardID: h.cardID,
		Direction: "in", IncomingEventID: "inc-race-1",
	})
	if err != nil {
		t.Fatalf("Prepare(bob) = %v", err)
	}
	if prepA.InitialTicket == prepB.InitialTicket || prepA.InitialTicket == "inc-race-1" || prepA.OwnerLeaseID == prepB.OwnerLeaseID {
		t.Fatalf("claimants did not receive unique private tickets/owner leases")
	}

	connA := dialBrowserMedia(t, h.ts.URL, prepA.WSPath, "alice")
	connB := dialBrowserMedia(t, h.ts.URL, prepB.WSPath, "bob")
	_, readyA := completeCanaryHandshake(t, connA, prepA)
	_, readyB := completeCanaryHandshake(t, connB, prepB)
	if !readyA || !readyB {
		t.Fatalf("canary readiness: alice=%t bob=%t", readyA, readyB)
	}

	// Race Commit(answer) concurrently from alice and bob!
	var wg sync.WaitGroup
	wg.Add(2)
	var resA, resB CommitResult
	var errA, errB error
	start := make(chan struct{})
	go func() {
		defer wg.Done()
		<-start
		resA, errA = h.service.Commit(context.Background(), CommitRequest{
			Principal: "alice", ClientInstance: "tab-a", AdmissionID: prepA.AdmissionID,
			Action: "answer", OperationID: "op-ans-a", OwnerLeaseID: prepA.OwnerLeaseID, IncomingEventID: "inc-race-1",
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		resB, errB = h.service.Commit(context.Background(), CommitRequest{
			Principal: "bob", ClientInstance: "tab-b", AdmissionID: prepB.AdmissionID,
			Action: "answer", OperationID: "op-ans-b", OwnerLeaseID: prepB.OwnerLeaseID, IncomingEventID: "inc-race-1",
		})
	}()
	close(start)
	wg.Wait()

	wins := 0
	var winnerPrep PrepareResult
	var loserPrincipal string
	var loserPrep PrepareResult
	if errA == nil && resA.State == "active" {
		wins++
		winnerPrep = prepA
		loserPrincipal, loserPrep = "bob", prepB
	}
	if errB == nil && resB.State == "active" {
		wins++
		winnerPrep = prepB
		loserPrincipal, loserPrep = "alice", prepA
	}
	if wins != 1 {
		t.Fatalf("expected exactly 1 winner, got %d (errA=%v errB=%v)", wins, errA, errB)
	}
	if (errA != nil && !errors.Is(errA, ErrIncomingAlreadyClaimed)) || (errB != nil && !errors.Is(errB, ErrIncomingAlreadyClaimed)) {
		t.Fatalf("losing claimant error = (A:%v, B:%v), want ErrIncomingAlreadyClaimed", errA, errB)
	}

	// Exactly 1 TelephonyAnswer sent to host; ZERO hangup or reject sent by loser!
	if got := h.agent.countAction(agentlink.TelephonyAnswer); got != 1 {
		t.Fatalf("TelephonyAnswer count = %d, want 1", got)
	}
	if got := h.agent.countAction(agentlink.TelephonyHangup); got != 0 {
		t.Fatalf("loser sent TelephonyHangup! count = %d", got)
	}
	if got := h.agent.countAction(agentlink.TelephonyReject); got != 0 {
		t.Fatalf("loser sent TelephonyReject! count = %d", got)
	}

	// Loser attempting hangup against winner's admission OR its own admission MUST fail!
	if _, err := h.service.ExecuteAction(context.Background(), ActionRequest{
		Principal: loserPrincipal, AdmissionID: winnerPrep.AdmissionID, Action: "hangup",
		OperationID: "op-evil-hangup", OwnerLeaseID: loserPrep.OwnerLeaseID,
	}); err == nil {
		t.Fatal("loser was allowed to hang up winner's call!")
	}
	if got := h.agent.countAction(agentlink.TelephonyHangup); got != 0 {
		t.Fatalf("unauthorized hangup reached host! count = %d", got)
	}
}

func TestLocalHostUserWinsAnsweredElsewhere(t *testing.T) {
	h := newTestHarness(t, true, nil)
	h.agent.answerCode = telephony.AnswerOutcomeAnsweredElsewhere
	now := h.clock.Now()
	h.service.OnTelephonyEvent(agentlink.AgentEventContext{
		AgentID: "agent-win-1", ProcessGeneration: "proc-1", ConnectionEpoch: 1,
	}, agentlink.TelephonyEvent{
		SchemaVersion:   agentlink.SchemaVersion,
		OriginEventID:   "evt-inc-local-1",
		Kind:            agentlink.TelephonyEventIncomingCall,
		LineID:          h.lineID,
		CardID:          h.cardID,
		ProviderKind:    string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:           h.agent.presence.Fence,
		ObservedAt:      now,
		CallID:          "call-local-1",
		IncomingEventID: "inc-local-1",
		Caller:          "+10005550188",
		CallState:       "ringing_in",
	})

	prep, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "in", IncomingEventID: "inc-local-1",
	})
	if err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	conn := dialBrowserMedia(t, h.ts.URL, prep.WSPath, "owner")
	_, ready := completeCanaryHandshake(t, conn, prep)
	if !ready {
		t.Fatal("canary failed")
	}

	_, err = h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "answer",
		OperationID: "op-ans-local", OwnerLeaseID: prep.OwnerLeaseID, IncomingEventID: "inc-local-1",
	})
	if !errors.Is(err, ErrAnsweredElsewhere) {
		t.Fatalf("Commit(answer) when local host won = %v, want ErrAnsweredElsewhere", err)
	}
	if h.agent.countAction(agentlink.TelephonyHangup) != 0 || h.agent.countAction(agentlink.TelephonyReject) != 0 {
		t.Fatal("remote claimant sent hangup/reject after answered_elsewhere!")
	}
	views := h.service.IncomingCalls()
	if len(views) != 1 || !views[0].AnsweredElsewhere || views[0].Actionable {
		t.Fatalf("IncomingCalls() = %+v, want AnsweredElsewhere=true Actionable=false", views)
	}
}

func TestMutedZeroPCMFramesKeepLeaseAliveWhileFrozenCountersTriggerHangup(t *testing.T) {
	h := newTestHarness(t, true, nil)
	h.agent.sendHostTone = true // Host continuously streams downlink filler audio!

	prep, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550101",
	})
	if err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	conn := dialBrowserMedia(t, h.ts.URL, prep.WSPath, "owner")
	challenge, ready := completeCanaryHandshake(t, conn, prep)
	if !ready {
		t.Fatal("canary failed")
	}
	if _, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial",
		OperationID: "op-dial-muted", OwnerLeaseID: prep.OwnerLeaseID,
	}); err != nil {
		t.Fatalf("Commit(dial) = %v", err)
	}

	// 1. Advance 6 s while sending muted zero-filled 320B PCM frames: MUST renew lease!
	h.clock.Advance(4 * time.Second)
	if err := conn.Write(context.Background(), websocket.MessageBinary, silentFrame()); err != nil {
		t.Fatalf("write muted zero frame: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	h.clock.Advance(2 * time.Second) // t=6s -> past 5s RenewEvery, < 10s ProgressTimeout
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.agent.countAction(agentlink.TelephonyRenewLease) >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := h.agent.countAction(agentlink.TelephonyRenewLease); got < 1 {
		t.Fatalf("muted zero-filled 320B PCM frames failed to keep renew_lease alive: count=%d", got)
	}

	// 2. Now STOP sending PCM frames and send ONLY repeated FROZEN identical evidence counters
	// (while host continues sending downlink filler audio!): MUST NOT advance progress, MUST trigger hangup!
	frozenEv, _ := json.Marshal(map[string]any{
		"type":               "browser.media.evidence",
		"version":            1,
		"challenge":          challenge,
		"capture_callbacks":  4, // frozen identical to previous!
		"playback_callbacks": 4,
		"played_frames":      4,
	})
	_ = conn.Write(context.Background(), websocket.MessageText, frozenEv)
	time.Sleep(30 * time.Millisecond)

	// Advance clock by 12 s past last real progress -> watchdog MUST fire TelephonyHangup!
	h.clock.Advance(12 * time.Second)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.agent.countAction(agentlink.TelephonyHangup) >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := h.agent.countAction(agentlink.TelephonyHangup); got < 1 {
		t.Fatalf("frozen counters + host filler audio prevented caller_progress_timeout hangup! hangup count=%d", got)
	}
}

func TestEndingUnknownQuarantineSelfHealsAndDisconnectEpochFencing(t *testing.T) {
	h := newTestHarness(t, true, nil)
	h.agent.hangupPhase = "ending_unknown"

	prep, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550101",
	})
	if err != nil {
		t.Fatalf("Prepare() = %v", err)
	}
	conn := dialBrowserMedia(t, h.ts.URL, prep.WSPath, "owner")
	_, ready := completeCanaryHandshake(t, conn, prep)
	if !ready {
		t.Fatal("canary failed")
	}
	if _, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial",
		OperationID: "op-dial-q", OwnerLeaseID: prep.OwnerLeaseID,
	}); err != nil {
		t.Fatalf("Commit() = %v", err)
	}

	// Hangup yields ending_unknown -> line quarantined, new Prepare blocked, UpdateBusy active!
	actRes, err := h.service.ExecuteAction(context.Background(), ActionRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "hangup",
		OperationID: "op-hangup-q", OwnerLeaseID: prep.OwnerLeaseID,
	})
	if err != nil || actRes.CallPhase != "ending_unknown" {
		t.Fatalf("ExecuteAction(hangup) = (%+v, %v)", actRes, err)
	}
	if !h.service.LineQuarantined(h.lineID) {
		t.Fatal("line not quarantined after ending_unknown")
	}
	if _, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550102",
	}); !errors.Is(err, ErrLineQuarantined) {
		t.Fatalf("Prepare during ending_unknown = %v, want ErrLineQuarantined", err)
	}
	if err := h.service.UpdateBusy(); err == nil {
		t.Fatal("UpdateBusy() == nil during ending_unknown quarantine")
	}

	// Host reconciles via call_state_changed(ended_reconciled) -> line unlocks back to Ready!
	h.service.OnTelephonyEvent(agentlink.AgentEventContext{
		AgentID: "agent-win-1", ProcessGeneration: "proc-1", ConnectionEpoch: 1,
	}, agentlink.TelephonyEvent{
		SchemaVersion:  agentlink.SchemaVersion,
		OriginEventID:  "evt-reconciled-1",
		Kind:           agentlink.TelephonyEventCallStateChanged,
		LineID:         h.lineID,
		CardID:         h.cardID,
		ProviderKind:   string(telephony.ProviderWindowsLocalVoWiFi),
		Fence:          h.agent.presence.Fence,
		ObservedAt:     h.clock.Advance(3 * time.Second),
		CallID:         prep.CallID,
		CallState:      "ended_reconciled",
		DiagnosticCode: "termination_reconciled_idle",
		Reconciled:     true,
	})
	if h.service.LineQuarantined(h.lineID) {
		t.Fatal("line remained quarantined after ended_reconciled event")
	}
	if err := h.service.UpdateBusy(); err != nil {
		t.Fatalf("UpdateBusy() after reconciliation = %v, want nil", err)
	}

	// Reconnected Agent on epoch 2 starts a call; stale disconnect for epoch 1 MUST NOT evict epoch 2!
	h.agent.mu.Lock()
	h.agent.presence.ConnectionEpoch = 2
	h.agent.presence.ProcessGeneration = "proc-2"
	h.agent.presence.Fence.ProcessGeneration = "proc-2"
	h.agent.hangupPhase = "ended"
	h.agent.mu.Unlock()

	prep2, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal: "owner", LineID: h.lineID, ExpectedCardID: h.cardID, Direction: "out", Callee: "+10005550103",
	})
	if err != nil {
		t.Fatalf("Prepare(epoch 2) = %v", err)
	}
	conn2 := dialBrowserMedia(t, h.ts.URL, prep2.WSPath, "owner")
	_, ready2 := completeCanaryHandshake(t, conn2, prep2)
	if !ready2 {
		t.Fatal("canary 2 failed")
	}
	if _, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep2.AdmissionID, Action: "dial",
		OperationID: "op-dial-ep2", OwnerLeaseID: prep2.OwnerLeaseID,
	}); err != nil {
		t.Fatalf("Commit(epoch 2) = %v", err)
	}

	// Stale disconnect for epoch 1 leaves epoch 2 intact.
	h.service.OnAgentDisconnect("agent-win-1", "proc-1", 1)
	if active, _ := h.service.ActiveLine(h.lineID); !active {
		t.Fatal("stale epoch 1 disconnect evicted live epoch 2 call!")
	}
	if h.service.LineQuarantined(h.lineID) {
		t.Fatal("stale epoch 1 disconnect wrongly quarantined epoch 2 call!")
	}
	// M1: Matching disconnect for epoch 2 quarantines the active line as ending_unknown
	// (fencing ActiveLine and UpdateBusy) until the Agent reconnects and proves idle
	// or the 45s ceiling elapses!
	h.service.OnAgentDisconnect("agent-win-1", "proc-2", 2)
	if !h.service.LineQuarantined(h.lineID) {
		t.Fatal("M1: matching epoch 2 disconnect did not quarantine line as ending_unknown!")
	}
	if active, _ := h.service.ActiveLine(h.lineID); !active {
		t.Fatal("M1: ActiveLine reported idle while ending_unknown quarantine is active!")
	}
	if err := h.service.UpdateBusy(); err == nil {
		t.Fatal("M1: UpdateBusy allowed maintenance during ending_unknown quarantine!")
	}
	if recs, err := h.calls.List(h.lineID, 10); err != nil || len(recs) == 0 || recs[0].Status != "ending_unknown" {
		t.Fatalf("M1: call history status after disconnect = %+v (err=%v), want ending_unknown", recs, err)
	}
	// Advancing clock past 45s ceiling clears the bounded quarantine lock.
	h.clock.Advance(46 * time.Second)
	h.service.watchdogStep()
	if h.service.LineQuarantined(h.lineID) {
		t.Fatal("M1: quarantine did not clear after 45s hard ceiling!")
	}
	if active, _ := h.service.ActiveLine(h.lineID); active {
		t.Fatal("M1: ActiveLine remained busy after 45s quarantine ceiling!")
	}
}

func TestH1WebRTCEndToEndPreflightCommit30sLivenessAndPeerLossHangup(t *testing.T) {
	clk := newTestClock(time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC))
	var sigSvc *signaling.Service
	var h *testHarness
	minter, err := turnrelay.NewCredentialMinter(strings.Repeat("x", 32), "mdd-h1", []string{"turn:198.51.100.30:3478?transport=udp"}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	sigSvc, err = signaling.New(signaling.Config{
		Auth:                     stubBrowserAuth{},
		AllowLoopbackHTTPForTest: true,
		Now:                      clk.Now,
		OnHostPreflightReady: func(callID, mediaSessionID, _ string) {
			if h != nil && h.service != nil {
				h.service.MarkWebRTCPreflightReady(callID, mediaSessionID)
			}
		},
		OnHostMediaLiveness: func(callID, mediaSessionID, tier string, at time.Time) {
			if h != nil && h.service != nil {
				h.service.RecordWebRTCPeerLiveness(callID, mediaSessionID, tier, at)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	h = newTestHarness(t, true, func(cfg *Config) {
		cfg.Now = clk.Now
		cfg.Signaling = sigSvc
		cfg.TURN = minter
		cfg.PrepareBrowserAttachTTL = 10 * time.Second
		cfg.PrepareTotalTTL = 30 * time.Second
		cfg.ProgressTimeout = 10 * time.Second
		cfg.RenewEvery = 5 * time.Second
		cfg.WatchdogEvery = 20 * time.Millisecond
	})

	prep, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal:           "owner",
		LineID:              h.lineID,
		ExpectedCardID:      h.cardID,
		Direction:           "out",
		Callee:              "+14155550199",
		OperationID:         "op-h1-webrtc",
		PreferredTransports: []telephony.TransportTier{telephony.TransportWebRTCDirect, telephony.TransportWebRTCTURN},
	})
	if err != nil {
		t.Fatalf("Prepare(WebRTC) = %v", err)
	}
	if prep.TransportTier != telephony.TransportWebRTCDirect {
		t.Fatalf("TransportTier = %q, want webrtc_direct", prep.TransportTier)
	}

	// Open real /v1/signaling/ws and consume the private single-use signaling grant.
	sigTS := httptest.NewServer(sigSvc)
	defer sigTS.Close()
	sigURL := "ws" + strings.TrimPrefix(sigTS.URL, "http") + "/v1/signaling/ws"
	sigHdr := make(http.Header)
	sigHdr.Set("X-Test-Principal", "owner")
	sigHdr.Set("Origin", sigTS.URL)
	sigWS, _, err := websocket.Dial(context.Background(), sigURL, &websocket.DialOptions{HTTPHeader: sigHdr})
	if err != nil {
		t.Fatalf("dial /v1/signaling/ws = %v", err)
	}
	defer sigWS.CloseNow()
	authFrame, _ := json.Marshal(map[string]any{
		"type":    "signaling.auth",
		"version": 1,
		"grant":   prep.SignalingGrant,
	})
	if err := sigWS.Write(context.Background(), websocket.MessageText, authFrame); err != nil {
		t.Fatalf("write signaling.auth = %v", err)
	}
	_, readyRaw, err := sigWS.Read(context.Background())
	if err != nil || !strings.Contains(string(readyRaw), `"signaling.ready"`) {
		t.Fatalf("signaling.ready = (%q, %v)", string(readyRaw), err)
	}

	// 1. Advance past the 10s Core-WSS browser-attach deadline WITHOUT ever opening
	// /api/hosted-browser-media/*/ws -> WebRTC admission MUST stay alive!
	clk.Advance(12 * time.Second)
	h.service.watchdogStep()
	if _, err := h.service.Get("owner", prep.AdmissionID); err != nil {
		t.Fatalf("H1: WebRTC admission wrongly expired at 10s Core-WSS attach deadline: %v", err)
	}

	// 2a. Caller-asserted preflight_evidence over /v1/signaling/ws MUST NEVER unlock Commit!
	spoofFrame, _ := json.Marshal(map[string]any{
		"type":                "signaling.message",
		"version":             1,
		"kind":                "preflight_evidence",
		"preflight_ready":     true,
		"preflight_challenge": prep.CanaryChallenge,
		"transport_tier":      "webrtc_direct",
	})
	_ = sigWS.Write(context.Background(), websocket.MessageText, spoofFrame)
	time.Sleep(30 * time.Millisecond)
	if _, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial",
		OperationID: "op-h1-commit", OwnerLeaseID: prep.OwnerLeaseID,
	}); !errors.Is(err, ErrMediaNotReady) {
		t.Fatalf("H1: Commit wrongly accepted caller-spoofed preflight_ready: %v", err)
	}

	// 2b. Mismatched challenge from host MUST NOT unlock Commit!
	agentCtx := agentlink.AgentEventContext{
		AgentID:           h.agent.presence.AgentID,
		ProcessGeneration: h.agent.presence.ProcessGeneration,
	}
	sigSvc.AcceptAgentSignal(context.Background(), agentCtx, agentlink.MediaSignalMessage{
		SchemaVersion:      agentlink.SchemaVersion,
		SignalID:           "sig-bad-challenge",
		CallID:             prep.CallID,
		OperationID:        prep.OperationID,
		LineID:             h.lineID,
		CardID:             h.cardID,
		Fence:              h.agent.presence.Fence,
		MediaSessionID:     prep.MediaSessionID,
		MediaEpoch:         1,
		EndpointRole:       "host",
		Kind:               agentlink.MediaSignalPreflightEvidence,
		TransportTier:      string(telephony.TransportWebRTCDirect),
		PreflightChallenge: "wrong-challenge",
		PreflightReady:     true,
	})
	if _, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial",
		OperationID: "op-h1-commit", OwnerLeaseID: prep.OwnerLeaseID,
	}); !errors.Is(err, ErrMediaNotReady) {
		t.Fatalf("H1: Commit succeeded despite mismatched preflight_challenge: %v", err)
	}

	// 3. Host-verified, challenge-bound preflight unlocks Commit WITHOUT Core-WSS!
	sigSvc.AcceptAgentSignal(context.Background(), agentCtx, agentlink.MediaSignalMessage{
		SchemaVersion:      agentlink.SchemaVersion,
		SignalID:           "sig-good-preflight",
		CallID:             prep.CallID,
		OperationID:        prep.OperationID,
		LineID:             h.lineID,
		CardID:             h.cardID,
		Fence:              h.agent.presence.Fence,
		MediaSessionID:     prep.MediaSessionID,
		MediaEpoch:         1,
		EndpointRole:       "host",
		Kind:               agentlink.MediaSignalPreflightEvidence,
		TransportTier:      string(telephony.TransportWebRTCDirect),
		PreflightChallenge: prep.CanaryChallenge,
		PreflightReady:     true,
	})
	res, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prep.AdmissionID, Action: "dial",
		OperationID: "op-h1-commit", OwnerLeaseID: prep.OwnerLeaseID,
	})
	if err != nil || res.State != "active" {
		t.Fatalf("H1: WebRTC Commit failed without Core WSS: res=%+v err=%v", res, err)
	}
	// For !peerEncryptionRequired, standby Core-WSS peer MUST stay open during the
	// active WebRTC call so mid-call zero-redial fallback_wss can resume immediately.
	sess := h.service.lookupByAdmission(prep.AdmissionID)
	if sess == nil || sess.peer == nil {
		t.Fatal("H1: expected active session with standby Core-WSS peer")
	}
	select {
	case <-sess.peer.Done():
		t.Fatal("H1: standby Core-WSS peer closed prematurely on non-E2EE WebRTC Commit")
	default:
	}

	// 4. Keep call alive past 30s solely via host-reported RTP transport_state liveness!
	for step := 1; step <= 7; step++ {
		clk.Advance(5 * time.Second)
		sigSvc.AcceptAgentSignal(context.Background(), agentCtx, agentlink.MediaSignalMessage{
			SchemaVersion:  agentlink.SchemaVersion,
			SignalID:       fmt.Sprintf("sig-alive-%d", step),
			CallID:         prep.CallID,
			OperationID:    prep.OperationID,
			LineID:         h.lineID,
			CardID:         h.cardID,
			Fence:          h.agent.presence.Fence,
			MediaSessionID: prep.MediaSessionID,
			MediaEpoch:     1,
			EndpointRole:   "host",
			Kind:           agentlink.MediaSignalTransportState,
			TransportTier:  string(telephony.TransportWebRTCDirect),
			Reason:         "peer_media_alive",
		})
		h.service.watchdogStep()
		time.Sleep(15 * time.Millisecond)
		if h.agent.countAction(agentlink.TelephonyHangup) != 0 {
			t.Fatalf("H1: WebRTC call wrongly hung up at T+%ds despite host RTP liveness!", step*5)
		}
	}
	if h.agent.countAction(agentlink.TelephonyRenewLease) < 3 {
		t.Fatalf("H1: expected >=3 lease renewals over 35s WebRTC call, got %d", h.agent.countAction(agentlink.TelephonyRenewLease))
	}

	// 5. Peer media loss -> watchdog fires physical carrier hangup within 15s!
	clk.Advance(11 * time.Second)
	h.service.watchdogStep()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && h.agent.countAction(agentlink.TelephonyHangup) == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if h.agent.countAction(agentlink.TelephonyHangup) == 0 {
		t.Fatal("H1: peer loss did not trigger physical carrier hangup!")
	}
	// Standby Core-WSS peer MUST close cleanly once the active WebRTC call ends.
	select {
	case <-sess.peer.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("H1: standby Core-WSS peer leaked after WebRTC call hangup/end")
	}

	// 6. When PeerEncryptionRequired=true (fallback_wss forbidden), WebRTC Commit
	// MUST revoke the unused standby Core-WSS peer immediately.
	prepEnc, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal:              "owner",
		LineID:                 h.lineID,
		ExpectedCardID:         h.cardID,
		Direction:              "out",
		Callee:                 "+14155550198",
		OperationID:            "op-h1-e2ee-prep",
		MediaPrivacyPolicy:     telephony.MediaPrivacyRelayOnly,
		PeerEncryptionRequired: true,
		PreferredTransports:    []telephony.TransportTier{telephony.TransportWebRTCTURN},
	})
	if err != nil {
		t.Fatalf("H1 E2EE Prepare() = %v", err)
	}
	encSess := h.service.lookupByAdmission(prepEnc.AdmissionID)
	if encSess == nil || encSess.peer == nil {
		t.Fatal("H1 E2EE: expected prepared standby Core-WSS peer before Commit")
	}
	sigWSEnc, _, err := websocket.Dial(context.Background(), sigURL, &websocket.DialOptions{HTTPHeader: sigHdr})
	if err != nil {
		t.Fatalf("H1 E2EE dial /v1/signaling/ws = %v", err)
	}
	defer sigWSEnc.CloseNow()
	encAuthFrame, _ := json.Marshal(map[string]any{
		"type":    "signaling.auth",
		"version": 1,
		"grant":   prepEnc.SignalingGrant,
	})
	if err := sigWSEnc.Write(context.Background(), websocket.MessageText, encAuthFrame); err != nil {
		t.Fatalf("H1 E2EE write signaling.auth = %v", err)
	}
	if _, raw, err := sigWSEnc.Read(context.Background()); err != nil || !strings.Contains(string(raw), `"signaling.ready"`) {
		t.Fatalf("H1 E2EE signaling.ready = (%q, %v)", string(raw), err)
	}
	sigSvc.AcceptAgentSignal(context.Background(), agentCtx, agentlink.MediaSignalMessage{
		SchemaVersion:      agentlink.SchemaVersion,
		SignalID:           "sig-e2ee-preflight",
		CallID:             prepEnc.CallID,
		OperationID:        prepEnc.OperationID,
		LineID:             h.lineID,
		CardID:             h.cardID,
		Fence:              h.agent.presence.Fence,
		MediaSessionID:     prepEnc.MediaSessionID,
		MediaEpoch:         1,
		EndpointRole:       "host",
		Kind:               agentlink.MediaSignalPreflightEvidence,
		TransportTier:      string(telephony.TransportWebRTCTURN),
		PreflightChallenge: prepEnc.CanaryChallenge,
		PreflightReady:     true,
	})
	encRes, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prepEnc.AdmissionID, Action: "dial",
		OperationID: "op-h1-e2ee-commit", OwnerLeaseID: prepEnc.OwnerLeaseID,
	})
	if err != nil || encRes.State != "active" {
		t.Fatalf("H1 E2EE Commit() = (%+v, %v)", encRes, err)
	}
	select {
	case <-encSess.peer.Done():
	case <-time.After(time.Second):
		t.Fatal("H1 E2EE: standby Core-WSS peer stayed open after PeerEncryptionRequired WebRTC Commit")
	}
}

func TestPhase3SignalingGrantsAndZeroRedialWSSFallback(t *testing.T) {
	minter, err := turnrelay.NewCredentialMinter(strings.Repeat("w", 32), "mdd-p3", []string{"turn:198.51.100.20:3478?transport=udp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sigSvc, err := signaling.New(signaling.Config{
		Auth:                     stubBrowserAuth{},
		AllowLoopbackHTTPForTest: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	h := newTestHarness(t, true, func(cfg *Config) {
		cfg.Signaling = sigSvc
		cfg.TURN = minter
	})

	// 1. PeerEncryptionRequired=true issues relay_only + WebRTC-only grant and BLOCKS fallback_wss!
	prepEnc, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal:              "owner",
		LineID:                 h.lineID,
		ExpectedCardID:         h.cardID,
		Direction:              "out",
		Callee:                 "+10005550101",
		OperationID:            "op-enc-call-1",
		MediaPrivacyPolicy:     telephony.MediaPrivacyRelayOnly,
		PeerEncryptionRequired: true,
	})
	if err != nil {
		t.Fatalf("Prepare(peer_encryption_required) = %v", err)
	}
	if prepEnc.SignalingGrant == "" || prepEnc.SignalingWSPath != "/v1/signaling/ws" || len(prepEnc.ICEServers) == 0 {
		t.Fatalf("missing private WebRTC signaling/TURN grant: %+v", prepEnc)
	}
	if _, err := h.service.ExecuteAction(context.Background(), ActionRequest{
		Principal: "owner", AdmissionID: prepEnc.AdmissionID, Action: "fallback_wss",
		OperationID: "op-fb-blocked", OwnerLeaseID: prepEnc.OwnerLeaseID,
	}); !errors.Is(err, ErrPeerEncryptionRequired) {
		t.Fatalf("fallback_wss with peer_encryption_required = %v, want ErrPeerEncryptionRequired", err)
	}
	if err := h.service.Release("owner", prepEnc.AdmissionID); err != nil {
		t.Fatalf("Release(prepEnc) = %v", err)
	}

	// 2. PeerEncryptionRequired=false allows zero-redial preflight fallback to Core WSS,
	// preserving EXACT CallID & OperationID while bumping MediaEpoch and issuing zero extra dials!
	prepFB, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal:              "owner",
		LineID:                 h.lineID,
		ExpectedCardID:         h.cardID,
		Direction:              "out",
		Callee:                 "+10005550102",
		OperationID:            "op-zero-redial-1",
		MediaPrivacyPolicy:     telephony.MediaPrivacyDirectAllowed,
		PeerEncryptionRequired: false,
	})
	if err != nil {
		t.Fatalf("Prepare(fallback) = %v", err)
	}
	if prepFB.TransportTier != telephony.TransportWebRTCDirect {
		t.Fatalf("initial TransportTier = %q, want webrtc_direct", prepFB.TransportTier)
	}
	fbRes, err := h.service.ExecuteAction(context.Background(), ActionRequest{
		Principal: "owner", AdmissionID: prepFB.AdmissionID, Action: "fallback_wss",
		OperationID: "op-fb-exec", OwnerLeaseID: prepFB.OwnerLeaseID, ReasonCode: "webrtc_preflight_timeout",
	})
	if err != nil {
		t.Fatalf("ExecuteAction(fallback_wss) = %v", err)
	}
	if fbRes.CallID != prepFB.CallID || fbRes.OperationID != prepFB.OperationID ||
		fbRes.TransportTier != telephony.TransportCoreWSS || fbRes.MediaEpoch <= prepFB.MediaEpoch {
		t.Fatalf("fallback_wss did not preserve CallID/OperationID or advance epoch: %+v vs %+v", fbRes, prepFB)
	}
	if got := h.agent.countAction(agentlink.TelephonyDial); got != 0 {
		t.Fatalf("preflight fallback unexpectedly issued dial: count=%d", got)
	}

	// Complete Core WSS canary and dial ONCE (exactly 1 TelephonyDial, zero redial!).
	conn := dialBrowserMedia(t, h.ts.URL, fbRes.WSPath, "owner")
	_, ready := completeCanaryHandshake(t, conn, prepFB)
	if !ready {
		t.Fatal("Core WSS canary after fallback failed")
	}
	commitRes, err := h.service.Commit(context.Background(), CommitRequest{
		Principal: "owner", AdmissionID: prepFB.AdmissionID, Action: "dial",
		OperationID: prepFB.OperationID, OwnerLeaseID: prepFB.OwnerLeaseID,
	})
	if err != nil || commitRes.CallID != prepFB.CallID {
		t.Fatalf("Commit after fallback = (%+v, %v)", commitRes, err)
	}
	if got := h.agent.countAction(agentlink.TelephonyDial); got != 1 {
		t.Fatalf("expected exactly 1 carrier dial (zero redial), got %d", got)
	}
}

func TestWebRTCPreflightTimeoutFallbackWSSRefreshesDeadlinesAndSignalsHost(t *testing.T) {
	clk := newTestClock(time.Date(2026, 12, 26, 14, 0, 0, 0, time.UTC))
	minter, err := turnrelay.NewCredentialMinter(strings.Repeat("x", 32), "mdd-fb", []string{"turn:198.51.100.30:3478?transport=udp"}, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	sigSvc, err := signaling.New(signaling.Config{
		Auth:                     stubBrowserAuth{},
		AllowLoopbackHTTPForTest: true,
		Now:                      clk.Now,
	})
	if err != nil {
		t.Fatal(err)
	}

	h := newTestHarness(t, true, func(cfg *Config) {
		cfg.Now = clk.Now
		cfg.Signaling = sigSvc
		cfg.TURN = minter
		cfg.PrepareBrowserAttachTTL = 10 * time.Second
		cfg.PrepareTotalTTL = 20 * time.Second
		cfg.WatchdogEvery = time.Hour
	})

	prep, err := h.service.Prepare(context.Background(), PrepareRequest{
		Principal:           "owner",
		LineID:              h.lineID,
		ExpectedCardID:      h.cardID,
		Direction:           "out",
		Callee:              "+14155550188",
		OperationID:         "op-fb-timeout-1",
		PreferredTransports: []telephony.TransportTier{telephony.TransportWebRTCDirect, telephony.TransportWebRTCTURN},
	})
	if err != nil {
		t.Fatalf("Prepare(WebRTC) = %v", err)
	}
	if prep.TransportTier != telephony.TransportWebRTCDirect {
		t.Fatalf("initial TransportTier = %q, want webrtc_direct", prep.TransportTier)
	}

	// Simulate an 11 s WebRTC preflight timeout (past the initial 10 s PrepareBrowserAttachTTL).
	clk.Advance(11 * time.Second)
	h.service.watchdogStep()
	if _, err := h.service.Get("owner", prep.AdmissionID); err != nil {
		t.Fatalf("WebRTC admission expired before fallback_wss: %v", err)
	}

	fbRes, err := h.service.ExecuteAction(context.Background(), ActionRequest{
		Principal:    "owner",
		AdmissionID:  prep.AdmissionID,
		Action:       "fallback_wss",
		OperationID:  "op-fb-action-1",
		OwnerLeaseID: prep.OwnerLeaseID,
		ReasonCode:   "webrtc_preflight_timeout",
	})
	if err != nil {
		t.Fatalf("ExecuteAction(fallback_wss) = %v", err)
	}
	if fbRes.CallID != prep.CallID || fbRes.OperationID != prep.OperationID ||
		fbRes.TransportTier != telephony.TransportCoreWSS || fbRes.MediaEpoch <= prep.MediaEpoch {
		t.Fatalf("unexpected fallback_wss result: %+v (prep=%+v)", fbRes, prep)
	}

	// Host MUST receive a strictly valid MediaSignalFallbackWSS to tear down dead WebRtcHostSession
	// while keeping the standby Core-WSS bridge alive (0 stop_media, 0 dial).
	signals := h.agent.receivedSignals()
	if len(signals) != 1 {
		t.Fatalf("expected 1 MediaSignalFallbackWSS sent to host, got %d (%+v)", len(signals), signals)
	}
	sig := signals[0]
	if sig.Kind != agentlink.MediaSignalFallbackWSS ||
		sig.CallID != prep.CallID ||
		sig.OperationID != prep.OperationID ||
		sig.LineID != h.lineID ||
		sig.CardID != h.cardID ||
		sig.MediaSessionID != prep.MediaSessionID ||
		sig.MediaEpoch != fbRes.MediaEpoch ||
		sig.EndpointRole != "caller" ||
		sig.TransportTier != string(telephony.TransportCoreWSS) ||
		sig.Reason != "webrtc_preflight_timeout" {
		t.Fatalf("unexpected MediaSignalFallbackWSS payload: %+v", sig)
	}
	if got := h.agent.countAction(agentlink.TelephonyStopMedia); got != 0 {
		t.Fatalf("fallback_wss unexpectedly sent stop_media (%d)", got)
	}
	if got := h.agent.countAction(agentlink.TelephonyDial); got != 0 {
		t.Fatalf("fallback_wss unexpectedly issued dial (%d)", got)
	}

	// At t = 11.5 s (and even t = 20.5 s, past original PrepareTotalTTL), watchdog MUST NOT expire
	// the freshly fallen-back Core-WSS admission before the refreshed attach/total windows elapse!
	clk.Advance(500 * time.Millisecond)
	h.service.watchdogStep()
	if _, err := h.service.Get("owner", prep.AdmissionID); err != nil {
		t.Fatalf("watchdog wrongly expired fallen-back Core-WSS session at t=11.5s: %v", err)
	}
	clk.Advance(9 * time.Second) // t = 20.5 s (< 11+10=21s attach window, < 11+20=31s total window)
	h.service.watchdogStep()
	if _, err := h.service.Get("owner", prep.AdmissionID); err != nil {
		t.Fatalf("watchdog wrongly expired fallen-back Core-WSS session at t=20.5s: %v", err)
	}

	// Attach browser WSS media, pass canary, and execute Commit("dial") with zero carrier redial!
	conn := dialBrowserMedia(t, h.ts.URL, fbRes.WSPath, "owner")
	_, ready := completeCanaryHandshake(t, conn, prep)
	if !ready {
		t.Fatal("Core WSS canary after 11 s WebRTC timeout fallback failed")
	}
	commitRes, err := h.service.Commit(context.Background(), CommitRequest{
		Principal:    "owner",
		AdmissionID:  prep.AdmissionID,
		Action:       "dial",
		OperationID:  prep.OperationID,
		OwnerLeaseID: prep.OwnerLeaseID,
	})
	if err != nil || commitRes.State != "active" || commitRes.CallID != prep.CallID {
		t.Fatalf("Commit(dial) after 11 s fallback = (%+v, %v)", commitRes, err)
	}
	if got := h.agent.countAction(agentlink.TelephonyDial); got != 1 {
		t.Fatalf("expected exactly 1 carrier dial (zero redial), got %d", got)
	}
}
