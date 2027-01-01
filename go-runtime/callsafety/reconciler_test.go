package callsafety

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestQuarantineReconcilerProbeScheduleAndImmediateIdleSelfHealing(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	rec := NewQuarantineReconciler()
	if err := rec.Validate(); err != nil {
		t.Fatalf("default reconciler Validate() = %v", err)
	}

	state := rec.Enter("call-q-1", "handle-sip-1", "line-1", "agent-1", "gen-1", base)
	if state.State != QuarantineEndingUnknown || state.LineStatus != LineQuarantined {
		t.Fatalf("initial quarantine state = %+v", state)
	}

	// t=0s: immediate initial carrier-idle probe.
	state, dir := rec.Step(state, base)
	if dir.Action != ActionProbeCarrierIdle {
		t.Fatalf("t=0s step = %+v, want ActionProbeCarrierIdle", dir)
	}

	// Probe reports carrier still active -> idempotent teardown retry 1/3, next probe at +3s.
	state, dir = rec.ObserveProbe(state, CarrierProbeStillActive, base)
	if dir.Action != ActionRetryLocalTeardown || state.TeardownRetries != 1 || state.LineStatus != LineQuarantined {
		t.Fatalf("t=0s observe active = (%+v, %+v)", state, dir)
	}

	// t=2s: too early for next 3s probe.
	state, dir = rec.Step(state, base.Add(2*time.Second))
	if dir.Action != ActionNone {
		t.Fatalf("t=2s step = %+v, want ActionNone", dir)
	}

	// t=3s: second carrier-idle probe fires on exact 3s schedule.
	state, dir = rec.Step(state, base.Add(3*time.Second))
	if dir.Action != ActionProbeCarrierIdle || state.ProbeCount != 2 {
		t.Fatalf("t=3s step = (%+v, %+v)", state, dir)
	}

	// Confirmed physical/SIP idle immediately self-heals to EndedReconciled + Ready!
	state, dir = rec.ObserveProbe(state, CarrierProbeIdle, base.Add(3*time.Second))
	if state.State != EndedReconciled || state.LineStatus != Ready || !state.Reconciled ||
		state.DiagnosticCode != DiagnosticTerminationReconciledIdle || dir.Action != ActionNone {
		t.Fatalf("idle self-heal failed: state=%+v dir=%+v", state, dir)
	}
}

