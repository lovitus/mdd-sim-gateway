package hosted

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
)

var (
	// ErrInvalidInboundSMS indicates a malformed inbound SMS outbox record.
	ErrInvalidInboundSMS = errors.New("invalid hosted inbound sms record")
)

// InboundSMSRecord is a durable host-originated inbound SMS persisted before
// local notification/forwarding and retried to Core until telephony_event_ack.
type InboundSMSRecord struct {
	OriginEventID    string         `json:"origin_event_id"`
	OriginProducerID string         `json:"origin_producer_id"`
	LineID           string         `json:"line_id"`
	CardID           string         `json:"card_id"`
	Sender           string         `json:"sender"`
	Body             string         `json:"body"`
	ReceivedAt       time.Time      `json:"received_at"`
	Fence            ExecutionFence `json:"fence"`
	CoreMessageID    string         `json:"core_message_id,omitempty"`
	Acked            bool           `json:"acked,omitempty"`
	AckedAt          time.Time      `json:"acked_at,omitempty"`
	Attempts         int            `json:"attempts,omitempty"`
}

// Validate checks structural invariants on InboundSMSRecord.
func (r InboundSMSRecord) Validate() error {
	if !telephony.IsValidIdentifier(r.OriginEventID) {
		return fmt.Errorf("%w: invalid origin_event_id", ErrInvalidInboundSMS)
	}
	if !telephony.IsValidIdentifier(r.OriginProducerID) {
		return fmt.Errorf("%w: invalid origin_producer_id", ErrInvalidInboundSMS)
	}
	if err := telephony.ValidateDecimalICCID(r.CardID); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidInboundSMS, err)
	}
	wantLineID := LineIDPrefix + r.CardID
	if r.LineID != wantLineID {
		return fmt.Errorf("%w: line_id %q does not match %q", ErrInvalidInboundSMS, r.LineID, wantLineID)
	}
	if strings.TrimSpace(r.Sender) == "" {
		return fmt.Errorf("%w: sender is empty", ErrInvalidInboundSMS)
	}
	if r.ReceivedAt.IsZero() {
		return fmt.Errorf("%w: received_at is zero", ErrInvalidInboundSMS)
	}
	return nil
}

// DeriveOriginEventID produces a stable, canonical identifier for an inbound
// SMS event independent of ProcessGeneration or transient DB row IDs.
func DeriveOriginEventID(producerNamespace, cardID, externalRef, sender string, receivedAt time.Time, body string) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = fmt.Fprintf(h, "%d:%s|", len(s), s)
	}
	writePart(producerNamespace)
	writePart(cardID)
	writePart(externalRef)
	writePart(sender)
	writePart(receivedAt.UTC().Format(time.RFC3339Nano))
	writePart(body)
	return "evt-" + hex.EncodeToString(h.Sum(nil))[:32]
}

// OutboxStore is the durable persistence seam implemented by platform stores
// (Windows DPAPI file journal, Android Keystore DB, or Core/tests memory store).
type OutboxStore interface {
	Put(record InboundSMSRecord) (inserted bool, err error)
	Pending() ([]InboundSMSRecord, error)
	MarkAcked(originEventID, coreMessageID string, ackedAt time.Time) error
	HasOriginEvent(originEventID string) (bool, error)
}

// MemoryOutboxStore is a thread-safe in-memory OutboxStore reference.
type MemoryOutboxStore struct {
	mu      sync.Mutex
	records map[string]InboundSMSRecord
}

// NewMemoryOutboxStore constructs an empty MemoryOutboxStore.
func NewMemoryOutboxStore() *MemoryOutboxStore {
	return &MemoryOutboxStore{records: make(map[string]InboundSMSRecord)}
}

func (s *MemoryOutboxStore) Put(record InboundSMSRecord) (bool, error) {
	if err := record.Validate(); err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.records[record.OriginEventID]; exists {
		return false, nil
	}
	s.records[record.OriginEventID] = record
	return true, nil
}

func (s *MemoryOutboxStore) Pending() ([]InboundSMSRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []InboundSMSRecord
	for _, rec := range s.records {
		if !rec.Acked {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].ReceivedAt.Before(out[j].ReceivedAt)
		}
		return out[i].OriginEventID < out[j].OriginEventID
	})
	return out, nil
}

func (s *MemoryOutboxStore) MarkAcked(originEventID, coreMessageID string, ackedAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[originEventID]
	if !ok {
		return nil
	}
	rec.Acked = true
	rec.AckedAt = ackedAt
	if coreMessageID != "" {
		rec.CoreMessageID = coreMessageID
	}
	s.records[originEventID] = rec
	return nil
}

func (s *MemoryOutboxStore) HasOriginEvent(originEventID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.records[originEventID]
	return ok, nil
}

// InboundOutbox coordinates durable inbound SMS enqueueing, pending flush
// retrieval, ACK recording, and origin-aware snapshot echo suppression.
type InboundOutbox struct {
	store OutboxStore
}

// NewInboundOutbox binds an InboundOutbox to a durable OutboxStore.
func NewInboundOutbox(store OutboxStore) *InboundOutbox {
	if store == nil {
		store = NewMemoryOutboxStore()
	}
	return &InboundOutbox{store: store}
}

// Enqueue durably records an inbound SMS before local notification/forwarding.
// Returns inserted=false when OriginEventID was already recorded.
func (o *InboundOutbox) Enqueue(record InboundSMSRecord) (bool, error) {
	if err := record.Validate(); err != nil {
		return false, err
	}
	return o.store.Put(record)
}

// Pending returns unacknowledged inbound SMS records in deterministic time order.
func (o *InboundOutbox) Pending() ([]InboundSMSRecord, error) {
	return o.store.Pending()
}

// Ack marks one OriginEventID acknowledged by Core's telephony_event_ack.
func (o *InboundOutbox) Ack(originEventID, coreMessageID string, ackedAt time.Time) error {
	if !telephony.IsValidIdentifier(originEventID) {
		return fmt.Errorf("%w: invalid origin_event_id", ErrInvalidInboundSMS)
	}
	return o.store.MarkAcked(originEventID, coreMessageID, ackedAt)
}

// IsLocalEcho reports whether an echoed Core snapshot message matches an
// OriginEventID already persisted locally on this host, allowing the host to
// merge/suppress duplicate rows and notifications before firing alerts.
func (o *InboundOutbox) IsLocalEcho(originEventID string) (bool, error) {
	if originEventID == "" {
		return false, nil
	}
	return o.store.HasOriginEvent(originEventID)
}
