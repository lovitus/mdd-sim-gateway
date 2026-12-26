// Package messaging implements the pure-Go, CGO_ENABLED=0 deterministic SMS
// pre-dispatch intent and uncertainty reconciler shared across Windows desktop
// (DPAPI storage adapter) and Android (Keystore storage adapter).
package messaging

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// IntentState captures the durable lifecycle of one outbound paid SMS intent.
type IntentState string

const (
	IntentPendingDispatch     IntentState = "pending_dispatch"
	IntentSubmitted           IntentState = "submitted"
	IntentPartialFailure      IntentState = "partial_failure"
	IntentDispatchedUncertain IntentState = "dispatched_uncertain"
	IntentProvenNotDispatched IntentState = "proven_not_dispatched"
)

var (
	// ErrInvalidIntent indicates missing or malformed SMS intent fields.
	ErrInvalidIntent = errors.New("invalid sms intent")
	// ErrUncertainDuplicateBlocked indicates one or more prior uncertain or
	// partial intents exist for the same (lineID, recipient, body) and explicit
	// user confirmation acknowledging ALL outstanding operation IDs is required.
	ErrUncertainDuplicateBlocked = errors.New("uncertain_sms_duplicate_blocked")
	// ErrOperationIDReused indicates an existing OperationID was reused with a
	// different (lineID, recipient, body) payload.
	ErrOperationIDReused = errors.New("operation_id_reused")
	// ErrIntentNotFound indicates no pre-dispatch intent exists for OperationID.
	ErrIntentNotFound = errors.New("sms intent not found")
)

// Intent is one durable pre-dispatch SMS record persisted BEFORE carrier entry.
type Intent struct {
	OperationID        telephony.OperationID      `json:"operation_id"`
	MessageID          telephony.MessageID        `json:"message_id,omitempty"`
	LineID             string                     `json:"line_id"`
	CardID             string                     `json:"card_id"`
	Recipient          string                     `json:"recipient"`
	Body               string                     `json:"body"`
	ContentDigest      string                     `json:"content_digest"`
	State              IntentState                `json:"state"`
	PartsSubmitted     int                        `json:"parts_submitted,omitempty"`
	PartsTotal         int                        `json:"parts_total,omitempty"`
	PartialFailure     bool                       `json:"partial_failure,omitempty"`
	PossiblyDispatched bool                       `json:"possibly_dispatched,omitempty"`
	DeliveryState      string                     `json:"delivery_state,omitempty"`
	Parts              []telephony.SMSPartReceipt `json:"parts,omitempty"`
	ErrorCode          string                     `json:"error_code,omitempty"`
	Reason             string                     `json:"reason,omitempty"`
	CreatedAt          time.Time                  `json:"created_at"`
	UpdatedAt          time.Time                  `json:"updated_at"`
}

// ComputeContentDigest returns a deterministic SHA-256 hex digest for
// (lineID, cardID, recipient, body) used for duplicate-uncertainty protection.
func ComputeContentDigest(lineID, cardID, recipient, body string) string {
	h := sha256.New()
	write := func(s string) {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(s), s)
	}
	write(strings.TrimSpace(lineID))
	write(strings.TrimSpace(cardID))
	write(strings.TrimSpace(recipient))
	write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// Store is the durable storage adapter implemented by platform-specific
// encrypted journals (Windows DPAPI file, Android Keystore DB, or tests).
type Store interface {
	Get(opID telephony.OperationID) (Intent, bool, error)
	ListByContentDigest(digest string) ([]Intent, error)
	Put(intent Intent) error
}

// MemoryStore is a thread-safe in-memory reference Store.
type MemoryStore struct {
	mu      sync.Mutex
	records map[telephony.OperationID]Intent
}

// NewMemoryStore constructs an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{records: make(map[telephony.OperationID]Intent)}
}

func (s *MemoryStore) Get(opID telephony.OperationID) (Intent, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[opID]
	return rec, ok, nil
}

func (s *MemoryStore) ListByContentDigest(digest string) ([]Intent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Intent
	for _, rec := range s.records {
		if rec.ContentDigest == digest {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OperationID < out[j].OperationID })
	return out, nil
}

func (s *MemoryStore) Put(intent Intent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[intent.OperationID] = intent
	return nil
}

// PrepareRequest captures the inputs to PrepareDispatch.
type PrepareRequest struct {
	OperationID telephony.OperationID
	MessageID   telephony.MessageID
	LineID      string
	CardID      string
	Recipient   string
	Body        string
	// ConfirmedUncertainIDs carries explicit operator confirmation acknowledging
	// ALL outstanding uncertain/partial OperationIDs for the same content digest
	// (preserving Android's stronger all-outstanding-IDs guard).
	ConfirmedUncertainIDs []telephony.OperationID
}

