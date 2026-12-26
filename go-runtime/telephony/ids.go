// Package telephony defines pure-Go, cross-platform shared telephony contracts
// used by MDD Core, desktop Agents, and Android native-core without pulling in
// CGO, GUI, audio-driver, or AGPL carrier dependencies.
package telephony

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// MaxIDLength matches agentlink and vowifiipc identifier bounds.
	MaxIDLength = 128

	// MinICCIDDigits and MaxICCIDDigits bound canonical decimal SIM ICCIDs.
	MinICCIDDigits = 10
	MaxICCIDDigits = 22
)

var (
	// ErrInvalidID indicates a malformed telephony identifier.
	ErrInvalidID = errors.New("invalid telephony identifier")
	// ErrInvalidRequestID indicates a malformed wire correlation RequestID.
	ErrInvalidRequestID = errors.New("invalid request_id")
	// ErrInvalidOperationID indicates a malformed paid-action OperationID.
	ErrInvalidOperationID = errors.New("invalid operation_id")
	// ErrInvalidCallID indicates a malformed durable CallID.
	ErrInvalidCallID = errors.New("invalid call_id")
	// ErrInvalidMessageID indicates a malformed durable MessageID.
	ErrInvalidMessageID = errors.New("invalid message_id")
	// ErrInvalidMediaSessionID indicates a malformed transport MediaSessionID.
	ErrInvalidMediaSessionID = errors.New("invalid media_session_id")
	// ErrInvalidICCID indicates a non-canonical or non-decimal ICCID value.
	ErrInvalidICCID = errors.New("invalid canonical decimal iccid")
)

// RequestID identifies a single wire-level request/response correlation (for
// example, one agentlink round-trip). It MUST NEVER be used as an at-most-once
// deduplication key for paid carrier actions.
type RequestID string

// OperationID identifies a single authorized business action (one dial, one
// answer, one SMS send). Automatic carrier dispatch is strictly at-most-once
// per OperationID.
type OperationID string

// CallID identifies a durable Core communication call entity. Learning a CallID
// does not grant hangup or media authority without an active lease.
type CallID string

// MessageID identifies a durable Core SMS message entity.
type MessageID string

// MediaSessionID identifies one pluggable voice media transport association.
// ICE restarts, TURN fallback, or Core WSS fallback rotate MediaSessionID
// without changing OperationID or CallID.
type MediaSessionID string

// IsValidIdentifier reports whether raw satisfies MDD's canonical identifier
// grammar (1..128 ASCII characters from [A-Za-z0-9-_.:]).
func IsValidIdentifier(raw string) bool {
	if len(raw) < 1 || len(raw) > MaxIDLength {
		return false
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':' {
			continue
		}
		return false
	}
	return true
}

// NewRequestID validates and constructs a wire-correlation RequestID.
func NewRequestID(raw string) (RequestID, error) {
	id := RequestID(raw)
	if err := id.Validate(); err != nil {
		return "", err
	}
	return id, nil
}

// Validate checks that RequestID conforms to MDD identifier rules.
func (id RequestID) Validate() error {
	if !IsValidIdentifier(string(id)) {
		return fmt.Errorf("%w: %w", ErrInvalidID, ErrInvalidRequestID)
	}
	return nil
}

// String returns the raw identifier string.
func (id RequestID) String() string { return string(id) }

// NewOperationID validates and constructs an at-most-once OperationID.
func NewOperationID(raw string) (OperationID, error) {
	id := OperationID(raw)
	if err := id.Validate(); err != nil {
		return "", err
	}
	return id, nil
}

// Validate checks that OperationID conforms to MDD identifier rules.
func (id OperationID) Validate() error {
	if !IsValidIdentifier(string(id)) {
		return fmt.Errorf("%w: %w", ErrInvalidID, ErrInvalidOperationID)
	}
	return nil
}

// String returns the raw identifier string.
func (id OperationID) String() string { return string(id) }

// NewCallID validates and constructs a durable CallID.
func NewCallID(raw string) (CallID, error) {
	id := CallID(raw)
	if err := id.Validate(); err != nil {
		return "", err
	}
	return id, nil
}

// Validate checks that CallID conforms to MDD identifier rules.
func (id CallID) Validate() error {
	if !IsValidIdentifier(string(id)) {
		return fmt.Errorf("%w: %w", ErrInvalidID, ErrInvalidCallID)
	}
	return nil
}

// String returns the raw identifier string.
func (id CallID) String() string { return string(id) }

// NewMessageID validates and constructs a durable MessageID.
func NewMessageID(raw string) (MessageID, error) {
	id := MessageID(raw)
	if err := id.Validate(); err != nil {
		return "", err
	}
	return id, nil
}

// Validate checks that MessageID conforms to MDD identifier rules.
func (id MessageID) Validate() error {
	if !IsValidIdentifier(string(id)) {
		return fmt.Errorf("%w: %w", ErrInvalidID, ErrInvalidMessageID)
	}
	return nil
}

