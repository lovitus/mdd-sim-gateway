package cellularmedia

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
)

const serviceTestToken = "0123456789abcdef0123456789abcdef"

type fakeBrowserAuth struct{}

func (fakeBrowserAuth) VerifyBrowserSession(_ context.Context, request *http.Request) (string, error) {
	cookie, err := request.Cookie("test-session")
	if err != nil || cookie.Value != "browser-token" {
		return "", errors.New("not authenticated")
	}
	return "admin-1", nil
}

func (fakeBrowserAuth) AuthorizeBrowserMutation(request *http.Request) (string, error) {
	subject, err := (fakeBrowserAuth{}).VerifyBrowserSession(request.Context(), request)
	if err != nil || request.Header.Get("X-MDD-CSRF-Token") != "csrf-1" {
		return "", errors.New("mutation denied")
	}
	return subject, nil
}

type fakeCatalog struct{ line linecatalog.Line }

func (catalog fakeCatalog) Get(id string) (linecatalog.Line, error) {
	if id != catalog.line.ID {
		return linecatalog.Line{}, linecatalog.ErrNotFound
	}
	return catalog.line, nil
}

type fakeAgentRuntime struct {
	mu           sync.Mutex
	mediaURL     string
	client       *http.Client
	socket       *websocket.Conn
	dials        int
	dtmfs        int
	dtmfSignal   string
	dtmfLease    string
	renewals     int
	hangups      int
	rejects      int
	mediaStops   int
	hungUp       chan struct{}
	mediaStopped chan struct{}
	onDial       func(agentlink.ModemRequest) (agentlink.ModemResponse, error)
	onRenew      func(agentlink.ModemRequest) (agentlink.ModemResponse, error)
	onAnswer     func(agentlink.ModemRequest) (agentlink.ModemResponse, error)
}

func (runtime *fakeAgentRuntime) ResolveModemTargetForCardAction(cardID string, _ agentlink.ModemAction) (agentlink.ModemTarget, error) {
	if cardID != "8985200000000000001" {
		return agentlink.ModemTarget{}, agentlink.ErrModemOffline
	}
	return agentlink.ModemTarget{
		AgentID: "agent-1", ProcessGeneration: "generation-1", AttachmentID: "attachment-1",
		EquipmentID: "862547055201716", CardID: cardID,
	}, nil
}

func (runtime *fakeAgentRuntime) Status(agentID string) (agentlink.ConnectionStatus, bool) {
	if agentID != "agent-1" {
		return agentlink.ConnectionStatus{}, false
	}
	return agentlink.ConnectionStatus{AgentID: "agent-1", ProcessGeneration: "generation-1",
		Topology: &agentlink.TopologySnapshot{ModemCondition: agentlink.ModemReady, Modems: []agentlink.ModemFact{{
			AttachmentID: "attachment-1", EquipmentID: "862547055201716", Condition: "ready",
			AT:  agentlink.ModemATControlFact{State: "ready", CallSignalling: true},
			SIM: agentlink.ModemSIMFact{State: "ready", ICCID: "8985200000000000001", SessionGeneration: "session-1"},
		}}}}, true
}

