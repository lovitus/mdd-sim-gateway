package callsafety

import (
	"errors"
	"fmt"
	"time"
)

const (
	// DefaultLeaseTTL is the default bounded lifetime of a remotely owned
	// hosted call lease before the hosting Agent must hang up the carrier leg.
	DefaultLeaseTTL = 15 * time.Second

	// DefaultRenewInterval is the cadence at which Core renews an active
	// remote hosted call lease.
	DefaultRenewInterval = 5 * time.Second

	// DefaultMediaSilenceGrace is the maximum unrecovered peer media/ICE
	// silence window permitted before the hosting Agent executes physical
	// carrier hangup.
	DefaultMediaSilenceGrace = 15 * time.Second
)

// OwnerScope distinguishes remotely owned Core calls (which are lease-fenced
// against runaway charges) from local-user offline host calls (which are
// governed by local user control and exempt from Core-disconnect kill).
type OwnerScope string

const (
	OwnerScopeRemoteCore OwnerScope = "remote_core"
	OwnerScopeLocalUser  OwnerScope = "local_user"
)

const (
	// PhaseEndingUnknown records that teardown was initiated or required but
	// physical/SIP idle readback has not yet been confirmed.
	PhaseEndingUnknown Phase = "ending_unknown"

	// ActionPhysicalCarrierHangup instructs the hosting Agent to immediately
	// execute physical carrier teardown (SIP BYE/CANCEL, modem AT+CHUP, or
	// cellular hangup) and enter physical idle verification.
	ActionPhysicalCarrierHangup Action = "physical_carrier_hangup"
)

var (
	// ErrInvalidHostCallLease indicates malformed or unpermitted lease input.
	ErrInvalidHostCallLease = errors.New("invalid host call lease")
)

// HostCallLease tracks the control lease and peer media liveness for one call
// executing on a hosting Agent.
type HostCallLease struct {
	CallID                string
	OperationID           string
	MediaSessionID        string
	AgentID               string
	ProcessGeneration     string
	RuntimeID             string
	RuntimeGeneration     string
	LineID                string
	OwnerScope            OwnerScope
	Phase                 Phase
	RenewalSeq            uint64
	CreatedAt             time.Time
	ActivatedAt           time.Time
	LastRenewedAt         time.Time
	ControlLeaseExpiresAt time.Time
	LastPeerMediaAt       time.Time
	MediaActive           bool
}

// Validate checks structural validity of HostCallLease.
func (l HostCallLease) Validate() error {
	if l.CallID == "" {
		return fmt.Errorf("%w: call_id is empty", ErrInvalidHostCallLease)
	}
	if l.OwnerScope != OwnerScopeRemoteCore && l.OwnerScope != OwnerScopeLocalUser {
		return fmt.Errorf("%w: unknown owner_scope %q", ErrInvalidHostCallLease, l.OwnerScope)
	}
	return nil
}

// HostLeaseGuard enforces the anti-runaway-charge disconnect hangup watchdog
// on hosting Agents. Remotely owned calls (OwnerScopeRemoteCore) are killed
// via ActionPhysicalCarrierHangup if either ControlLeaseExpiresAt expires OR
// peer media goes silent past MediaSilenceGrace. Locally owned calls
// (OwnerScopeLocalUser) are strictly exempt from Core-disconnect kill.
type HostLeaseGuard struct {
	LeaseTTL          time.Duration
	RenewInterval     time.Duration
	MediaSilenceGrace time.Duration
}

// NewHostLeaseGuard returns a HostLeaseGuard populated with Phase 0 defaults
// (15 s lease TTL, 5 s renew interval, 15 s peer media silence grace).
func NewHostLeaseGuard() HostLeaseGuard {
	return HostLeaseGuard{
		LeaseTTL:          DefaultLeaseTTL,
		RenewInterval:     DefaultRenewInterval,
		MediaSilenceGrace: DefaultMediaSilenceGrace,
	}
}

func (g HostLeaseGuard) effectiveLeaseTTL() time.Duration {
	if g.LeaseTTL <= 0 {
		return DefaultLeaseTTL
	}
	return g.LeaseTTL
}

func (g HostLeaseGuard) effectiveRenewInterval() time.Duration {
	if g.RenewInterval <= 0 {
		return DefaultRenewInterval
	}
	return g.RenewInterval
}

