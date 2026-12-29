package events

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltsnapshot"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	bolt "go.etcd.io/bbolt"
)

func openTestStore(t *testing.T) (*BoltStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.db")
	store, err := OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store, path
}

func TestBoltStoreActivationAndEpochSurviveRestart(t *testing.T) {
	store, path := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	first := record(RoleAgent, state.LayerHardware, 1, true).Event
	first.EventID = "first"
	first.ProducerID = "agent-a"
	first.Generation = "generation-a"
	firstRecord, err := store.Activate(first, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	replacement := first
	replacement.EventID = "replacement"
	replacement.ProducerID = "agent-b"
	replacement.Generation = "generation-b"
	replacement.Sequence = 1
	replacementRecord, err := store.Activate(replacement, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	lateOld := first
	lateOld.EventID = "late-old"
	lateOld.Sequence = 99
	if _, err := store.Accept(lateOld, now.Add(2*time.Second)); !errors.Is(err, ErrUnauthorizedProducer) {
		t.Fatalf("late producer error = %v", err)
	}
	if firstRecord.Epoch != 1 || replacementRecord.Epoch != 2 {
		t.Fatalf("epochs = %d then %d", firstRecord.Epoch, replacementRecord.Epoch)
	}
}

func TestBoltStoreFailedActivationDoesNotReplaceBinding(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	current := record(RoleAgent, state.LayerHardware, 1, true).Event
	current.EventID = "current"
	if _, err := store.Activate(current, now); err != nil {
		t.Fatal(err)
	}
	invalidReplacement := current
	invalidReplacement.EventID = "invalid"
	invalidReplacement.ProducerID = "replacement"
	invalidReplacement.Generation = "replacement"
	invalidReplacement.Code = "not a valid machine code"
	if _, err := store.Activate(invalidReplacement, now.Add(time.Second)); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("invalid replacement error = %v", err)
	}
	current.EventID = "still-current"
	current.Sequence++
	if _, err := store.Accept(current, now.Add(2*time.Second)); err != nil {
		t.Fatalf("failed transaction changed binding: %v", err)
	}
}

func TestLinePurgerRemovesReplayAndDurablyRejectsLateEvents(t *testing.T) {
	store, _ := openTestStore(t)
	replay, err := NewReplay(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	event := record(RoleAgent, state.LayerHardware, 1, true).Event
	event.EventID = "purged-line-event"
	accepted, err := store.Activate(event, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := replay.Apply(accepted); err != nil {
		t.Fatal(err)
	}
	purger, err := NewLinePurger(store, replay)
	if err != nil {
		t.Fatal(err)
	}
	if err := purger.PurgeLine(event.LineID); err != nil {
		t.Fatal(err)
	}
	if projections := replay.Projections(now); len(projections) != 0 {
		t.Fatalf("purged replay projections=%+v", projections)
	}
	if count, _ := store.Count(); count != 0 {
		t.Fatalf("purged event count=%d", count)
	}
	event.EventID, event.Sequence = "late-purged-line-event", 2
	if _, err := store.Activate(event, now.Add(time.Second)); err == nil {
		t.Fatal("purged line accepted a late event")
	}
}

func TestDiagnosticEntriesAreBoundedScopedAndRedacted(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Now().UTC()
	agent := record(RoleAgent, state.LayerHardware, 1, false).Event
	agent.EventID = "diagnostic-agent"
	agent.Detail = "imsi=234100000000001 peer=+441234567890 ip=192.0.2.10 /Users/private/runtime.log"
	if _, err := store.Activate(agent, now); err != nil {
		t.Fatal(err)
	}
	provider := record(RoleVoWiFi, state.LayerIMS, 1, false).Event
	provider.EventID = "diagnostic-provider"
	provider.Detail = `Authorization: Digest nonce="secret"`
	if _, err := store.Activate(provider, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	other := agent
	other.EventID, other.LineID, other.Generation = "diagnostic-other", "line-other", "generation-other"
	if _, err := store.Activate(other, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	entries, truncated, err := store.DiagnosticEntries(agent.LineID, 2)
	if err != nil || len(entries) != 2 || entries[0].Source != "provider" || entries[1].Source != "agent" {
		t.Fatalf("entries=%+v truncated=%t err=%v", entries, truncated, err)
	}
	joined := fmt.Sprintf("%+v", entries)
	for _, secret := range []string{"234100000000001", "+441234567890", "192.0.2.10", "/Users/private", "nonce=\"secret\"", "generation"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("diagnostic leaked %q: %s", secret, joined)
		}
	}
	if !strings.Contains(joined, "<redacted") {
		t.Fatalf("diagnostic lacked redaction marker: %s", joined)
	}
	if _, _, err := store.DiagnosticEntries(agent.LineID, 501); err == nil {
		t.Fatal("unbounded diagnostic query was accepted")
	}
	multi, _, err := store.DiagnosticEntriesForLines([]string{agent.LineID, other.LineID}, 2, 1)
	if err != nil || len(multi[agent.LineID]) != 1 || len(multi[other.LineID]) != 1 {
		t.Fatalf("multi-line diagnostics=%+v err=%v", multi, err)
	}
}

func TestBoltStoreRejectedGenerationReuseRollsBackBinding(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	first := record(RoleAgent, state.LayerHardware, 1, true).Event
	first.EventID = "first-generation"
	first.ProducerID = "agent-a"
	first.Generation = "generation-a"
	if _, err := store.Activate(first, now); err != nil {
		t.Fatal(err)
	}
	replacement := first
	replacement.EventID = "replacement-generation"
	replacement.ProducerID = "agent-b"
	replacement.Generation = "generation-b"
	if _, err := store.Activate(replacement, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	reused := first
	reused.EventID = "reused-generation"
	reused.Sequence++
	if _, err := store.Activate(reused, now.Add(2*time.Second)); !errors.Is(err, ErrGenerationReused) {
		t.Fatalf("generation reuse error = %v", err)
	}
	replacement.EventID = "replacement-remains-current"
	replacement.Sequence++
	if _, err := store.Accept(replacement, now.Add(3*time.Second)); err != nil {
		t.Fatalf("failed activation changed the binding: %v", err)
	}
}

func TestBoltStoreEventIDIsIdempotentAndCollisionSafe(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	event := record(RoleAgent, state.LayerHardware, 1, true).Event
	event.EventID = "idempotent"
	first, err := store.Activate(event, now)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.Accept(event, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("retry changed record: first=%+v second=%+v", first, second)
	}
	collision := event
	collision.Sequence++
	if _, err := store.Accept(collision, now.Add(time.Minute)); !errors.Is(err, ErrEventIDConflict) {
		t.Fatalf("collision error = %v", err)
	}
	count, err := store.Count()
	if err != nil || count != 1 {
		t.Fatalf("count=%d error=%v", count, err)
	}
}

func TestBoltStoreReplaysAndExportsSameRecords(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	event := record(RoleAgent, state.LayerHardware, 1, true).Event
	if _, err := store.Activate(event, now); err != nil {
		t.Fatal(err)
	}
	replay, err := NewReplay(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplayInto(replay); err != nil {
		t.Fatal(err)
	}
	got := replay.Projections(now)
	if len(got) != 1 {
		t.Fatalf("projection count = %d", len(got))
	}
	if fact := findLayer(t, got[0], state.LayerHardware); !fact.Available || fact.Epoch != 1 {
		t.Fatalf("replayed hardware fact = %+v", fact)
	}
	var exported bytes.Buffer
	if err := store.ExportJSONLines(&exported); err != nil {
		t.Fatal(err)
	}
	fromExport, _ := NewReplay(time.Minute)
	if err := ReadJSONLines(&exported, fromExport, DefaultMaxRecordBytes); err != nil {
		t.Fatal(err)
	}
	exportedProjection := fromExport.Projections(now)
	if len(exportedProjection) != 1 {
		t.Fatalf("export projection count = %d", len(exportedProjection))
	}
	if fact := findLayer(t, exportedProjection[0], state.LayerHardware); !fact.Available || fact.Epoch != 1 {
		t.Fatalf("exported hardware fact = %+v", fact)
	}
}

func TestBoltStoreProtectsFileMode(t *testing.T) {
	store, path := openTestStore(t)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("store mode = %o", info.Mode().Perm())
	}
}

func TestBoltStoreSerializesConcurrentWriters(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	base := record(RoleAgent, state.LayerHardware, 1, true).Event
	base.EventID = "event-1"
	if _, err := store.Activate(base, now); err != nil {
		t.Fatal(err)
	}
	const writers = 24
	var wait sync.WaitGroup
	errorsSeen := make(chan error, writers)
	for index := 0; index < writers; index++ {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			event := base
			event.EventID = fmt.Sprintf("event-%d", index+2)
			event.Sequence = uint64(index + 2)
			_, err := store.Accept(event, now.Add(time.Duration(index+1)*time.Second))
			errorsSeen <- err
		}(index)
	}
	wait.Wait()
	close(errorsSeen)
	for err := range errorsSeen {
		if err != nil {
			t.Fatal(err)
		}
	}
	count, err := store.Count()
	if err != nil || count != writers+1 {
		t.Fatalf("count=%d error=%v", count, err)
	}
	replay, _ := NewReplay(time.Hour)
	if err := store.ReplayInto(replay); err != nil {
		t.Fatal(err)
	}
	fact := findLayer(t, replay.Projections(now.Add(time.Minute))[0], state.LayerHardware)
	if fact.Sequence != writers+1 {
		t.Fatalf("final sequence = %d", fact.Sequence)
	}
}

func TestSnapshotCheckpointRefreshesFactsWithoutAppendingUnchangedEvents(t *testing.T) {
	store, path := openTestStore(t)
	firstAt := time.Unix(1_800_100_000, 0).UTC()
	events := []Event{
		snapshotEvent(state.LayerVoWiFiRuntime, "runtime_ready", 1, firstAt),
		snapshotEvent(state.LayerTunnel, "tunnel_ready", 1, firstAt),
	}
	checkpoint := snapshotCheckpoint("generation-1", []state.Layer{state.LayerVoWiFiRuntime, state.LayerTunnel}, 1, firstAt, firstAt)
	records, stored, err := store.AcceptSnapshot(events, checkpoint)
	if err != nil || len(records) != 2 || !reflect.DeepEqual(stored, checkpoint) {
		t.Fatalf("first snapshot records=%d checkpoint=%+v err=%v", len(records), stored, err)
	}
	if count, _ := store.Count(); count != 2 {
		t.Fatalf("record count=%d", count)
	}

	secondAt := firstAt.Add(20 * time.Second)
	checkpoint.Sequence = 2
	checkpoint.ObservedAt = secondAt
	checkpoint.ReceivedAt = secondAt
	if records, _, err := store.AcceptSnapshot(nil, checkpoint); err != nil || len(records) != 0 {
		t.Fatalf("unchanged snapshot records=%d err=%v", len(records), err)
	}
	if count, _ := store.Count(); count != 2 {
		t.Fatalf("heartbeat appended records: %d", count)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	replay, _ := NewReplay(30 * time.Second)
	if err := store.ReplayInto(replay); err != nil {
		t.Fatal(err)
	}
	projection := replay.Projections(secondAt.Add(20 * time.Second))[0]
	fact := findLayer(t, projection, state.LayerTunnel)
	if !fact.Fresh || fact.ReceivedAt != secondAt {
		t.Fatalf("checkpoint did not refresh fact: %+v", fact)
	}

	older := checkpoint
	older.Sequence = 1
	older.ObservedAt = firstAt
	older.ReceivedAt = secondAt.Add(time.Second)
	if _, _, err := store.AcceptSnapshot(nil, older); !errors.Is(err, ErrOlderCheckpoint) {
		t.Fatalf("older checkpoint error=%v", err)
	}
}

func TestSnapshotCheckpointFencesReplacedGenerationAtomically(t *testing.T) {
	store, _ := openTestStore(t)
	now := time.Unix(1_800_200_000, 0).UTC()
	firstEvent := snapshotEvent(state.LayerTunnel, "tunnel_ready", 1, now)
	firstCheckpoint := snapshotCheckpoint("generation-1", []state.Layer{state.LayerTunnel}, 1, now, now)
	if _, _, err := store.AcceptSnapshot([]Event{firstEvent}, firstCheckpoint); err != nil {
		t.Fatal(err)
	}

	replacementEvent := firstEvent
	replacementEvent.EventID = "snapshot-generation-2-tunnel"
	replacementEvent.Generation = "generation-2"
	replacementEvent.Sequence = 1
	replacementEvent.Condition = state.ConditionBlocked
	replacementEvent.Available = false
	replacementEvent.Code = "tunnel_blocked"
	replacementCheckpoint := snapshotCheckpoint("generation-2", []state.Layer{state.LayerTunnel}, 1, now.Add(time.Second), now.Add(time.Second))
	records, _, err := store.AcceptSnapshot([]Event{replacementEvent}, replacementCheckpoint)
	if err != nil || len(records) != 1 || records[0].Epoch != 2 {
		t.Fatalf("replacement records=%+v err=%v", records, err)
	}

	late := firstCheckpoint
	late.Sequence = 99
	late.ObservedAt = now.Add(2 * time.Second)
	late.ReceivedAt = now.Add(2 * time.Second)
	if _, _, err := store.AcceptSnapshot(nil, late); !errors.Is(err, ErrUnauthorizedProducer) {
		t.Fatalf("late old checkpoint error=%v", err)
	}
	lateEvent := firstEvent
	lateEvent.EventID = "late-old-tunnel"
	lateEvent.Sequence = 99
	lateEvent.ObservedAt = late.ObservedAt
	if _, _, err := store.AcceptSnapshot([]Event{lateEvent}, late); !errors.Is(err, ErrGenerationReused) {
		t.Fatalf("reactivated old generation error=%v", err)
	}
	if count, _ := store.Count(); count != 2 {
		t.Fatalf("failed snapshot transaction changed records: %d", count)
	}
}

func snapshotEvent(layer state.Layer, code string, sequence uint64, at time.Time) Event {
	return Event{
		SchemaVersion: SchemaVersion, EventID: fmt.Sprintf("snapshot-generation-1-%d-%s", sequence, layer),
		LineID: "line-1", ProducerRole: RoleVoWiFi, ProducerID: "provider-1",
		Layer: layer, Condition: state.ConditionReady, Available: true, Code: code,
		Generation: "generation-1", Sequence: sequence, ObservedAt: at,
	}
}

func snapshotCheckpoint(generation string, layers []state.Layer, sequence uint64, observedAt, receivedAt time.Time) ProducerCheckpoint {
	return ProducerCheckpoint{
		LineID: "line-1", ProducerRole: RoleVoWiFi, ProducerID: "provider-1",
		Generation: generation, Layers: layers, Sequence: sequence, ObservedAt: observedAt, ReceivedAt: receivedAt,
	}
}

func TestBoltStoreRejectsUnknownSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		metadata, err := tx.CreateBucket(bucketMetadata)
		if err != nil {
			return err
		}
		return metadata.Put(keySchema, encodeUint64(BoltSchemaVersion+1))
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBoltStore(path, time.Second); !errors.Is(err, ErrStoreSchema) {
		t.Fatalf("schema error = %v", err)
	}
}

func TestGenerationClockSeenIsBoundedAt64AndPreservesCurrent(t *testing.T) {
	recorder := NewRecorder()
	base := time.Now().UTC().Truncate(time.Second)
	for i := 1; i <= 100; i++ {
		gen := fmt.Sprintf("gen-%03d", i)
		if err := recorder.Authorize("line-1", RoleAgent, "agent-1", gen); err != nil {
			t.Fatalf("authorize %s: %v", gen, err)
		}
		ev := record(RoleAgent, state.LayerHardware, uint64(i), true).Event
		ev.EventID = fmt.Sprintf("bounded-gen-%03d", i)
		ev.ProducerID = "agent-1"
		ev.Generation = gen
		ev.ObservedAt = base.Add(time.Duration(i) * time.Second)
		rec, err := recorder.Accept(ev, ev.ObservedAt)
		if err != nil {
			t.Fatalf("accept %s: %v", gen, err)
		}
		if rec.Epoch != uint64(i) {
			t.Fatalf("epoch = %d, want %d", rec.Epoch, i)
		}
	}
	clock := recorder.streams["line-1\x00hardware"]
	if len(clock.Seen) != maxTrackedGenerations {
		t.Fatalf("len(clock.Seen) = %d, want %d", len(clock.Seen), maxTrackedGenerations)
	}
	if _, ok := clock.Seen[clock.Current]; !ok {
		t.Fatalf("clock.Current %q missing from Seen", clock.Current)
	}
	for fp, ep := range clock.Seen {
		if ep < 37 || ep > 100 {
			t.Fatalf("unexpected retained epoch %d for %q (want 37..100)", ep, fp)
		}
	}
	// Recent replaced generation (epoch 50) must still be rejected.
	if err := recorder.Authorize("line-1", RoleAgent, "agent-1", "gen-050"); !errors.Is(err, ErrGenerationReused) {
		t.Fatalf("recent generation reuse error = %v, want ErrGenerationReused", err)
	}
}

func TestRollingRetentionPreservesReplayInvariantAcrossLimitsAndAge(t *testing.T) {
	if DefaultMaxRecordsPerLine != 500 || DefaultMaxTotalRecords != 10_000 ||
		DefaultMaxRecordAge != 30*24*time.Hour || DefaultCompactThresholdBytes != 32<<20 {
		t.Fatalf("unexpected defaults: perLine=%d total=%d age=%v threshold=%d",
			DefaultMaxRecordsPerLine, DefaultMaxTotalRecords, DefaultMaxRecordAge, DefaultCompactThresholdBytes)
	}

	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "events.db")
	policy := retentionPolicy{
		maxRecordsPerLine:     25,
		maxTotalRecords:       60,
		maxRecordAge:          30 * 24 * time.Hour,
		compactThresholdBytes: 1 << 30, // manual trigger below
		pruneEveryWrites:      10_000,
		now:                   func() time.Time { return now },
	}
	store, err := openBoltStore(path, time.Second, policy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	// 1. Ancient quiet line (60 days old) — MUST remain pinned across age, per-line, and global caps.
	quietAt := now.Add(-60 * 24 * time.Hour)
	quietEv := Event{
		SchemaVersion: SchemaVersion, EventID: "quiet-intent-1", LineID: "line-quiet",
		ProducerRole: RoleCore, ProducerID: "core-1", Layer: state.LayerIntent,
		Condition: state.ConditionReady, Available: true, Code: "enabled",
		Generation: "core-gen-1", Sequence: 1, ObservedAt: quietAt,
	}
	if _, err := store.Activate(quietEv, quietAt); err != nil {
		t.Fatal(err)
	}

	// 2. Active line with an ancient quiet layer (60 days old) + 40 expired records (45 days old) + 10 recent records.
	agedOldAt := now.Add(-45 * 24 * time.Hour)
	agedQuietEv := Event{
		SchemaVersion: SchemaVersion, EventID: "aged-intent-1", LineID: "line-aged",
		ProducerRole: RoleCore, ProducerID: "core-1", Layer: state.LayerIntent,
		Condition: state.ConditionReady, Available: true, Code: "enabled",
		Generation: "core-gen-1", Sequence: 1, ObservedAt: quietAt,
	}
	if _, err := store.Activate(agedQuietEv, quietAt); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 40; i++ {
		ev := Event{
			SchemaVersion: SchemaVersion, EventID: fmt.Sprintf("aged-old-%d", i), LineID: "line-aged",
			ProducerRole: RoleAgent, ProducerID: "agent-1", Layer: state.LayerHardware,
			Condition: state.ConditionReady, Available: true, Code: "hardware_ready",
			Generation: "agent-gen-1", Sequence: uint64(i), ObservedAt: agedOldAt.Add(time.Duration(i) * time.Second),
		}
		if i == 1 {
			if _, err := store.Activate(ev, ev.ObservedAt); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := store.Accept(ev, ev.ObservedAt); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := 41; i <= 50; i++ {
		ev := Event{
			SchemaVersion: SchemaVersion, EventID: fmt.Sprintf("aged-new-%d", i), LineID: "line-aged",
			ProducerRole: RoleAgent, ProducerID: "agent-1", Layer: state.LayerHardware,
			Condition: state.ConditionReady, Available: true, Code: "hardware_ready",
			Generation: "agent-gen-1", Sequence: uint64(i), ObservedAt: now.Add(-time.Duration(51-i) * time.Minute),
		}
		if _, err := store.Accept(ev, ev.ObservedAt); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Four noisy lines each writing 40 recent records (> maxRecordsPerLine=25 and > maxTotalRecords=60 combined).
	for lineIdx := 1; lineIdx <= 4; lineIdx++ {
		lineID := fmt.Sprintf("line-noisy-%d", lineIdx)
		for seq := 1; seq <= 40; seq++ {
			ts := now.Add(-time.Duration(41-seq) * time.Second)
			ev := Event{
				SchemaVersion: SchemaVersion, EventID: fmt.Sprintf("%s-seq-%d", lineID, seq), LineID: lineID,
				ProducerRole: RoleAgent, ProducerID: fmt.Sprintf("agent-%d", lineIdx), Layer: state.LayerHardware,
				Condition: state.ConditionReady, Available: true, Code: "hardware_ready",
				Detail: fmt.Sprintf("sample=%d", seq), Generation: "gen-1", Sequence: uint64(seq), ObservedAt: ts,
			}
			if seq == 1 {
				if _, err := store.Activate(ev, ts); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.Accept(ev, ts); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	beforeReplay, err := NewReplay(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplayInto(beforeReplay); err != nil {
		t.Fatal(err)
	}
	beforeProj := beforeReplay.Projections(now)

	// Force compaction via low size threshold and verify rolling retention + exact replay equivalence.
	store.compactThresholdBytes = 1
	if err := store.CompactIfNeeded(now); err != nil {
		t.Fatal(err)
	}

	afterReplay, err := NewReplay(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplayInto(afterReplay); err != nil {
		t.Fatal(err)
	}
	afterProj := afterReplay.Projections(now)
	if !reflect.DeepEqual(beforeProj, afterProj) {
		t.Fatalf("ReplayInto projections diverged after compaction:\nbefore=%+v\nafter=%+v", beforeProj, afterProj)
	}

	// Verify per-line, global, age, and event_ids consistency.
	perLine := make(map[string]int)
	var totalRecords, totalEventIDs int
	if err := store.view(func(tx *bolt.Tx) error {
		totalEventIDs = tx.Bucket(bucketEventIDs).Stats().KeyN
		return tx.Bucket(bucketRecords).ForEach(func(k, v []byte) error {
			rec, err := decodeRecord(v, store.maxRecordBytes)
			if err != nil {
				return err
			}
			totalRecords++
			perLine[rec.Event.LineID]++
			if rec.Event.LineID == "line-aged" && rec.Event.Layer == state.LayerHardware && rec.ReceivedAt.Before(now.Add(-30*24*time.Hour)) {
				return fmt.Errorf("expired non-pinned record survived retention: %+v", rec)
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if totalRecords != totalEventIDs {
		t.Fatalf("records=%d != event_ids=%d", totalRecords, totalEventIDs)
	}
	if perLine["line-quiet"] != 1 {
		t.Fatalf("ancient quiet line count = %d, want 1", perLine["line-quiet"])
	}
	// line-aged has 1 pinned ancient intent + up to 10 recent hardware (bounded by global cap).
	if perLine["line-aged"] < 2 || perLine["line-aged"] > 11 {
		t.Fatalf("line-aged count = %d, expected 2..11 (1 ancient pin + recent)", perLine["line-aged"])
	}
	for lineIdx := 1; lineIdx <= 4; lineIdx++ {
		lineID := fmt.Sprintf("line-noisy-%d", lineIdx)
		if perLine[lineID] > policy.maxRecordsPerLine {
			t.Fatalf("%s retained %d records > maxPerLine %d", lineID, perLine[lineID], policy.maxRecordsPerLine)
		}
		if perLine[lineID] == 0 {
			t.Fatalf("%s lost all records", lineID)
		}
	}
	// Total retained: at most maxTotalRecords (60) + extra pinned streams outside budget (<= 4).
	if totalRecords > policy.maxTotalRecords+4 {
		t.Fatalf("total retained records = %d, expected <= %d", totalRecords, policy.maxTotalRecords+4)
	}
}

func TestCompactionPreservesAllNonRecordBucketsShrinksFileAndKeepsBackupValid(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	store, err := OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)

	// Populate ALL non-record buckets that must NEVER be pruned or altered:
	eid := strings.Repeat("0", 31) + "1"
	iccid := strings.Repeat("0", 18) + "1"
	softICCID := strings.Repeat("0", 18) + "2"
	if _, err := store.SaveEUICCNotification(eid, agentlink.EUICCNotificationEntry{
		ICCID: iccid, Event: "delete", SequenceNumber: 7, Address: "notify.example.com",
	}, []byte("fixture-signed-notification-payload")); err != nil {
		t.Fatal(err)
	}
	dlCmd := agentlink.EUICCDownloadCommand{
		EID: eid, OperationID: "download-compact-1", Action: agentlink.EUICCDownloadStart,
		ActivationCode: "LPA:1$example.com$fixture-code", ConfirmationCode: "fixture-confirm",
	}
	if err := store.SaveEUICCDownloadRecovery(dlCmd, true); err != nil {
		t.Fatal(err)
	}
	if err := store.BindEUICCDownloadRecovery(eid, dlCmd.OperationID, agentlink.EUICCDownloadMetadata{
		ICCID: iccid, ProfileName: "Fixture Profile", ServiceProviderName: "Fixture Carrier",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.BeginEUICCDeletion(EUICCDeletion{
		EID: eid, ICCID: iccid, OperationID: "del-compact-1", BeforeSequences: []int64{1, 2},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginEUICCSoftDelete(EUICCSoftDeleteEvent{
		EID: eid, ICCID: softICCID, OperationID: "soft-compact-1",
		OriginalNickname: "Fixture", Marker: "DELETED",
	}); err != nil {
		t.Fatal(err)
	}
	noticeID := strings.Repeat("a", 64)
	if _, err := store.PutExitRecoveryExpected("line-exit", recovery.ExitLedger{
		CampaignEpoch: "epoch-1", Failures: 1, Strikes: 1, Tried: []string{"node-a"},
		Notice: &recovery.ExitNotice{
			ID: noticeID, LineID: "line-exit", CardID: iccid,
			LineName: "Fixture Line", Text: "fixture exit notice", OccurredAt: now,
		},
	}, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendAdminAudit(AdminAuditRecord{
		At: now, Method: "PATCH", Route: "/v1/system/preferences", Status: 200, Client: "192.0.2.10",
	}); err != nil {
		t.Fatal(err)
	}

	// Purge one line so purged_lines_v1 is populated.
	purgeReplay, err := NewReplay(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	purgedEv := record(RoleAgent, state.LayerHardware, 1, true).Event
	purgedEv.LineID = "line-purged"
	purgedEv.EventID = "purged-ev-1"
	if _, err := store.Activate(purgedEv, now); err != nil {
		t.Fatal(err)
	}
	purger, err := NewLinePurger(store, purgeReplay)
	if err != nil {
		t.Fatal(err)
	}
	if err := purger.PurgeLine("line-purged"); err != nil {
		t.Fatal(err)
	}

	// Populate bindings, checkpoints, and availability_v1 via AcceptSnapshot.
	layers := []state.Layer{state.LayerVoWiFiRuntime, state.LayerTunnel, state.LayerIMS}
	var snapEvents []Event
	for _, layer := range layers {
		ev := snapshotEvent(layer, "ready", 1, now)
		ev.EventID = fmt.Sprintf("snap-compact-%s", layer)
		snapEvents = append(snapEvents, ev)
	}
	cp := snapshotCheckpoint("generation-1", layers, 1, now, now)
	if _, _, err := store.AcceptSnapshot(snapEvents, cp); err != nil {
		t.Fatal(err)
	}

	// Add an unknown top-level bucket (with nested sub-bucket), a bloated 100-entry
	// legacy generation_streams clock, and 21,000 redundant records in a single fast
	// setup tx to exceed DefaultMaxTotalRecords*2 (20,000) and bloat file size to several MiB.
	const bloatCount = 21_000
	paddedDetail := strings.Repeat("d", 384)
	if err := store.update(func(tx *bolt.Tx) error {
		custom, err := tx.CreateBucketIfNotExists([]byte("unknown-future-bucket-v1"))
		if err != nil {
			return err
		}
		if err := custom.SetSequence(42); err != nil {
			return err
		}
		if err := custom.Put([]byte("k1"), []byte("v1")); err != nil {
			return err
		}
		sub, err := custom.CreateBucketIfNotExists([]byte("nested"))
		if err != nil {
			return err
		}
		if err := sub.Put([]byte("nested-k"), []byte("nested-v")); err != nil {
			return err
		}

		// Legacy bloated generation clock with 100 Seen entries.
		legacySeen := make(map[string]uint64, 100)
		for i := 1; i <= 100; i++ {
			legacySeen[fmt.Sprintf("mdd-agent\x00agent-legacy\x00gen-%03d", i)] = uint64(i)
		}
		legacyClockBytes, err := json.Marshal(generationClock{
			Current: "mdd-agent\x00agent-legacy\x00gen-100",
			Epoch:   100,
			Seen:    legacySeen,
		})
		if err != nil {
			return err
		}
		if err := tx.Bucket(bucketStreams).Put([]byte("line-legacy\x00hardware"), legacyClockBytes); err != nil {
			return err
		}
		if err := tx.Bucket(bucketBindings).Put([]byte(bindingKey("line-bloat", RoleVoWiFi)), []byte("mdd-vowifi\x00provider-bloat\x00gen-bloat")); err != nil {
			return err
		}
		bloatClockBytes, err := json.Marshal(generationClock{
			Current: "mdd-vowifi\x00provider-bloat\x00gen-bloat",
			Epoch:   1,
			Seen:    map[string]uint64{"mdd-vowifi\x00provider-bloat\x00gen-bloat": 1},
		})
		if err != nil {
			return err
		}
		if err := tx.Bucket(bucketStreams).Put([]byte("line-bloat\x00vowifi_runtime"), bloatClockBytes); err != nil {
			return err
		}

		records := tx.Bucket(bucketRecords)
		eventIDs := tx.Bucket(bucketEventIDs)
		for i := 1; i <= bloatCount; i++ {
			ts := now.Add(-time.Duration(bloatCount-i) * time.Second)
			rec := Record{
				ReceivedAt: ts,
				Epoch:      1,
				Event: Event{
					SchemaVersion: SchemaVersion,
					EventID:       fmt.Sprintf("bloat-event-%06d", i),
					LineID:        "line-bloat",
					ProducerRole:  RoleVoWiFi,
					ProducerID:    "provider-bloat",
					Layer:         state.LayerVoWiFiRuntime,
					Condition:     state.ConditionReady,
					Available:     true,
					Code:          "ready",
					Detail:        paddedDetail,
					Generation:    "gen-bloat",
					Sequence:      uint64(i),
					ObservedAt:    ts,
				},
			}
			encoded, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			seq, err := records.NextSequence()
			if err != nil {
				return err
			}
			key := encodeUint64(seq)
			if err := records.Put(key, encoded); err != nil {
				return err
			}
			if err := eventIDs.Put([]byte(rec.Event.EventID), key); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Capture pre-compaction state: Replay projections, non-record buckets verbatim, sequence, and file size.
	beforeReplay, err := NewReplay(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplayInto(beforeReplay); err != nil {
		t.Fatal(err)
	}
	beforeProj := beforeReplay.Projections(now)

	type bucketDump struct {
		seq  uint64
		data map[string][]byte
	}
	dumpNonRecordBuckets := func(s *BoltStore) map[string]bucketDump {
		t.Helper()
		out := make(map[string]bucketDump)
		var walk func(prefix string, b *bolt.Bucket) error
		walk = func(prefix string, b *bolt.Bucket) error {
			d := bucketDump{seq: b.Sequence(), data: make(map[string][]byte)}
			if err := b.ForEach(func(k, v []byte) error {
				if v == nil {
					return walk(prefix+"/"+string(k), b.Bucket(k))
				}
				d.data[string(k)] = append([]byte(nil), v...)
				return nil
			}); err != nil {
				return err
			}
			out[prefix] = d
			return nil
		}
		if err := s.view(func(tx *bolt.Tx) error {
			return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
				if bytes.Equal(name, bucketRecords) || bytes.Equal(name, bucketEventIDs) || bytes.Equal(name, bucketStreams) {
					return nil
				}
				return walk(string(name), b)
			})
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}
	beforeBuckets := dumpNonRecordBuckets(store)

	var seqBefore uint64
	if err := store.view(func(tx *bolt.Tx) error {
		seqBefore = tx.Bucket(bucketRecords).Sequence()
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	// Reopen via real OpenBoltStore: MUST trigger default startup compaction!
	store, err = OpenBoltStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	infoAfter, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if infoAfter.Mode().Perm() != 0o600 {
		t.Fatalf("compacted file permissions = %04o, want 0600", infoAfter.Mode().Perm())
	}
	if _, err := os.Stat(path + ".compact"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale compact sibling left behind: err=%v", err)
	}
	if infoAfter.Size() >= infoBefore.Size()/4 {
		t.Fatalf("compaction did not shrink file dramatically: before=%d after=%d", infoBefore.Size(), infoAfter.Size())
	}

	// Retained records for line-bloat must be capped to DefaultMaxRecordsPerLine (500), plus 3 for line-1.
	countAfter, err := store.Count()
	if err != nil || countAfter != DefaultMaxRecordsPerLine+3 {
		t.Fatalf("compacted record count = %d (want %d), err=%v", countAfter, DefaultMaxRecordsPerLine+3, err)
	}

	// Verify ALL non-record buckets are bit-for-bit identical (including metadata, purged_lines_v1, availability_v1, admin-audit-v1, unknown bucket).
	afterBuckets := dumpNonRecordBuckets(store)
	if !reflect.DeepEqual(beforeBuckets, afterBuckets) {
		t.Fatalf("non-record buckets changed across compaction")
	}

	// Verify legacy generation_streams clock was trimmed to 64 while preserving Current.
	if err := store.view(func(tx *bolt.Tx) error {
		clock, err := decodeClock(tx.Bucket(bucketStreams).Get([]byte("line-legacy\x00hardware")))
		if err != nil {
			return err
		}
		if len(clock.Seen) != maxTrackedGenerations || clock.Current != "mdd-agent\x00agent-legacy\x00gen-100" {
			return fmt.Errorf("unexpected trimmed clock: len=%d current=%q", len(clock.Seen), clock.Current)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Verify ReplayInto projections are bit-for-bit identical.
	afterReplay, err := NewReplay(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ReplayInto(afterReplay); err != nil {
		t.Fatal(err)
	}
	afterProj := afterReplay.Projections(now)
	if !reflect.DeepEqual(beforeProj, afterProj) {
		t.Fatalf("ReplayInto projections changed after startup compaction")
	}

	// Verify records.Sequence() stayed strictly monotonic after compaction.
	var seqAfter uint64
	if err := store.view(func(tx *bolt.Tx) error {
		seqAfter = tx.Bucket(bucketRecords).Sequence()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if seqAfter < seqBefore {
		t.Fatalf("records sequence regressed: before=%d after=%d", seqBefore, seqAfter)
	}
	nextEv := Event{
		SchemaVersion: SchemaVersion, EventID: "post-compact-event-1", LineID: "line-bloat",
		ProducerRole: RoleVoWiFi, ProducerID: "provider-bloat", Layer: state.LayerVoWiFiRuntime,
		Condition: state.ConditionReady, Available: true, Code: "ready",
		Generation: "gen-bloat", Sequence: bloatCount + 1, ObservedAt: now.Add(time.Second),
	}
	if _, err := store.Accept(nextEv, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var lastKey uint64
	if err := store.view(func(tx *bolt.Tx) error {
		k, _ := tx.Bucket(bucketRecords).Cursor().Last()
		lastKey = binary.BigEndian.Uint64(k)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if lastKey <= seqBefore {
		t.Fatalf("post-compaction key %d was not strictly > pre-compaction sequence %d", lastKey, seqBefore)
	}

	// Verify store.Backup() succeeds well under boltsnapshot.MaximumBytes.
	backupBytes, err := store.Backup()
	if err != nil {
		t.Fatalf("Backup() after compaction failed: %v", err)
	}
	if len(backupBytes) == 0 || int64(len(backupBytes)) > boltsnapshot.MaximumBytes {
		t.Fatalf("unexpected backup size %d (max %d)", len(backupBytes), boltsnapshot.MaximumBytes)
	}
}

func TestOnlinePruningAndConcurrentCompactionAreRaceFree(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "events.db")
	store, err := openBoltStore(path, 2*time.Second, retentionPolicy{
		maxRecordsPerLine:     20,
		maxTotalRecords:       50,
		maxRecordAge:          30 * 24 * time.Hour,
		compactThresholdBytes: 64 << 10,
		pruneEveryWrites:      32,
		now:                   func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	base := record(RoleAgent, state.LayerHardware, 1, true).Event
	base.EventID = "race-init"
	base.ObservedAt = now
	if _, err := store.Activate(base, now); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	stopReaders := make(chan struct{})

	// Concurrent writers appending > 200 records to trigger periodic in-tx pruning and online compaction.
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				seq := uint64(worker*100 + i + 2)
				ev := base
				ev.EventID = fmt.Sprintf("race-w%d-%d", worker, i)
				ev.Sequence = seq
				ev.Detail = strings.Repeat("x", 256)
				ev.ObservedAt = now.Add(time.Duration(seq) * time.Millisecond)
				if _, err := store.Accept(ev, ev.ObservedAt); err != nil {
					errCh <- fmt.Errorf("writer %d-%d: %w", worker, i, err)
					return
				}
			}
		}(w)
	}

	// Concurrent readers, backups, and explicit compactions.
	var readerWG sync.WaitGroup
	readerWG.Add(3)
	go func() {
		defer readerWG.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				if _, err := store.Count(); err != nil {
					errCh <- fmt.Errorf("count: %w", err)
					return
				}
				if _, _, err := store.DiagnosticEntries("line-1", 10); err != nil {
					errCh <- fmt.Errorf("diagnostics: %w", err)
					return
				}
			}
		}
	}()
	go func() {
		defer readerWG.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				if _, err := store.Backup(); err != nil {
					errCh <- fmt.Errorf("backup: %w", err)
					return
				}
			}
		}
	}()
	go func() {
		defer readerWG.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				if err := store.CompactIfNeeded(now.Add(time.Minute)); err != nil {
					errCh <- fmt.Errorf("compact: %w", err)
					return
				}
			}
		}
	}()

	wg.Wait()
	close(stopReaders)
	readerWG.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
	if err := store.CompactIfNeeded(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	count, err := store.Count()
	if err != nil {
		t.Fatal(err)
	}
	// After pruning/compaction, single line should be bounded (<= maxRecordsPerLine + < pruneEveryWrites).
	if count > uint64(store.maxRecordsPerLine+store.pruneEveryWrites) {
		t.Fatalf("unbounded record count after online pruning: %d", count)
	}
}

func TestSteadyStateWritesRecycleFreelistWithoutCompactionThrash(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pageSize int
	}{
		{name: "os_default", pageSize: 0},
		{name: "linux_4k", pageSize: 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			path := filepath.Join(t.TempDir(), "events.db")
			// Deliberately configure compactThresholdBytes (64 KiB) smaller than the steady-state
			// working set of 400 records * ~600 B (~240 KiB) so bbolt stays above compactThresholdBytes
			// even after compaction — reproducing the 900 B detail / 32 MiB threshold scenario fast.
			policy := retentionPolicy{
				maxRecordsPerLine:     400,
				maxTotalRecords:       400,
				maxRecordAge:          30 * 24 * time.Hour,
				compactThresholdBytes: 64 << 10,
				pruneEveryWrites:      256,
				pageSize:              tc.pageSize,
				now:                   func() time.Time { return now },
			}
			store, err := openBoltStore(path, time.Second, policy)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()

			layers := []state.Layer{state.LayerVoWiFiRuntime, state.LayerTunnel, state.LayerIMS, state.LayerIMSVoice}
			paddedDetail := strings.Repeat("v", 512)
			writeSnap := func(seq uint64) {
				t.Helper()
				ts := now.Add(time.Duration(seq) * time.Millisecond)
				evs := make([]Event, 0, len(layers))
				for _, layer := range layers {
					ev := snapshotEvent(layer, "ready", seq, ts)
					ev.EventID = fmt.Sprintf("steady-%d-%s", seq, layer)
					ev.Detail = paddedDetail
					evs = append(evs, ev)
				}
				cp := snapshotCheckpoint("generation-1", layers, seq, ts, ts)
				if _, _, err := store.AcceptSnapshot(evs, cp); err != nil {
					t.Fatalf("snapshot seq %d: %v", seq, err)
				}
			}

			// Fill up to steady state (128 snapshots * 4 layers = 512 records), then capture baseline compaction count.
			for seq := uint64(1); seq <= 128; seq++ {
				writeSnap(seq)
			}
			compactionsAtFill := store.compactionCount.Load()

			// Write 1,536 additional steady-state records (384 snapshots * 4 layers = 6 full 256-write prune cycles; > 1024 records).
			// Hysteresis + in-tx freelist recycling MUST prevent repeated compactions every 256 writes.
			for seq := uint64(129); seq <= 512; seq++ {
				writeSnap(seq)
			}
			compactionsAfterSteady := store.compactionCount.Load()
			if compactionsAfterSteady-compactionsAtFill > 1 {
				t.Fatalf("steady-state compaction thrashing: fill=%d after_steady=%d (delta=%d, want <=1)",
					compactionsAtFill, compactionsAfterSteady, compactionsAfterSteady-compactionsAtFill)
			}
			if compactionsAfterSteady > 2 {
				t.Fatalf("excessive total compactions across 2048 appended records: got %d, want <= 2", compactionsAfterSteady)
			}
			count, err := store.Count()
			if err != nil {
				t.Fatal(err)
			}
			// In-tx pruneRecordsTx MUST keep records bounded even when post-compact file > compactThresholdBytes.
			if count > uint64(policy.maxTotalRecords+policy.pruneEveryWrites) {
				t.Fatalf("steady-state record count unbounded: %d (max %d)", count, policy.maxTotalRecords+policy.pruneEveryWrites)
			}
		})
	}
}

func TestFailedCompactionDegradesGracefullyOnOpenAndWrite(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	dir := t.TempDir()
	path := filepath.Join(dir, "events.db")

	// Seed a DB above compactThresholdBytes.
	seedPolicy := retentionPolicy{
		maxRecordsPerLine:     20,
		maxTotalRecords:       20,
		maxRecordAge:          30 * 24 * time.Hour,
		compactThresholdBytes: 1 << 30,
		pruneEveryWrites:      10_000,
		now:                   func() time.Time { return now },
	}
	seed, err := openBoltStore(path, time.Second, seedPolicy)
	if err != nil {
		t.Fatal(err)
	}
	base := record(RoleAgent, state.LayerHardware, 1, true).Event
	base.EventID = "degrade-seed-1"
	base.Detail = strings.Repeat("d", 256)
	base.ObservedAt = now
	if _, err := seed.Activate(base, now); err != nil {
		t.Fatal(err)
	}
	for seq := uint64(2); seq <= 25; seq++ {
		ev := base
		ev.EventID = fmt.Sprintf("degrade-seed-%d", seq)
		ev.Sequence = seq
		ev.ObservedAt = now.Add(time.Duration(seq) * time.Second)
		if _, err := seed.Accept(ev, ev.ObservedAt); err != nil {
			t.Fatal(err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	// Place a non-empty directory at path+".compact" so os.Remove(compactPath) deterministically fails
	// on every OS (even as root), simulating ENOSPC / unwritable compaction target.
	compactBlocker := path + ".compact"
	if err := os.MkdirAll(filepath.Join(compactBlocker, "blocker"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(compactBlocker) })

	// 1. Startup openBoltStore MUST degrade gracefully instead of blocking Core startup.
	lowThresholdPolicy := retentionPolicy{
		maxRecordsPerLine:     20,
		maxTotalRecords:       20,
		maxRecordAge:          30 * 24 * time.Hour,
		compactThresholdBytes: 1024,
		pruneEveryWrites:      16,
		now:                   func() time.Time { return now },
	}
	store, err := openBoltStore(path, time.Second, lowThresholdPolicy)
	if err != nil {
		t.Fatalf("openBoltStore failed startup when optional compaction could not create .compact: %v", err)
	}
	defer store.Close()

	// Explicit CompactIfNeeded still reports the error while leaving store usable.
	if err := store.CompactIfNeeded(now); err == nil {
		t.Fatal("expected explicit CompactIfNeeded to report blocker error")
	}
	if !store.isUsable() {
		t.Fatal("store became unusable after failed compaction")
	}

	// 2. Runtime Accept and AcceptSnapshot MUST NOT return post-commit errors when compaction fails,
	// and in-tx rolling pruning MUST still bound record count.
	for seq := uint64(26); seq <= 90; seq++ {
		ev := base
		ev.EventID = fmt.Sprintf("degrade-live-%d", seq)
		ev.Sequence = seq
		ev.ObservedAt = now.Add(time.Duration(seq) * time.Second)
		if _, err := store.Accept(ev, ev.ObservedAt); err != nil {
			t.Fatalf("Accept seq=%d returned post-commit compaction error: %v", seq, err)
		}
	}
	layers := []state.Layer{state.LayerVoWiFiRuntime, state.LayerTunnel, state.LayerIMS}
	var snapEvents []Event
	for _, layer := range layers {
		ev := snapshotEvent(layer, "ready", 1, now.Add(2*time.Minute))
		ev.EventID = fmt.Sprintf("degrade-snap-%s", layer)
		snapEvents = append(snapEvents, ev)
	}
	cp := snapshotCheckpoint("generation-1", layers, 1, now.Add(2*time.Minute), now.Add(2*time.Minute))
	if _, _, err := store.AcceptSnapshot(snapEvents, cp); err != nil {
		t.Fatalf("AcceptSnapshot returned post-commit compaction error: %v", err)
	}
	count, err := store.Count()
	if err != nil {
		t.Fatal(err)
	}
	if count > uint64(lowThresholdPolicy.maxTotalRecords+lowThresholdPolicy.pruneEveryWrites) {
		t.Fatalf("in-tx retention stopped working while compaction failed: count=%d", count)
	}

	// 3. Once the blocker is cleared, CompactIfNeeded succeeds cleanly.
	if err := os.RemoveAll(compactBlocker); err != nil {
		t.Fatal(err)
	}
	if err := store.CompactIfNeeded(now.Add(3 * time.Minute)); err != nil {
		t.Fatalf("CompactIfNeeded failed after clearing blocker: %v", err)
	}
	if store.compactionCount.Load() != 1 {
		t.Fatalf("compactionCount = %d, want 1", store.compactionCount.Load())
	}
}
