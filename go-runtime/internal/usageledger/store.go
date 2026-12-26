// Package usageledger implements Core's append-only BoltDB usage & CDR ledger
// (usage-ledger.db, 0600). Records are idempotently keyed by operation_id,
// reserve per-grant quotas pre-dispatch, settle strictly from authoritative
// carrier timestamps or SMS part counts (never RTP frame counts), and have NO
// delete API so clearing UI call/message history can never erase CDRs.
package usageledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltsnapshot"
	bolt "go.etcd.io/bbolt"
)

const (
	SchemaVersion        = 1
	DefaultTariffVersion = "v1"

	KindCall = "call"
	KindSMS  = "sms"

	WindowMonthly = "monthly"
	WindowDaily   = "daily"

	ReservationReserved  = "reserved"
	ReservationSettled   = "settled"
	ReservationReleased  = "released"
	ReservationUncertain = "uncertain"

	StateAdmitted   = "admitted"
	StateActive     = "active"
	StateCompleted  = "completed"
	StateUnanswered = "unanswered"
	StateRejected   = "rejected"
	StateFailed     = "failed"
	StateUncertain  = "uncertain"
)

var (
	bucketEntries             = []byte("usage-entries-v1")
	bucketSeq                 = []byte("usage-seq-v1")
	bucketIdxPrincipal        = []byte("usage-idx-principal-v1")
	bucketIdxLine             = []byte("usage-idx-line-v1")
	bucketIdxCarrierCall      = []byte("usage-idx-carrier-call-v1")
	bucketMeta                = []byte("usage-meta-v1")
	metaNextSeqKey            = []byte("next_seq")
	metaCarrierIdxBackfillKey = []byte("carrier_call_idx_v1")

	ErrOperationIDReused = errors.New("operation_id reused with a different payload")
	ErrEntryNotFound     = errors.New("usage ledger entry not found")
	ErrInvalidRequest    = errors.New("invalid usage ledger request")
)

// QuotaLimits defines optional per-grant usage ceilings evaluated pre-dispatch.
// Nil limit pointers mean unlimited; explicit 0 means strictly zero allowed.
type QuotaLimits struct {
	Window         string `json:"window,omitempty"` // "monthly" (default) or "daily"
	MaxCallMinutes *int64 `json:"max_call_minutes,omitempty"`
	MaxSMSParts    *int64 `json:"max_sms_parts,omitempty"`
}

func (q *QuotaLimits) Validate() error {
	if q == nil {
		return nil
	}
	q.Window = strings.TrimSpace(q.Window)
	if q.Window == "" {
		q.Window = WindowMonthly
	}
	if q.Window != WindowMonthly && q.Window != WindowDaily {
		return fmt.Errorf("invalid quota window %q", q.Window)
	}
	if q.MaxCallMinutes != nil && *q.MaxCallMinutes < 0 {
		return errors.New("max_call_minutes cannot be negative")
	}
	if q.MaxSMSParts != nil && *q.MaxSMSParts < 0 {
		return errors.New("max_sms_parts cannot be negative")
	}
	return nil
}

// QuotaExceededError is returned when pre-dispatch quota reservation would
// exceed a LineGrant's configured ceiling.
type QuotaExceededError struct {
	Unit     string    `json:"unit"`
	Limit    int64     `json:"limit"`
	Used     int64     `json:"used"`
	Reserved int64     `json:"reserved"`
	ResetsAt time.Time `json:"resets_at"`
}

func (e *QuotaExceededError) Error() string {
	return fmt.Sprintf("usage quota exceeded for %s: used=%d reserved=%d limit=%d", e.Unit, e.Used, e.Reserved, e.Limit)
}

func (e *QuotaExceededError) HTTPStatus() int { return http.StatusForbidden }

func (e *QuotaExceededError) Body() map[string]any {
	return map[string]any{
		"code":           "quota_exceeded",
		"layer":          "usage_quota",
		"dispatch_state": "not_dispatched",
		"dispatched":     false,
		"retryable":      false,
		"unit":           e.Unit,
		"limit":          e.Limit,
		"used":           e.Used,
		"reserved":       e.Reserved,
		"resets_at":      e.ResetsAt.UTC().Format(time.RFC3339),
	}
}

