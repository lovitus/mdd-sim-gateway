package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
)

const localESIMDeleteStoreSchemaVersion = 1

var (
	errLocalESIMDeleteStoreCorrupt = errors.New("local eSIM deletion store is unreadable; quarantined fail-closed")
	errLocalESIMDeletionConflict   = errors.New("local eSIM deletion identity conflict")
	errLocalESIMDeletionUnresolved = errors.New("another eSIM deletion on this EID is unresolved and must be reconciled first")
	errLocalESIMReplayConflict     = errors.New("local eSIM replay operation identity conflict")
	errLocalESIMReplayUncertain    = errors.New("an unresolved replay attempt exists for this notification; explicit force retry is required")
	errLocalESIMArchiveNotFound    = errors.New("archived signed eSIM notification not found")
)

// localESIMReplayIntentRecord durably tracks a service-owned replay dispatch
// before sending to SM-DP+ so crashes after acknowledgement never re-send
// silently under the same operation ID (H9).
type localESIMReplayIntentRecord struct {
	OperationID    string    `json:"operation_id"`
	EID            string    `json:"eid"`
	SequenceNumber int64     `json:"sequence_number"`
	PayloadSHA256  string    `json:"payload_sha256"`
	Address        string    `json:"address,omitempty"`
	State          string    `json:"state"` // "dispatched_uncertain" | "acknowledged" | "failed" | "unknown"
	Detail         string    `json:"detail,omitempty"`
	Acknowledged   bool      `json:"acknowledged,omitempty"`
	Attempt        int       `json:"attempt,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// localESIMReplayReceipt is an immutable audit entry referencing both the exact
// notification sequence number and the SHA-256 of the signed notification payload.
type localESIMReplayReceipt struct {
	OperationID    string    `json:"operation_id"`
	AttemptID      string    `json:"attempt_id,omitempty"`
	SequenceNumber int64     `json:"sequence_number"`
	PayloadSHA256  string    `json:"payload_sha256"`
	ReplayedAt     time.Time `json:"replayed_at"`
	Outcome        string    `json:"outcome"` // "acknowledged" | "failed" | "unknown"
	Detail         string    `json:"detail,omitempty"`
}

// localESIMNotificationArchive stores the immutable signed ASN.1 notification
// payload and SHA-256 digest captured from the eUICC card.
type localESIMNotificationArchive struct {
	EID                 string                           `json:"eid"`
	Entry               agentlink.EUICCNotificationEntry `json:"entry"`
	PayloadB64          string                           `json:"payload_b64"`
	SHA256              string                           `json:"sha256"`
	ProfileNickname     string                           `json:"profile_nickname,omitempty"`
	ServiceProviderName string                           `json:"service_provider_name,omitempty"`
	RetainPermanently   bool                             `json:"retain_permanently"`
	RetainedOnCard      bool                             `json:"retained_on_card"`
	CreatedAt           time.Time                        `json:"created_at"`
	ReplayReceipts      []localESIMReplayReceipt         `json:"replay_receipts,omitempty"`
}

type localESIMDeletionRecord struct {
	OperationID         string    `json:"operation_id"`
	ReaderName          string    `json:"reader_name"`
	SessionGeneration   string    `json:"session_generation"`
	OwnershipGeneration uint64    `json:"ownership_generation"`
	EID                 string    `json:"eid"`
	ICCID               string    `json:"iccid"`
	ProfileName         string    `json:"profile_name,omitempty"`
	ProfileNickname     string    `json:"profile_nickname,omitempty"`
	ServiceProviderName string    `json:"service_provider_name,omitempty"`
	BeforeSequences     []int64   `json:"before_sequences,omitempty"`
	BeforeProfileICCIDs []string  `json:"before_profile_iccids,omitempty"`
	Notifications       []int64   `json:"notifications,omitempty"`
	State               string    `json:"state"` // "pending" | "deleted" | "deleted_observed" | "not_deleted_observed" | "unknown"
	Code                string    `json:"code,omitempty"`
	Delivery            string    `json:"delivery,omitempty"` // "deletion_unconfirmed" | "pending_notification" | "pending_delivery" | "receiver_acknowledged"
	CreatedAt           time.Time `json:"created_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

type localESIMDeleteStoreFile struct {
	Version       int                                     `json:"version"`
	Deletions     map[string]localESIMDeletionRecord      `json:"deletions"`                // eid:operation_id
	Archives      map[string]localESIMNotificationArchive `json:"archives"`                 // eid:seq
	ReplayIntents map[string]localESIMReplayIntentRecord  `json:"replay_intents,omitempty"` // eid:operation_id
}

type localESIMDeleteStore struct {
	path string

	mu            sync.Mutex
	unreadableErr error
	data          localESIMDeleteStoreFile
	lastCanonical string
}

func openLocalESIMDeleteStore(path string) *localESIMDeleteStore {
	s := &localESIMDeleteStore{
		path: strings.TrimSpace(path),
		data: localESIMDeleteStoreFile{
			Version:       localESIMDeleteStoreSchemaVersion,
			Deletions:     map[string]localESIMDeletionRecord{},
			Archives:      map[string]localESIMNotificationArchive{},
			ReplayIntents: map[string]localESIMReplayIntentRecord{},
		},
	}
	s.loadLocked()
	return s
}

func (s *localESIMDeleteStore) loadLocked() {
	if s.path == "" {
		raw, _ := json.Marshal(s.data)
		s.lastCanonical = string(raw)
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			b, _ := json.Marshal(s.data)
			s.lastCanonical = string(b)
			return
		}
		s.unreadableErr = fmt.Errorf("%w: %v", errLocalESIMDeleteStoreCorrupt, err)
		return
	}
	var parsed localESIMDeleteStoreFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil || dec.Decode(&struct{}{}) != io.EOF ||
		parsed.Version != localESIMDeleteStoreSchemaVersion || parsed.Deletions == nil || parsed.Archives == nil {
		s.unreadableErr = errLocalESIMDeleteStoreCorrupt
		return
	}
	if parsed.ReplayIntents == nil {
		parsed.ReplayIntents = map[string]localESIMReplayIntentRecord{}
	}
	s.data = parsed
	canon, _ := json.Marshal(s.data)
	s.lastCanonical = string(canon)
}

