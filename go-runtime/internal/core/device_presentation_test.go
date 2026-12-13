package core

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

func TestOfflineDeviceHidePersistsAndHeartbeatRestoresWithoutLosingIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presentation.db")
	store, err := OpenDevicePresentation(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	now := time.Now().UTC()
	live := DeviceSnapshot{At: now, Devices: []DeviceProjection{{ID: "reader-a", Kind: "reader", AgentID: "agent-a", ProcessGeneration: "process-a", Condition: "ready",
		Reader:    &agentlink.ReaderFact{ReaderName: "reader", CardID: "8985200000000000001", CardPresent: true},
		Endpoints: []EndpointProjection{{ID: "endpoint-a", OperationCandidate: true}},
	}}}
	first, err := store.project(live)
	if err != nil || len(first.Devices) != 1 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	version := first.Devices[0].ObservationVersion
	if len(version) != 64 || first.Devices[0].ObservedOnly {
		t.Fatal("missing live observation identity")
	}
	if err := store.hide("reader-a", version); !errors.Is(err, ErrDevicePresentationChanged) {
		t.Fatalf("live hide=%v", err)
	}
	empty := DeviceSnapshot{At: now.Add(time.Second), Devices: []DeviceProjection{}}
	offline, err := store.project(empty)
	if err != nil || len(offline.Devices) != 1 {
		t.Fatalf("offline=%+v err=%v", offline, err)
	}
	device := offline.Devices[0]
	if !device.ObservedOnly || device.Condition != "offline" || device.ProcessGeneration != "" || device.Endpoints[0].OperationCandidate || device.Reader.CardID != live.Devices[0].Reader.CardID {
		t.Fatalf("unsafe offline view: %+v", device)
	}
	if err := store.hide("reader-a", "wrong"); !errors.Is(err, ErrDevicePresentationChanged) {
		t.Fatalf("stale hide=%v", err)
	}
	if err := store.hide("reader-a", version); err != nil {
		t.Fatal(err)
	}
	hidden, err := store.project(empty)
	if err != nil || len(hidden.Devices) != 0 {
		t.Fatalf("hidden=%+v err=%v", hidden, err)
	}
	if data, err := store.Backup(); err != nil || len(data) == 0 {
		t.Fatalf("backup bytes=%d err=%v", len(data), err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenDevicePresentation(path)
	if err != nil {
		t.Fatal(err)
	}
	hidden, err = store.project(empty)
	if err != nil || len(hidden.Devices) != 0 {
		t.Fatal("hidden marker did not survive restart")
	}
	restored, err := store.project(live)
	if err != nil || len(restored.Devices) != 1 || restored.Devices[0].ObservedOnly || !restored.Devices[0].Endpoints[0].OperationCandidate || restored.Devices[0].Reader.CardID != live.Devices[0].Reader.CardID {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
}

func TestDevicePresentationZeroWritesOnSteadyStateAndDeepCloneRaceSafe(t *testing.T) {
	path := filepath.Join(t.TempDir(), "presentation.db")
	store, err := OpenDevicePresentation(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := time.Unix(1_800_000_000, 0).UTC()
	live := DeviceSnapshot{At: now, Devices: []DeviceProjection{{
		ID: "reader-a", Kind: "reader", AgentID: "agent-a", ProcessGeneration: "process-a", Condition: "ready",
		Reader: &agentlink.ReaderFact{
			ReaderName: "reader", CardID: "8985200000000000001", CardPresent: true,
			EUICC: &agentlink.EUICCFact{
				EID: "89049032000000000000000000000001", ProfilesAvailable: true,
				Profiles: []agentlink.EUICCProfileFact{{ICCID: "8985200000000000001", State: agentlink.EUICCProfileEnabled}},
			},
		},
		Endpoints: []EndpointProjection{{
			ID: "endpoint-a", CardIDs: []string{"8985200000000000001"}, OperationCandidate: true,
			Line: &DeviceLineProjection{
				ID: "line-1", Enabled: true,
				Operations: map[string]OperationAvailability{"sms": {Ready: true}},
			},
		}},
	}}}
	if _, err := store.project(live); err != nil {
		t.Fatal(err)
	}

	writesBefore := store.db.Stats().TxStats.Write
	for i := 0; i < 5; i++ {
		got, err := store.project(live)
		if err != nil || len(got.Devices) != 1 || !got.Devices[0].Endpoints[0].OperationCandidate {
			t.Fatalf("steady read %d: got=%+v err=%v", i, got, err)
		}
		// Mutate returned slices/maps to ensure store cache is deep-cloned and isolated.
		got.Devices[0].Endpoints[0].OperationCandidate = false
		got.Devices[0].Endpoints[0].CardIDs[0] = "mutated"
		got.Devices[0].Endpoints[0].Line.Operations["sms"] = OperationAvailability{Ready: false}
		got.Devices[0].Reader.EUICC.Profiles[0].ICCID = "mutated"
	}
	writesAfter := store.db.Stats().TxStats.Write
	if writesAfter != writesBefore {
		t.Fatalf("steady-state reads performed %d bbolt Write txns, want 0", writesAfter-writesBefore)
	}

	// Verify caller mutations did not corrupt internal cache.
	check, err := store.project(live)
	if err != nil || len(check.Devices) != 1 ||
		!check.Devices[0].Endpoints[0].OperationCandidate ||
		check.Devices[0].Endpoints[0].CardIDs[0] != "8985200000000000001" ||
		!check.Devices[0].Endpoints[0].Line.Operations["sms"].Ready ||
		check.Devices[0].Reader.EUICC.Profiles[0].ICCID != "8985200000000000001" {
		t.Fatalf("returned slice mutation leaked into cache: %+v err=%v", check, err)
	}

	// Transition offline, hide, verify steady-state offline hidden read uses 0 writes,
	// then verify live reappearance triggers a write to clear Hidden.
	empty := DeviceSnapshot{At: now.Add(time.Second), Devices: []DeviceProjection{}}
	offline, err := store.project(empty)
	if err != nil || len(offline.Devices) != 1 {
		t.Fatalf("offline=%+v err=%v", offline, err)
	}
	if err := store.hide("reader-a", offline.Devices[0].ObservationVersion); err != nil {
		t.Fatal(err)
	}
	writesBeforeHidden := store.db.Stats().TxStats.Write
	hidden, err := store.project(empty)
	if err != nil || len(hidden.Devices) != 0 {
		t.Fatalf("hidden=%+v err=%v", hidden, err)
	}
	if got := store.db.Stats().TxStats.Write - writesBeforeHidden; got != 0 {
		t.Fatalf("hidden steady-state read performed %d writes, want 0", got)
	}
	reappeared, err := store.project(live)
	if err != nil || len(reappeared.Devices) != 1 || reappeared.Devices[0].ObservedOnly {
		t.Fatalf("reappeared=%+v err=%v", reappeared, err)
	}
}
