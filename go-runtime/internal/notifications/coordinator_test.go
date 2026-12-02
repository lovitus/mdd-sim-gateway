package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/allowance"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/systemstatus"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

type coordinatorSMS struct {
	sources []providermessages.NotificationSource
	acked   []string
	failure error
	onRead  func()
}

func TestRealtimeTransportContractAllowsOnlyManagedTransports(t *testing.T) {
	store := openNotificationStore(t)
	for _, kind := range []string{EventIncomingSMS, EventIncomingCall} {
		for _, transport := range []string{"vowifi", "cellular", "other"} {
			_, _, _, err := store.Intake(Event{SourceID: kind + "-" + transport, Type: kind, LineID: "line-1", CardID: "12345678", Transport: transport, Title: "fixture", Text: "fixture", Peer: "+100", OccurredAt: time.Now()}, time.Now())
			if (transport == "other") != (err != nil) {
				t.Fatalf("kind=%s transport=%s err=%v", kind, transport, err)
			}
		}
	}
}

func (source *coordinatorSMS) PendingNotificationSources(int) ([]providermessages.NotificationSource, error) {
	if source.onRead != nil {
		source.onRead()
	}
	if source.failure != nil {
		return nil, source.failure
	}
	return append([]providermessages.NotificationSource(nil), source.sources...), nil
}

func TestSMSFailureDoesNotBlockCallsOrRepeatLogsOnEveryWake(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Now().UTC()
	enableWebhook(t, store, now)
	reads := make(chan struct{}, 16)
	sms := &coordinatorSMS{failure: errors.New("private diagnostic detail"), onRead: func() { reads <- struct{}{} }}
	calls := &coordinatorCalls{sources: []callhistory.NotificationSource{{SchemaVersion: 1, SourceID: "independent-cellular-call", LineID: "line-1", CardID: "12345678", Transport: "cellular", Peer: "+200", ReceivedAt: now, NotBefore: now}}}
	line := linecatalog.Line{SchemaVersion: 1, ID: "line-1", Name: "Line", CardID: "12345678"}
	engine, err := NewEngine(EngineConfig{Context: t.Context(), Store: store, Sender: senderFunc(func(context.Context, Delivery, Event, Config) Outcome {
		return Outcome{State: DeliveryDelivered, Code: "notification_delivered", Wrote: true}
	})})
	if err != nil {
		t.Fatal(err)
	}
	logs := []string{}
	coordinator, err := NewCoordinator(CoordinatorConfig{Context: t.Context(), Store: store, Engine: engine, SMS: sms, Calls: calls,
		SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "partial", Stale: true}},
		Catalog:      coordinatorCatalog{snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1, Lines: []linecatalog.Line{line}}, lines: map[string]linecatalog.Line{"line-1": line}},
		Allowance:    coordinatorAllowance{"line-1": {SchemaVersion: 1, LineID: "line-1", Revision: 1}},
		Logf:         func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.BindVerifier(coordinator); err != nil {
		t.Fatal(err)
	}
	defer coordinator.Close()
	coordinator.Start()
	for i := 0; i < 5; i++ {
		select {
		case <-reads:
		case <-time.After(2 * time.Second):
			t.Fatal("coordinator stopped processing independent producers")
		}
		coordinator.Wake()
	}
	coordinator.Close()
	if len(calls.acked) == 0 {
		t.Fatal("SMS failure blocked call source")
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "notification_sms_source_failed") || strings.Contains(logs[0], "private diagnostic detail") {
		t.Fatalf("unsafe or repeated logs: %v", logs)
	}
}

func (source *coordinatorSMS) AckNotificationSource(id string) error {
	source.acked = append(source.acked, id)
	return nil
}

type coordinatorCalls struct {
	sources []callhistory.NotificationSource
	acked   []string
}

func (source *coordinatorCalls) PendingNotificationSources(time.Time, int) ([]callhistory.NotificationSource, error) {
	return append([]callhistory.NotificationSource(nil), source.sources...), nil
}

