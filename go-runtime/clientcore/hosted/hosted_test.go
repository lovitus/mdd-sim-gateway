package hosted

import (
	"errors"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestExecutionFenceValidationAndLineID(t *testing.T) {
	valid := ExecutionFence{
		AgentID:                   "agent-win-1",
		ProcessGeneration:         "proc-gen-1",
		RuntimeID:                 "rt-uuid-1",
		RuntimeGeneration:         "rt-gen-1",
		ReaderOwnershipGeneration: 2,
		SIMSessionGeneration:      3,
		CardID:                    "1234567890123456789",
		PublicationRevision:       1,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid.Validate() = %v", err)
	}
	lineID, err := valid.CanonicalLineID()
	if err != nil || lineID != "hosted-1234567890123456789" {
		t.Fatalf("CanonicalLineID() = (%q, %v)", lineID, err)
	}

	// Reject Windows transient local:<readerName> and non-decimal hex ICCIDs.
	for _, badCard := range []string{"local:USB CCID 0", "1234567890123456789F", "12345", ""} {
		bad := valid
		bad.CardID = badCard
		if err := bad.Validate(); !errors.Is(err, ErrInvalidFence) {
			t.Fatalf("Validate(card=%q) = %v, want ErrInvalidFence", badCard, err)
		}
	}

	// Dispatch fence matching checks every generation component.
	same := valid
	if !valid.MatchesDispatch(same) {
		t.Fatal("MatchesDispatch identical fence = false")
	}
	staleSim := valid
	staleSim.SIMSessionGeneration = 2
	if valid.MatchesDispatch(staleSim) {
		t.Fatal("MatchesDispatch stale SIMSessionGeneration = true")
	}
	staleRev := valid
	staleRev.PublicationRevision = 2
	if valid.MatchesDispatch(staleRev) {
		t.Fatal("MatchesDispatch mismatched PublicationRevision = true")
	}
}

func TestPublicationControllerOptInConflictAndDispatchFencing(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	ctrl, err := NewPublicationController("agent-win-1", "proc-1")
	if err != nil {
		t.Fatalf("NewPublicationController() = %v", err)
	}

	// Default publish_local_lines MUST be false.
	if ctrl.PublishEnabled() {
		t.Fatal("PublishEnabled default = true, want false")
	}

	rt1 := LocalRuntimeInput{
		RuntimeID:                 "rt-1",
		RuntimeGeneration:         "rg-1",
		ReaderOwnershipGeneration: 1,
		SIMSessionGeneration:      1,
		CardID:                    "1234567890123456789",
		ProviderKind:              telephony.ProviderWindowsLocalVoWiFi,
		DisplayName:               "Work SIM",
		HostLabel:                 "Win-Desk",
		SMSReady:                  true,
	}
	if _, err := ctrl.UpsertRuntime(rt1, base); err != nil {
		t.Fatalf("UpsertRuntime(rt1) = %v", err)
	}
	if lines, _ := ctrl.Snapshot(); len(lines) != 0 {
		t.Fatalf("Snapshot while publish disabled = %+v, want empty", lines)
	}

	rev := ctrl.SetPublishEnabled(true, base.Add(time.Second))
	lines, snapRev := ctrl.Snapshot()
	if snapRev != rev || len(lines) != 1 || lines[0].LineID != "hosted-1234567890123456789" ||
		lines[0].PresenceState != PresenceReady || !lines[0].SMSReady {
		t.Fatalf("Snapshot after enable = (%+v, rev=%d)", lines, snapRev)
	}

	// Valid dispatch succeeds; stale generation fails with ErrGenerationMismatch.
	if _, err := ctrl.ValidateSMSDispatch(lines[0].Fence); err != nil {
		t.Fatalf("ValidateSMSDispatch(live) = %v", err)
	}
	staleFence := lines[0].Fence
	staleFence.RuntimeGeneration = "rg-old"
	if _, err := ctrl.ValidateSMSDispatch(staleFence); !errors.Is(err, ErrGenerationMismatch) {
		t.Fatalf("ValidateSMSDispatch(stale) = %v, want ErrGenerationMismatch", err)
	}

	// Duplicate ICCID on a second local runtime quarantines BOTH into PresenceConflict fail-closed.
	rt2 := rt1
	rt2.RuntimeID = "rt-2"
	if _, err := ctrl.UpsertRuntime(rt2, base.Add(2*time.Second)); err != nil {
		t.Fatalf("UpsertRuntime(rt2) = %v", err)
	}
	conflictLines, _ := ctrl.Snapshot()
	if len(conflictLines) != 2 {
		t.Fatalf("expected 2 conflicted entries, got %d", len(conflictLines))
	}
	for _, l := range conflictLines {
		if l.PresenceState != PresenceConflict || l.SMSReady || l.VoiceReady {
			t.Fatalf("duplicate ICCID runtime not quarantined: %+v", l)
		}
		if _, err := ctrl.ValidateSMSDispatch(l.Fence); !errors.Is(err, ErrCardConflict) {
			t.Fatalf("ValidateSMSDispatch(conflict) = %v, want ErrCardConflict", err)
		}
	}

	// Removing duplicate heals conflict cleanly.
	ctrl.RemoveRuntime("rt-2", base.Add(3*time.Second))
	healed, _ := ctrl.Snapshot()
	if len(healed) != 1 || healed[0].PresenceState != PresenceReady || !healed[0].SMSReady {
		t.Fatalf("expected conflict healed, got %+v", healed)
	}
}

func TestInboundOutboxAndEchoDedupe(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	outbox := NewInboundOutbox(nil)

	eventID := DeriveOriginEventID("agent-win-1", "1234567890123456789", "ref-1", "+10005550101", base, "hello")
	rec := InboundSMSRecord{
		OriginEventID:    eventID,
		OriginProducerID: "agent-win-1",
		LineID:           "hosted-1234567890123456789",
		CardID:           "1234567890123456789",
		Sender:           "+10005550101",
		Body:             "hello",
		ReceivedAt:       base,
	}

	inserted, err := outbox.Enqueue(rec)
	if err != nil || !inserted {
		t.Fatalf("first Enqueue = (%v, %v), want (true, nil)", inserted, err)
	}
	insertedAgain, err := outbox.Enqueue(rec)
	if err != nil || insertedAgain {
		t.Fatalf("duplicate Enqueue = (%v, %v), want (false, nil)", insertedAgain, err)
	}

	pending, err := outbox.Pending()
	if err != nil || len(pending) != 1 {
		t.Fatalf("Pending() = (%d, %v), want 1", len(pending), err)
	}

	// Core ACK removes record from Pending while retaining OriginEventID for echo suppression.
	if err := outbox.Ack(eventID, "core-msg-1", base.Add(time.Second)); err != nil {
		t.Fatalf("Ack() = %v", err)
	}
	pendingAfter, err := outbox.Pending()
	if err != nil || len(pendingAfter) != 0 {
		t.Fatalf("Pending after Ack = (%d, %v), want 0", len(pendingAfter), err)
	}
	isEcho, err := outbox.IsLocalEcho(eventID)
	if err != nil || !isEcho {
		t.Fatalf("IsLocalEcho(acked) = (%v, %v), want (true, nil)", isEcho, err)
	}
}

func TestOperationStoreIdempotencyAndPayloadMismatch(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	store := NewMemoryOperationStore()

	digest1 := ComputeSMSRequestDigest("hosted-1234567890123456789", "1234567890123456789", "+10005550101", "code 123")
	rec := OperationRecord{
		OperationID:   "op-sms-100",
		Action:        "send_sms",
		LineID:        "hosted-1234567890123456789",
		CardID:        "1234567890123456789",
		RequestDigest: digest1,
		State:         OperationPendingDispatch,
		CreatedAt:     base,
		UpdatedAt:     base,
	}

	_, claimed, err := store.Claim(rec)
	if err != nil || !claimed {
		t.Fatalf("first Claim = (%v, %v), want (true, nil)", claimed, err)
	}

	// Exact same OperationID + digest returns existing claim idempotently.
	existing, claimedAgain, err := store.Claim(rec)
	if err != nil || claimedAgain || existing.State != OperationPendingDispatch {
		t.Fatalf("idempotent Claim = (%+v, %v, %v)", existing, claimedAgain, err)
	}

	// Reusing the same OperationID with a different SMS payload MUST return ErrOperationIDReused.
	conflicting := rec
	conflicting.RequestDigest = ComputeSMSRequestDigest("hosted-1234567890123456789", "1234567890123456789", "+10005550199", "different")
	if _, _, err := store.Claim(conflicting); !errors.Is(err, ErrOperationIDReused) {
		t.Fatalf("conflicting Claim err = %v, want ErrOperationIDReused", err)
	}
}
