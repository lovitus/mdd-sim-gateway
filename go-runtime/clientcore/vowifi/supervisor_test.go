package vowifi

import (
	"testing"
	"time"
)

func TestSupervisorShadowTraceParityWindowsAndAndroid(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	for _, profile := range []PlatformProfile{ProfileWindows, ProfileAndroid} {
		t.Run(string(profile), func(t *testing.T) {
			cfg := Config{
				Profile: profile,
				// Disabled rekey (0/0) MUST be preserved across all state transitions!
				Rekey:          RekeyPolicy{ChildRekeyMinutes: 0, IKERekeyMinutes: 0},
				JitterFraction: func(uint64) float64 { return 0.5 },
			}
			st := NewState(cfg.Rekey)

			// 1. Enable starts Attempt 1 preserving 0/0 disabled rekey.
			var dir Directive
			st, dir = Reduce(cfg, st, Event{Kind: EventEnableRequested}, base)
			if dir.Action != ActionStartAttempt || dir.AttemptID != 1 || dir.Rekey.ChildRekeyMinutes != 0 || dir.Rekey.IKERekeyMinutes != 0 {
				t.Fatalf("enable = (%+v, %+v)", st, dir)
			}

			// 2. Stale attempt failure (attempt 99) MUST be ignored!
			st, dir = Reduce(cfg, st, Event{Kind: EventAttemptFailed, AttemptID: 99, Failure: FailurePermanent, ErrorCode: "403"}, base.Add(time.Second))
			if dir.Action != ActionNone || st.Status != StatusConnecting {
				t.Fatalf("stale attempt mutated state: (%+v, %+v)", st, dir)
			}

			// 3. Transient failure enters local backoff; manual retry MAY wake local backoff immediately!
			st, dir = Reduce(cfg, st, Event{Kind: EventAttemptFailed, AttemptID: 1, Failure: FailureTransient, ErrorCode: "timeout"}, base.Add(2*time.Second))
			if dir.Action != ActionScheduleWake || st.Status != StatusBackoff {
				t.Fatalf("transient fail = (%+v, %+v)", st, dir)
			}
			st, dir = Reduce(cfg, st, Event{Kind: EventManualRetry}, base.Add(3*time.Second))
			if dir.Action != ActionStartAttempt || dir.AttemptID != 2 {
				t.Fatalf("manual retry during local backoff = (%+v, %+v)", st, dir)
			}

			// 4. Carrier Retry-After holdoff (60s): manual retry MUST preserve carrier holdoff!
			st, dir = Reduce(cfg, st, Event{Kind: EventAttemptFailed, AttemptID: 2, Failure: FailureCarrierHoldoff, ErrorCode: "503", RetryAfter: 60 * time.Second}, base.Add(4*time.Second))
			if dir.Action != ActionScheduleWake || st.Status != StatusHoldoff || !dir.WakeAt.Equal(base.Add(64*time.Second)) {
				t.Fatalf("carrier holdoff = (%+v, %+v)", st, dir)
			}
			st, dir = Reduce(cfg, st, Event{Kind: EventManualRetry}, base.Add(10*time.Second))
			if dir.Action != ActionScheduleWake || st.Status != StatusHoldoff || !dir.WakeAt.Equal(base.Add(64*time.Second)) {
				t.Fatalf("manual retry bypassed carrier holdoff: (%+v, %+v)", st, dir)
			}

			// 5. Timer at t=64s starts Attempt 3; PIN failure locks until explicit EventPINUnlocked.
			st, dir = Reduce(cfg, st, Event{Kind: EventTimerFired}, base.Add(64*time.Second))
			if dir.Action != ActionStartAttempt || dir.AttemptID != 3 {
				t.Fatalf("post-holdoff timer = (%+v, %+v)", st, dir)
			}
			st, dir = Reduce(cfg, st, Event{Kind: EventAttemptFailed, AttemptID: 3, Failure: FailurePINRequired, ErrorCode: "pin_required"}, base.Add(65*time.Second))
			if dir.Action != ActionRequirePINUnlock || !st.PINLocked || st.Status != StatusPINBlocked {
				t.Fatalf("PIN failure = (%+v, %+v)", st, dir)
			}
			st, dir = Reduce(cfg, st, Event{Kind: EventManualRetry}, base.Add(66*time.Second))
			if dir.Action != ActionRequirePINUnlock {
				t.Fatalf("manual retry bypassed PIN lock: %+v", dir)
			}
			st, dir = Reduce(cfg, st, Event{Kind: EventPINUnlocked}, base.Add(67*time.Second))
			if dir.Action != ActionStartAttempt || dir.AttemptID != 4 {
				t.Fatalf("PIN unlock = (%+v, %+v)", st, dir)
			}

			// 6. Permanent rejection halts forever even on manual retry!
			st, dir = Reduce(cfg, st, Event{Kind: EventAttemptFailed, AttemptID: 4, Failure: FailurePermanent, ErrorCode: "403_forbidden"}, base.Add(68*time.Second))
			if dir.Action != ActionHaltPermanent || st.Status != StatusPermanent {
				t.Fatalf("permanent failure = (%+v, %+v)", st, dir)
			}
			st, dir = Reduce(cfg, st, Event{Kind: EventManualRetry}, base.Add(120*time.Second))
			if dir.Action != ActionHaltPermanent {
				t.Fatalf("manual retry bypassed permanent rejection: %+v", dir)
			}
		})
	}

	// Android 15s USB recovery cooldown verification.
	t.Run("android_15s_usb_cooldown", func(t *testing.T) {
		cfg := Config{Profile: ProfileAndroid}
		st := NewState(RekeyPolicy{})
		st, _ = Reduce(cfg, st, Event{Kind: EventEnableRequested}, base)
		var dir Directive
		st, dir = Reduce(cfg, st, Event{Kind: EventAttemptFailed, AttemptID: 1, Failure: FailureUSBDisconnected, ErrorCode: "usb_lost"}, base.Add(time.Second))
		if dir.Action != ActionScheduleUSBCool || !dir.WakeAt.Equal(base.Add(16*time.Second)) {
			t.Fatalf("android USB cooldown = (%+v, %+v), want 15s cooldown", st, dir)
		}
		st, dir = Reduce(cfg, st, Event{Kind: EventTimerFired}, base.Add(15*time.Second))
		if dir.Action != ActionScheduleUSBCool {
			t.Fatalf("early timer fired before 15s USB cooldown: %+v", dir)
		}
		st, dir = Reduce(cfg, st, Event{Kind: EventTimerFired}, base.Add(16*time.Second))
		if dir.Action != ActionStartAttempt || dir.AttemptID != 2 {
			t.Fatalf("timer at 16s after USB cooldown = (%+v, %+v)", st, dir)
		}
	})
}