// Entry is one immutable/append-only CDR & quota settlement record.
type Entry struct {
	SchemaVersion         int        `json:"schema_version"`
	Sequence              uint64     `json:"sequence"`
	OperationID           string     `json:"operation_id"`
	RequestDigest         string     `json:"request_digest"`
	Kind                  string     `json:"kind"` // "call" | "sms"
	AccountID             string     `json:"account_id"`
	PrincipalID           string     `json:"principal_id"`
	GrantID               string     `json:"grant_id,omitempty"`
	LineID                string     `json:"line_id"`
	CardID                string     `json:"card_id,omitempty"`
	HostAgentID           string     `json:"host_agent_id,omitempty"`
	HostProcessGeneration string     `json:"host_process_generation,omitempty"`
	ProviderKind          string     `json:"provider_kind,omitempty"`
	MediaPath             string     `json:"media_path,omitempty"` // "p2p" | "turn_relay" | "core_wss"
	CarrierCallOrMsgID    string     `json:"carrier_call_or_msg_id,omitempty"`
	RequestedDest         string     `json:"requested_dest"`
	NormalizedE164        string     `json:"normalized_e164,omitempty"`
	DestCountry           string     `json:"dest_country,omitempty"`
	NumberClass           string     `json:"number_class,omitempty"`
	TariffVersion         string     `json:"tariff_version"`
	AdmittedAt            time.Time  `json:"admitted_at"`
	AnsweredAt            *time.Time `json:"answered_at,omitempty"`
	EndedAt               *time.Time `json:"ended_at,omitempty"`
	UpdatedAt             time.Time  `json:"updated_at"`
	ReservedUnits         int64      `json:"reserved_units"`
	BillableSeconds       int64      `json:"billable_seconds"`
	BillableParts         int64      `json:"billable_parts"`
	TerminalState         string     `json:"terminal_state"`
	UncertaintyReason     string     `json:"uncertainty_reason,omitempty"`
	ReservationState      string     `json:"reservation_state"`
}

// ReserveRequest describes a pre-dispatch admission into the ledger.
type ReserveRequest struct {
	OperationID           string
	Kind                  string // "call" or "sms"
	AccountID             string
	PrincipalID           string
	GrantID               string
	LineID                string
	CardID                string
	HostAgentID           string
	HostProcessGeneration string
	ProviderKind          string
	MediaPath             string
	CarrierCallOrMsgID    string
	RequestedDest         string
	NormalizedE164        string
	DestCountry           string
	NumberClass           string
	ReserveUnits          int64 // default 1
}

// UsageSummary reports settled + currently reserved units in a quota window.
type UsageSummary struct {
	AccountID           string    `json:"account_id,omitempty"`
	PrincipalID         string    `json:"principal_id,omitempty"`
	LineID              string    `json:"line_id,omitempty"`
	Window              string    `json:"window"`
	WindowStart         time.Time `json:"window_start"`
	ResetsAt            time.Time `json:"resets_at"`
	CallSecondsUsed     int64     `json:"call_seconds_used"`
	CallMinutesUsed     int64     `json:"call_minutes_used"`
	CallMinutesReserved int64     `json:"call_minutes_reserved"`
	SMSPartsUsed        int64     `json:"sms_parts_used"`
	SMSPartsReserved    int64     `json:"sms_parts_reserved"`
	UncertainOperations int64     `json:"uncertain_operations"`
}

// QueryFilter scopes ledger reads.
type QueryFilter struct {
	PrincipalID string
	LineID      string
	Kind        string
	From        time.Time
	To          time.Time
	BeforeSeq   uint64
	Limit       int
}

// QueryResult is a reverse-chronological page of ledger entries.
type QueryResult struct {
	Entries    []Entry `json:"entries"`
	NextBefore uint64  `json:"next_before,omitempty"`
}

// Store owns the append-only usage-ledger.db BoltDB file.
type Store struct {
	db        *bolt.DB
	closeOnce sync.Once
	closeErr  error
}

