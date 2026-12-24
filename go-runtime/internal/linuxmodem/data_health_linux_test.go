//go:build linux

package linuxmodem

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentat"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentdata"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentpolicy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linuxdataguard"
)

type healthCommandManager struct {
	commandTestManager
	duringCommand func()
	failure       error
}

func (manager *healthCommandManager) Command(_ context.Context, _ dbus.ObjectPath, command string, _ time.Duration) ([]byte, error) {
	if command != "AT" {
		return nil, errors.New("unexpected recovery command")
	}
	if manager.duringCommand != nil {
		manager.duringCommand()
	}
	return nil, manager.failure
}

func TestControlHealthObservationRejectsReplacedOrCancelledClaim(t *testing.T) {
	for _, name := range []string{"forced-close", "replacement-during-command", "cancel-during-command", "ordinary-timeout"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			snapshot := modemSnapshot{ObjectPath: "/org/freedesktop/ModemManager1/Modem/1", UID: "usb",
				EquipmentID: "equipment", ICCID: "card", SIMState: agentmodem.SIMReady}
			target := agentdata.Target{EquipmentID: "equipment", CardID: "card", AttachmentID: "attachment", SIMSessionGeneration: "session"}
			manager := &healthCommandManager{commandTestManager: commandTestManager{testModemManager: testModemManager{inventory: []modemSnapshot{snapshot}}},
				failure: dbus.Error{Name: "org.freedesktop.ModemManager1.Error.Core.Connected", Body: []interface{}{"ttyUSB2 has been forced close"}}}
			var want error
			switch name {
			case "replacement-during-command":
				manager.duringCommand = func() { manager.inventory[0].ICCID = "replacement" }
				want = agentmodem.ErrOperationTargetReplaced
			case "cancel-during-command":
				manager.duringCommand, want = cancel, context.Canceled
			case "ordinary-timeout":
				manager.failure, want = context.DeadlineExceeded, context.DeadlineExceeded
			}
			prober := &Prober{manager: manager, data: map[string]*dataClaim{"equipment": {target: target, commandSnapshot: snapshot}}}
			recover, err := prober.ConnectionNeedsRecovery(ctx, agentpolicy.Target{EquipmentID: target.EquipmentID,
				AttachmentID: target.AttachmentID, CardID: target.CardID, SIMSessionGeneration: target.SIMSessionGeneration})
			if recover != (want == nil) || !errors.Is(err, want) {
				t.Fatalf("recovery=%t err=%v want=%v", recover, err, want)
			}
		})
	}
}

func TestForcedCloseRecoveryRequiresExactModemManagerError(t *testing.T) {
	closed := dbus.Error{Name: "org.freedesktop.ModemManager1.Error.Core.Connected", Body: []interface{}{"Could not open serial device ttyUSB2: it has been forced close"}}
	for _, err := range []error{closed, &closed, fmt.Errorf("command: %w", closed)} {
		if !isForcedClosedPort(err) {
			t.Fatal("known forced-close rejected")
		}
	}
	for _, err := range []error{errors.New("has been forced close"), dbus.Error{Name: closed.Name, Body: []interface{}{"port is connected"}}, dbus.Error{Name: "org.freedesktop.DBus.Error.NoReply", Body: closed.Body}} {
		if isForcedClosedPort(err) {
			t.Fatal("unrelated error authorized ownership recovery")
		}
	}
}

type busyVoiceManager struct{ testModemManager }

func (manager *busyVoiceManager) Inhibit(ctx context.Context, uid string, inhibit bool) error {
	_ = manager.testModemManager.Inhibit(ctx, uid, inhibit)
	return errors.New("voice is active")
}

func (*busyVoiceManager) VoiceIdle(context.Context, dbus.ObjectPath) (bool, error) { return false, nil }

func TestDataRecoveryCannotInhibitAModemWithAnActiveCall(t *testing.T) {
	target := agentdata.Target{EquipmentID: "equipment", AttachmentID: "attachment", CardID: "card"}
	claim := &dataClaim{target: target}
	manager := &busyVoiceManager{}
	prober := &Prober{manager: manager, data: map[string]*dataClaim{target.EquipmentID: claim}}
	if err := prober.stopDataLocked(target); err == nil || claim.cleanup || len(manager.inhibits) != 0 {
		t.Fatal("active call permitted destructive ownership recovery")
	}
}

