// Package call implements the pure-Go, CGO_ENABLED=0 deterministic call lease,
// local-vs-remote arbitration, disconnect hangup watchdog, and bounded
// ending_unknown reconciliation reducer shared across Windows and Android hosts.
package call

import (
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/callsafety"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// LeaseState is the pure value-type state of one line's call lease owner.
type LeaseState struct {
	LineID            string
	AgentID           string
	ProcessGeneration string
	RuntimeID         string
	RuntimeGeneration string

	ActiveLease *callsafety.HostCallLease
	Quarantine  *callsafety.QuarantineRecord
	// IncomingEventID tracks the currently ringing incoming call occurrence.
	IncomingEventID string
	IncomingCallID  string
	// TerminalCalls suppresses late duplicate/reordered terminal or progress events.
	TerminalCalls map[string]bool
	HandleGen     uint64
	ProbeSeq      uint64
}

// NewLeaseState constructs an idle call lease state for one hosted line.
func NewLeaseState(lineID, agentID, procGen, runtimeID, runtimeGen string) LeaseState {
	return LeaseState{
		LineID:            lineID,
		AgentID:           agentID,
		ProcessGeneration: procGen,
		RuntimeID:         runtimeID,
		RuntimeGeneration: runtimeGen,
		TerminalCalls:     make(map[string]bool),
	}
}

// LineReady reports whether the line is idle and unlocked for new calls.
func (s LeaseState) LineReady() bool {
	if s.Quarantine != nil && s.Quarantine.LineStatus != callsafety.Ready {
		return false
	}
	if s.ActiveLease != nil && s.ActiveLease.Phase != callsafety.PhaseEnded {
		return false
	}
	return true
}

// EventKind enumerates deterministic inputs to Reduce.
type EventKind string

const (
	EventOutboundAdmit         EventKind = "outbound_admit"
	EventIncomingRinging       EventKind = "incoming_ringing"
	EventAnswerRequested       EventKind = "answer_requested"
	EventCallConnected         EventKind = "call_connected"
	EventLeaseRenewed          EventKind = "lease_renewed"
	EventPeerMediaReceived     EventKind = "peer_media_received"
	EventHangupRequested       EventKind = "hangup_requested"
	EventTeardownConfirmedIdle EventKind = "teardown_confirmed_idle"
	EventTeardownUncertain     EventKind = "teardown_uncertain"
	EventTick                  EventKind = "tick"
	EventCarrierProbeObserved  EventKind = "carrier_probe_observed"
	EventHandleResetObserved   EventKind = "handle_reset_observed"
)

// Event is one deterministic input to the call lease reducer.
type Event struct {
	Kind            EventKind
	CallID          string
	OperationID     string
	MediaSessionID  string
	IncomingEventID string
	OwnerScope      callsafety.OwnerScope
	RenewalSeq      uint64
	ProbeStatus     callsafety.CarrierProbeStatus
	ResetIdleProven bool
}

// Directive is the deterministic output emitted by Reduce.
type Directive struct {
	Action           callsafety.Action
	CallID           string
	CallHandleID     string
	Admitted         bool
	AnswerCode       telephony.AnswerOutcomeCode
	LineStatus       callsafety.LineAvailability
	DiagnosticCode   string
	ScopedHandleOnly bool
	Reason           string
}

// Reduce advances the host call lease state machine using callsafety's
// HostLeaseGuard and QuarantineReconciler with zero sleeps or goroutines.
func Reduce(guard callsafety.HostLeaseGuard, reconciler callsafety.QuarantineReconciler, state LeaseState, ev Event, now time.Time) (LeaseState, Directive) {
	if state.TerminalCalls == nil {
		state.TerminalCalls = make(map[string]bool)
	}

	// Suppress late progress/connection/renewal events for already terminated calls.
	if ev.CallID != "" && state.TerminalCalls[ev.CallID] &&
		(ev.Kind == EventCallConnected || ev.Kind == EventLeaseRenewed || ev.Kind == EventPeerMediaReceived || ev.Kind == EventIncomingRinging) {
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "terminal_event_suppressed"}
	}

	switch ev.Kind {
	case EventOutboundAdmit:
		if !state.LineReady() {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: callsafety.LineQuarantined, Reason: "line_not_ready"}
		}
		state.HandleGen++
		if ev.OwnerScope == callsafety.OwnerScopeLocalUser {
			lease := callsafety.HostCallLease{
				CallID:            ev.CallID,
				OperationID:       ev.OperationID,
				MediaSessionID:    ev.MediaSessionID,
				AgentID:           state.AgentID,
				ProcessGeneration: state.ProcessGeneration,
				RuntimeID:         state.RuntimeID,
				RuntimeGeneration: state.RuntimeGeneration,
				LineID:            state.LineID,
				OwnerScope:        callsafety.OwnerScopeLocalUser,
				Phase:             callsafety.PhaseDialing,
				CreatedAt:         now,
			}
			state.ActiveLease = &lease
		} else {
			lease := guard.IssueRemoteLease(ev.CallID, ev.OperationID, ev.MediaSessionID, state.AgentID, state.ProcessGeneration, state.LineID, callsafety.PhaseDialing, now)
			lease.RuntimeID = state.RuntimeID
			lease.RuntimeGeneration = state.RuntimeGeneration
			state.ActiveLease = &lease
		}
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, Admitted: true, LineStatus: callsafety.LineQuarantined, Reason: "outbound_admitted"}

	case EventIncomingRinging:
		if !state.LineReady() {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "line_busy_ignoring_ring"}
		}
		state.IncomingEventID = ev.IncomingEventID
		state.IncomingCallID = ev.CallID
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: callsafety.Ready, Reason: "incoming_ringing"}

	case EventAnswerRequested:
		// Atomic local-vs-remote arbitration against the single live incoming call!
		if state.Quarantine != nil && state.Quarantine.LineStatus != callsafety.Ready {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, AnswerCode: telephony.AnswerOutcomePreAnswerFailed, LineStatus: callsafety.LineQuarantined, Reason: "line_quarantined"}
		}
		if state.ActiveLease != nil {
			// Another owner (e.g. local user answered 50 ms earlier!) already owns this call.
			if state.ActiveLease.CallID == ev.CallID || (state.IncomingEventID != "" && state.IncomingEventID == ev.IncomingEventID) {
				return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, AnswerCode: telephony.AnswerOutcomeAnsweredElsewhere, LineStatus: callsafety.LineQuarantined, Reason: "answered_elsewhere"}
			}
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, AnswerCode: telephony.AnswerOutcomePreAnswerFailed, LineStatus: callsafety.LineQuarantined, Reason: "line_busy"}
		}
		if state.IncomingCallID == "" || ev.CallID == "" || state.IncomingCallID != ev.CallID {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, AnswerCode: telephony.AnswerOutcomePreAnswerFailed, LineStatus: callsafety.Ready, Reason: "incoming_not_found"}
		}
		state.HandleGen++
		if ev.OwnerScope == callsafety.OwnerScopeLocalUser {
			lease := callsafety.HostCallLease{
				CallID:            ev.CallID,
				OperationID:       ev.OperationID,
				MediaSessionID:    ev.MediaSessionID,
				AgentID:           state.AgentID,
				ProcessGeneration: state.ProcessGeneration,
				RuntimeID:         state.RuntimeID,
				RuntimeGeneration: state.RuntimeGeneration,
				LineID:            state.LineID,
				OwnerScope:        callsafety.OwnerScopeLocalUser,
				Phase:             callsafety.PhaseActive,
				CreatedAt:         now,
				ActivatedAt:       now,
			}
			state.ActiveLease = &lease
		} else {
			lease := guard.IssueRemoteLease(ev.CallID, ev.OperationID, ev.MediaSessionID, state.AgentID, state.ProcessGeneration, state.LineID, callsafety.PhaseActive, now)
			lease.RuntimeID = state.RuntimeID
			lease.RuntimeGeneration = state.RuntimeGeneration
			state.ActiveLease = &lease
		}
		state.IncomingEventID = ""
		state.IncomingCallID = ""
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, Admitted: true, AnswerCode: telephony.AnswerOutcomeAccepted, LineStatus: callsafety.LineQuarantined, Reason: "answer_accepted"}

	case EventCallConnected:
		if state.ActiveLease == nil || state.ActiveLease.CallID != ev.CallID {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "call_mismatch"}
		}
		next := guard.TransitionToActive(*state.ActiveLease, now)
		state.ActiveLease = &next
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: callsafety.LineQuarantined, Reason: "active"}

	case EventLeaseRenewed:
		if state.ActiveLease == nil || state.ActiveLease.CallID != ev.CallID {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "call_mismatch"}
		}
		var (
			renewed callsafety.HostCallLease
			ok      bool
		)
		if ev.RenewalSeq > 0 {
			renewed, ok = guard.RenewWithSeq(*state.ActiveLease, ev.RenewalSeq, now)
		} else {
			renewed, ok = guard.Renew(*state.ActiveLease, now)
		}
		if !ok {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "renewal_rejected"}
		}
		state.ActiveLease = &renewed
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: callsafety.LineQuarantined, Reason: "lease_renewed"}

	case EventPeerMediaReceived:
		if state.ActiveLease == nil || state.ActiveLease.CallID != ev.CallID {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "call_mismatch"}
		}
		updated := guard.RecordPeerMedia(*state.ActiveLease, now)
		state.ActiveLease = &updated
		return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: callsafety.LineQuarantined, Reason: "peer_media_recorded"}

	case EventHangupRequested:
		if state.ActiveLease == nil || state.ActiveLease.CallID != ev.CallID {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: currentLineStatus(state), Reason: "call_not_active"}
		}
		// Never allow a remote hangup event to tear down a local_user call!
		if ev.OwnerScope != "" && state.ActiveLease.OwnerScope != ev.OwnerScope {
			return state, Directive{Action: callsafety.ActionNone, CallID: ev.CallID, LineStatus: callsafety.LineQuarantined, Reason: "owner_scope_mismatch"}
		}
		lease := *state.ActiveLease
		lease.Phase = callsafety.PhaseEnding
		state.ActiveLease = &lease
		return state, Directive{Action: callsafety.ActionPhysicalCarrierHangup, CallID: lease.CallID, LineStatus: callsafety.LineQuarantined, Reason: "hangup_requested"}

	case EventTeardownConfirmedIdle:
		callID := ev.CallID
		if callID == "" && state.ActiveLease != nil {
			callID = state.ActiveLease.CallID
		}
		if callID != "" {
			state.TerminalCalls[callID] = true
		}
		state.ActiveLease = nil
		state.Quarantine = nil
		if state.IncomingCallID == callID {
			state.IncomingCallID = ""
			state.IncomingEventID = ""
		}
		return state, Directive{
			Action:         callsafety.ActionNone,
			CallID:         callID,
			LineStatus:     callsafety.Ready,
			DiagnosticCode: callsafety.DiagnosticTerminationReconciledIdle,
			Reason:         "teardown_confirmed_idle",
		}

	case EventTeardownUncertain:
		callID := ev.CallID
		if callID == "" && state.ActiveLease != nil {
			callID = state.ActiveLease.CallID
		}
		if callID == "" {
			return state, Directive{Action: callsafety.ActionNone, LineStatus: currentLineStatus(state)}
		}
		handleID := handleIDFor(state.LineID, callID, state.HandleGen)
		q := reconciler.Enter(callID, handleID, state.LineID, state.AgentID, state.ProcessGeneration, now)
		state.ActiveLease = nil
		state.Quarantine = &q
		return state, Directive{
			Action:       callsafety.ActionProbeCarrierIdle,
			CallID:       callID,
			CallHandleID: handleID,
			LineStatus:   callsafety.LineQuarantined,
			Reason:       "entered_ending_unknown_quarantine",
		}

	case EventTick:
		if state.Quarantine != nil {
			q, dir := reconciler.Step(*state.Quarantine, now)
			state.Quarantine = &q
			if dir.Action == callsafety.ActionProbeCarrierIdle {
				state.ProbeSeq++
			}
			return state, Directive{
				Action:           dir.Action,
				CallID:           dir.CallID,
				CallHandleID:     dir.CallHandleID,
				LineStatus:       dir.LineStatus,
				DiagnosticCode:   dir.DiagnosticCode,
				ScopedHandleOnly: dir.ScopedHandleOnly,
				Reason:           dir.Reason,
			}
		}
		if state.ActiveLease != nil {
			dec := guard.Evaluate(*state.ActiveLease, now)
			if dec.Action == callsafety.ActionPhysicalCarrierHangup {
				lease := *state.ActiveLease
				lease.Phase = callsafety.PhaseEnding
				state.ActiveLease = &lease
				return state, Directive{
					Action:     callsafety.ActionPhysicalCarrierHangup,
					CallID:     dec.CallID,
					LineStatus: callsafety.LineQuarantined,
					Reason:     dec.Reason,
				}
			}
		}
		return state, Directive{Action: callsafety.ActionNone, LineStatus: currentLineStatus(state)}

	case EventCarrierProbeObserved:
		if state.Quarantine == nil {
			return state, Directive{Action: callsafety.ActionNone, LineStatus: currentLineStatus(state)}
		}
		q, dir := reconciler.ObserveProbe(*state.Quarantine, ev.ProbeStatus, now)
		if q.State == callsafety.EndedReconciled {
			state.TerminalCalls[q.CallID] = true
			state.Quarantine = nil
		} else {
			state.Quarantine = &q
		}
		return state, Directive{
			Action:           dir.Action,
			CallID:           dir.CallID,
			CallHandleID:     dir.CallHandleID,
			LineStatus:       dir.LineStatus,
			DiagnosticCode:   dir.DiagnosticCode,
			ScopedHandleOnly: dir.ScopedHandleOnly,
			Reason:           dir.Reason,
		}

	case EventHandleResetObserved:
		if state.Quarantine == nil {
			return state, Directive{Action: callsafety.ActionNone, LineStatus: currentLineStatus(state)}
		}
		q, dir := reconciler.ObserveHandleResetVerification(*state.Quarantine, ev.ResetIdleProven, now)
		if q.State == callsafety.EndedReconciled {
			state.TerminalCalls[q.CallID] = true
			state.Quarantine = nil
		} else {
			state.Quarantine = &q
		}
		return state, Directive{
			Action:           dir.Action,
			CallID:           dir.CallID,
			CallHandleID:     dir.CallHandleID,
			LineStatus:       dir.LineStatus,
			DiagnosticCode:   dir.DiagnosticCode,
			ScopedHandleOnly: dir.ScopedHandleOnly,
			Reason:           dir.Reason,
		}
	}

	return state, Directive{Action: callsafety.ActionNone, LineStatus: currentLineStatus(state)}
}

func currentLineStatus(state LeaseState) callsafety.LineAvailability {
	if state.LineReady() {
		return callsafety.Ready
	}
	return callsafety.LineQuarantined
}

func handleIDFor(lineID, callID string, gen uint64) string {
	return lineID + ":" + callID + ":" + uitoa(gen)
}

func uitoa(v uint64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}