func (source *coordinatorCalls) AckNotificationSource(id string) error {
	source.acked = append(source.acked, id)
	return nil
}

type coordinatorSystemStatus struct{ snapshot systemstatus.Snapshot }

func (source coordinatorSystemStatus) Snapshot(time.Time) systemstatus.Snapshot {
	return source.snapshot
}

type coordinatorCatalog struct {
	snapshot linecatalog.Snapshot
	lines    map[string]linecatalog.Line
}

func (source coordinatorCatalog) Snapshot() (linecatalog.Snapshot, error) {
	return source.snapshot, nil
}
func (source coordinatorCatalog) Get(id string) (linecatalog.Line, error) {
	line, found := source.lines[id]
	if !found {
		return linecatalog.Line{}, errors.New("line not found")
	}
	return line, nil
}

type coordinatorAllowance map[string]allowance.Snapshot

func (source coordinatorAllowance) Snapshot(id string) (allowance.Snapshot, error) {
	snapshot, found := source[id]
	if !found {
		return allowance.Snapshot{}, errors.New("allowance not found")
	}
	return snapshot, nil
}

func TestCoordinatorDrainsRealtimeFactsWhileHostBaselineIsUnavailable(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	sms := &coordinatorSMS{sources: []providermessages.NotificationSource{{
		SchemaVersion: 1, SourceID: "vowifi-sms-source", LineID: "line-1", CardID: "12345678", Transport: "vowifi",
		Sender: "+100", Body: "hello", ReceivedAt: now,
	}}}
	calls := &coordinatorCalls{sources: []callhistory.NotificationSource{{
		SchemaVersion: 1, SourceID: "vowifi-call-source", LineID: "line-1", CardID: "12345678", Transport: "vowifi",
		Peer: "+200", ReceivedAt: now, NotBefore: now,
	}}}
	line := linecatalog.Line{SchemaVersion: 1, ID: "line-1", Name: "Line", CardID: "12345678"}
	engine, err := NewEngine(EngineConfig{
		Context: t.Context(), Store: store,
		Sender: senderFunc(func(context.Context, Delivery, Event, Config) Outcome {
			return Outcome{State: DeliveryDelivered, Code: "notification_delivered", Wrote: true}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := NewCoordinator(CoordinatorConfig{
		Context: t.Context(), Store: store, Engine: engine, SMS: sms, Calls: calls,
		SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "partial", Stale: true}},
		Catalog:      coordinatorCatalog{snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1, Lines: []linecatalog.Line{line}}, lines: map[string]linecatalog.Line{"line-1": line}},
		Allowance:    coordinatorAllowance{"line-1": {SchemaVersion: 1, LineID: "line-1", Revision: 1}},
		Now:          func() time.Time { return now }, Logf: func(string, ...any) {},
	})
	if err != nil || engine.BindVerifier(coordinator) != nil {
		t.Fatalf("coordinator err=%v", err)
	}
	defer coordinator.Close()
	if err := coordinator.cycle(); err == nil {
		t.Fatal("partial System Status unexpectedly seeded host baseline")
	}
	if len(sms.acked) != 1 || len(calls.acked) != 1 {
		t.Fatalf("sms ack=%v call ack=%v", sms.acked, calls.acked)
	}
	if _, _, created, err := store.Intake(Event{SourceID: sms.sources[0].SourceID, Type: EventIncomingSMS,
		LineID: "line-1", LineName: "Line", CardID: line.CardID, Transport: "vowifi", Title: "VoWiFi 短信 · Line",
		Text: "hello", Peer: "+100", OccurredAt: now}, now); err != nil || created {
		t.Fatalf("SMS destination receipt missing created=%t err=%v", created, err)
	}
}

func TestCoordinatorDrainsCellularFactsWhileHostBaselineIsUnavailable(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	sms := &coordinatorSMS{sources: []providermessages.NotificationSource{{
		SchemaVersion: 1, SourceID: "cellular-sms-source", LineID: "line-1", CardID: "12345678", Transport: "cellular",
		Sender: "+100", Body: "hello", ReceivedAt: now,
	}}}
	calls := &coordinatorCalls{sources: []callhistory.NotificationSource{{
		SchemaVersion: 1, SourceID: "cellular-call-source", LineID: "line-1", CardID: "12345678", Transport: "cellular",
		Peer: "+200", ReceivedAt: now, NotBefore: now,
	}}}
	line := linecatalog.Line{SchemaVersion: 1, ID: "line-1", Name: "Line", CardID: "12345678"}
	engine, err := NewEngine(EngineConfig{
		Context: t.Context(), Store: store,
		Sender: senderFunc(func(context.Context, Delivery, Event, Config) Outcome {
			return Outcome{State: DeliveryDelivered, Code: "notification_delivered", Wrote: true}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	coordinator, err := NewCoordinator(CoordinatorConfig{
		Context: t.Context(), Store: store, Engine: engine, SMS: sms, Calls: calls,
		SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "partial", Stale: true}},
		Catalog:      coordinatorCatalog{snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1, Lines: []linecatalog.Line{line}}, lines: map[string]linecatalog.Line{"line-1": line}},
		Allowance:    coordinatorAllowance{"line-1": {SchemaVersion: 1, LineID: "line-1", Revision: 1}},
		Now:          func() time.Time { return now }, Logf: func(string, ...any) {},
	})
	if err != nil || engine.BindVerifier(coordinator) != nil {
		t.Fatalf("coordinator err=%v", err)
	}
	defer coordinator.Close()
	if err := coordinator.cycle(); err == nil {
		t.Fatal("partial System Status unexpectedly seeded host baseline")
	}
	if len(sms.acked) != 1 || len(calls.acked) != 1 {
		t.Fatalf("sms ack=%v call ack=%v", sms.acked, calls.acked)
	}
	if _, _, created, err := store.Intake(Event{SourceID: sms.sources[0].SourceID, Type: EventIncomingSMS,
		LineID: "line-1", LineName: "Line", CardID: line.CardID, Transport: "cellular", Title: "蜂窝 Modem 短信 · Line",
		Text: "hello", Peer: "+100", OccurredAt: now}, now); err != nil || created {
		t.Fatalf("SMS destination receipt missing created=%t err=%v", created, err)
	}
}

func TestRealtimeNotificationCardIdentityDoesNotFollowCatalogReplacement(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	sms := &coordinatorSMS{sources: []providermessages.NotificationSource{{
		SchemaVersion: 1, SourceID: "vowifi-sms-old-card", LineID: "line-1", CardID: "11112222",
		Transport: "vowifi", Sender: "+100", Body: "hello", ReceivedAt: now,
	}}}
	replacement := linecatalog.Line{SchemaVersion: 1, ID: "line-1", Name: "Replacement", CardID: "33334444",
		SIM: linecatalog.SIMConfig{MSISDN: "+1999"}}
	coordinator := &Coordinator{config: CoordinatorConfig{
		Store: store, SMS: sms,
		Catalog: coordinatorCatalog{lines: map[string]linecatalog.Line{"line-1": replacement}},
	}}
	if err := coordinator.drainSMS(now); err != nil {
		t.Fatal(err)
	}
	deliveries, err := store.Deliveries(10)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries=%+v err=%v", deliveries, err)
	}
	event, _, err := store.EventForDelivery(deliveries[0].DeliveryID)
	if err != nil || event.CardID != "11112222" || event.LineName != "line-1" || event.MSISDN != "" {
		t.Fatalf("event followed replacement catalog identity: event=%+v err=%v", event, err)
	}
}

func TestCoordinatorSeedSkipsLinesWithoutExactCardAndISODate(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	valid := linecatalog.Line{SchemaVersion: 1, ID: "valid", CardID: "12345678"}
	noCard := linecatalog.Line{SchemaVersion: 1, ID: "no-card"}
	badDate := linecatalog.Line{SchemaVersion: 1, ID: "bad-date", CardID: "87654321"}
	catalog := coordinatorCatalog{
		snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1, Lines: []linecatalog.Line{valid, noCard, badDate}},
		lines:    map[string]linecatalog.Line{"valid": valid, "no-card": noCard, "bad-date": badDate},
	}
	allowances := coordinatorAllowance{
		"valid":    {SchemaVersion: 1, LineID: "valid", Revision: 1, Values: allowance.Values{ValidUntil: "2026-09-03"}},
		"no-card":  {SchemaVersion: 1, LineID: "no-card", Revision: 1, Values: allowance.Values{ValidUntil: "2026-09-03"}},
		"bad-date": {SchemaVersion: 1, LineID: "bad-date", Revision: 1, Values: allowance.Values{ValidUntil: "legacy-value"}},
	}
	candidate := reminderEvent(valid, allowances["valid"], "Asia/Shanghai", 2, now)
	candidate.SchemaVersion, candidate.EventID, candidate.Kind, candidate.IntakeRevision = 1, "candidate-event", KindEvent, 1
	if err := candidate.Validate(); err != nil {
		t.Fatalf("valid reminder candidate=%+v err=%v", candidate, err)
	}
	engine, _ := NewEngine(EngineConfig{Context: t.Context(), Store: store,
		Sender: senderFunc(func(context.Context, Delivery, Event, Config) Outcome {
			return Outcome{State: DeliveryDelivered, Code: "notification_delivered", Wrote: true}
		})})
	coordinator, err := NewCoordinator(CoordinatorConfig{
		Context: t.Context(), Store: store, Engine: engine, SMS: &coordinatorSMS{}, Calls: &coordinatorCalls{},
		SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "complete", SampledAt: &now, Stale: false, Alerts: []systemstatus.Alert{}}},
		Catalog:      catalog, Allowance: allowances, Now: func() time.Time { return now }, Logf: func(string, ...any) {},
	})
	if err != nil || engine.BindVerifier(coordinator) != nil {
		t.Fatalf("coordinator err=%v", err)
	}
	defer coordinator.Close()
	if err := coordinator.cycle(); err != nil {
		t.Fatal(err)
	}
	receipts := 0
	if err := store.db.View(func(tx *bolt.Tx) error {
		receipts = tx.Bucket(bucketReceipts).Stats().KeyN
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// A line currently two days from expiry seeds the already crossed 3-day
	// and current 2-day thresholds. Invalid card/date facts seed nothing.
	if receipts != 2 {
		t.Fatalf("receipt count=%d", receipts)
	}
}

func TestPartialSystemStatusDoesNotClearAnActiveHostAlert(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	key := deterministicID("host-alert-key", "disk_usage_warning\x00host.disk")
	baseline := HostAlertInput{Key: key, Code: "disk_usage_warning", Scope: "host.disk", Severity: "warning", Title: "Disk", Text: "warning"}
	if err := store.SeedReceipts(nil, []HostAlertInput{baseline}); err != nil {
		t.Fatal(err)
	}
	coordinator := &Coordinator{config: CoordinatorConfig{
		Store: store, SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "partial", Stale: false}},
	}}
	if err := coordinator.reconcileHost(now); err != nil {
		t.Fatal(err)
	}
	var active bool
	if err := store.db.View(func(tx *bolt.Tx) error {
		var value hostAlertState
		if err := json.Unmarshal(tx.Bucket(bucketHostState).Get([]byte(key)), &value); err != nil {
			return err
		}
		active = value.Active
		return nil
	}); err != nil || !active {
		t.Fatalf("active=%t err=%v", active, err)
	}
}

