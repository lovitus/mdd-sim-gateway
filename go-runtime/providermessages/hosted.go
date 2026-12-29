package providermessages

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	bolt "go.etcd.io/bbolt"
)

const HostedSMSOperationSchemaVersion = 1

const (
	HostedSMSStatePendingDispatch = "pending_dispatch"
	HostedSMSStateSubmitted       = "submitted"
	HostedSMSStatePartialFailure  = "partial_failure"
	HostedSMSStateDeliveryUnknown = "delivery_unknown"
	HostedSMSStateRejected        = "rejected"
)

var (
	// ErrOperationIDReused signals that an existing OperationID was presented
	// with a different request digest.
	ErrOperationIDReused = errors.New("operation_id_reused")
	// ErrOperationNotFound signals no hosted SMS operation exists for OperationID.
	ErrOperationNotFound = errors.New("hosted sms operation not found")
)

type originDedupeEntry struct {
	EventID     string `json:"event_id"`
	Fingerprint []byte `json:"fingerprint"`
}

// HostedSMSOperation durably tracks one Core-dispatched hosted outbound SMS
// operation keyed by OperationID without fabricating synthetic KindSubmitted
// rows on transport uncertainty or partial multipart failure.
type HostedSMSOperation struct {
	SchemaVersion      int                        `json:"schema_version"`
	OperationID        string                     `json:"operation_id"`
	MessageID          string                     `json:"message_id"`
	LineID             string                     `json:"line_id"`
	CardID             string                     `json:"card_id"`
	PrincipalID        string                     `json:"principal_id,omitempty"`
	GrantID            string                     `json:"grant_id,omitempty"`
	Recipient          string                     `json:"recipient"`
	Body               string                     `json:"body"`
	RequestDigest      string                     `json:"request_digest"`
	State              string                     `json:"state"`
	PartsSubmitted     int                        `json:"parts_submitted,omitempty"`
	PartsTotal         int                        `json:"parts_total,omitempty"`
	PartialFailure     bool                       `json:"partial_failure,omitempty"`
	PossiblyDispatched bool                       `json:"possibly_dispatched,omitempty"`
	DeliveryState      string                     `json:"delivery_state,omitempty"`
	Parts              []telephony.SMSPartReceipt `json:"parts,omitempty"`
	ErrorCode          string                     `json:"error_code,omitempty"`
	Reason             string                     `json:"reason,omitempty"`
	AgentID            string                     `json:"agent_id,omitempty"`
	ProcessGeneration  string                     `json:"process_generation,omitempty"`
	RuntimeID          string                     `json:"runtime_id,omitempty"`
	RuntimeGeneration  string                     `json:"runtime_generation,omitempty"`
	CreatedAt          time.Time                  `json:"created_at"`
	UpdatedAt          time.Time                  `json:"updated_at"`
}

func (op HostedSMSOperation) Validate() error {
	if op.SchemaVersion != HostedSMSOperationSchemaVersion ||
		!identifier(op.OperationID) || !identifier(op.MessageID) ||
		!identifierMax(op.LineID, maxLineIDBytes) || !validCardID(op.CardID) ||
		strings.TrimSpace(op.Recipient) == "" || op.Body == "" || len(op.Body) > 8192 ||
		len(op.RequestDigest) != sha256.Size*2 || op.CreatedAt.IsZero() || op.UpdatedAt.IsZero() {
		return errors.New("invalid hosted sms operation record")
	}
	if op.PartsSubmitted < 0 || op.PartsTotal < 0 || (op.PartsTotal > 0 && op.PartsSubmitted > op.PartsTotal) {
		return errors.New("invalid hosted sms operation part counts")
	}
	switch op.State {
	case HostedSMSStatePendingDispatch, HostedSMSStateSubmitted, HostedSMSStatePartialFailure,
		HostedSMSStateDeliveryUnknown, HostedSMSStateRejected:
	default:
		return errors.New("invalid hosted sms operation state")
	}
	return nil
}

// HostedEventID deterministically derives a canonical Core event_id from the
// authenticated producer namespace and host-generated origin_event_id.
func HostedEventID(originProducerNamespace, originEventID string) string {
	sum := sha256.Sum256([]byte(originProducerNamespace + "\x00" + originEventID))
	return "hosted-" + hex.EncodeToString(sum[:16])
}

