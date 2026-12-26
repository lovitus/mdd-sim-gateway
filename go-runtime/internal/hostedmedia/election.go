package hostedmedia

import (
	"time"
)

// IncomingElectionKey is the atomic election key for one hosted incoming call.
// Critically, principal and operation_id are NEVER part of this key so two
// concurrent principals or two tabs of the same principal always race against
// the exact same lock entry.
type IncomingElectionKey struct {
	Account           string
	LineID            string
	AgentID           string
	ProcessGeneration string
	RuntimeID         string
	RuntimeGeneration string
	IncomingEventID   string
}

// IncomingElectionWinner records the winning remote claimant (or local host
// user) for an incoming call election.
type IncomingElectionWinner struct {
	Principal      string
	ClientInstance string
	OperationID    string
	CallID         string
	ClaimEpoch     uint64
	OwnerLeaseID   string
	MediaSessionID string
	AdmissionID    string
	State          string // "claiming", "active", "answered_elsewhere", "ended", "rejected"
	ClaimedAt      time.Time
}

func normalizeAccount(account, cardID string) string {
	if account != "" {
		return account
	}
	if cardID != "" {
		return cardID
	}
	return "default"
}

// tryElectIncomingLocked atomically elects a single winner for key under
// service.mu. Returning (winner, true, nil) grants exclusive dispatch rights.
// Losing claimants receive ErrIncomingAlreadyClaimed or ErrAnsweredElsewhere
// and MUST only release their own local media without sending hangup/reject.
func (service *Service) tryElectIncomingLocked(key IncomingElectionKey, candidate IncomingElectionWinner) (IncomingElectionWinner, bool, error) {
	if existing, ok := service.elections[key]; ok {
		if existing.State == "answered_elsewhere" {
			return *existing, false, ErrAnsweredElsewhere
		}
		if existing.Principal == candidate.Principal &&
			existing.OperationID == candidate.OperationID &&
			existing.OwnerLeaseID == candidate.OwnerLeaseID {
			return *existing, true, nil
		}
		return *existing, false, ErrIncomingAlreadyClaimed
	}
	service.claimEpoch++
	candidate.ClaimEpoch = service.claimEpoch
	if candidate.State == "" {
		candidate.State = "claiming"
	}
	entry := candidate
	service.elections[key] = &entry
	return entry, true, nil
}

// lookupElectionLocked returns the current winner for key if any.
func (service *Service) lookupElectionLocked(key IncomingElectionKey) (IncomingElectionWinner, bool) {
	if existing, ok := service.elections[key]; ok {
		return *existing, true
	}
	return IncomingElectionWinner{}, false
}

// updateElectionStateLocked updates the winner state ONLY when called by the
// exact winning owner_lease_id + operation_id.
func (service *Service) updateElectionStateLocked(key IncomingElectionKey, ownerLeaseID, operationID, state string) bool {
	existing, ok := service.elections[key]
	if !ok {
		return false
	}
	if existing.OwnerLeaseID != ownerLeaseID || (operationID != "" && existing.OperationID != operationID) {
		return false
	}
	existing.State = state
	return true
}

// releaseElectionIfOwnerLocked removes an in-flight "claiming" election ONLY
// when the caller matches exact (ownerLeaseID, operationID). A loser can never
// evict a winner.
func (service *Service) releaseElectionIfOwnerLocked(key IncomingElectionKey, ownerLeaseID, operationID string) bool {
	existing, ok := service.elections[key]
	if !ok {
		return false
	}
	if existing.OwnerLeaseID != ownerLeaseID || existing.OperationID != operationID {
		return false
	}
	if existing.State != "claiming" {
		return false
	}
	delete(service.elections, key)
	return true
}

// markElectionAnsweredElsewhereLocked records that the local host user (or
// another native endpoint on the host) answered the incoming call first.
func (service *Service) markElectionAnsweredElsewhereLocked(key IncomingElectionKey, callID string, now time.Time) {
	if existing, ok := service.elections[key]; ok {
		existing.State = "answered_elsewhere"
		return
	}
	service.claimEpoch++
	service.elections[key] = &IncomingElectionWinner{
		Principal:  "local_host_user",
		CallID:     callID,
		ClaimEpoch: service.claimEpoch,
		State:      "answered_elsewhere",
		ClaimedAt:  now,
	}
}
