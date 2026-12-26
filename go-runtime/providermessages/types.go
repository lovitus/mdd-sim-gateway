// Package providermessages carries durable SMS business events from a local
// VoWiFi provider into Core. It is deliberately separate from provider facts:
// registration/readiness snapshots are replaceable state, while messages and
// delivery reports are append-only business records.
package providermessages

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
)

func CellularEventID(cardID, fingerprint string) (string, error) {
	cardID, fingerprint = strings.TrimSpace(cardID), strings.ToLower(strings.TrimSpace(fingerprint))
	if !validCardID(cardID) || len(fingerprint) != sha256.Size*2 {
		return "", errors.New("invalid cellular message identity")
	}
	if _, err := hex.DecodeString(fingerprint); err != nil {
		return "", errors.New("invalid cellular message fingerprint")
	}
	digest := sha256.Sum256([]byte(cardID + "\x00" + fingerprint))
	return "cellular-" + hex.EncodeToString(digest[:]), nil
}

const SchemaVersion = 1

const NotificationSourceSchemaVersion = 1

const (
	maxLineIDBytes = 128
	maxSenderBytes = 512
)

var ErrInvalidNotificationSource = errors.New("stored notification source is invalid")

type Kind string

const (
	KindReceived  Kind = "received"
	KindSubmitted Kind = "submitted"
	KindDelivery  Kind = "delivery"
)

type Event struct {
	SchemaVersion      int       `json:"schema_version"`
	EventID            string    `json:"event_id"`
	LineID             string    `json:"line_id"`
	ProviderID         string    `json:"provider_id"`
	ProcessGeneration  string    `json:"process_generation,omitempty"`
	Kind               Kind      `json:"kind"`
	ObservedAt         time.Time `json:"observed_at"`
	MessageID          string    `json:"message_id,omitempty"`
	Part               int       `json:"part,omitempty"`
	Sender             string    `json:"sender,omitempty"`
	Recipient          string    `json:"recipient,omitempty"`
	Body               string    `json:"body,omitempty"`
	CallID             string    `json:"call_id,omitempty"`
	InReplyTo          string    `json:"in_reply_to,omitempty"`
	RPMR               int       `json:"rp_mr,omitempty"`
	State              string    `json:"state,omitempty"`
	SIPCode            int       `json:"sip_code,omitempty"`
	RPCause            int       `json:"rp_cause,omitempty"`
	Error              string    `json:"error,omitempty"`
	OriginEventID      string    `json:"origin_event_id,omitempty"`
	OriginProducerID   string    `json:"origin_producer_id,omitempty"`
	PrincipalID        string    `json:"principal_id,omitempty"`
	GrantID            string    `json:"grant_id,omitempty"`
	OperationID        string    `json:"operation_id,omitempty"`
	PartsSubmitted     int       `json:"parts_submitted,omitempty"`
	PartsTotal         int       `json:"parts_total,omitempty"`
	PartialFailure     bool      `json:"partial_failure,omitempty"`
	PossiblyDispatched bool      `json:"possibly_dispatched,omitempty"`
	DeliveryState      string    `json:"delivery_state,omitempty"`
}

type Record struct {
	Event
	Transport         string    `json:"transport"`
	ReceivedAt        time.Time `json:"received_at"`
	Source            string    `json:"source,omitempty"`
	CardID            string    `json:"card_id,omitempty"`
	SessionGeneration string    `json:"session_generation,omitempty"`
}

type NotificationSource struct {
	SchemaVersion int       `json:"schema_version"`
	SourceID      string    `json:"source_id"`
	LineID        string    `json:"line_id"`
	CardID        string    `json:"card_id"`
	Transport     string    `json:"transport"`
	Sender        string    `json:"sender"`
	Body          string    `json:"body"`
	ReceivedAt    time.Time `json:"received_at"`
	Acked         bool      `json:"acked,omitempty"`
}

func (source NotificationSource) Validate() error {
	if source.SchemaVersion != NotificationSourceSchemaVersion || !identifier(source.SourceID) ||
		!identifierMax(source.LineID, maxLineIDBytes) || (source.Transport != "vowifi" && source.Transport != "cellular") ||
		len(source.Body) > 16<<10 || source.ReceivedAt.IsZero() ||
		(!source.Acked && (!validCardID(source.CardID) || strings.TrimSpace(source.Sender) == "" || len(source.Sender) > maxSenderBytes)) ||
		(source.Acked && (source.CardID != "" || source.Sender != "" || source.Body != "")) {
		return errors.New("invalid message notification source")
	}
	return nil
}

func validCardID(value string) bool {
	return httpx.ValidCardID(value, 4, 32)
}

func (event Event) Validate() error {
	if event.SchemaVersion != SchemaVersion || !identifier(event.EventID) ||
		!identifierMax(event.LineID, maxLineIDBytes) || !identifier(event.ProviderID) ||
		!identifier(event.ProcessGeneration) || event.ObservedAt.IsZero() {
		return errors.New("invalid provider message identity")
	}
	if len(event.Body) > 16<<10 || len(event.Error) > 4096 || event.Part < 0 ||
		event.SIPCode < 0 || event.SIPCode > 699 || event.RPMR < 0 || event.RPMR > 255 ||
		event.PartsSubmitted < 0 || event.PartsTotal < 0 ||
		(event.PartsTotal > 0 && event.PartsSubmitted > event.PartsTotal) {
		return errors.New("invalid provider message fields")
	}
	for _, optionalID := range []string{event.OriginEventID, event.OriginProducerID, event.PrincipalID, event.GrantID, event.OperationID} {
		if optionalID != "" && !identifier(optionalID) {
			return errors.New("invalid provider message correlation identity")
		}
	}
	switch event.Kind {
	case KindReceived:
		if strings.TrimSpace(event.Sender) == "" || len(event.Sender) > maxSenderBytes ||
			(event.Body == "" && strings.TrimSpace(event.MessageID) == "") {
			return errors.New("invalid received SMS")
		}
	case KindSubmitted:
		if !identifier(event.MessageID) || event.Part < 1 || strings.TrimSpace(event.Recipient) == "" ||
			(strings.TrimSpace(event.CallID) == "" && event.RPMR == 0) {
			return errors.New("invalid submitted SMS part")
		}
	case KindDelivery:
		if strings.TrimSpace(event.CallID) == "" && strings.TrimSpace(event.InReplyTo) == "" && event.RPMR == 0 {
			return errors.New("delivery report has no correlation identity")
		}
		if strings.TrimSpace(event.State) == "" {
			return errors.New("delivery report has no state")
		}
	default:
		return errors.New("invalid provider message kind")
	}
	return nil
}

func identifier(value string) bool {
	return identifierMax(value, 200)
}

func identifierMax(value string, maximum int) bool {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maximum {
		return false
	}
	for _, character := range value {
		if character <= 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}
