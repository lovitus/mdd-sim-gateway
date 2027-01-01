// Package hosted provides pure-Go, CGO_ENABLED=0 portable state machines and
// contracts for Agent-hosted telephony lines shared across Core, Windows
// desktop Agent, and Android native-core without pulling in internal/*,
// vowifi-go, fyne, or malgo dependencies.
package hosted

import (
	"errors"
	"fmt"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

const (
	// LineIDPrefix prefixes canonical durable line IDs for Agent-hosted SIMs.
	LineIDPrefix = "hosted-"
)

var (
	// ErrInvalidFence indicates a malformed or incomplete execution fence.
	ErrInvalidFence = errors.New("invalid hosted execution fence")
	// ErrGenerationMismatch indicates a stale or mismatched host/runtime/SIM fence.
	ErrGenerationMismatch = errors.New("generation_mismatch")
	// ErrCardConflict indicates overlapping live claims for the same canonical ICCID.
	ErrCardConflict = errors.New("card_identity_ambiguous")
	// ErrHostOffline indicates the hosting runtime is offline or publishing disabled.
	ErrHostOffline = errors.New("host_offline")
	// ErrOperationIDReused indicates the same operation_id was reused with a different payload.
	ErrOperationIDReused = errors.New("operation_id_reused")
)

// ExecutionFence uniquely fences one live Agent-hosted line publication and
// every remote command dispatched to it against host restarts, runtime
// restarts, USB/reader re-ownership, and SIM card swaps.
type ExecutionFence struct {
	AgentID                   string `json:"agent_id"`
	ProcessGeneration         string `json:"process_generation"`
	RuntimeID                 string `json:"runtime_id"`
	RuntimeGeneration         string `json:"runtime_generation"`
	ReaderOwnershipGeneration uint64 `json:"reader_ownership_generation"`
	SIMSessionGeneration      uint64 `json:"sim_session_generation"`
	CardID                    string `json:"card_id"`
	PublicationRevision       uint64 `json:"publication_revision"`
}

// CanonicalLineID returns the canonical durable line ID ("hosted-<ICCID>") for
// a validated 10..22 decimal ICCID, rejecting transient labels like
// "local:<readerName>".
func CanonicalLineID(cardID string) (string, error) {
	if err := telephony.ValidateDecimalICCID(cardID); err != nil {
		return "", fmt.Errorf("%w: %w", ErrInvalidFence, err)
	}
	return LineIDPrefix + cardID, nil
}

// Validate checks that every required fencing identity is valid and CardID is
// a strict canonical 10..22 decimal ICCID.
func (f ExecutionFence) Validate() error {
	if !telephony.IsValidIdentifier(f.AgentID) {
		return fmt.Errorf("%w: invalid agent_id", ErrInvalidFence)
	}
	if !telephony.IsValidIdentifier(f.ProcessGeneration) {
		return fmt.Errorf("%w: invalid process_generation", ErrInvalidFence)
	}
	if !telephony.IsValidIdentifier(f.RuntimeID) {
		return fmt.Errorf("%w: invalid runtime_id", ErrInvalidFence)
	}
	if !telephony.IsValidIdentifier(f.RuntimeGeneration) {
		return fmt.Errorf("%w: invalid runtime_generation", ErrInvalidFence)
	}
	if err := telephony.ValidateDecimalICCID(f.CardID); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidFence, err)
	}
	if f.PublicationRevision == 0 {
		return fmt.Errorf("%w: publication_revision must be > 0", ErrInvalidFence)
	}
	return nil
}

// CanonicalLineID returns "hosted-<card_id>" after validating CardID.
func (f ExecutionFence) CanonicalLineID() (string, error) {
	return CanonicalLineID(f.CardID)
}

// MatchesDispatch reports whether a live host fence satisfies an incoming
// dispatched command fence. PublicationRevision is checked when required > 0.
func (f ExecutionFence) MatchesDispatch(required ExecutionFence) bool {
	if f.AgentID != required.AgentID ||
		f.ProcessGeneration != required.ProcessGeneration ||
		f.RuntimeID != required.RuntimeID ||
		f.RuntimeGeneration != required.RuntimeGeneration ||
		f.ReaderOwnershipGeneration != required.ReaderOwnershipGeneration ||
		f.SIMSessionGeneration != required.SIMSessionGeneration ||
		f.CardID != required.CardID {
		return false
	}
	if required.PublicationRevision > 0 && f.PublicationRevision != required.PublicationRevision {
		return false
	}
	return true
}

// RuntimeKey identifies one logical runtime instance on a hosting Agent.
func (f ExecutionFence) RuntimeKey() string {
	return f.AgentID + "\x00" + f.RuntimeID
}