func TestDataClaimFollowsExactLiveBearerInsteadOfCachedConnection(t *testing.T) {
	path := dbus.ObjectPath("/org/freedesktop/ModemManager1/Bearer/141")
	snapshot := modemSnapshot{ObjectPath: "/org/freedesktop/ModemManager1/Modem/91", UID: "usb", EquipmentID: "equipment", ICCID: "card", SIMState: agentmodem.SIMReady}
	claim := &dataClaim{uid: "usb", commandSnapshot: snapshot, target: agentdata.Target{EquipmentID: "equipment", CardID: "card"}, bearer: dataBearer{ObjectPath: path}, observedData: agentmodem.DataConnected}
	prober := &Prober{data: map[string]*dataClaim{"equipment": claim}}
	for _, tc := range []struct {
		name   string
		states map[dbus.ObjectPath]bool
		busy   bool
		want   agentmodem.DataState
	}{
		{"connected", map[dbus.ObjectPath]bool{path: true}, true, agentmodem.DataConnected},
		{"network disconnected", map[dbus.ObjectPath]bool{path: false}, false, agentmodem.DataDisconnected},
		{"removed bearer", map[dbus.ObjectPath]bool{}, false, agentmodem.DataDisconnected},
		{"transition", map[dbus.ObjectPath]bool{path: false}, true, agentmodem.DataUnknown},
		{"unobserved", nil, false, agentmodem.DataUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot.BearerStates, snapshot.Connected = tc.states, tc.busy
			prober.observeDataClaims([]modemSnapshot{snapshot})
			if claim.observedData != tc.want {
				t.Fatalf("state=%s want=%s", claim.observedData, tc.want)
			}
		})
	}
	snapshot.BearerStates = map[dbus.ObjectPath]bool{path: true}
	for _, change := range []func(*modemSnapshot){
		func(s *modemSnapshot) { s.ICCID = "replacement" },
		func(s *modemSnapshot) { s.ObjectPath = "/org/freedesktop/ModemManager1/Modem/92" },
		func(s *modemSnapshot) { s.EquipmentID = "other" },
	} {
		changed := snapshot
		change(&changed)
		prober.observeDataClaims([]modemSnapshot{changed})
		if claim.observedData != agentmodem.DataUnknown {
			t.Fatal("replacement inherited bearer health")
		}
	}
	prober.observeDataClaims([]modemSnapshot{snapshot, snapshot})
	if claim.observedData != agentmodem.DataUnknown {
		t.Fatal("ambiguous owner accepted")
	}
}

func TestDisconnectedDataCannotDialAndKeepsATFailureVisible(t *testing.T) {
	path := dbus.ObjectPath("/org/freedesktop/ModemManager1/Bearer/141")
	snapshot := modemSnapshot{ObjectPath: "/org/freedesktop/ModemManager1/Modem/91", UID: "usb", EquipmentID: "equipment", ICCID: "card", SIMState: agentmodem.SIMReady, BearerStates: map[dbus.ObjectPath]bool{path: false}}
	target := agentdata.Target{EquipmentID: "equipment", CardID: "card", AttachmentID: "attachment"}
	claim := &dataClaim{uid: "usb", commandSnapshot: snapshot, target: target, bearer: dataBearer{ObjectPath: path, Interface: "wwan0", Address: "10.0.0.2"}, observedData: agentmodem.DataConnected}
	manager := &testModemManager{inventory: []modemSnapshot{snapshot}}
	prober := &Prober{manager: manager, data: map[string]*dataClaim{"equipment": claim}, atSnapshot: map[string]agentat.Snapshot{"attachment": {State: "unavailable", Detail: "ttyUSB2 has been forced close"}}}
	if _, err := prober.DialData(context.Background(), target, "tcp", "127.0.0.1:9"); err == nil {
		t.Fatal("disconnected bearer admitted a data socket")
	}
	current := &ownedDevice{snapshot: snapshot, usb: usbGeneration{AttachmentID: "attachment"}, lastFact: agentmodem.Fact{EquipmentID: "equipment"}}
	fact := prober.dataFact(current, claim)
	if fact.Network.Data != agentmodem.DataDisconnected || fact.Network.Interface != "" || fact.Network.Address != "" || fact.Network.CountersAvailable {
		t.Fatalf("stale network fact: %+v", fact.Network)
	}
	if fact.AT.Detail != "ttyUSB2 has been forced close" || fact.AT.CallSignalling || fact.AT.SMS {
		t.Fatalf("AT fault hidden: %+v", fact.AT)
	}
}

