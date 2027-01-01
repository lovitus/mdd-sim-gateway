package providermessages

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestAcceptHostedEventOriginDedupeSurvivesGenerationAndDeleteHistory(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatalf("OpenStore() = %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID

	ev1 := Event{
		SchemaVersion:     SchemaVersion,
		LineID:            lineID,
		ProviderID:        "windows_local_vowifi",
		ProcessGeneration: "proc-gen-1",
		Kind:              KindReceived,
		ObservedAt:        base,
		Sender:            "+10005550101",
		Body:              "Your code is 123456",
		OriginEventID:     "evt-stable-origin-1",
	}

	rec1, stored1, err := store.AcceptHostedEvent("agent-win-1", cardID, ev1, base)
	if err != nil || !stored1 {
		t.Fatalf("first AcceptHostedEvent = (%+v, %v, %v)", rec1, stored1, err)
	}
	if rec1.Transport != "vowifi" || rec1.OriginEventID != "evt-stable-origin-1" || rec1.OriginProducerID != "agent-win-1" {
		t.Fatalf("unexpected hosted record metadata: %+v", rec1)
	}

	// Host restarts with new ProcessGeneration and replays the same OriginEventID:
	// MUST dedupe cleanly into the exact same Core EventID without a second notification or row.
	evReplay := ev1
	evReplay.ProcessGeneration = "proc-gen-2"
	rec2, stored2, err := store.AcceptHostedEvent("agent-win-1", cardID, evReplay, base.Add(5*time.Second))
	if err != nil || stored2 || rec2.EventID != rec1.EventID {
		t.Fatalf("replay AcceptHostedEvent = (%+v, %v, %v), want stored=false eventID=%s", rec2, stored2, err, rec1.EventID)
	}

	pendingNotifs, err := store.PendingNotificationSources(10)
	if err != nil || len(pendingNotifs) != 1 {
		t.Fatalf("PendingNotificationSources = (%d, %v), want exactly 1", len(pendingNotifs), err)
	}

	// Deleting presentation history MUST NOT wipe origin_event_dedupe_v1, so a late replay cannot resurrect a deleted SMS.
	deleted, err := store.DeleteHistory(lineID, "vowifi", "", nil, true)
	if err != nil || deleted != 1 {
		t.Fatalf("DeleteHistory() = (%d, %v)", deleted, err)
	}
	rec3, stored3, err := store.AcceptHostedEvent("agent-win-1", cardID, evReplay, base.Add(10*time.Second))
	if err != nil || stored3 || rec3.EventID != rec1.EventID {
		t.Fatalf("post-DeleteHistory replay = (%+v, %v, %v), want deduped stored=false", rec3, stored3, err)
	}

	// Conflicting payload under the same (originProducerNamespace, originEventID) MUST fail with ErrConflict.
	evTampered := ev1
	evTampered.Body = "Different body"
	if _, _, err := store.AcceptHostedEvent("agent-win-1", cardID, evTampered, base.Add(11*time.Second)); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting origin event err = %v, want ErrConflict", err)
	}

	// Different producer namespace with same OriginEventID is isolated cleanly.
	recOther, storedOther, err := store.AcceptHostedEvent("agent-android-2", cardID, ev1, base.Add(12*time.Second))
	if err != nil || !storedOther || recOther.EventID == rec1.EventID {
		t.Fatalf("different producer namespace = (%+v, %v, %v)", recOther, storedOther, err)
	}
}

func TestHostedSMSOperationStoreNoFakeSubmittedOnUncertainOrPartial(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "messages.db"), time.Second)
	if err != nil {
		t.Fatalf("OpenStore() = %v", err)
	}
	defer store.Close()

	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	cardID := "1234567890123456789"
	lineID := "hosted-" + cardID
	digest1 := sha256Hex("send-1")
	digest2 := sha256Hex("send-2")

	op := HostedSMSOperation{
		SchemaVersion: HostedSMSOperationSchemaVersion,
		OperationID:   "op-hosted-sms-1",
		MessageID:     "msg-hosted-1",
		LineID:        lineID,
		CardID:        cardID,
		PrincipalID:   "owner",
		Recipient:     "+10005550101",
		Body:          "Multipart message",
		RequestDigest: digest1,
		State:         HostedSMSStatePendingDispatch,
		CreatedAt:     base,
		UpdatedAt:     base,
	}

	// Claim BEFORE Agent dispatch.
	_, claimed, err := store.ClaimHostedSMSOperation(op)
	if err != nil || !claimed {
		t.Fatalf("ClaimHostedSMSOperation() = (%v, %v)", claimed, err)
	}

	// Reusing same OperationID with a different payload MUST return ErrOperationIDReused.
	if _, _, err := store.LookupHostedSMSOperation(op.OperationID, digest2); !errors.Is(err, ErrOperationIDReused) {
		t.Fatalf("LookupHostedSMSOperation(different digest) = %v, want ErrOperationIDReused", err)
	}

	// Finalize uncertain/partial outcome without fabricating fake KindSubmitted rows!
	op.State = HostedSMSStatePartialFailure
	op.PartsSubmitted = 1
	op.PartsTotal = 3
	op.PartialFailure = true
	op.PossiblyDispatched = true
	op.DeliveryState = telephony.SMSDeliveryUnknown
	op.Parts = []telephony.SMSPartReceipt{
		{PartIndex: 0, Submitted: true, Reference: "mr-1", DeliveryState: telephony.SMSDeliverySubmitted},
		{PartIndex: 1, Submitted: false, PossiblyDispatched: true, DeliveryState: telephony.SMSDeliveryUnknown},
	}
	op.UpdatedAt = base.Add(2 * time.Second)
	if err := store.FinalizeHostedSMSOperation(op, nil, base.Add(2*time.Second)); err != nil {
		t.Fatalf("FinalizeHostedSMSOperation() = %v", err)
	}

	got, found, err := store.LookupHostedSMSOperation(op.OperationID, digest1)
	if err != nil || !found || !got.PartialFailure || !got.PossiblyDispatched || got.PartsSubmitted != 1 || got.PartsTotal != 3 {
		t.Fatalf("LookupHostedSMSOperation() = (%+v, %v, %v)", got, found, err)
	}

	// Verify ZERO synthetic KindSubmitted records were fabricated in messages history.
	listed, err := store.List(lineID, 50)
	if err != nil || len(listed) != 0 {
		t.Fatalf("List() after uncertain/partial finalization = (%d records, %v), want 0 fabricated rows", len(listed), err)
	}
}

func sha256Hex(v string) string {
	s := sha256.Sum256([]byte(v))
	return hex.EncodeToString(s[:])
}
