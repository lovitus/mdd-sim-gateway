package providerfacts

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

const testToken = "0123456789abcdef0123456789abcdef"

func TestIMSStartFailureKeepsItsLayerThroughProjection(t *testing.T) {
	snapshot := readySnapshot("generation-1", 1, time.Now().UTC())
	snapshot.Runtime = vowifiipc.RuntimeStatus{Condition: vowifiipc.RuntimeFailed, Code: "ims_register_failed"}
	snapshot.Tunnel = vowifiipc.LayerStatus{Condition: vowifiipc.LayerUnknown, Code: "runtime_start_failed"}
	snapshot.IMS = vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: "ims_register_failed"}
	snapshot.Voice = vowifiipc.LayerStatus{Condition: vowifiipc.LayerStopped, Code: "stopped"}
	snapshot.Messaging = snapshot.Voice
	if err := snapshot.Validate(); err != nil {
		t.Fatal(err)
	}
	facts := snapshotFacts(snapshot)
	for _, fact := range facts {
		if fact.layer == state.LayerIMS && (fact.code != "ims_register_failed" || fact.condition != state.ConditionBlocked) {
			t.Fatal(fact)
		}
		if fact.layer == state.LayerTunnel && (fact.condition != state.ConditionUnknown || fact.available || fact.code == "ims_register_failed") {
			t.Fatal(fact)
		}
	}
}