// Open opens or initializes usage-ledger.db with 0600 permissions.
func Open(path string, timeout time.Duration) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" || timeout <= 0 {
		return nil, errors.New("invalid usage ledger configuration")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: timeout})
	if err != nil {
		return nil, err
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, b := range [][]byte{bucketEntries, bucketSeq, bucketIdxPrincipal, bucketIdxLine, bucketIdxCarrierCall, bucketMeta} {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		if !bytes.Equal(meta.Get(metaCarrierIdxBackfillKey), []byte{1}) {
			cIdx := tx.Bucket(bucketIdxCarrierCall)
			if err := tx.Bucket(bucketEntries).ForEach(func(_, raw []byte) error {
				var entry Entry
				if json.Unmarshal(raw, &entry) != nil {
					return nil
				}
				if entry.Kind == KindCall && strings.TrimSpace(entry.LineID) != "" && strings.TrimSpace(entry.CarrierCallOrMsgID) != "" {
					_ = cIdx.Put(carrierCallIndexKey(entry.LineID, entry.CarrierCallOrMsgID), []byte(entry.OperationID))
				}
				return nil
			}); err != nil {
				return err
			}
			if err := meta.Put(metaCarrierIdxBackfillKey, []byte{1}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closeErr = s.db.Close()
	})
	return s.closeErr
}

// Backup writes a consistent point-in-time BoltDB snapshot for systembackup.
func (s *Store) Backup() ([]byte, error) {
	if s == nil {
		return nil, errors.New("usage ledger is nil")
	}
	return boltsnapshot.Read(s.db)
}

func computeDigest(req ReserveRequest) string {
	h := sha256.New()
	for _, part := range []string{
		strings.TrimSpace(req.Kind),
		strings.TrimSpace(req.AccountID),
		strings.TrimSpace(req.PrincipalID),
		strings.TrimSpace(req.LineID),
		strings.TrimSpace(req.RequestedDest),
		strings.TrimSpace(req.NormalizedE164),
	} {
		_, _ = h.Write([]byte(part))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// WindowBounds computes the UTC start and reset boundary for "monthly" or "daily".
func WindowBounds(window string, now time.Time) (string, time.Time, time.Time) {
	now = now.UTC()
	if window == WindowDaily {
		start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
		return WindowDaily, start, start.AddDate(0, 0, 1)
	}
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	return WindowMonthly, start, start.AddDate(0, 1, 0)
}

// Reserve atomically admits an operation_id and enforces QuotaLimits prior to
// carrier dispatch. Duplicate retries with the exact same operation_id and
// payload return (existingEntry, false, nil) with zero double-counting.
func (s *Store) Reserve(req ReserveRequest, quota QuotaLimits, now time.Time) (Entry, bool, error) {
	if s == nil {
		return Entry{}, false, errors.New("usage ledger unavailable")
	}
	req.OperationID = strings.TrimSpace(req.OperationID)
	req.Kind = strings.TrimSpace(req.Kind)
	req.AccountID = strings.TrimSpace(req.AccountID)
	req.PrincipalID = strings.TrimSpace(req.PrincipalID)
	req.LineID = strings.TrimSpace(req.LineID)
	if req.OperationID == "" || (req.Kind != KindCall && req.Kind != KindSMS) || req.PrincipalID == "" || req.LineID == "" {
		return Entry{}, false, ErrInvalidRequest
	}
	if req.AccountID == "" {
		req.AccountID = "default"
	}
	if req.ReserveUnits <= 0 {
		req.ReserveUnits = 1
	}
	if err := quota.Validate(); err != nil {
		return Entry{}, false, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	digest := computeDigest(req)
	var result Entry
	var created bool

	err := s.db.Update(func(tx *bolt.Tx) error {
		entries := tx.Bucket(bucketEntries)
		if raw := entries.Get([]byte(req.OperationID)); raw != nil {
			var existing Entry
			if err := json.Unmarshal(raw, &existing); err != nil {
				return err
			}
			if existing.RequestDigest != digest {
				return ErrOperationIDReused
			}
			result = existing
			created = false
			return nil
		}

		// Enforce quota inside the same write transaction.
		window, windowStart, resetsAt := WindowBounds(quota.Window, now)
		if (req.Kind == KindCall && quota.MaxCallMinutes != nil) || (req.Kind == KindSMS && quota.MaxSMSParts != nil) {
			sum, err := summarizeTx(tx, req.PrincipalID, req.LineID, window, windowStart, resetsAt)
			if err != nil {
				return err
			}
			if req.Kind == KindCall && quota.MaxCallMinutes != nil {
				limit := *quota.MaxCallMinutes
				if sum.CallMinutesUsed+sum.CallMinutesReserved+req.ReserveUnits > limit {
					return &QuotaExceededError{
						Unit:     "call_minutes",
						Limit:    limit,
						Used:     sum.CallMinutesUsed,
						Reserved: sum.CallMinutesReserved,
						ResetsAt: resetsAt,
					}
				}
			}
			if req.Kind == KindSMS && quota.MaxSMSParts != nil {
				limit := *quota.MaxSMSParts
				if sum.SMSPartsUsed+sum.SMSPartsReserved+req.ReserveUnits > limit {
					return &QuotaExceededError{
						Unit:     "sms_parts",
						Limit:    limit,
						Used:     sum.SMSPartsUsed,
						Reserved: sum.SMSPartsReserved,
						ResetsAt: resetsAt,
					}
				}
			}
		}

		seq := nextSequenceTx(tx)
		entry := Entry{
			SchemaVersion:         SchemaVersion,
			Sequence:              seq,
			OperationID:           req.OperationID,
			RequestDigest:         digest,
			Kind:                  req.Kind,
			AccountID:             req.AccountID,
			PrincipalID:           req.PrincipalID,
			GrantID:               strings.TrimSpace(req.GrantID),
			LineID:                req.LineID,
			CardID:                strings.TrimSpace(req.CardID),
			HostAgentID:           strings.TrimSpace(req.HostAgentID),
			HostProcessGeneration: strings.TrimSpace(req.HostProcessGeneration),
			ProviderKind:          strings.TrimSpace(req.ProviderKind),
			MediaPath:             strings.TrimSpace(req.MediaPath),
			CarrierCallOrMsgID:    strings.TrimSpace(req.CarrierCallOrMsgID),
			RequestedDest:         strings.TrimSpace(req.RequestedDest),
			NormalizedE164:        strings.TrimSpace(req.NormalizedE164),
			DestCountry:           strings.TrimSpace(req.DestCountry),
			NumberClass:           strings.TrimSpace(req.NumberClass),
			TariffVersion:         DefaultTariffVersion,
			AdmittedAt:            now,
			UpdatedAt:             now,
			ReservedUnits:         req.ReserveUnits,
			TerminalState:         StateAdmitted,
			ReservationState:      ReservationReserved,
		}
		if err := putEntryTx(tx, entry); err != nil {
			return err
		}
		result = entry
		created = true
		return nil
	})
	return result, created, err
}

// MarkActive records authoritative carrier answer timestamp on a call entry.
func (s *Store) MarkActive(operationID, carrierID, mediaPath string, answeredAt time.Time) error {
	if s == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return ErrInvalidRequest
	}
	if answeredAt.IsZero() {
		answeredAt = time.Now().UTC()
	} else {
		answeredAt = answeredAt.UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		entry, err := getEntryTx(tx, operationID)
		if err != nil {
			return err
		}
		if entry.AnsweredAt == nil {
			ts := answeredAt
			entry.AnsweredAt = &ts
		}
		if strings.TrimSpace(carrierID) != "" {
			entry.CarrierCallOrMsgID = strings.TrimSpace(carrierID)
		}
		if strings.TrimSpace(mediaPath) != "" {
			entry.MediaPath = strings.TrimSpace(mediaPath)
		}
		if entry.TerminalState == StateAdmitted || entry.TerminalState == StateUncertain {
			entry.TerminalState = StateActive
		}
		entry.UpdatedAt = answeredAt
		return updateEntryBodyTx(tx, entry)
	})
}

// SettleCallByCarrierID settles an open/reserved call ledger entry strictly
// from authoritative call-history carrier timestamps, keyed by persisted
// (line_id, carrier_call_id). Survives Core restarts, remote hangups, browser
// crashes, and media-lease timeouts where the client never sent calls/end.
// Returns (true, nil) if an entry was newly settled, (false, nil) if no open
// matching entry existed (idempotent no-op).
func (s *Store) SettleCallByCarrierID(lineID, carrierCallID, terminalState, uncertaintyReason string, answeredAt, endedAt *time.Time, now time.Time) (bool, error) {
	if s == nil {
		return false, nil
	}
	lineID = strings.TrimSpace(lineID)
	carrierCallID = strings.TrimSpace(carrierCallID)
	if lineID == "" || carrierCallID == "" {
		return false, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	settled := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		opKey := tx.Bucket(bucketIdxCarrierCall).Get(carrierCallIndexKey(lineID, carrierCallID))
		if len(opKey) == 0 {
			return nil
		}
		entry, err := getEntryTx(tx, string(opKey))
		if err != nil {
			if errors.Is(err, ErrEntryNotFound) {
				return nil
			}
			return err
		}
		if entry.Kind != KindCall {
			return nil
		}
		if entry.ReservationState == ReservationSettled || entry.ReservationState == ReservationReleased {
			return nil
		}
		if answeredAt != nil && !answeredAt.IsZero() && entry.AnsweredAt == nil {
			ts := answeredAt.UTC()
			entry.AnsweredAt = &ts
		}
		if endedAt != nil && !endedAt.IsZero() {
			ts := endedAt.UTC()
			entry.EndedAt = &ts
		} else {
			ts := now
			entry.EndedAt = &ts
		}
		entry.TerminalState = strings.TrimSpace(terminalState)
		if entry.TerminalState == "" {
			entry.TerminalState = StateCompleted
		}
		entry.UncertaintyReason = strings.TrimSpace(uncertaintyReason)
		entry.UpdatedAt = now
		switch entry.TerminalState {
		case StateRejected:
			entry.ReservationState = ReservationReleased
			entry.ReservedUnits = 0
			entry.BillableSeconds = 0
		case StateUncertain:
			entry.ReservationState = ReservationUncertain
			if endedAt == nil || endedAt.IsZero() {
				entry.EndedAt = nil
			}
			if entry.ReservedUnits <= 0 {
				entry.ReservedUnits = 1
			}
		default:
			entry.ReservationState = ReservationSettled
			entry.ReservedUnits = 0
			if entry.AnsweredAt != nil && entry.EndedAt != nil && entry.EndedAt.After(*entry.AnsweredAt) {
				secs := int64(math.Ceil(entry.EndedAt.Sub(*entry.AnsweredAt).Seconds()))
				if secs < 0 {
					secs = 0
				}
				entry.BillableSeconds = secs
			} else {
				entry.BillableSeconds = 0
			}
		}
		if err := updateEntryBodyTx(tx, entry); err != nil {
			return err
		}
		settled = true
		return nil
	})
	return settled, err
}

// SettleCall settles a call ledger entry strictly from authoritative carrier
// answer & hangup timestamps (NEVER RTP frame counts).
func (s *Store) SettleCall(operationID, carrierID, mediaPath, terminalState, uncertaintyReason string, answeredAt, endedAt *time.Time, now time.Time) error {
	if s == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return ErrInvalidRequest
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		entry, err := getEntryTx(tx, operationID)
		if err != nil {
			return err
		}
		if strings.TrimSpace(carrierID) != "" {
			entry.CarrierCallOrMsgID = strings.TrimSpace(carrierID)
		}
		if strings.TrimSpace(mediaPath) != "" {
			entry.MediaPath = strings.TrimSpace(mediaPath)
		}
		if answeredAt != nil && !answeredAt.IsZero() && entry.AnsweredAt == nil {
			ts := answeredAt.UTC()
			entry.AnsweredAt = &ts
		}
		if endedAt != nil && !endedAt.IsZero() {
			ts := endedAt.UTC()
			entry.EndedAt = &ts
		}
		entry.TerminalState = strings.TrimSpace(terminalState)
		if entry.TerminalState == "" {
			entry.TerminalState = StateCompleted
		}
		entry.UncertaintyReason = strings.TrimSpace(uncertaintyReason)
		entry.UpdatedAt = now

		switch entry.TerminalState {
		case StateRejected:
			entry.ReservationState = ReservationReleased
			entry.ReservedUnits = 0
			entry.BillableSeconds = 0
		case StateUncertain:
			entry.ReservationState = ReservationUncertain
			if endedAt == nil || endedAt.IsZero() {
				entry.EndedAt = nil
			}
			if entry.ReservedUnits <= 0 {
				entry.ReservedUnits = 1
			}
		default:
			entry.ReservationState = ReservationSettled
			entry.ReservedUnits = 0
			if entry.AnsweredAt != nil && entry.EndedAt != nil && entry.EndedAt.After(*entry.AnsweredAt) {
				secs := int64(math.Ceil(entry.EndedAt.Sub(*entry.AnsweredAt).Seconds()))
				if secs < 0 {
					secs = 0
				}
				entry.BillableSeconds = secs
			} else {
				entry.BillableSeconds = 0
			}
		}
		return updateEntryBodyTx(tx, entry)
	})
}