func (s *localESIMDeleteStore) cloneDataLocked() localESIMDeleteStoreFile {
	out := localESIMDeleteStoreFile{
		Version:       localESIMDeleteStoreSchemaVersion,
		Deletions:     make(map[string]localESIMDeletionRecord, len(s.data.Deletions)),
		Archives:      make(map[string]localESIMNotificationArchive, len(s.data.Archives)),
		ReplayIntents: make(map[string]localESIMReplayIntentRecord, len(s.data.ReplayIntents)),
	}
	for k, v := range s.data.Deletions {
		v.BeforeSequences = append([]int64(nil), v.BeforeSequences...)
		v.BeforeProfileICCIDs = append([]string(nil), v.BeforeProfileICCIDs...)
		v.Notifications = append([]int64(nil), v.Notifications...)
		out.Deletions[k] = v
	}
	for k, v := range s.data.Archives {
		v.ReplayReceipts = append([]localESIMReplayReceipt(nil), v.ReplayReceipts...)
		out.Archives[k] = v
	}
	for k, v := range s.data.ReplayIntents {
		out.ReplayIntents[k] = v
	}
	return out
}

func (s *localESIMDeleteStore) commitCandidateLocked(candidate localESIMDeleteStoreFile) error {
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	candidate.Version = localESIMDeleteStoreSchemaVersion
	raw, err := json.Marshal(candidate)
	if err != nil {
		return err
	}
	if string(raw) == s.lastCanonical {
		s.data = candidate
		return nil
	}
	if s.path != "" {
		if err := writeProtectedJSONAtomic(s.path, raw); err != nil {
			return err
		}
	}
	s.data = candidate
	s.lastCanonical = string(raw)
	return nil
}

func deletionStoreKey(eid, opID string) string {
	return strings.TrimSpace(eid) + ":" + strings.TrimSpace(opID)
}

func archiveStoreKey(eid string, seq int64) string {
	return fmt.Sprintf("%s:%d", strings.TrimSpace(eid), seq)
}