func (runtime *fakeAgentRuntime) ExecuteModemMedia(ctx context.Context, agentID, generation string, request agentlink.ModemMediaRequest) (agentlink.ModemMediaResponse, error) {
	response := agentlink.ModemMediaResponse{
		OperationID: request.OperationID, AttachmentID: request.AttachmentID,
		EquipmentID: request.EquipmentID, CardID: request.CardID, SessionID: request.SessionID,
	}
	if agentID != "agent-1" || generation != "generation-1" {
		return response, agentlink.ErrGenerationMismatch
	}
	if request.Action == agentlink.ModemMediaStop {
		runtime.mu.Lock()
		runtime.mediaStops++
		if runtime.socket != nil {
			runtime.socket.CloseNow()
			runtime.socket = nil
		}
		stopped := runtime.mediaStopped
		runtime.mu.Unlock()
		if stopped != nil {
			select {
			case <-stopped:
			default:
				close(stopped)
			}
		}
		response.State = "stopped"
		return response, nil
	}
	headers := http.Header{
		"Authorization":          {"Bearer " + serviceTestToken},
		"X-MDD-Agent-ID":         {"agent-1"},
		"X-MDD-Agent-Generation": {"generation-1"},
		"X-MDD-Media-Session":    {request.SessionID},
		"X-MDD-Media-Token":      {request.MediaToken},
	}
	socket, _, err := websocket.Dial(ctx, runtime.mediaURL, &websocket.DialOptions{
		HTTPClient: runtime.client, HTTPHeader: headers, CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return response, err
	}
	messageType, _, err := socket.Read(ctx)
	if err != nil || messageType != websocket.MessageText {
		socket.CloseNow()
		return response, errors.New("missing broker acknowledgement")
	}
	runtime.mu.Lock()
	runtime.socket = socket
	runtime.mu.Unlock()
	go func() {
		for {
			messageType, payload, err := socket.Read(context.Background())
			if err != nil {
				return
			}
			if messageType == websocket.MessageBinary {
				_ = socket.Write(context.Background(), websocket.MessageBinary, payload)
			}
		}
	}()
	response.State = "ready"
	return response, nil
}

func (runtime *fakeAgentRuntime) ExecuteModem(_ context.Context, agentID, generation string, request agentlink.ModemRequest) (agentlink.ModemResponse, error) {
	response := agentlink.ModemResponse{
		OperationID: request.OperationID, AttachmentID: request.AttachmentID,
		EquipmentID: request.EquipmentID, CardID: request.CardID,
	}
	if agentID != "agent-1" || generation != "generation-1" {
		return response, agentlink.ErrGenerationMismatch
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	switch request.Action {
	case agentlink.ModemCallDial:
		runtime.dials++
		if runtime.onDial != nil {
			fn := runtime.onDial
			runtime.mu.Unlock()
			res, err := fn(request)
			runtime.mu.Lock()
			return res, err
		}
		response.Call = &agentlink.ModemCallResult{
			State: "dialing", Direction: "out", Number: request.Number,
			ObservedAt: time.Now(), Authoritative: true,
		}
		response.Lease = &agentlink.ModemLeaseResult{LeaseID: request.LeaseID, ExpiresAt: time.Now().Add(10 * time.Second)}
	case agentlink.ModemCallAnswer:
		if runtime.onAnswer != nil {
			fn := runtime.onAnswer
			runtime.mu.Unlock()
			res, err := fn(request)
			runtime.mu.Lock()
			return res, err
		}
		response.Call = &agentlink.ModemCallResult{
			State: "active", Direction: "in", Number: request.Number,
			NativeCallIndex: request.NativeCallIndex, VoiceCalls: 1,
			ObservedAt: time.Now(), Authoritative: true,
		}
		response.Lease = &agentlink.ModemLeaseResult{LeaseID: request.LeaseID, ExpiresAt: time.Now().Add(10 * time.Second)}
	case agentlink.ModemCallRenew:
		runtime.renewals++
		if runtime.onRenew != nil {
			fn := runtime.onRenew
			runtime.mu.Unlock()
			res, err := fn(request)
			runtime.mu.Lock()
			return res, err
		}
		response.Lease = &agentlink.ModemLeaseResult{LeaseID: request.LeaseID, ExpiresAt: time.Now().Add(10 * time.Second)}
	case agentlink.ModemCallDTMF:
		runtime.dtmfs++
		runtime.dtmfSignal, runtime.dtmfLease = request.Signal, request.LeaseID
		response.Call = &agentlink.ModemCallResult{
			State: "active", Direction: "out", Number: "+852123",
			ObservedAt: time.Now(), Authoritative: true,
		}
	case agentlink.ModemCallHangup:
		runtime.hangups++
		response.Call = &agentlink.ModemCallResult{
			State: "idle", ObservedAt: time.Now(), Authoritative: true,
			TerminalConfirmed: true, Strategy: "chup",
		}
		select {
		case <-runtime.hungUp:
		default:
			close(runtime.hungUp)
		}
	case agentlink.ModemCallReject:
		runtime.rejects++
		response.Call = &agentlink.ModemCallResult{State: "idle", ObservedAt: time.Now(), Authoritative: true,
			TerminalConfirmed: true, Strategy: "incoming_chup"}
	}
	return response, nil
}

func TestCellularMediaCanaryDialAndTenSecondGuard(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
		return serviceTestToken, nil
	}), nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	var clockMu sync.Mutex
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
	runtime := &fakeAgentRuntime{hungUp: make(chan struct{})}
	service, err := New(Config{
		Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker, Now: clock,
		Catalog: fakeCatalog{line: linecatalog.Line{
			SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: "8985200000000000001",
			SIM: linecatalog.SIMConfig{IMEI: "862547055201716"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	mux := http.NewServeMux()
	mux.Handle("/v1/agent/media/ws", broker)
	mux.Handle("/v1/cellular/media/leases", service)
	mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
	mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
	server := httptest.NewServer(mux)
	defer server.Close()
	runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
	runtime.client = server.Client()

	leaseResponse := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/cellular/media/leases",
		map[string]string{"line_id": "line-1", "call_id": "call-1", "expected_card_id": "8985200000000000001"})
	if leaseResponse.StatusCode != http.StatusCreated {
		t.Fatalf("lease status=%d body=%s", leaseResponse.StatusCode, readBody(leaseResponse))
	}
	var lease struct {
		SessionID string `json:"session_id"`
		WSPath    string `json:"ws_path"`
	}
	if json.NewDecoder(leaseResponse.Body).Decode(&lease) != nil || lease.SessionID == "" {
		t.Fatal("invalid cellular media lease response")
	}
	leaseResponse.Body.Close()
	browserURL := strings.Replace(server.URL, "http://", "ws://", 1) + lease.WSPath
	browser, _, err := websocket.Dial(context.Background(), browserURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Origin": {server.URL}, "Cookie": {"test-session=browser-token"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.CloseNow()
	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.hello", "version": 1, "session_id": lease.SessionID, "ticket": "call-1",
	})
	claimed := readBrowserJSON(t, browser)
	challenge := claimed["challenge"].(string)
	if claimed["type"] != "browser.media.claimed" || challenge == "" {
		t.Fatalf("claimed=%+v", claimed)
	}
	if started := readBrowserJSON(t, browser); started["type"] != "browser.media.started" || started["purpose"] != "canary" {
		t.Fatalf("started=%+v", started)
	}
	frame := make([]byte, pcmFrameBytes)
	for index := range frame {
		frame[index] = 0x20
	}
	for range 5 {
		if err := browser.Write(context.Background(), websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
	}
	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.evidence", "version": 1, "challenge": challenge,
		"capture_callbacks": 2, "playback_callbacks": 2, "played_frames": 2,
	})
	ready := false
	readContext, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRead()
	for !ready {
		messageType, payload, err := browser.Read(readContext)
		if err != nil {
			t.Fatal(err)
		}
		if messageType == websocket.MessageText {
			var message map[string]any
			if json.Unmarshal(payload, &message) == nil && message["type"] == "browser.media.ready" {
				ready = true
			}
		}
	}

	wrongCard := doJSON(t, server.Client(), http.MethodPost,
		server.URL+"/v1/lines/line-1/cellular/calls/start", map[string]string{
			"operation_id": "wrong-card", "session_id": lease.SessionID, "callee": "+15550100124",
			"expected_card_id": "8985200000000000999",
		})
	if wrongCard.StatusCode != http.StatusConflict || !strings.Contains(readBody(wrongCard), "paid_action_card_mismatch") {
		t.Fatal("wrong SIM identity was not rejected before cellular dial")
	}
	runtime.mu.Lock()
	unsafeDials := runtime.dials
	runtime.mu.Unlock()
	if unsafeDials != 0 {
		t.Fatalf("wrong SIM identity reached Agent dial: count=%d", unsafeDials)
	}

	startResponse := doJSON(t, server.Client(), http.MethodPost,
		server.URL+"/v1/lines/line-1/cellular/calls/start", map[string]string{
			"operation_id": "dial-1", "session_id": lease.SessionID, "callee": "+15550100124",
			"expected_card_id": "8985200000000000001",
		})
	if startResponse.StatusCode != http.StatusOK {
		t.Fatalf("start status=%d body=%s", startResponse.StatusCode, readBody(startResponse))
	}
	startResponse.Body.Close()
	runtime.mu.Lock()
	dials := runtime.dials
	runtime.mu.Unlock()
	if dials != 1 {
		t.Fatalf("dial count=%d", dials)
	}
	dtmfResponse := doJSON(t, server.Client(), http.MethodPost,
		server.URL+"/v1/lines/line-1/cellular/calls/dtmf", map[string]string{
			"operation_id": "dtmf-1", "session_id": lease.SessionID, "signal": "5",
		})
	if dtmfResponse.StatusCode != http.StatusOK {
		t.Fatalf("DTMF status=%d body=%s", dtmfResponse.StatusCode, readBody(dtmfResponse))
	}
	dtmfResponse.Body.Close()
	runtime.mu.Lock()
	dtmfs, dtmfSignal, dtmfLease := runtime.dtmfs, runtime.dtmfSignal, runtime.dtmfLease
	runtime.mu.Unlock()
	if dtmfs != 1 || dtmfSignal != "5" || dtmfLease != lease.SessionID {
		t.Fatalf("DTMF count=%d signal=%q lease=%q", dtmfs, dtmfSignal, dtmfLease)
	}

	clockMu.Lock()
	now = now.Add(11 * time.Second)
	clockMu.Unlock()
	service.sweep(clock())
	select {
	case <-runtime.hungUp:
	case <-time.After(3 * time.Second):
		t.Fatal("10-second browser heartbeat guard did not hang up")
	}
	runtime.mu.Lock()
	hangups := runtime.hangups
	runtime.mu.Unlock()
	if hangups != 1 {
		t.Fatalf("hangup count=%d", hangups)
	}
	service.sweep(clock().Add(time.Minute))
	time.Sleep(50 * time.Millisecond)
	runtime.mu.Lock()
	hangups = runtime.hangups
	runtime.mu.Unlock()
	if hangups != 1 {
		t.Fatalf("terminal guard repeated hangup: count=%d", hangups)
	}
}

func TestCallStartUncertaintyClassification(t *testing.T) {
	for _, test := range []struct {
		name      string
		err       error
		uncertain bool
	}{
		{"lost Core Agent response", errors.New("connection closed"), true},
		{"Agent operation timeout", &agentlink.RemoteError{Kind: "transport", Code: "modem_operation_timeout"}, true},
		{"Agent retained paid lease", &agentlink.RemoteError{Kind: "failed", Code: "modem_call_start_uncertain"}, true},
		{"definite AT unavailable", &agentlink.RemoteError{Kind: "not_ready", Code: "modem_at_unavailable"}, false},
		{"definite lease conflict", &agentlink.RemoteError{Kind: "conflict", Code: "modem_call_lease_conflict"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := callStartUncertain(test.err); got != test.uncertain {
				t.Fatalf("callStartUncertain(%v)=%t want %t", test.err, got, test.uncertain)
			}
		})
	}
}

func TestCellularTelephoneContractMatchesAgentDialContract(t *testing.T) {
	for _, value := range []string{"+15550100123", "555", "1"} {
		if !validTelephone(value) {
			t.Errorf("valid cellular number rejected: %q", value)
		}
	}
	for _, value := range []string{"", "+", "12 34", "ATD123"} {
		if validTelephone(value) {
			t.Errorf("invalid cellular number accepted: %q", value)
		}
	}
}

func TestPrepareDoesNotTreatVoWiFiProviderEnabledAsCellularCapability(t *testing.T) {
	line := linecatalog.Line{
		SchemaVersion: 1, ID: "cellular-only", Enabled: false, CardID: "8985200000000000001",
		SIM: linecatalog.SIMConfig{IMEI: "862547055201716"},
	}
	cardID, ready := cellularTargetIdentity(line)
	if line.Enabled || !ready || cardID != line.CardID {
		t.Fatalf("cellular-only target was rejected: card=%q ready=%t", cardID, ready)
	}
}

func TestIncomingClaimIsSharedAcrossBrowsersAndExactFence(t *testing.T) {
	calls, err := callhistory.Open(filepath.Join(t.TempDir(), "calls.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer calls.Close()
	now := time.Now().UTC()
	source := callhistory.CellularCallSource{IncomingEventID: "incoming-1", LastEventID: "event-1", Revision: 1,
		LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
		AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
		SIMSessionGeneration: "session-1", Occurrence: 1, NativeCallIndex: 4, State: "ringing_in",
		Direction: "in", Number: "+44123", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
	if stored, err := calls.AcceptCellularEvent(source); err != nil || !stored {
		t.Fatalf("seed stored=%t err=%v", stored, err)
	}
	service := &Service{config: Config{Agents: &fakeAgentRuntime{}, Incoming: calls, Now: func() time.Time { return now },
		Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", CardID: source.CardID}}},
		sessions: map[string]*session{}, claims: map[string]*incomingClaim{}}
	if _, claim, _, err := service.claimIncoming("browser-a", "line-1", "reject-a", "reject", "incoming-1",
		source.CardID, source.SIMSessionGeneration, source.NativeCallIndex, source.Occurrence); err != nil || claim == nil {
		t.Fatalf("first claim=%+v err=%v", claim, err)
	}
	if _, _, _, err := service.claimIncoming("browser-b", "line-1", "reject-b", "reject", "incoming-1",
		source.CardID, source.SIMSessionGeneration, source.NativeCallIndex, source.Occurrence); !errors.Is(err, errIncomingClaimed) {
		t.Fatalf("second browser claim err=%v", err)
	}
	if _, claim, _, err := service.claimIncoming("browser-a", "line-1", "reject-a", "reject", "incoming-1",
		source.CardID, source.SIMSessionGeneration, source.NativeCallIndex, source.Occurrence); err != nil || claim.operationID != "reject-a" {
		t.Fatalf("same operation replay claim=%+v err=%v", claim, err)
	}
	if _, _, _, err := service.claimIncoming("browser-a", "line-1", "reject-a", "reject", "incoming-1",
		source.CardID, "wrong-session", source.NativeCallIndex, source.Occurrence); !errors.Is(err, errIncomingClaimed) {
		t.Fatalf("same operation changed fence err=%v", err)
	}
	service.releaseClaim("incoming-1", "reject-a")
	if _, _, _, err := service.claimIncoming("browser-a", "line-1", "reject-c", "reject", "incoming-1",
		source.CardID, "wrong-session", source.NativeCallIndex, source.Occurrence); !errors.Is(err, errIncomingStale) {
		t.Fatalf("changed SIM session err=%v", err)
	}
}

func TestIncomingRejectIsExactAndNeverRepeatedWithANewOperation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
		return serviceTestToken, nil
	}), nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := callhistory.Open(filepath.Join(t.TempDir(), "calls.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer calls.Close()
	now := time.Now().UTC()
	source := callhistory.CellularCallSource{IncomingEventID: "incoming-2", LastEventID: "event-2", Revision: 1,
		LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
		AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
		SIMSessionGeneration: "session-1", Occurrence: 3, NativeCallIndex: 6, State: "ringing_in",
		Direction: "in", Number: "+44123", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
	if _, err := calls.AcceptCellularEvent(source); err != nil {
		t.Fatal(err)
	}
	runtime := &fakeAgentRuntime{hungUp: make(chan struct{})}
	service, err := New(Config{Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker,
		Incoming: calls, Calls: calls, Now: func() time.Time { return now },
		Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", CardID: source.CardID}}})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	mux := http.NewServeMux()
	mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
	server := httptest.NewServer(mux)
	defer server.Close()
	body := map[string]any{"operation_id": "reject-exact-1", "incoming_event_id": source.IncomingEventID,
		"expected_card_id": source.CardID, "sim_session_generation": source.SIMSessionGeneration,
		"native_call_index": source.NativeCallIndex, "call_occurrence": source.Occurrence}
	response := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/reject", body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("reject status=%d body=%s", response.StatusCode, readBody(response))
	}
	response.Body.Close()
	runtime.mu.Lock()
	rejects := runtime.rejects
	runtime.mu.Unlock()
	if rejects != 1 {
		t.Fatalf("reject count=%d", rejects)
	}
	response = doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/reject", body)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("same-operation reject status=%d body=%s", response.StatusCode, readBody(response))
	}
	response.Body.Close()
	body["operation_id"] = "reject-exact-2"
	response = doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/reject", body)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("second reject status=%d body=%s", response.StatusCode, readBody(response))
	}
	runtime.mu.Lock()
	rejects = runtime.rejects
	runtime.mu.Unlock()
	if rejects != 1 {
		t.Fatalf("uncertain/new operation repeated reject: %d", rejects)
	}
}

func doJSON(t *testing.T, client *http.Client, method, url string, value any) *http.Response {
	t.Helper()
	payload, _ := json.Marshal(value)
	request, _ := http.NewRequest(method, url, bytes.NewReader(payload))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Cookie", "test-session=browser-token")
	request.Header.Set("X-MDD-CSRF-Token", "csrf-1")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func readBody(response *http.Response) string {
	payload, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return string(payload)
}

func writeBrowserJSON(t *testing.T, socket *websocket.Conn, value any) {
	t.Helper()
	payload, _ := json.Marshal(value)
	if err := socket.Write(context.Background(), websocket.MessageText, payload); err != nil {
		t.Fatal(err)
	}
}

func readBrowserJSON(t *testing.T, socket *websocket.Conn) map[string]any {
	t.Helper()
	messageType, payload, err := socket.Read(context.Background())
	if err != nil || messageType != websocket.MessageText {
		t.Fatalf("browser JSON type=%v err=%v", messageType, err)
	}
	var value map[string]any
	if err := json.Unmarshal(payload, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

type recordingCallRecorder struct {
	mu             sync.Mutex
	starts         int
	actives        int
	finishes       []string
	finishAttempts int
	failFinishes   int
}

func (r *recordingCallRecorder) Start(_, _, _, _, _ string, _ time.Time) error {
	r.mu.Lock()
	r.starts++
	r.mu.Unlock()
	return nil
}

func (r *recordingCallRecorder) Active(_, _, _ string, _ time.Time) error {
	r.mu.Lock()
	r.actives++
	r.mu.Unlock()
	return nil
}

func (r *recordingCallRecorder) Finish(_, _, _, status string, _ time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finishAttempts++
	if r.failFinishes > 0 {
		r.failFinishes--
		return errors.New("transient call history finish failure")
	}
	r.finishes = append(r.finishes, status)
	return nil
}

func prepareCanaryBrowser(t *testing.T, server *httptest.Server, leaseBody map[string]any) (string, *websocket.Conn) {
	t.Helper()
	leaseResponse := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/cellular/media/leases", leaseBody)
	if leaseResponse.StatusCode != http.StatusCreated {
		t.Fatalf("lease status=%d body=%s", leaseResponse.StatusCode, readBody(leaseResponse))
	}
	var lease struct {
		SessionID string `json:"session_id"`
		WSPath    string `json:"ws_path"`
	}
	if json.NewDecoder(leaseResponse.Body).Decode(&lease) != nil || lease.SessionID == "" {
		t.Fatal("invalid cellular media lease response")
	}
	leaseResponse.Body.Close()
	browserURL := strings.Replace(server.URL, "http://", "ws://", 1) + lease.WSPath
	browser, _, err := websocket.Dial(context.Background(), browserURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Origin": {server.URL}, "Cookie": {"test-session=browser-token"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ticket, _ := leaseBody["call_id"].(string)
	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.hello", "version": 1, "session_id": lease.SessionID, "ticket": ticket,
	})
	claimed := readBrowserJSON(t, browser)
	challenge := claimed["challenge"].(string)
	_ = readBrowserJSON(t, browser)
	frame := make([]byte, pcmFrameBytes)
	for index := range frame {
		frame[index] = 0x20
	}
	for range 5 {
		if err := browser.Write(context.Background(), websocket.MessageBinary, frame); err != nil {
			t.Fatal(err)
		}
	}
	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.evidence", "version": 1, "challenge": challenge,
		"capture_callbacks": 2, "playback_callbacks": 2, "played_frames": 2,
	})
	readContext, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRead()
	for {
		messageType, payload, err := browser.Read(readContext)
		if err != nil {
			t.Fatal(err)
		}
		if messageType == websocket.MessageText {
			var message map[string]any
			if json.Unmarshal(payload, &message) == nil && message["type"] == "browser.media.ready" {
				return lease.SessionID, browser
			}
		}
	}
}

func readCallStatus(t *testing.T, client *http.Client, baseURL, lineID string) []map[string]any {
	t.Helper()
	request, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/lines/"+lineID+"/cellular/calls/status", nil)
	request.Header.Set("Cookie", "test-session=browser-token")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.StatusCode, readBody(response))
	}
	var payload struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	return payload.Sessions
}

func startBrowserCloseWait(browser *websocket.Conn) <-chan error {
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for {
			_, _, err := browser.Read(ctx)
			if err != nil {
				done <- err
				return
			}
		}
	}()
	return done
}

func assertBrowserNormalClose(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if status := websocket.CloseStatus(err); status != websocket.StatusNormalClosure {
			t.Fatalf("browser WS close status=%v err=%v, want StatusNormalClosure", status, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for browser WS normal close")
	}
}

func TestCellularCallDeferredActiveCallStateExposureAndRemoteHangup(t *testing.T) {
	t.Run("dialing to ringing_out to active to remote idle", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
			return serviceTestToken, nil
		}), nil, 4)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		var clockMu sync.Mutex
		clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
		recorder := &recordingCallRecorder{}
		renewResults := []agentlink.ModemResponse{
			{
				Call:  &agentlink.ModemCallResult{State: "ringing_out", Direction: "out", Number: "+15550100124", ObservedAt: now, Authoritative: true},
				Lease: &agentlink.ModemLeaseResult{ExpiresAt: now.Add(10 * time.Second)},
			},
			{
				Call:  &agentlink.ModemCallResult{State: "active", Direction: "out", Number: "+15550100124", ObservedAt: now, Authoritative: true},
				Lease: &agentlink.ModemLeaseResult{ExpiresAt: now.Add(10 * time.Second)},
			},
			{
				Call:  &agentlink.ModemCallResult{State: "active", Direction: "out", Number: "+15550100124", ObservedAt: now, Authoritative: true},
				Lease: &agentlink.ModemLeaseResult{ExpiresAt: now.Add(10 * time.Second)},
			},
			{
				Call: &agentlink.ModemCallResult{State: "idle", ObservedAt: now, Authoritative: true, TerminalConfirmed: true, Strategy: "remote_idle"},
			},
		}
		renewIndex := 0
		runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
		runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
			res := renewResults[renewIndex]
			renewIndex++
			res.OperationID, res.AttachmentID, res.EquipmentID, res.CardID = req.OperationID, req.AttachmentID, req.EquipmentID, req.CardID
			if res.Lease != nil {
				leaseCopy := *res.Lease
				leaseCopy.LeaseID = req.LeaseID
				res.Lease = &leaseCopy
			}
			return res, nil
		}
		service, err := New(Config{
			Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker, Calls: recorder, Now: clock,
			Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: "8985200000000000001"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		mux := http.NewServeMux()
		mux.Handle("/v1/agent/media/ws", broker)
		mux.Handle("/v1/cellular/media/leases", service)
		mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
		mux.Handle("GET /v1/lines/{lineID}/cellular/calls/{operation}", service)
		mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
		server := httptest.NewServer(mux)
		defer server.Close()
		runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
		runtime.client = server.Client()

		sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
			"line_id": "line-1", "call_id": "call-out-1", "expected_card_id": "8985200000000000001",
		})
		defer browser.CloseNow()

		startResponse := doJSON(t, server.Client(), http.MethodPost,
			server.URL+"/v1/lines/line-1/cellular/calls/start", map[string]string{
				"operation_id": "dial-1", "session_id": sessionID, "callee": "+15550100124",
				"expected_card_id": "8985200000000000001",
			})
		if startResponse.StatusCode != http.StatusOK {
			t.Fatalf("start status=%d body=%s", startResponse.StatusCode, readBody(startResponse))
		}
		startResponse.Body.Close()

		// Immediately after dial ("dialing"): Calls.Active must NOT be called yet, status exposes call_state="dialing".
		recorder.mu.Lock()
		if recorder.starts != 1 || recorder.actives != 0 {
			t.Fatalf("after dial: starts=%d actives=%d", recorder.starts, recorder.actives)
		}
		recorder.mu.Unlock()
		sessions := readCallStatus(t, server.Client(), server.URL, "line-1")
		if len(sessions) != 1 || sessions[0]["phase"] != "active" || sessions[0]["call_state"] != "dialing" {
			t.Fatalf("status after dial=%+v", sessions)
		}

		current := service.lookup(sessionID)
		if current == nil {
			t.Fatal("session missing")
		}

		// Renew #1: ringing_out -> still no Calls.Active, call_state="ringing_out".
		service.renew(current)
		recorder.mu.Lock()
		if recorder.actives != 0 {
			t.Fatalf("ringing_out prematurely invoked Calls.Active: %d", recorder.actives)
		}
		recorder.mu.Unlock()
		sessions = readCallStatus(t, server.Client(), server.URL, "line-1")
		if len(sessions) != 1 || sessions[0]["call_state"] != "ringing_out" {
			t.Fatalf("status after ringing_out=%+v", sessions)
		}

		// Renew #2: active -> Calls.Active invoked exactly once, call_state="active".
		service.renew(current)
		recorder.mu.Lock()
		if recorder.actives != 1 {
			t.Fatalf("active did not invoke Calls.Active once: %d", recorder.actives)
		}
		recorder.mu.Unlock()
		sessions = readCallStatus(t, server.Client(), server.URL, "line-1")
		if len(sessions) != 1 || sessions[0]["call_state"] != "active" {
			t.Fatalf("status after active=%+v", sessions)
		}

		// Renew #3: active again -> Calls.Active NOT duplicated.
		service.renew(current)
		recorder.mu.Lock()
		if recorder.actives != 1 {
			t.Fatalf("second active renew duplicated Calls.Active: %d", recorder.actives)
		}
		recorder.mu.Unlock()

		// Renew #4: confirmed remote idle -> finish call, close browser WS with 1000, stop agent media, remove session.
		closed := startBrowserCloseWait(browser)
		service.renew(current)
		assertBrowserNormalClose(t, closed)
		select {
		case <-runtime.mediaStopped:
		case <-time.After(2 * time.Second):
			t.Fatal("agent media was not stopped on remote idle")
		}
		recorder.mu.Lock()
		if len(recorder.finishes) != 1 || recorder.finishes[0] != "ended" {
			t.Fatalf("finishes=%+v", recorder.finishes)
		}
		recorder.mu.Unlock()
		if sessions := readCallStatus(t, server.Client(), server.URL, "line-1"); len(sessions) != 0 {
			t.Fatalf("ended session still listed: %+v", sessions)
		}

		// Advancing clock and sweeping must NOT schedule another renew or hangup.
		clockMu.Lock()
		now = now.Add(time.Minute)
		clockMu.Unlock()
		service.sweep(clock())
		time.Sleep(50 * time.Millisecond)
		runtime.mu.Lock()
		if runtime.renewals != 4 || runtime.hangups != 0 {
			t.Fatalf("post-idle activity: renewals=%d hangups=%d", runtime.renewals, runtime.hangups)
		}
		runtime.mu.Unlock()
	})

	t.Run("remote hangup during ringing_out never records Active", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
			return serviceTestToken, nil
		}), nil, 4)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		recorder := &recordingCallRecorder{}
		step := 0
		runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
		runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
			step++
			resp := agentlink.ModemResponse{
				OperationID: req.OperationID, AttachmentID: req.AttachmentID,
				EquipmentID: req.EquipmentID, CardID: req.CardID,
			}
			if step == 1 {
				resp.Call = &agentlink.ModemCallResult{State: "ringing_out", Direction: "out", Number: "+15550100124", ObservedAt: now, Authoritative: true}
				resp.Lease = &agentlink.ModemLeaseResult{LeaseID: req.LeaseID, ExpiresAt: now.Add(10 * time.Second)}
				return resp, nil
			}
			resp.Call = &agentlink.ModemCallResult{State: "idle", ObservedAt: now, Authoritative: true, TerminalConfirmed: true, Strategy: "remote_idle"}
			return resp, nil
		}
		service, err := New(Config{
			Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker, Calls: recorder, Now: func() time.Time { return now },
			Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: "8985200000000000001"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		mux := http.NewServeMux()
		mux.Handle("/v1/agent/media/ws", broker)
		mux.Handle("/v1/cellular/media/leases", service)
		mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
		mux.Handle("GET /v1/lines/{lineID}/cellular/calls/{operation}", service)
		mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
		server := httptest.NewServer(mux)
		defer server.Close()
		runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
		runtime.client = server.Client()

		sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
			"line_id": "line-1", "call_id": "call-ring-drop", "expected_card_id": "8985200000000000001",
		})
		defer browser.CloseNow()
		startResp := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/start", map[string]string{
			"operation_id": "dial-ring-drop", "session_id": sessionID, "callee": "+15550100124", "expected_card_id": "8985200000000000001",
		})
		if startResp.StatusCode != http.StatusOK {
			t.Fatalf("start=%d %s", startResp.StatusCode, readBody(startResp))
		}
		startResp.Body.Close()

		current := service.lookup(sessionID)
		service.renew(current)
		closed := startBrowserCloseWait(browser)
		service.renew(current)
		assertBrowserNormalClose(t, closed)
		select {
		case <-runtime.mediaStopped:
		case <-time.After(2 * time.Second):
			t.Fatal("agent media did not stop on ringing_out remote hangup")
		}
		recorder.mu.Lock()
		if recorder.actives != 0 || len(recorder.finishes) != 1 || recorder.finishes[0] != "ended" {
			t.Fatalf("actives=%d finishes=%+v", recorder.actives, recorder.finishes)
		}
		recorder.mu.Unlock()
	})

	t.Run("incoming answered call remote hangup marks incoming ended", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
			return serviceTestToken, nil
		}), nil, 4)
		if err != nil {
			t.Fatal(err)
		}
		calls, err := callhistory.Open(filepath.Join(t.TempDir(), "calls.db"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer calls.Close()
		now := time.Now().UTC()
		source := callhistory.CellularCallSource{IncomingEventID: "incoming-remote-end", LastEventID: "event-re-1", Revision: 1,
			LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
			AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
			SIMSessionGeneration: "session-1", Occurrence: 2, NativeCallIndex: 1, State: "ringing_in",
			Direction: "in", Number: "+15550100999", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
		if _, err := calls.AcceptCellularEvent(source); err != nil {
			t.Fatal(err)
		}
		runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
		runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
			return agentlink.ModemResponse{
				OperationID: req.OperationID, AttachmentID: req.AttachmentID,
				EquipmentID: req.EquipmentID, CardID: req.CardID,
				Call: &agentlink.ModemCallResult{State: "idle", ObservedAt: now, Authoritative: true, TerminalConfirmed: true, Strategy: "remote_idle"},
			}, nil
		}
		service, err := New(Config{
			Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker,
			Calls: calls, Incoming: calls, Now: func() time.Time { return now },
			Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: source.CardID}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		mux := http.NewServeMux()
		mux.Handle("/v1/agent/media/ws", broker)
		mux.Handle("/v1/cellular/media/leases", service)
		mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
		mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
		server := httptest.NewServer(mux)
		defer server.Close()
		runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
		runtime.client = server.Client()

		sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
			"line_id": "line-1", "call_id": source.IncomingEventID, "expected_card_id": source.CardID,
			"operation_id": "answer-op-1", "incoming_event_id": source.IncomingEventID,
			"sim_session_generation": source.SIMSessionGeneration,
			"native_call_index":      source.NativeCallIndex, "call_occurrence": source.Occurrence,
		})
		defer browser.CloseNow()
		answerResp := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", map[string]any{
			"operation_id": "answer-op-1", "session_id": sessionID, "incoming_event_id": source.IncomingEventID,
			"expected_card_id": source.CardID, "sim_session_generation": source.SIMSessionGeneration,
			"native_call_index": source.NativeCallIndex, "call_occurrence": source.Occurrence,
		})
		if answerResp.StatusCode != http.StatusOK {
			t.Fatalf("answer=%d %s", answerResp.StatusCode, readBody(answerResp))
		}
		answerResp.Body.Close()

		current := service.lookup(sessionID)
		closed := startBrowserCloseWait(browser)
		service.renew(current)
		assertBrowserNormalClose(t, closed)
		select {
		case <-runtime.mediaStopped:
		case <-time.After(2 * time.Second):
			t.Fatal("agent media did not stop on incoming remote hangup")
		}
		updated, found, err := calls.CellularCall(source.IncomingEventID)
		if err != nil || !found || updated.State != "idle" {
			t.Fatalf("incoming call not marked idle: found=%t state=%q err=%v", found, updated.State, err)
		}
	})

	t.Run("incoming answer retries MarkCellularAnswered on answer retry and active renew", func(t *testing.T) {
		t.Run("POST answer retry heals transient MarkCellularAnswered failure", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
				return serviceTestToken, nil
			}), nil, 4)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			source := callhistory.CellularCallSource{IncomingEventID: "incoming-answer-retry", LastEventID: "event-ar-1", Revision: 1,
				LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
				AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
				SIMSessionGeneration: "session-1", Occurrence: 5, NativeCallIndex: 2, State: "ringing_in",
				Direction: "in", Number: "+15550100777", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
			incoming := &stubIncomingStore{source: source, failAnswers: 2}
			recorder := &recordingCallRecorder{}
			answerModemCalls := 0
			runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
			runtime.onAnswer = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
				answerModemCalls++
				return agentlink.ModemResponse{
					OperationID: req.OperationID, AttachmentID: req.AttachmentID,
					EquipmentID: req.EquipmentID, CardID: req.CardID,
					Call: &agentlink.ModemCallResult{
						State: "active", Direction: "in", Number: req.Number,
						NativeCallIndex: req.NativeCallIndex, VoiceCalls: 1,
						ObservedAt: now, Authoritative: true,
					},
					Lease: &agentlink.ModemLeaseResult{LeaseID: req.LeaseID, ExpiresAt: now.Add(10 * time.Second)},
				}, nil
			}
			runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
				return agentlink.ModemResponse{
					OperationID: req.OperationID, AttachmentID: req.AttachmentID,
					EquipmentID: req.EquipmentID, CardID: req.CardID,
					Call: &agentlink.ModemCallResult{
						State: "active", Direction: "in", Number: source.Number,
						NativeCallIndex: source.NativeCallIndex, VoiceCalls: 1,
						ObservedAt: now, Authoritative: true,
					},
					Lease: &agentlink.ModemLeaseResult{LeaseID: req.LeaseID, ExpiresAt: now.Add(10 * time.Second)},
				}, nil
			}
			service, err := New(Config{
				Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker,
				Calls: recorder, Incoming: incoming, Now: func() time.Time { return now },
				Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: source.CardID}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			mux := http.NewServeMux()
			mux.Handle("/v1/agent/media/ws", broker)
			mux.Handle("/v1/cellular/media/leases", service)
			mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
			mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
			server := httptest.NewServer(mux)
			defer server.Close()
			runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
			runtime.client = server.Client()

			sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
				"line_id": "line-1", "call_id": source.IncomingEventID, "expected_card_id": source.CardID,
				"operation_id": "answer-ar-1", "incoming_event_id": source.IncomingEventID,
				"sim_session_generation": source.SIMSessionGeneration,
				"native_call_index":      source.NativeCallIndex, "call_occurrence": source.Occurrence,
			})
			defer browser.CloseNow()
			body := map[string]any{
				"operation_id": "answer-ar-1", "session_id": sessionID, "incoming_event_id": source.IncomingEventID,
				"expected_card_id": source.CardID, "sim_session_generation": source.SIMSessionGeneration,
				"native_call_index": source.NativeCallIndex, "call_occurrence": source.Occurrence,
			}

			// Attempt 1: ATA succeeds, MarkCellularAnswered fails -> HTTP 500.
			resp1 := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", body)
			if resp1.StatusCode != http.StatusInternalServerError {
				t.Fatalf("attempt1=%d body=%s", resp1.StatusCode, readBody(resp1))
			}
			resp1.Body.Close()

			// Attempt 2: idempotent retry while MarkCellularAnswered still fails -> HTTP 500 (no second ATA).
			resp2 := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", body)
			if resp2.StatusCode != http.StatusInternalServerError {
				t.Fatalf("attempt2=%d body=%s", resp2.StatusCode, readBody(resp2))
			}
			resp2.Body.Close()

			// Attempt 3: DB recovers -> retries MarkCellularAnswered and succeeds with 200 OK.
			resp3 := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", body)
			if resp3.StatusCode != http.StatusOK {
				t.Fatalf("attempt3=%d body=%s", resp3.StatusCode, readBody(resp3))
			}
			resp3.Body.Close()

			if answerModemCalls != 1 {
				t.Fatalf("ATA was repeated across retries: %d", answerModemCalls)
			}
			incoming.mu.Lock()
			if incoming.answerCalls != 3 || incoming.source.State != "active" {
				t.Fatalf("incoming answerCalls=%d state=%q", incoming.answerCalls, incoming.source.State)
			}
			incoming.mu.Unlock()

			// Subsequent active renew does not duplicate MarkCellularAnswered or Calls.Active.
			current := service.lookup(sessionID)
			service.renew(current)
			incoming.mu.Lock()
			answerCallsAfterRenew := incoming.answerCalls
			incoming.mu.Unlock()
			recorder.mu.Lock()
			activesAfterRenew := recorder.actives
			recorder.mu.Unlock()
			if answerCallsAfterRenew != 3 || activesAfterRenew != 0 {
				t.Fatalf("unexpected post-heal calls: answerCalls=%d actives=%d", answerCallsAfterRenew, activesAfterRenew)
			}
		})

		t.Run("active renew retries MarkCellularAnswered after initial persist failure", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
				return serviceTestToken, nil
			}), nil, 4)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			source := callhistory.CellularCallSource{IncomingEventID: "incoming-renew-heal", LastEventID: "event-rh-1", Revision: 1,
				LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
				AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
				SIMSessionGeneration: "session-1", Occurrence: 6, NativeCallIndex: 2, State: "ringing_in",
				Direction: "in", Number: "+15550100666", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
			incoming := &stubIncomingStore{source: source, failAnswers: 2}
			recorder := &recordingCallRecorder{}
			runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
			runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
				return agentlink.ModemResponse{
					OperationID: req.OperationID, AttachmentID: req.AttachmentID,
					EquipmentID: req.EquipmentID, CardID: req.CardID,
					Call: &agentlink.ModemCallResult{
						State: "active", Direction: "in", Number: source.Number,
						NativeCallIndex: source.NativeCallIndex, VoiceCalls: 1,
						ObservedAt: now, Authoritative: true,
					},
					Lease: &agentlink.ModemLeaseResult{LeaseID: req.LeaseID, ExpiresAt: now.Add(10 * time.Second)},
				}, nil
			}
			service, err := New(Config{
				Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker,
				Calls: recorder, Incoming: incoming, Now: func() time.Time { return now },
				Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: source.CardID}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			mux := http.NewServeMux()
			mux.Handle("/v1/agent/media/ws", broker)
			mux.Handle("/v1/cellular/media/leases", service)
			mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
			mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
			server := httptest.NewServer(mux)
			defer server.Close()
			runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
			runtime.client = server.Client()

			sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
				"line_id": "line-1", "call_id": source.IncomingEventID, "expected_card_id": source.CardID,
				"operation_id": "answer-rh-1", "incoming_event_id": source.IncomingEventID,
				"sim_session_generation": source.SIMSessionGeneration,
				"native_call_index":      source.NativeCallIndex, "call_occurrence": source.Occurrence,
			})
			defer browser.CloseNow()
			answerResp := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", map[string]any{
				"operation_id": "answer-rh-1", "session_id": sessionID, "incoming_event_id": source.IncomingEventID,
				"expected_card_id": source.CardID, "sim_session_generation": source.SIMSessionGeneration,
				"native_call_index": source.NativeCallIndex, "call_occurrence": source.Occurrence,
			})
			if answerResp.StatusCode != http.StatusInternalServerError {
				t.Fatalf("answer=%d body=%s", answerResp.StatusCode, readBody(answerResp))
			}
			answerResp.Body.Close()

			current := service.lookup(sessionID)
			// Renew #1: MarkCellularAnswered fails a 2nd time -> stays unpersisted, no Calls.Active fallback.
			service.renew(current)
			incoming.mu.Lock()
			if incoming.answerCalls != 2 || incoming.source.State != "ringing_in" {
				t.Fatalf("after renew1: answerCalls=%d state=%q", incoming.answerCalls, incoming.source.State)
			}
			incoming.mu.Unlock()
			// Renew #2: DB recovers -> MarkCellularAnswered succeeds and marks incoming active.
			service.renew(current)
			incoming.mu.Lock()
			if incoming.answerCalls != 3 || incoming.source.State != "active" {
				t.Fatalf("after renew2: answerCalls=%d state=%q", incoming.answerCalls, incoming.source.State)
			}
			incoming.mu.Unlock()
			// Renew #3: already persisted -> no further calls.
			service.renew(current)
			incoming.mu.Lock()
			finalAnswerCalls := incoming.answerCalls
			incoming.mu.Unlock()
			recorder.mu.Lock()
			finalActives := recorder.actives
			recorder.mu.Unlock()
			if finalAnswerCalls != 3 || finalActives != 0 {
				t.Fatalf("after renew3: answerCalls=%d actives=%d", finalAnswerCalls, finalActives)
			}
		})

		t.Run("pre-active answer defers answeredRecorded until active renew", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
				return serviceTestToken, nil
			}), nil, 4)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC()
			source := callhistory.CellularCallSource{IncomingEventID: "incoming-delayed-active", LastEventID: "event-da-1", Revision: 1,
				LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
				AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
				SIMSessionGeneration: "session-1", Occurrence: 4, NativeCallIndex: 2, State: "ringing_in",
				Direction: "in", Number: "+15550100888", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
			incoming := &stubIncomingStore{source: source}
			recorder := &recordingCallRecorder{}
			runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
			runtime.onAnswer = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
				return agentlink.ModemResponse{
					OperationID: req.OperationID, AttachmentID: req.AttachmentID,
					EquipmentID: req.EquipmentID, CardID: req.CardID,
					Call: &agentlink.ModemCallResult{
						State: "ringing_in", Direction: "in", Number: req.Number,
						NativeCallIndex: req.NativeCallIndex, VoiceCalls: 1,
						ObservedAt: now, Authoritative: true,
					},
					Lease: &agentlink.ModemLeaseResult{LeaseID: req.LeaseID, ExpiresAt: now.Add(10 * time.Second)},
				}, nil
			}
			runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
				return agentlink.ModemResponse{
					OperationID: req.OperationID, AttachmentID: req.AttachmentID,
					EquipmentID: req.EquipmentID, CardID: req.CardID,
					Call: &agentlink.ModemCallResult{
						State: "active", Direction: "in", Number: source.Number,
						NativeCallIndex: source.NativeCallIndex, VoiceCalls: 1,
						ObservedAt: now, Authoritative: true,
					},
					Lease: &agentlink.ModemLeaseResult{LeaseID: req.LeaseID, ExpiresAt: now.Add(10 * time.Second)},
				}, nil
			}
			service, err := New(Config{
				Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker,
				Calls: recorder, Incoming: incoming, Now: func() time.Time { return now },
				Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: source.CardID}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			mux := http.NewServeMux()
			mux.Handle("/v1/agent/media/ws", broker)
			mux.Handle("/v1/cellular/media/leases", service)
			mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
			mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
			server := httptest.NewServer(mux)
			defer server.Close()
			runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
			runtime.client = server.Client()

			sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
				"line_id": "line-1", "call_id": source.IncomingEventID, "expected_card_id": source.CardID,
				"operation_id": "answer-da-1", "incoming_event_id": source.IncomingEventID,
				"sim_session_generation": source.SIMSessionGeneration,
				"native_call_index":      source.NativeCallIndex, "call_occurrence": source.Occurrence,
			})
			defer browser.CloseNow()
			answerResp := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", map[string]any{
				"operation_id": "answer-da-1", "session_id": sessionID, "incoming_event_id": source.IncomingEventID,
				"expected_card_id": source.CardID, "sim_session_generation": source.SIMSessionGeneration,
				"native_call_index": source.NativeCallIndex, "call_occurrence": source.Occurrence,
			})
			if answerResp.StatusCode != http.StatusOK {
				t.Fatalf("answer=%d body=%s", answerResp.StatusCode, readBody(answerResp))
			}
			answerResp.Body.Close()

			current := service.lookup(sessionID)
			service.renew(current)
			recorder.mu.Lock()
			activesAfterFirst := recorder.actives
			recorder.mu.Unlock()
			if activesAfterFirst != 1 {
				t.Fatalf("expected Calls.Active once on active renew, got %d", activesAfterFirst)
			}
			service.renew(current)
			recorder.mu.Lock()
			activesAfterSecond := recorder.actives
			recorder.mu.Unlock()
			if activesAfterSecond != 1 {
				t.Fatalf("second active renew duplicated Calls.Active: %d", activesAfterSecond)
			}
		})
	})

	t.Run("remote idle retries transient Finish and MarkCellularEnded failures with bounded cap", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
			return serviceTestToken, nil
		}), nil, 4)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		source := callhistory.CellularCallSource{IncomingEventID: "incoming-end-retry", LastEventID: "event-er-1", Revision: 1,
			LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "generation-1",
			AttachmentID: "attachment-1", EquipmentID: "862547055201716", CardID: "8985200000000000001",
			SIMSessionGeneration: "session-1", Occurrence: 7, NativeCallIndex: 2, State: "ringing_in",
			Direction: "in", Number: "+15550100555", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now}
		incoming := &stubIncomingStore{source: source, failEnds: 2}
		recorder := &recordingCallRecorder{failFinishes: 2}
		runtime := &fakeAgentRuntime{hungUp: make(chan struct{}), mediaStopped: make(chan struct{})}
		runtime.onRenew = func(req agentlink.ModemRequest) (agentlink.ModemResponse, error) {
			return agentlink.ModemResponse{
				OperationID: req.OperationID, AttachmentID: req.AttachmentID,
				EquipmentID: req.EquipmentID, CardID: req.CardID,
				Call: &agentlink.ModemCallResult{State: "idle", ObservedAt: now, Authoritative: true, TerminalConfirmed: true, Strategy: "remote_idle"},
			}, nil
		}
		service, err := New(Config{
			Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker,
			Calls: recorder, Incoming: incoming, Now: func() time.Time { return now },
			Catalog: fakeCatalog{line: linecatalog.Line{SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: source.CardID}},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer service.Close()
		mux := http.NewServeMux()
		mux.Handle("/v1/agent/media/ws", broker)
		mux.Handle("/v1/cellular/media/leases", service)
		mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
		mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
		server := httptest.NewServer(mux)
		defer server.Close()
		runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
		runtime.client = server.Client()

		sessionID, browser := prepareCanaryBrowser(t, server, map[string]any{
			"line_id": "line-1", "call_id": source.IncomingEventID, "expected_card_id": source.CardID,
			"operation_id": "answer-er-1", "incoming_event_id": source.IncomingEventID,
			"sim_session_generation": source.SIMSessionGeneration,
			"native_call_index":      source.NativeCallIndex, "call_occurrence": source.Occurrence,
		})
		defer browser.CloseNow()
		answerResp := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/lines/line-1/cellular/calls/answer", map[string]any{
			"operation_id": "answer-er-1", "session_id": sessionID, "incoming_event_id": source.IncomingEventID,
			"expected_card_id": source.CardID, "sim_session_generation": source.SIMSessionGeneration,
			"native_call_index": source.NativeCallIndex, "call_occurrence": source.Occurrence,
		})
		if answerResp.StatusCode != http.StatusOK {
			t.Fatalf("answer=%d body=%s", answerResp.StatusCode, readBody(answerResp))
		}
		answerResp.Body.Close()

		// Remote-idle teardown completes immediately even while Finish & MarkCellularEnded fail attempt 1.
		current := service.lookup(sessionID)
		closed := startBrowserCloseWait(browser)
		service.renew(current)
		assertBrowserNormalClose(t, closed)
		select {
		case <-runtime.mediaStopped:
		case <-time.After(2 * time.Second):
			t.Fatal("media teardown blocked on transient history error")
		}
		if service.lookup(sessionID) != nil {
			t.Fatal("session was not removed immediately on remote idle")
		}

		// Retry #1 (attempt 2): still fails, stays queued.
		service.sweep(now.Add(time.Second))
		// Retry #2 (attempt 3): both Finish and MarkCellularEnded succeed and drain queue.
		service.sweep(now.Add(2 * time.Second))
		// Extra sweep must not repeat already-healed persistence.
		service.sweep(now.Add(3 * time.Second))

		recorder.mu.Lock()
		if len(recorder.finishes) != 1 || recorder.finishes[0] != "ended" || recorder.finishAttempts != 3 {
			t.Fatalf("finishes=%+v attempts=%d", recorder.finishes, recorder.finishAttempts)
		}
		recorder.mu.Unlock()
		incoming.mu.Lock()
		if incoming.endCalls != 3 || incoming.source.State != "idle" {
			t.Fatalf("incoming endCalls=%d state=%q", incoming.endCalls, incoming.source.State)
		}
		incoming.mu.Unlock()

		// Bounded cap check: persistent failures stop after maxTerminalPersistRetries.
		recorder.mu.Lock()
		recorder.failFinishes = 100
		recorder.finishAttempts = 0
		recorder.mu.Unlock()
		service.enqueueTerminalPersistRetry(terminalPersistRetry{
			lineID: "line-1", callID: "call-bounded", endedAt: now, needCallFinish: true,
		})
		for range maxTerminalPersistRetries + 3 {
			service.retryTerminalPersistence()
		}
		recorder.mu.Lock()
		boundedAttempts := recorder.finishAttempts
		recorder.mu.Unlock()
		if boundedAttempts != maxTerminalPersistRetries {
			t.Fatalf("bounded retries=%d want=%d", boundedAttempts, maxTerminalPersistRetries)
		}
	})
}