func TestStaticDataCleanupRetainsVoiceOwnerUntilIdle(t *testing.T) {
	target := agentdata.Target{EquipmentID: "equipment", AttachmentID: "attachment", CardID: "card", SIMSessionGeneration: "sim-generation"}
	claim := &dataClaim{target: target, cleanup: true, permitClosed: true, routeCleaned: true,
		commandSnapshot: modemSnapshot{ObjectPath: "/org/freedesktop/ModemManager1/Modem/1"}, bearer: dataBearer{Method: 2}}
	manager := &busyVoiceManager{}
	prober := &Prober{manager: manager, data: map[string]*dataClaim{target.EquipmentID: claim},
		atSnapshot: map[string]agentat.Snapshot{"attachment": {State: "ready", Port: "mm-command:1", CallSignalling: true}}}
	if err := prober.cleanupDataClaim(claim); err == nil || claim.inhibited || claim.bearerDisconnected || len(manager.inhibits) != 0 {
		t.Fatal("static cleanup bypassed active voice guard")
	}
	current := &ownedDevice{usb: usbGeneration{AttachmentID: "attachment", Generation: "usb-generation"},
		lastFact: agentmodem.Fact{AttachmentID: target.AttachmentID, EquipmentID: target.EquipmentID, ContinuityEpoch: "usb-generation",
			SIM: agentmodem.SIMFact{State: agentmodem.SIMReady, ICCID: target.CardID, SessionGeneration: target.SIMSessionGeneration}}}
	fact := prober.dataFact(current, claim)
	for _, action := range []agentmodem.OperationAction{agentmodem.OperationCallStatus, agentmodem.OperationCallHangup} {
		if err := agentmodem.ValidateOperationTarget([]agentmodem.Fact{fact}, agentmodem.Operation{AttachmentID: target.AttachmentID,
			EquipmentID: target.EquipmentID, CardID: target.CardID, SIMSessionGeneration: target.SIMSessionGeneration, Action: action}); err != nil {
			t.Fatalf("cleanup hid the exact independent voice control path: %s %v", action, err)
		}
	}
	claim.inhibited = true
	if fact := prober.dataFact(current, claim); fact.AT.State == agentmodem.ATControlReady {
		t.Fatal("switched owner remained ready")
	}
}

func TestCoexistenceCleanupRequiresExactVoiceInventoryWhenPathMissing(t *testing.T) {
	for _, scenario := range []string{"missing", "inventory error", "wrong card", "ambiguous", "busy", "idle"} {
		t.Run(scenario, func(t *testing.T) {
			target := agentdata.Target{EquipmentID: "equipment", AttachmentID: "attachment", CardID: "card", SIMSessionGeneration: "generation"}
			snapshot := modemSnapshot{UID: "usb", EquipmentID: target.EquipmentID, ICCID: target.CardID, SIMState: agentmodem.SIMReady, ObjectPath: "/org/freedesktop/ModemManager1/Modem/1"}
			base := &acquisitionManager{testModemManager: testModemManager{inventory: []modemSnapshot{snapshot}}, disconnectErr: errors.New("stop after voice check")}
			manager := &acquisitionVoiceManager{acquisitionManager: base, idle: scenario == "idle"}
			switch scenario {
			case "missing":
				base.inventory = nil
			case "inventory error":
				base.inventoryErr = errors.New("incomplete inventory")
			case "wrong card":
				base.inventory[0].ICCID = "other"
			case "ambiguous":
				base.inventory = append(base.inventory, snapshot)
			}
			claim := &dataClaim{target: target, uid: "usb", cleanup: true, permitClosed: true, routeCleaned: true}
			p := &Prober{manager: manager, data: map[string]*dataClaim{target.EquipmentID: claim}}
			if err := p.cleanupDataClaim(claim); err == nil {
				t.Fatal("uncompleted rollback lost error")
			}
			if scenario == "idle" {
				if len(base.disconnected) != 1 || len(base.inhibits) != 1 || claim.commandSnapshot.ObjectPath != snapshot.ObjectPath {
					t.Fatal("exact idle recovery did not advance")
				}
			} else if len(base.disconnected) != 0 || len(base.inhibits) != 0 {
				t.Fatal("missing voice authority allowed ownership change")
			}
			if p.data[target.EquipmentID] != claim {
				t.Fatal("cleanup debt dropped")
			}
		})
	}
}