func TestQuarantineReconcilerMaxRetriesAnd45sHardCeilingScopedHandleReset(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	rec := NewQuarantineReconciler()
	state := rec.Enter("call-wedged-1", "handle-sip-99", "line-7", "agent-1", "gen-1", base)

	teardownCount := 0
	probeCount := 0

	// Drive deterministic 1-second ticks from t=0s through t=44s while carrier stays wedged active.
	for sec := 0; sec < 45; sec++ {
		now := base.Add(time.Duration(sec) * time.Second)
		var dir ReconcileDirective
		state, dir = rec.Step(state, now)
		if dir.Action == ActionResetCallHandle {
			t.Fatalf("unexpected early ActionResetCallHandle at t=%ds before 45s hard ceiling", sec)
		}
		if dir.Action == ActionProbeCarrierIdle {
			probeCount++
			if sec%3 != 0 {
				t.Fatalf("probe fired at t=%ds, want exact 3s multiples", sec)
			}
			state, dir = rec.ObserveProbe(state, CarrierProbeStillActive, now)
			if dir.Action == ActionRetryLocalTeardown {
				teardownCount++
			}
		}
		if state.LineStatus != LineQuarantined || state.State != QuarantineEndingUnknown {
			t.Fatalf("t=%ds unexpectedly unlocked wedged line: %+v", sec, state)
		}
	}

	if probeCount != 15 { // 0,3,6,...,42 -> 15 probes
		t.Fatalf("probeCount = %d, want 15", probeCount)
	}
	if teardownCount != DefaultMaxTeardownRetries || state.TeardownRetries != DefaultMaxTeardownRetries {
		t.Fatalf("teardown retries = %d (state=%d), want capped at %d", teardownCount, state.TeardownRetries, DefaultMaxTeardownRetries)
	}

	// At t=45s hard ceiling: MUST emit scoped ActionResetCallHandle + termination_reconciled_by_reset.
	t45 := base.Add(45 * time.Second)
	state, dir := rec.Step(state, t45)
	if dir.Action != ActionResetCallHandle || !dir.ScopedHandleOnly ||
		dir.CallHandleID != "handle-sip-99" ||
		dir.DiagnosticCode != DiagnosticTerminationReconciledByReset ||
		state.State != QuarantineResettingHandle ||
		state.LineStatus != LineQuarantined {
		t.Fatalf("t=45s ceiling directive = %+v, state = %+v", dir, state)
	}

	// Before idle verification succeeds, line remains quarantined (never blindly Ready).
	state, dir = rec.ObserveHandleResetVerification(state, false, t45)
	if state.LineStatus != LineQuarantined || state.State != QuarantineResettingHandle {
		t.Fatalf("unverified reset prematurely unlocked line: %+v", state)
	}

	// Once post-reset physical idle is verified, line transitions to EndedReconciled + Ready
	// preserving termination_reconciled_by_reset.
	t48 := base.Add(48 * time.Second)
	state, dir = rec.Step(state, t48)
	if dir.Action != ActionProbeCarrierIdle {
		t.Fatalf("post-reset follow-up probe at t=48s = %+v, want ActionProbeCarrierIdle", dir)
	}
	state, dir = rec.ObserveHandleResetVerification(state, true, t48)
	if state.State != EndedReconciled || state.LineStatus != Ready || !state.Reconciled ||
		state.DiagnosticCode != DiagnosticTerminationReconciledByReset || dir.Action != ActionNone {
		t.Fatalf("post-reset idle verification failed: state=%+v dir=%+v", state, dir)
	}
}

func TestQuarantineReconcilerBoundsValidationAndClamping(t *testing.T) {
	badConfigs := []QuarantineReconciler{
		{ProbeInterval: 1 * time.Second, MaxTeardownRetries: 3, HardCeiling: 45 * time.Second},
		{ProbeInterval: 6 * time.Second, MaxTeardownRetries: 3, HardCeiling: 45 * time.Second},
		{ProbeInterval: 3 * time.Second, MaxTeardownRetries: 0, HardCeiling: 45 * time.Second},
		{ProbeInterval: 3 * time.Second, MaxTeardownRetries: 3, HardCeiling: 20 * time.Second},
		{ProbeInterval: 3 * time.Second, MaxTeardownRetries: 3, HardCeiling: 90 * time.Second},
	}
	for i, cfg := range badConfigs {
		if err := cfg.Validate(); err == nil {
			t.Fatalf("bad config %d (%+v) passed Validate()", i, cfg)
		}
	}

	// Out-of-bounds configs still clamp safely within Phase 0 [2-5s] and [30-45s] limits.
	over := QuarantineReconciler{ProbeInterval: 10 * time.Second, HardCeiling: 120 * time.Second}
	if over.effectiveProbeInterval() != MaxReconcileProbeInterval || over.effectiveHardCeiling() != MaxQuarantineHardCeiling {
		t.Fatalf("clamped upper bounds = (%s, %s), want (5s, 45s)", over.effectiveProbeInterval(), over.effectiveHardCeiling())
	}
	under := QuarantineReconciler{ProbeInterval: 500 * time.Millisecond, HardCeiling: 5 * time.Second}
	if under.effectiveProbeInterval() != MinReconcileProbeInterval || under.effectiveHardCeiling() != MinQuarantineHardCeiling {
		t.Fatalf("clamped lower bounds = (%s, %s), want (2s, 30s)", under.effectiveProbeInterval(), under.effectiveHardCeiling())
	}
}

