package agentpolicy

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/recovery"
	bolt "go.etcd.io/bbolt"
)

func policyStoreTxID(t *testing.T, store *Store) int {
	t.Helper()
	var id int
	if err := store.db.View(func(tx *bolt.Tx) error {
		id = tx.ID()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSteadyStateRegressionPolicyReconcileDoesNotWriteDisk(t *testing.T) {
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
				Data:          agentmodem.DataDisconnected,
				SoftwareRadio: agentmodem.RadioOn,
				Guard:         agentmodem.DataGuardFact{State: agentmodem.DataGuardProtected},
			},
		}},
	}
	now := time.Unix(1_700_000_000, 0).UTC()
	manager, err := New(Config{
		Store:       store,
		Runtime:     runtime,
		Coordinator: &lifecycleCoordinator{},
		Recovery:    recovery.Policy{Base: time.Second, Cap: 10 * time.Second},
		Now:         func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Establish initial baseline and first-seen equipment record.
	manager.ReconcilePolicies(context.Background(), nil)
	facts, err := runtime.Probe(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	manager.ReconcilePolicies(context.Background(), facts)

	beforeTxID := policyStoreTxID(t, store)

	// Steady-state 1 Hz polls with empty inventory (reader-only host with modem_enabled=true)
	// and unchanged modem inventory must not commit bbolt write transactions.
	for i := 0; i < 15; i++ {
		now = now.Add(time.Second)
		manager.ReconcilePolicies(context.Background(), nil)
		manager.ReconcilePolicies(context.Background(), facts)
	}
	defaults := InitialDefaults{Authority: "core-fixture", Revision: 1, VoWiFiEnabled: true}
	if _, created, err := store.initializeDiscoveredPolicy(facts[0].EquipmentID, facts[0].SIM.ICCID, defaults); err != nil || created {
		t.Fatalf("baseline equipment unexpectedly initialized policy: created=%t err=%v", created, err)
	}

	afterTxID := policyStoreTxID(t, store)
	if afterTxID != beforeTxID {
		t.Fatalf("steady-state policy reconciliation committed redundant bbolt write transactions: txid=%d->%d (delta=%d)",
			beforeTxID, afterTxID, afterTxID-beforeTxID)
	}

	// Real new equipment discovery and explicit user policy mutation must still persist durably.
	const newcomer = "867530900000099"
	discovered, err := store.ObserveEquipment([]string{facts[0].EquipmentID, newcomer}, nil, now.Add(time.Minute))
	if err != nil || len(discovered) != 2 {
		t.Fatalf("new equipment discovery failed: discovered=%+v err=%v", discovered, err)
	}
	afterDiscoveryTxID := policyStoreTxID(t, store)
	if afterDiscoveryTxID <= afterTxID {
		t.Fatalf("new equipment discovery did not commit: txid=%d->%d", afterTxID, afterDiscoveryTxID)
	}

	flight := true
	resp := manager.Execute(context.Background(), agentlink.ModemPolicyRequest{
		OperationID:          "op-set-flight",
		AttachmentID:         facts[0].AttachmentID,
		EquipmentID:          facts[0].EquipmentID,
		CardID:               facts[0].SIM.ICCID,
		SIMSessionGeneration: facts[0].SIM.SessionGeneration,
		Action:               agentlink.ModemPolicySet,
		ExpectedRevision:     0,
		Patch:                agentlink.ModemPolicyPatch{FlightMode: &flight},
	})
	if resp.Failure != nil || resp.Policy == nil || resp.Policy.Revision != 1 || !resp.Policy.Desired.FlightMode {
		t.Fatalf("policy save failed: %+v", resp)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	persisted, found, err := reopened.Get(facts[0].EquipmentID, facts[0].SIM.ICCID)
	if err != nil || !found || persisted.Revision != 1 || !persisted.Desired.FlightMode {
		t.Fatalf("persisted=%+v found=%t err=%v", persisted, found, err)
	}
}
