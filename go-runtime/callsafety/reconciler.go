package callsafety

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	// DefaultReconcileProbeInterval polls local carrier idle state every 3 s
	// (strictly within the Phase 0 2-5 s specification).
	DefaultReconcileProbeInterval = 3 * time.Second
	MinReconcileProbeInterval     = 2 * time.Second
	MaxReconcileProbeInterval     = 5 * time.Second

	// DefaultMaxTeardownRetries caps idempotent local teardown retries during
	// ending_unknown quarantine.
	DefaultMaxTeardownRetries = 3

	// DefaultQuarantineHardCeiling bounds ending_unknown quarantine to 45 s
	// (strictly within the Phase 0 30-45 s specification) before scoped call
	// handle reset fires.
	DefaultQuarantineHardCeiling = 45 * time.Second
	MinQuarantineHardCeiling     = 30 * time.Second
	MaxQuarantineHardCeiling     = 45 * time.Second

	// Diagnostic codes emitted upon quarantine resolution.
	DiagnosticTerminationReconciledIdle    = "termination_reconciled_idle"
	DiagnosticTerminationReconciledByReset = "termination_reconciled_by_reset"
)

const (
	// ActionProbeCarrierIdle instructs the host to query authoritative local
	// carrier/dialog idle state (SIP dialog, mobilevowifi, AT+CLCC, or
	// TelephonyManager).
	ActionProbeCarrierIdle Action = "probe_carrier_idle"

	// ActionRetryLocalTeardown instructs the host to re-issue an idempotent
	// local carrier teardown for the quarantined call.
	ActionRetryLocalTeardown Action = "retry_local_teardown"

	// ActionResetCallHandle instructs the host to tear down ONLY the wedged
	// local call/media handle (never a process-wide restart of unrelated
	// lines) and verify physical idle before unlocking the line.
	ActionResetCallHandle Action = "reset_call_handle"
)

// QuarantineState describes the bounded ending_unknown reconciliation phase.
type QuarantineState string

const (
	QuarantineEndingUnknown   QuarantineState = "ending_unknown"
	QuarantineResettingHandle QuarantineState = "resetting_handle"
	EndedReconciled           QuarantineState = "ended_reconciled"
)

// LineAvailability reports whether a quarantined line is blocked or unlocked.
type LineAvailability string

const (
	LineQuarantined LineAvailability = "quarantined"
	Ready           LineAvailability = "ready"
)

// CarrierProbeStatus is the authoritative result of one local carrier idle probe.
type CarrierProbeStatus string

const (
	CarrierProbeIdle          CarrierProbeStatus = "idle"
	CarrierProbeStillActive   CarrierProbeStatus = "still_active"
	CarrierProbeIndeterminate CarrierProbeStatus = "indeterminate"
)

// QuarantineRecord holds the deterministic state of one ending_unknown call
// undergoing bounded self-healing reconciliation.
type QuarantineRecord struct {
	CallID            string
	CallHandleID      string
	LineID            string
	AgentID           string
	ProcessGeneration string

	State             QuarantineState
	LineStatus        LineAvailability
	PeerLostAt        time.Time
	EnteredAt         time.Time
	LastProbeAt       time.Time
	NextProbeAt       time.Time
	ProbeCount        int
	TeardownRetries   int
	ResetHandleIssued bool
	ResetIssuedAt     time.Time
	ResolvedAt        time.Time
	DiagnosticCode    string
	Reconciled        bool
}

// ReconcileDirective is the next action produced by QuarantineReconciler.
type ReconcileDirective struct {
	Action           Action
	CallID           string
	CallHandleID     string
	LineID           string
	State            QuarantineState
	LineStatus       LineAvailability
	DiagnosticCode   string
	ScopedHandleOnly bool
	Reason           string
}

// QuarantineReconciler implements Phase 0 §3.3 bounded ending_unknown
// self-healing without sleeps or background goroutines.
type QuarantineReconciler struct {
	ProbeInterval      time.Duration
	MaxTeardownRetries int
	HardCeiling        time.Duration
}