// SettleSMS settles an SMS ledger entry strictly from actual submitted parts.
func (s *Store) SettleSMS(operationID, carrierID string, partsSubmitted int, terminalState, uncertaintyReason string, now time.Time) error {
	if s == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return ErrInvalidRequest
	}
	if partsSubmitted < 0 {
		partsSubmitted = 0
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		entry, err := getEntryTx(tx, operationID)
		if err != nil {
			return err
		}
		if strings.TrimSpace(carrierID) != "" {
			entry.CarrierCallOrMsgID = strings.TrimSpace(carrierID)
		}
		entry.TerminalState = strings.TrimSpace(terminalState)
		if entry.TerminalState == "" {
			entry.TerminalState = StateCompleted
		}
		entry.UncertaintyReason = strings.TrimSpace(uncertaintyReason)
		end := now
		entry.EndedAt = &end
		entry.UpdatedAt = now

		switch entry.TerminalState {
		case StateRejected:
			entry.ReservationState = ReservationReleased
			entry.ReservedUnits = 0
			entry.BillableParts = 0
		case StateUncertain:
			entry.ReservationState = ReservationUncertain
			entry.BillableParts = int64(partsSubmitted)
			if int64(partsSubmitted) > entry.ReservedUnits {
				entry.ReservedUnits = int64(partsSubmitted)
			}
			if entry.ReservedUnits <= 0 {
				entry.ReservedUnits = 1
			}
		default:
			entry.ReservationState = ReservationSettled
			entry.ReservedUnits = 0
			entry.BillableParts = int64(partsSubmitted)
		}
		return updateEntryBodyTx(tx, entry)
	})
}

