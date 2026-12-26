// Package vowifi implements the pure-Go, CGO_ENABLED=0 deterministic VoWiFi
// registration supervisor reducer shared across Windows desktop and Android
// native-core without hidden goroutines, timers, or I/O.
package vowifi

import (
	"time"
)

// PlatformProfile tunes platform-specific retry parameters without diverging
// core safety semantics (carrier holdoffs, permanent rejections, PIN guards,
// and disabled rekey preservation).
type PlatformProfile string

const (
	ProfileWindows PlatformProfile = "windows"
	ProfileAndroid PlatformProfile = "android"
)

// FailureClass classifies one registration or tunnel failure for supervisor decisions.
type FailureClass string

const (
	FailureTransient       FailureClass = "transient"
	FailureCarrierHoldoff  FailureClass = "carrier_holdoff"
	FailurePermanent       FailureClass = "permanent"
	FailurePINRequired     FailureClass = "pin_required"
	FailureUSBDisconnected FailureClass = "usb_disconnected"
)

// SupervisorStatus is the durable/observable phase of the registration supervisor.
type SupervisorStatus string

const (
	StatusStopped     SupervisorStatus = "stopped"
	StatusConnecting  SupervisorStatus = "connecting"
	StatusRegistered  SupervisorStatus = "registered"
	StatusBackoff     SupervisorStatus = "backoff"
	StatusHoldoff     SupervisorStatus = "carrier_holdoff"
	StatusPermanent   SupervisorStatus = "permanent_stop"
	StatusPINBlocked  SupervisorStatus = "pin_blocked"
	StatusUSBCooldown SupervisorStatus = "usb_cooldown"
)

// ActionType is the deterministic command emitted by Reduce for the host
// scheduler/adapter to execute.
type ActionType string

const (
	ActionNone             ActionType = "none"
	ActionStartAttempt     ActionType = "start_attempt"
	ActionStopAttempt      ActionType = "stop_attempt"
	ActionScheduleWake     ActionType = "schedule_wake"
	ActionHaltPermanent    ActionType = "halt_permanent"
	ActionRequirePINUnlock ActionType = "require_pin_unlock"
	ActionScheduleUSBCool  ActionType = "schedule_usb_cooldown"
)

// RekeyPolicy explicitly preserves disabled child/IKE rekey intent (0 means
// disabled and must never be silently overwritten to a positive default).
type RekeyPolicy struct {
	ChildRekeyMinutes int
	IKERekeyMinutes   int
}

// Config configures one deterministic supervisor instance.
type Config struct {
	Profile             PlatformProfile
	BaseBackoff         time.Duration
	MaxBackoff          time.Duration
	USBRecoveryCooldown time.Duration // Android default: 15s
	Rekey               RekeyPolicy
	// JitterFraction returns a deterministic value in [0, 1] for Windows jitter
	// (injected so tests remain 100% deterministic).
	JitterFraction func(attempt uint64) float64
}

func (c Config) baseBackoff() time.Duration {
	if c.BaseBackoff > 0 {
		return c.BaseBackoff
	}
	if c.Profile == ProfileAndroid {
		return 3 * time.Second
	}
	return 2 * time.Second
}

func (c Config) maxBackoff() time.Duration {
	if c.MaxBackoff > 0 {
		return c.MaxBackoff
	}
	return 5 * time.Minute
}

func (c Config) usbCooldown() time.Duration {
	if c.USBRecoveryCooldown > 0 {
		return c.USBRecoveryCooldown
	}
	if c.Profile == ProfileAndroid {
		return 15 * time.Second
	}
	return 0
}

// State is the pure value-type state of the VoWiFi registration supervisor.
type State struct {
	DesiredEnabled    bool
	Status            SupervisorStatus
	ActiveAttemptID   uint64
	NextAttemptID     uint64
	ConsecutiveFails  int
	PINLocked         bool
	CarrierHoldoffEnd time.Time
	BackoffUntil      time.Time
	USBCooldownUntil  time.Time
	PermanentCode     string
	LastErrorCode     string
	Rekey             RekeyPolicy
}

