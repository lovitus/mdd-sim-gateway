package usageledger

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func int64Ptr(v int64) *int64 { return &v }

func TestReserveIdempotencyQuotaAndSettlement(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(filepath.Join(dir, "usage-ledger.db"), 2*time.Second)
	if err != nil {
		t.Fatalf("Open() = %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	quota := QuotaLimits{
		Window:         WindowMonthly,
		MaxCallMinutes: int64Ptr(2),
		MaxSMSParts:    int64Ptr(2),
	}

	// 1. Idempotent duplicate operation_id produces ONE record & ONE reservation!
	req := ReserveRequest{
		OperationID:    "op-call-1",
		Kind:           KindCall,
		AccountID:      "default",
		PrincipalID:    "usr-alice",
		GrantID:        "grt-1",
		LineID:         "line-1",
		RequestedDest:  "+14155550199",
		NormalizedE164: "+14155550199",
		DestCountry:    "US",
		NumberClass:    "e164_standard",
		ReserveUnits:   1,
	}
	e1, created1, err := store.Reserve(req, quota, base)
	if err != nil || !created1 || e1.ReservationState != ReservationReserved {
		t.Fatalf("Reserve(1) = (%+v, %v, %v)", e1, created1, err)
	}
	e1Dup, createdDup, err := store.Reserve(req, quota, base.Add(time.Second))
	if err != nil || createdDup || e1Dup.Sequence != e1.Sequence {
		t.Fatalf("Reserve(dup) = (%+v, %v, %v), want idempotent replay", e1Dup, createdDup, err)
	}

	// Payload mismatch on same operation_id -> ErrOperationIDReused!
	mismatch := req
	mismatch.RequestedDest = "+14155550200"
	if _, _, err := store.Reserve(mismatch, quota, base.Add(2*time.Second)); !errors.Is(err, ErrOperationIDReused) {
		t.Fatalf("Reserve(mismatch) = %v, want ErrOperationIDReused", err)
	}

	// 2. Carrier-timestamp settlement (65s -> 2 billable minutes -> exhausts 2-min monthly quota!).
	ans := base.Add(5 * time.Second)
	end := ans.Add(65 * time.Second)
	if err := store.MarkActive("op-call-1", "sip-call-1", "turn_relay", ans); err != nil {
		t.Fatalf("MarkActive() = %v", err)
	}
	if err := store.SettleCall("op-call-1", "sip-call-1", "turn_relay", StateCompleted, "", &ans, &end, end); err != nil {
		t.Fatalf("SettleCall() = %v", err)
	}
	got, found, err := store.Get("op-call-1")
	if err != nil || !found || got.BillableSeconds != 65 || got.ReservationState != ReservationSettled {
		t.Fatalf("Get(op-call-1) = (%+v, %v, %v)", got, found, err)
	}

	// 3. Second call exceeds 2-min monthly cap -> QuotaExceededError (not_dispatched).
	req2 := req
	req2.OperationID = "op-call-2"
	_, _, err = store.Reserve(req2, quota, base.Add(2*time.Minute))
	var qErr *QuotaExceededError
	if !errors.As(err, &qErr) {
		t.Fatalf("Reserve(op-call-2) = %v, want QuotaExceededError", err)
	}
	if qErr.Unit != "call_minutes" || qErr.Limit != 2 || qErr.Used != 2 {
		t.Fatalf("QuotaExceededError = %+v", qErr)
	}
	body := qErr.Body()
	if body["code"] != "quota_exceeded" || body["dispatched"] != false || body["dispatch_state"] != "not_dispatched" {
		t.Fatalf("unexpected quota body: %+v", body)
	}

	// 4. SMS quota: rejected pre-dispatch releases reservation; uncertain holds reservation conservatively.
	sms1 := ReserveRequest{
		OperationID:    "op-sms-1",
		Kind:           KindSMS,
		AccountID:      "default",
		PrincipalID:    "usr-alice",
		LineID:         "line-1",
		RequestedDest:  "+14155550199",
		NormalizedE164: "+14155550199",
		DestCountry:    "US",
		ReserveUnits:   2,
	}
	if _, _, err := store.Reserve(sms1, quota, base); err != nil {
		t.Fatalf("Reserve(sms1) = %v", err)
	}
	if err := store.SettleSMS("op-sms-1", "", 0, StateRejected, "host_offline", base.Add(time.Second)); err != nil {
		t.Fatalf("SettleSMS(rejected) = %v", err)
	}
	// Released -> next SMS succeeds!
	sms2 := sms1
	sms2.OperationID = "op-sms-2"
	sms2.ReserveUnits = 1
	if _, _, err := store.Reserve(sms2, quota, base.Add(2*time.Second)); err != nil {
		t.Fatalf("Reserve(sms2 after release) = %v", err)
	}
	if err := store.SettleSMS("op-sms-2", "msg-2", 0, StateUncertain, "delivery_unknown", base.Add(3*time.Second)); err != nil {
		t.Fatalf("SettleSMS(uncertain) = %v", err)
	}
	sum, err := store.Summarize("usr-alice", "line-1", WindowMonthly, base.Add(4*time.Second))
	if err != nil {
		t.Fatalf("Summarize() = %v", err)
	}
	if sum.SMSPartsReserved != 1 || sum.UncertainOperations != 1 || sum.CallSecondsUsed != 65 {
		t.Fatalf("unexpected summary: %+v", sum)
	}

	// 5. Next month resets quota cleanly!
	nextMonth := time.Date(2027, 1, 1, 0, 1, 0, 0, time.UTC)
	if _, _, err := store.Reserve(req2, quota, nextMonth); err != nil {
		t.Fatalf("Reserve(nextMonth) = %v, want reset quota to allow", err)
	}

	// 6. Backup succeeds and Query filters by principal cleanly.
	rawBackup, err := store.Backup()
	if err != nil || len(rawBackup) == 0 {
		t.Fatalf("Backup() = (%d bytes, %v)", len(rawBackup), err)
	}
	res, err := store.Query(QueryFilter{PrincipalID: "usr-alice", Limit: 10})
	if err != nil || len(res.Entries) != 4 {
		t.Fatalf("Query(usr-alice) = (%d entries, %v)", len(res.Entries), err)
	}
}
