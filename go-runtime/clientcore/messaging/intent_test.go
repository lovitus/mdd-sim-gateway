package messaging

import (
	"errors"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestMessagingIntentReducerMalformedJSONAndAllOutstandingGuard(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	rec := NewReconciler(nil)

	req1 := PrepareRequest{
		OperationID: "op-1",
		MessageID:   "msg-1",
		LineID:      "hosted-1234567890123456789",
		CardID:      "1234567890123456789",
		Recipient:   "+10005550101",
		Body:        "OTP 1234",
	}
	intent1, blocked, created, err := rec.PrepareDispatch(req1, base)
	if err != nil || !created || len(blocked) != 0 || intent1.State != IntentPendingDispatch {
		t.Fatalf("PrepareDispatch(1) = (%+v, %v, %v, %v)", intent1, blocked, created, err)
	}

	// Regression fix for Windows W:3713-3738: malformed post-dispatch JSON MUST stay dispatched_uncertain (NEVER failed!).
	updated1, err := rec.ReconcileRawOutcomeJSON("op-1", []byte(`{corrupt-json`), nil, false, base.Add(time.Second))
	if err != nil || updated1.State != IntentDispatchedUncertain || !updated1.PossiblyDispatched {
		t.Fatalf("malformed post-dispatch JSON = (%+v, %v), want IntentDispatchedUncertain", updated1, err)
	}

	// New OperationID for same content without acknowledging op-1 MUST be blocked with outstanding=["op-1"].
	req2 := req1
	req2.OperationID = "op-2"
	_, outstanding, _, err := rec.PrepareDispatch(req2, base.Add(2*time.Second))
	if !errors.Is(err, ErrUncertainDuplicateBlocked) || len(outstanding) != 1 || outstanding[0] != "op-1" {
		t.Fatalf("unconfirmed resend = (%v, %v), want ErrUncertainDuplicateBlocked [op-1]", outstanding, err)
	}

	// Confirm op-1 -> op-2 admitted, then receives empty "{}" post-dispatch reply -> ALSO stays dispatched_uncertain!
	req2.ConfirmedUncertainIDs = []telephony.OperationID{"op-1"}
	if _, _, created2, err := rec.PrepareDispatch(req2, base.Add(3*time.Second)); err != nil || !created2 {
		t.Fatalf("confirmed op-2 PrepareDispatch = (%v, %v)", created2, err)
	}
	updated2, err := rec.ReconcileRawOutcomeJSON("op-2", []byte(`{}`), nil, false, base.Add(4*time.Second))
	if err != nil || updated2.State != IntentDispatchedUncertain || !updated2.PossiblyDispatched {
		t.Fatalf("empty {} post-dispatch JSON = (%+v, %v), want IntentDispatchedUncertain", updated2, err)
	}

	// Android all-outstanding-IDs guard: op-3 acknowledging ONLY op-1 (missing op-2) MUST still be blocked!
	req3 := req1
	req3.OperationID = "op-3"
	req3.ConfirmedUncertainIDs = []telephony.OperationID{"op-1"}
	_, outstanding3, _, err := rec.PrepareDispatch(req3, base.Add(5*time.Second))
	if !errors.Is(err, ErrUncertainDuplicateBlocked) || len(outstanding3) != 2 {
		t.Fatalf("partial ack resend = (%v, %v), want ErrUncertainDuplicateBlocked [op-1 op-2]", outstanding3, err)
	}

	// Acknowledging BOTH op-1 and op-2 admits op-3; full success with mobilevowifi's PossiblyDispatched=true classifies cleanly as IntentSubmitted!
	req3.ConfirmedUncertainIDs = []telephony.OperationID{"op-1", "op-2"}
	if _, _, created3, err := rec.PrepareDispatch(req3, base.Add(6*time.Second)); err != nil || !created3 {
		t.Fatalf("fully confirmed op-3 PrepareDispatch = (%v, %v)", created3, err)
	}
	updated3, err := rec.ReconcileOutcome("op-3", telephony.SMSResult{
		OperationID:        "op-3",
		MessageID:          "msg-1",
		PartsSubmitted:     2,
		PartsTotal:         2,
		PossiblyDispatched: true, // mobilevowifi sets this on full success too
		DeliveryState:      telephony.SMSDeliverySubmitted,
	}, nil, base.Add(7*time.Second))
	if err != nil || updated3.State != IntentSubmitted || updated3.PossiblyDispatched {
		t.Fatalf("full success reconcile = (%+v, %v), want IntentSubmitted", updated3, err)
	}
}