// NewQuarantineReconciler returns a reconciler configured with Phase 0 defaults
// (3 s probe interval, 3 max teardown retries, 45 s hard ceiling).
func NewQuarantineReconciler() QuarantineReconciler {
	return QuarantineReconciler{
		ProbeInterval:      DefaultReconcileProbeInterval,
		MaxTeardownRetries: DefaultMaxTeardownRetries,
		HardCeiling:        DefaultQuarantineHardCeiling,
	}
}

// Validate checks whether configured intervals sit within Phase 0 safety bounds.
func (r QuarantineReconciler) Validate() error {
	if r.ProbeInterval < MinReconcileProbeInterval || r.ProbeInterval > MaxReconcileProbeInterval {
		return fmt.Errorf("probe_interval %s outside [%s,%s]", r.ProbeInterval, MinReconcileProbeInterval, MaxReconcileProbeInterval)
	}
	if r.MaxTeardownRetries < 1 {
		return fmt.Errorf("max_teardown_retries %d must be >= 1", r.MaxTeardownRetries)
	}
	if r.HardCeiling < MinQuarantineHardCeiling || r.HardCeiling > MaxQuarantineHardCeiling {
		return fmt.Errorf("hard_ceiling %s outside [%s,%s]", r.HardCeiling, MinQuarantineHardCeiling, MaxQuarantineHardCeiling)
	}
	return nil
}

func (r QuarantineReconciler) effectiveProbeInterval() time.Duration {
	d := r.ProbeInterval
	if d <= 0 {
		return DefaultReconcileProbeInterval
	}
	if d < MinReconcileProbeInterval {
		return MinReconcileProbeInterval
	}
	if d > MaxReconcileProbeInterval {
		return MaxReconcileProbeInterval
	}
	return d
}

func (r QuarantineReconciler) effectiveMaxTeardownRetries() int {
	if r.MaxTeardownRetries <= 0 {
		return DefaultMaxTeardownRetries
	}
	return r.MaxTeardownRetries
}

func (r QuarantineReconciler) effectiveHardCeiling() time.Duration {
	d := r.HardCeiling
	if d <= 0 {
		return DefaultQuarantineHardCeiling
	}
	if d < MinQuarantineHardCeiling {
		return MinQuarantineHardCeiling
	}
	if d > MaxQuarantineHardCeiling {
		return MaxQuarantineHardCeiling
	}
	return d
}

// Enter initializes a quarantined QuarantineRecord for an ending_unknown call.
func (r QuarantineReconciler) Enter(callID, callHandleID, lineID, agentID, processGeneration string, now time.Time) QuarantineRecord {
	return QuarantineRecord{
		CallID:            callID,
		CallHandleID:      callHandleID,
		LineID:            lineID,
		AgentID:           agentID,
		ProcessGeneration: processGeneration,
		State:             QuarantineEndingUnknown,
		LineStatus:        LineQuarantined,
		EnteredAt:         now,
		NextProbeAt:       now,
	}
}

// EnterFromPeerLoss initializes a quarantined QuarantineRecord whose hard
// ceiling (default 45 s) is anchored at peerLostAt (T+0) rather than enteredAt
// (e.g., T+15 s after HostLeaseGuard hangup), guaranteeing total disconnect-to-
// Ready reconciliation completes within the unified 45 s acceptance budget
// instead of overshooting to 15 s + 45 s = 60 s.
func (r QuarantineReconciler) EnterFromPeerLoss(callID, callHandleID, lineID, agentID, processGeneration string, peerLostAt, enteredAt time.Time) QuarantineRecord {
	rec := r.Enter(callID, callHandleID, lineID, agentID, processGeneration, enteredAt)
	if !peerLostAt.IsZero() && peerLostAt.Before(enteredAt) {
		rec.PeerLostAt = peerLostAt
	} else {
		rec.PeerLostAt = enteredAt
	}
	return rec
}

func (rec QuarantineRecord) ceilingAnchor() time.Time {
	if !rec.PeerLostAt.IsZero() && (rec.EnteredAt.IsZero() || rec.PeerLostAt.Before(rec.EnteredAt)) {
		return rec.PeerLostAt
	}
	return rec.EnteredAt
}

