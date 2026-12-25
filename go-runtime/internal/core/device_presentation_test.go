package core

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

// Note on updated test fixture (Owner Decisions 1 & 2):
// Ordinary USB readers (Kind == "reader") are host-attached ephemeral slots and
// no longer persist offline reader shells in device-presentation-v1. Canonical
// hardware modems (Kind == "modem", keyed globally by EquipmentID) own durable
// offline device persistence, hide/confirm-remove, and zero-idle-write reads.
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
	equipID := "862547055201716"
	modemID := deviceID("modem", "", equipID)
	live := DeviceSnapshot{At: now, Devices: []DeviceProjection{{
		ID: modemID, Kind: "modem", Mode: "adapted", AgentID: "agent-a", ProcessGeneration: "process-a", Condition: "ready",
		Modem: &agentlink.ModemFact{
			AttachmentID: "att-a", EquipmentID: equipID, Model: "EC20", Condition: "ready",
			SIM: agentlink.ModemSIMFact{State: "ready", ICCID: "8985200000000000001"},
		},
		Endpoints: []EndpointProjection{{ID: "endpoint-a", CardIDs: []string{"8985200000000000001"}, OperationCandidate: true}},
	}}}
	first, err := store.project(live)
	if err != nil || len(first.Devices) != 1 {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	version := first.Devices[0].ObservationVersion
	if len(version) != 64 || first.Devices[0].ObservedOnly || first.Devices[0].PresenceState != PresenceActive {
		t.Fatalf("missing live observation identity: %+v", first.Devices[0])
	}
	if err := store.hide(modemID, version); !errors.Is(err, ErrDevicePresentationChanged) {
		t.Fatalf("live hide=%v", err)
	}
	empty := DeviceSnapshot{At: now.Add(time.Second), Devices: []DeviceProjection{}}
	offline, err := store.project(empty)
	if err != nil || len(offline.Devices) != 1 {
		t.Fatalf("offline=%+v err=%v", offline, err)
	}
	device := offline.Devices[0]
	if !device.ObservedOnly || device.Condition != "offline" || device.PresenceState != PresenceOffline ||
		device.ProcessGeneration != "" || device.Endpoints[0].OperationCandidate || device.Modem.SIM.ICCID != live.Devices[0].Modem.SIM.ICCID {
		t.Fatalf("unsafe offline view: %+v", device)
	}
	if err := store.hide(modemID, "wrong"); !errors.Is(err, ErrDevicePresentationChanged) {
		t.Fatalf("stale hide=%v", err)
	}
	if err := store.hide(modemID, version); err != nil {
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
	if err != nil || len(restored.Devices) != 1 || restored.Devices[0].ObservedOnly || !restored.Devices[0].Endpoints[0].OperationCandidate || restored.Devices[0].Modem.SIM.ICCID != live.Devices[0].Modem.SIM.ICCID {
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
	equipID := "862547055201716"
	modemID := deviceID("modem", "", equipID)
	live := DeviceSnapshot{At: now, Devices: []DeviceProjection{
		{
			ID: modemID, Kind: "modem", Mode: "adapted", AgentID: "agent-a", ProcessGeneration: "process-a", Condition: "ready",
			Modem: &agentlink.ModemFact{
				AttachmentID: "att-a", EquipmentID: equipID, Model: "EC20", Condition: "ready",
				SIM: agentlink.ModemSIMFact{State: "ready", ICCID: "8985200000000000002"},
			},
			Endpoints: []EndpointProjection{{
				ID: "endpoint-m", CardIDs: []string{"8985200000000000002"}, OperationCandidate: true,
				Line: &DeviceLineProjection{
					ID: "line-m", Enabled: true,
					Operations: map[string]OperationAvailability{"sms": {Ready: true}},
				},
			}},
		},
		{
			ID: "reader-a", Kind: "reader", Mode: "remote_card", AgentID: "agent-a", ProcessGeneration: "process-a", Condition: "ready",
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
		},
	}}
	if _, err := store.project(live); err != nil {
		t.Fatal(err)
	}

	writesBefore := store.db.Stats().TxStats.Write
	for i := 0; i < 5; i++ {
		got, err := store.project(live)
		if err != nil || len(got.Devices) != 2 {
			t.Fatalf("steady read %d: got=%+v err=%v", i, got, err)
		}
		for idx := range got.Devices {
			got.Devices[idx].Endpoints[0].OperationCandidate = false
			got.Devices[idx].Endpoints[0].CardIDs[0] = "mutated"
			got.Devices[idx].Endpoints[0].Line.Operations["sms"] = OperationAvailability{Ready: false}
			if got.Devices[idx].Reader != nil && got.Devices[idx].Reader.EUICC != nil {
				got.Devices[idx].Reader.EUICC.Profiles[0].ICCID = "mutated"
			}
		}
	}
	writesAfter := store.db.Stats().TxStats.Write
	if writesAfter != writesBefore {
		t.Fatalf("steady-state reads performed %d bbolt Write txns, want 0", writesAfter-writesBefore)
	}

	// Verify caller mutations did not corrupt internal cache.
	check, err := store.project(live)
	if err != nil || len(check.Devices) != 2 {
		t.Fatalf("check=%+v err=%v", check, err)
	}
	for _, dev := range check.Devices {
		if !dev.Endpoints[0].OperationCandidate || dev.Endpoints[0].CardIDs[0] == "mutated" || !dev.Endpoints[0].Line.Operations["sms"].Ready {
			t.Fatalf("returned slice mutation leaked into cache: %+v", dev)
		}
	}

	// Transition offline: ephemeral reader disappears cleanly; canonical modem stays offline and hides with 0 idle writes.
	empty := DeviceSnapshot{At: now.Add(time.Second), Devices: []DeviceProjection{}}
	offline, err := store.project(empty)
	if err != nil || len(offline.Devices) != 1 || offline.Devices[0].ID != modemID {
		t.Fatalf("offline=%+v err=%v", offline, err)
	}
	if err := store.hide(modemID, offline.Devices[0].ObservationVersion); err != nil {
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
	if err != nil || len(reappeared.Devices) != 2 {
		t.Fatalf("reappeared=%+v err=%v", reappeared, err)
	}
}