func TestCompleteStatusWithoutSampleTimeDoesNotPublishOrPanic(t *testing.T) {
	store := openNotificationStore(t)
	coordinator := &Coordinator{config: CoordinatorConfig{Store: store, SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "complete", Stale: false}}}}
	if err := coordinator.reconcileHost(time.Unix(1800000000, 0)); err != nil {
		t.Fatal(err)
	}
	items, err := store.HostAlerts()
	if err != nil || len(items) != 0 {
		t.Fatalf("unobserved status produced alerts: %v %v", items, err)
	}
}

func TestActivationReminderVerifierFencesCardDateAndCalendarDay(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	line := linecatalog.Line{SchemaVersion: 1, ID: "line-1", CardID: "12345678"}
	catalog := coordinatorCatalog{lines: map[string]linecatalog.Line{"line-1": line}}
	allowances := coordinatorAllowance{"line-1": {
		SchemaVersion: 1, LineID: "line-1", Revision: 9, Values: allowance.Values{ValidUntil: "2026-09-03"},
	}}
	coordinator := &Coordinator{config: CoordinatorConfig{Catalog: catalog, Allowance: allowances, Now: func() time.Time { return now }}}
	event := reminderEvent(line, allowances["line-1"], "Asia/Shanghai", 2, now)
	if code := coordinator.ValidateNotificationEvent(context.Background(), event); code != "" {
		t.Fatalf("valid reminder code=%s", code)
	}
	changed := line
	changed.CardID = "87654321"
	catalog.lines["line-1"] = changed
	if code := coordinator.ValidateNotificationEvent(context.Background(), event); code != "activation_reminder_card_changed" {
		t.Fatalf("card code=%s", code)
	}
	catalog.lines["line-1"] = line
	changedAllowance := allowances["line-1"]
	changedAllowance.Values.ValidUntil = "2026-09-04"
	allowances["line-1"] = changedAllowance
	if code := coordinator.ValidateNotificationEvent(context.Background(), event); code != "activation_reminder_date_changed" {
		t.Fatalf("date code=%s", code)
	}
	allowances["line-1"] = allowance.Snapshot{SchemaVersion: 1, LineID: "line-1", Revision: 10, Values: allowance.Values{ValidUntil: "2026-09-03"}}
	coordinator.config.Now = func() time.Time { return now.Add(24 * time.Hour) }
	if code := coordinator.ValidateNotificationEvent(context.Background(), event); code != "activation_reminder_day_changed" {
		t.Fatalf("day code=%s", code)
	}
}