// Reconciler enforces pre-dispatch intent persistence, all-outstanding-uncertain-ID
// duplicate blocking, and fail-closed post-dispatch outcome classification.
type Reconciler struct {
	store Store
}

// NewReconciler wraps a durable Store.
func NewReconciler(store Store) *Reconciler {
	if store == nil {
		store = NewMemoryStore()
	}
	return &Reconciler{store: store}
}

// PrepareDispatch checks existing operation idempotency and all outstanding
// uncertain/partial intents for the same (lineID, cardID, recipient, body),
// then persists a durable IntentPendingDispatch record BEFORE carrier entry.
func (r *Reconciler) PrepareDispatch(req PrepareRequest, now time.Time) (Intent, []telephony.OperationID, bool, error) {
	if err := req.OperationID.Validate(); err != nil {
		return Intent{}, nil, false, fmt.Errorf("%w: %w", ErrInvalidIntent, err)
	}
	if req.MessageID != "" {
		if err := req.MessageID.Validate(); err != nil {
			return Intent{}, nil, false, fmt.Errorf("%w: %w", ErrInvalidIntent, err)
		}
	}
	if strings.TrimSpace(req.LineID) == "" || strings.TrimSpace(req.CardID) == "" ||
		strings.TrimSpace(req.Recipient) == "" || req.Body == "" {
		return Intent{}, nil, false, fmt.Errorf("%w: missing line_id, card_id, recipient, or body", ErrInvalidIntent)
	}

	digest := ComputeContentDigest(req.LineID, req.CardID, req.Recipient, req.Body)

	// 1. Exact OperationID lookup: idempotent replay or conflict detection.
	if existing, found, err := r.store.Get(req.OperationID); err != nil {
		return Intent{}, nil, false, err
	} else if found {
		if existing.ContentDigest != digest {
			return existing, nil, false, ErrOperationIDReused
		}
		return existing, nil, false, nil
	}

	// 2. All-outstanding-uncertain-IDs guard: block any new OperationID for the
	// same payload unless the caller explicitly acknowledged EVERY outstanding
	// pending/uncertain/partial intent ID.
	prior, err := r.store.ListByContentDigest(digest)
	if err != nil {
		return Intent{}, nil, false, err
	}
	var outstanding []telephony.OperationID
	for _, rec := range prior {
		switch rec.State {
		case IntentPendingDispatch, IntentDispatchedUncertain, IntentPartialFailure:
			outstanding = append(outstanding, rec.OperationID)
		}
	}
	if len(outstanding) > 0 {
		acked := make(map[telephony.OperationID]bool, len(req.ConfirmedUncertainIDs))
		for _, id := range req.ConfirmedUncertainIDs {
			acked[id] = true
		}
		for _, id := range outstanding {
			if !acked[id] {
				return Intent{}, outstanding, false, ErrUncertainDuplicateBlocked
			}
		}
	}

	intent := Intent{
		OperationID:        req.OperationID,
		MessageID:          req.MessageID,
		LineID:             strings.TrimSpace(req.LineID),
		CardID:             strings.TrimSpace(req.CardID),
		Recipient:          strings.TrimSpace(req.Recipient),
		Body:               req.Body,
		ContentDigest:      digest,
		State:              IntentPendingDispatch,
		PossiblyDispatched: true, // fail-closed while in-flight
		DeliveryState:      telephony.SMSDeliveryPending,
		CreatedAt:          now.UTC(),
		UpdatedAt:          now.UTC(),
	}
	if err := r.store.Put(intent); err != nil {
		return Intent{}, nil, false, err
	}
	return intent, nil, true, nil
}

