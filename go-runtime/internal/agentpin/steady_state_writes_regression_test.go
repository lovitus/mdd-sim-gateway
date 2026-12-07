package agentpin

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	bolt "go.etcd.io/bbolt"
)

func pinStoreTxID(t *testing.T, store *Store) int {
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

func TestSteadyStateRegressionBlockedSIMPINPollsDoNotWriteDisk(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "sim-pin-attempts.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	runtime := &fakePINRuntime{
		result: agentmodem.SIMPINResult{Attempted: true, Ready: false},
		err:    errors.New("incorrect PIN or uncertain outcome"),
	}
	manager, err := NewManager(
		store, runtime, fakeCoordinator{},
		map[string]string{"89010000000000000001": "1234"},
		map[string]string{"89010000000000000001": "revision-1"},
	)
	if err != nil {
		t.Fatal(err)
	}

	// First scan records the durable attempt fence and blocks automatic retry.
	first := []agentmodem.Fact{lockedFact()}
	if err := manager.RecoverPINs(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	if runtime.calls != 1 || first[0].SIM.PINRecovery != "blocked" {
		t.Fatalf("initial recovery calls=%d state=%q", runtime.calls, first[0].SIM.PINRecovery)
	}

	beforeTxID := pinStoreTxID(t, store)

	for i := 0; i < 15; i++ {
		facts := []agentmodem.Fact{lockedFact()}
		if err := manager.RecoverPINs(context.Background(), facts); err != nil {
			t.Fatal(err)
		}
		if facts[0].SIM.PINRecovery != "blocked" || runtime.calls != 1 {
			t.Fatalf("blocked scan retried or lost blocked state: calls=%d state=%q", runtime.calls, facts[0].SIM.PINRecovery)
		}
	}
	if err := store.Clear("89010000000000009999", "revision-absent"); err != nil {
		t.Fatal(err)
	}

	afterTxID := pinStoreTxID(t, store)
	if afterTxID != beforeTxID {
		t.Fatalf("steady-state blocked SIM PIN polls committed redundant bbolt write transactions: txid=%d->%d (delta=%d)",
			beforeTxID, afterTxID, afterTxID-beforeTxID)
	}

	// A new explicit PIN revision must still record, attempt once, and clear upon success.
	runtime.result = agentmodem.SIMPINResult{Attempted: true, Ready: true}
	runtime.err = nil
	manager.SetPIN("89010000000000000001", "5678", "revision-2")
	facts := []agentmodem.Fact{lockedFact()}
	if err := manager.RecoverPINs(context.Background(), facts); err != nil {
		t.Fatal(err)
	}
	if runtime.calls != 2 || facts[0].SIM.PINRecovery != "unlocked" {
		t.Fatalf("updated revision recovery failed: calls=%d state=%q", runtime.calls, facts[0].SIM.PINRecovery)
	}
}