// AcceptHostedEvent durably records one Agent-hosted SMS event (transport="vowifi")
// deduplicated atomically in the non-disposable origin_event_dedupe_v1 bucket
// keyed by (originProducerNamespace, origin_event_id), independent of
// ProcessGeneration and DeleteHistory.
func (store *Store) AcceptHostedEvent(originProducerNamespace, cardID string, event Event, receivedAt time.Time) (Record, bool, error) {
	originProducerNamespace = strings.TrimSpace(originProducerNamespace)
	cardID = strings.TrimSpace(cardID)
	event.OriginEventID = strings.TrimSpace(event.OriginEventID)
	if !identifier(originProducerNamespace) || !identifier(event.OriginEventID) || !validCardID(cardID) || receivedAt.IsZero() {
		return Record{}, false, errors.New("invalid hosted message event identity")
	}
	event.OriginProducerID = originProducerNamespace
	if strings.TrimSpace(event.EventID) == "" {
		event.EventID = HostedEventID(originProducerNamespace, event.OriginEventID)
	}
	if err := event.Validate(); err != nil {
		return Record{}, false, err
	}
	event.ObservedAt = event.ObservedAt.UTC()
	receivedAt = receivedAt.UTC()

	// Canonical dedupe fingerprint deliberately ignores ProcessGeneration and
	// EventID so retries after host restarts deduplicate deterministically.
	fpEvent := event
	fpEvent.ProcessGeneration = ""
	fpEvent.EventID = ""
	rawOriginFingerprint, err := json.Marshal(fpEvent)
	if err != nil {
		return Record{}, false, err
	}

	rawEventFingerprintEvent := event
	rawEventFingerprintEvent.ProcessGeneration = ""
	rawEventFingerprint, err := json.Marshal(rawEventFingerprintEvent)
	if err != nil {
		return Record{}, false, err
	}

	const transport = "vowifi"
	originKey := encodeKey(originProducerNamespace, event.OriginEventID)

	var record Record
	stored := false
	err = store.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketPurgedLines).Get([]byte(event.LineID)) != nil {
			return errors.New("message line was permanently deleted")
		}
		originBucket := tx.Bucket(bucketOriginDedupe)
		if existingRaw := originBucket.Get(originKey); existingRaw != nil {
			var entry originDedupeEntry
			if json.Unmarshal(existingRaw, &entry) != nil || !identifier(entry.EventID) {
				return errors.New("stored origin event dedupe entry is corrupt")
			}
			if !bytes.Equal(entry.Fingerprint, rawOriginFingerprint) {
				return ErrConflict
			}
			event.EventID = entry.EventID
			record = Record{Event: event, Transport: transport, ReceivedAt: receivedAt, CardID: cardID}
			return nil
		}

		if event.Kind == KindDelivery && strings.TrimSpace(event.MessageID) == "" {
			if messageID, part, found := resolveDeliveryLink(tx.Bucket(bucketLinks), event, transport); found {
				event.MessageID, event.Part = messageID, part
			}
		}

		ids := tx.Bucket(bucketIDs)
		evKey := eventIdentity(event)
		if prior := ids.Get(evKey); prior != nil {
			if !bytes.Equal(prior, rawEventFingerprint) {
				return ErrConflict
			}
			record = Record{Event: event, Transport: transport, ReceivedAt: receivedAt, CardID: cardID}
			return nil
		}

		record = Record{Event: event, Transport: transport, ReceivedAt: receivedAt, CardID: cardID}
		wire, err := json.Marshal(record)
		if err != nil {
			return err
		}
		sequence, err := tx.Bucket(bucketRecords).NextSequence()
		if err != nil {
			return err
		}
		var recordKey [8]byte
		binary.BigEndian.PutUint64(recordKey[:], sequence)
		if err := tx.Bucket(bucketRecords).Put(recordKey[:], wire); err != nil {
			return err
		}
		if err := ids.Put(evKey, rawEventFingerprint); err != nil {
			return err
		}
		dedupeWire, err := json.Marshal(originDedupeEntry{
			EventID:     event.EventID,
			Fingerprint: rawOriginFingerprint,
		})
		if err != nil {
			return err
		}
		if err := originBucket.Put(originKey, dedupeWire); err != nil {
			return err
		}
		if event.Kind == KindReceived {
			if _, err := putNotificationSource(tx, event, cardID, transport, receivedAt); err != nil {
				return err
			}
		}
		if event.Kind == KindSubmitted {
			if err := storeDeliveryLinks(tx.Bucket(bucketLinks), event, transport); err != nil {
				return err
			}
		}
		if err := indexRecordTx(tx, recordKey[:], record); err != nil {
			return err
		}
		stored = true
		return nil
	})
	if err == nil && stored {
		store.notifyChange()
	}
	return record, stored, err
}

