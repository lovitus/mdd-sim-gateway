package agentevents

import (
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	bolt "go.etcd.io/bbolt"
)

func eventStoreTxID(t *testing.T, store *Store) int {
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

func TestSteadyStateRegressionModemEventScansDoNotWriteDisk(t *testing.T) {
	store := testEventStore(t)
	fence := testFence()
	now := time.Now().UTC()

	baselineSMS := smsFact(digest("steady-baseline-sms"), "already stored on SIM")
	if err := store.ObserveSMS(fence, []agentmodem.SMSMessage{baselineSMS}, now); err != nil {
		t.Fatal(err)
	}
	idle := agentmodem.CallResult{State: "idle", VoiceCalls: 0, ObservedAt: now, Authoritative: true}
	if err := store.ObserveCall(fence, idle, now); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileFences(scannerTopology()); err != nil {
		t.Fatal(err)
	}

	beforeTxID := eventStoreTxID(t, store)

	// Repeated 1 Hz idle CLCC polls, 5 s unchanged SMS polls, unchanged topology
	// fence reconciliation, and duplicate ACKs must not write bbolt pages.
	for i := 1; i <= 15; i++ {
		tick := now.Add(time.Duration(i) * time.Second)
		idle.ObservedAt = tick
		if err := store.ObserveCall(fence, idle, tick); err != nil {
			t.Fatal(err)
		}
		if err := store.ObserveSMS(fence, []agentmodem.SMSMessage{baselineSMS}, tick); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReconcileFences(scannerTopology()); err != nil {
		t.Fatal(err)
	}
	if err := store.AckModemEvent("cellular-sms-event-nonexistent"); err != nil {
		t.Fatal(err)
	}
	if err := store.RejectModemEvent("cellular-sms-event-nonexistent", "duplicate"); err != nil {
		t.Fatal(err)
	}

	afterTxID := eventStoreTxID(t, store)
	if afterTxID != beforeTxID {
		t.Fatalf("steady-state modem event scans committed redundant bbolt write transactions: txid=%d->%d (delta=%d)",
			beforeTxID, afterTxID, afterTxID-beforeTxID)
	}

	// Real incoming call transition must still persist HadIdle->Notify=true, enforce
	// RequireIncomingCall freshness, emit terminal idle once, and return to zero-write idle.
	ringTime := time.Now().UTC()
	ring := agentmodem.CallResult{
		State: "ringing_in", Direction: "in", Number: "+447700900123",
		NativeIndex: 1, VoiceCalls: 1, IncomingCalls: 1, ObservedAt: ringTime, Authoritative: true,
	}
	if err := store.ObserveCall(fence, ring, ringTime); err != nil {
		t.Fatal(err)
	}
	events, err := store.PendingModemEvents(ringTime, 10)
	if err != nil || len(events) != 1 || events[0].Call == nil || !events[0].Call.Notify {
		t.Fatalf("incoming call after steady-state idle lost Notify: events=%+v err=%v", events, err)
	}
	callFact := events[0].Call
	if err := store.RequireIncomingCall(agentmodem.IncomingCallFence{
		EventID: callFact.IncomingEventID, AttachmentID: fence.AttachmentID,
		EquipmentID: fence.EquipmentID, CardID: fence.CardID,
		SIMSessionGeneration: fence.SIMSessionGeneration,
		NativeCallIndex:      callFact.NativeIndex, CallOccurrence: callFact.Occurrence,
		Number: ring.Number,
	}); err != nil {
		t.Fatalf("fresh incoming call rejected: %v", err)
	}
	if err := store.AckModemEvent(events[0].EventID); err != nil {
		t.Fatal(err)
	}

	endTime := ringTime.Add(2 * time.Second)
	if err := store.ObserveCall(fence, agentmodem.CallResult{State: "idle", ObservedAt: endTime, Authoritative: true}, endTime); err != nil {
		t.Fatal(err)
	}
	events, err = store.PendingModemEvents(endTime, 10)
	if err != nil || len(events) != 1 || events[0].Call == nil || events[0].Call.State != "idle" {
		t.Fatalf("terminal idle event missing: events=%+v err=%v", events, err)
	}
	if err := store.AckModemEvent(events[0].EventID); err != nil {
		t.Fatal(err)
	}

	settledTxID := eventStoreTxID(t, store)
	nextTick := endTime.Add(time.Second)
	if err := store.ObserveCall(fence, agentmodem.CallResult{State: "idle", ObservedAt: nextTick, Authoritative: true}, nextTick); err != nil {
		t.Fatal(err)
	}
	if got := eventStoreTxID(t, store); got != settledTxID {
		t.Fatalf("post-call steady-state idle resumed bbolt writes: txid=%d->%d", settledTxID, got)
	}

	// Real unseen SMS must still enqueue durably.
	newSMS := smsFact(digest("steady-new-sms"), "fresh inbound verification code")
	newSMS.Index, newSMS.Indices = 2, []int{2}
	if err := store.ObserveSMS(fence, []agentmodem.SMSMessage{baselineSMS, newSMS}, nextTick); err != nil {
		t.Fatal(err)
	}
	events, err = store.PendingModemEvents(nextTick, 10)
	if err != nil || len(events) != 1 || events[0].SMS == nil || events[0].SMS.Body != newSMS.Body {
		t.Fatalf("new SMS was not enqueued: events=%+v err=%v", events, err)
	}
}
