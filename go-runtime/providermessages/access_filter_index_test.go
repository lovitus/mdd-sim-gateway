package providermessages

import (
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestAudit2A_L4_SubmittedOwnerIndexAndLegacyBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := OpenStore(path, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 26, 15, 0, 0, 0, time.UTC)

	// 1. Member A submits SMS (with PrincipalID) + delivery receipt arrives later (without PrincipalID).
	if _, _, err := store.Accept(Event{
		SchemaVersion: SchemaVersion, EventID: "sub-a-1", LineID: "line-1",
		ProviderID: "vowifi", ProcessGeneration: "gen-1", Kind: KindSubmitted,
		ObservedAt: now, MessageID: "msg-a-1", Part: 1, RPMR: 1, Recipient: "+14155550101", Body: "Hello A",
		PrincipalID: "usr-a",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Accept(Event{
		SchemaVersion: SchemaVersion, EventID: "dlv-a-1", LineID: "line-1",
		ProviderID: "vowifi", ProcessGeneration: "gen-1", Kind: KindDelivery,
		ObservedAt: now.Add(time.Second), MessageID: "msg-a-1", Part: 1, RPMR: 1, State: "delivered",
	}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	// Member B submits SMS + delivery receipt.
	if _, _, err := store.Accept(Event{
		SchemaVersion: SchemaVersion, EventID: "sub-b-1", LineID: "line-1",
		ProviderID: "vowifi", ProcessGeneration: "gen-1", Kind: KindSubmitted,
		ObservedAt: now.Add(2 * time.Second), MessageID: "msg-b-1", Part: 1, RPMR: 2, Recipient: "+14155550102", Body: "Hello B",
		PrincipalID: "usr-b",
	}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Accept(Event{
		SchemaVersion: SchemaVersion, EventID: "dlv-b-1", LineID: "line-1",
		ProviderID: "vowifi", ProcessGeneration: "gen-1", Kind: KindDelivery,
		ObservedAt: now.Add(3 * time.Second), MessageID: "msg-b-1", Part: 1, RPMR: 2, State: "delivered",
	}, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}

	filterA := &AccessFilter{
		PrincipalID: "usr-a",
		Lines:       map[string]LineAccess{"line-1": {ReadReceivedSMS: false, ViewHistory: "own_only"}},
	}
	checkVisible := func(s *Store, label string) {
		t.Helper()
		recs, err := s.ListFiltered("line-1", "vowifi", 50, filterA)
		if err != nil {
			t.Fatalf("%s ListFiltered: %v", label, err)
		}
		if len(recs) != 2 {
			t.Fatalf("%s expected 2 records (sub-a-1 + dlv-a-1), got %d: %+v", label, len(recs), recs)
		}
		for _, r := range recs {
			if r.MessageID != "msg-a-1" {
				t.Fatalf("%s leaked another principal's message: %+v", label, r)
			}
		}
	}
	checkVisible(store, "indexed-live")

	// 2. Simulate legacy DB upgrade: wipe submitted_owner_idx_v1 bucket & marker, close, reopen -> one-time backfill restores O(1) index!
	if err := store.db.Update(func(tx *bolt.Tx) error {
		if err := tx.DeleteBucket(bucketIndexSubmittedOwner); err != nil {
			return err
		}
		return tx.Bucket(bucketMeta).Delete(keySubmittedOwnerVersion)
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := OpenStore(path, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	checkVisible(reopened, "after-backfill")
}