func (g HostLeaseGuard) effectiveMediaSilenceGrace() time.Duration {
	if g.MediaSilenceGrace <= 0 {
		return DefaultMediaSilenceGrace
	}
	return g.MediaSilenceGrace
}

// IssueRemoteLease initializes a renewable remote-owned HostCallLease fenced
// with LeaseTTL starting at now.
func (g HostLeaseGuard) IssueRemoteLease(callID, operationID, mediaSessionID, agentID, processGeneration, lineID string, phase Phase, now time.Time) HostCallLease {
	if phase == "" {
		phase = PhaseDialing
	}
	lease := HostCallLease{
		CallID:                callID,
		OperationID:           operationID,
		MediaSessionID:        mediaSessionID,
		AgentID:               agentID,
		ProcessGeneration:     processGeneration,
		LineID:                lineID,
		OwnerScope:            OwnerScopeRemoteCore,
		Phase:                 phase,
		RenewalSeq:            1,
		CreatedAt:             now,
		LastRenewedAt:         now,
		ControlLeaseExpiresAt: now.Add(g.effectiveLeaseTTL()),
	}
	if phase == PhaseActive {
		lease.ActivatedAt = now
	}
	return lease
}

// Renew extends ControlLeaseExpiresAt by LeaseTTL for an unexpired, live
// OwnerScopeRemoteCore lease. Expired, terminal, or non-remote leases are
// rejected and returned unmodified with renewed=false.
func (g HostLeaseGuard) Renew(lease HostCallLease, now time.Time) (HostCallLease, bool) {
	if lease.CallID == "" || lease.OwnerScope != OwnerScopeRemoteCore {
		return lease, false
	}
	if !isLeaseWatchablePhase(lease.Phase) {
		return lease, false
	}
	if lease.ControlLeaseExpiresAt.IsZero() || !now.Before(lease.ControlLeaseExpiresAt) {
		return lease, false
	}
	lease.RenewalSeq++
	lease.LastRenewedAt = now
	lease.ControlLeaseExpiresAt = now.Add(g.effectiveLeaseTTL())
	return lease, true
}

// RenewWithSeq extends ControlLeaseExpiresAt only when nextSeq is strictly
// greater than the lease's current monotonic RenewalSeq and the lease is still
// live and unexpired.
func (g HostLeaseGuard) RenewWithSeq(lease HostCallLease, nextSeq uint64, now time.Time) (HostCallLease, bool) {
	if nextSeq <= lease.RenewalSeq {
		return lease, false
	}
	if lease.CallID == "" || lease.OwnerScope != OwnerScopeRemoteCore {
		return lease, false
	}
	if !isLeaseWatchablePhase(lease.Phase) {
		return lease, false
	}
	if lease.ControlLeaseExpiresAt.IsZero() || !now.Before(lease.ControlLeaseExpiresAt) {
		return lease, false
	}
	lease.RenewalSeq = nextSeq
	lease.LastRenewedAt = now
	lease.ControlLeaseExpiresAt = now.Add(g.effectiveLeaseTTL())
	return lease, true
}

// NeedsRenewal reports whether an active OwnerScopeRemoteCore lease has
// reached its RenewInterval and should be renewed by Core.
func (g HostLeaseGuard) NeedsRenewal(lease HostCallLease, now time.Time) bool {
	if lease.CallID == "" || lease.OwnerScope != OwnerScopeRemoteCore || !isLeaseWatchablePhase(lease.Phase) {
		return false
	}
	if lease.ControlLeaseExpiresAt.IsZero() || !now.Before(lease.ControlLeaseExpiresAt) {
		return false
	}
	if lease.LastRenewedAt.IsZero() {
		return true
	}
	return !now.Before(lease.LastRenewedAt.Add(g.effectiveRenewInterval()))
}

// RecordPeerMedia records inbound RTP/PCM media liveness from the remote peer.
// Callers MUST exclude pre-admission canary frames, codec filler, and WS pings.
func (g HostLeaseGuard) RecordPeerMedia(lease HostCallLease, now time.Time) HostCallLease {
	lease.MediaActive = true
	if lease.LastPeerMediaAt.IsZero() || now.After(lease.LastPeerMediaAt) {
		lease.LastPeerMediaAt = now
	}
	return lease
}