func TestSnapshotFactsAreDurableAndAppendOnlyOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "facts.db")
	store, err := events.OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	replay, _ := events.NewReplay(30 * time.Second)
	providers := mediaauth.NewProviderDirectory()
	registerTestProvider(t, providers, "generation-1")
	now := time.Unix(1_800_300_000, 0).UTC()
	handler, err := newHandlerWithClock(providers, store, replay, testToken, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	client := Client{URL: server.URL + "/v1/provider/facts", Token: testToken}

	first := readySnapshot("generation-1", 1, now.Add(-time.Second))
	// Real post-DPD incident: datagrams and timed-out exchanges overlap.
	first.Runtime.IKE = &vowifiipc.IKEExchangeEvidence{RequestsSent: 10, ResponseDatagrams: 5, ResponseTimeouts: 6}
	if err := client.Report(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if count, _ := store.Count(); count != 5 {
		t.Fatalf("initial event count=%d", count)
	}
	if fact := projectionFact(t, replay, now, state.LayerVoWiFiRuntime); fact.Detail != "pdn_family=dual;idr=ims.apn.epc.mnc015.mcc234.pub.3gppnetwork.org;manual_register=true" {
		t.Fatalf("runtime network detail=%+v", fact)
	}

	now = now.Add(10 * time.Second)
	second := first
	second.Sequence = 2
	second.ObservedAt = now.Add(-time.Second)
	if err := client.Report(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	if count, _ := store.Count(); count != 5 {
		t.Fatalf("unchanged snapshot appended events: %d", count)
	}
	if fact := projectionFact(t, replay, now.Add(20*time.Second), state.LayerIMS); !fact.Fresh || fact.ReceivedAt != now {
		t.Fatalf("checkpoint did not refresh unchanged fact: %+v", fact)
	}

	now = now.Add(10 * time.Second)
	changed := second
	changed.Sequence = 3
	changed.ObservedAt = now.Add(-time.Second)
	changed.IMS = vowifiipc.LayerStatus{Condition: vowifiipc.LayerBlocked, Code: "temporal_failure"}
	if err := client.Report(context.Background(), changed); err != nil {
		t.Fatal(err)
	}
	if count, _ := store.Count(); count != 6 {
		t.Fatalf("single changed layer event count=%d", count)
	}
	if fact := projectionFact(t, replay, now, state.LayerIMS); fact.Condition != state.ConditionBlocked || fact.Available {
		t.Fatalf("changed IMS fact=%+v", fact)
	}

	server.Close()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = events.OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	restarted, _ := events.NewReplay(30 * time.Second)
	if err := store.ReplayInto(restarted); err != nil {
		t.Fatal(err)
	}
	if fact := projectionFact(t, restarted, now.Add(20*time.Second), state.LayerTunnel); !fact.Fresh || fact.ReceivedAt != now {
		t.Fatalf("restart lost latest full-snapshot checkpoint: %+v", fact)
	}
}

func TestVolatileRuntimeHealthTimestampsDoNotAppendDuplicateRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "facts.db")
	store, err := events.OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	replay, err := events.NewReplay(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	providers := mediaauth.NewProviderDirectory()
	registerTestProvider(t, providers, "generation-1")
	now := time.Unix(1_800_300_000, 0).UTC()
	handler, err := newHandlerWithClock(providers, store, replay, testToken, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := Client{URL: server.URL + "/v1/provider/facts", Token: testToken}

	var lastInbound, lastDPDSuccess, lastIMSExpires time.Time
	for seq := uint64(1); seq <= 50; seq++ {
		if seq > 1 {
			now = now.Add(5 * time.Second)
		}
		inbound := now.Add(-150 * time.Millisecond)
		dpdSuccess := now.Add(-100 * time.Millisecond)
		imsExpires := now.Add(30 * time.Minute)
		if seq >= 25 {
			// Simulate IMS re-REGISTER extending expiry by +1 hour.
			imsExpires = now.Add(90 * time.Minute)
		}
		lastInbound, lastDPDSuccess, lastIMSExpires = inbound, dpdSuccess, imsExpires
		snap := readySnapshot("generation-1", seq, now.Add(-50*time.Millisecond))
		snap.Runtime.Health = &vowifiipc.RuntimeHealth{
			LastInboundAt:    &inbound,
			LastDPDSuccessAt: &dpdSuccess,
			DPDEnabled:       true,
			IMSRegistered:    true,
			IMSExpiresAt:     &imsExpires,
			IMSStatusCode:    200,
		}
		if err := client.Report(context.Background(), snap); err != nil {
			t.Fatalf("seq %d report failed: %v", seq, err)
		}
	}

	if count, err := store.Count(); err != nil || count != 5 {
		t.Fatalf("steady-state heartbeats appended duplicate records: count=%d err=%v", count, err)
	}
	fact := projectionFact(t, replay, now.Add(15*time.Second), state.LayerVoWiFiRuntime)
	if !fact.Fresh || fact.ReceivedAt != now {
		t.Fatalf("runtime fact did not stay fresh via checkpoint: %+v", fact)
	}
	// In-memory projection MUST expose live volatile timestamps (for WebUI RuntimeHealth) with zero disk writes.
	for _, wantToken := range []string{
		"last_inbound_at=" + lastInbound.UTC().Format(time.RFC3339Nano),
		"last_dpd_success_at=" + lastDPDSuccess.UTC().Format(time.RFC3339Nano),
		"ims_expires_at=" + lastIMSExpires.UTC().Format(time.RFC3339Nano),
	} {
		if !strings.Contains(fact.Detail, wantToken) {
			t.Fatalf("projected runtime fact froze stale volatile timestamps: missing %q in %q", wantToken, fact.Detail)
		}
	}
	if fact.Sequence != 50 {
		t.Fatalf("projected runtime fact sequence = %d, want 50", fact.Sequence)
	}
	availability, err := store.Availability("line-1", now)
	if err != nil || availability.Summary.Up <= 0 || availability.Summary.Down != 0 {
		t.Fatalf("48h availability continuity broken: %+v err=%v", availability, err)
	}

	// Structural/fault health change MUST append a new runtime record and apply cleanly over sequence 50.
	now = now.Add(5 * time.Second)
	inbound := now.Add(-150 * time.Millisecond)
	dpdSuccess := now.Add(-100 * time.Millisecond)
	imsExpires := now.Add(90 * time.Minute)
	faulted := readySnapshot("generation-1", 51, now.Add(-50*time.Millisecond))
	faulted.Runtime.Health = &vowifiipc.RuntimeHealth{
		LastInboundAt:    &inbound,
		LastDPDSuccessAt: &dpdSuccess,
		DPDEnabled:       true,
		MissedDPDProbes:  1,
		IMSRegistered:    true,
		IMSExpiresAt:     &imsExpires,
		IMSStatusCode:    200,
	}
	if err := client.Report(context.Background(), faulted); err != nil {
		t.Fatalf("seq 51 report failed: %v", err)
	}
	if count, err := store.Count(); err != nil || count != 6 {
		t.Fatalf("mutating MissedDPDProbes did not append record: count=%d err=%v", count, err)
	}
	faultFact := projectionFact(t, replay, now, state.LayerVoWiFiRuntime)
	if faultFact.Sequence != 51 || !strings.Contains(faultFact.Detail, "dpd_missed=1") {
		t.Fatalf("faulted runtime fact not applied over refreshed sequence: %+v", faultFact)
	}

	// Advancing only volatile timestamps again must stay at 6.
	now = now.Add(5 * time.Second)
	inbound2 := now.Add(-120 * time.Millisecond)
	dpdSuccess2 := now.Add(-80 * time.Millisecond)
	imsExpires2 := now.Add(35 * time.Minute)
	faulted.Sequence = 52
	faulted.ObservedAt = now.Add(-50 * time.Millisecond)
	faulted.Runtime.Health.LastInboundAt = &inbound2
	faulted.Runtime.Health.LastDPDSuccessAt = &dpdSuccess2
	faulted.Runtime.Health.IMSExpiresAt = &imsExpires2
	if err := client.Report(context.Background(), faulted); err != nil {
		t.Fatalf("seq 52 report failed: %v", err)
	}
	if count, err := store.Count(); err != nil || count != 6 {
		t.Fatalf("volatile heartbeat after fault appended duplicate record: count=%d err=%v", count, err)
	}

	// Mutating DPDDead and IMSFailures must each append.
	now = now.Add(5 * time.Second)
	faulted.Sequence = 53
	faulted.ObservedAt = now.Add(-50 * time.Millisecond)
	faulted.Runtime.Health.DPDDead = true
	if err := client.Report(context.Background(), faulted); err != nil {
		t.Fatalf("seq 53 report failed: %v", err)
	}
	if count, err := store.Count(); err != nil || count != 7 {
		t.Fatalf("mutating DPDDead did not append record: count=%d err=%v", count, err)
	}

	now = now.Add(5 * time.Second)
	faulted.Sequence = 54
	faulted.ObservedAt = now.Add(-50 * time.Millisecond)
	faulted.Runtime.Health.IMSFailures = 1
	if err := client.Report(context.Background(), faulted); err != nil {
		t.Fatalf("seq 54 report failed: %v", err)
	}
	if count, err := store.Count(); err != nil || count != 8 {
		t.Fatalf("mutating IMSFailures did not append record: count=%d err=%v", count, err)
	}
}

func TestComparableFactDetailStripsOnlyVolatileRuntimeTimestamps(t *testing.T) {
	detail := "dpd_enabled=true;dpd_dead=false;dpd_missed=0;ims_registered=true;ims_status=200;ims_failures=0;ims_recovering=false;ims_failure=none;last_inbound_at=2026-12-29T01:02:03.123456789Z;last_dpd_success_at=2026-12-29T01:02:04.987654321Z;ims_expires_at=2026-12-29T02:02:03Z;ims_next_attempt_at=2026-12-29T01:05:00Z;ims_retry_after_until=2026-12-29T01:06:00Z;rekey_minutes=60;rekey_state=scheduled;pdn_family=dual;idr=ims.example.org;manual_register=true"
	want := "dpd_enabled=true;dpd_dead=false;dpd_missed=0;ims_registered=true;ims_status=200;ims_failures=0;ims_recovering=false;ims_failure=none;ims_next_attempt_at=2026-12-29T01:05:00Z;ims_retry_after_until=2026-12-29T01:06:00Z;rekey_minutes=60;rekey_state=scheduled;pdn_family=dual;idr=ims.example.org;manual_register=true"
	if got := comparableFactDetail(state.LayerVoWiFiRuntime, detail); got != want {
		t.Fatalf("comparableFactDetail(runtime) =\n%s\nwant:\n%s", got, want)
	}
	// Non-runtime layers must not be altered.
	if got := comparableFactDetail(state.LayerIMS, detail); got != detail {
		t.Fatalf("comparableFactDetail(ims) unexpectedly modified non-runtime detail: %s", got)
	}
}

func TestSnapshotFactsRejectOldGenerationAndInvalidRequests(t *testing.T) {
	store, err := events.OpenBoltStore(filepath.Join(t.TempDir(), "facts.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	replay, _ := events.NewReplay(30 * time.Second)
	providers := mediaauth.NewProviderDirectory()
	registerTestProvider(t, providers, "generation-2")
	handler, _ := newHandlerWithClock(providers, store, replay, testToken, time.Now)

	payload, _ := json.Marshal(readySnapshot("generation-1", 1, time.Now().UTC()))
	request := httptest.NewRequest(http.MethodPut, "/v1/provider/facts", bytes.NewReader(payload))
	request.RemoteAddr = "127.0.0.1:1234"
	request.Header.Set("Authorization", "Bearer "+testToken)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("old generation status=%d body=%s", response.Code, response.Body.String())
	}

	for name, test := range map[string]struct {
		remote, token, body string
		want                int
	}{
		"remote":        {"192.0.2.1:1234", testToken, string(payload), http.StatusForbidden},
		"wrong token":   {"127.0.0.1:1234", "wrong", string(payload), http.StatusUnauthorized},
		"unknown field": {"127.0.0.1:1234", testToken, `{"schema_version":1,"extra":true}`, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodPut, "/v1/provider/facts", bytes.NewBufferString(test.body))
			request.RemoteAddr = test.remote
			request.Header.Set("Authorization", "Bearer "+test.token)
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
			}
		})
	}
}

