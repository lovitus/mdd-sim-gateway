package core

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type wakeTestCellularFacts struct {
	mu       sync.Mutex
	calls    []cellularmedia.IncomingCallView
	onChange func()
}

func (f *wakeTestCellularFacts) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

func (f *wakeTestCellularFacts) SetOnChange(fn func()) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.onChange = fn
	f.mu.Unlock()
}

func (f *wakeTestCellularFacts) IncomingCalls() ([]cellularmedia.IncomingCallView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cellularmedia.IncomingCallView(nil), f.calls...), nil
}

func (f *wakeTestCellularFacts) set(calls []cellularmedia.IncomingCallView) {
	f.mu.Lock()
	f.calls = append([]cellularmedia.IncomingCallView(nil), calls...)
	fn := f.onChange
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

type wakeTestAgentFacts struct {
	mu       sync.Mutex
	statuses []agentlink.ConnectionStatus
	onChange func()
}

func (f *wakeTestAgentFacts) SetOnChange(fn func()) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.onChange = fn
	f.mu.Unlock()
}

func (f *wakeTestAgentFacts) setStatuses(statuses []agentlink.ConnectionStatus) {
	f.mu.Lock()
	f.statuses = append([]agentlink.ConnectionStatus(nil), statuses...)
	fn := f.onChange
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (f *wakeTestAgentFacts) Statuses() []agentlink.ConnectionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agentlink.ConnectionStatus(nil), f.statuses...)
}

func (f *wakeTestAgentFacts) Status(agentID string) (agentlink.ConnectionStatus, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, st := range f.statuses {
		if st.AgentID == agentID {
			return st, true
		}
	}
	return agentlink.ConnectionStatus{}, false
}

type wakeTestPolicyRuntime struct {
	mu     sync.Mutex
	policy agentlink.ModemPolicyFact
}

func (r *wakeTestPolicyRuntime) ExecuteModemPolicyCommand(_ context.Context, cmd agentlink.ModemPolicyCommand) (agentlink.ModemPolicyResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cmd.Patch.FlightMode != nil {
		r.policy.Desired.FlightMode = *cmd.Patch.FlightMode
	}
	if cmd.Patch.CellularEnabled != nil {
		r.policy.Desired.CellularEnabled = *cmd.Patch.CellularEnabled
	}
	r.policy.Revision++
	copyPolicy := r.policy
	return agentlink.ModemPolicyResponse{
		OperationID: cmd.OperationID,
		EquipmentID: cmd.EquipmentID,
		CardID:      cmd.CardID,
		Policy:      &copyPolicy,
	}, nil
}

// bboltMaxMetaTxID reads bbolt meta pages 0 and 1 directly from disk without
// opening a second bbolt handle, returning the highest committed write txid.
func bboltMaxMetaTxID(t *testing.T, dbPath string) uint64 {
	t.Helper()
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read bbolt db %s: %v", dbPath, err)
	}
	const (
		pageHeaderSize = 16
		metaMagic      = 0xED0CDAED
	)
	if len(data) < pageHeaderSize+64 {
		t.Fatalf("bbolt file %s too small: %d", dbPath, len(data))
	}
	pageSize := int(binary.LittleEndian.Uint32(data[pageHeaderSize+8:]))
	if pageSize < 4096 || len(data) < pageSize*2 {
		t.Fatalf("unexpected bbolt pageSize=%d fileSize=%d", pageSize, len(data))
	}
	var maxTxID uint64
	for page := 0; page < 2; page++ {
		off := page*pageSize + pageHeaderSize
		magic := binary.LittleEndian.Uint32(data[off:])
		if magic != metaMagic {
			continue
		}
		// meta layout after pageHeader (16): magic(4), version(4), pageSize(4),
		// flags(4), root.root(8), root.sequence(8), freelist(8), pgid(8), txid(8).
		txid := binary.LittleEndian.Uint64(data[off+48:])
		if txid > maxTxID {
			maxTxID = txid
		}
	}
	return maxTxID
}

