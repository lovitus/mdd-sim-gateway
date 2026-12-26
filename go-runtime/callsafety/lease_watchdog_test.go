package callsafety

import (
	"testing"
	"time"
)

func TestHostLeaseGuardDefaults(t *testing.T) {
	if DefaultLeaseTTL != 15*time.Second {
		t.Fatalf("DefaultLeaseTTL = %s, want 15s", DefaultLeaseTTL)
	}
	if DefaultRenewInterval != 5*time.Second {
		t.Fatalf("DefaultRenewInterval = %s, want 5s", DefaultRenewInterval)
	}
	if DefaultMediaSilenceGrace != 15*time.Second {
		t.Fatalf("DefaultMediaSilenceGrace = %s, want 15s", DefaultMediaSilenceGrace)
	}
}

func TestHostLeaseGuardControlLeaseExpiryTriggersPhysicalHangup(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()

	lease := guard.IssueRemoteLease("call-remote-1", "op-1", "ms-1", "agent-win-1", "gen-1", "line-1", PhaseActive, base)
	lease = guard.RecordPeerMedia(lease, base.Add(14*time.Second))

	// Inside lease window (14.999s): call remains alive.
	if dec := guard.Evaluate(lease, base.Add(15*time.Second-time.Millisecond)); dec.Action != ActionNone {
		t.Fatalf("before expiry decision = %+v, want ActionNone", dec)
	}

	// Exact expiry boundary (15s) even while peer media was just seen:
	// Core control lease expiry MUST immediately trigger physical carrier hangup.
	lease = guard.RecordPeerMedia(lease, base.Add(15*time.Second))
	dec := guard.Evaluate(lease, base.Add(15*time.Second))
	if dec.Action != ActionPhysicalCarrierHangup || dec.CallID != lease.CallID {
		t.Fatalf("at lease expiry decision = %+v, want ActionPhysicalCarrierHangup for %s", dec, lease.CallID)
	}

	// Dialing and ringing remote calls are also lease-fenced against runaway charges.
	for _, phase := range []Phase{PhaseDialing, PhaseRinging} {
		pending := guard.IssueRemoteLease("call-pending", "op-2", "ms-2", "agent-win-1", "gen-1", "line-1", phase, base)
		if d := guard.Evaluate(pending, base.Add(10*time.Second)); d.Action != ActionNone {
			t.Fatalf("phase %s within lease: decision = %+v, want ActionNone", phase, d)
		}
		if d := guard.Evaluate(pending, base.Add(15*time.Second)); d.Action != ActionPhysicalCarrierHangup {
			t.Fatalf("phase %s after lease expiry: decision = %+v, want ActionPhysicalCarrierHangup", phase, d)
		}
	}
}

func TestHostLeaseGuardRenewalAndNoPostExpiryResurrection(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()

	lease := guard.IssueRemoteLease("call-renew-1", "op-1", "ms-1", "agent-1", "gen-1", "line-1", PhaseActive, base)
	lease = guard.RecordPeerMedia(lease, base)

	if guard.NeedsRenewal(lease, base.Add(4*time.Second)) {
		t.Fatal("NeedsRenewal at 4s = true, want false before 5s cadence")
	}
	if !guard.NeedsRenewal(lease, base.Add(5*time.Second)) {
		t.Fatal("NeedsRenewal at 5s = false, want true")
	}

	renewed, ok := guard.Renew(lease, base.Add(5*time.Second))
	if !ok {
		t.Fatal("Renew at 5s failed, want true")
	}
	if !renewed.ControlLeaseExpiresAt.Equal(base.Add(20 * time.Second)) {
		t.Fatalf("renewed ControlLeaseExpiresAt = %s, want %s", renewed.ControlLeaseExpiresAt, base.Add(20*time.Second))
	}

	// Once expired at +20s, a late renewal MUST be rejected.
	if _, ok := guard.Renew(renewed, base.Add(20*time.Second)); ok {
		t.Fatal("late Renew after expiry succeeded, want false")
	}

	// Verify monotonic RenewalSeq enforcement on RenewWithSeq.
	if renewed.RenewalSeq != 2 {
		t.Fatalf("renewed.RenewalSeq = %d, want 2", renewed.RenewalSeq)
	}
	if _, ok := guard.RenewWithSeq(renewed, 2, base.Add(10*time.Second)); ok {
		t.Fatal("RenewWithSeq with duplicate seq succeeded, want false")
	}
	if _, ok := guard.RenewWithSeq(renewed, 1, base.Add(10*time.Second)); ok {
		t.Fatal("RenewWithSeq with regressed seq succeeded, want false")
	}
	seq3, ok := guard.RenewWithSeq(renewed, 3, base.Add(10*time.Second))
	if !ok || seq3.RenewalSeq != 3 {
		t.Fatalf("RenewWithSeq(3) = (%+v, %v), want RenewalSeq=3", seq3, ok)
	}
}

