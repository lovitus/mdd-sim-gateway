package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

func TestMobileStreamRequiresAuthAndRevokesSession(t *testing.T) {
	verifier := &toggleBrowserVerifier{}
	server := NewServer(testReplay(t, time.Now()), time.Now, WithBrowserControl(verifier))
	server.browserEvery = 10 * time.Millisecond
	host := httptest.NewServer(server)
	defer host.Close()
	url := "ws" + strings.TrimPrefix(host.URL, "http") + "/v1/mobile/ws"
	if conn, response, err := websocket.Dial(t.Context(), url, nil); err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		if conn != nil {
			conn.CloseNow()
		}
		t.Fatalf("unauthorized=%v %v", response, err)
	}
	verifier.allowed.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var first mobileEnvelope
	if err = wsjson.Read(ctx, conn, &first); err != nil {
		t.Fatal(err)
	}
	if first.Type != "mobile.snapshot" || first.Sequence != 1 || first.Data == nil || first.SchemaVersion != 1 {
		t.Fatalf("bad first snapshot: %+v", first)
	}
	verifier.allowed.Store(false)
	var next mobileEnvelope
	if err = wsjson.Read(ctx, conn, &next); websocket.CloseStatus(err) != browserAuthClose {
		t.Fatalf("revocation did not close: %v", err)
	}
}
func TestMobileStreamRejectsCrossOrigin(t *testing.T) {
	verifier := &toggleBrowserVerifier{}
	verifier.allowed.Store(true)
	host := httptest.NewServer(NewServer(testReplay(t, time.Now()), time.Now, WithBrowserControl(verifier)))
	defer host.Close()
	conn, response, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(host.URL, "http")+"/v1/mobile/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Origin": {"https://other.invalid"}}})
	if conn != nil {
		conn.CloseNow()
	}
	if err == nil || response == nil || response.StatusCode != http.StatusForbidden {
		t.Fatalf("cross origin=%v %v", response, err)
	}
}

func TestMobileStreamSuppressesConfirmedClocksButPublishesExpiry(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	var clock atomic.Int64
	clock.Store(at.UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	replay := testReplay(t, at)
	catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "lines.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err = catalog.Put(linecatalog.Line{ID: "line-1", Enabled: true, CardID: "8944100000000000001",
		SIM: linecatalog.SIMConfig{IMSI: "234100000000001", MCC: "234", MNC: "10"}}); err != nil {
		t.Fatal(err)
	}
	verifier := &toggleBrowserVerifier{}
	verifier.allowed.Store(true)
	server := NewServer(replay, now, WithBrowserControl(verifier), WithLineCatalog(catalog, nil))
	server.browserEvery = 10 * time.Millisecond
	host := httptest.NewServer(server)
	defer host.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(host.URL, "http")+"/v1/mobile/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	var first mobileEnvelope
	if err = wsjson.Read(ctx, conn, &first); err != nil || first.Data == nil || len(first.Data.Lines) != 1 {
		t.Fatalf("initial snapshot=%+v err=%v", first, err)
	}
	confirmed := at.Add(2 * time.Second)
	if err = replay.Confirm(events.ProducerCheckpoint{LineID: "line-1", ProducerRole: events.RoleCore,
		ProducerID: "core-1", Generation: "config-1", Layers: []state.Layer{state.LayerIntent},
		Sequence: 2, ObservedAt: confirmed, ReceivedAt: confirmed}); err != nil {
		t.Fatal(err)
	}
	invalidate := func(at time.Time) {
		server.mobileMu.Lock()
		defer server.mobileMu.Unlock()
		clock.Store(at.UnixNano())
		server.mobileAt = time.Time{}
	}
	invalidate(confirmed)
	refreshed := server.mobileSnapshot(ctx)
	beforeDigest, err := json.Marshal(refreshed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = mobileDigest(refreshed); err != nil {
		t.Fatal(err)
	}
	afterDigest, err := json.Marshal(refreshed)
	if err != nil || string(beforeDigest) != string(afterDigest) {
		t.Fatal("digest mutated the shared snapshot")
	}
	type received struct {
		frame mobileEnvelope
		err   error
	}
	next := make(chan received, 1)
	go func() {
		var frame mobileEnvelope
		err := wsjson.Read(ctx, conn, &frame)
		next <- received{frame, err}
	}()
	select {
	case got := <-next:
		t.Fatalf("health confirmation emitted a redundant frame: type=%s err=%v", got.frame.Type, got.err)
	case <-time.After(200 * time.Millisecond):
	}
	invalidate(confirmed.Add(11 * time.Second))
	select {
	case got := <-next:
		if got.err != nil || got.frame.Type != "mobile.snapshot" || got.frame.Sequence != 2 || got.frame.Data == nil {
			t.Fatalf("expiry update=%+v err=%v", got.frame, got.err)
		}
		found := false
		for _, operation := range got.frame.Data.Lines[0].Operations {
			for _, fact := range operation.Facts {
				if fact.Layer != state.LayerIntent {
					continue
				}
				found = true
				if fact.Fresh || fact.Available || fact.Code != "stale" ||
					!fact.ReceivedAt.Equal(confirmed) || !fact.ExpiresAt.Equal(confirmed.Add(10*time.Second)) {
					t.Fatalf("expiry or original clocks lost: %+v", fact)
				}
			}
		}
		if !found {
			t.Fatal("expired intent fact absent")
		}
	case <-ctx.Done():
		t.Fatal("real expiry was not delivered")
	}
}