// LookupHostedSMSOperation retrieves an existing durable hosted outbound SMS
// operation receipt by OperationID. Returns ErrOperationIDReused when
// requestDigest is non-empty and differs from the stored digest.
func (store *Store) LookupHostedSMSOperation(operationID, requestDigest string) (HostedSMSOperation, bool, error) {
	operationID = strings.TrimSpace(operationID)
	if !identifier(operationID) {
		return HostedSMSOperation{}, false, errors.New("invalid hosted sms operation_id")
	}
	var op HostedSMSOperation
	found := false
	err := store.db.View(func(tx *bolt.Tx) error {
		wire := tx.Bucket(bucketHostedOps).Get([]byte(operationID))
		if wire == nil {
			return nil
		}
		if json.Unmarshal(wire, &op) != nil || op.Validate() != nil {
			return errors.New("stored hosted sms operation is corrupt")
		}
		if requestDigest != "" && op.RequestDigest != requestDigest {
			return ErrOperationIDReused
		}
		found = true
		return nil
	})
	return op, found, err
}

// ClaimHostedSMSOperation atomically persists a Core hosted SMS operation
// claim BEFORE dispatching to the hosting Agent. If the OperationID already
// exists with the same digest, returns (existing, false, nil); with a different
// digest returns ErrOperationIDReused.
func (store *Store) ClaimHostedSMSOperation(op HostedSMSOperation) (HostedSMSOperation, bool, error) {
	if err := op.Validate(); err != nil {
		return HostedSMSOperation{}, false, err
	}
	op.CreatedAt = op.CreatedAt.UTC()
	op.UpdatedAt = op.UpdatedAt.UTC()
	var result HostedSMSOperation
	claimed := false
	err := store.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketPurgedLines).Get([]byte(op.LineID)) != nil {
			return errors.New("message line was permanently deleted")
		}
		bucket := tx.Bucket(bucketHostedOps)
		if existingRaw := bucket.Get([]byte(op.OperationID)); existingRaw != nil {
			if json.Unmarshal(existingRaw, &result) != nil || result.Validate() != nil {
				return errors.New("stored hosted sms operation is corrupt")
			}
			if result.RequestDigest != op.RequestDigest {
				return ErrOperationIDReused
			}
			return nil
		}
		wire, err := json.Marshal(op)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(op.OperationID), wire); err != nil {
			return err
		}
		result = op
		claimed = true
		return nil
	})
	if err == nil && claimed {
		store.notifyChange()
	}
	return result, claimed, err
}

// FinalizeHostedSMSOperation atomically updates an existing durable hosted SMS
// operation receipt and optionally persists confirmed KindSubmitted events
// (never fabricating fake KindSubmitted rows when uncertain or unconfirmed).
func (store *Store) FinalizeHostedSMSOperation(op HostedSMSOperation, confirmedSubmitted []Event, receivedAt time.Time) error {
	if err := op.Validate(); err != nil {
		return err
	}
	op.CreatedAt = op.CreatedAt.UTC()
	op.UpdatedAt = op.UpdatedAt.UTC()
	if receivedAt.IsZero() {
		receivedAt = op.UpdatedAt
	}
	receivedAt = receivedAt.UTC()

	for i := range confirmedSubmitted {
		if confirmedSubmitted[i].Kind != KindSubmitted {
			return errors.New("only confirmed KindSubmitted events may be written during hosted sms finalization")
		}
		if err := confirmedSubmitted[i].Validate(); err != nil {
			return err
		}
	}

	err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketHostedOps)
		existingRaw := bucket.Get([]byte(op.OperationID))
		if existingRaw == nil {
			return ErrOperationNotFound
		}
		var existing HostedSMSOperation
		if json.Unmarshal(existingRaw, &existing) != nil || existing.Validate() != nil {
			return errors.New("stored hosted sms operation is corrupt")
		}
		if existing.RequestDigest != op.RequestDigest {
			return ErrOperationIDReused
		}
		wire, err := json.Marshal(op)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(op.OperationID), wire); err != nil {
			return err
		}
		for _, event := range confirmedSubmitted {
			event.ObservedAt = event.ObservedAt.UTC()
			fp := event
			fp.ProcessGeneration = ""
			rawFP, err := json.Marshal(fp)
			if err != nil {
				return err
			}
			ids := tx.Bucket(bucketIDs)
			evKey := eventIdentity(event)
			if prior := ids.Get(evKey); prior != nil {
				continue
			}
			record := Record{Event: event, Transport: "vowifi", ReceivedAt: receivedAt, CardID: op.CardID}
			recWire, err := json.Marshal(record)
			if err != nil {
				return err
			}
			seq, err := tx.Bucket(bucketRecords).NextSequence()
			if err != nil {
				return err
			}
			var recKey [8]byte
			binary.BigEndian.PutUint64(recKey[:], seq)
			if err := tx.Bucket(bucketRecords).Put(recKey[:], recWire); err != nil {
				return err
			}
			if err := ids.Put(evKey, rawFP); err != nil {
				return err
			}
			if err := storeDeliveryLinks(tx.Bucket(bucketLinks), event, "vowifi"); err != nil {
				return err
			}
			if err := indexRecordTx(tx, recKey[:], record); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		store.notifyChange()
	}
	return err
}