func TestCoreStaleLeaseSweeperExpiryAndGenerationMismatch(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	sweeper := NewCoreStaleLeaseSweeper()

	leaseA := CoreActiveLease{
		AgentID:           "agent-1",
		ProcessGeneration: "gen-1",
		LineID:            "line-a",
		CallID:            "call-a",
		OperationID:       "op-a",
		LeaseExpiresAt:    base.Add(DefaultLeaseTTL),
	}
	leaseB := CoreActiveLease{
		AgentID:           "agent-2",
		ProcessGeneration: "gen-2a",
		LineID:            "line-b",
		CallID:            "call-b",
		OperationID:       "op-b",
		LeaseExpiresAt:    base.Add(DefaultLeaseTTL),
	}
	if err := sweeper.Acquire(leaseA, base); err != nil {
		t.Fatalf("Acquire(leaseA) = %v", err)
	}
	if err := sweeper.Acquire(leaseB, base); err != nil {
		t.Fatalf("Acquire(leaseB) = %v", err)
	}

	// Concurrent live lock on same line must fail closed with ErrLineAlreadyLocked.
	dupLine := leaseA
	dupLine.CallID = "call-a-2"
	if err := sweeper.Acquire(dupLine, base.Add(1*time.Second)); !errors.Is(err, ErrLineAlreadyLocked) {
		t.Fatalf("duplicate line Acquire err = %v, want ErrLineAlreadyLocked", err)
	}

	// Counterexample #3: agent-1 restarts with gen-2 at t+2s.
	// Its gen-1 lock MUST be evicted immediately without waiting 15s, while agent-2 stays intact.
	sweptGen := sweeper.RegisterAgentGeneration("agent-1", "gen-2", base.Add(2*time.Second))
	if len(sweptGen) != 1 || sweptGen[0].Lease.CallID != "call-a" || sweptGen[0].Reason != SweepReasonGenerationMismatch {
		t.Fatalf("RegisterAgentGeneration swept = %+v, want call-a generation_mismatch", sweptGen)
	}
	if _, busy := sweeper.ActiveLeaseForLine("line-a"); busy {
		t.Fatal("line-a remained busy after generation mismatch sweep")
	}
	if _, busy := sweeper.ActiveLeaseForLine("line-b"); !busy {
		t.Fatal("agent-2 line-b was erroneously swept when agent-1 restarted")
	}

	// Delayed Acquire/Renew from superseded gen-1 MUST be rejected.
	if err := sweeper.Acquire(leaseA, base.Add(3*time.Second)); !errors.Is(err, ErrStaleProcessGeneration) {
		t.Fatalf("stale generation Acquire err = %v, want ErrStaleProcessGeneration", err)
	}
	if err := sweeper.Renew("agent-1", "gen-1", "call-a", base.Add(20*time.Second), base.Add(3*time.Second)); err == nil {
		t.Fatal("stale generation Renew succeeded, want error")
	}

	// New call under gen-2 acquires line-a cleanly, and stale gen-1 Release cannot unlock it.
	leaseA2 := CoreActiveLease{
		AgentID:           "agent-1",
		ProcessGeneration: "gen-2",
		LineID:            "line-a",
		CallID:            "call-a-gen2",
		OperationID:       "op-a-2",
		LeaseExpiresAt:    base.Add(20 * time.Second),
	}
	if err := sweeper.Acquire(leaseA2, base.Add(4*time.Second)); err != nil {
		t.Fatalf("Acquire(leaseA2) = %v", err)
	}
	if sweeper.Release("agent-1", "gen-1", "call-a-gen2") {
		t.Fatal("stale generation Release unlocked a newer generation lease")
	}

	// Renew agent-1 gen-2 lease cleanly; let agent-2 become unreachable and expire at t+15s.
	if err := sweeper.Renew("agent-1", "gen-2", "call-a-gen2", base.Add(30*time.Second), base.Add(10*time.Second)); err != nil {
		t.Fatalf("Renew(leaseA2) = %v", err)
	}
	if sweptEarly := sweeper.Sweep(base.Add(14 * time.Second)); len(sweptEarly) != 0 {
		t.Fatalf("Sweep at +14s = %+v, want empty", sweptEarly)
	}

	sweptExpired := sweeper.Sweep(base.Add(15 * time.Second))
	if len(sweptExpired) != 1 || sweptExpired[0].Lease.CallID != "call-b" || sweptExpired[0].Reason != SweepReasonLeaseExpired {
		t.Fatalf("Sweep at +15s = %+v, want call-b lease_expired", sweptExpired)
	}
	if _, busy := sweeper.ActiveLeaseForLine("line-b"); busy {
		t.Fatal("line-b remained ghost-busy after TTL expiry sweep")
	}
	if !sweeper.Release("agent-1", "gen-2", "call-a-gen2") || sweeper.ActiveCount() != 0 {
		t.Fatalf("exact Release failed or ActiveCount = %d", sweeper.ActiveCount())
	}
}