func (s *localESIMDeleteStore) GetDeletion(eid, opID string) (localESIMDeletionRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMDeletionRecord{}, false, s.unreadableErr
	}
	rec, ok := s.data.Deletions[deletionStoreKey(eid, opID)]
	if ok {
		rec.BeforeSequences = append([]int64(nil), rec.BeforeSequences...)
		rec.BeforeProfileICCIDs = append([]string(nil), rec.BeforeProfileICCIDs...)
		rec.Notifications = append([]int64(nil), rec.Notifications...)
	}
	return rec, ok, nil
}

func (s *localESIMDeleteStore) BeginDeletion(rec localESIMDeletionRecord) (localESIMDeletionRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMDeletionRecord{}, false, s.unreadableErr
	}
	key := deletionStoreKey(rec.EID, rec.OperationID)
	if existing, ok := s.data.Deletions[key]; ok {
		if existing.ICCID != rec.ICCID {
			return localESIMDeletionRecord{}, false, errLocalESIMDeletionConflict
		}
		return existing, false, nil
	}
	// H8: Block any new deletion on the same EID while an earlier deletion is
	// unresolved so ICCID-less post-delete notifications can never collide.
	targetEID := strings.TrimSpace(rec.EID)
	for _, other := range s.data.Deletions {
		if strings.TrimSpace(other.EID) == targetEID && isLocalESIMDeletionUnresolved(other) {
			return localESIMDeletionRecord{}, false, errLocalESIMDeletionUnresolved
		}
	}
	now := time.Now().UTC()
	rec.State = "pending"
	rec.Delivery = "deletion_unconfirmed"
	rec.CreatedAt = now
	rec.UpdatedAt = now
	cand := s.cloneDataLocked()
	cand.Deletions[key] = rec
	if err := s.commitCandidateLocked(cand); err != nil {
		return localESIMDeletionRecord{}, false, err
	}
	return rec, true, nil
}

func (s *localESIMDeleteStore) UpdateDeletion(eid, opID, state, code string, notifications []int64) (localESIMDeletionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMDeletionRecord{}, s.unreadableErr
	}
	key := deletionStoreKey(eid, opID)
	cand := s.cloneDataLocked()
	rec, ok := cand.Deletions[key]
	if !ok {
		return localESIMDeletionRecord{}, errors.New("local eSIM deletion record not found")
	}
	if state != "" {
		rec.State = state
	}
	if code != "" {
		rec.Code = code
	}
	if len(notifications) > 0 {
		rec.Notifications = append([]int64(nil), notifications...)
	}
	rec.Delivery = computeDeletionDeliveryLocked(cand, rec)
	rec.UpdatedAt = time.Now().UTC()
	cand.Deletions[key] = rec
	if err := s.commitCandidateLocked(cand); err != nil {
		return localESIMDeletionRecord{}, err
	}
	return rec, nil
}

func computeDeletionDeliveryLocked(data localESIMDeleteStoreFile, rec localESIMDeletionRecord) string {
	if rec.State != "deleted" && rec.State != "deleted_observed" {
		return "deletion_unconfirmed"
	}
	if len(rec.Notifications) == 0 {
		return "pending_notification"
	}
	for _, seq := range rec.Notifications {
		arch, ok := data.Archives[archiveStoreKey(rec.EID, seq)]
		if !ok || arch.SHA256 == "" || arch.PayloadB64 == "" {
			return "pending_notification"
		}
		acked := false
		for _, r := range arch.ReplayReceipts {
			if r.Outcome == "acknowledged" {
				acked = true
				break
			}
		}
		if !acked {
			return "pending_delivery"
		}
	}
	return "receiver_acknowledged"
}

