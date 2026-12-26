package call

import (
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

func TestCallLeaseReducerLocalWinsAndDisconnectQuarantineShadowTrace(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	guard := callsafety.NewHostLeaseGuard()
	reconciler := callsafety.NewQuarantineReconciler()

	// Scenario 1: Local user answers incoming call 50 ms before remote claimant -> answered_elsewhere;
	// local offline call is exempt from Core disconnect kill.
	st := NewLeaseState("hosted-1234567890123456789", "agent-win-1", "proc-1", "rt-1", "rg-1")
	var dir Directive
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventIncomingRinging, CallID: "call-in-1", IncomingEventID: "inc-1"}, base)
	if !st.LineReady() {
		t.Fatal("ringing line should remain answerable")
	}
	st, dir = Reduce(guard, reconciler, st, Event{
		Kind: EventAnswerRequested, CallID: "call-in-1", IncomingEventID: "inc-1",
		OperationID: "op-local", OwnerScope: callsafety.OwnerScopeLocalUser,
	}, base.Add(100*time.Millisecond))
	if !dir.Admitted || dir.AnswerCode != telephony.AnswerOutcomeAccepted {
		t.Fatalf("local answer = %+v", dir)
	}
	st, dir = Reduce(guard, reconciler, st, Event{
		Kind: EventAnswerRequested, CallID: "call-in-1", IncomingEventID: "inc-1",
		OperationID: "op-remote", OwnerScope: callsafety.OwnerScopeRemoteCore,
	}, base.Add(150*time.Millisecond))
	if dir.Admitted || dir.AnswerCode != telephony.AnswerOutcomeAnsweredElsewhere {
		t.Fatalf("late remote answer = %+v, want answered_elsewhere", dir)
	}
	// Remote hangup cannot kill local user's call, and 10m Core silence does NOT kill local_user call!
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventHangupRequested, CallID: "call-in-1", OwnerScope: callsafety.OwnerScopeRemoteCore}, base.Add(time.Second))
	if dir.Action != callsafety.ActionNone {
		t.Fatalf("remote hangup killed local user call: %+v", dir)
	}
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventTick}, base.Add(10*time.Minute))
	if dir.Action != callsafety.ActionNone {
		t.Fatalf("Core disconnect killed local user call: %+v", dir)
	}
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventTeardownConfirmedIdle, CallID: "call-in-1"}, base.Add(10*time.Minute+time.Second))
	if !st.LineReady() || dir.LineStatus != callsafety.Ready {
		t.Fatalf("local teardown did not restore Ready: (%+v, %+v)", st, dir)
	}

	// Scenario 2: Remote outbound call rings 40 s, answers cleanly (no false hangup!),
	// then caller drops -> 15 s watchdog executes physical carrier hangup -> uncertain teardown ->
	// 3 s probes + 45 s hard ceiling scoped handle reset -> post-reset idle verification restores Ready!
	t0 := base.Add(20 * time.Minute)
	st, dir = Reduce(guard, reconciler, st, Event{
		Kind: EventOutboundAdmit, CallID: "call-out-2", OperationID: "op-dial-2",
		MediaSessionID: "ms-1", OwnerScope: callsafety.OwnerScopeRemoteCore,
	}, t0)
	if !dir.Admitted {
		t.Fatalf("outbound admit = %+v", dir)
	}
	var seq uint64 = 1
	for sec := 5; sec <= 40; sec += 5 {
		seq++
		st, _ = Reduce(guard, reconciler, st, Event{Kind: EventLeaseRenewed, CallID: "call-out-2", RenewalSeq: seq}, t0.Add(time.Duration(sec)*time.Second))
	}
	// Answer at t+40s: TransitionToActive prevents 40s-ring false hangup!
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventCallConnected, CallID: "call-out-2"}, t0.Add(40*time.Second))
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventTick}, t0.Add(41*time.Second))
	if dir.Action != callsafety.ActionNone {
		t.Fatalf("40s-ring false hangup triggered at t+41s: %+v", dir)
	}
	// Caller sends media at t+42s, then vanishes (no more renewals/media after t+40s -> lease expires at t+55s!).
	st, _ = Reduce(guard, reconciler, st, Event{Kind: EventPeerMediaReceived, CallID: "call-out-2"}, t0.Add(42*time.Second))
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventTick}, t0.Add(55*time.Second))
	if dir.Action != callsafety.ActionPhysicalCarrierHangup || dir.CallID != "call-out-2" {
		t.Fatalf("at 15s lease expiry t+55s = %+v, want ActionPhysicalCarrierHangup", dir)
	}

	// Teardown reply lost -> enters ending_unknown quarantine at t+55s.
	qStart := t0.Add(55 * time.Second)
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventTeardownUncertain, CallID: "call-out-2"}, qStart)
	if st.LineReady() || dir.Action != callsafety.ActionProbeCarrierIdle {
		t.Fatalf("teardown uncertain = (%+v, %+v)", st, dir)
	}

	// Wedged carrier active through 44s -> reaches 45s hard ceiling -> scoped ActionResetCallHandle.
	for sec := 0; sec < 45; sec += 3 {
		now := qStart.Add(time.Duration(sec) * time.Second)
		st, _ = Reduce(guard, reconciler, st, Event{Kind: EventTick}, now)
		st, _ = Reduce(guard, reconciler, st, Event{Kind: EventCarrierProbeObserved, ProbeStatus: callsafety.CarrierProbeStillActive}, now)
	}
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventTick}, qStart.Add(45*time.Second))
	if dir.Action != callsafety.ActionResetCallHandle || !dir.ScopedHandleOnly || dir.DiagnosticCode != callsafety.DiagnosticTerminationReconciledByReset || st.LineReady() {
		t.Fatalf("45s ceiling = (%+v, %+v)", st, dir)
	}
	// Unproven idle keeps line quarantined; proven post-reset idle restores Ready!
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventHandleResetObserved, ResetIdleProven: false}, qStart.Add(45*time.Second))
	if st.LineReady() {
		t.Fatal("unproven post-reset idle prematurely unlocked line")
	}
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventHandleResetObserved, ResetIdleProven: true}, qStart.Add(48*time.Second))
	if !st.LineReady() || dir.LineStatus != callsafety.Ready || dir.DiagnosticCode != callsafety.DiagnosticTerminationReconciledByReset {
		t.Fatalf("post-reset idle verification = (%+v, %+v)", st, dir)
	}
	// Late duplicate progress event for terminated call MUST be suppressed.
	st, dir = Reduce(guard, reconciler, st, Event{Kind: EventCallConnected, CallID: "call-out-2"}, qStart.Add(49*time.Second))
	if dir.Reason != "terminal_event_suppressed" || !st.LineReady() {
		t.Fatalf("late terminal event not suppressed: %+v", dir)
	}
}
