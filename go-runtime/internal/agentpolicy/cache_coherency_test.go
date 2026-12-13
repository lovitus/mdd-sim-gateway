package agentpolicy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
)

func TestSteadyStatePolicyReconcileZeroBboltViewsAndCoherentCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "modem-policies.db")
	store, err := Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	runtime := &testRuntime{
		facts: []agentmodem.Fact{{
			AttachmentID: "attachment-1",
			EquipmentID:  "867530900000001",
			SIM:          agentmodem.SIMFact{State: agentmodem.SIMReady, ICCID: "8985200000000000001", SessionGeneration: "session-1"},
			AT:           agentmodem.ATControlFact{State: agentmodem.ATControlReady},
			Network: agentmodem.NetworkFact{
				Registration:  agentmodem.RegistrationHome,
				Data:          agentmodem.DataConnected,
				SoftwareRadio: agentmodem.RadioOn,
				Guard:         agentmodem.DataGuardFact{State: agentmodem.DataGuardProtected},
			},
		}},
	}
	connection := &testConnection{}
	now := time.Unix(1_700_000_000, 0).UTC()
	manager, err := New(Config{
		Store:       store,
		Runtime:     runtime,
		Connection:  connection,
		Coordinator: &lifecycleCoordinator{},
		Recovery:    recovery.Policy{Base: time.Second, Cap: 10 * time.Second},
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	facts, err := runtime.Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	saved, err := store.SaveProfileExpected(facts[0].EquipmentID, facts[0].SIM.ICCID,
		Profile{Name: "carrier", APN: "internet", Auth: "PAP", Username: "u", Password: "p"}, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	saved.Desired.ConnectionEnabled = true
	saved, err = store.PutExpected(saved, saved.Revision)
	if err != nil {
		t.Fatal(err)
	}

	// Converge initial profile, connection, discovery baseline, and negative/positive cache entries.
	manager.ReconcilePolicies(context.Background(), facts)
	manager.ReconcilePolicies(context.Background(), facts)
	if view := manager.View(facts[0].EquipmentID, facts[0].SIM.ICCID); view.State != "ready" {
		t.Fatalf("expected converged ready state, got %+v", view)
	}

	beforeTxID := policyStoreTxID(t, store)
	beforeViews := store.db.Stats().TxN

	for i := 0; i < 15; i++ {
		now = now.Add(5 * time.Second)
		manager.ReconcilePolicies(context.Background(), facts)
		view := manager.View(facts[0].EquipmentID, facts[0].SIM.ICCID)
		if view.State != "ready" || view.Revision != saved.Revision || !view.ConnectionActive {
			t.Fatalf("unexpected steady-state view at iter %d: %+v", i, view)
		}
	}

	afterViews := store.db.Stats().TxN
	if afterViews != beforeViews {
		t.Fatalf("steady-state ReconcilePolicies/View performed %d bbolt.View transactions (want 0)", afterViews-beforeViews)
	}
	afterTxID := policyStoreTxID(t, store)
	if afterTxID != beforeTxID {
		t.Fatalf("steady-state ReconcilePolicies committed writes: %d -> %d", beforeTxID, afterTxID)
	}

	// Verify write-through cache coherency on PutExpected, SaveProfileExpected, and ErrRevision.
	if _, err := store.PutExpected(saved, saved.Revision-1); err == nil {
		t.Fatal("expected ErrRevision on stale PutExpected")
	}
	loaded, found, err := store.Get(facts[0].EquipmentID, facts[0].SIM.ICCID)
	if err != nil || !found || loaded.Revision != saved.Revision {
		t.Fatalf("post-error Get returned stale state: loaded=%+v found=%t err=%v", loaded, found, err)
	}

	updatedProfile, err := store.SaveProfileExpected(facts[0].EquipmentID, facts[0].SIM.ICCID,
		Profile{Name: "carrier2", APN: "ims", Auth: "NONE"}, false, saved.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok, err := store.Get(facts[0].EquipmentID, facts[0].SIM.ICCID); err != nil || !ok || got.Revision != updatedProfile.Revision || got.Desired.SelectedProfile != "carrier2" {
		t.Fatalf("cache out of sync after SaveProfileExpected: got=%+v ok=%t err=%v", got, ok, err)
	}
	if prof, ok, err := store.Profile(facts[0].EquipmentID, facts[0].SIM.ICCID, "carrier2"); err != nil || !ok || prof.APN != "ims" {
		t.Fatalf("profile cache out of sync after SaveProfileExpected: prof=%+v ok=%t err=%v", prof, ok, err)
	}
}

func TestObserveDiscoveryTOCTOUConcurrentPutExpectedDoesNotPoisonDigestCache(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "modem-policies.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	const equipment, card = "867530900000001", "8985200000000000001"
	now := time.Unix(1_700_000_000, 0).UTC()
	runtime := &testRuntime{
		facts: []agentmodem.Fact{{
			AttachmentID: "attachment-1",
			EquipmentID:  equipment,
			SIM:          agentmodem.SIMFact{State: agentmodem.SIMReady, ICCID: card, SessionGeneration: "session-1"},
			AT:           agentmodem.ATControlFact{State: agentmodem.ATControlReady},
			Network: agentmodem.NetworkFact{
				Registration:  agentmodem.RegistrationHome,
				Data:          agentmodem.DataDisconnected,
				SoftwareRadio: agentmodem.RadioOn,
				Guard:         agentmodem.DataGuardFact{State: agentmodem.DataGuardProtected},
			},
		}},
	}
	manager, err := New(Config{
		Store:                    store,
		Runtime:                  runtime,
		Coordinator:              &lifecycleCoordinator{},
		Recovery:                 recovery.Policy{Base: time.Second, Cap: 10 * time.Second},
		InitialInventoryDefaults: true,
		Now:                      func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	defaults := InitialDefaults{Authority: "core-fixture", Revision: 1, VoWiFiEnabled: true}
	if err := manager.BindInitialDefaults(&defaults); err != nil {
		t.Fatal(err)
	}

	// First run establishes baseline (with no SIM ready so policy isn't auto-initialized yet).
	factsNoSIM := []agentmodem.Fact{{EquipmentID: equipment}}
	manager.observeDiscovery(factsNoSIM)

	// Clear manager's cache so the next observeDiscovery executes observeEquipmentForEnrollment via db.View,
	// and inject a concurrent PutExpected right before observeDiscovery computes obsDigest.
	manager.mu.Lock()
	manager.obsValid = false
	manager.mu.Unlock()

	injected := false
	store.afterObserve = func() {
		if injected {
			return
		}
		injected = true
		p := Default(equipment, card)
		p.Desired.FlightMode = true
		if _, putErr := store.PutExpected(p, 0); putErr != nil {
			t.Errorf("concurrent PutExpected failed: %v", putErr)
		}
	}

	manager.observeDiscovery(factsNoSIM)
	store.afterObserve = nil
	if !injected {
		t.Fatal("expected afterObserve hook to run")
	}

	// Subsequent observeDiscovery / ReconcilePolicies MUST detect that mutationRev advanced
	// after the pre-mutation observation and refresh DiscoveryFor to Baseline=true.
	manager.observeDiscovery(factsNoSIM)
	record, found, err := manager.DiscoveryFor(equipment)
	if err != nil || !found {
		t.Fatalf("DiscoveryFor failed: found=%t err=%v", found, err)
	}
	if !record.Baseline {
		t.Fatalf("TOCTOU poisoned obsDigest cache with stale Baseline=false record: %+v", record)
	}

	// Also verify the needsUpdate (db.Update) path when a second equipment arrives and PutExpected races.
	const equipment2 = "867530900000002"
	factsTwo := []agentmodem.Fact{{EquipmentID: equipment}, {EquipmentID: equipment2}}
	injected2 := false
	store.afterObserve = func() {
		if injected2 {
			return
		}
		injected2 = true
		p := Default(equipment2, card)
		p.Desired.FlightMode = true
		if _, putErr := store.PutExpected(p, 0); putErr != nil {
			t.Errorf("concurrent PutExpected (write path) failed: %v", putErr)
		}
	}
	manager.observeDiscovery(factsTwo)
	store.afterObserve = nil
	if !injected2 {
		t.Fatal("expected afterObserve hook on needsUpdate path")
	}
	manager.observeDiscovery(factsTwo)
	record2, found2, err2 := manager.DiscoveryFor(equipment2)
	if err2 != nil || !found2 || !record2.Baseline {
		t.Fatalf("write-path TOCTOU poisoned obsDigest cache for %s: found=%t record=%+v err=%v",
			equipment2, found2, record2, err2)
	}
}