func TestMobileDigestRetainsIdentityAndBusinessChanges(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	data := mobileData{Lines: []mobileLine{{ID: "line-1", CardID: "card-1", Operations: map[string]state.Readiness{
		"vowifi_call": {Ready: true, Facts: []state.FactView{{Layer: state.LayerIMS, Condition: state.ConditionReady,
			Available: true, Fresh: true, Generation: "provider-1", Epoch: 1, Sequence: 7,
			ObservedAt: at, ReceivedAt: at, ExpiresAt: at.Add(10 * time.Second)}}},
	}}}}
	data.Lines[0].Incoming = &vowifiipc.PendingIncomingCall{CallID: "incoming-1", ReceivedAt: at}
	data.Messages = []providermessages.Record{{ReceivedAt: at}}
	data.CellularCalls = []cellularmedia.IncomingCallView{{Actionable: true}}
	data.CellularCalls[0].IncomingEventID = "ring-1"
	initial, err := mobileDigest(data)
	if err != nil {
		t.Fatal(err)
	}
	data.Lines[0].Operations["vowifi_call"].Facts[0].ReceivedAt = at.Add(time.Second)
	data.Lines[0].Operations["vowifi_call"].Facts[0].ExpiresAt = at.Add(11 * time.Second)
	confirmed, err := mobileDigest(data)
	if err != nil || initial != confirmed {
		t.Fatal("receipt-clock-only confirmation was considered a business change")
	}
	baseline, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*mobileData)
	}{
		{"card", func(d *mobileData) { d.Lines[0].CardID = "card-2" }},
		{"generation", func(d *mobileData) { d.Lines[0].Operations["vowifi_call"].Facts[0].Generation = "provider-2" }},
		{"epoch", func(d *mobileData) { d.Lines[0].Operations["vowifi_call"].Facts[0].Epoch++ }},
		{"sequence", func(d *mobileData) { d.Lines[0].Operations["vowifi_call"].Facts[0].Sequence++ }},
		{"observation", func(d *mobileData) { d.Lines[0].Operations["vowifi_call"].Facts[0].ObservedAt = at.Add(time.Second) }},
		{"freshness", func(d *mobileData) { d.Lines[0].Operations["vowifi_call"].Facts[0].Fresh = false }},
		{"blocked", func(d *mobileData) {
			d.Lines[0].Operations["vowifi_call"] = state.Readiness{Blocked: []state.Layer{state.LayerIMS}}
		}},
		{"incomplete", func(d *mobileData) { d.Incomplete = true }},
		{"incoming time", func(d *mobileData) { d.Lines[0].Incoming.ReceivedAt = at.Add(time.Second) }},
		{"incoming removed", func(d *mobileData) { d.Lines[0].Incoming = nil }},
		{"active", func(d *mobileData) { d.Lines[0].Active = &vowifiipc.ActiveCall{CallID: "call-1"} }},
		{"cellular incoming", func(d *mobileData) { d.CellularCalls[0].IncomingEventID = "ring-2" }},
		{"cellular claim", func(d *mobileData) { d.CellularCalls[0].Actionable = false }},
		{"message time", func(d *mobileData) { d.Messages[0].ReceivedAt = at.Add(time.Second) }},
	} {
		var changed mobileData
		if err := json.Unmarshal(baseline, &changed); err != nil {
			t.Fatal(err)
		}
		test.change(&changed)
		digest, err := mobileDigest(changed)
		if err != nil || digest == confirmed {
			t.Fatalf("%s change suppressed: err=%v", test.name, err)
		}
	}
}