func readySnapshot(generation string, sequence uint64, at time.Time) vowifiipc.Snapshot {
	ready := vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true, Code: "ready"}
	return vowifiipc.Snapshot{
		SchemaVersion: vowifiipc.SchemaVersion, LineID: "line-1", ProviderID: "provider-1",
		ProcessGeneration: generation, Sequence: sequence, ObservedAt: at,
		Runtime: vowifiipc.RuntimeStatus{Condition: vowifiipc.RuntimeRunning, Code: "ready",
			PDNFamily: "dual", ResponderID: "ims.apn.epc.mnc015.mcc234.pub.3gppnetwork.org", RegisterSupported: true},
		Tunnel: ready, IMS: ready, Voice: ready, Messaging: ready,
	}
}

func registerTestProvider(t *testing.T, providers *mediaauth.ProviderDirectory, generation string) {
	t.Helper()
	if err := providers.Replace(mediaauth.Provider{
		LineID: "line-1", ProviderID: "provider-1", Generation: generation,
		BaseURL: "ws://127.0.0.1:39000", Token: testToken,
	}); err != nil {
		t.Fatal(err)
	}
}

func projectionFact(t *testing.T, replay *events.Replay, at time.Time, layer state.Layer) state.FactView {
	t.Helper()
	for _, projection := range replay.Projections(at) {
		if projection.LineID != "line-1" {
			continue
		}
		for _, fact := range projection.Facts {
			if fact.Layer == layer {
				return fact
			}
		}
	}
	t.Fatalf("missing %s fact", layer)
	return state.FactView{}
}