func TestActivationReminderIsIdempotentAcrossCyclesOnTheSameLocalDay(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	enableWebhook(t, store, now)
	if err := store.SeedReceipts(nil, nil); err != nil {
		t.Fatal(err)
	}
	line := linecatalog.Line{SchemaVersion: 1, ID: "line-1", Name: "Original", CardID: "12345678"}
	catalog := coordinatorCatalog{
		snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1, Lines: []linecatalog.Line{line}},
		lines:    map[string]linecatalog.Line{"line-1": line},
	}
	allowances := coordinatorAllowance{"line-1": {
		SchemaVersion: 1, LineID: "line-1", Revision: 2, Values: allowance.Values{ValidUntil: "2026-09-04"},
	}}
	coordinator := &Coordinator{config: CoordinatorConfig{Store: store, Catalog: catalog, Allowance: allowances}}
	if err := coordinator.produceReminders(now); err != nil {
		t.Fatal(err)
	}
	line.Name, line.SIM.MSISDN = "Renamed", "+123"
	catalog.snapshot.Lines[0], catalog.lines["line-1"] = line, line
	if err := coordinator.produceReminders(now.Add(time.Minute)); err != nil {
		t.Fatalf("same-day replay failed after catalog enrichment changed: %v", err)
	}
	deliveries, err := store.Deliveries(10)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("deliveries=%+v err=%v", deliveries, err)
	}
}