func TestWSSWakeSubSecondDeliveryAndZeroBBoltWrites(t *testing.T) {
	now := time.Now().UTC().Round(0)
	dir := t.TempDir()

	msgPath := filepath.Join(dir, "messages.db")
	messages, err := providermessages.OpenStore(msgPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer messages.Close()

	catPath := filepath.Join(dir, "catalog.db")
	catalog, err := linecatalog.Open(catPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := catalog.Put(linecatalog.Line{
		ID: "line-1", Name: "Line One", Enabled: true, CardID: "8944100000000000001",
		SIM: linecatalog.SIMConfig{IMSI: "234100000000001", MCC: "234", MNC: "10"},
	}); err != nil {
		t.Fatal(err)
	}

	presPath := filepath.Join(dir, "presentation.db")
	presentation, err := OpenDevicePresentation(presPath)
	if err != nil {
		t.Fatal(err)
	}
	defer presentation.Close()

	cellular := &wakeTestCellularFacts{}
	replay := testReplay(t, now)
	verifier := &toggleBrowserVerifier{}
	verifier.allowed.Store(true)

	agents := &wakeTestAgentFacts{
		statuses: []agentlink.ConnectionStatus{{
			AgentID:           "agent-1",
			ProcessGeneration: "proc-1",
			ConnectedAt:       now,
			LastSeen:          now,
			LastReport:        now,
			Topology: &agentlink.TopologySnapshot{
				ReaderCondition: agentlink.ReaderReady,
				Readers:         []agentlink.ReaderFact{},
				ModemCondition:  agentlink.ModemReady,
				Modems: []agentlink.ModemFact{{
					AttachmentID: "{11111111-1111-1111-1111-111111111111}",
					EquipmentID:  "eq-1",
					Condition:    "ready",
					SIM: agentlink.ModemSIMFact{
						State: "ready", ICCID: "8944100000000000001", SessionGeneration: "sim-1",
					},
					Policy: &agentlink.ModemPolicyFact{
						SchemaVersion: 1, EquipmentID: "eq-1", CardID: "8944100000000000001", Revision: 1,
						Desired: agentlink.ModemPolicyDesired{CellularEnabled: true},
					},
				}},
			},
		}},
	}
	policyRuntime := &wakeTestPolicyRuntime{
		policy: agentlink.ModemPolicyFact{
			SchemaVersion: 1, EquipmentID: "eq-1", CardID: "8944100000000000001", Revision: 1,
			Desired: agentlink.ModemPolicyDesired{CellularEnabled: true},
		},
	}

	server := NewServer(replay, time.Now,
		WithBrowserControl(verifier),
		WithMessages(messages, nil),
		WithCellularMedia(cellular),
		WithLineCatalog(catalog, nil),
		WithDevicePresentation(presentation),
		WithAgentFacts(agents),
		WithModemPolicies(policyRuntime),
	)
	// Use a 5s polling cadence so sub-second (<800ms) delivery proves wake rather than polling.
	if server.browserEvery != 3*time.Second {
		t.Fatalf("unexpected default browserEvery=%v", server.browserEvery)
	}
	server.browserEvery = 5 * time.Second
	const wakeMaxDelay = 800 * time.Millisecond

	host := httptest.NewServer(server)
	defer host.Close()
	wsBase := "ws" + strings.TrimPrefix(host.URL, "http")

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, wsBase+"/v1/browser/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browserConn.CloseNow()

	mobileConn, _, err := websocket.Dial(ctx, wsBase+"/v1/mobile/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mobileConn.CloseNow()

	// Drain initial snapshots.
	var initBrowser BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &initBrowser); err != nil || initBrowser.Sequence != 1 {
		t.Fatalf("initial browser snapshot failed: %+v err=%v", initBrowser, err)
	}
	var initMobile mobileEnvelope
	if err := wsjson.Read(ctx, mobileConn, &initMobile); err != nil || initMobile.Sequence != 1 {
		t.Fatalf("initial mobile snapshot failed: %+v err=%v", initMobile, err)
	}

	// Verify idle steady-state produces zero bbolt write transactions.
	msgTxBefore := bboltMaxMetaTxID(t, msgPath)
	catTxBefore := bboltMaxMetaTxID(t, catPath)
	presTxBefore := bboltMaxMetaTxID(t, presPath)
	time.Sleep(250 * time.Millisecond)
	if got := bboltMaxMetaTxID(t, msgPath); got != msgTxBefore {
		t.Fatalf("idle messages.db committed bbolt write tx: %d -> %d", msgTxBefore, got)
	}
	if got := bboltMaxMetaTxID(t, catPath); got != catTxBefore {
		t.Fatalf("idle catalog.db committed bbolt write tx: %d -> %d", catTxBefore, got)
	}
	if got := bboltMaxMetaTxID(t, presPath); got != presTxBefore {
		t.Fatalf("idle presentation.db committed bbolt write tx: %d -> %d", presTxBefore, got)
	}

	// 1) Inbound SMS wake (<800 ms under -race).
	smsAt := time.Now()
	_, stored, err := messages.Accept(providermessages.Event{
		SchemaVersion:     providermessages.SchemaVersion,
		EventID:           "sms-wake-1",
		LineID:            "line-1",
		ProviderID:        "prov-1",
		ProcessGeneration: "proc-1",
		Kind:              providermessages.KindReceived,
		Sender:            "+447700900111",
		Body:              "sub-second wake SMS",
		ObservedAt:        now,
	}, now)
	if err != nil || !stored {
		t.Fatalf("accept sms: stored=%t err=%v", stored, err)
	}

	var smsBrowser BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &smsBrowser); err != nil {
		t.Fatalf("browser sms wake read: %v", err)
	}
	if elapsed := time.Since(smsAt); elapsed >= wakeMaxDelay {
		t.Fatalf("browser SMS wake took %v, want <%v", elapsed, wakeMaxDelay)
	}
	if len(smsBrowser.Messages) != 1 || smsBrowser.Messages[0].EventID != "sms-wake-1" {
		t.Fatalf("browser SMS wake payload missing message: %+v", smsBrowser.Messages)
	}

	var smsMobile mobileEnvelope
	if err := wsjson.Read(ctx, mobileConn, &smsMobile); err != nil {
		t.Fatalf("mobile sms wake read: %v", err)
	}
	if elapsed := time.Since(smsAt); elapsed >= wakeMaxDelay {
		t.Fatalf("mobile SMS wake took %v, want <%v", elapsed, wakeMaxDelay)
	}
	if smsMobile.Data == nil || len(smsMobile.Data.Messages) != 1 || smsMobile.Data.Messages[0].EventID != "sms-wake-1" {
		t.Fatalf("mobile SMS wake payload missing message: %+v", smsMobile.Data)
	}

	// Verify wake reads did not commit any extra bbolt writes on catalog or presentation DBs
	// (and messages.db committed only the single Accept write).
	if got := bboltMaxMetaTxID(t, catPath); got != catTxBefore {
		t.Fatalf("wake read committed catalog.db bbolt write tx: %d -> %d", catTxBefore, got)
	}
	if got := bboltMaxMetaTxID(t, presPath); got != presTxBefore {
		t.Fatalf("wake read committed presentation.db bbolt write tx: %d -> %d", presTxBefore, got)
	}
	msgTxAfterSMS := bboltMaxMetaTxID(t, msgPath)

	// 2) Incoming cellular call wake (<800 ms under -race) + mobileAt cache invalidation.
	// Prime mobileAt right before the incoming call so the 1s cache would be hot without invalidation.
	_ = server.mobileSnapshot(ctx)
	server.mobileMu.Lock()
	if server.mobileAt.IsZero() {
		server.mobileMu.Unlock()
		t.Fatal("expected mobileSnapshot to populate mobileAt")
	}
	server.mobileMu.Unlock()

	callAt := time.Now()
	cellular.set([]cellularmedia.IncomingCallView{{
		CellularCallSource: callhistory.CellularCallSource{
			IncomingEventID: "cell-call-wake-1", LastEventID: "ev-1", Revision: 1,
			LineID: "line-1", AgentID: "agent-1", ProcessGeneration: "proc-1",
			AttachmentID: "{11111111-1111-1111-1111-111111111111}", EquipmentID: "eq-1",
			CardID: "8944100000000000001", SIMSessionGeneration: "sim-1",
			Occurrence: 1, NativeCallIndex: 1, State: "ringing_in", Direction: "in",
			Number: "+447700900222", FirstObservedAt: now, ObservedAt: now, ReceivedAt: now, Notify: true,
		},
		Actionable: true,
	}})

	var callBrowser BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &callBrowser); err != nil {
		t.Fatalf("browser cellular call wake read: %v", err)
	}
	if elapsed := time.Since(callAt); elapsed >= wakeMaxDelay {
		t.Fatalf("browser cellular call wake took %v, want <%v", elapsed, wakeMaxDelay)
	}
	if len(callBrowser.CellularCalls) != 1 || callBrowser.CellularCalls[0].IncomingEventID != "cell-call-wake-1" {
		t.Fatalf("browser cellular call wake missing call: %+v", callBrowser.CellularCalls)
	}

	var callMobile mobileEnvelope
	if err := wsjson.Read(ctx, mobileConn, &callMobile); err != nil {
		t.Fatalf("mobile cellular call wake read: %v", err)
	}
	if elapsed := time.Since(callAt); elapsed >= wakeMaxDelay {
		t.Fatalf("mobile cellular call wake took %v, want <%v", elapsed, wakeMaxDelay)
	}
	if callMobile.Data == nil || len(callMobile.Data.CellularCalls) != 1 || callMobile.Data.CellularCalls[0].IncomingEventID != "cell-call-wake-1" {
		t.Fatalf("mobile cellular call wake missing call (stale mobileAt?): %+v", callMobile.Data)
	}
	if got := bboltMaxMetaTxID(t, presPath); got != presTxBefore {
		t.Fatalf("cellular call wake read committed presentation.db bbolt write tx: %d -> %d", presTxBefore, got)
	}

	// 3) Device policy PATCH transition wakes browser stream (<800 ms under -race).
	devSnap, err := server.currentDevices()
	if err != nil || len(devSnap.Devices) != 1 {
		t.Fatalf("currentDevices failed: %+v err=%v", devSnap, err)
	}
	deviceID := devSnap.Devices[0].ID
	patchBody, _ := json.Marshal(map[string]any{
		"operation_id": "op-policy-1",
		"flight_mode":  true,
		"expected_target": map[string]any{
			"agent_id":               "agent-1",
			"process_generation":     "proc-1",
			"equipment_id":           "eq-1",
			"attachment_id":          "{11111111-1111-1111-1111-111111111111}",
			"card_id":                "8944100000000000001",
			"sim_session_generation": "sim-1",
		},
	})
	patchReq := httptest.NewRequest(http.MethodPatch, "/v1/devices/"+deviceID+"/policy", strings.NewReader(string(patchBody)))
	patchReq.Header.Set("If-Match", `"1"`)
	patchRec := httptest.NewRecorder()
	policyAt := time.Now()
	server.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH policy status=%d body=%s", patchRec.Code, patchRec.Body.String())
	}

	var policyBrowser BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &policyBrowser); err != nil {
		t.Fatalf("browser policy wake read: %v", err)
	}
	if elapsed := time.Since(policyAt); elapsed >= wakeMaxDelay {
		t.Fatalf("browser policy wake took %v, want <%v", elapsed, wakeMaxDelay)
	}
	if len(policyBrowser.Devices) != 1 || policyBrowser.Devices[0].Modem == nil || policyBrowser.Devices[0].Modem.Policy == nil || !policyBrowser.Devices[0].Modem.Policy.Desired.FlightMode {
		t.Fatalf("browser policy wake missing updated policy: %+v", policyBrowser.Devices)
	}

	// 4) VoWiFi / replay state transition wakes both streams (<800 ms under -race).
	replayAt := time.Now()
	if _, err := replay.Apply(events.Record{
		ReceivedAt: now.Add(time.Second), Epoch: 1,
		Event: events.Event{
			SchemaVersion: events.SchemaVersion, EventID: "vowifi-voice-1", LineID: "line-1",
			ProducerRole: events.RoleVoWiFi, ProducerID: "vowifi-1", Layer: state.LayerIMSVoice,
			Condition: state.ConditionReady, Available: true, Code: "incoming_call",
			Generation: "prov-1", Sequence: 2, ObservedAt: now.Add(time.Second),
		},
	}); err != nil {
		t.Fatal(err)
	}
	var replayBrowser BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &replayBrowser); err != nil {
		t.Fatalf("browser replay wake read: %v", err)
	}
	if elapsed := time.Since(replayAt); elapsed >= wakeMaxDelay {
		t.Fatalf("browser replay wake took %v, want <%v", elapsed, wakeMaxDelay)
	}
	var replayMobile mobileEnvelope
	if err := wsjson.Read(ctx, mobileConn, &replayMobile); err != nil {
		t.Fatalf("mobile replay wake read: %v", err)
	}
	if elapsed := time.Since(replayAt); elapsed >= wakeMaxDelay {
		t.Fatalf("mobile replay wake took %v, want <%v", elapsed, wakeMaxDelay)
	}

	// Confirm zero bbolt write transactions occurred during wake reads on messages and catalog.
	if got := bboltMaxMetaTxID(t, msgPath); got != msgTxAfterSMS {
		t.Fatalf("wake reads committed messages.db bbolt write tx: %d -> %d", msgTxAfterSMS, got)
	}
	if got := bboltMaxMetaTxID(t, catPath); got != catTxBefore {
		t.Fatalf("wake reads committed catalog.db bbolt write tx: %d -> %d", catTxBefore, got)
	}
}