type cleanupGuardStub struct {
	*linuxdataguard.Guard
	closedPermits int
	cleanedRoutes int
}

func (g *cleanupGuardStub) CloseDataPermit(context.Context, linuxdataguard.DataPermit) error {
	g.closedPermits++
	return nil
}

func (g *cleanupGuardStub) CleanupDataRoute(*linuxdataguard.DataRoute) error {
	g.cleanedRoutes++
	return nil
}

type pathVoiceManager struct {
	*acquisitionManager
	voiceByPath map[dbus.ObjectPath]struct {
		idle bool
		err  error
	}
}

func (m *pathVoiceManager) VoiceIdle(_ context.Context, path dbus.ObjectPath) (bool, error) {
	if res, ok := m.voiceByPath[path]; ok {
		return res.idle, res.err
	}
	return false, dbus.Error{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []interface{}{"No such interface on object " + string(path)}}
}

func TestDataCleanupRecoversWhenModemManagerReenumeratesObjectPath(t *testing.T) {
	const (
		uid          = "/sys/devices/pci0000:00/0000:00:14.0/usb1/1-6"
		equipmentID  = "862547055201716"
		cardID       = "8985200000000000001"
		attachmentID = "linux-usb-attachment"
		oldModemPath = dbus.ObjectPath("/org/freedesktop/ModemManager1/Modem/597")
		newModemPath = dbus.ObjectPath("/org/freedesktop/ModemManager1/Modem/606")
		oldBearer    = dbus.ObjectPath("/org/freedesktop/ModemManager1/Bearer/1139")
	)
	target := agentdata.Target{
		AttachmentID: attachmentID, EquipmentID: equipmentID,
		CardID: cardID, SIMSessionGeneration: "sim-gen",
	}
	oldSnapshot := modemSnapshot{
		ObjectPath: oldModemPath, UID: uid, EquipmentID: equipmentID,
		ICCID: cardID, SIMState: agentmodem.SIMReady, ATPorts: []string{"ttyUSB2"},
	}
	newSnapshot := modemSnapshot{
		ObjectPath: newModemPath, UID: uid, EquipmentID: equipmentID,
		ICCID: cardID, SIMState: agentmodem.SIMReady, ATPorts: []string{"ttyUSB2"},
	}
	missingErr := dbus.Error{Name: "org.freedesktop.DBus.Error.UnknownMethod", Body: []interface{}{"object vanished"}}

	t.Run("active call on replacement modem blocks inhibit", func(t *testing.T) {
		base := &acquisitionManager{testModemManager: testModemManager{inventory: []modemSnapshot{newSnapshot}}}
		manager := &pathVoiceManager{
			acquisitionManager: base,
			voiceByPath: map[dbus.ObjectPath]struct {
				idle bool
				err  error
			}{
				oldModemPath: {idle: false, err: missingErr},
				newModemPath: {idle: false, err: nil},
			},
		}
		prober, err := newProber(manager, false, "/helper", "/sys", func(agentat.Candidate) (agentat.Port, error) {
			return &acquisitionPort{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer prober.at.Close()
		prober.guard = &cleanupGuardStub{}
		prober.devices[uid] = &ownedDevice{snapshot: oldSnapshot, usb: usbGeneration{PhysicalID: uid, AttachmentID: attachmentID}}
		claim := &dataClaim{
			uid: uid, target: target, commandSnapshot: oldSnapshot,
			bearer: dataBearer{ObjectPath: oldBearer, Method: 2},
		}
		prober.data[equipmentID] = claim

		if err := prober.StopData(context.Background(), target); err == nil {
			t.Fatal("active call on re-enumerated modem permitted data cleanup")
		}
		if len(base.inhibits) != 0 || len(base.disconnected) != 0 || prober.data[equipmentID] != claim {
			t.Fatalf("unexpected mutation while replacement voice active: inhibits=%v disconnected=%v", base.inhibits, base.disconnected)
		}
	})

	t.Run("live original modem VoiceIdle error is not bypassed", func(t *testing.T) {
		base := &acquisitionManager{testModemManager: testModemManager{inventory: []modemSnapshot{oldSnapshot}}}
		manager := &pathVoiceManager{
			acquisitionManager: base,
			voiceByPath: map[dbus.ObjectPath]struct {
				idle bool
				err  error
			}{
				oldModemPath: {idle: false, err: errors.New("dbus timeout")},
			},
		}
		prober, err := newProber(manager, false, "/helper", "/sys", func(agentat.Candidate) (agentat.Port, error) {
			return &acquisitionPort{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer prober.at.Close()
		prober.guard = &cleanupGuardStub{}
		prober.devices[uid] = &ownedDevice{snapshot: oldSnapshot, usb: usbGeneration{PhysicalID: uid, AttachmentID: attachmentID}}
		claim := &dataClaim{
			uid: uid, target: target, commandSnapshot: oldSnapshot, cleanup: true,
			permitClosed: true, routeCleaned: true,
			bearer: dataBearer{ObjectPath: oldBearer, Method: 2},
		}
		prober.data[equipmentID] = claim

		if err := prober.StopData(context.Background(), target); err == nil {
			t.Fatal("VoiceIdle error on live original modem was bypassed")
		}
		if len(base.inhibits) != 0 || len(base.disconnected) != 0 || prober.data[equipmentID] != claim {
			t.Fatalf("unexpected mutation on live VoiceIdle error: inhibits=%v disconnected=%v", base.inhibits, base.disconnected)
		}
	})

	t.Run("idle replacement modem completes cleanup and recovers exclusive AT", func(t *testing.T) {
		base := &acquisitionManager{
			testModemManager: testModemManager{inventory: []modemSnapshot{newSnapshot}},
			disconnectErr:    errors.New("stale bearer object vanished"),
		}
		manager := &pathVoiceManager{
			acquisitionManager: base,
			voiceByPath: map[dbus.ObjectPath]struct {
				idle bool
				err  error
			}{
				oldModemPath: {idle: false, err: missingErr},
				newModemPath: {idle: true, err: nil},
			},
		}
		guard := &cleanupGuardStub{}
		prober, err := newProber(manager, false, "/helper", "/sys", func(agentat.Candidate) (agentat.Port, error) {
			return &acquisitionPort{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer prober.at.Close()
		prober.guard = guard
		prober.devices[uid] = &ownedDevice{snapshot: oldSnapshot, usb: usbGeneration{PhysicalID: uid, AttachmentID: attachmentID}}
		claim := &dataClaim{
			uid: uid, target: target, commandSnapshot: oldSnapshot,
			bearer: dataBearer{ObjectPath: oldBearer, Method: 2},
		}
		prober.data[equipmentID] = claim

		if err := prober.StopData(context.Background(), target); err != nil {
			t.Fatalf("StopData failed after ModemManager re-enumeration: %v", err)
		}
		if guard.closedPermits != 1 || guard.cleanedRoutes != 1 {
			t.Fatalf("permit/route cleanup not executed once: permits=%d routes=%d", guard.closedPermits, guard.cleanedRoutes)
		}
		if len(base.disconnected) != 0 {
			t.Fatalf("vanished bearer %v should not be disconnected on idle replacement modem", base.disconnected)
		}
		if len(base.inhibits) != 1 || !base.inhibits[0] {
			t.Fatalf("expected single Inhibit(uid,true), got %v", base.inhibits)
		}
		if _, exists := prober.data[equipmentID]; exists {
			t.Fatal("dataClaim remained wedged after replacement cleanup")
		}
		if prober.devices[uid].snapshot.ObjectPath != newModemPath {
			t.Fatalf("device snapshot ObjectPath=%s want %s", prober.devices[uid].snapshot.ObjectPath, newModemPath)
		}
	})

	t.Run("same object path with swapped SIM ICCID is rejected", func(t *testing.T) {
		swapped := oldSnapshot
		swapped.ICCID = "8985200000000009999"
		base := &acquisitionManager{testModemManager: testModemManager{inventory: []modemSnapshot{swapped}}}
		manager := &pathVoiceManager{
			acquisitionManager: base,
			voiceByPath: map[dbus.ObjectPath]struct {
				idle bool
				err  error
			}{
				oldModemPath: {idle: true, err: nil},
			},
		}
		prober, err := newProber(manager, false, "/helper", "/sys", func(agentat.Candidate) (agentat.Port, error) {
			return &acquisitionPort{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer prober.at.Close()
		prober.guard = &cleanupGuardStub{}
		prober.devices[uid] = &ownedDevice{snapshot: oldSnapshot, usb: usbGeneration{PhysicalID: uid, AttachmentID: attachmentID}}
		claim := &dataClaim{
			uid: uid, target: target, commandSnapshot: oldSnapshot,
			bearer: dataBearer{ObjectPath: oldBearer, Method: 2},
		}
		prober.data[equipmentID] = claim

		if err := prober.StopData(context.Background(), target); err == nil {
			t.Fatal("SIM swap on same ModemManager object path permitted data cleanup")
		}
		if len(base.inhibits) != 0 || len(base.disconnected) != 0 || prober.data[equipmentID] != claim {
			t.Fatalf("unexpected mutation after SIM swap: inhibits=%v disconnected=%v", base.inhibits, base.disconnected)
		}
	})

	t.Run("replacement modem with claimed bearer plus additional active bearer blocks inhibit", func(t *testing.T) {
		extraBearer := dbus.ObjectPath("/org/freedesktop/ModemManager1/Bearer/1200")
		multiBearer := newSnapshot
		multiBearer.Connected = true
		multiBearer.Bearers = []dbus.ObjectPath{oldBearer, extraBearer}
		multiBearer.BearerStates = map[dbus.ObjectPath]bool{oldBearer: true, extraBearer: true}
		base := &acquisitionManager{testModemManager: testModemManager{inventory: []modemSnapshot{multiBearer}}}
		manager := &pathVoiceManager{
			acquisitionManager: base,
			voiceByPath: map[dbus.ObjectPath]struct {
				idle bool
				err  error
			}{
				oldModemPath: {idle: false, err: missingErr},
				newModemPath: {idle: true, err: nil},
			},
		}
		prober, err := newProber(manager, false, "/helper", "/sys", func(agentat.Candidate) (agentat.Port, error) {
			return &acquisitionPort{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer prober.at.Close()
		prober.guard = &cleanupGuardStub{}
		prober.devices[uid] = &ownedDevice{snapshot: oldSnapshot, usb: usbGeneration{PhysicalID: uid, AttachmentID: attachmentID}}
		claim := &dataClaim{
			uid: uid, target: target, commandSnapshot: oldSnapshot, cleanup: true,
			permitClosed: true, routeCleaned: true,
			bearer: dataBearer{ObjectPath: oldBearer, Method: 2},
		}
		prober.data[equipmentID] = claim

		if err := prober.StopData(context.Background(), target); err == nil {
			t.Fatal("additional active bearer on replacement modem permitted inhibit")
		}
		if len(base.inhibits) != 0 || len(base.disconnected) != 0 || prober.data[equipmentID] != claim {
			t.Fatalf("unexpected mutation with additional bearer: inhibits=%v disconnected=%v", base.inhibits, base.disconnected)
		}
	})

	t.Run("post-disconnect remaining connected bearer blocks inhibit", func(t *testing.T) {
		stillConnected := oldSnapshot
		stillConnected.Connected = true
		stillConnected.Bearers = []dbus.ObjectPath{oldBearer}
		stillConnected.BearerStates = map[dbus.ObjectPath]bool{oldBearer: true}
		base := &acquisitionManager{testModemManager: testModemManager{inventory: []modemSnapshot{stillConnected}}}
		manager := &pathVoiceManager{
			acquisitionManager: base,
			voiceByPath: map[dbus.ObjectPath]struct {
				idle bool
				err  error
			}{
				oldModemPath: {idle: true, err: nil},
			},
		}
		prober, err := newProber(manager, false, "/helper", "/sys", func(agentat.Candidate) (agentat.Port, error) {
			return &acquisitionPort{}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		defer prober.at.Close()
		prober.guard = &cleanupGuardStub{}
		prober.devices[uid] = &ownedDevice{snapshot: oldSnapshot, usb: usbGeneration{PhysicalID: uid, AttachmentID: attachmentID}}
		claim := &dataClaim{
			uid: uid, target: target, commandSnapshot: oldSnapshot, cleanup: true,
			permitClosed: true, routeCleaned: true,
			bearer: dataBearer{ObjectPath: oldBearer, Method: 2},
		}
		prober.data[equipmentID] = claim

		if err := prober.StopData(context.Background(), target); err == nil {
			t.Fatal("still-connected bearer after Disconnect permitted inhibit")
		}
		if len(base.disconnected) != 1 || len(base.inhibits) != 0 || prober.data[equipmentID] != claim {
			t.Fatalf("unexpected inhibit while bearer remained connected: disconnected=%v inhibits=%v", base.disconnected, base.inhibits)
		}
	})
}