func TestHostLeaseGuardPeerMediaSilenceTriggersPhysicalHangup(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()

	lease := guard.IssueRemoteLease("call-p2p-1", "op-1", "ms-webrtc-1", "agent-1", "gen-1", "line-1", PhaseActive, base)
	lease = guard.RecordPeerMedia(lease, base)

	// Keep Core control lease freshly renewed at +10s (valid through +25s) while peer RTP dies.
	lease, ok := guard.Renew(lease, base.Add(10*time.Second))
	if !ok {
		t.Fatal("expected renewal at +10s to succeed")
	}

	// Just inside 15s grace window (14.999s): still allowed for ICE restart / TURN fallback.
	if dec := guard.Evaluate(lease, base.Add(15*time.Second-time.Millisecond)); dec.Action != ActionNone {
		t.Fatalf("before 15s media silence boundary decision = %+v, want ActionNone", dec)
	}

	// Exact 15s media silence boundary (>=): MUST hang up carrier call even though Core lease is still valid!
	dec := guard.Evaluate(lease, base.Add(15*time.Second))
	if dec.Action != ActionPhysicalCarrierHangup || dec.CallID != lease.CallID {
		t.Fatalf("at 15s media silence boundary decision = %+v, want ActionPhysicalCarrierHangup", dec)
	}

	// Counterexample recovery: ICE restart/TURN fallback rotates MediaSessionID and restores peer media inside grace.
	recovered, err := guard.RotateMediaSession(lease, "ms-turn-2")
	if err != nil {
		t.Fatalf("RotateMediaSession() = %v", err)
	}
	if recovered.CallID != lease.CallID || recovered.OperationID != lease.OperationID || recovered.MediaSessionID != "ms-turn-2" {
		t.Fatalf("RotateMediaSession mutated immutable call/op IDs: %+v", recovered)
	}
	recovered = guard.RecordPeerMedia(recovered, base.Add(12*time.Second))
	if dec := guard.Evaluate(recovered, base.Add(20*time.Second)); dec.Action != ActionNone {
		t.Fatalf("after media recovery inside grace decision = %+v, want ActionNone", dec)
	}
}

func TestHostLeaseGuardExemptsLocalUserOfflineCalls(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()

	for _, phase := range []Phase{PhaseDialing, PhaseRinging, PhaseActive} {
		localCall := HostCallLease{
			CallID:                "call-local-offline-1",
			OwnerScope:            OwnerScopeLocalUser,
			Phase:                 phase,
			CreatedAt:             base,
			ControlLeaseExpiresAt: base.Add(-1 * time.Hour), // Core offline / no remote lease
			LastPeerMediaAt:       time.Time{},              // No remote peer media
		}
		if err := localCall.Validate(); err != nil {
			t.Fatalf("localCall.Validate() = %v", err)
		}
		if dec := guard.Evaluate(localCall, base.Add(30*time.Minute)); dec.Action != ActionNone {
			t.Fatalf("OwnerScopeLocalUser phase=%s decision = %+v, want ActionNone (must never kill local offline calls)", phase, dec)
		}
	}

	// Unrecognized scope must also never blindly hang up an unattributed/personal call.
	untagged := HostCallLease{
		CallID:     "call-unknown-scope",
		OwnerScope: OwnerScope(""),
		Phase:      PhaseActive,
	}
	if dec := guard.Evaluate(untagged, base); dec.Action != ActionNone {
		t.Fatalf("unrecognized OwnerScope decision = %+v, want ActionNone", dec)
	}
}

func TestHostLeaseGuardIgnoresPreparingAndTerminalPhases(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()

	for _, phase := range []Phase{PhasePreparing, PhaseEnding, PhaseEndingUnknown, PhaseEnded} {
		lease := HostCallLease{
			CallID:                "call-term-1",
			OwnerScope:            OwnerScopeRemoteCore,
			Phase:                 phase,
			ControlLeaseExpiresAt: base.Add(-1 * time.Minute),
		}
		if dec := guard.Evaluate(lease, base); dec.Action != ActionNone {
			t.Fatalf("phase %s decision = %+v, want ActionNone", phase, dec)
		}
	}
}

func TestHostLeaseGuardTransitionToActivePrevents40sRingFalseHangup(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()

	// Outbound call rings for 40 seconds while Core renews the control lease every 5 s.
	lease := guard.IssueRemoteLease("call-40s-ring", "op-ring-1", "ms-1", "agent-1", "gen-1", "line-1", PhaseDialing, base)
	for sec := 5; sec <= 40; sec += 5 {
		var ok bool
		lease, ok = guard.Renew(lease, base.Add(time.Duration(sec)*time.Second))
		if !ok {
			t.Fatalf("Renew at t=%ds failed", sec)
		}
	}

	// Remote party answers at t=40s: TransitionToActive stamps ActivatedAt=t40 once!
	t40 := base.Add(40 * time.Second)
	lease = guard.TransitionToActive(lease, t40)
	if !lease.ActivatedAt.Equal(t40) {
		t.Fatalf("ActivatedAt = %s, want %s", lease.ActivatedAt, t40)
	}

	// At t=40s and t=54.999s (zero peer media yet, control lease kept alive): MUST NOT falsely hang up!
	if dec := guard.Evaluate(lease, t40); dec.Action != ActionNone {
		t.Fatalf("at answer t=40s decision = %+v, want ActionNone", dec)
	}
	lease, _ = guard.Renew(lease, base.Add(45*time.Second))
	lease, _ = guard.Renew(lease, base.Add(50*time.Second))
	if dec := guard.Evaluate(lease, base.Add(55*time.Second-time.Millisecond)); dec.Action != ActionNone {
		t.Fatalf("inside post-answer 15s grace t=54.999s decision = %+v, want ActionNone", dec)
	}

	// Calling TransitionToActive again at t=50s MUST NOT reset ActivatedAt!
	lease = guard.TransitionToActive(lease, base.Add(50*time.Second))
	if !lease.ActivatedAt.Equal(t40) {
		t.Fatalf("second TransitionToActive mutated ActivatedAt to %s, want %s", lease.ActivatedAt, t40)
	}

	// At exact t=55s (15s after answer with zero peer media): MUST execute physical carrier hangup!
	if dec := guard.Evaluate(lease, base.Add(55*time.Second)); dec.Action != ActionPhysicalCarrierHangup {
		t.Fatalf("at t=55s (15s silence post-answer) decision = %+v, want ActionPhysicalCarrierHangup", dec)
	}
}