// Step evaluates the reconciliation timer at time now and returns the updated
// QuarantineRecord plus the action the host should execute (probe carrier idle,
// scoped handle reset at the hard ceiling, or wait).
func (r QuarantineReconciler) Step(rec QuarantineRecord, now time.Time) (QuarantineRecord, ReconcileDirective) {
	if rec.CallID == "" || rec.State == EndedReconciled {
		return rec, ReconcileDirective{
			Action:         ActionNone,
			CallID:         rec.CallID,
			CallHandleID:   rec.CallHandleID,
			LineID:         rec.LineID,
			State:          rec.State,
			LineStatus:     rec.LineStatus,
			DiagnosticCode: rec.DiagnosticCode,
		}
	}

	ceiling := r.effectiveHardCeiling()
	interval := r.effectiveProbeInterval()
	if rec.EnteredAt.IsZero() {
		rec.EnteredAt = now
	}

	// Hard ceiling reached while still wedged: trigger scoped handle reset ONLY.
	// Anchored at PeerLostAt (T+0) when set, otherwise EnteredAt.
	anchor := rec.ceilingAnchor()
	if !anchor.IsZero() && now.Sub(anchor) >= ceiling && !rec.ResetHandleIssued {
		rec.State = QuarantineResettingHandle
		rec.LineStatus = LineQuarantined
		rec.ResetHandleIssued = true
		rec.ResetIssuedAt = now
		rec.DiagnosticCode = DiagnosticTerminationReconciledByReset
		rec.NextProbeAt = now
		return rec, ReconcileDirective{
			Action:           ActionResetCallHandle,
			CallID:           rec.CallID,
			CallHandleID:     rec.CallHandleID,
			LineID:           rec.LineID,
			State:            rec.State,
			LineStatus:       rec.LineStatus,
			DiagnosticCode:   DiagnosticTerminationReconciledByReset,
			ScopedHandleOnly: true,
			Reason:           "ending_unknown hard ceiling reached; resetting scoped call handle only",
		}
	}

	// Scheduled active carrier-idle probe every ProbeInterval (default 3 s).
	if rec.NextProbeAt.IsZero() || !now.Before(rec.NextProbeAt) {
		rec.LastProbeAt = now
		rec.NextProbeAt = now.Add(interval)
		rec.ProbeCount++
		return rec, ReconcileDirective{
			Action:         ActionProbeCarrierIdle,
			CallID:         rec.CallID,
			CallHandleID:   rec.CallHandleID,
			LineID:         rec.LineID,
			State:          rec.State,
			LineStatus:     rec.LineStatus,
			DiagnosticCode: rec.DiagnosticCode,
			Reason:         "active local carrier-idle probe due",
		}
	}

	return rec, ReconcileDirective{
		Action:         ActionNone,
		CallID:         rec.CallID,
		CallHandleID:   rec.CallHandleID,
		LineID:         rec.LineID,
		State:          rec.State,
		LineStatus:     rec.LineStatus,
		DiagnosticCode: rec.DiagnosticCode,
	}
}