func TestCoordinatorDrainsOccurredAtDriftedDuplicateAndPurgedLineWithoutReplay(t *testing.T) {
	store := openNotificationStore(t)
	t0 := time.Date(2026, 9, 26, 18, 25, 38, 599463024, time.UTC)
	drifted := time.Date(2026, 9, 26, 18, 26, 58, 515921818, time.UTC)
	enableWebhook(t, store, t0)
	if err := store.SeedReceipts(nil, nil); err != nil {
		t.Fatal(err)
	}
	messages, err := providermessages.OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = messages.Close() })
	smsEvent := providermessages.Event{
		SchemaVersion: providermessages.SchemaVersion, EventID: "sip-call:sept26-dup",
		LineID: "line-1", ProviderID: "provider-1", ProcessGeneration: "gen-1",
		Kind: providermessages.KindReceived, ObservedAt: t0, Sender: "+447700900123", Recipient: "+447700900999", Body: "Verification code",
	}
	if _, _, err := messages.AcceptWithNotification(smsEvent, "8944100000000000001", t0); err != nil {
		t.Fatal(err)
	}
	initialSources, err := messages.PendingNotificationSources(10)
	if err != nil || len(initialSources) != 1 {
		t.Fatalf("initial sources=%+v err=%v", initialSources, err)
	}
	sourceID := initialSources[0].SourceID
	var sentCount atomic.Int32
	engine, err := NewEngine(EngineConfig{
		Context: t.Context(), Store: store,
		Sender: senderFunc(func(context.Context, Delivery, Event, Config) Outcome {
			sentCount.Add(1)
			return Outcome{State: DeliveryDelivered, Code: "notification_delivered", Wrote: true}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	line := linecatalog.Line{SchemaVersion: 1, ID: "line-1", Name: "Line 1", CardID: "8944100000000000001"}
	calls := &coordinatorCalls{}
	sampledAt := drifted
	logs := []string{}
	coordinator, err := NewCoordinator(CoordinatorConfig{
		Context: t.Context(), Store: store, Engine: engine, SMS: messages, Calls: calls,
		SystemStatus: coordinatorSystemStatus{snapshot: systemstatus.Snapshot{State: "complete", SampledAt: &sampledAt}},
		Catalog:      coordinatorCatalog{snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1, Lines: []linecatalog.Line{line}}, lines: map[string]linecatalog.Line{"line-1": line}},
		Allowance:    coordinatorAllowance{"line-1": {SchemaVersion: 1, LineID: "line-1", Revision: 1}},
		Now:          func() time.Time { return drifted },
		Logf:         func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	})
	if err != nil || engine.BindVerifier(coordinator) != nil {
		t.Fatalf("coordinator err=%v", err)
	}
	defer coordinator.Close()
	// First cycle intakes and acks the original SMS at t0; wait for delivery == 1.
	if err := coordinator.cycle(); err != nil {
		t.Fatalf("initial cycle err=%v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for sentCount.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if sentCount.Load() != 1 {
		t.Fatalf("expected 1 initial delivery, got %d", sentCount.Load())
	}
	// Simulate the legacy pre-v2.3.0 stuck outbox state: unacked source with drifted ReceivedAt + a purged line's unacked SMS.
	purgedSMS := smsEvent
	purgedSMS.LineID, purgedSMS.EventID = "line-purged", "sip-call:purged-line-sms"
	if _, _, err := messages.AcceptWithNotification(purgedSMS, "8944100000000000002", drifted); err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeLine("line-purged"); err != nil {
		t.Fatal(err)
	}
	syntheticSMS := &coordinatorSMS{sources: []providermessages.NotificationSource{
		{SchemaVersion: 1, SourceID: sourceID, LineID: "line-1", CardID: "8944100000000000001",
			Transport: "vowifi", Sender: smsEvent.Sender, Body: smsEvent.Body, ReceivedAt: drifted},
		{SchemaVersion: 1, SourceID: "vowifi-sms-purged-test", LineID: "line-purged", CardID: "8944100000000000002",
			Transport: "vowifi", Sender: "+447700900456", Body: "stale on purged line", ReceivedAt: drifted},
	}}
	coordinator.config.SMS = syntheticSMS
	if err := coordinator.cycle(); err != nil {
		t.Fatalf("drifted duplicate or purged line failed to drain cleanly: %v", err)
	}
	if len(syntheticSMS.acked) != 2 {
		t.Fatalf("expected both drifted duplicate and purged-line sources acked, got %v", syntheticSMS.acked)
	}
	time.Sleep(50 * time.Millisecond)
	if sentCount.Load() != 1 {
		t.Fatalf("drifted duplicate or purged line replayed notification: sent=%d", sentCount.Load())
	}
	// Genuine payload conflict on the same SourceID must still fail with a safe typed sub-code.
	conflictSMS := &coordinatorSMS{sources: []providermessages.NotificationSource{
		{SchemaVersion: 1, SourceID: sourceID, LineID: "line-1", CardID: "8944100000000000001",
			Transport: "vowifi", Sender: smsEvent.Sender, Body: "DIFFERENT BODY", ReceivedAt: drifted},
	}}
	coordinator.config.SMS = conflictSMS
	err = coordinator.cycle()
	if err == nil || len(conflictSMS.acked) != 0 {
		t.Fatalf("conflicting payload unexpectedly acked: err=%v acked=%v", err, conflictSMS.acked)
	}
	if code := notificationErrorCode(err); code != "notification_sms_source_failed:conflict" {
		t.Fatalf("expected safe sub-code notification_sms_source_failed:conflict, got %q", code)
	}
}

func TestCoordinatorEmitsHostAlertForNetworkLinkFlapping(t *testing.T) {
	store := openNotificationStore(t)
	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	enableWebhook(t, store, t0)
	if err := store.SeedReceipts(nil, nil); err != nil {
		t.Fatal(err)
	}
	var delivered []Event
	var mu sync.Mutex
	engine, err := NewEngine(EngineConfig{
		Context: t.Context(), Store: store,
		Sender: senderFunc(func(_ context.Context, _ Delivery, event Event, _ Config) Outcome {
			mu.Lock()
			delivered = append(delivered, event)
			mu.Unlock()
			return Outcome{State: DeliveryDelivered, Code: "notification_delivered", Wrote: true}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	status := systemstatus.Snapshot{
		State: "complete", SampledAt: &t0,
		Uplink: systemstatus.Section[systemstatus.UplinkInfo]{
			State: systemstatus.SectionAvailable,
			Value: &systemstatus.UplinkInfo{
				PrimaryInterface: "wlan0", StatusCode: "network_link_flapping",
				LinkFlapsWindow: 4, AgentBurstDropsWindow: 3, DisturbedSamplesWindow: 3,
			},
		},
		Alerts: []systemstatus.Alert{{Severity: "warning", Code: "network_link_flapping", Scope: "host.network"}},
	}
	coordinator, err := NewCoordinator(CoordinatorConfig{
		Context: t.Context(), Store: store, Engine: engine,
		SMS: &coordinatorSMS{}, Calls: &coordinatorCalls{},
		SystemStatus: coordinatorSystemStatus{snapshot: status},
		Catalog:      coordinatorCatalog{snapshot: linecatalog.Snapshot{SchemaVersion: 1, Revision: 1}},
		Allowance:    coordinatorAllowance{},
		Now:          func() time.Time { return t0 },
	})
	if err != nil || engine.BindVerifier(coordinator) != nil {
		t.Fatalf("coordinator err=%v", err)
	}
	defer coordinator.Close()
	if err := coordinator.cycle(); err != nil {
		t.Fatalf("reconcileHost network_link_flapping failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(delivered)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(delivered) != 1 || delivered[0].Type != EventHostAlert || !strings.Contains(delivered[0].Title, "网络") {
		t.Fatalf("expected 1 bilingual network host_alert delivery, got %+v", delivered)
	}
}