func TestWSSWakeCoalescingAndMobileAtInvalidation(t *testing.T) {
	now := time.Now().UTC().Round(0)
	server := NewServer(testReplay(t, now), time.Now)
	ch, unsubscribe := server.subscribeWSS()
	defer unsubscribe()

	// Prime mobileAt to simulate a fresh 1-second cached mobileSnapshot.
	server.mobileMu.Lock()
	server.mobileAt = time.Now()
	server.mobileMu.Unlock()

	before := server.wake.broadcasts.Load()
	for i := 0; i < 10; i++ {
		server.notifyWSSSubscribers()
		time.Sleep(5 * time.Millisecond)
	}

	// mobileAt must be explicitly invalidated under mobileMu.
	server.mobileMu.Lock()
	cleared := server.mobileAt.IsZero()
	server.mobileMu.Unlock()
	if !cleared {
		t.Fatal("notifyWSSSubscribers did not clear mobileAt")
	}

	select {
	case <-ch:
	case <-time.After(800 * time.Millisecond):
		t.Fatal("coalesced wake was not delivered within 800ms")
	}

	// Allow any stray timers to settle and confirm all 10 triggers coalesced into 1 broadcast.
	time.Sleep(150 * time.Millisecond)
	if got := server.wake.broadcasts.Load() - before; got != 1 {
		t.Fatalf("expected 1 coalesced broadcast, got %d", got)
	}
	select {
	case <-ch:
		t.Fatal("unexpected second wake signal after coalesced burst")
	default:
	}
}