// Get returns a single ledger entry by operation_id.
func (s *Store) Get(operationID string) (Entry, bool, error) {
	if s == nil {
		return Entry{}, false, nil
	}
	var out Entry
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		raw := tx.Bucket(bucketEntries).Get([]byte(strings.TrimSpace(operationID)))
		if raw == nil {
			return nil
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return err
		}
		found = true
		return nil
	})
	return out, found, err
}

// Summarize aggregates settled and reserved usage in the requested calendar window.
func (s *Store) Summarize(principalID, lineID, window string, now time.Time) (UsageSummary, error) {
	if s == nil {
		return UsageSummary{}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	normWindow, start, resetsAt := WindowBounds(window, now)
	var summary UsageSummary
	err := s.db.View(func(tx *bolt.Tx) error {
		var err error
		summary, err = summarizeTx(tx, strings.TrimSpace(principalID), strings.TrimSpace(lineID), normWindow, start, resetsAt)
		return err
	})
	return summary, err
}

// Query lists append-only ledger records newest-first with pre-LIMIT filtering.
func (s *Store) Query(filter QueryFilter) (QueryResult, error) {
	if s == nil {
		return QueryResult{Entries: []Entry{}}, nil
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	principalID := strings.TrimSpace(filter.PrincipalID)
	lineID := strings.TrimSpace(filter.LineID)
	kind := strings.TrimSpace(filter.Kind)

	out := QueryResult{Entries: make([]Entry, 0, limit)}
	err := s.db.View(func(tx *bolt.Tx) error {
		entries := tx.Bucket(bucketEntries)
		var cursor *bolt.Cursor
		var prefix []byte
		switch {
		case principalID != "":
			cursor = tx.Bucket(bucketIdxPrincipal).Cursor()
			prefix = append([]byte(principalID), 0)
		case lineID != "":
			cursor = tx.Bucket(bucketIdxLine).Cursor()
			prefix = append([]byte(lineID), 0)
		default:
			cursor = tx.Bucket(bucketSeq).Cursor()
		}

		var key, val []byte
		if len(prefix) == 0 {
			if filter.BeforeSeq > 0 {
				var target [8]byte
				binary.BigEndian.PutUint64(target[:], filter.BeforeSeq)
				key, val = cursor.Seek(target[:])
				if key == nil {
					key, val = cursor.Last()
				} else {
					key, val = cursor.Prev()
				}
			} else {
				key, val = cursor.Last()
			}
		} else {
			key, val = seekReverseIndex(cursor, prefix, filter.BeforeSeq)
		}

		var lastIncludedSeq uint64
		for ; key != nil; key, val = cursor.Prev() {
			if len(prefix) > 0 && !bytes.HasPrefix(key, prefix) {
				break
			}
			var seq uint64
			if len(prefix) == 0 {
				if len(key) != 8 {
					continue
				}
				seq = binary.BigEndian.Uint64(key)
			} else {
				seqBytes := key[len(prefix):]
				if len(seqBytes) != 8 {
					continue
				}
				seq = binary.BigEndian.Uint64(seqBytes)
			}
			raw := entries.Get(val)
			if raw == nil {
				continue
			}
			var entry Entry
			if err := json.Unmarshal(raw, &entry); err != nil {
				return err
			}
			if principalID != "" && entry.PrincipalID != principalID {
				continue
			}
			if lineID != "" && entry.LineID != lineID {
				continue
			}
			if kind != "" && entry.Kind != kind {
				continue
			}
			if !filter.From.IsZero() && entry.AdmittedAt.Before(filter.From) {
				continue
			}
			if !filter.To.IsZero() && entry.AdmittedAt.After(filter.To) {
				continue
			}
			if len(out.Entries) == limit {
				out.NextBefore = lastIncludedSeq
				break
			}
			out.Entries = append(out.Entries, entry)
			lastIncludedSeq = seq
		}
		return nil
	})
	return out, err
}

func summarizeTx(tx *bolt.Tx, principalID, lineID, window string, windowStart, resetsAt time.Time) (UsageSummary, error) {
	sum := UsageSummary{
		PrincipalID: principalID,
		LineID:      lineID,
		Window:      window,
		WindowStart: windowStart,
		ResetsAt:    resetsAt,
	}
	entries := tx.Bucket(bucketEntries)
	var cursor *bolt.Cursor
	var prefix []byte
	switch {
	case principalID != "":
		cursor = tx.Bucket(bucketIdxPrincipal).Cursor()
		prefix = append([]byte(principalID), 0)
	case lineID != "":
		cursor = tx.Bucket(bucketIdxLine).Cursor()
		prefix = append([]byte(lineID), 0)
	default:
		cursor = tx.Bucket(bucketSeq).Cursor()
	}
	var key, val []byte
	if len(prefix) == 0 {
		key, val = cursor.First()
	} else {
		key, val = cursor.Seek(prefix)
	}
	for ; key != nil; key, val = cursor.Next() {
		if len(prefix) > 0 && !bytes.HasPrefix(key, prefix) {
			break
		}
		raw := entries.Get(val)
		if raw == nil {
			continue
		}
		var entry Entry
		if err := json.Unmarshal(raw, &entry); err != nil {
			return UsageSummary{}, err
		}
		if principalID != "" && entry.PrincipalID != principalID {
			continue
		}
		if lineID != "" && entry.LineID != lineID {
			continue
		}
		if entry.AdmittedAt.Before(windowStart) {
			continue
		}
		if sum.AccountID == "" {
			sum.AccountID = entry.AccountID
		}
		if entry.ReservationState == ReservationUncertain {
			sum.UncertainOperations++
		}
		switch entry.Kind {
		case KindCall:
			switch entry.ReservationState {
			case ReservationSettled:
				sum.CallSecondsUsed += entry.BillableSeconds
				if entry.BillableSeconds > 0 {
					sum.CallMinutesUsed += (entry.BillableSeconds + 59) / 60
				}
			case ReservationReserved, ReservationUncertain:
				sum.CallMinutesReserved += entry.ReservedUnits
			}
		case KindSMS:
			switch entry.ReservationState {
			case ReservationSettled:
				sum.SMSPartsUsed += entry.BillableParts
			case ReservationReserved, ReservationUncertain:
				sum.SMSPartsReserved += entry.ReservedUnits
			}
		}
	}
	return sum, nil
}

func nextSequenceTx(tx *bolt.Tx) uint64 {
	meta := tx.Bucket(bucketMeta)
	var seq uint64
	if raw := meta.Get(metaNextSeqKey); len(raw) == 8 {
		seq = binary.BigEndian.Uint64(raw)
	}
	seq++
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], seq)
	_ = meta.Put(metaNextSeqKey, buf[:])
	return seq
}