type stubIncomingStore struct {
	mu          sync.Mutex
	source      callhistory.CellularCallSource
	failAnswers int
	failEnds    int
	answerCalls int
	endCalls    int
}

func (s *stubIncomingStore) CellularCall(id string) (callhistory.CellularCallSource, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id != s.source.IncomingEventID {
		return callhistory.CellularCallSource{}, false, nil
	}
	return s.source, true, nil
}

func (s *stubIncomingStore) CurrentCellularCalls() ([]callhistory.CellularCallSource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return []callhistory.CellularCallSource{s.source}, nil
}

func (s *stubIncomingStore) MarkCellularAnswered(string, time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answerCalls++
	if s.failAnswers > 0 {
		s.failAnswers--
		return errors.New("simulated persist failure")
	}
	s.source.State = "active"
	return nil
}

func (s *stubIncomingStore) MarkCellularRejected(string, time.Time) error { return nil }

func (s *stubIncomingStore) MarkCellularEnded(string, time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endCalls++
	if s.failEnds > 0 {
		s.failEnds--
		return errors.New("simulated end persist failure")
	}
	s.source.State = "idle"
	return nil
}

func TestCellularMediaCanaryAcceptsQuietRoomPhysicalMicAndRejectsSilence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	broker, err := agentmedia.NewBroker(agentlink.TokenResolverFunc(func(context.Context, string) (string, error) {
		return serviceTestToken, nil
	}), nil, 4)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeAgentRuntime{hungUp: make(chan struct{})}
	service, err := New(Config{
		Context: ctx, Auth: fakeBrowserAuth{}, Agents: runtime, Broker: broker, Now: time.Now,
		Catalog: fakeCatalog{line: linecatalog.Line{
			SchemaVersion: 1, ID: "line-1", Enabled: true, CardID: "8985200000000000001",
			SIM: linecatalog.SIMConfig{IMEI: "862547055201716"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	mux := http.NewServeMux()
	mux.Handle("/v1/agent/media/ws", broker)
	mux.Handle("/v1/cellular/media/leases", service)
	mux.Handle("GET /api/cellular-browser-media/{sessionID}/ws", service)
	mux.Handle("POST /v1/lines/{lineID}/cellular/calls/{operation}", service)
	server := httptest.NewServer(mux)
	defer server.Close()
	runtime.mediaURL = strings.Replace(server.URL, "http://", "ws://", 1) + "/v1/agent/media/ws"
	runtime.client = server.Client()

	leaseResponse := doJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/cellular/media/leases",
		map[string]string{"line_id": "line-1", "call_id": "call-quiet-1", "expected_card_id": "8985200000000000001"})
	if leaseResponse.StatusCode != http.StatusCreated {
		t.Fatalf("lease status=%d body=%s", leaseResponse.StatusCode, readBody(leaseResponse))
	}
	var lease struct {
		SessionID string `json:"session_id"`
		WSPath    string `json:"ws_path"`
	}
	if json.NewDecoder(leaseResponse.Body).Decode(&lease) != nil || lease.SessionID == "" {
		t.Fatal("invalid cellular media lease response")
	}
	leaseResponse.Body.Close()

	browserURL := strings.Replace(server.URL, "http://", "ws://", 1) + lease.WSPath
	browser, _, err := websocket.Dial(context.Background(), browserURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Origin": {server.URL}, "Cookie": {"test-session=browser-token"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.CloseNow()

	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.hello", "version": 1, "session_id": lease.SessionID, "ticket": "call-quiet-1",
	})
	claimed := readBrowserJSON(t, browser)
	challenge := claimed["challenge"].(string)
	if started := readBrowserJSON(t, browser); started["type"] != "browser.media.started" || started["purpose"] != "canary" {
		t.Fatalf("started=%+v", started)
	}

	// 1. Digital silence (all zeros) and +-4 LSB idle codec dither MUST NOT pass canary.
	zeroFrame := make([]byte, pcmFrameBytes)
	ditherFrame := make([]byte, pcmFrameBytes)
	for i := 0; i < pcmFrameBytes/2; i++ {
		sample := int16(4)
		if i%2 == 1 {
			sample = -4
		}
		binary.LittleEndian.PutUint16(ditherFrame[i*2:], uint16(sample))
	}
	for range 5 {
		if err := browser.Write(context.Background(), websocket.MessageBinary, zeroFrame); err != nil {
			t.Fatal(err)
		}
		if err := browser.Write(context.Background(), websocket.MessageBinary, ditherFrame); err != nil {
			t.Fatal(err)
		}
	}
	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.evidence", "version": 1, "challenge": challenge,
		"capture_callbacks": 4, "playback_callbacks": 4, "played_frames": 4,
	})
	// Drain echoed frames briefly and assert session is NOT canaryReady.
	time.Sleep(50 * time.Millisecond)
	current := service.lookup(lease.SessionID)
	if current == nil {
		t.Fatal("cellular media session disappeared")
	}
	current.mu.Lock()
	silentReady := current.canaryReady
	current.mu.Unlock()
	if silentReady {
		t.Fatal("all-zero silence / +-4 LSB idle dither incorrectly passed cellular canary")
	}

	// 2. Quiet-room un-boosted physical WASAPI microphone noise floor (peak 48 <= 128)
	//    MUST satisfy cellular canary and allow dialing.
	quietMicFrame := make([]byte, pcmFrameBytes)
	pattern := []int16{48, -44, 36, -32, 24, -20, 16, -12}
	for i := 0; i < pcmFrameBytes/2; i++ {
		binary.LittleEndian.PutUint16(quietMicFrame[i*2:], uint16(pattern[i%len(pattern)]))
	}
	for range 5 {
		if err := browser.Write(context.Background(), websocket.MessageBinary, quietMicFrame); err != nil {
			t.Fatal(err)
		}
	}
	writeBrowserJSON(t, browser, map[string]any{
		"type": "browser.media.evidence", "version": 1, "challenge": challenge,
		"capture_callbacks": 8, "playback_callbacks": 8, "played_frames": 8,
	})

	ready := false
	readCtx, cancelRead := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelRead()
	for !ready {
		msgType, payload, err := browser.Read(readCtx)
		if err != nil {
			t.Fatalf("quiet-room physical mic (peak=48) did not reach browser.media.ready: %v", err)
		}
		if msgType == websocket.MessageText {
			var msg map[string]any
			if json.Unmarshal(payload, &msg) == nil && msg["type"] == "browser.media.ready" {
				ready = true
			}
		}
	}

	startResp := doJSON(t, server.Client(), http.MethodPost,
		server.URL+"/v1/lines/line-1/cellular/calls/start", map[string]string{
			"operation_id": "dial-quiet-1", "session_id": lease.SessionID, "callee": "+15550100124",
			"expected_card_id": "8985200000000000001",
		})
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("start status=%d body=%s", startResp.StatusCode, readBody(startResp))
	}
	startResp.Body.Close()
}