func TestCoreStaleLeaseSweeperRuntimeGenerationAndRenewalSeq(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	sweeper := NewCoreStaleLeaseSweeper()

	lease := CoreActiveLease{
		AgentID:           "agent-win-1",
		ProcessGeneration: "proc-1",
		RuntimeID:         "rt-uuid-1",
		RuntimeGeneration: "rtgen-1",
		LineID:            "hosted-1234567890123456789",
		CallID:            "call-rt-1",
		LeaseExpiresAt:    base.Add(DefaultLeaseTTL),
	}
	if err := sweeper.Acquire(lease, base); err != nil {
		t.Fatalf("Acquire() = %v", err)
	}

	// Non-monotonic RenewalSeq must be rejected.
	if err := sweeper.RenewWithSeq("agent-win-1", "proc-1", "call-rt-1", 1, base.Add(20*time.Second), base.Add(5*time.Second)); !errors.Is(err, ErrStaleRenewalSeq) {
		t.Fatalf("RenewWithSeq(1) err = %v, want ErrStaleRenewalSeq", err)
	}
	if err := sweeper.RenewWithSeq("agent-win-1", "proc-1", "call-rt-1", 2, base.Add(20*time.Second), base.Add(5*time.Second)); err != nil {
		t.Fatalf("RenewWithSeq(2) err = %v", err)
	}

	// Runtime restart inside the same Agent process sweeps immediately without waiting for TTL.
	swept := sweeper.RegisterRuntimeGeneration("agent-win-1", "rt-uuid-1", "rtgen-2", base.Add(6*time.Second))
	if len(swept) != 1 || swept[0].Lease.CallID != "call-rt-1" || swept[0].Reason != SweepReasonGenerationMismatch {
		t.Fatalf("RegisterRuntimeGeneration swept = %+v", swept)
	}
	if err := sweeper.Acquire(lease, base.Add(7*time.Second)); !errors.Is(err, ErrStaleProcessGeneration) {
		t.Fatalf("stale runtime generation Acquire err = %v, want ErrStaleProcessGeneration", err)
	}
}

func TestCoreStaleLeaseSweeperConnectionEpochFencingAndEviction(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	sweeper := NewCoreStaleLeaseSweeper()

	sweeper.RegisterAgentConnection("agent-1", "proc-1", 10, base)
	lease1 := CoreActiveLease{
		AgentID:           "agent-1",
		ProcessGeneration: "proc-1",
		ConnectionEpoch:   10,
		LineID:            "hosted-1234567890123456789",
		CallID:            "call-epoch-10",
		LeaseExpiresAt:    base.Add(DefaultLeaseTTL),
	}
	if err := sweeper.Acquire(lease1, base); err != nil {
		t.Fatalf("Acquire(epoch 10) = %v", err)
	}

	// Stale lower connection epoch MUST be ignored without disturbing live epoch 10.
	if evicted, accepted := sweeper.RegisterAgentConnection("agent-1", "proc-old", 9, base.Add(time.Second)); accepted || len(evicted) != 0 {
		t.Fatalf("stale epoch 9 RegisterAgentConnection = (%+v, %v), want ignored", evicted, accepted)
	}
	// Evicting a newer/unrelated epoch does not touch epoch 10; evicting epoch 10 returns evicted leases for cleanup.
	if evicted := sweeper.EvictAgentConnection("agent-1", 9, base.Add(time.Second)); len(evicted) != 0 {
		t.Fatalf("EvictAgentConnection(9) evicted = %+v, want empty", evicted)
	}
	evicted := sweeper.EvictAgentConnection("agent-1", 10, base.Add(2*time.Second))
	if len(evicted) != 1 || evicted[0].Lease.CallID != "call-epoch-10" || sweeper.ActiveCount() != 0 {
		t.Fatalf("EvictAgentConnection(10) = %+v (active=%d)", evicted, sweeper.ActiveCount())
	}
}