// String returns the raw identifier string.
func (id MessageID) String() string { return string(id) }

// NewMediaSessionID validates and constructs a transport MediaSessionID.
func NewMediaSessionID(raw string) (MediaSessionID, error) {
	id := MediaSessionID(raw)
	if err := id.Validate(); err != nil {
		return "", err
	}
	return id, nil
}

// Validate checks that MediaSessionID conforms to MDD identifier rules.
func (id MediaSessionID) Validate() error {
	if !IsValidIdentifier(string(id)) {
		return fmt.Errorf("%w: %w", ErrInvalidID, ErrInvalidMediaSessionID)
	}
	return nil
}

// String returns the raw identifier string.
func (id MediaSessionID) String() string { return string(id) }

// OperationIdentity groups the distinct identity dimensions of a telephony
// operation so transport retries or media-session fallbacks never mutate
// paid-action OperationID or durable CallID/MessageID identity.
type OperationIdentity struct {
	RequestID      RequestID      `json:"request_id,omitempty"`
	OperationID    OperationID    `json:"operation_id"`
	CallID         CallID         `json:"call_id,omitempty"`
	MessageID      MessageID      `json:"message_id,omitempty"`
	MediaSessionID MediaSessionID `json:"media_session_id,omitempty"`
}

// ValidateCall validates an OperationIdentity for a call operation.
func (o OperationIdentity) ValidateCall() error {
	if o.RequestID != "" {
		if err := o.RequestID.Validate(); err != nil {
			return err
		}
	}
	if err := o.OperationID.Validate(); err != nil {
		return err
	}
	if err := o.CallID.Validate(); err != nil {
		return err
	}
	if o.MessageID != "" {
		return fmt.Errorf("%w: call operation must not set message_id", ErrInvalidID)
	}
	if o.MediaSessionID != "" {
		if err := o.MediaSessionID.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// ValidateMessage validates an OperationIdentity for an SMS operation.
func (o OperationIdentity) ValidateMessage() error {
	if o.RequestID != "" {
		if err := o.RequestID.Validate(); err != nil {
			return err
		}
	}
	if err := o.OperationID.Validate(); err != nil {
		return err
	}
	if err := o.MessageID.Validate(); err != nil {
		return err
	}
	if o.CallID != "" || o.MediaSessionID != "" {
		return fmt.Errorf("%w: message operation must not set call_id or media_session_id", ErrInvalidID)
	}
	return nil
}

// WithNewRequest returns a copy with a fresh wire RequestID (e.g. transport
// retry) while preserving OperationID, CallID, MessageID, and MediaSessionID.
func (o OperationIdentity) WithNewRequest(next RequestID) (OperationIdentity, error) {
	if err := next.Validate(); err != nil {
		return OperationIdentity{}, err
	}
	o.RequestID = next
	return o, nil
}

// WithRotatedMediaSession returns a copy updated for a new pluggable media
// transport session (ICE restart, TURN fallback, or Core WSS fallback) while
// guaranteeing OperationID and CallID remain immutable.
func (o OperationIdentity) WithRotatedMediaSession(next MediaSessionID) (OperationIdentity, error) {
	if err := o.ValidateCall(); err != nil {
		return OperationIdentity{}, err
	}
	if err := next.Validate(); err != nil {
		return OperationIdentity{}, err
	}
	if o.MediaSessionID == next {
		return OperationIdentity{}, fmt.Errorf("%w: rotated media_session_id must differ from current value", ErrInvalidMediaSessionID)
	}
	o.MediaSessionID = next
	return o, nil
}

// ValidateDecimalICCID validates a canonical decimal SIM ICCID containing
// strictly 10..22 ASCII digits ('0'..'9'). Hex characters, whitespace, and
// punctuation are rejected fail-closed.
func ValidateDecimalICCID(raw string) error {
	if len(raw) < MinICCIDDigits || len(raw) > MaxICCIDDigits {
		return fmt.Errorf("%w: length %d outside [%d,%d]", ErrInvalidICCID, len(raw), MinICCIDDigits, MaxICCIDDigits)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return fmt.Errorf("%w: non-decimal byte at index %d", ErrInvalidICCID, i)
		}
	}
	return nil
}

// NormalizeBCDICCID normalizes an ICCID read from a SIM source. Only when
// bcdProven is true and the final byte is a single trailing 'F'/'f' BCD pad
// nibble is that single trailing pad stripped before validating canonical
// 10..22 ASCII decimal digits. All other hexadecimal characters, multiple
// trailing 'F' pads, or unproven trailing 'F' bytes are rejected.
func NormalizeBCDICCID(raw string, bcdProven bool) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("%w: empty iccid", ErrInvalidICCID)
	}
	candidate := raw
	if bcdProven && (strings.HasSuffix(candidate, "F") || strings.HasSuffix(candidate, "f")) {
		candidate = candidate[:len(candidate)-1]
	}
	if err := ValidateDecimalICCID(candidate); err != nil {
		return "", err
	}
	return candidate, nil
}