func (s *localESIMDeleteStore) SaveArchive(eid string, entry agentlink.EUICCNotificationEntry, payload []byte, nickname, spn string) (localESIMNotificationArchive, error) {
	if err := entry.Validate(); err != nil {
		return localESIMNotificationArchive{}, err
	}
	if len(payload) == 0 || len(payload) > 65536 {
		return localESIMNotificationArchive{}, errors.New("invalid signed notification payload")
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	encoded := base64.StdEncoding.EncodeToString(payload)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMNotificationArchive{}, s.unreadableErr
	}
	key := archiveStoreKey(eid, entry.SequenceNumber)
	cand := s.cloneDataLocked()
	if prior, ok := cand.Archives[key]; ok {
		if prior.SHA256 != digest || prior.Entry != entry {
			return localESIMNotificationArchive{}, errors.New("conflicting archived notification payload for sequence number")
		}
		return prior, nil
	}
	arch := localESIMNotificationArchive{
		EID:                 eid,
		Entry:               entry,
		PayloadB64:          encoded,
		SHA256:              digest,
		ProfileNickname:     nickname,
		ServiceProviderName: spn,
		RetainPermanently:   true,
		RetainedOnCard:      true,
		CreatedAt:           time.Now().UTC(),
	}
	cand.Archives[key] = arch
	if err := s.commitCandidateLocked(cand); err != nil {
		return localESIMNotificationArchive{}, err
	}
	return arch, nil
}

func (s *localESIMDeleteStore) GetArchive(eid string, seq int64) (localESIMNotificationArchive, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMNotificationArchive{}, false, s.unreadableErr
	}
	arch, ok := s.data.Archives[archiveStoreKey(eid, seq)]
	if !ok {
		return localESIMNotificationArchive{}, false, nil
	}
	arch.ReplayReceipts = append([]localESIMReplayReceipt(nil), arch.ReplayReceipts...)
	return arch, true, nil
}

func upsertReplayReceiptSlice(receipts []localESIMReplayReceipt, receipt localESIMReplayReceipt) []localESIMReplayReceipt {
	opID := strings.TrimSpace(receipt.OperationID)
	if opID != "" {
		for i := range receipts {
			if strings.TrimSpace(receipts[i].OperationID) == opID {
				receipts[i] = receipt
				return receipts
			}
		}
	}
	return append(receipts, receipt)
}

func (s *localESIMDeleteStore) BeginReplay(eid string, seq int64, opID, expectedSHA, address string, forceRetryUncertain bool) (localESIMReplayIntentRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMReplayIntentRecord{}, false, s.unreadableErr
	}
	eid = strings.TrimSpace(eid)
	opID = strings.TrimSpace(opID)
	expectedSHA = strings.TrimSpace(expectedSHA)
	addr := strings.TrimSpace(address)
	arch, ok := s.data.Archives[archiveStoreKey(eid, seq)]
	if !ok {
		return localESIMReplayIntentRecord{}, false, errLocalESIMArchiveNotFound
	}
	if expectedSHA != "" && !strings.EqualFold(expectedSHA, arch.SHA256) {
		return localESIMReplayIntentRecord{}, false, errLocalESIMReplayConflict
	}
	now := time.Now().UTC()
	key := deletionStoreKey(eid, opID)
	if existing, exists := s.data.ReplayIntents[key]; exists {
		if existing.SequenceNumber != seq || !strings.EqualFold(existing.PayloadSHA256, arch.SHA256) {
			return localESIMReplayIntentRecord{}, false, errLocalESIMReplayConflict
		}
		if (existing.State == "dispatched_uncertain" || existing.State == "unknown") && forceRetryUncertain {
			if existing.Attempt < 1 {
				existing.Attempt = 1
			}
			existing.Attempt++
			existing.State = "dispatched_uncertain"
			existing.UpdatedAt = now
			cand := s.cloneDataLocked()
			cand.ReplayIntents[key] = existing
			if err := s.commitCandidateLocked(cand); err != nil {
				return localESIMReplayIntentRecord{}, false, err
			}
			return existing, true, nil
		}
		return existing, false, nil
	}
	// H9: Block ordinary replay under a fresh OperationID whenever ANY unresolved
	// replay attempt already exists for the same (EID, seq, receiver, payload hash).
	// When explicitly force-retrying under a new OperationID, supersede matching
	// unresolved intents and advance the attempt counter so no stale intent stays stuck.
	cand := s.cloneDataLocked()
	nextAttempt := 1
	for otherKey, other := range cand.ReplayIntents {
		if other.EID != eid || other.SequenceNumber != seq || !strings.EqualFold(other.PayloadSHA256, arch.SHA256) {
			continue
		}
		if addr != "" && other.Address != "" && !strings.EqualFold(other.Address, addr) {
			continue
		}
		if other.State == "dispatched_uncertain" || other.State == "unknown" {
			if !forceRetryUncertain {
				return other, false, errLocalESIMReplayUncertain
			}
			priorAttempt := other.Attempt
			if priorAttempt < 1 {
				priorAttempt = 1
			}
			if priorAttempt+1 > nextAttempt {
				nextAttempt = priorAttempt + 1
			}
			other.State = "superseded_by_retry"
			other.UpdatedAt = now
			cand.ReplayIntents[otherKey] = other
		}
	}
	rec := localESIMReplayIntentRecord{
		OperationID:    opID,
		EID:            eid,
		SequenceNumber: seq,
		PayloadSHA256:  arch.SHA256,
		Address:        addr,
		State:          "dispatched_uncertain",
		Attempt:        nextAttempt,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	cand.ReplayIntents[key] = rec
	if err := s.commitCandidateLocked(cand); err != nil {
		return localESIMReplayIntentRecord{}, false, err
	}
	return rec, true, nil
}