type cancellingMobileStatus struct {
	mu           sync.Mutex
	calls        int
	cancelOnCall int
	cancel       context.CancelFunc
}

func (m *cancellingMobileStatus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	http.NotFound(w, r)
}

func (m *cancellingMobileStatus) Status(ctx context.Context, _ string) (vowifiipc.Snapshot, error) {
	m.mu.Lock()
	m.calls++
	callNum := m.calls
	cancelOn := m.cancelOnCall
	cancelFn := m.cancel
	m.mu.Unlock()
	if cancelOn > 0 && callNum == cancelOn && cancelFn != nil {
		cancelFn()
	}
	if err := ctx.Err(); err != nil {
		return vowifiipc.Snapshot{}, err
	}
	return vowifiipc.Snapshot{
		IMS: vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true},
	}, nil
}

func TestMobileSnapshotCancelledContextDoesNotPoisonCache(t *testing.T) {
	now := time.Now().UTC().Round(0)
	catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "lines.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := catalog.Put(linecatalog.Line{
		ID: "line-1", Enabled: true, CardID: "8944100000000000001",
		SIM: linecatalog.SIMConfig{IMSI: "234100000000001", MCC: "234", MNC: "10"},
	}); err != nil {
		t.Fatal(err)
	}

	statusStub := &cancellingMobileStatus{}
	server := NewServer(testReplay(t, now), time.Now,
		WithLineCatalog(catalog, nil),
		WithVoWiFiControl(statusStub),
	)

	// Case 1: Pre-cancelled subscriber context must not poison s.mobileCached/s.mobileAt.
	preCancelled, cancelPre := context.WithCancel(t.Context())
	cancelPre()
	bad := server.mobileSnapshot(preCancelled)
	if !bad.Incomplete {
		t.Fatal("expected cancelled context snapshot to report Incomplete=true")
	}
	server.mobileMu.Lock()
	preZero := server.mobileAt.IsZero()
	server.mobileMu.Unlock()
	if !preZero {
		t.Fatal("cancelled context populated mobileAt cache")
	}

	// Case 2: Context cancelled mid-flight during readMobileSnapshot must not poison cache.
	midCtx, cancelMid := context.WithCancel(t.Context())
	statusStub.mu.Lock()
	statusStub.cancelOnCall = 1
	statusStub.cancel = cancelMid
	statusStub.mu.Unlock()
	midBad := server.mobileSnapshot(midCtx)
	if !midBad.Incomplete {
		t.Fatal("expected mid-cancelled context snapshot to report Incomplete=true")
	}
	server.mobileMu.Lock()
	midZero := server.mobileAt.IsZero()
	server.mobileMu.Unlock()
	if !midZero {
		t.Fatal("mid-cancelled context populated mobileAt cache")
	}

	// Subsequent healthy subscriber must immediately observe a complete, healthy snapshot.
	statusStub.mu.Lock()
	statusStub.cancelOnCall = 0
	statusStub.cancel = nil
	statusStub.mu.Unlock()
	good := server.mobileSnapshot(t.Context())
	if good.Incomplete || len(good.Lines) != 1 || good.Lines[0].IMS != "ready" {
		t.Fatalf("healthy subscriber received poisoned or incomplete snapshot: %+v", good)
	}
}

