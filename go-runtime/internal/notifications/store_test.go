package notifications

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestStoreFreezesTargetsAndCancelsOnlyPendingOnConfigChange(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	config := enableWebhook(t, store, now)
	event, deliveries, created, err := store.Intake(Event{
		SourceID: "source-sms-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "hello", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil || !created || len(deliveries) != 1 || event.Targets[0] != ChannelWebhook {
		t.Fatalf("event=%+v deliveries=%+v created=%t err=%v", event, deliveries, created, err)
	}
	if _, replay, created, err := store.Intake(Event{
		SourceID: "source-sms-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "hello", Peer: "+100", OccurredAt: now,
	}, now); err != nil || created || len(replay) != 1 {
		t.Fatalf("replay=%+v created=%t err=%v", replay, created, err)
	}
	if _, _, _, err := store.Intake(Event{
		SourceID: "source-sms-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "different", Peer: "+100", OccurredAt: now,
	}, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed source replay err=%v", err)
	}
	if _, _, created, err := store.Intake(Event{
		SourceID: "source-sms-1", Type: EventIncomingSMS, LineID: "line-1", LineName: "Renamed line",
		CardID: "12345678", MSISDN: "+1999", Transport: "vowifi", Title: "Renamed title",
		Text: "hello", Peer: "+100", OccurredAt: now,
	}, now); err != nil || created {
		t.Fatalf("catalog enrichment changed source identity: created=%t err=%v", created, err)
	}
	if _, _, _, err := store.Intake(Event{
		SourceID: "source-sms-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "87654321",
		Transport: "vowifi", Title: "SMS", Text: "hello", Peer: "+100", OccurredAt: now,
	}, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("changed source CardID err=%v", err)
	}
	claimed, _, _, ok, err := store.Claim(deliveries[0].DeliveryID, now)
	if err != nil || !ok || claimed.State != DeliverySending {
		t.Fatalf("claimed=%+v ok=%t err=%v", claimed, ok, err)
	}
	config.Webhook.Enabled = false
	if _, changed, err := store.PutConfigExpected(config.Revision, config, now.Add(time.Second)); err != nil || !changed {
		t.Fatalf("config changed=%t err=%v", changed, err)
	}
	history, err := store.Deliveries(10)
	if err != nil || len(history) != 1 || history[0].State != DeliverySending {
		t.Fatalf("sending delivery was rewritten on config change: %+v err=%v", history, err)
	}
	if _, err := store.Complete(claimed.DeliveryID, DeliveryUncertain,
		"notification_config_changed_after_write", 0, time.Time{}, now.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestPurgeLineRejectsSendingAndErasesPendingPayload(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Now().UTC()
	enableWebhook(t, store, now)
	_, deliveries, _, err := store.Intake(Event{SourceID: "purge-source", Type: EventIncomingSMS,
		LineID: "line-purge", CardID: "12345678", Transport: "vowifi", Title: "SMS", Text: "secret",
		Peer: "+100", OccurredAt: now}, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.PurgeLine("line-purge"); err != nil {
		t.Fatal(err)
	}
	if history, _ := store.Deliveries(10); len(history) != 0 {
		t.Fatalf("purged delivery history=%+v", history)
	}
	if _, _, _, err := store.Intake(Event{SourceID: "purge-late", Type: EventIncomingSMS,
		LineID: "line-purge", CardID: "12345678", Transport: "vowifi", Title: "SMS", Text: "late",
		Peer: "+100", OccurredAt: now.Add(time.Second)}, now.Add(time.Second)); err == nil {
		t.Fatal("purged line accepted a late notification")
	}
	_, deliveries, _, err = store.Intake(Event{SourceID: "sending-source", Type: EventIncomingSMS,
		LineID: "line-sending", CardID: "12345678", Transport: "vowifi", Title: "SMS", Text: "secret",
		Peer: "+100", OccurredAt: now.Add(time.Second)}, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, claimed, err := store.Claim(deliveries[0].DeliveryID, now.Add(time.Second)); err != nil || !claimed {
		t.Fatalf("claim=%t err=%v", claimed, err)
	}
	if err := store.PurgeLine("line-sending"); err == nil {
		t.Fatal("sending notification was purged")
	}
}

func TestStoreRecoversSendingAsUncertainAndClearsSensitivePayload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notifications.db")
	store, err := Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("notification store mode=%v", info.Mode())
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	_, deliveries, _, err := store.Intake(Event{SourceID: "source-call-1", Type: EventIncomingCall,
		LineID: "line-1", LineName: "Private line", CardID: "8944100000000000001", MSISDN: "+44999",
		Transport: "vowifi", Title: "Call", Peer: "+441", OccurredAt: now}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, claimed, err := store.Claim(deliveries[0].DeliveryID, now); err != nil || !claimed {
		t.Fatalf("claimed=%t err=%v", claimed, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	history, err := store.Deliveries(10)
	if err != nil || len(history) != 1 || history[0].State != DeliveryUncertain ||
		history[0].Code != "notification_process_restarted" {
		t.Fatalf("history=%+v err=%v", history, err)
	}
	event, _, err := store.EventForDelivery(history[0].DeliveryID)
	if err != nil || !event.PayloadCleared || event.Title != "" || event.Peer != "" ||
		event.LineName != "" || event.CardID != "" || event.MSISDN != "" {
		t.Fatalf("event=%+v err=%v", event, err)
	}
	if deleted, err := store.ClearTerminal(); err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	if err := store.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketEvents).Get([]byte(event.EventID)) != nil {
			t.Fatal("cleared terminal event payload record remained")
		}
		if tx.Bucket(bucketReceipts).Get([]byte(event.SourceID)) == nil {
			t.Fatal("source idempotency receipt was deleted")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestStoreCapsTerminalDeliveriesWhilePreservingActiveTestMultiChannelAndReceipts(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	config, err := store.Config()
	if err != nil {
		t.Fatal(err)
	}
	config.Webhook.Enabled, config.Webhook.URL = true, "http://127.0.0.1:18080/notify"
	config.Telegram.Enabled, config.Telegram.BotToken, config.Telegram.ChatID = true, "bot-token", "chat-1"
	if _, changed, err := store.PutConfigExpected(config.Revision, config, now); err != nil || !changed {
		t.Fatalf("enable channels changed=%t err=%v", changed, err)
	}

	// 1) Enqueue a KindTest delivery and complete it so it becomes terminal (must be preserved).
	testDel, created, err := store.EnqueueTest("test-preserve-1", ChannelWebhook, now)
	if err != nil || !created {
		t.Fatalf("enqueue test: %v", err)
	}
	if _, _, _, ok, err := store.Claim(testDel.DeliveryID, now); err != nil || !ok {
		t.Fatalf("claim test: ok=%t err=%v", ok, err)
	}
	if _, err := store.Complete(testDel.DeliveryID, DeliveryDelivered, "notification_delivered", 200, time.Time{}, now.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	// 2) Create a multi-channel event whose webhook delivery completes early (eligible for pruning),
	// while its telegram delivery stays pending (so bucketEvents[eventID] MUST NOT be deleted!).
	multiEvt, multiDels, created, err := store.Intake(Event{
		SourceID: "multi-channel-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "multi", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil || !created || len(multiDels) != 2 {
		t.Fatalf("multi intake: deliveries=%d err=%v", len(multiDels), err)
	}
	var multiWebhook, multiTelegram Delivery
	for _, d := range multiDels {
		if d.Channel == ChannelWebhook {
			multiWebhook = d
		} else {
			multiTelegram = d
		}
	}
	if _, _, _, ok, err := store.Claim(multiWebhook.DeliveryID, now); err != nil || !ok {
		t.Fatalf("claim multi webhook: ok=%t err=%v", ok, err)
	}
	if _, err := store.Complete(multiWebhook.DeliveryID, DeliveryDelivered, "notification_delivered", 200, time.Time{}, now.Add(2*time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	// 3) Create one Sending and one Uncertain delivery (both must be preserved).
	_, sendingDels, _, err := store.Intake(Event{
		SourceID: "preserve-sending", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "sending", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := store.Claim(sendingDels[0].DeliveryID, now); err != nil || !ok {
		t.Fatalf("claim sending: ok=%t err=%v", ok, err)
	}
	_, uncertainDels, _, err := store.Intake(Event{
		SourceID: "preserve-uncertain", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "uncertain", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := store.Claim(uncertainDels[0].DeliveryID, now); err != nil || !ok {
		t.Fatalf("claim uncertain: ok=%t err=%v", ok, err)
	}
	if _, err := store.Complete(uncertainDels[0].DeliveryID, DeliveryUncertain, "notification_uncertain", 0, time.Time{}, now.Add(3*time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	// Create 265x2=530 terminal deliveries (half delivered, half canceled) > 500 cap.
	const totalEvents = 265 // 265 * 2 = 530 terminal deliveries > 500 cap
	for i := 0; i < totalEvents; i++ {
		ts := now.Add(time.Duration(i+10) * time.Millisecond)
		_, dels, _, err := store.Intake(Event{
			SourceID: "bulk-cap-" + string(rune('a'+i/26)) + "-" + time.Duration(i).String(),
			Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
			Transport: "vowifi", Title: "SMS", Text: "bulk", Peer: "+100", OccurredAt: ts,
		}, ts)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range dels {
			if i%2 == 0 {
				if _, _, _, ok, err := store.Claim(d.DeliveryID, ts); err != nil || !ok {
					t.Fatalf("claim bulk %d: ok=%t err=%v", i, ok, err)
				}
				if _, err := store.Complete(d.DeliveryID, DeliveryDelivered, "notification_delivered", 200, time.Time{}, ts.Add(time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.Cancel(d.DeliveryID, "test_canceled", ts.Add(time.Millisecond)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	var terminalDeliveredOrCanceled, receiptCount int
	var hasTest, hasSending, hasUncertain, hasMultiPending, hasMultiEvent bool
	if err := store.db.View(func(tx *bolt.Tx) error {
		receiptCount = tx.Bucket(bucketReceipts).Stats().KeyN
		hasMultiEvent = tx.Bucket(bucketEvents).Get([]byte(multiEvt.EventID)) != nil
		return tx.Bucket(bucketDeliveries).ForEach(func(_, wire []byte) error {
			var d Delivery
			if err := json.Unmarshal(wire, &d); err != nil {
				return err
			}
			if d.DeliveryID == testDel.DeliveryID {
				hasTest = true
			}
			if d.DeliveryID == sendingDels[0].DeliveryID {
				hasSending = true
			}
			if d.DeliveryID == uncertainDels[0].DeliveryID {
				hasUncertain = true
			}
			if d.DeliveryID == multiTelegram.DeliveryID && d.State == DeliveryPending {
				hasMultiPending = true
			}
			if d.Kind != KindTest && (d.State == DeliveryDelivered || d.State == DeliveryCanceled) {
				terminalDeliveredOrCanceled++
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if terminalDeliveredOrCanceled > 500 {
		t.Fatalf("terminal delivered/canceled deliveries=%d, want <= 500", terminalDeliveredOrCanceled)
	}
	if !hasTest || !hasSending || !hasUncertain || !hasMultiPending || !hasMultiEvent {
		t.Fatalf("preserved flags: test=%t sending=%t uncertain=%t multiPending=%t multiEvent=%t",
			hasTest, hasSending, hasUncertain, hasMultiPending, hasMultiEvent)
	}
	if receiptCount < totalEvents {
		t.Fatalf("receipts pruned unexpectedly: got %d, want >= %d", receiptCount, totalEvents)
	}
}

func TestStorePrunesTerminalFailedDeliveriesBeyondCap(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)

	// Preserve 1 Pending and 1 Uncertain delivery across pruning.
	_, pendingDels, _, err := store.Intake(Event{
		SourceID: "failed-cap-pending", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "pending", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil || len(pendingDels) != 1 {
		t.Fatalf("pending intake: %v", err)
	}

	_, uncertainDels, _, err := store.Intake(Event{
		SourceID: "failed-cap-uncertain", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "uncertain", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil || len(uncertainDels) != 1 {
		t.Fatalf("uncertain intake: %v", err)
	}
	if _, _, _, ok, err := store.Claim(uncertainDels[0].DeliveryID, now); err != nil || !ok {
		t.Fatalf("claim uncertain: ok=%t err=%v", ok, err)
	}
	if _, err := store.Complete(uncertainDels[0].DeliveryID, DeliveryUncertain, "notification_uncertain", 0, time.Time{}, now.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}

	const totalFailed = 520
	for i := 0; i < totalFailed; i++ {
		ts := now.Add(time.Duration(i+10) * time.Millisecond)
		_, dels, _, err := store.Intake(Event{
			SourceID: "bulk-failed-" + string(rune('a'+i/26)) + "-" + time.Duration(i).String(),
			Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
			Transport: "vowifi", Title: "SMS", Text: "fail", Peer: "+100", OccurredAt: ts,
		}, ts)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, ok, err := store.Claim(dels[0].DeliveryID, ts); err != nil || !ok {
			t.Fatalf("claim failed %d: ok=%t err=%v", i, ok, err)
		}
		if _, err := store.Complete(dels[0].DeliveryID, DeliveryFailed, "telegram_rejected", 500, time.Time{}, ts.Add(time.Millisecond)); err != nil {
			t.Fatal(err)
		}
	}

	var failedCount int
	var hasPending, hasUncertain bool
	if err := store.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketDeliveries).ForEach(func(_, wire []byte) error {
			var d Delivery
			if err := json.Unmarshal(wire, &d); err != nil {
				return err
			}
			if d.DeliveryID == pendingDels[0].DeliveryID && d.State == DeliveryPending {
				hasPending = true
			}
			if d.DeliveryID == uncertainDels[0].DeliveryID && d.State == DeliveryUncertain {
				hasUncertain = true
			}
			if d.Kind != KindTest && d.State == DeliveryFailed {
				failedCount++
			}
			return nil
		})
	}); err != nil {
		t.Fatal(err)
	}
	if failedCount > maxTerminalDeliveries {
		t.Fatalf("terminal failed deliveries=%d, want <= %d", failedCount, maxTerminalDeliveries)
	}
	if !hasPending || !hasUncertain {
		t.Fatalf("preserved flags: pending=%t uncertain=%t", hasPending, hasUncertain)
	}
}

func TestStorePendingIndexLifecycleAndRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notifications.db")
	store, err := Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	cfg := enableWebhook(t, store, now)

	// Helper to inspect bucketPending keys directly.
	pendingIndexKeys := func(s *Store) map[string]struct{} {
		out := map[string]struct{}{}
		if err := s.db.View(func(tx *bolt.Tx) error {
			return tx.Bucket(bucketPending).ForEach(func(k, _ []byte) error {
				out[string(k)] = struct{}{}
				return nil
			})
		}); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// 1) Intake adds to bucketPending.
	_, d1, _, err := store.Intake(Event{
		SourceID: "idx-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "1", Peer: "+1", OccurredAt: now,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 1 {
		t.Fatalf("expected 1 pending key after Intake, got %d", len(idx))
	}

	// 2) EnqueueTest adds to bucketPending.
	td, _, err := store.EnqueueTest("idx-test-1", ChannelWebhook, now.Add(time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 2 {
		t.Fatalf("expected 2 pending keys after EnqueueTest, got %d", len(idx))
	}

	// 3) Claim removes from bucketPending; Complete(DeliveryPending) re-adds; Complete(DeliveryDelivered) removes.
	if _, _, _, ok, err := store.Claim(d1[0].DeliveryID, now.Add(2*time.Millisecond)); err != nil || !ok {
		t.Fatalf("claim d1: ok=%t err=%v", ok, err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 1 {
		t.Fatalf("expected 1 pending key after Claim, got %d", len(idx))
	}
	if _, err := store.Complete(d1[0].DeliveryID, DeliveryPending, "", 0, now.Add(time.Second), now.Add(3*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 2 {
		t.Fatalf("expected 2 pending keys after retry Complete, got %d", len(idx))
	}
	if _, _, _, ok, err := store.Claim(d1[0].DeliveryID, now.Add(2*time.Second)); err != nil || !ok {
		t.Fatalf("re-claim d1: ok=%t err=%v", ok, err)
	}
	if _, err := store.Complete(d1[0].DeliveryID, DeliveryDelivered, "notification_delivered", 200, time.Time{}, now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 1 {
		t.Fatalf("expected 1 pending key after delivered Complete, got %d", len(idx))
	}

	// 4) Cancel removes from bucketPending.
	if _, err := store.Cancel(td.DeliveryID, "manual_cancel", now.Add(4*time.Second)); err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 0 {
		t.Fatalf("expected 0 pending keys after Cancel, got %d", len(idx))
	}

	// 5) PurgeLine removes from bucketPending.
	_, dPurge, _, err := store.Intake(Event{
		SourceID: "idx-purge", Type: EventIncomingSMS, LineID: "line-purge-idx", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "p", Peer: "+1", OccurredAt: now.Add(5 * time.Second),
	}, now.Add(5*time.Second))
	if err != nil || len(dPurge) != 1 {
		t.Fatal(err)
	}
	if err := store.PurgeLine("line-purge-idx"); err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 0 {
		t.Fatalf("expected 0 pending keys after PurgeLine, got %d", len(idx))
	}

	// 6) PutConfigExpected cancels stale pending and removes from bucketPending.
	_, dStale, _, err := store.Intake(Event{
		SourceID: "idx-stale", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "s", Peer: "+1", OccurredAt: now.Add(6 * time.Second),
	}, now.Add(6*time.Second))
	if err != nil || len(dStale) != 1 {
		t.Fatal(err)
	}
	cfg.Webhook.Enabled = false
	if _, _, err := store.PutConfigExpected(cfg.Revision, cfg, now.Add(7*time.Second)); err != nil {
		t.Fatal(err)
	}
	if idx := pendingIndexKeys(store); len(idx) != 0 {
		t.Fatalf("expected 0 pending keys after PutConfigExpected disable, got %d", len(idx))
	}

	// 7) Re-enable webhook, create one DeliverySending and one DeliveryPending,
	// clear pending_index_v1 metadata to simulate upgrade backfill, reopen store:
	// recoverSendingTx MUST run BEFORE backfill so DeliveryUncertain is NOT indexed,
	// while the DeliveryPending row IS backfilled!
	cfg, _ = store.Config()
	cfg.Webhook.Enabled = true
	if _, _, err := store.PutConfigExpected(cfg.Revision, cfg, now.Add(8*time.Second)); err != nil {
		t.Fatal(err)
	}
	_, dSend, _, err := store.Intake(Event{
		SourceID: "idx-send", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "send", Peer: "+1", OccurredAt: now.Add(9 * time.Second),
	}, now.Add(9*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok, err := store.Claim(dSend[0].DeliveryID, now.Add(9*time.Second)); err != nil || !ok {
		t.Fatal("claim dSend failed")
	}
	_, dKeep, _, err := store.Intake(Event{
		SourceID: "idx-keep", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "keep", Peer: "+1", OccurredAt: now.Add(10 * time.Second),
	}, now.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bucketMeta).Delete(keyPendingIndex); err != nil {
			return err
		}
		return tx.Bucket(bucketPending).Delete([]byte(dKeep[0].DeliveryID))
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store, err = Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	idx := pendingIndexKeys(store)
	if len(idx) != 1 {
		t.Fatalf("expected 1 backfilled pending key, got %+v", idx)
	}
	if _, ok := idx[dKeep[0].DeliveryID]; !ok {
		t.Fatalf("expected %q in pending index, got %+v", dKeep[0].DeliveryID, idx)
	}
	if _, ok := idx[dSend[0].DeliveryID]; ok {
		t.Fatalf("recovered uncertain delivery %q was wrongly indexed as pending", dSend[0].DeliveryID)
	}
	gotPending, found, err := store.Pending(ChannelWebhook, now.Add(11*time.Second))
	if err != nil || !found || gotPending.DeliveryID != dKeep[0].DeliveryID {
		t.Fatalf("Pending=%+v found=%t err=%v", gotPending, found, err)
	}
}

func TestHostAlertBaselineDoesNotReplayAndFreshTransitionDoes(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	key := deterministicID("host-alert-key", "disk_usage_warning\x00disk")
	alert := HostAlertInput{Key: key, Code: "disk_usage_warning", Scope: "disk", Severity: "warning", Title: "Disk", Text: "warning"}
	if err := store.SeedReceipts(nil, []HostAlertInput{alert}); err != nil {
		t.Fatal(err)
	}
	authoritative := map[string]bool{"disk": true, "temperature": true, "systemd": true}
	if created, err := store.ReconcileHostAlerts([]HostAlertInput{alert}, authoritative, now); err != nil || len(created) != 0 {
		t.Fatalf("baseline replay created=%+v err=%v", created, err)
	}
	for i := 0; i <= 30; i++ {
		if _, err := store.ReconcileHostAlerts(nil, authoritative, now.Add(time.Second+time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	created, err := store.ReconcileHostAlerts([]HostAlertInput{alert}, authoritative, now.Add(31*time.Minute))
	if err != nil || len(created) != 1 {
		t.Fatalf("transition created=%+v err=%v", created, err)
	}
	deliveries, _ := store.Deliveries(10)
	if len(deliveries) != 1 || deliveries[0].EventType != EventHostAlert {
		t.Fatalf("deliveries=%+v", deliveries)
	}
}

func TestAcknowledgedAlertSurvivesUnknownAndRearmsAfterSustainedRecovery(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1800000000, 0).UTC()
	enableWebhook(t, store, now)
	alert := HostAlertInput{Key: deterministicID("ack-alert", "disk"), Code: "disk_usage_warning", Scope: "host.disk", Severity: "warning", Title: "Disk", Text: "warning"}
	authority := map[string]bool{"disk": true}
	if created, err := store.ReconcileHostAlerts([]HostAlertInput{alert}, authority, now); err != nil || len(created) != 1 {
		t.Fatalf("initial=%v %v", created, err)
	}
	items, err := store.HostAlerts()
	if err != nil || len(items) != 1 {
		t.Fatalf("items=%v %v", items, err)
	}
	occurrence := items[0].Occurrence
	if err := store.AcknowledgeHostAlert(alert.Key, occurrence+1); err != ErrConflict {
		t.Fatal("stale confirmation accepted")
	}
	if err := store.AcknowledgeHostAlert(alert.Key, occurrence); err != nil {
		t.Fatal(err)
	}
	if created, err := store.ReconcileHostAlerts([]HostAlertInput{alert}, authority, now.Add(7*time.Hour)); err != nil || len(created) != 0 {
		t.Fatalf("ack repeated=%v %v", created, err)
	}
	for i := 0; i < 20; i++ {
		if _, err := store.ReconcileHostAlerts(nil, authority, now.Add(8*time.Hour+time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.ReconcileHostAlerts(nil, map[string]bool{"disk": false}, now.Add(9*time.Hour)); err != nil {
		t.Fatal(err)
	}
	items, err = store.HostAlerts()
	if err != nil || len(items) != 1 || !items[0].Acknowledged {
		t.Fatalf("unknown reset ack=%v %v", items, err)
	}
	for i := 0; i <= 30; i++ {
		if _, err := store.ReconcileHostAlerts(nil, authority, now.Add(10*time.Hour+time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if created, err := store.ReconcileHostAlerts([]HostAlertInput{alert}, authority, now.Add(11*time.Hour)); err != nil || len(created) != 1 {
		t.Fatalf("rearm=%v %v", created, err)
	}
	if err := store.AcknowledgeHostAlert(alert.Key, occurrence); err != ErrConflict {
		t.Fatal("old occurrence acknowledged new condition")
	}
}

func TestUnavailableTemperatureFamilyCannotClearAndReplayAnActiveAlert(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	alert := HostAlertInput{
		Key:  deterministicID("host-alert-key", "temperature_warning\x00host.temperature:cpu"),
		Code: "temperature_warning", Scope: "host.temperature:cpu", Severity: "warning",
		Title: "Temperature", Text: "warning",
	}
	if err := store.SeedReceipts(nil, []HostAlertInput{alert}); err != nil {
		t.Fatal(err)
	}
	if created, err := store.ReconcileHostAlerts(nil,
		map[string]bool{"disk": true, "temperature": false, "systemd": true}, now); err != nil || len(created) != 0 {
		t.Fatalf("unavailable temperature created=%+v err=%v", created, err)
	}
	created, err := store.ReconcileHostAlerts([]HostAlertInput{alert},
		map[string]bool{"disk": true, "temperature": true, "systemd": true}, now.Add(time.Minute))
	if err != nil || len(created) != 0 {
		t.Fatalf("same hot alert replayed after sampler recovery: created=%+v err=%v", created, err)
	}
}

func TestNotificationTestOperationIsPersistentAndConflictsAcrossChannels(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	enableWebhook(t, store, now)
	first, created, err := store.EnqueueTest("test-operation-1", ChannelWebhook, now)
	if err != nil || !created {
		t.Fatalf("first=%+v created=%t err=%v", first, created, err)
	}
	replay, created, err := store.EnqueueTest("test-operation-1", ChannelWebhook, now.Add(time.Second))
	if err != nil || created || replay.DeliveryID != first.DeliveryID {
		t.Fatalf("replay=%+v created=%t err=%v", replay, created, err)
	}
	if _, _, err := store.EnqueueTest("test-operation-1", ChannelTelegram, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-channel operation err=%v", err)
	}
}

func openNotificationStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "notifications.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func enableWebhook(t *testing.T, store *Store, now time.Time) Config {
	t.Helper()
	config, err := store.Config()
	if err != nil {
		t.Fatal(err)
	}
	config.Webhook.Enabled, config.Webhook.URL = true, "http://127.0.0.1:18080/notify"
	updated, changed, err := store.PutConfigExpected(config.Revision, config, now)
	if err != nil || !changed {
		t.Fatalf("enable webhook changed=%t err=%v", changed, err)
	}
	return updated
}
