package hosted

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

// OperationState records the durable lifecycle state of an at-most-once paid
// hosted operation.
type OperationState string

const (
	OperationPendingDispatch OperationState = "pending_dispatch"
	OperationCompleted       OperationState = "completed"
	OperationUncertain       OperationState = "uncertain"
	OperationRejected        OperationState = "rejected"
)

// OperationRecord persists a paid hosted operation claim BEFORE carrier entry
// or Agent dispatch so network drops or retries never trigger duplicate paid
// submissions.
type OperationRecord struct {
	OperationID   telephony.OperationID `json:"operation_id"`
	Action        string                `json:"action"`
	LineID        string                `json:"line_id"`
	CardID        string                `json:"card_id"`
	PrincipalID   string                `json:"principal_id,omitempty"`
	GrantID       string                `json:"grant_id,omitempty"`
	RequestDigest string                `json:"request_digest"`
	State         OperationState        `json:"state"`
	Fence         ExecutionFence        `json:"fence,omitempty"`
	SMSResult     *telephony.SMSResult  `json:"sms_result,omitempty"`
	DialResult    *telephony.DialResult `json:"dial_result,omitempty"`
	ErrorCode     string                `json:"error_code,omitempty"`
	Reason        string                `json:"reason,omitempty"`
	CreatedAt     time.Time             `json:"created_at"`
	UpdatedAt     time.Time             `json:"updated_at"`
}

// ComputeSMSRequestDigest computes a deterministic SHA-256 digest binding an
// OperationID to its exact target line, card, recipient, and message body.
func ComputeSMSRequestDigest(lineID, cardID, recipient, body string) string {
	h := sha256.New()
	write := func(s string) {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(s), s)
	}
	write("send_sms")
	write(lineID)
	write(cardID)
	write(recipient)
	write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// OperationStore is the durable idempotency persistence seam for Core and
// hosting Agents.
type OperationStore interface {
	Get(opID telephony.OperationID) (OperationRecord, bool, error)
	Claim(rec OperationRecord) (existing OperationRecord, claimed bool, err error)
	Update(rec OperationRecord) error
}

// MemoryOperationStore is a thread-safe in-memory OperationStore reference.
type MemoryOperationStore struct {
	mu      sync.Mutex
	records map[telephony.OperationID]OperationRecord
}

// NewMemoryOperationStore constructs an empty MemoryOperationStore.
func NewMemoryOperationStore() *MemoryOperationStore {
	return &MemoryOperationStore{records: make(map[telephony.OperationID]OperationRecord)}
}

func (s *MemoryOperationStore) Get(opID telephony.OperationID) (OperationRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[opID]
	return rec, ok, nil
}

func (s *MemoryOperationStore) Claim(rec OperationRecord) (OperationRecord, bool, error) {
	if err := rec.OperationID.Validate(); err != nil {
		return OperationRecord{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.records[rec.OperationID]; ok {
		if existing.RequestDigest != "" && rec.RequestDigest != "" && existing.RequestDigest != rec.RequestDigest {
			return existing, false, ErrOperationIDReused
		}
		return existing, false, nil
	}
	s.records[rec.OperationID] = rec
	return rec, true, nil
}

func (s *MemoryOperationStore) Update(rec OperationRecord) error {
	if err := rec.OperationID.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.records[rec.OperationID]; !ok {
		return errors.New("operation record not found")
	}
	s.records[rec.OperationID] = rec
	return nil
}
