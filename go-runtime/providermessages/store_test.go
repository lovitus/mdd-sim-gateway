package providermessages

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestStorePersistsAndDeduplicatesExactProviderEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	event := validEvent()
	if _, stored, err := store.Accept(event, time.Now()); err != nil || !stored {
		t.Fatalf("first Accept() stored=%v err=%v", stored, err)
	}
	if _, stored, err := store.Accept(event, time.Now().Add(time.Second)); err != nil || stored {
		t.Fatalf("duplicate Accept() stored=%v err=%v", stored, err)
	}
	adopted := event
	adopted.ProcessGeneration = "generation-2"
	if _, stored, err := store.Accept(adopted, time.Now().Add(2*time.Second)); err != nil || stored {
		t.Fatalf("adopted retry Accept() stored=%v err=%v", stored, err)
	}
	conflict := event
	conflict.Body = "different"
	if _, _, err := store.Accept(conflict, time.Now()); err != ErrConflict {
		t.Fatalf("conflicting Accept() err=%v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	records, err := reopened.List("line-1", 10)
	if err != nil || len(records) != 1 || records[0].Body != "hello" {
		t.Fatalf("List()=%+v err=%v", records, err)
	}
}

func TestMessageTransportFilteringAndHistoryDeletionKeepReplayReceipt(t *testing.T) {
	store := openStoreForCellularTest(t)
	now := time.Now().UTC()
	vowifi := validEvent()
	vowifi.EventID, vowifi.Sender = "vowifi-message", "+44111"
	cellular := validEvent()
	cellular.EventID, cellular.ProviderID, cellular.ProcessGeneration, cellular.Sender =
		"cellular-"+strings.Repeat("a", 64), "cellular", "agent-generation", "+44222"
	if _, stored, err := store.Accept(vowifi, now); err != nil || !stored {
		t.Fatalf("VoWiFi accept stored=%t err=%v", stored, err)
	}
	if _, stored, err := store.Accept(cellular, now.Add(time.Second)); err != nil || !stored {
		t.Fatalf("cellular accept stored=%t err=%v", stored, err)
	}
	cellularOnly, err := store.ListTransport("line-1", "cellular", 10)
	if err != nil || len(cellularOnly) != 1 || cellularOnly[0].Transport != "cellular" || cellularOnly[0].Sender != "+44222" {
		t.Fatalf("cellular records=%+v err=%v", cellularOnly, err)
	}
	deleted, err := store.DeleteHistory("line-1", "cellular", "+44222", nil, false)
	if err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	if records, _ := store.List("line-1", 10); len(records) != 1 || records[0].EventID != vowifi.EventID {
		t.Fatalf("remaining records=%+v", records)
	}
	if _, stored, err := store.Accept(cellular, now.Add(2*time.Second)); err != nil || stored {
		t.Fatalf("deleted history replayed stored=%t err=%v", stored, err)
	}
	if records, _ := store.ListTransport("line-1", "cellular", 10); len(records) != 0 {
		t.Fatalf("deleted cellular history reappeared=%+v", records)
	}
}

func TestPurgeLineErasesPayloadButKeepsReplayTombstone(t *testing.T) {
	store := openStoreForCellularTest(t)
	now := time.Now().UTC()
	event := validEvent()
	if _, stored, err := store.AcceptWithNotification(event, "8944100000000000001", now); err != nil || !stored {
		t.Fatalf("accept stored=%t err=%v", stored, err)
	}
	if err := store.PurgeLine(event.LineID); err != nil {
		t.Fatal(err)
	}
	if records, _ := store.List(event.LineID, 10); len(records) != 0 {
		t.Fatalf("purged records=%+v", records)
	}
	if sources, _ := store.PendingNotificationSources(10); len(sources) != 0 {
		t.Fatalf("purged notification payload=%+v", sources)
	}
	if err := store.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketIDs).Stats().KeyN != 0 {
			t.Fatal("full-event deduplication value remains after purge")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, stored, err := store.Accept(event, now.Add(time.Second)); err == nil || stored {
		t.Fatalf("purged line accepted replay stored=%t err=%v", stored, err)
	}
}

func TestRetainLineKeepsHistoryButDropsNotificationPayload(t *testing.T) {
	store := openStoreForCellularTest(t)
	now := time.Now().UTC()
	event := validEvent()
	if _, stored, err := store.AcceptWithNotification(event, "8944100000000000001", now); err != nil || !stored {
		t.Fatalf("accept stored=%t err=%v", stored, err)
	}
	if err := store.RetainLine(event.LineID); err != nil {
		t.Fatal(err)
	}
	if records, _ := store.List(event.LineID, 10); len(records) != 1 {
		t.Fatalf("retained records=%+v", records)
	}
	if sources, _ := store.PendingNotificationSources(10); len(sources) != 0 {
		t.Fatalf("retained notification payload=%+v", sources)
	}
	event.EventID = "late-retained-event"
	if _, _, err := store.Accept(event, now.Add(time.Second)); err == nil {
		t.Fatal("retired line accepted a late message")
	}
}

func TestOnlyRealtimeProviderIngressCreatesNotificationSource(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Unix(1_800_000_000, 0).UTC()
	cellularInventory := validEvent()
	cellularInventory.EventID = "cellular-old-inventory"
	if _, stored, err := store.Accept(cellularInventory, now); err != nil || !stored {
		t.Fatalf("cellular inventory stored=%t err=%v", stored, err)
	}
	if sources, err := store.PendingNotificationSources(10); err != nil || len(sources) != 0 {
		t.Fatalf("old cellular inventory produced notification sources=%+v err=%v", sources, err)
	}
	realtime := validEvent()
	realtime.EventID = "vowifi-realtime"
	if _, stored, err := store.AcceptWithNotification(realtime, "8944100000000000001", now.Add(time.Second)); err != nil || !stored {
		t.Fatalf("provider ingress stored=%t err=%v", stored, err)
	}
	sources, err := store.PendingNotificationSources(10)
	if err != nil || len(sources) != 1 || sources[0].Transport != "vowifi" || sources[0].Body != "hello" ||
		sources[0].CardID != "8944100000000000001" {
		t.Fatalf("sources=%+v err=%v", sources, err)
	}
	if _, stored, err := store.AcceptWithNotification(realtime, "8944100000000000001", now.Add(2*time.Second)); err != nil || stored {
		t.Fatalf("duplicate provider ingress stored=%t err=%v", stored, err)
	}
	if sources, _ := store.PendingNotificationSources(10); len(sources) != 1 {
		t.Fatalf("duplicate source count=%d", len(sources))
	}
	if err := store.AckNotificationSource(sources[0].SourceID); err != nil {
		t.Fatal(err)
	}
	if sources, _ := store.PendingNotificationSources(10); len(sources) != 0 {
		t.Fatalf("acked source remained=%+v", sources)
	}
	emptyBody := validEvent()
	emptyBody.EventID, emptyBody.MessageID, emptyBody.Body = "vowifi-empty-body", "binary-message", ""
	if _, stored, err := store.AcceptWithNotification(emptyBody, "8944100000000000001", now.Add(3*time.Second)); err != nil || !stored {
		t.Fatalf("empty-body received fact stored=%t err=%v", stored, err)
	}
	if sources, err := store.PendingNotificationSources(10); err != nil || len(sources) != 1 || sources[0].Body != "" {
		t.Fatalf("empty-body sources=%+v err=%v", sources, err)
	}
}

func TestCellularNotificationOutboxIsRollbackAdditive(t *testing.T) {
	store := openStoreForCellularTest(t)
	now := time.Now().UTC()
	event := Event{SchemaVersion: SchemaVersion, EventID: "cellular-" + strings.Repeat("a", 64),
		LineID: "line-1", ProviderID: "cellular", ProcessGeneration: "agent-generation-1",
		Kind: KindReceived, ObservedAt: now, MessageID: strings.Repeat("a", 64), Sender: "+44123", Body: "hello"}
	if _, _, err := store.AcceptWithNotificationTransport(event, "8985200000000000001", "cellular", now); err != nil {
		t.Fatal(err)
	}
	if err := store.db.View(func(tx *bolt.Tx) error {
		if stats := tx.Bucket(bucketNotify).Stats(); stats.KeyN != 0 {
			t.Fatalf("cellular source polluted legacy VoWiFi bucket: keys=%d", stats.KeyN)
		}
		if stats := tx.Bucket(bucketCellularNotify).Stats(); stats.KeyN != 1 {
			t.Fatalf("cellular source keys=%d", stats.KeyN)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	sources, err := store.PendingNotificationSources(10)
	if err != nil || len(sources) != 1 {
		t.Fatalf("sources=%+v err=%v", sources, err)
	}
	if err := store.AckNotificationSource(sources[0].SourceID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AcceptWithNotificationTransport(event, "8985200000000000001", "cellular", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if replay, _ := store.PendingNotificationSources(10); len(replay) != 0 {
		t.Fatalf("acked cellular notification was recreated: %+v", replay)
	}
}

func openStoreForCellularTest(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestMessageStoreAddsOutboxWithoutChangingRollbackCompatibleSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	legacyEvent := validEvent()
	legacyRecord, _ := json.Marshal(Record{Event: legacyEvent, ReceivedAt: time.Unix(1_800_000_000, 0).UTC()})
	legacyValues := map[string][]byte{
		string(bucketRecords): legacyRecord, string(bucketIDs): []byte("legacy-id"), string(bucketLinks): []byte("legacy-link"),
	}
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketMeta, bucketRecords, bucketIDs, bucketLinks} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		var schema [8]byte
		binary.BigEndian.PutUint64(schema[:], storeSchemaVersion)
		if err := tx.Bucket(bucketMeta).Put(keySchema, schema[:]); err != nil {
			return err
		}
		for bucket, value := range legacyValues {
			if err := tx.Bucket([]byte(bucket)).Put([]byte("sentinel"), value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if sources, err := store.PendingNotificationSources(10); err != nil || len(sources) != 0 {
		t.Fatalf("migration backfilled history sources=%+v err=%v", sources, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode=%v err=%v", info.Mode(), err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer legacy.Close()
	if err := legacy.View(func(tx *bolt.Tx) error {
		schema := tx.Bucket(bucketMeta).Get(keySchema)
		if len(schema) != 8 || binary.BigEndian.Uint64(schema) != storeSchemaVersion {
			t.Fatal("new Core changed the schema version seen by the old Core")
		}
		for bucket, value := range legacyValues {
			if actual := tx.Bucket([]byte(bucket)).Get([]byte("sentinel")); !bytes.Equal(actual, value) {
				t.Fatalf("bucket %s changed", bucket)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEventValidationKeepsReadinessSeparateFromBusinessEvidence(t *testing.T) {
	event := validEvent()
	event.Kind = KindDelivery
	event.Sender, event.Body = "", ""
	event.State, event.CallID = "delivered", "sip-call"
	if err := event.Validate(); err != nil {
		t.Fatal(err)
	}
	event.CallID, event.InReplyTo, event.RPMR = "", "", 0
	if err := event.Validate(); err == nil {
		t.Fatal("uncorrelated delivery report was accepted")
	}
}

func TestStoreDurablyCorrelatesDeliveryAfterProviderGenerationChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.db")
	store, err := OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	submitted := validEvent()
	submitted.EventID, submitted.Kind, submitted.MessageID = "old:submitted:message-1:1", KindSubmitted, "message-1"
	submitted.Part, submitted.Sender, submitted.Recipient, submitted.Body = 1, "", "+200", ""
	submitted.CallID = "carrier-call-1"
	if _, _, err := store.Accept(submitted, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	delivery := validEvent()
	delivery.EventID, delivery.Kind, delivery.ProcessGeneration = "new:delivery:report-1:1", KindDelivery, "new"
	delivery.Sender, delivery.Body, delivery.State, delivery.InReplyTo = "", "", "delivered", "carrier-call-1"
	record, _, err := store.Accept(delivery, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if record.MessageID != "message-1" || record.Part != 1 {
		t.Fatalf("correlated delivery=%+v", record)
	}
}

func TestDeliveryCorrelationIsScopedByTransport(t *testing.T) {
	store := openStoreForCellularTest(t)
	now := time.Now().UTC()
	makeSubmitted := func(transport, messageID string) Event {
		event := validEvent()
		event.EventID, event.Kind, event.MessageID = transport+"-submitted", KindSubmitted, messageID
		event.Part, event.Sender, event.Recipient, event.Body = 1, "", "+200", ""
		event.CallID, event.RPMR = "shared-call", 7
		if transport == "cellular" {
			event.ProviderID = "cellular"
		}
		return event
	}
	for _, submitted := range []Event{makeSubmitted("vowifi", "message-vowifi"), makeSubmitted("cellular", "message-cellular")} {
		if _, _, err := store.Accept(submitted, now); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct{ transport, messageID string }{{"vowifi", "message-vowifi"}, {"cellular", "message-cellular"}} {
		delivery := validEvent()
		delivery.EventID, delivery.Kind, delivery.Sender, delivery.Body = test.transport+"-delivery", KindDelivery, "", ""
		delivery.State, delivery.InReplyTo, delivery.RPMR = "delivered", "shared-call", 7
		if test.transport == "cellular" {
			delivery.ProviderID = "cellular"
		}
		record, _, err := store.Accept(delivery, now.Add(time.Second))
		if err != nil || record.MessageID != test.messageID {
			t.Fatalf("transport=%s record=%+v err=%v", test.transport, record, err)
		}
	}
}

func TestStoreEnrichesDeliveryThatArrivedBeforeSubmission(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	delivery := validEvent()
	delivery.EventID, delivery.Kind, delivery.Sender, delivery.Body = "delivery:first", KindDelivery, "", ""
	delivery.State, delivery.InReplyTo = "delivered", "carrier-call-late"
	if _, _, err := store.Accept(delivery, time.Now()); err != nil {
		t.Fatal(err)
	}
	submitted := validEvent()
	submitted.EventID, submitted.Kind, submitted.MessageID = "submitted:later", KindSubmitted, "message-late"
	submitted.Part, submitted.Sender, submitted.Recipient, submitted.Body = 1, "", "+200", ""
	submitted.CallID = "carrier-call-late"
	if _, _, err := store.Accept(submitted, time.Now()); err != nil {
		t.Fatal(err)
	}
	// A carrier retransmission remains an exact retry even though the query
	// projection can now enrich it with the later correlation.
	if _, stored, err := store.Accept(delivery, time.Now()); err != nil || stored {
		t.Fatalf("duplicate delivery stored=%v err=%v", stored, err)
	}
	records, err := store.List("line-1", 10)
	if err != nil {
		t.Fatal(err)
	}
	var enriched Record
	for _, record := range records {
		if record.Kind == KindDelivery {
			enriched = record
		}
	}
	if enriched.MessageID != "message-late" || enriched.Part != 1 {
		t.Fatalf("enriched delivery=%+v", enriched)
	}
}

func TestAckedVoWiFiNotificationTombstoneBlocksDuplicateReEnqueueAndScrubsPII(t *testing.T) {
	store := openStoreForCellularTest(t)
	t0 := time.Date(2026, 9, 26, 18, 25, 38, 599463024, time.UTC)
	event := validEvent()
	event.EventID = "sip-call:duplicate-carrier-sms"
	event.ObservedAt = t0
	if _, stored, err := store.AcceptWithNotification(event, "8944100000000000001", t0); err != nil || !stored {
		t.Fatalf("initial AcceptWithNotification stored=%t err=%v", stored, err)
	}
	sources, err := store.PendingNotificationSources(10)
	if err != nil || len(sources) != 1 {
		t.Fatalf("initial pending sources=%+v err=%v", sources, err)
	}
	sourceID := sources[0].SourceID
	if err := store.AckNotificationSource(sourceID); err != nil {
		t.Fatal(err)
	}
	if err := store.db.View(func(tx *bolt.Tx) error {
		wire := tx.Bucket(bucketNotify).Get([]byte(sourceID))
		if wire == nil {
			t.Fatal("acked VoWiFi source deleted instead of retaining scrubbed tombstone")
		}
		var storedSource NotificationSource
		if err := json.Unmarshal(wire, &storedSource); err != nil || !storedSource.Acked ||
			storedSource.CardID != "" || storedSource.Sender != "" || storedSource.Body != "" {
			t.Fatalf("tombstone not scrubbed: %+v err=%v", storedSource, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Duplicate carrier delivery 80s later must not re-create an unacked source with a drifted ReceivedAt.
	if _, stored, err := store.AcceptWithNotification(event, "8944100000000000001", t0.Add(80*time.Second)); err != nil || stored {
		t.Fatalf("duplicate AcceptWithNotification stored=%t err=%v", stored, err)
	}
	if replay, err := store.PendingNotificationSources(10); err != nil || len(replay) != 0 {
		t.Fatalf("acked VoWiFi notification re-enqueued on duplicate delivery: %+v err=%v", replay, err)
	}
	// Even if a pre-upgrade DB had no tombstone in bucketNotify, an already-recorded VoWiFi event_id must not re-enqueue.
	if err := store.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketNotify).Delete([]byte(sourceID))
	}); err != nil {
		t.Fatal(err)
	}
	if _, stored, err := store.AcceptWithNotification(event, "8944100000000000001", t0.Add(90*time.Second)); err != nil || stored {
		t.Fatalf("pre-upgrade duplicate AcceptWithNotification stored=%t err=%v", stored, err)
	}
	if replay, err := store.PendingNotificationSources(10); err != nil || len(replay) != 0 {
		t.Fatalf("already-recorded VoWiFi event_id re-enqueued notification: %+v err=%v", replay, err)
	}
}

func TestPendingNotificationSourcesIsolatesCorruptRowAndValidatesBounds(t *testing.T) {
	store := openStoreForCellularTest(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	vowifi := validEvent()
	vowifi.EventID = "vowifi-healthy"
	if _, _, err := store.AcceptWithNotification(vowifi, "8944100000000000001", now); err != nil {
		t.Fatal(err)
	}
	cellular := validEvent()
	cellular.EventID, cellular.ProviderID, cellular.ProcessGeneration = "cellular-"+strings.Repeat("b", 64), "cellular", "gen-1"
	if _, _, err := store.AcceptWithNotificationTransport(cellular, "8985200000000000001", "cellular", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketNotify).Put([]byte("000-corrupt-row"), []byte("{not-json"))
	}); err != nil {
		t.Fatal(err)
	}
	sources, err := store.PendingNotificationSources(10)
	if err == nil || len(sources) != 2 {
		t.Fatalf("corrupt row blocked healthy sources: len=%d sources=%+v err=%v", len(sources), sources, err)
	}
	tooLongLine := validEvent()
	tooLongLine.LineID = strings.Repeat("l", 129)
	if err := tooLongLine.Validate(); err == nil {
		t.Fatal("LineID > 128 bytes unexpectedly passed providermessages validation")
	}
	tooLongSender := validEvent()
	tooLongSender.Sender = "+" + strings.Repeat("1", 512)
	if err := tooLongSender.Validate(); err == nil {
		t.Fatal("Sender > 512 bytes unexpectedly passed providermessages validation")
	}
}

func validEvent() Event {
	return Event{
		SchemaVersion: SchemaVersion, EventID: "sip-call:1", LineID: "line-1",
		ProviderID: "provider-1", ProcessGeneration: "generation-1", Kind: KindReceived,
		ObservedAt: time.Now(), Sender: "+100", Recipient: "+200", Body: "hello",
	}
}

func TestIndexedQueriesAndLargeStorePagination(t *testing.T) {
	store := openStoreForCellularTest(t)
	store.db.NoSync = true
	base := time.Unix(1_800_500_000, 0).UTC()

	const total = 10000
	for i := 0; i < total; i++ {
		ev := validEvent()
		ev.EventID = fmt.Sprintf("bulk-%05d", i)
		ev.ObservedAt = base.Add(time.Duration(i) * time.Second)
		if i%2 == 0 {
			ev.LineID = "line-a"
			ev.Sender = fmt.Sprintf("peer-%d", i%5)
		} else {
			ev.LineID = "line-b"
			ev.ProviderID = "cellular"
			ev.Sender = fmt.Sprintf("cell-%d", i%3)
		}
		if _, stored, err := store.Accept(ev, ev.ObservedAt); err != nil || !stored {
			t.Fatalf("Accept %d stored=%v err=%v", i, stored, err)
		}
	}

	// Find & FindEvent
	queryStart := time.Now()
	rec, found, err := store.Find("line-a", "provider-1", "bulk-01234")
	if err != nil || !found || rec.EventID != "bulk-01234" {
		t.Fatalf("Find=%+v found=%v err=%v", rec, found, err)
	}
	rec2, found2, err := store.FindEvent("line-b", "bulk-09999")
	if err != nil || !found2 || rec2.EventID != "bulk-09999" {
		t.Fatalf("FindEvent=%+v found=%v err=%v", rec2, found2, err)
	}

	// ListTransport
	listed, err := store.ListTransport("line-a", "vowifi", 25)
	if err != nil || len(listed) != 25 || listed[24].EventID != "bulk-09998" {
		t.Fatalf("ListTransport len=%d err=%v", len(listed), err)
	}

	// Window
	win, err := store.Window("line-a", base.Add(100*time.Second), base.Add(110*time.Second), 50)
	if err != nil || len(win) != 6 {
		t.Fatalf("Window len=%d err=%v", len(win), err)
	}

	// Conversations & AllConversations
	threads, err := store.Conversations("line-a", "vowifi")
	if err != nil || len(threads) != 5 {
		t.Fatalf("Conversations len=%d err=%v", len(threads), err)
	}
	allThreads, err := store.AllConversations()
	if err != nil || len(allThreads) != 8 {
		t.Fatalf("AllConversations len=%d err=%v", len(allThreads), err)
	}

	// MessagePage with peer != "" and peer == ""
	p1, err := store.MessagePage("line-a", "vowifi", "peer-0", "", 100)
	if err != nil || len(p1.Messages) != 100 || p1.NextBefore == "" {
		t.Fatalf("MessagePage peer-0 len=%d next=%q err=%v", len(p1.Messages), p1.NextBefore, err)
	}
	pAll, err := store.MessagePage("line-a", "vowifi", "", "", 500)
	if err != nil || len(pAll.Messages) != 500 || pAll.NextBefore == "" {
		t.Fatalf("MessagePage empty peer len=%d next=%q err=%v", len(pAll.Messages), pAll.NextBefore, err)
	}
	if elapsed := time.Since(queryStart); elapsed > 2*time.Second {
		t.Fatalf("indexed 10k queries took %v, expected < 2s", elapsed)
	}

	// PurgeLine removes only line-b, preserving line-a.
	if err := store.PurgeLine("line-b"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Find("line-b", "cellular", "bulk-09999"); err != nil || found {
		t.Fatalf("purged record still found=%v err=%v", found, err)
	}
	if threads, err := store.Conversations("line-a", "vowifi"); err != nil || len(threads) != 5 {
		t.Fatalf("line-a threads affected by line-b purge: %+v err=%v", threads, err)
	}
}

func TestLegacyStoreBackfillsIndexesSkippingSentinelEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-backfill.db")
	db, err := bolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1_800_600_000, 0).UTC()
	sub := Event{
		SchemaVersion: SchemaVersion, EventID: "legacy-sub-1", LineID: "line-1",
		ProviderID: "provider-1", ProcessGeneration: "gen-1", Kind: KindSubmitted,
		ObservedAt: at, MessageID: "legacy-msg-1", Part: 1, Recipient: "+441234", CallID: "legacy-call-1",
	}
	del := Event{
		SchemaVersion: SchemaVersion, EventID: "legacy-del-1", LineID: "line-1",
		ProviderID: "provider-1", ProcessGeneration: "gen-1", Kind: KindDelivery,
		ObservedAt: at.Add(time.Second), State: "delivered", InReplyTo: "legacy-call-1",
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketMeta, bucketRecords, bucketIDs, bucketLinks} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		var schema [8]byte
		binary.BigEndian.PutUint64(schema[:], storeSchemaVersion)
		if err := tx.Bucket(bucketMeta).Put(keySchema, schema[:]); err != nil {
			return err
		}
		var k1, k2, kSentinel [8]byte
		binary.BigEndian.PutUint64(k1[:], 1)
		binary.BigEndian.PutUint64(k2[:], 2)
		binary.BigEndian.PutUint64(kSentinel[:], 3)
		b1, _ := json.Marshal(Record{Event: del, Transport: "vowifi", ReceivedAt: at})
		b2, _ := json.Marshal(Record{Event: sub, Transport: "vowifi", ReceivedAt: at.Add(time.Second)})
		if err := tx.Bucket(bucketRecords).Put(k1[:], b1); err != nil {
			return err
		}
		if err := tx.Bucket(bucketRecords).Put(k2[:], b2); err != nil {
			return err
		}
		if err := tx.Bucket(bucketRecords).Put(kSentinel[:], []byte("sentinel")); err != nil {
			return err
		}
		if err := tx.Bucket(bucketRecords).Put([]byte("sentinel"), []byte("not-json")); err != nil {
			return err
		}
		if err := tx.Bucket(bucketRecords).SetSequence(10); err != nil {
			return err
		}
		linkWire, _ := json.Marshal(deliveryLink{MessageID: "legacy-msg-1", Part: 1})
		return tx.Bucket(bucketLinks).Put([]byte("line-1\x00vowifi\x00call:legacy-call-1"), linkWire)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	threads, err := store.Conversations("line-1", "vowifi")
	if err != nil || len(threads) != 1 || threads[0].Peer != "+441234" || threads[0].Count != 2 {
		t.Fatalf("backfilled Conversations=%+v err=%v", threads, err)
	}
	page, err := store.MessagePage("line-1", "vowifi", "+441234", "", 10)
	if err != nil || len(page.Messages) != 2 {
		t.Fatalf("backfilled MessagePage=%+v err=%v", page, err)
	}
	rec, found, err := store.Find("line-1", "provider-1", "legacy-sub-1")
	if err != nil || !found || rec.MessageID != "legacy-msg-1" {
		t.Fatalf("backfilled Find=%+v found=%v err=%v", rec, found, err)
	}
	if err := store.db.View(func(tx *bolt.Tx) error {
		if !bytes.Equal(tx.Bucket(bucketRecords).Get([]byte("sentinel")), []byte("not-json")) {
			t.Fatal("non-8-byte sentinel overwritten")
		}
		var kSentinel [8]byte
		binary.BigEndian.PutUint64(kSentinel[:], 3)
		if !bytes.Equal(tx.Bucket(bucketRecords).Get(kSentinel[:]), []byte("sentinel")) {
			t.Fatal("8-byte sentinel overwritten")
		}
		if !bytes.Equal(tx.Bucket(bucketMeta).Get(keyIndexesVersion), indexesVersion) {
			t.Fatal("indexes_version not persisted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Reopen a second time: indexes remain intact.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if threads, err := reopened.Conversations("line-1", "vowifi"); err != nil || len(threads) != 1 || threads[0].Count != 2 {
		t.Fatalf("reopened Conversations=%+v err=%v", threads, err)
	}
}

func TestSetOnChangeFiresOnlyOnMutatedCommitsOutsideTransaction(t *testing.T) {
	store := openStoreForCellularTest(t)
	var calls atomic.Int64
	var readInsideCallbackOK atomic.Bool
	store.SetOnChange(func() {
		calls.Add(1)
		// Prove callback runs outside db.Update (can safely open a View/read without deadlock).
		if _, err := store.List("", 10); err == nil {
			readInsideCallbackOK.Store(true)
		}
	})

	now := time.Unix(1_800_700_000, 0).UTC()
	ev := validEvent()
	// 1. New Accept mutates -> 1
	if _, stored, err := store.Accept(ev, now); err != nil || !stored {
		t.Fatalf("Accept stored=%v err=%v", stored, err)
	}
	if calls.Load() != 1 || !readInsideCallbackOK.Load() {
		t.Fatalf("after first Accept calls=%d readOK=%v", calls.Load(), readInsideCallbackOK.Load())
	}

	// 2. Duplicate Accept does not mutate -> still 1
	if _, stored, err := store.Accept(ev, now.Add(time.Second)); err != nil || stored {
		t.Fatalf("duplicate Accept stored=%v err=%v", stored, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("duplicate Accept fired onChange: calls=%d", calls.Load())
	}

	// 3. Conflicting Accept returns ErrConflict -> still 1
	conflict := ev
	conflict.Body = "conflict-body"
	if _, _, err := store.Accept(conflict, now.Add(2*time.Second)); err != ErrConflict {
		t.Fatalf("conflict err=%v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("conflicting Accept fired onChange: calls=%d", calls.Load())
	}

	// 4. DeleteHistory with 0 matches -> still 1
	if deleted, err := store.DeleteHistory("line-1", "vowifi", "nonexistent", nil, false); err != nil || deleted != 0 {
		t.Fatalf("empty DeleteHistory deleted=%d err=%v", deleted, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("no-op DeleteHistory fired onChange: calls=%d", calls.Load())
	}

	// 5. DeleteHistory matching 1 record -> 2
	if deleted, err := store.DeleteHistory("line-1", "vowifi", ev.Sender, nil, false); err != nil || deleted != 1 {
		t.Fatalf("DeleteHistory deleted=%d err=%v", deleted, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("DeleteHistory did not fire onChange: calls=%d", calls.Load())
	}

	// 6. RetainLine first time mutates -> 3; second time is no-op -> still 3
	if err := store.RetainLine("line-1"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("RetainLine did not fire onChange: calls=%d", calls.Load())
	}
	if err := store.RetainLine("line-1"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("repeat RetainLine fired onChange: calls=%d", calls.Load())
	}

	// 7. PurgeLine on new line -> 4; repeat PurgeLine -> still 4
	ev2 := validEvent()
	ev2.LineID, ev2.EventID = "line-2", "evt-line-2"
	if _, _, err := store.Accept(ev2, now); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 4 {
		t.Fatalf("Accept line-2 calls=%d", calls.Load())
	}
	if err := store.PurgeLine("line-2"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 5 {
		t.Fatalf("PurgeLine did not fire onChange: calls=%d", calls.Load())
	}
	if err := store.PurgeLine("line-2"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 5 {
		t.Fatalf("repeat PurgeLine fired onChange: calls=%d", calls.Load())
	}
}