func putEntryTx(tx *bolt.Tx, entry Entry) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	opKey := []byte(entry.OperationID)
	if err := tx.Bucket(bucketEntries).Put(opKey, raw); err != nil {
		return err
	}
	var seqKey [8]byte
	binary.BigEndian.PutUint64(seqKey[:], entry.Sequence)
	if err := tx.Bucket(bucketSeq).Put(seqKey[:], opKey); err != nil {
		return err
	}
	pKey := make([]byte, 0, len(entry.PrincipalID)+1+8)
	pKey = append(pKey, entry.PrincipalID...)
	pKey = append(pKey, 0)
	pKey = append(pKey, seqKey[:]...)
	if err := tx.Bucket(bucketIdxPrincipal).Put(pKey, opKey); err != nil {
		return err
	}
	lKey := make([]byte, 0, len(entry.LineID)+1+8)
	lKey = append(lKey, entry.LineID...)
	lKey = append(lKey, 0)
	lKey = append(lKey, seqKey[:]...)
	if err := tx.Bucket(bucketIdxLine).Put(lKey, opKey); err != nil {
		return err
	}
	if entry.Kind == KindCall && strings.TrimSpace(entry.LineID) != "" && strings.TrimSpace(entry.CarrierCallOrMsgID) != "" {
		if err := tx.Bucket(bucketIdxCarrierCall).Put(carrierCallIndexKey(entry.LineID, entry.CarrierCallOrMsgID), opKey); err != nil {
			return err
		}
	}
	return nil
}