// ObserveProbe applies one authoritative local carrier-idle probe result at
// time now. Confirmed CarrierProbeIdle immediately resolves quarantine to
// EndedReconciled and restores LineStatus to Ready.
func (r QuarantineReconciler) ObserveProbe(rec QuarantineRecord, status CarrierProbeStatus, now time.Time) (QuarantineRecord, ReconcileDirective) {
	if rec.CallID == "" || rec.State == EndedReconciled {
		return rec, ReconcileDirective{
			Action:         ActionNone,
			CallID:         rec.CallID,
			CallHandleID:   rec.CallHandleID,
			LineID:         rec.LineID,
			State:          rec.State,
			LineStatus:     rec.LineStatus,
			DiagnosticCode: rec.DiagnosticCode,
		}
	}

	// Confirmed physical/SIP idle immediately self-heals to EndedReconciled + Ready.
	if status == CarrierProbeIdle {
		diag := DiagnosticTerminationReconciledIdle
		if rec.ResetHandleIssued {
			diag = DiagnosticTerminationReconciledByReset
		}
		rec.State = EndedReconciled
		rec.LineStatus = Ready
		rec.DiagnosticCode = diag
		rec.Reconciled = true
		rec.ResolvedAt = now
		return rec, ReconcileDirective{
			Action:         ActionNone,
			CallID:         rec.CallID,
			CallHandleID:   rec.CallHandleID,
			LineID:         rec.LineID,
			State:          rec.State,
			LineStatus:     rec.LineStatus,
			DiagnosticCode: diag,
			Reason:         "physical carrier idle confirmed; line restored to ready",
		}
	}

	ceiling := r.effectiveHardCeiling()
	interval := r.effectiveProbeInterval()

	// If hard ceiling has elapsed while still not idle, issue scoped handle reset.
	anchor := rec.ceilingAnchor()
	if !anchor.IsZero() && now.Sub(anchor) >= ceiling && !rec.ResetHandleIssued {
		rec.State = QuarantineResettingHandle
		rec.LineStatus = LineQuarantined
		rec.ResetHandleIssued = true
		rec.ResetIssuedAt = now
		rec.DiagnosticCode = DiagnosticTerminationReconciledByReset
		rec.NextProbeAt = now
		return rec, ReconcileDirective{
			Action:           ActionResetCallHandle,
			CallID:           rec.CallID,
			CallHandleID:     rec.CallHandleID,
			LineID:           rec.LineID,
			State:            rec.State,
			LineStatus:       rec.LineStatus,
			DiagnosticCode:   DiagnosticTerminationReconciledByReset,
			ScopedHandleOnly: true,
			Reason:           "ending_unknown hard ceiling reached; resetting scoped call handle only",
		}
	}

	rec.NextProbeAt = now.Add(interval)

	// Re-issue idempotent local teardown up to MaxTeardownRetries when the
	// carrier leg is confirmed still active prior to handle reset.
	if status == CarrierProbeStillActive && !rec.ResetHandleIssued && rec.TeardownRetries < r.effectiveMaxTeardownRetries() {
		rec.TeardownRetries++
		return rec, ReconcileDirective{
			Action:         ActionRetryLocalTeardown,
			CallID:         rec.CallID,
			CallHandleID:   rec.CallHandleID,
			LineID:         rec.LineID,
			State:          rec.State,
			LineStatus:     rec.LineStatus,
			DiagnosticCode: rec.DiagnosticCode,
			Reason:         fmt.Sprintf("carrier leg still active; idempotent local teardown retry %d/%d", rec.TeardownRetries, r.effectiveMaxTeardownRetries()),
		}
	}

	return rec, ReconcileDirective{
		Action:         ActionNone,
		CallID:         rec.CallID,
		CallHandleID:   rec.CallHandleID,
		LineID:         rec.LineID,
		State:          rec.State,
		LineStatus:     rec.LineStatus,
		DiagnosticCode: rec.DiagnosticCode,
		Reason:         "awaiting next carrier-idle verification probe",
	}
}

// ObserveHandleResetVerification applies the post-reset idle verification
// check after the host executed ActionResetCallHandle. LineStatus returns to
// Ready ONLY once idleVerified is true.
func (r QuarantineReconciler) ObserveHandleResetVerification(rec QuarantineRecord, idleVerified bool, now time.Time) (QuarantineRecord, ReconcileDirective) {
	if idleVerified {
		return r.ObserveProbe(rec, CarrierProbeIdle, now)
	}
	return r.ObserveProbe(rec, CarrierProbeIndeterminate, now)
}

// SweepReason explains why CoreStaleLeaseSweeper evicted a hosted-line lock.
type SweepReason string

const (
	SweepReasonLeaseExpired       SweepReason = "lease_expired"
	SweepReasonGenerationMismatch SweepReason = "generation_mismatch"
)