func TestQuarantineUnified45sBudgetFromPeerLossT0(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 16, 0, 0, 0, time.UTC)
	guard := NewHostLeaseGuard()
	reconciler := NewQuarantineReconciler()

	// Active P2P remote call loses peer RTP at T+0 (LastPeerMediaAt = t0).
	lease := HostCallLease{
		CallID:                "call-p2p-drop",
		LineID:                "hosted-1234567890123456789",
		OwnerScope:            OwnerScopeRemoteCore,
		ControlLeaseExpiresAt: t0.Add(60 * time.Second),
		LastPeerMediaAt:       t0,
		ActivatedAt:           t0.Add(-10 * time.Second),
		Phase:                 PhaseActive,
		MediaActive:           true,
	}
	// At T+14s: still within 15s grace (bounded ICE restart window).
	if d := guard.Evaluate(lease, t0.Add(14*time.Second)); d.Action != ActionNone {
		t.Fatalf("T+14s action = %v, want ActionNone", d.Action)
	}
	// At T+15s: physical carrier hangup MUST fire!
	d15 := guard.Evaluate(lease, t0.Add(15*time.Second))
	if d15.Action != ActionPhysicalCarrierHangup {
		t.Fatalf("T+15s action = %v, want ActionPhysicalCarrierHangup", d15.Action)
	}

	// Suppose hangup is wedged in ending_unknown at T+15s: anchor quarantine at T+0!
	rec := reconciler.EnterFromPeerLoss("call-p2p-drop", "hdl-1", lease.LineID, "agent-1", "proc-1", t0, t0.Add(15*time.Second))
	// At T+44s (29s into quarantine, 44s since peer loss): probe only, NOT yet reset.
	rec, d44 := reconciler.Step(rec, t0.Add(44*time.Second))
	if d44.Action != ActionProbeCarrierIdle {
		t.Fatalf("T+44s action = %v, want ActionProbeCarrierIdle", d44.Action)
	}
	// At T+45s (30s into quarantine, 45s since peer loss T+0): scoped handle reset MUST fire (NOT T+60s!).
	rec, d45 := reconciler.Step(rec, t0.Add(45*time.Second))
	if d45.Action != ActionResetCallHandle || !d45.ScopedHandleOnly {
		t.Fatalf("T+45s action = %+v, want scoped ActionResetCallHandle within unified 45s budget", d45)
	}
	// Post-reset idle verification restores Ready immediately at T+45s!
	rec, dDone := reconciler.ObserveHandleResetVerification(rec, true, t0.Add(45*time.Second))
	if rec.State != EndedReconciled || rec.LineStatus != Ready || dDone.DiagnosticCode != DiagnosticTerminationReconciledByReset {
		t.Fatalf("post-reset state = (%+v, %+v), want EndedReconciled + Ready", rec, dDone)
	}
}

func TestCoreStaleLeaseSweeperConcurrentAccess(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	sweeper := NewCoreStaleLeaseSweeper()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			agent := fmt.Sprintf("agent-%d", i)
			line := fmt.Sprintf("line-%d", i)
			call := fmt.Sprintf("call-%d", i)
			_ = sweeper.Acquire(CoreActiveLease{
				AgentID:           agent,
				ProcessGeneration: "gen-1",
				LineID:            line,
				CallID:            call,
				LeaseExpiresAt:    base.Add(15 * time.Second),
			}, base)
			_ = sweeper.Renew(agent, "gen-1", call, base.Add(20*time.Second), base.Add(5*time.Second))
			_, _ = sweeper.ActiveLeaseForLine(line)
			_ = sweeper.Sweep(base.Add(25 * time.Second))
		}()
	}
	wg.Wait()
	if sweeper.ActiveCount() != 0 {
		t.Fatalf("ActiveCount after sweeps = %d, want 0", sweeper.ActiveCount())
	}
}