func carrierCallIndexKey(lineID, carrierCallID string) []byte {
	key := make([]byte, 0, len(lineID)+1+len(carrierCallID))
	key = append(key, lineID...)
	key = append(key, 0)
	key = append(key, carrierCallID...)
	return key
}

func updateEntryBodyTx(tx *bolt.Tx, entry Entry) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	opKey := []byte(entry.OperationID)
	if err := tx.Bucket(bucketEntries).Put(opKey, raw); err != nil {
		return err
	}
	if entry.Kind == KindCall && strings.TrimSpace(entry.LineID) != "" && strings.TrimSpace(entry.CarrierCallOrMsgID) != "" {
		if err := tx.Bucket(bucketIdxCarrierCall).Put(carrierCallIndexKey(entry.LineID, entry.CarrierCallOrMsgID), opKey); err != nil {
			return err
		}
	}
	return nil
}

func getEntryTx(tx *bolt.Tx, operationID string) (Entry, error) {
	raw := tx.Bucket(bucketEntries).Get([]byte(operationID))
	if raw == nil {
		return Entry{}, ErrEntryNotFound
	}
	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return Entry{}, err
	}
	return entry, nil
}

func seekReverseIndex(cursor *bolt.Cursor, prefix []byte, beforeSeq uint64) ([]byte, []byte) {
	if beforeSeq > 0 {
		target := make([]byte, 0, len(prefix)+8)
		target = append(target, prefix...)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], beforeSeq)
		target = append(target, b[:]...)
		k, v := cursor.Seek(target)
		if k == nil {
			k, v = cursor.Last()
		} else {
			k, v = cursor.Prev()
		}
		if k != nil && bytes.HasPrefix(k, prefix) {
			return k, v
		}
		return nil, nil
	}
	// Seek past the last key matching prefix.
	upper := make([]byte, 0, len(prefix)+8)
	upper = append(upper, prefix...)
	upper = append(upper, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff)
	k, v := cursor.Seek(upper)
	if k == nil {
		k, v = cursor.Last()
	} else if !bytes.HasPrefix(k, prefix) {
		k, v = cursor.Prev()
	}
	if k != nil && bytes.HasPrefix(k, prefix) {
		return k, v
	}
	return nil, nil
}