type fakeMobileStatusControl struct {
	mu    sync.Mutex
	calls map[string]int
	fn    func(context.Context, string) (vowifiipc.Snapshot, error)
}

func (f *fakeMobileStatusControl) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNotFound)
}

func (f *fakeMobileStatusControl) Status(ctx context.Context, lineID string) (vowifiipc.Snapshot, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[lineID]++
	fn := f.fn
	f.mu.Unlock()
	return fn(ctx, lineID)
}

func (f *fakeMobileStatusControl) count(lineID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[lineID]
}

func applyCoreFact(t *testing.T, replay *events.Replay, at time.Time, seq uint64, lineID string, layer state.Layer, cond state.Condition, available bool, code string) {
	t.Helper()
	if _, err := replay.Apply(events.Record{
		ReceivedAt: at, Epoch: 1,
		Event: events.Event{
			SchemaVersion: events.SchemaVersion,
			EventID:       lineID + "-" + string(layer) + "-" + code,
			LineID:        lineID,
			ProducerRole:  events.RoleCore,
			ProducerID:    "core-1",
			Layer:         layer,
			Condition:     cond,
			Available:     available,
			Code:          code,
			Generation:    "config-1",
			Sequence:      seq,
			ObservedAt:    at,
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestReadMobileSnapshotSkipsDisabledOrUninitializedVoWiFiAndKeepsRealErrorsIncomplete(t *testing.T) {
	at := time.Unix(1_800_000_000, 0).UTC()
	now := func() time.Time { return at }

	t.Run("cellular-only and uninitialized lines do not set Incomplete", func(t *testing.T) {
		replay, err := events.NewReplay(30 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "lines.db"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer catalog.Close()

		for _, line := range []linecatalog.Line{
			{ID: "line-vowifi-off", Enabled: true, CardID: "8944100000000000001", SIM: linecatalog.SIMConfig{IMSI: "234100000000001", MCC: "234", MNC: "10"}},
			{ID: "line-uninit", Enabled: true, CardID: "8944100000000000002", SIM: linecatalog.SIMConfig{IMSI: "234100000000002", MCC: "234", MNC: "10"}},
			{ID: "line-prov-unavail", Enabled: true, CardID: "8944100000000000003", SIM: linecatalog.SIMConfig{IMSI: "234100000000003", MCC: "234", MNC: "10"}},
			{ID: "line-vowifi-on", Enabled: true, CardID: "8944100000000000004", SIM: linecatalog.SIMConfig{IMSI: "234100000000004", MCC: "234", MNC: "10"}},
			{ID: "line-disabled", Enabled: false, CardID: "8944100000000000005", SIM: linecatalog.SIMConfig{IMSI: "234100000000005", MCC: "234", MNC: "10"}},
		} {
			if _, err := catalog.Put(line); err != nil {
				t.Fatal(err)
			}
		}

		applyCoreFact(t, replay, at, 1, "line-vowifi-off", state.LayerVoWiFiIntent, state.ConditionInactive, false, "vowifi_disabled")
		applyCoreFact(t, replay, at, 2, "line-vowifi-off", state.LayerEngineProcess, state.ConditionUnknown, false, "provider_unavailable")
		applyCoreFact(t, replay, at, 1, "line-uninit", state.LayerVoWiFiIntent, state.ConditionUnknown, false, "runtime_intent_uninitialized")
		applyCoreFact(t, replay, at, 1, "line-prov-unavail", state.LayerEngineProcess, state.ConditionUnknown, false, "provider_unavailable")
		applyCoreFact(t, replay, at, 1, "line-vowifi-on", state.LayerVoWiFiIntent, state.ConditionReady, true, "vowifi_enabled")
		applyCoreFact(t, replay, at, 2, "line-vowifi-on", state.LayerEngineProcess, state.ConditionReady, true, "provider_reachable")

		control := &fakeMobileStatusControl{
			fn: func(_ context.Context, lineID string) (vowifiipc.Snapshot, error) {
				if lineID != "line-vowifi-on" {
					return vowifiipc.Snapshot{}, errors.New("provider_unavailable")
				}
				return vowifiipc.Snapshot{IMS: vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true}}, nil
			},
		}
		server := NewServer(replay, now, WithLineCatalog(catalog, nil), WithVoWiFiControl(control))
		snap := server.readMobileSnapshot(context.Background())

		if snap.Incomplete {
			t.Fatalf("spurious Incomplete=true on disabled/uninitialized VoWiFi lines: %+v", snap.Lines)
		}
		byID := map[string]mobileLine{}
		for _, l := range snap.Lines {
			byID[l.ID] = l
		}
		if l := byID["line-vowifi-off"]; l.IMS != "disabled" || l.Failure != "" || control.count(l.ID) != 0 {
			t.Fatalf("line-vowifi-off=%+v calls=%d", l, control.count(l.ID))
		}
		if l := byID["line-uninit"]; l.IMS != "stopped" || l.Failure != "" || control.count(l.ID) != 0 {
			t.Fatalf("line-uninit=%+v calls=%d", l, control.count(l.ID))
		}
		if l := byID["line-prov-unavail"]; l.IMS != "stopped" || l.Failure != "" || control.count(l.ID) != 0 {
			t.Fatalf("line-prov-unavail=%+v calls=%d", l, control.count(l.ID))
		}
		if l := byID["line-disabled"]; l.IMS != "disabled" || l.Failure != "" || control.count(l.ID) != 0 {
			t.Fatalf("line-disabled=%+v calls=%d", l, control.count(l.ID))
		}
		if l := byID["line-vowifi-on"]; l.IMS != string(vowifiipc.LayerReady) || l.Failure != "" || control.count(l.ID) != 1 {
			t.Fatalf("line-vowifi-on=%+v calls=%d", l, control.count(l.ID))
		}
	})

	t.Run("real IPC error on enabled VoWiFi provider keeps Incomplete true", func(t *testing.T) {
		replay, err := events.NewReplay(30 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "lines.db"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer catalog.Close()
		if _, err := catalog.Put(linecatalog.Line{
			ID: "line-active-err", Enabled: true, CardID: "8944100000000000009",
			SIM: linecatalog.SIMConfig{IMSI: "234100000000009", MCC: "234", MNC: "10"},
		}); err != nil {
			t.Fatal(err)
		}
		// Even if LayerEngineProcess reports provider_unavailable, VoWiFi intent IS enabled so we must observe failure.
		applyCoreFact(t, replay, at, 1, "line-active-err", state.LayerVoWiFiIntent, state.ConditionReady, true, "vowifi_enabled")
		applyCoreFact(t, replay, at, 2, "line-active-err", state.LayerEngineProcess, state.ConditionUnknown, false, "provider_unavailable")

		control := &fakeMobileStatusControl{
			fn: func(context.Context, string) (vowifiipc.Snapshot, error) {
				return vowifiipc.Snapshot{}, errors.New("ipc dial failed")
			},
		}
		server := NewServer(replay, now, WithLineCatalog(catalog, nil), WithVoWiFiControl(control))
		snap := server.readMobileSnapshot(context.Background())

		if !snap.Incomplete || control.count("line-active-err") != 1 || len(snap.Lines) != 1 || snap.Lines[0].Failure != "provider_status_unavailable" {
			t.Fatalf("expected Incomplete=true for real IPC error on active VoWiFi line: snap=%+v calls=%d", snap, control.count("line-active-err"))
		}
	})

	t.Run("real IPC timeout on active VoWiFi provider keeps Incomplete true", func(t *testing.T) {
		replay, err := events.NewReplay(30 * time.Second)
		if err != nil {
			t.Fatal(err)
		}
		catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "lines.db"), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer catalog.Close()
		if _, err := catalog.Put(linecatalog.Line{
			ID: "line-timeout", Enabled: true, CardID: "8944100000000000010",
			SIM: linecatalog.SIMConfig{IMSI: "234100000000010", MCC: "234", MNC: "10"},
		}); err != nil {
			t.Fatal(err)
		}
		applyCoreFact(t, replay, at, 1, "line-timeout", state.LayerVoWiFiIntent, state.ConditionReady, true, "vowifi_enabled")
		applyCoreFact(t, replay, at, 2, "line-timeout", state.LayerEngineProcess, state.ConditionReady, true, "provider_reachable")

		control := &fakeMobileStatusControl{
			fn: func(ctx context.Context, _ string) (vowifiipc.Snapshot, error) {
				<-ctx.Done()
				return vowifiipc.Snapshot{}, ctx.Err()
			},
		}
		server := NewServer(replay, now, WithLineCatalog(catalog, nil), WithVoWiFiControl(control))
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		snap := server.readMobileSnapshot(ctx)

		if !snap.Incomplete || len(snap.Lines) != 1 || snap.Lines[0].Failure == "" {
			t.Fatalf("expected Incomplete=true for IPC timeout on active VoWiFi line: snap=%+v", snap)
		}
	})
}