var (
	// ErrInvalidCoreLease indicates missing required identity fields on a Core lease.
	ErrInvalidCoreLease = errors.New("invalid core active lease")
	// ErrStaleProcessGeneration rejects lease mutations from a superseded host generation.
	ErrStaleProcessGeneration = errors.New("stale process_generation")
	// ErrLineAlreadyLocked indicates another live lease already holds the line.
	ErrLineAlreadyLocked = errors.New("line already holds an active lease")
	// ErrLeaseExpired rejects registering or renewing an already expired lease.
	ErrLeaseExpired = errors.New("lease already expired")
	// ErrStaleRenewalSeq rejects non-monotonic lease renewal sequence numbers.
	ErrStaleRenewalSeq = errors.New("stale renewal_seq")
)

// CoreActiveLease represents one server-side busy lock held in Core for a
// hosted line, fenced by (AgentID, ProcessGeneration, RuntimeID,
// RuntimeGeneration, RenewalSeq, LeaseExpiresAt).
type CoreActiveLease struct {
	AgentID           string
	ProcessGeneration string
	ConnectionEpoch   uint64
	RuntimeID         string
	RuntimeGeneration string
	LineID            string
	CallID            string
	OperationID       string
	RenewalSeq        uint64
	LeaseExpiresAt    time.Time
	AcquiredAt        time.Time
	LastRenewedAt     time.Time
}

// Validate checks that CoreActiveLease carries its required fencing fields.
func (l CoreActiveLease) Validate() error {
	if l.AgentID == "" || l.ProcessGeneration == "" || l.LineID == "" || l.CallID == "" {
		return fmt.Errorf("%w: agent_id, process_generation, line_id, and call_id are required", ErrInvalidCoreLease)
	}
	if l.LeaseExpiresAt.IsZero() {
		return fmt.Errorf("%w: lease_expires_at is required", ErrInvalidCoreLease)
	}
	return nil
}

// SweptLease describes one ghost busy lock evicted by CoreStaleLeaseSweeper.
type SweptLease struct {
	Lease   CoreActiveLease
	Reason  SweepReason
	SweptAt time.Time
}

// CoreStaleLeaseSweeper tracks Core-side hosted-line busy locks keyed on
// (AgentID, ProcessGeneration, LeaseExpiresAt) so unreachable or restarted
// hosting Agents can never leave permanent ghost busy locks in Core.
type CoreStaleLeaseSweeper struct {
	mu         sync.Mutex
	agentGen   map[string]string
	agentEpoch map[string]uint64
	runtimeGen map[string]string          // agentID + "\x00" + runtimeID -> runtimeGeneration
	leasesByID map[string]CoreActiveLease // keyed by CallID
	callByLine map[string]string          // LineID -> CallID
}

// NewCoreStaleLeaseSweeper constructs an empty CoreStaleLeaseSweeper.
func NewCoreStaleLeaseSweeper() *CoreStaleLeaseSweeper {
	return &CoreStaleLeaseSweeper{
		agentGen:   make(map[string]string),
		agentEpoch: make(map[string]uint64),
		runtimeGen: make(map[string]string),
		leasesByID: make(map[string]CoreActiveLease),
		callByLine: make(map[string]string),
	}
}

// RegisterAgentConnection updates an agent's live ProcessGeneration fenced by
// a monotonic authenticated connectionEpoch. Stale epochs (< current) are
// ignored without mutating live state. Returns all evicted stale leases so
// callers can tear down associated Core media sessions cleanly.
func (s *CoreStaleLeaseSweeper) RegisterAgentConnection(agentID, processGeneration string, connectionEpoch uint64, now time.Time) ([]SweptLease, bool) {
	if agentID == "" || processGeneration == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if curEpoch, ok := s.agentEpoch[agentID]; ok && connectionEpoch < curEpoch {
		return nil, false
	}
	s.agentEpoch[agentID] = connectionEpoch
	s.agentGen[agentID] = processGeneration
	return s.sweepLocked(now, agentID), true
}

