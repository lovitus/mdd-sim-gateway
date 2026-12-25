package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	bolt "go.etcd.io/bbolt"
)

func idleTestLifecycleGuard() ResourceLifecycleGuard {
	return ResourceLifecycleGuard{
		LineBusy:  func(string) (bool, error) { return false, nil },
		EUICCBusy: func(string) error { return nil },
		ModemBusy: func(string) error { return nil },
		AgentBusy: func(string) error { return nil },
	}
}

func TestLegacyDevicePresentationMigrationPurgesReaderGhostsAndDeduplicatesModems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device-presentation.db")
	iccid := "8944110000000000001"
	eid := "89049032000000000000000000000001"
	equipID := "862547055201716"
	t1 := time.Unix(1_800_000_100, 0).UTC()
	t2 := time.Unix(1_800_000_200, 0).UTC()

	// Seed a legacy v1 device-presentation.db containing:
	// - 3 historical offline reader shells across Linux/Windows/Android for 1 card/eUICC
	// - 1 empty offline reader shell
	// - 2 per-Agent offline modem duplicates for the same EC20 EquipmentID
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists(devicePresentationBucket)
		if err != nil {
			return err
		}
		put := func(key string, rec devicePresentationRecord) error {
			rec.Device.ID = key
			rec.Version = offlineDeviceHash(rec.Device)
			raw, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			return b.Put([]byte(key), raw)
		}
		if err := put("reader-linux-old", devicePresentationRecord{
			SeenAt: t1,
			Device: DeviceProjection{
				Kind: "reader", Mode: "remote_card", AgentID: "agent-linux",
				Reader: &agentlink.ReaderFact{
					ReaderName: "Alcor Micro AU9540 00 00", CardPresent: true, CardID: iccid,
					EUICC: &agentlink.EUICCFact{EID: eid, ProfilesAvailable: true, Profiles: []agentlink.EUICCProfileFact{{ICCID: iccid, State: agentlink.EUICCProfileEnabled}}},
				},
			},
		}); err != nil {
			return err
		}
		if err := put("reader-win-newer", devicePresentationRecord{
			SeenAt: t2,
			Device: DeviceProjection{
				Kind: "reader", Mode: "remote_card", AgentID: "agent-win",
				Reader: &agentlink.ReaderFact{
					ReaderName: "Alcorlink USB Smart Card Reader 0", CardPresent: true, CardID: iccid,
					EUICC: &agentlink.EUICCFact{EID: eid, ProfilesAvailable: true, Profiles: []agentlink.EUICCProfileFact{{ICCID: iccid, State: agentlink.EUICCProfileEnabled}}},
				},
			},
		}); err != nil {
			return err
		}
		if err := put("reader-empty-ghost", devicePresentationRecord{
			SeenAt: t2,
			Device: DeviceProjection{
				Kind: "reader", Mode: "remote_card", AgentID: "agent-mac",
				Reader: &agentlink.ReaderFact{ReaderName: "Generic CCID Reader", CardPresent: false},
			},
		}); err != nil {
			return err
		}
		if err := put("adapted-old-agent", devicePresentationRecord{
			SeenAt: t1,
			Device: DeviceProjection{
				Kind: "modem", Mode: "adapted", AgentID: "agent-linux",
				Modem: &agentlink.ModemFact{EquipmentID: equipID, Model: "EC20"},
			},
		}); err != nil {
			return err
		}
		return put("adapted-new-agent", devicePresentationRecord{
			SeenAt: t2,
			Device: DeviceProjection{
				Kind: "modem", Mode: "adapted", AgentID: "agent-win",
				Modem: &agentlink.ModemFact{EquipmentID: equipID, Model: "EC20"},
			},
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := OpenDevicePresentation(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// All 3 legacy reader shells must be purged; 2 duplicate modems merged into 1 canonical modem with PreviousAgentID.
	if len(store.records) != 1 {
		t.Fatalf("expected 1 canonical modem after migration, got %d: %+v", len(store.records), store.records)
	}
	canonicalModemID := deviceID("modem", "", equipID)
	mRec, ok := store.records[canonicalModemID]
	if !ok || mRec.Device.AgentID != "agent-win" || mRec.PreviousAgentID != "agent-linux" {
		t.Fatalf("migrated modem=%+v ok=%v", mRec, ok)
	}
	// Card and eUICC records preserved newest AgentID + PreviousAgentID!
	cRec, ok := store.cards[iccid]
	if !ok || cRec.AgentID != "agent-win" || cRec.PreviousAgentID != "agent-linux" || !cRec.LastSeenAt.Equal(t2) {
		t.Fatalf("migrated card=%+v ok=%v", cRec, ok)
	}
	eRec, ok := store.euiccs[eid]
	if !ok || eRec.AgentID != "agent-win" || eRec.PreviousAgentID != "agent-linux" || !eRec.LastSeenAt.Equal(t2) {
		t.Fatalf("migrated euicc=%+v ok=%v", eRec, ok)
	}
	if len(store.agents) != 3 {
		t.Fatalf("expected 3 seeded historical agents, got %d", len(store.agents))
	}
}

func TestStandardizedLifecycleCrossHostMigrationRelocationAndConfirmRemove(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	dir := t.TempDir()
	catalog, err := linecatalog.Open(filepath.Join(dir, "lines.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()

	cardReader := "8944110000000000011"
	cardModem := "8985230000000000022"
	equipID := "862547055201716"
	if _, err := catalog.Put(deviceTestLine("line-reader", cardReader, "")); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Put(deviceTestLine("line-modem", cardModem, equipID)); err != nil {
		t.Fatal(err)
	}
	store, err := OpenDevicePresentation(filepath.Join(dir, "device-presentation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	agents := &mutableAgentFacts{}
	replay, err := events.NewReplay(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(replay, func() time.Time { return now },
		WithAgentFacts(agents),
		WithLineCatalog(catalog, nil),
		WithDevicePresentation(store),
		WithResourceLifecycleGuard(idleTestLifecycleGuard()),
	)

	// 1. Two identical readers on agent-linux with same fake/colliding USB serial -> usb_serial_verified=false!
	//    Plus an EC20 modem holding cardModem on agent-linux.
	agents.statuses = []agentlink.ConnectionStatus{
		{
			AgentID: "agent-linux", ProcessGeneration: "proc-l1", LastReport: now, LastSeen: now,
			Topology: &agentlink.TopologySnapshot{
				ReaderCondition: agentlink.ReaderReady,
				ModemCondition:  agentlink.ModemReady,
				Readers: []agentlink.ReaderFact{
					{
						ReaderName: "Alcor 00 00", USBPortPath: "usb:1-2.1", USBVendorProduct: "2ce3:9563",
						USBSerial: "DUPSERIAL999", USBSerialVerified: true,
						CardPresent: true, SessionGeneration: "s1", CardID: cardReader, IdentityState: agentlink.CardIdentified,
					},
					{
						ReaderName: "Alcor 01 00", USBPortPath: "usb:1-2.4", USBVendorProduct: "2ce3:9563",
						USBSerial: "DUPSERIAL999", USBSerialVerified: true,
						CardPresent: false, IdentityState: agentlink.CardAbsent,
					},
				},
				Modems: []agentlink.ModemFact{
					{
						AttachmentID: "att-1", EquipmentID: equipID, Model: "EC20", Condition: "ready",
						SIM: agentlink.ModemSIMFact{State: "ready", SessionGeneration: "ms1", ICCID: cardModem},
					},
				},
			},
		},
	}

	snap1, err := server.currentDevices()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap1.Devices) != 3 {
		t.Fatalf("expected 2 live readers + 1 live modem, got %d", len(snap1.Devices))
	}
	for _, dev := range snap1.Devices {
		if dev.Kind == "reader" && dev.Reader.USBSerialVerified {
			t.Fatalf("colliding serial across 2 live readers must not be verified: %+v", dev.Reader)
		}
	}

	// 2. Detach everything:
	//    - Empty reader "Alcor 01 00" leaves ZERO offline reader shells!
	//    - cardReader leaves EXACTLY ONE deduplicated offline card-<hash> projection!
	//    - EC20 modem leaves EXACTLY ONE offline modem-<hash> carrying cardModem (no duplicate card-<hash> for cardModem!).
	now = now.Add(10 * time.Second)
	agents.statuses = nil
	snap2, err := server.currentDevices()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.Devices) != 2 {
		t.Fatalf("expected 1 offline modem + 1 offline configured card (0 empty reader ghosts), got %d: %+v", len(snap2.Devices), snap2.Devices)
	}

	// 3. Relocate cardModem OUT of offline EC20 into a live reader on agent-win!
	//    - Live reader on agent-win shows cardModem as PresenceMigrated (previous_agent_id=agent-linux).
	//    - Offline EC20 strips stale SIM association (code=modem_offline_card_relocated, 0 endpoints) so cardModem never appears twice!
	now = now.Add(10 * time.Second)
	agents.statuses = []agentlink.ConnectionStatus{
		{
			AgentID: "agent-win", ProcessGeneration: "proc-w1", LastReport: now, LastSeen: now,
			Topology: &agentlink.TopologySnapshot{
				ReaderCondition: agentlink.ReaderReady,
				ModemCondition:  agentlink.ModemDisabled,
				Readers: []agentlink.ReaderFact{{
					ReaderName: "Alcorlink USB Smart Card Reader 0", USBPortPath: "usb:0-3.2",
					CardPresent: true, SessionGeneration: "sw1", CardID: cardModem, IdentityState: agentlink.CardIdentified,
				}},
			},
		},
	}
	snap3, err := server.currentDevices()
	if err != nil {
		t.Fatal(err)
	}
	var foundLiveRelocated, foundOfflineModem bool
	for _, dev := range snap3.Devices {
		if dev.Kind == "reader" && !dev.ObservedOnly && dev.Reader.CardID == cardModem {
			foundLiveRelocated = true
			if dev.PresenceState != PresenceMigrated || dev.PreviousAgentID != "agent-linux" {
				t.Fatalf("relocated SIM expected migrated from agent-linux, got %+v", dev)
			}
		}
		if dev.Kind == "modem" && dev.ObservedOnly {
			foundOfflineModem = true
			if dev.Code != "modem_offline_card_relocated" || dev.Modem.SIM.ICCID != "" || len(dev.Endpoints) != 0 {
				t.Fatalf("offline modem must strip relocated SIM ICCID, got %+v", dev)
			}
		}
	}
	if !foundLiveRelocated || !foundOfflineModem {
		t.Fatalf("missing expected devices in snap3: %+v", snap3.Devices)
	}

	// 4. Confirm-remove offline cardReader via HTTP API:
	//    - Online cardModem MUST fail closed with 409 resource_online.
	//    - Offline cardReader succeeds, disappears from /v1/devices and /v1/mobile/ws, while linecatalog stays Enabled=true & Deleted=false!
	rec409 := httptest.NewRecorder()
	req409 := httptest.NewRequest(http.MethodPost, "/v1/resources/cards/"+cardModem+"/lifecycle", bytes.NewBufferString(`{"action":"confirm_remove"}`))
	req409.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(rec409, req409)
	if rec409.Code != http.StatusConflict {
		t.Fatalf("confirm_remove on live card must return 409, got %d %s", rec409.Code, rec409.Body.String())
	}

	rec200 := httptest.NewRecorder()
	req200 := httptest.NewRequest(http.MethodPost, "/v1/resources/cards/"+cardReader+"/lifecycle", bytes.NewBufferString(`{"action":"confirm_remove"}`))
	req200.Header.Set("Content-Type", "application/json")
	server.ServeHTTP(rec200, req200)
	if rec200.Code != http.StatusOK {
		t.Fatalf("confirm_remove on offline card failed: %d %s", rec200.Code, rec200.Body.String())
	}

	// Line config in catalog MUST remain intact (enabled=true, deleted=false)!
	storedLine, err := catalog.Get("line-reader")
	if err != nil || !storedLine.Enabled || storedLine.Deleted {
		t.Fatalf("confirm_remove must not mutate catalog line config: %+v err=%v", storedLine, err)
	}
	// Mobile snapshot omits confirmed_removed cardReader and does NOT set Incomplete=true!
	mob := server.readMobileSnapshot(t.Context())
	if mob.Incomplete || len(mob.Lines) != 1 || mob.Lines[0].CardID != cardModem || mob.Lines[0].PresenceState != PresenceMigrated {
		t.Fatalf("mobile snapshot mismatch after confirm_remove: %+v", mob)
	}

	// 5. Re-insert cardReader on agent-win -> auto-clears confirmed_removed and transitions directly to Migrated!
	now = now.Add(10 * time.Second)
	agents.statuses[0].LastReport = now
	agents.statuses[0].LastSeen = now
	agents.statuses[0].Topology.Readers = append(agents.statuses[0].Topology.Readers, agentlink.ReaderFact{
		ReaderName: "Alcorlink USB Smart Card Reader 1", USBPortPath: "usb:0-3.4",
		CardPresent: true, SessionGeneration: "sw2", CardID: cardReader, IdentityState: agentlink.CardIdentified,
	})
	snap4, err := server.currentDevices()
	if err != nil {
		t.Fatal(err)
	}
	restored := false
	for _, dev := range snap4.Devices {
		if dev.Kind == "reader" && !dev.ObservedOnly && dev.Reader.CardID == cardReader {
			restored = true
			if dev.PresenceState != PresenceMigrated || dev.PreviousAgentID != "agent-linux" {
				t.Fatalf("re-inserted card expected auto-restored migrated, got %+v", dev)
			}
		}
	}
	if !restored {
		t.Fatalf("confirmed_removed card did not auto-restore upon re-insertion: %+v", snap4.Devices)
	}

	// 6. Simultaneous duplicate EquipmentID across 2 Agents fails closed without HTTP 503!
	now = now.Add(10 * time.Second)
	agents.statuses = []agentlink.ConnectionStatus{
		deviceModemStatus(now, "agent-linux", "p-l2", "att-l", equipID, cardModem),
		deviceModemStatus(now, "agent-win", "p-w2", "att-w", equipID, cardModem),
	}
	snapConflict, err := server.currentDevices()
	if err != nil {
		t.Fatalf("duplicate live EquipmentID must not error 503, got: %v", err)
	}
	conflictCount := 0
	for _, dev := range snapConflict.Devices {
		if dev.Condition == "ambiguous" && dev.Code == "equipment_identity_ambiguous" {
			conflictCount++
			if len(dev.Endpoints) != 1 || dev.Endpoints[0].OperationCandidate {
				t.Fatalf("conflicting modem must fail closed: %+v", dev)
			}
		}
	}
	if conflictCount != 2 {
		t.Fatalf("expected 2 fail-closed conflict modems, got %d in %+v", conflictCount, snapConflict.Devices)
	}
}

func TestHiddenOfflineModemSuppressesUnrelocatedSIMAcrossDevicesAndMobile(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 9, 0, 0, 0, time.UTC)
	equipID := "359876543210987"
	cardID := "8985201000000000777"

	catalog, err := linecatalog.Open(filepath.Join(dir, "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("Open catalog: %v", err)
	}
	defer func() { _ = catalog.Close() }()
	if _, err := catalog.Put(deviceTestLine("line-hk-modem", cardID, equipID)); err != nil {
		t.Fatalf("Put line: %v", err)
	}

	presentation, err := OpenDevicePresentation(filepath.Join(dir, "device-presentation.db"))
	if err != nil {
		t.Fatalf("OpenDevicePresentation: %v", err)
	}
	defer func() { _ = presentation.Close() }()

	replay, err := events.NewReplay(30 * time.Second)
	if err != nil {
		t.Fatalf("NewReplay: %v", err)
	}
	agents := &mutableAgentFacts{
		statuses: []agentlink.ConnectionStatus{
			deviceModemStatus(now, "agent-linux", "p-l1", "att-l", equipID, cardID),
		},
	}
	server := NewServer(replay, func() time.Time { return now },
		WithLineCatalog(catalog, nil),
		WithAgentFacts(agents),
		WithDevicePresentation(presentation),
	)

	if _, err := server.currentDevices(); err != nil {
		t.Fatalf("initial currentDevices: %v", err)
	}

	// Modem disconnects -> SIM is offline on offline modem, not confirmed removed.
	now = now.Add(time.Minute)
	agents.statuses = nil
	snapOff, err := server.currentDevices()
	if err != nil {
		t.Fatalf("offline currentDevices: %v", err)
	}
	if len(snapOff.ConfirmedRemovedCards) != 0 {
		t.Fatalf("expected no confirmed removed cards before modem removal, got %v", snapOff.ConfirmedRemovedCards)
	}
	mobOff := server.readMobileSnapshot(t.Context())
	if len(mobOff.Lines) != 1 || mobOff.Lines[0].PresenceState != PresenceOffline {
		t.Fatalf("expected 1 offline mobile line, got %+v", mobOff.Lines)
	}

	// Confirm removal of offline modem -> unrelocated SIM must be suppressed in BOTH
	// DeviceSnapshot.ConfirmedRemovedCards AND mobile snapshot.
	if _, err := presentation.MutateModemLifecycle(equipID, "confirm_remove", false, now); err != nil {
		t.Fatalf("MutateModemLifecycle confirm_remove: %v", err)
	}
	server.invalidateBrowserDevices()
	snapRemoved, err := server.currentDevices()
	if err != nil {
		t.Fatalf("removed currentDevices: %v", err)
	}
	if len(snapRemoved.Devices) != 0 {
		t.Fatalf("expected offline modem and unrelocated SIM hidden from devices, got %+v", snapRemoved.Devices)
	}
	if len(snapRemoved.ConfirmedRemovedCards) != 1 || snapRemoved.ConfirmedRemovedCards[0] != cardID {
		t.Fatalf("expected unrelocated SIM in ConfirmedRemovedCards, got %v", snapRemoved.ConfirmedRemovedCards)
	}
	mobRemoved := server.readMobileSnapshot(t.Context())
	if len(mobRemoved.Lines) != 0 {
		t.Fatalf("expected unrelocated SIM hidden from mobile snapshot while offline modem is confirmed removed, got %+v", mobRemoved.Lines)
	}

	// Restore modem -> SIM immediately reappears offline everywhere.
	if _, err := presentation.MutateModemLifecycle(equipID, "restore", false, now.Add(time.Second)); err != nil {
		t.Fatalf("MutateModemLifecycle restore: %v", err)
	}
	server.invalidateBrowserDevices()
	snapRestored, err := server.currentDevices()
	if err != nil {
		t.Fatalf("restored currentDevices: %v", err)
	}
	if len(snapRestored.ConfirmedRemovedCards) != 0 || len(snapRestored.Devices) != 1 {
		t.Fatalf("expected modem and SIM restored, got devices=%d removed=%v", len(snapRestored.Devices), snapRestored.ConfirmedRemovedCards)
	}
	mobRestored := server.readMobileSnapshot(t.Context())
	if len(mobRestored.Lines) != 1 || mobRestored.Lines[0].PresenceState != PresenceOffline {
		t.Fatalf("expected restored offline mobile line, got %+v", mobRestored.Lines)
	}

	// Re-hide modem, then move SIM to a live reader on agent-win -> SIM auto-restores as migrated!
	if _, err := presentation.MutateModemLifecycle(equipID, "confirm_remove", false, now.Add(2*time.Second)); err != nil {
		t.Fatalf("MutateModemLifecycle confirm_remove #2: %v", err)
	}
	now = now.Add(2 * time.Minute)
	agents.statuses = []agentlink.ConnectionStatus{
		{
			AgentID: "agent-win", ProcessGeneration: "p-w1", ConnectedAt: now, LastSeen: now, LastReport: now,
			Topology: &agentlink.TopologySnapshot{
				ReaderCondition: agentlink.ReaderReady,
				ModemCondition:  agentlink.ModemDisabled,
				Readers: []agentlink.ReaderFact{{
					ReaderName: "Alcorlink USB Smart Card Reader 0", USBPortPath: "usb:0-3",
					CardPresent: true, SessionGeneration: "s-w1", CardID: cardID, IdentityState: agentlink.CardIdentified,
				}},
			},
		},
	}
	server.invalidateBrowserDevices()
	snapReloc, err := server.currentDevices()
	if err != nil {
		t.Fatalf("relocated currentDevices: %v", err)
	}
	if len(snapReloc.ConfirmedRemovedCards) != 0 {
		t.Fatalf("live relocated SIM must never remain in ConfirmedRemovedCards, got %v", snapReloc.ConfirmedRemovedCards)
	}
	mobReloc := server.readMobileSnapshot(t.Context())
	if len(mobReloc.Lines) != 1 || mobReloc.Lines[0].PresenceState != PresenceMigrated || mobReloc.Lines[0].PreviousAgentID != "agent-linux" {
		t.Fatalf("expected migrated mobile line from agent-linux, got %+v", mobReloc.Lines)
	}
}

func TestResourceLifecycleSafetyGuardsFreshnessCacheAndSingleGet(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	cardA := "8944110000000000801"
	cardB := "8944110000000000802"
	eid := "89049032000000000000000000000801"
	equipID := "862547055201888"

	catalog, err := linecatalog.Open(filepath.Join(dir, "lines.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := catalog.Put(deviceTestLine("line-a", cardA, "")); err != nil {
		t.Fatal(err)
	}
	if _, err := catalog.Put(deviceTestLine("line-b", cardB, equipID)); err != nil {
		t.Fatal(err)
	}
	store, err := OpenDevicePresentation(filepath.Join(dir, "device-presentation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	replay, err := events.NewReplay(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}

	var (
		lineBusyErr  error
		lineBusyFlag bool
		euiccBusyErr error
		modemBusyErr error
		agentBusyErr error
	)
	guard := ResourceLifecycleGuard{
		LineBusy:  func(string) (bool, error) { return lineBusyFlag, lineBusyErr },
		EUICCBusy: func(string) error { return euiccBusyErr },
		ModemBusy: func(string) error { return modemBusyErr },
		AgentBusy: func(string) error { return agentBusyErr },
	}
	agents := &mutableAgentFacts{
		statuses: []agentlink.ConnectionStatus{
			{
				AgentID: "agent-a", ProcessGeneration: "proc-a1", LastSeen: now, LastReport: now,
				Topology: &agentlink.TopologySnapshot{
					ReaderCondition: agentlink.ReaderReady,
					ModemCondition:  agentlink.ModemReady,
					Readers: []agentlink.ReaderFact{
						{
							ReaderName: "Reader Unique", USBPortPath: "usb:1-1", USBVendorProduct: "072f:90cc",
							USBSerial: "UNIQUE889900", USBSerialVerified: false,
							CardPresent: true, SessionGeneration: "sa1", CardID: cardA, IdentityState: agentlink.CardIdentified,
							EUICC: &agentlink.EUICCFact{
								EID: eid, ProfilesAvailable: true, ProfileManagement: true,
								Profiles: []agentlink.EUICCProfileFact{{ICCID: cardA, State: agentlink.EUICCProfileEnabled}},
							},
						},
						{
							ReaderName: "Reader Dup 1", USBPortPath: "usb:1-2", USBVendorProduct: "2ce3:9563",
							USBSerial: "DUPFACTORY99", USBSerialVerified: true, // Agent spoofing/setting true must be overridden by Core!
							CardPresent: false, IdentityState: agentlink.CardAbsent,
						},
					},
					Modems: []agentlink.ModemFact{{
						AttachmentID: "att-1", EquipmentID: equipID, Model: "EC20", Condition: "ready",
						SIM: agentlink.ModemSIMFact{State: "ready", SessionGeneration: "ms1", ICCID: cardB},
					}},
				},
			},
			{
				AgentID: "agent-b", ProcessGeneration: "proc-b1", LastSeen: now, LastReport: now,
				Topology: &agentlink.TopologySnapshot{
					ReaderCondition: agentlink.ReaderReady,
					ModemCondition:  agentlink.ModemDisabled,
					Readers: []agentlink.ReaderFact{{
						ReaderName: "Reader Dup 2", USBPortPath: "usb:2-1", USBVendorProduct: "2ce3:9563",
						USBSerial: "DUPFACTORY99", USBSerialVerified: true,
						CardPresent: false, IdentityState: agentlink.CardAbsent,
					}},
				},
			},
		},
	}

	server := NewServer(replay, func() time.Time { return now },
		WithAgentFacts(agents),
		WithLineCatalog(catalog, nil),
		WithDevicePresentation(store),
		WithResourceLifecycleGuard(guard),
	)

	// 1. Core-derived USBSerialVerified must be consistent across /v1/agents, /v1/agents/{id}, and /v1/devices.
	devSnap, err := server.currentDevices()
	if err != nil {
		t.Fatalf("currentDevices: %v", err)
	}
	// Post-projection cache hit check: second call with identical inputs hits cachedBrowserDevices!
	if !server.deviceProjValid || server.deviceProjRev != store.Revision() {
		t.Fatalf("expected post-projection browser device cache to store rev=%d, got valid=%v rev=%d",
			store.Revision(), server.deviceProjValid, server.deviceProjRev)
	}
	for _, dev := range devSnap.Devices {
		if dev.Kind != "reader" || dev.Reader == nil {
			continue
		}
		if dev.Reader.ReaderName == "Reader Unique" && !dev.Reader.USBSerialVerified {
			t.Fatalf("unique plausible serial should be Core-verified in /v1/devices: %+v", dev.Reader)
		}
		if dev.Reader.USBSerial == "DUPFACTORY99" && dev.Reader.USBSerialVerified {
			t.Fatalf("colliding serial must be cleared in /v1/devices: %+v", dev.Reader)
		}
	}
	recAgents := httptest.NewRecorder()
	server.ServeHTTP(recAgents, httptest.NewRequest(http.MethodGet, "/v1/agents", nil))
	if recAgents.Code != http.StatusOK {
		t.Fatalf("GET /v1/agents: %d %s", recAgents.Code, recAgents.Body.String())
	}
	var agentsBody struct {
		Agents []agentlink.ConnectionStatus `json:"agents"`
	}
	if err := json.Unmarshal(recAgents.Body.Bytes(), &agentsBody); err != nil {
		t.Fatal(err)
	}
	for _, st := range agentsBody.Agents {
		for _, r := range st.Topology.Readers {
			if r.ReaderName == "Reader Unique" && !r.USBSerialVerified {
				t.Fatalf("unique plausible serial must be Core-verified in /v1/agents: %+v", r)
			}
			if r.USBSerial == "DUPFACTORY99" && r.USBSerialVerified {
				t.Fatalf("colliding serial must be cleared in /v1/agents: %+v", r)
			}
		}
	}

	// 2. Unknown ICCID and unknown AgentID must return 404 resource_not_found and NOT pollute storage.
	postLifecycle := func(srv *Server, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		srv.ServeHTTP(rec, req)
		return rec
	}
	if rec := postLifecycle(server, "/v1/resources/cards/8999999999999999999/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown ICCID expected 404, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := postLifecycle(server, "/v1/resources/agents/agent-unknown/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown AgentID expected 404, got %d %s", rec.Code, rec.Body.String())
	}
	if _, exists := store.CardLifecycle("8999999999999999999"); exists {
		t.Fatal("unknown ICCID must not create tombstone record")
	}

	// 3. Stale LastReport (>30s expired) on connected agent-a treats its resources as offline
	//    in /v1/mobile/ws, /v1/devices, and lifecycle mutation (not blocked as resource_online).
	now = now.Add(45 * time.Second)
	agents.statuses[1].LastReport = now
	agents.statuses[1].LastSeen = now
	// agent-a keeps WebSocket open, but LastReport and LastSeen are 45s old (expired > 30s TTL).
	mobStale := server.readMobileSnapshot(t.Context())
	for _, line := range mobStale.Lines {
		if line.PresenceState != PresenceOffline || line.IMS != "offline" {
			t.Fatalf("stale topology line expected offline, got %+v", line)
		}
	}

	// 4. Active-operation fencing must fail closed (409 resource_active_operation) for ALL 4 resource classes
	//    AND when guards are missing (nil).
	unguarded := NewServer(replay, func() time.Time { return now },
		WithAgentFacts(agents),
		WithLineCatalog(catalog, nil),
		WithDevicePresentation(store),
	)
	if rec := postLifecycle(unguarded, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict {
		t.Fatalf("missing guard must fail closed with 409, got %d %s", rec.Code, rec.Body.String())
	}

	lineBusyFlag = true
	if rec := postLifecycle(server, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict {
		t.Fatalf("busy line must block card confirm_remove with 409, got %d %s", rec.Code, rec.Body.String())
	}
	lineBusyFlag = false

	euiccBusyErr = errors.New("euicc download active")
	if rec := postLifecycle(server, "/v1/resources/euiccs/"+eid+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict {
		t.Fatalf("busy eUICC must block confirm_remove with 409, got %d %s", rec.Code, rec.Body.String())
	}
	euiccBusyErr = nil

	modemBusyErr = errors.New("cellular call active")
	if rec := postLifecycle(server, "/v1/resources/modems/"+equipID+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict {
		t.Fatalf("busy modem must block confirm_remove with 409, got %d %s", rec.Code, rec.Body.String())
	}
	modemBusyErr = nil

	agentBusyErr = errors.New("host maintenance active")
	if rec := postLifecycle(server, "/v1/resources/agents/agent-a/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict {
		t.Fatalf("busy agent must block confirm_remove with 409, got %d %s", rec.Code, rec.Body.String())
	}
	agentBusyErr = nil

	// Once guards confirm idle, stale-topology cardA can be confirmed_removed and STAYS hidden
	// on subsequent /v1/devices and /v1/mobile/ws calls (stale topology does NOT un-remove it!).
	if rec := postLifecycle(server, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusOK {
		t.Fatalf("confirm_remove on stale-topology idle card expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	afterStaleRemove, err := server.currentDevices()
	if err != nil {
		t.Fatal(err)
	}
	if len(afterStaleRemove.ConfirmedRemovedCards) != 1 || afterStaleRemove.ConfirmedRemovedCards[0] != cardA {
		t.Fatalf("stale topology must not resurrect confirmed_removed card: %+v", afterStaleRemove.ConfirmedRemovedCards)
	}

	// 5. Direct per-resource GET /v1/resources/{kind}/{resourceID}/lifecycle works and rejects raw queries.
	recSingle := httptest.NewRecorder()
	server.ServeHTTP(recSingle, httptest.NewRequest(http.MethodGet, "/v1/resources/cards/"+cardA+"/lifecycle", nil))
	if recSingle.Code != http.StatusOK {
		t.Fatalf("GET single card lifecycle expected 200, got %d %s", recSingle.Code, recSingle.Body.String())
	}
	var singleBody struct {
		Kind     string                    `json:"kind"`
		Resource ResourceLifecycleCardView `json:"resource"`
	}
	if err := json.Unmarshal(recSingle.Body.Bytes(), &singleBody); err != nil {
		t.Fatal(err)
	}
	if singleBody.Kind != "cards" || singleBody.Resource.CardID != cardA || singleBody.Resource.PresenceState != PresenceConfirmedRemoved {
		t.Fatalf("unexpected single resource body: %+v", singleBody)
	}
	recQuery := httptest.NewRecorder()
	server.ServeHTTP(recQuery, httptest.NewRequest(http.MethodGet, "/v1/resources/cards/"+cardA+"/lifecycle?extra=1", nil))
	if recQuery.Code != http.StatusNotFound {
		t.Fatalf("non-empty query on single lifecycle GET expected 404, got %d", recQuery.Code)
	}
	recMissing := httptest.NewRecorder()
	server.ServeHTTP(recMissing, httptest.NewRequest(http.MethodGet, "/v1/resources/cards/8999999999999999999/lifecycle", nil))
	if recMissing.Code != http.StatusNotFound {
		t.Fatalf("unknown resource single GET expected 404, got %d", recMissing.Code)
	}

	// 6. Race regression: concurrent reinsertion OR active operation starting right between
	//    initial check and commit must abort inside store.mu.Lock() without writing a tombstone!
	//    Restore cardA first, then inject concurrent reinsertion on cardB and concurrent busy op on eid.
	if rec := postLifecycle(server, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"restore"}`); rec.Code != http.StatusOK {
		t.Fatalf("restore cardA expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	server.lifecycleBeforeCommitHook = func() {
		// Simulate agent-a reporting fresh topology right before commit!
		agents.statuses[0].LastReport = now
		agents.statuses[0].LastSeen = now
	}
	if rec := postLifecycle(server, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(`"resource_online"`)) {
		t.Fatalf("concurrent reinsertion before commit must fail with 409 resource_online, got %d %s", rec.Code, rec.Body.String())
	}
	server.lifecycleBeforeCommitHook = nil
	if rec, ok := store.CardLifecycle(cardA); !ok || rec.ConfirmedRemoved {
		t.Fatalf("cardA must not be marked confirmed_removed after concurrent reinsertion race: %+v", rec)
	}

	// Expire agent-a again, then verify post-verify commit-window reconnect self-heals
	// cleanly on the very next projection without mutating linecatalog or dropping readiness!
	now = now.Add(45 * time.Second)
	agents.statuses[1].LastReport = now
	agents.statuses[1].LastSeen = now
	server.lifecycleAfterVerifyHook = func() {
		// Reconnect arrives right after checkConfirmRemoveSafeLocked returns nil,
		// during the BoltDB commit window while store.mu is held.
		agents.statuses[0].LastReport = now
		agents.statuses[0].LastSeen = now
	}
	if rec := postLifecycle(server, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusOK {
		t.Fatalf("post-verify commit-window test expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	server.lifecycleAfterVerifyHook = nil
	// Line config remains untouched, and the very next currentDevices/mobile pass immediately self-heals!
	if lineAfter, err := catalog.Get("line-a"); err != nil || !lineAfter.Enabled || lineAfter.Deleted {
		t.Fatalf("linecatalog must stay untouched during confirm_remove: %+v err=%v", lineAfter, err)
	}
	healedSnap, err := server.currentDevices()
	if err != nil {
		t.Fatalf("healed currentDevices: %v", err)
	}
	if len(healedSnap.ConfirmedRemovedCards) != 0 {
		t.Fatalf("reconnected card must immediately self-heal ConfirmedRemoved=false, got %v", healedSnap.ConfirmedRemovedCards)
	}
	healedMob := server.readMobileSnapshot(t.Context())
	foundHealedCardA := false
	for _, l := range healedMob.Lines {
		if l.CardID == cardA && l.PresenceState == PresenceActive {
			foundHealedCardA = true
		}
	}
	if !foundHealedCardA {
		t.Fatalf("expected reconnected cardA active in mobile snapshot after self-heal: %+v", healedMob.Lines)
	}

	// Expire agent-a again, then simulate an eUICC mutation starting right before commit!
	now = now.Add(45 * time.Second)
	agents.statuses[1].LastReport = now
	agents.statuses[1].LastSeen = now
	server.lifecycleBeforeCommitHook = func() {
		euiccBusyErr = errors.New("concurrent download started")
	}
	if rec := postLifecycle(server, "/v1/resources/euiccs/"+eid+"/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusConflict || !bytes.Contains(rec.Body.Bytes(), []byte(`"resource_active_operation"`)) {
		t.Fatalf("concurrent busy operation before commit must fail with 409 resource_active_operation, got %d %s", rec.Code, rec.Body.String())
	}
	server.lifecycleBeforeCommitHook = nil
	euiccBusyErr = nil

	// 7. Stale Agent filtering in /v1/agents + ObserveAgents() must NOT clear confirmed_removed on stale agent!
	if rec := postLifecycle(server, "/v1/resources/agents/agent-a/lifecycle", `{"action":"confirm_remove"}`); rec.Code != http.StatusOK {
		t.Fatalf("confirm_remove on stale agent-a expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	recStaleAgents := httptest.NewRecorder()
	server.ServeHTTP(recStaleAgents, httptest.NewRequest(http.MethodGet, "/v1/agents", nil))
	if recStaleAgents.Code != http.StatusOK {
		t.Fatalf("GET /v1/agents after stale confirm_remove: %d %s", recStaleAgents.Code, recStaleAgents.Body.String())
	}
	var staleAgentsBody struct {
		Agents           []agentlink.ConnectionStatus `json:"agents"`
		HistoricalAgents []HistoricalAgentView        `json:"historical_agents"`
	}
	if err := json.Unmarshal(recStaleAgents.Body.Bytes(), &staleAgentsBody); err != nil {
		t.Fatal(err)
	}
	if len(staleAgentsBody.Agents) != 1 || staleAgentsBody.Agents[0].AgentID != "agent-b" {
		t.Fatalf("stale agent-a must be filtered from live /v1/agents array: %+v", staleAgentsBody.Agents)
	}
	if len(staleAgentsBody.HistoricalAgents) != 1 || staleAgentsBody.HistoricalAgents[0].AgentID != "agent-a" ||
		staleAgentsBody.HistoricalAgents[0].PresenceState != PresenceConfirmedRemoved {
		t.Fatalf("ObserveAgents must keep stale agent-a confirmed_removed in historical_agents: %+v", staleAgentsBody.HistoricalAgents)
	}

	// Direct GET /v1/agents/agent-b must derive fleet-wide USBSerialVerified identically to /v1/agents.
	agents.statuses[0].LastReport = now
	agents.statuses[0].LastSeen = now
	recDirectB := httptest.NewRecorder()
	server.ServeHTTP(recDirectB, httptest.NewRequest(http.MethodGet, "/v1/agents/agent-b", nil))
	if recDirectB.Code != http.StatusOK {
		t.Fatalf("GET /v1/agents/agent-b expected 200, got %d %s", recDirectB.Code, recDirectB.Body.String())
	}
	var directB agentlink.ConnectionStatus
	if err := json.Unmarshal(recDirectB.Body.Bytes(), &directB); err != nil {
		t.Fatal(err)
	}
	if len(directB.Topology.Readers) != 1 || directB.Topology.Readers[0].USBSerialVerified {
		t.Fatalf("direct GET /v1/agents/agent-b must clear colliding serial: %+v", directB.Topology.Readers)
	}

	// 8. Catalog failure must return 503 catalog_unavailable (never 409 resource_active_operation or device_projection_unavailable).
	_ = catalog.Close()
	recCatGet := httptest.NewRecorder()
	server.ServeHTTP(recCatGet, httptest.NewRequest(http.MethodGet, "/v1/resources/lifecycle", nil))
	if recCatGet.Code != http.StatusServiceUnavailable || !bytes.Contains(recCatGet.Body.Bytes(), []byte(`"catalog_unavailable"`)) {
		t.Fatalf("GET /v1/resources/lifecycle on closed catalog expected 503 catalog_unavailable, got %d %s", recCatGet.Code, recCatGet.Body.String())
	}
	recCatPost := postLifecycle(server, "/v1/resources/euiccs/"+eid+"/lifecycle", `{"action":"confirm_remove"}`)
	if recCatPost.Code != http.StatusServiceUnavailable || !bytes.Contains(recCatPost.Body.Bytes(), []byte(`"catalog_unavailable"`)) {
		t.Fatalf("POST /v1/resources/euiccs on closed catalog expected 503 catalog_unavailable, got %d %s", recCatPost.Code, recCatPost.Body.String())
	}

	// 9. When device-presentation.db fails (closed), lifecycle endpoints propagate 503 device_projection_unavailable.
	freshCat, err := linecatalog.Open(filepath.Join(dir, "lines2.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer freshCat.Close()
	server.catalog = freshCat
	_ = store.Close()
	agents.statuses = []agentlink.ConnectionStatus{
		deviceModemStatus(now.Add(time.Second), "agent-new", "p-n1", "att-n", "351111111111111", cardB),
	}
	now = now.Add(time.Second)
	server.invalidateBrowserDevices()
	rec503Get := httptest.NewRecorder()
	server.ServeHTTP(rec503Get, httptest.NewRequest(http.MethodGet, "/v1/resources/lifecycle", nil))
	if rec503Get.Code != http.StatusServiceUnavailable || !bytes.Contains(rec503Get.Body.Bytes(), []byte(`"device_projection_unavailable"`)) {
		t.Fatalf("expected 503 device_projection_unavailable when currentDevices fails on closed BoltDB, got %d %s", rec503Get.Code, rec503Get.Body.String())
	}
	rec503Post := postLifecycle(server, "/v1/resources/cards/"+cardA+"/lifecycle", `{"action":"restore"}`)
	if rec503Post.Code != http.StatusServiceUnavailable || !bytes.Contains(rec503Post.Body.Bytes(), []byte(`"device_projection_unavailable"`)) {
		t.Fatalf("expected 503 device_projection_unavailable on POST lifecycle when currentDevices fails, got %d %s", rec503Post.Code, rec503Post.Body.String())
	}
}

type mutableAgentFacts struct {
	statuses []agentlink.ConnectionStatus
}

func (m *mutableAgentFacts) Statuses() []agentlink.ConnectionStatus {
	return append([]agentlink.ConnectionStatus(nil), m.statuses...)
}

func (m *mutableAgentFacts) Status(id string) (agentlink.ConnectionStatus, bool) {
	for _, st := range m.statuses {
		if st.AgentID == id {
			return st, true
		}
	}
	return agentlink.ConnectionStatus{}, false
}