func (s *localESIMDeleteStore) CompleteReplay(eid string, seq int64, opID, outcome, detail string, acked bool) (localESIMNotificationArchive, error) {
	return s.CompleteReplayAttempt(eid, seq, opID, 0, outcome, detail, acked)
}

func (s *localESIMDeleteStore) CompleteReplayAttempt(eid string, seq int64, opID string, reservedAttempt int, outcome, detail string, acked bool) (localESIMNotificationArchive, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMNotificationArchive{}, s.unreadableErr
	}
	eid = strings.TrimSpace(eid)
	opID = strings.TrimSpace(opID)
	key := archiveStoreKey(eid, seq)
	cand := s.cloneDataLocked()
	arch, ok := cand.Archives[key]
	if !ok {
		return localESIMNotificationArchive{}, errLocalESIMArchiveNotFound
	}
	now := time.Now().UTC()
	intentKey := deletionStoreKey(eid, opID)
	intent := cand.ReplayIntents[intentKey]
	if reservedAttempt > 0 {
		intent.Attempt = reservedAttempt
	}
	if intent.Attempt < 1 {
		intent.Attempt = 1
	}
	attemptID := opID
	if intent.Attempt > 1 {
		attemptID = fmt.Sprintf("%s#%d", opID, intent.Attempt)
	}
	// H9: Preserve already-recorded immutable attempt receipts and timestamps on duplicate completion.
	for _, existing := range arch.ReplayReceipts {
		existingID := strings.TrimSpace(existing.AttemptID)
		if existingID == "" {
			existingID = strings.TrimSpace(existing.OperationID)
		}
		if existingID == attemptID {
			return arch, nil
		}
	}

	intent.OperationID = opID
	intent.EID = eid
	intent.SequenceNumber = seq
	intent.PayloadSHA256 = arch.SHA256
	if intent.Address == "" {
		intent.Address = arch.Entry.Address
	}
	if intent.CreatedAt.IsZero() {
		intent.CreatedAt = now
	}
	intent.State = outcome
	intent.Detail = detail
	intent.Acknowledged = acked
	intent.UpdatedAt = now
	cand.ReplayIntents[intentKey] = intent

	receipt := localESIMReplayReceipt{
		OperationID:    opID,
		AttemptID:      attemptID,
		SequenceNumber: seq,
		PayloadSHA256:  arch.SHA256,
		ReplayedAt:     now,
		Outcome:        outcome,
		Detail:         detail,
	}
	arch.ReplayReceipts = append(arch.ReplayReceipts, receipt)
	cand.Archives[key] = arch
	for dk, rec := range cand.Deletions {
		if rec.EID == eid {
			rec.Delivery = computeDeletionDeliveryLocked(cand, rec)
			cand.Deletions[dk] = rec
		}
	}
	if err := s.commitCandidateLocked(cand); err != nil {
		return localESIMNotificationArchive{}, err
	}
	return arch, nil
}