// EvictAgentConnection sweeps all active leases associated with a disconnected
// (agentID, connectionEpoch) without affecting leases belonging to a newer
// reconnected connectionEpoch.
func (s *CoreStaleLeaseSweeper) EvictAgentConnection(agentID string, connectionEpoch uint64, now time.Time) []SweptLease {
	if agentID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	var swept []SweptLease
	for callID, lease := range s.leasesByID {
		if lease.AgentID != agentID {
			continue
		}
		if connectionEpoch > 0 && lease.ConnectionEpoch != connectionEpoch {
			continue
		}
		delete(s.leasesByID, callID)
		if s.callByLine[lease.LineID] == callID {
			delete(s.callByLine, lease.LineID)
		}
		swept = append(swept, SweptLease{
			Lease:   lease,
			Reason:  SweepReasonGenerationMismatch,
			SweptAt: now,
		})
	}
	sort.Slice(swept, func(i, j int) bool { return swept[i].Lease.CallID < swept[j].Lease.CallID })
	return swept
}

func runtimeGenKey(agentID, runtimeID string) string {
	return agentID + "\x00" + runtimeID
}

// RegisterRuntimeGeneration records the live RuntimeGeneration for one
// (agentID, runtimeID) and immediately sweeps leases from older runtime
// generations on that runtime.
func (s *CoreStaleLeaseSweeper) RegisterRuntimeGeneration(agentID, runtimeID, runtimeGeneration string, now time.Time) []SweptLease {
	if agentID == "" || runtimeID == "" || runtimeGeneration == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.runtimeGen[runtimeGenKey(agentID, runtimeID)] = runtimeGeneration
	return s.sweepLocked(now, agentID)
}

// RegisterAgentGeneration records the current live ProcessGeneration for
// agentID and immediately sweeps any existing leases belonging to older
// process generations of that agent.
func (s *CoreStaleLeaseSweeper) RegisterAgentGeneration(agentID, processGeneration string, now time.Time) []SweptLease {
	if agentID == "" || processGeneration == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.agentGen[agentID] = processGeneration
	return s.sweepLocked(now, agentID)
}