func TestWSSWakeOnAgentCredentialsMutationAndAgentTopologyChange(t *testing.T) {
	now := time.Now().UTC().Round(0)
	agents := &wakeTestAgentFacts{}
	verifier := &toggleBrowserVerifier{}
	verifier.allowed.Store(true)

	server := NewServer(testReplay(t, now), time.Now,
		WithBrowserControl(verifier),
		WithAgentFacts(agents),
		WithAdminAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})),
	)
	server.browserEvery = 5 * time.Second

	host := httptest.NewServer(server)
	defer host.Close()
	wsBase := "ws" + strings.TrimPrefix(host.URL, "http")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	browserConn, _, err := websocket.Dial(ctx, wsBase+"/v1/browser/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer browserConn.CloseNow()

	var initSnap BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &initSnap); err != nil {
		t.Fatal(err)
	}

	// 1) POST /api/auth/agent-credentials 2xx wakes WS in <800ms.
	req := httptest.NewRequest(http.MethodPost, "/api/auth/agent-credentials", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	authAt := time.Now()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("agent-credentials status=%d", rec.Code)
	}
	var authSnap BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &authSnap); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(authAt); elapsed >= 800*time.Millisecond {
		t.Fatalf("agent-credentials wake took %v, want <800ms", elapsed)
	}

	// 2) AgentFacts SetOnChange wakes WS in <800ms.
	topoAt := time.Now()
	agents.setStatuses([]agentlink.ConnectionStatus{{
		AgentID:           "agent-2",
		ProcessGeneration: "proc-2",
		ConnectedAt:       now,
		LastSeen:          now,
		LastReport:        now,
	}})
	var topoSnap BrowserSnapshot
	if err := wsjson.Read(ctx, browserConn, &topoSnap); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(topoAt); elapsed >= 800*time.Millisecond {
		t.Fatalf("agent topology wake took %v, want <800ms", elapsed)
	}
	if len(topoSnap.Agents) != 1 || topoSnap.Agents[0].AgentID != "agent-2" {
		t.Fatalf("unexpected agents in wake snapshot: %+v", topoSnap.Agents)
	}
}