// ReconcileRawOutcomeJSON parses a post-dispatch helper/JNI JSON outcome and
// updates the durable intent. Crucially:
//   - Any malformed/empty JSON reply after dispatch MUST stay
//     IntentDispatchedUncertain (fixing Windows' ignored-unmarshal bug and
//     Android's empty-{} bug!).
//   - Full success with PartsSubmitted == PartsTotal and !PartialFailure
//     resolves cleanly to IntentSubmitted even when mobilevowifi sets
//     possibly_dispatched=true on success.
func (r *Reconciler) ReconcileRawOutcomeJSON(opID telephony.OperationID, rawJSON []byte, transportErr error, provenPreDispatchReject bool, now time.Time) (Intent, error) {
	intent, found, err := r.store.Get(opID)
	if err != nil {
		return Intent{}, err
	}
	if !found {
		return Intent{}, ErrIntentNotFound
	}
	intent.UpdatedAt = now.UTC()

	// Only explicit pre-dispatch rejections (never entered carrier) may clear uncertainty.
	if provenPreDispatchReject && len(bytesTrimSpace(rawJSON)) == 0 {
		intent.State = IntentProvenNotDispatched
		intent.PossiblyDispatched = false
		intent.DeliveryState = telephony.SMSDeliveryFailed
		if transportErr != nil {
			intent.Reason = transportErr.Error()
		}
		if err := r.store.Put(intent); err != nil {
			return Intent{}, err
		}
		return intent, nil
	}

	trimmed := bytesTrimSpace(rawJSON)
	if len(trimmed) == 0 || string(trimmed) == "{}" {
		// Empty or "{}" post-dispatch reply MUST remain uncertain (NEVER provenNotDispatched!).
		intent.State = IntentDispatchedUncertain
		intent.PossiblyDispatched = true
		intent.DeliveryState = telephony.SMSDeliveryUnknown
		intent.ErrorCode = "empty_post_dispatch_outcome"
		if transportErr != nil {
			intent.Reason = transportErr.Error()
		}
		if err := r.store.Put(intent); err != nil {
			return Intent{}, err
		}
		return intent, nil
	}

	var parsed telephony.SMSResult
	if unmarshalErr := json.Unmarshal(trimmed, &parsed); unmarshalErr != nil {
		// Malformed post-dispatch JSON MUST remain dispatched_uncertain, NEVER "failed"!
		intent.State = IntentDispatchedUncertain
		intent.PossiblyDispatched = true
		intent.DeliveryState = telephony.SMSDeliveryUnknown
		intent.ErrorCode = "malformed_post_dispatch_outcome"
		intent.Reason = unmarshalErr.Error()
		if err := r.store.Put(intent); err != nil {
			return Intent{}, err
		}
		return intent, nil
	}

	return r.ReconcileOutcome(opID, parsed, transportErr, now)
}

// ReconcileOutcome applies a typed telephony.SMSResult to a pre-dispatch intent.
func (r *Reconciler) ReconcileOutcome(opID telephony.OperationID, res telephony.SMSResult, execErr error, now time.Time) (Intent, error) {
	intent, found, err := r.store.Get(opID)
	if err != nil {
		return Intent{}, err
	}
	if !found {
		return Intent{}, ErrIntentNotFound
	}
	intent.UpdatedAt = now.UTC()
	intent.PartsSubmitted = res.PartsSubmitted
	intent.PartsTotal = res.PartsTotal
	intent.PartialFailure = res.PartialFailure
	intent.Parts = append([]telephony.SMSPartReceipt(nil), res.Parts...)
	if res.ErrorCode != "" {
		intent.ErrorCode = res.ErrorCode
	}
	if res.Reason != "" {
		intent.Reason = res.Reason
	} else if execErr != nil {
		intent.Reason = execErr.Error()
	}

	switch {
	case execErr == nil && !res.PartialFailure && res.PartsSubmitted > 0 &&
		(res.PartsTotal == 0 || res.PartsSubmitted == res.PartsTotal) &&
		res.DeliveryState != telephony.SMSDeliveryUnknown:
		// mobilevowifi sets PossiblyDispatched=true on full success too; classify
		// clean complete submission as IntentSubmitted!
		intent.State = IntentSubmitted
		intent.PossiblyDispatched = false
		if res.DeliveryState != "" {
			intent.DeliveryState = res.DeliveryState
		} else {
			intent.DeliveryState = telephony.SMSDeliverySubmitted
		}

	case res.PartialFailure || (res.PartsSubmitted > 0 && res.PartsTotal > 0 && res.PartsSubmitted < res.PartsTotal):
		intent.State = IntentPartialFailure
		intent.PartialFailure = true
		intent.PossiblyDispatched = true
		if res.DeliveryState != "" {
			intent.DeliveryState = res.DeliveryState
		} else {
			intent.DeliveryState = telephony.SMSDeliveryUnknown
		}

	case res.PossiblyDispatched || res.PartsSubmitted > 0 || res.DeliveryState == telephony.SMSDeliveryUnknown ||
		(execErr != nil && res.PartsTotal == 0 && res.ErrorCode == ""):
		intent.State = IntentDispatchedUncertain
		intent.PossiblyDispatched = true
		intent.DeliveryState = telephony.SMSDeliveryUnknown

	default:
		intent.State = IntentProvenNotDispatched
		intent.PossiblyDispatched = false
		intent.DeliveryState = telephony.SMSDeliveryFailed
	}

	if err := r.store.Put(intent); err != nil {
		return Intent{}, err
	}
	return intent, nil
}

func bytesTrimSpace(in []byte) []byte {
	return []byte(strings.TrimSpace(string(in)))
}