// Acquire registers a hosted-line busy lock at time now, automatically evicting
// any expired or superseded-generation lock on the target line first.
func (s *CoreStaleLeaseSweeper) Acquire(lease CoreActiveLease, now time.Time) error {
	if err := lease.Validate(); err != nil {
		return err
	}
	if !now.Before(lease.LeaseExpiresAt) {
		return ErrLeaseExpired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if liveGen, ok := s.agentGen[lease.AgentID]; ok && liveGen != "" && liveGen != lease.ProcessGeneration {
		return fmt.Errorf("%w: agent %s live generation is %s, got %s", ErrStaleProcessGeneration, lease.AgentID, liveGen, lease.ProcessGeneration)
	}
	if curEpoch, ok := s.agentEpoch[lease.AgentID]; ok && lease.ConnectionEpoch > 0 && lease.ConnectionEpoch < curEpoch {
		return fmt.Errorf("%w: agent %s live connection epoch is %d, got %d", ErrStaleProcessGeneration, lease.AgentID, curEpoch, lease.ConnectionEpoch)
	}
	if _, ok := s.agentGen[lease.AgentID]; !ok {
		s.agentGen[lease.AgentID] = lease.ProcessGeneration
	}
	if lease.ConnectionEpoch > 0 {
		if curEpoch, ok := s.agentEpoch[lease.AgentID]; !ok || lease.ConnectionEpoch > curEpoch {
			s.agentEpoch[lease.AgentID] = lease.ConnectionEpoch
		}
	}
	if lease.RuntimeID != "" && lease.RuntimeGeneration != "" {
		rKey := runtimeGenKey(lease.AgentID, lease.RuntimeID)
		if liveRuntimeGen, ok := s.runtimeGen[rKey]; ok && liveRuntimeGen != "" && liveRuntimeGen != lease.RuntimeGeneration {
			return fmt.Errorf("%w: runtime %s/%s live generation is %s, got %s", ErrStaleProcessGeneration, lease.AgentID, lease.RuntimeID, liveRuntimeGen, lease.RuntimeGeneration)
		}
		if _, ok := s.runtimeGen[rKey]; !ok {
			s.runtimeGen[rKey] = lease.RuntimeGeneration
		}
	}

	// Prevent an already-active CallID from being rebound to a different line
	// or hijacked by a different agent/generation.
	if prev, exists := s.leasesByID[lease.CallID]; exists {
		if _, stale := s.staleReasonLocked(prev, now); stale {
			delete(s.leasesByID, prev.CallID)
			if s.callByLine[prev.LineID] == prev.CallID {
				delete(s.callByLine, prev.LineID)
			}
		} else if prev.LineID != lease.LineID || prev.AgentID != lease.AgentID || prev.ProcessGeneration != lease.ProcessGeneration ||
			prev.RuntimeID != lease.RuntimeID || prev.RuntimeGeneration != lease.RuntimeGeneration {
			return fmt.Errorf("%w: call %s already bound to (%s,%s,%s)", ErrInvalidCoreLease, lease.CallID, prev.AgentID, prev.ProcessGeneration, prev.LineID)
		}
	}

	// Evict stale lock on the same line if expired or from an older generation.
	if existingCallID, busy := s.callByLine[lease.LineID]; busy {
		existing := s.leasesByID[existingCallID]
		if _, stale := s.staleReasonLocked(existing, now); stale {
			delete(s.leasesByID, existingCallID)
			delete(s.callByLine, lease.LineID)
		} else if existing.CallID != lease.CallID {
			return fmt.Errorf("%w: line %s locked by call %s", ErrLineAlreadyLocked, lease.LineID, existing.CallID)
		}
	}

	if lease.AcquiredAt.IsZero() {
		lease.AcquiredAt = now
	}
	if lease.RenewalSeq == 0 {
		lease.RenewalSeq = 1
	}
	lease.LastRenewedAt = now
	s.leasesByID[lease.CallID] = lease
	s.callByLine[lease.LineID] = lease.CallID
	return nil
}

// Renew extends LeaseExpiresAt for an existing live lease matching exact
// (AgentID, ProcessGeneration, CallID).
func (s *CoreStaleLeaseSweeper) Renew(agentID, processGeneration, callID string, newExpiresAt, now time.Time) error {
	if agentID == "" || processGeneration == "" || callID == "" || newExpiresAt.IsZero() {
		return ErrInvalidCoreLease
	}
	if !now.Before(newExpiresAt) {
		return ErrLeaseExpired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	lease, ok := s.leasesByID[callID]
	if !ok {
		return fmt.Errorf("%w: lease %s not found", ErrInvalidCoreLease, callID)
	}
	if lease.AgentID != agentID || lease.ProcessGeneration != processGeneration {
		return fmt.Errorf("%w: lease %s belongs to (%s,%s), got (%s,%s)", ErrStaleProcessGeneration, callID, lease.AgentID, lease.ProcessGeneration, agentID, processGeneration)
	}
	if reason, stale := s.staleReasonLocked(lease, now); stale {
		delete(s.leasesByID, callID)
		if s.callByLine[lease.LineID] == callID {
			delete(s.callByLine, lease.LineID)
		}
		if reason == SweepReasonGenerationMismatch {
			return ErrStaleProcessGeneration
		}
		return ErrLeaseExpired
	}

	lease.RenewalSeq++
	lease.LeaseExpiresAt = newExpiresAt
	lease.LastRenewedAt = now
	s.leasesByID[callID] = lease
	return nil
}

// RenewWithSeq extends LeaseExpiresAt only when renewalSeq is strictly greater
// than the lease's current RenewalSeq and the lease matches exact
// (AgentID, ProcessGeneration, CallID).
func (s *CoreStaleLeaseSweeper) RenewWithSeq(agentID, processGeneration, callID string, renewalSeq uint64, newExpiresAt, now time.Time) error {
	if agentID == "" || processGeneration == "" || callID == "" || newExpiresAt.IsZero() {
		return ErrInvalidCoreLease
	}
	if !now.Before(newExpiresAt) {
		return ErrLeaseExpired
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	lease, ok := s.leasesByID[callID]
	if !ok {
		return fmt.Errorf("%w: lease %s not found", ErrInvalidCoreLease, callID)
	}
	if lease.AgentID != agentID || lease.ProcessGeneration != processGeneration {
		return fmt.Errorf("%w: lease %s belongs to (%s,%s), got (%s,%s)", ErrStaleProcessGeneration, callID, lease.AgentID, lease.ProcessGeneration, agentID, processGeneration)
	}
	if renewalSeq <= lease.RenewalSeq {
		return fmt.Errorf("%w: got %d, current %d", ErrStaleRenewalSeq, renewalSeq, lease.RenewalSeq)
	}
	if reason, stale := s.staleReasonLocked(lease, now); stale {
		delete(s.leasesByID, callID)
		if s.callByLine[lease.LineID] == callID {
			delete(s.callByLine, lease.LineID)
		}
		if reason == SweepReasonGenerationMismatch {
			return ErrStaleProcessGeneration
		}
		return ErrLeaseExpired
	}

	lease.RenewalSeq = renewalSeq
	lease.LeaseExpiresAt = newExpiresAt
	lease.LastRenewedAt = now
	s.leasesByID[callID] = lease
	return nil
}

// Release removes an active lease ONLY when (AgentID, ProcessGeneration, CallID)
// match exactly so delayed releases from a prior generation cannot unlock a
// newer call.
func (s *CoreStaleLeaseSweeper) Release(agentID, processGeneration, callID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	lease, ok := s.leasesByID[callID]
	if !ok {
		return false
	}
	if lease.AgentID != agentID || lease.ProcessGeneration != processGeneration {
		return false
	}
	delete(s.leasesByID, callID)
	if s.callByLine[lease.LineID] == callID {
		delete(s.callByLine, lease.LineID)
	}
	return true
}

// Sweep evicts all leases whose ProcessGeneration no longer matches their
// AgentID's current live generation OR whose LeaseExpiresAt <= now.
// Results are returned in deterministic sorted order by CallID.
func (s *CoreStaleLeaseSweeper) Sweep(now time.Time) []SweptLease {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sweepLocked(now, "")
}

// ActiveLeaseForLine returns the currently held lease for lineID, if any.
func (s *CoreStaleLeaseSweeper) ActiveLeaseForLine(lineID string) (CoreActiveLease, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	callID, ok := s.callByLine[lineID]
	if !ok {
		return CoreActiveLease{}, false
	}
	lease, ok := s.leasesByID[callID]
	return lease, ok
}

// ActiveCount returns the number of currently tracked leases.
func (s *CoreStaleLeaseSweeper) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.leasesByID)
}

func (s *CoreStaleLeaseSweeper) staleReasonLocked(lease CoreActiveLease, now time.Time) (SweepReason, bool) {
	if liveGen, ok := s.agentGen[lease.AgentID]; ok && liveGen != "" && liveGen != lease.ProcessGeneration {
		return SweepReasonGenerationMismatch, true
	}
	if curEpoch, ok := s.agentEpoch[lease.AgentID]; ok && lease.ConnectionEpoch > 0 && lease.ConnectionEpoch < curEpoch {
		return SweepReasonGenerationMismatch, true
	}
	if lease.RuntimeID != "" && lease.RuntimeGeneration != "" {
		if liveRuntimeGen, ok := s.runtimeGen[runtimeGenKey(lease.AgentID, lease.RuntimeID)]; ok && liveRuntimeGen != "" && liveRuntimeGen != lease.RuntimeGeneration {
			return SweepReasonGenerationMismatch, true
		}
	}
	if lease.LeaseExpiresAt.IsZero() || !now.Before(lease.LeaseExpiresAt) {
		return SweepReasonLeaseExpired, true
	}
	return "", false
}

func (s *CoreStaleLeaseSweeper) sweepLocked(now time.Time, onlyAgentID string) []SweptLease {
	var swept []SweptLease
	for callID, lease := range s.leasesByID {
		if onlyAgentID != "" && lease.AgentID != onlyAgentID {
			continue
		}
		reason, stale := s.staleReasonLocked(lease, now)
		if !stale {
			continue
		}
		delete(s.leasesByID, callID)
		if s.callByLine[lease.LineID] == callID {
			delete(s.callByLine, lease.LineID)
		}
		swept = append(swept, SweptLease{
			Lease:   lease,
			Reason:  reason,
			SweptAt: now,
		})
	}
	sort.Slice(swept, func(i, j int) bool {
		return swept[i].Lease.CallID < swept[j].Lease.CallID
	})
	return swept
}