// NewState initializes a stopped supervisor preserving explicit RekeyPolicy.
func NewState(rekey RekeyPolicy) State {
	return State{
		Status: StatusStopped,
		Rekey:  rekey,
	}
}

// EventKind identifies one input event fed into Reduce.
type EventKind string

const (
	EventEnableRequested  EventKind = "enable_requested"
	EventDisableRequested EventKind = "disable_requested"
	EventAttemptSucceeded EventKind = "attempt_succeeded"
	EventAttemptFailed    EventKind = "attempt_failed"
	EventTimerFired       EventKind = "timer_fired"
	EventManualRetry      EventKind = "manual_retry"
	EventPINUnlocked      EventKind = "pin_unlocked"
	EventUSBRecovered     EventKind = "usb_recovered"
)

// Event is one deterministic input to the registration supervisor reducer.
type Event struct {
	Kind       EventKind
	AttemptID  uint64
	Failure    FailureClass
	ErrorCode  string
	RetryAfter time.Duration
}

// Directive is the pure deterministic output emitted by Reduce.
type Directive struct {
	Action    ActionType
	AttemptID uint64
	WakeAt    time.Time
	Rekey     RekeyPolicy
	Reason    string
}

// Reduce advances the VoWiFi supervisor state machine deterministically at now.
func Reduce(cfg Config, state State, ev Event, now time.Time) (State, Directive) {
	// Never mutate or override disabled rekey intent (0 stays 0).
	if state.Rekey != cfg.Rekey && state.NextAttemptID == 0 {
		state.Rekey = cfg.Rekey
	}

	switch ev.Kind {
	case EventDisableRequested:
		hadActive := state.ActiveAttemptID
		state.DesiredEnabled = false
		state.Status = StatusStopped
		state.ActiveAttemptID = 0
		state.BackoffUntil = time.Time{}
		state.USBCooldownUntil = time.Time{}
		if hadActive != 0 {
			return state, Directive{Action: ActionStopAttempt, AttemptID: hadActive, Rekey: state.Rekey, Reason: "disabled_by_user"}
		}
		return state, Directive{Action: ActionNone, Rekey: state.Rekey}

	case EventEnableRequested:
		state.DesiredEnabled = true
		if state.Status == StatusRegistered || state.Status == StatusConnecting {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey}
		}
		if state.PINLocked {
			state.Status = StatusPINBlocked
			return state, Directive{Action: ActionRequirePINUnlock, Rekey: state.Rekey, Reason: "pin_locked"}
		}
		if state.Status == StatusPermanent {
			return state, Directive{Action: ActionHaltPermanent, Rekey: state.Rekey, Reason: state.PermanentCode}
		}
		if !state.CarrierHoldoffEnd.IsZero() && now.Before(state.CarrierHoldoffEnd) {
			state.Status = StatusHoldoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.CarrierHoldoffEnd, Rekey: state.Rekey, Reason: "carrier_holdoff_active"}
		}
		if !state.USBCooldownUntil.IsZero() && now.Before(state.USBCooldownUntil) {
			state.Status = StatusUSBCooldown
			return state, Directive{Action: ActionScheduleUSBCool, WakeAt: state.USBCooldownUntil, Rekey: state.Rekey, Reason: "usb_recovery_cooldown"}
		}
		return startNewAttempt(state, "enable_requested")

	case EventManualRetry:
		// Unified Windows + Android invariant: manual retry wakes local backoff
		// ONLY; it ALWAYS preserves carrier Retry-After holdoffs, permanent
		// rejections, and PIN locks!
		if !state.DesiredEnabled {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey, Reason: "not_enabled"}
		}
		if state.Status == StatusRegistered || state.Status == StatusConnecting {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey}
		}
		if state.PINLocked {
			state.Status = StatusPINBlocked
			return state, Directive{Action: ActionRequirePINUnlock, Rekey: state.Rekey, Reason: "pin_locked"}
		}
		if state.Status == StatusPermanent {
			return state, Directive{Action: ActionHaltPermanent, Rekey: state.Rekey, Reason: state.PermanentCode}
		}
		if !state.CarrierHoldoffEnd.IsZero() && now.Before(state.CarrierHoldoffEnd) {
			state.Status = StatusHoldoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.CarrierHoldoffEnd, Rekey: state.Rekey, Reason: "carrier_holdoff_preserved"}
		}
		if !state.USBCooldownUntil.IsZero() && now.Before(state.USBCooldownUntil) {
			state.Status = StatusUSBCooldown
			return state, Directive{Action: ActionScheduleUSBCool, WakeAt: state.USBCooldownUntil, Rekey: state.Rekey, Reason: "usb_recovery_cooldown"}
		}
		state.BackoffUntil = time.Time{}
		return startNewAttempt(state, "manual_retry")

	case EventPINUnlocked:
		state.PINLocked = false
		if !state.DesiredEnabled {
			state.Status = StatusStopped
			return state, Directive{Action: ActionNone, Rekey: state.Rekey}
		}
		if state.Status == StatusPermanent {
			return state, Directive{Action: ActionHaltPermanent, Rekey: state.Rekey, Reason: state.PermanentCode}
		}
		if !state.CarrierHoldoffEnd.IsZero() && now.Before(state.CarrierHoldoffEnd) {
			state.Status = StatusHoldoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.CarrierHoldoffEnd, Rekey: state.Rekey, Reason: "carrier_holdoff_active"}
		}
		return startNewAttempt(state, "pin_unlocked")

	case EventUSBRecovered:
		if cfg.usbCooldown() > 0 {
			coolEnd := now.Add(cfg.usbCooldown())
			if coolEnd.After(state.USBCooldownUntil) {
				state.USBCooldownUntil = coolEnd
			}
		}
		if !state.DesiredEnabled || state.PINLocked || state.Status == StatusPermanent {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey}
		}
		if !state.USBCooldownUntil.IsZero() && now.Before(state.USBCooldownUntil) {
			state.Status = StatusUSBCooldown
			return state, Directive{Action: ActionScheduleUSBCool, WakeAt: state.USBCooldownUntil, Rekey: state.Rekey, Reason: "usb_recovery_cooldown"}
		}
		return startNewAttempt(state, "usb_recovered")

	case EventAttemptSucceeded:
		// Reject stale attempts!
		if ev.AttemptID == 0 || ev.AttemptID != state.ActiveAttemptID || !state.DesiredEnabled {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey, Reason: "stale_attempt_ignored"}
		}
		state.Status = StatusRegistered
		state.ConsecutiveFails = 0
		state.BackoffUntil = time.Time{}
		state.CarrierHoldoffEnd = time.Time{}
		state.LastErrorCode = ""
		return state, Directive{Action: ActionNone, AttemptID: state.ActiveAttemptID, Rekey: state.Rekey}

	case EventAttemptFailed:
		// Reject stale attempts!
		if ev.AttemptID == 0 || ev.AttemptID != state.ActiveAttemptID {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey, Reason: "stale_attempt_ignored"}
		}
		state.ActiveAttemptID = 0
		state.LastErrorCode = ev.ErrorCode
		if !state.DesiredEnabled {
			state.Status = StatusStopped
			return state, Directive{Action: ActionNone, Rekey: state.Rekey}
		}

		switch ev.Failure {
		case FailurePermanent:
			state.Status = StatusPermanent
			state.PermanentCode = ev.ErrorCode
			state.BackoffUntil = time.Time{}
			return state, Directive{Action: ActionHaltPermanent, Rekey: state.Rekey, Reason: ev.ErrorCode}

		case FailurePINRequired:
			state.PINLocked = true
			state.Status = StatusPINBlocked
			state.BackoffUntil = time.Time{}
			return state, Directive{Action: ActionRequirePINUnlock, Rekey: state.Rekey, Reason: ev.ErrorCode}

		case FailureCarrierHoldoff:
			state.ConsecutiveFails++
			delay := ev.RetryAfter
			if delay <= 0 {
				delay = computeBackoff(cfg, state.ConsecutiveFails, state.NextAttemptID)
			}
			holdEnd := now.Add(delay)
			if holdEnd.After(state.CarrierHoldoffEnd) {
				state.CarrierHoldoffEnd = holdEnd
			}
			state.Status = StatusHoldoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.CarrierHoldoffEnd, Rekey: state.Rekey, Reason: "carrier_retry_after"}

		case FailureUSBDisconnected:
			state.ConsecutiveFails++
			if cd := cfg.usbCooldown(); cd > 0 {
				state.USBCooldownUntil = now.Add(cd)
				state.Status = StatusUSBCooldown
				return state, Directive{Action: ActionScheduleUSBCool, WakeAt: state.USBCooldownUntil, Rekey: state.Rekey, Reason: "usb_recovery_cooldown"}
			}
			delay := computeBackoff(cfg, state.ConsecutiveFails, state.NextAttemptID)
			state.BackoffUntil = now.Add(delay)
			state.Status = StatusBackoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.BackoffUntil, Rekey: state.Rekey, Reason: "usb_retry_backoff"}

		default: // FailureTransient
			state.ConsecutiveFails++
			delay := computeBackoff(cfg, state.ConsecutiveFails, state.NextAttemptID)
			wakeAt := now.Add(delay)
			if !state.CarrierHoldoffEnd.IsZero() && state.CarrierHoldoffEnd.After(wakeAt) {
				state.Status = StatusHoldoff
				return state, Directive{Action: ActionScheduleWake, WakeAt: state.CarrierHoldoffEnd, Rekey: state.Rekey, Reason: "carrier_holdoff_active"}
			}
			state.BackoffUntil = wakeAt
			state.Status = StatusBackoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: wakeAt, Rekey: state.Rekey, Reason: "transient_backoff"}
		}

	case EventTimerFired:
		if !state.DesiredEnabled || state.Status == StatusRegistered || state.Status == StatusConnecting ||
			state.Status == StatusPermanent || state.PINLocked {
			return state, Directive{Action: ActionNone, Rekey: state.Rekey}
		}
		if !state.CarrierHoldoffEnd.IsZero() && now.Before(state.CarrierHoldoffEnd) {
			state.Status = StatusHoldoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.CarrierHoldoffEnd, Rekey: state.Rekey, Reason: "carrier_holdoff_pending"}
		}
		if !state.USBCooldownUntil.IsZero() && now.Before(state.USBCooldownUntil) {
			state.Status = StatusUSBCooldown
			return state, Directive{Action: ActionScheduleUSBCool, WakeAt: state.USBCooldownUntil, Rekey: state.Rekey, Reason: "usb_cooldown_pending"}
		}
		if !state.BackoffUntil.IsZero() && now.Before(state.BackoffUntil) {
			state.Status = StatusBackoff
			return state, Directive{Action: ActionScheduleWake, WakeAt: state.BackoffUntil, Rekey: state.Rekey, Reason: "backoff_pending"}
		}
		state.CarrierHoldoffEnd = time.Time{}
		state.USBCooldownUntil = time.Time{}
		state.BackoffUntil = time.Time{}
		return startNewAttempt(state, "timer_ready")
	}

	return state, Directive{Action: ActionNone, Rekey: state.Rekey}
}

func startNewAttempt(state State, reason string) (State, Directive) {
	state.NextAttemptID++
	state.ActiveAttemptID = state.NextAttemptID
	state.Status = StatusConnecting
	return state, Directive{
		Action:    ActionStartAttempt,
		AttemptID: state.ActiveAttemptID,
		Rekey:     state.Rekey,
		Reason:    reason,
	}
}

func computeBackoff(cfg Config, fails int, attempt uint64) time.Duration {
	if fails < 1 {
		fails = 1
	}
	delay := cfg.baseBackoff()
	maxD := cfg.maxBackoff()
	for i := 1; i < fails && delay < maxD; i++ {
		delay *= 2
		if delay > maxD {
			delay = maxD
		}
	}
	if cfg.Profile == ProfileWindows && cfg.JitterFraction != nil {
		f := cfg.JitterFraction(attempt)
		if f < 0 {
			f = 0
		}
		if f > 1 {
			f = 1
		}
		// Apply up to +25% deterministic jitter on Windows profile.
		jitter := time.Duration(float64(delay) * 0.25 * f)
		if delay+jitter <= maxD {
			delay += jitter
		}
	}
	return delay
}