// TransitionToActive moves a dialing or ringing lease into PhaseActive and
// stamps ActivatedAt = now once (only if previously unset). This prevents a
// call that rang for >15 s from immediately failing the peer-media silence
// check upon answer due to falling back to CreatedAt.
func (g HostLeaseGuard) TransitionToActive(lease HostCallLease, now time.Time) HostCallLease {
	if lease.Phase == PhaseDialing || lease.Phase == PhaseRinging || lease.Phase == PhaseActive {
		lease.Phase = PhaseActive
		if lease.ActivatedAt.IsZero() && !now.IsZero() {
			lease.ActivatedAt = now
		}
	}
	return lease
}

// RotateMediaSession updates only MediaSessionID (e.g. on ICE restart, TURN
// fallback, or Core WSS fallback) while leaving CallID, OperationID, and
// lease expiration untouched.
func (g HostLeaseGuard) RotateMediaSession(lease HostCallLease, nextMediaSessionID string) (HostCallLease, error) {
	if lease.CallID == "" {
		return HostCallLease{}, fmt.Errorf("%w: call_id is empty", ErrInvalidHostCallLease)
	}
	if nextMediaSessionID == "" {
		return HostCallLease{}, fmt.Errorf("%w: next media_session_id is empty", ErrInvalidHostCallLease)
	}
	if nextMediaSessionID == lease.MediaSessionID {
		return HostCallLease{}, fmt.Errorf("%w: next media_session_id matches current session", ErrInvalidHostCallLease)
	}
	lease.MediaSessionID = nextMediaSessionID
	return lease, nil
}

// Evaluate decides whether the hosting Agent must immediately execute
// ActionPhysicalCarrierHangup for lease at time now.
func (g HostLeaseGuard) Evaluate(lease HostCallLease, now time.Time) Decision {
	if lease.CallID == "" || !isLeaseWatchablePhase(lease.Phase) {
		return Decision{Action: ActionNone}
	}
	// Offline / locally owned host calls are strictly exempt from Core
	// disconnect hangup; unrecognized scopes also never blindly hang up a
	// potentially local/personal call.
	if lease.OwnerScope != OwnerScopeRemoteCore {
		return Decision{Action: ActionNone}
	}

	// Gate 1: Core control lease liveness (mandatory across dialing/ringing/active).
	if lease.ControlLeaseExpiresAt.IsZero() {
		return Decision{
			Action: ActionPhysicalCarrierHangup,
			CallID: lease.CallID,
			Reason: "remote control lease missing",
		}
	}
	if !now.Before(lease.ControlLeaseExpiresAt) {
		return Decision{
			Action: ActionPhysicalCarrierHangup,
			CallID: lease.CallID,
			Reason: "remote control lease expired",
		}
	}

	// Gate 2: Peer media liveness (mandatory once active, or if early media
	// was previously established and subsequently stalled past grace).
	grace := g.effectiveMediaSilenceGrace()
	if lease.Phase == PhaseActive {
		ref := mediaSilenceReference(lease)
		if ref.IsZero() {
			return Decision{
				Action: ActionPhysicalCarrierHangup,
				CallID: lease.CallID,
				Reason: "peer media liveness missing",
			}
		}
		if !now.Before(ref.Add(grace)) {
			return Decision{
				Action: ActionPhysicalCarrierHangup,
				CallID: lease.CallID,
				Reason: "peer media silence exceeded grace window",
			}
		}
		return Decision{Action: ActionNone}
	}

	if lease.MediaActive && !lease.LastPeerMediaAt.IsZero() && !now.Before(lease.LastPeerMediaAt.Add(grace)) {
		return Decision{
			Action: ActionPhysicalCarrierHangup,
			CallID: lease.CallID,
			Reason: "peer media silence exceeded grace window",
		}
	}

	return Decision{Action: ActionNone}
}

func isLeaseWatchablePhase(phase Phase) bool {
	return phase == PhaseDialing || phase == PhaseRinging || phase == PhaseActive
}

func mediaSilenceReference(lease HostCallLease) time.Time {
	if !lease.LastPeerMediaAt.IsZero() {
		return lease.LastPeerMediaAt
	}
	if !lease.ActivatedAt.IsZero() {
		return lease.ActivatedAt
	}
	return lease.CreatedAt
}