func (s *localESIMDeleteStore) ListReplayIntentsByEID(eid string) ([]localESIMReplayIntentRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return nil, s.unreadableErr
	}
	eid = strings.TrimSpace(eid)
	var out []localESIMReplayIntentRecord
	for _, r := range s.data.ReplayIntents {
		if eid == "" || r.EID == eid {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out, nil
}

func (s *localESIMDeleteStore) AppendReplayReceipt(eid string, seq int64, receipt localESIMReplayReceipt) (localESIMNotificationArchive, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localESIMNotificationArchive{}, s.unreadableErr
	}
	key := archiveStoreKey(eid, seq)
	cand := s.cloneDataLocked()
	arch, ok := cand.Archives[key]
	if !ok {
		return localESIMNotificationArchive{}, errLocalESIMArchiveNotFound
	}
	receipt.SequenceNumber = seq
	receipt.PayloadSHA256 = arch.SHA256
	if receipt.ReplayedAt.IsZero() {
		receipt.ReplayedAt = time.Now().UTC()
	}
	arch.ReplayReceipts = upsertReplayReceiptSlice(arch.ReplayReceipts, receipt)
	cand.Archives[key] = arch
	for dk, rec := range cand.Deletions {
		if rec.EID == eid {
			rec.Delivery = computeDeletionDeliveryLocked(cand, rec)
			cand.Deletions[dk] = rec
		}
	}
	if err := s.commitCandidateLocked(cand); err != nil {
		return localESIMNotificationArchive{}, err
	}
	return arch, nil
}

func (s *localESIMDeleteStore) ListByEID(eid string) ([]localESIMDeletionRecord, []localESIMNotificationArchive, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return nil, nil, s.unreadableErr
	}
	var deletions []localESIMDeletionRecord
	for _, d := range s.data.Deletions {
		if eid == "" || d.EID == eid {
			d.BeforeSequences = append([]int64(nil), d.BeforeSequences...)
			d.BeforeProfileICCIDs = append([]string(nil), d.BeforeProfileICCIDs...)
			d.Notifications = append([]int64(nil), d.Notifications...)
			d.Delivery = computeDeletionDeliveryLocked(s.data, d)
			deletions = append(deletions, d)
		}
	}
	sort.Slice(deletions, func(i, j int) bool { return deletions[i].CreatedAt.After(deletions[j].CreatedAt) })
	var archives []localESIMNotificationArchive
	for _, a := range s.data.Archives {
		if eid == "" || a.EID == eid {
			a.ReplayReceipts = append([]localESIMReplayReceipt(nil), a.ReplayReceipts...)
			archives = append(archives, a)
		}
	}
	sort.Slice(archives, func(i, j int) bool { return archives[i].Entry.SequenceNumber > archives[j].Entry.SequenceNumber })
	return deletions, archives, nil
}

func isLocalESIMDeletionUnresolved(d localESIMDeletionRecord) bool {
	if d.State == "pending" || d.State == "unknown" {
		return true
	}
	if (d.State == "deleted" || d.State == "deleted_observed") && len(d.Notifications) == 0 {
		return true
	}
	return false
}

func (s *localESIMDeleteStore) HasUnresolved() (bool, error) {
	return s.HasUnresolvedForReaderOrEIDs("", nil)
}

func (s *localESIMDeleteStore) HasUnresolvedForReaderOrEIDs(readerName string, eids []string) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return true, s.unreadableErr
	}
	eidSet := map[string]bool{}
	for _, e := range eids {
		if trimmed := strings.TrimSpace(e); trimmed != "" {
			eidSet[trimmed] = true
		}
	}
	readerName = strings.TrimSpace(readerName)
	for _, d := range s.data.Deletions {
		if !isLocalESIMDeletionUnresolved(d) {
			continue
		}
		if readerName == "" && len(eidSet) == 0 {
			return true, nil
		}
		if readerName != "" && d.ReaderName == readerName {
			return true, nil
		}
		if eidSet[d.EID] {
			return true, nil
		}
	}
	return false, nil
}
