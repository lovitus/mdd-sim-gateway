//go:build gui && windows

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// localESIMArchivedNotification retains deletion (and other) eSIM notifications
// including the immutable signed ASN.1 payload and SHA-256 digest in DPAPI-encrypted
// user storage. Deletion notifications carry RetainPermanently=true and are NEVER
// removed automatically after replay.
type localESIMArchivedNotification struct {
	EID               string                   `json:"eid"`
	SeqNumber         int64                    `json:"seq_number"`
	Operation         string                   `json:"operation"`
	Address           string                   `json:"address"`
	ICCID             string                   `json:"iccid,omitempty"`
	PayloadB64        string                   `json:"payload_b64,omitempty"`
	PayloadSHA256     string                   `json:"payload_sha256,omitempty"`
	ProfileNickname   string                   `json:"profile_nickname,omitempty"`
	ProviderName      string                   `json:"provider_name,omitempty"`
	RetainPermanently bool                     `json:"retain_permanently"`
	RetainedOnCard    bool                     `json:"retained_on_card"`
	CapturedAt        time.Time                `json:"captured_at"`
	LastSeenAt        time.Time                `json:"last_seen_at"`
	ReplayReceipts    []localESIMReplayReceipt `json:"replay_receipts,omitempty"`
}

type localESIMReplayIntent struct {
	OperationID    string    `json:"operation_id"`
	EID            string    `json:"eid"`
	SequenceNumber int64     `json:"sequence_number"`
	PayloadSHA256  string    `json:"payload_sha256"`
	Receiver       string    `json:"receiver"`
	State          string    `json:"state"` // "dispatched_uncertain" | "acknowledged" | "failed" | "unknown"
	Detail         string    `json:"detail,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

type localESIMDownloadReceipt struct {
	OperationID         string    `json:"operation_id"`
	ReaderName          string    `json:"reader_name"`
	OwnershipGeneration uint64    `json:"ownership_generation,omitempty"`
	EID                 string    `json:"eid"`
	SMDPAddress         string    `json:"smdp_address,omitempty"`
	State               string    `json:"state"` // "queued" | "running" | "completed" | "failed" | "canceled" | "uncertain"
	Stage               string    `json:"stage,omitempty"`
	Code                string    `json:"code,omitempty"`
	ICCID               string    `json:"iccid,omitempty"`
	ProfileName         string    `json:"profile_name,omitempty"`
	ServiceProviderName string    `json:"service_provider_name,omitempty"`
	StartedAt           time.Time `json:"started_at"`
	UpdatedAt           time.Time `json:"updated_at"`
}

type localESIMStoreState struct {
	SchemaVersion    int                                       `json:"schema_version"`
	Notifications    map[string]*localESIMArchivedNotification `json:"notifications,omitempty"`
	ReplayIntents    map[string]*localESIMReplayIntent         `json:"replay_intents,omitempty"`
	DownloadReceipts map[string]*localESIMDownloadReceipt      `json:"download_receipts,omitempty"`
}

// dpapiESIMStore persists local eSIM deletion notifications, signed notification
// payloads + SHA-256 digests, and immutable manual-replay receipts encrypted under
// the interactive Windows user's SID via DPAPI (%APPDATA%\MDD\local-esim-store.dpapi).
// Fails closed on missing config directory or unreadable existing DPAPI files.
type dpapiESIMStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)

	mu            sync.Mutex
	loaded        bool
	unreadableErr error
	state         localESIMStoreState
	lastCanonical string
}

func defaultDPAPIESIMStore() *dpapiESIMStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &dpapiESIMStore{
			loaded:        true,
			unreadableErr: fmt.Errorf("local eSIM store config directory unavailable: %v", err),
		}
	}
	return newDPAPIESIMStore(
		filepath.Join(baseDir, "MDD", "local-esim-store.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func newDPAPIESIMStore(path string, protect, unprotect func([]byte) ([]byte, error)) *dpapiESIMStore {
	return &dpapiESIMStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		state: localESIMStoreState{
			SchemaVersion:    1,
			Notifications:    make(map[string]*localESIMArchivedNotification),
			ReplayIntents:    make(map[string]*localESIMReplayIntent),
			DownloadReceipts: make(map[string]*localESIMDownloadReceipt),
		},
	}
}

func (s *dpapiESIMStore) HealthError() error {
	if s == nil {
		return errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ensureLoadedLocked()
}

func localESIMNotifKey(eid string, seq int64) string {
	return strings.ToUpper(strings.TrimSpace(eid)) + ":" + strconv.FormatInt(seq, 10)
}

func (s *dpapiESIMStore) ensureLoadedLocked() error {
	if s.loaded {
		return s.unreadableErr
	}
	if s.path == "" {
		s.unreadableErr = errors.New("local eSIM store path unavailable")
		s.loaded = true
		return s.unreadableErr
	}
	rawFile, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.state = localESIMStoreState{
				SchemaVersion:    1,
				Notifications:    make(map[string]*localESIMArchivedNotification),
				ReplayIntents:    make(map[string]*localESIMReplayIntent),
				DownloadReceipts: make(map[string]*localESIMDownloadReceipt),
			}
			raw, _ := json.Marshal(s.state)
			s.lastCanonical = string(raw)
			s.loaded = true
			return nil
		}
		s.unreadableErr = fmt.Errorf("read local eSIM store failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
	if err != nil {
		s.unreadableErr = fmt.Errorf("decode local eSIM store DPAPI envelope failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	if s.unprotect == nil {
		s.unreadableErr = errors.New("DPAPI unprotect callback unavailable")
		s.loaded = true
		return s.unreadableErr
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		s.unreadableErr = fmt.Errorf("decrypt local eSIM store DPAPI failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	defer clear(plain)

	var loaded localESIMStoreState
	if err := json.Unmarshal(plain, &loaded); err != nil {
		s.unreadableErr = fmt.Errorf("parse local eSIM store JSON failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	if loaded.SchemaVersion == 0 {
		loaded.SchemaVersion = 1
	}
	if loaded.Notifications == nil {
		loaded.Notifications = make(map[string]*localESIMArchivedNotification)
	}
	if loaded.ReplayIntents == nil {
		loaded.ReplayIntents = make(map[string]*localESIMReplayIntent)
	}
	if loaded.DownloadReceipts == nil {
		loaded.DownloadReceipts = make(map[string]*localESIMDownloadReceipt)
	}
	canonical, _ := json.Marshal(loaded)
	s.state = loaded
	s.lastCanonical = string(canonical)
	s.loaded = true
	return nil
}

func (s *dpapiESIMStore) commitLocked() error {
	if s.unreadableErr != nil {
		return fmt.Errorf("refusing to overwrite unreadable local eSIM store: %w", s.unreadableErr)
	}
	raw, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	canonical := string(raw)
	if s.loaded && canonical == s.lastCanonical {
		clear(raw)
		return nil
	}
	if s.protect == nil {
		clear(raw)
		return errors.New("DPAPI protect callback unavailable")
	}
	cipher, err := s.protect(raw)
	clear(raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(base64.StdEncoding.EncodeToString(cipher)), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	s.lastCanonical = canonical
	s.loaded = true
	return nil
}

func replayReceiptDedupKey(r localESIMReplayReceipt) string {
	id := strings.TrimSpace(r.AttemptID)
	if id == "" {
		id = strings.TrimSpace(r.OperationID)
	}
	return id + "|" + strconv.FormatInt(r.SequenceNumber, 10)
}

func mergeReplayReceipts(existing, incoming []localESIMReplayReceipt) []localESIMReplayReceipt {
	out := append([]localESIMReplayReceipt(nil), existing...)
	seen := make(map[string]struct{}, len(out))
	for _, r := range out {
		seen[replayReceiptDedupKey(r)] = struct{}{}
	}
	for _, r := range incoming {
		k := replayReceiptDedupKey(r)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, r)
	}
	return out
}

func (s *dpapiESIMStore) UpsertNotification(entry localESIMArchivedNotification) error {
	if s == nil {
		return errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	entry.EID = strings.ToUpper(strings.TrimSpace(entry.EID))
	key := localESIMNotifKey(entry.EID, entry.SeqNumber)
	now := time.Now().UTC()
	if entry.CapturedAt.IsZero() {
		entry.CapturedAt = now
	}
	entry.LastSeenAt = now
	if strings.EqualFold(strings.TrimSpace(entry.Operation), "delete") {
		entry.RetainPermanently = true
		entry.RetainedOnCard = true
	}
	if existing, ok := s.state.Notifications[key]; ok && existing != nil {
		// Preserve original capture timestamp, immutable signed payload + SHA-256,
		// permanent retention, and all immutable replay receipts.
		if !existing.CapturedAt.IsZero() {
			entry.CapturedAt = existing.CapturedAt
		}
		if existing.RetainPermanently {
			entry.RetainPermanently = true
		}
		if existing.RetainedOnCard {
			entry.RetainedOnCard = true
		}
		if existing.PayloadB64 != "" {
			entry.PayloadB64 = existing.PayloadB64
		}
		if existing.PayloadSHA256 != "" {
			entry.PayloadSHA256 = existing.PayloadSHA256
		}
		if entry.ProfileNickname == "" {
			entry.ProfileNickname = existing.ProfileNickname
		}
		if entry.ProviderName == "" {
			entry.ProviderName = existing.ProviderName
		}
		if entry.ICCID == "" {
			entry.ICCID = existing.ICCID
		}
		entry.ReplayReceipts = mergeReplayReceipts(existing.ReplayReceipts, entry.ReplayReceipts)
	}
	cp := entry
	s.state.Notifications[key] = &cp
	return s.commitLocked()
}

func (s *dpapiESIMStore) AppendReplayReceipt(eid string, seq int64, receipt localESIMReplayReceipt) error {
	if s == nil {
		return errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	key := localESIMNotifKey(eid, seq)
	existing, ok := s.state.Notifications[key]
	if !ok || existing == nil {
		existing = &localESIMArchivedNotification{
			EID:        strings.ToUpper(strings.TrimSpace(eid)),
			SeqNumber:  seq,
			CapturedAt: time.Now().UTC(),
		}
		s.state.Notifications[key] = existing
	}
	if receipt.ReplayedAt.IsZero() {
		receipt.ReplayedAt = time.Now().UTC()
	}
	receipt.SequenceNumber = seq
	if strings.TrimSpace(receipt.PayloadSHA256) == "" {
		receipt.PayloadSHA256 = existing.PayloadSHA256
	}
	dedupKey := replayReceiptDedupKey(receipt)
	for _, prev := range existing.ReplayReceipts {
		if replayReceiptDedupKey(prev) == dedupKey {
			return s.commitLocked()
		}
	}
	existing.ReplayReceipts = append(existing.ReplayReceipts, receipt)
	existing.LastSeenAt = receipt.ReplayedAt
	return s.commitLocked()
}

func (s *dpapiESIMStore) ListByEID(eid string) ([]localESIMArchivedNotification, error) {
	if s == nil {
		return nil, errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	wantEID := strings.ToUpper(strings.TrimSpace(eid))
	out := make([]localESIMArchivedNotification, 0, len(s.state.Notifications))
	for _, n := range s.state.Notifications {
		if n == nil {
			continue
		}
		if wantEID != "" && !strings.EqualFold(n.EID, wantEID) {
			continue
		}
		cp := *n
		cp.ReplayReceipts = append([]localESIMReplayReceipt(nil), n.ReplayReceipts...)
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EID != out[j].EID {
			return out[i].EID < out[j].EID
		}
		return out[i].SeqNumber > out[j].SeqNumber
	})
	return out, nil
}

func (s *dpapiESIMStore) UpsertReplayIntent(intent localESIMReplayIntent) error {
	if s == nil {
		return errors.New("local eSIM store unavailable")
	}
	opID := strings.TrimSpace(intent.OperationID)
	if opID == "" {
		return errors.New("replay intent operation_id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	if s.state.ReplayIntents == nil {
		s.state.ReplayIntents = make(map[string]*localESIMReplayIntent)
	}
	now := time.Now().UTC()
	intent.OperationID = opID
	intent.EID = strings.ToUpper(strings.TrimSpace(intent.EID))
	if existing, ok := s.state.ReplayIntents[opID]; ok && existing != nil && !existing.CreatedAt.IsZero() {
		intent.CreatedAt = existing.CreatedAt
	} else if intent.CreatedAt.IsZero() {
		intent.CreatedAt = now
	}
	intent.UpdatedAt = now
	var prevCopy *localESIMReplayIntent
	if prev, ok := s.state.ReplayIntents[opID]; ok && prev != nil {
		p := *prev
		prevCopy = &p
	}
	cp := intent
	s.state.ReplayIntents[opID] = &cp
	if err := s.commitLocked(); err != nil {
		if prevCopy != nil {
			s.state.ReplayIntents[opID] = prevCopy
		} else {
			delete(s.state.ReplayIntents, opID)
		}
		return err
	}
	return nil
}

func (s *dpapiESIMStore) HasUnresolvedReplayIntent(eid string, seq int64, payloadSHA, receiver string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return true
	}
	wantEID := strings.ToUpper(strings.TrimSpace(eid))
	wantSHA := strings.TrimSpace(payloadSHA)
	wantRecv := strings.TrimSpace(receiver)
	for _, it := range s.state.ReplayIntents {
		if it == nil || it.SequenceNumber != seq {
			continue
		}
		if wantEID != "" && !strings.EqualFold(strings.TrimSpace(it.EID), wantEID) {
			continue
		}
		if wantSHA != "" && strings.TrimSpace(it.PayloadSHA256) != "" && !strings.EqualFold(strings.TrimSpace(it.PayloadSHA256), wantSHA) {
			continue
		}
		if wantRecv != "" && strings.TrimSpace(it.Receiver) != "" && !strings.EqualFold(strings.TrimSpace(it.Receiver), wantRecv) {
			continue
		}
		if it.State == "dispatched_uncertain" || it.State == "unknown" {
			return true
		}
	}
	return false
}

func (s *dpapiESIMStore) ListReplayIntentsByEID(eid string) ([]localESIMReplayIntent, error) {
	if s == nil {
		return nil, errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	wantEID := strings.ToUpper(strings.TrimSpace(eid))
	out := make([]localESIMReplayIntent, 0, len(s.state.ReplayIntents))
	for _, it := range s.state.ReplayIntents {
		if it == nil {
			continue
		}
		if wantEID != "" && !strings.EqualFold(strings.TrimSpace(it.EID), wantEID) {
			continue
		}
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func (s *dpapiESIMStore) UpsertDownloadReceipt(receipt localESIMDownloadReceipt) error {
	if s == nil {
		return errors.New("local eSIM store unavailable")
	}
	opID := strings.TrimSpace(receipt.OperationID)
	if opID == "" {
		return errors.New("download receipt operation_id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	if s.state.DownloadReceipts == nil {
		s.state.DownloadReceipts = make(map[string]*localESIMDownloadReceipt)
	}
	now := time.Now().UTC()
	receipt.OperationID = opID
	receipt.EID = strings.ToUpper(strings.TrimSpace(receipt.EID))
	if existing, ok := s.state.DownloadReceipts[opID]; ok && existing != nil {
		if !existing.StartedAt.IsZero() {
			receipt.StartedAt = existing.StartedAt
		}
		if receipt.SMDPAddress == "" {
			receipt.SMDPAddress = existing.SMDPAddress
		}
		if receipt.ICCID == "" {
			receipt.ICCID = existing.ICCID
		}
		if receipt.ProfileName == "" {
			receipt.ProfileName = existing.ProfileName
		}
		if receipt.ServiceProviderName == "" {
			receipt.ServiceProviderName = existing.ServiceProviderName
		}
		if receipt.OwnershipGeneration == 0 && existing.OwnershipGeneration > 0 {
			receipt.OwnershipGeneration = existing.OwnershipGeneration
		}
	}
	if receipt.StartedAt.IsZero() {
		receipt.StartedAt = now
	}
	receipt.UpdatedAt = now
	var prevCopy *localESIMDownloadReceipt
	if prev, ok := s.state.DownloadReceipts[opID]; ok && prev != nil {
		p := *prev
		prevCopy = &p
	}
	cp := receipt
	s.state.DownloadReceipts[opID] = &cp
	if err := s.commitLocked(); err != nil {
		if prevCopy != nil {
			s.state.DownloadReceipts[opID] = prevCopy
		} else {
			delete(s.state.DownloadReceipts, opID)
		}
		return err
	}
	return nil
}

func isUnresolvedESIMDownloadReceiptState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "completed", "failed", "canceled", "cancelled":
		return false
	default:
		return true
	}
}

func (s *dpapiESIMStore) HasUnresolvedDownloadReceipt(eid string) (string, bool, error) {
	if s == nil {
		return "", true, errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return "", true, err
	}
	wantEID := strings.ToUpper(strings.TrimSpace(eid))
	for _, r := range s.state.DownloadReceipts {
		if r == nil {
			continue
		}
		if wantEID != "" && !strings.EqualFold(strings.TrimSpace(r.EID), wantEID) {
			continue
		}
		if isUnresolvedESIMDownloadReceiptState(r.State) {
			return r.OperationID, true, nil
		}
	}
	return "", false, nil
}

func (s *dpapiESIMStore) ListDownloadReceiptsByEID(eid string) ([]localESIMDownloadReceipt, error) {
	if s == nil {
		return nil, errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	wantEID := strings.ToUpper(strings.TrimSpace(eid))
	out := make([]localESIMDownloadReceipt, 0, len(s.state.DownloadReceipts))
	for _, r := range s.state.DownloadReceipts {
		if r == nil {
			continue
		}
		if wantEID != "" && !strings.EqualFold(r.EID, wantEID) {
			continue
		}
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

// ListAllSummary returns all DPAPI-retained notifications and download receipts
// across all EIDs so offline audit records remain visible even when no reader is
// currently attached or switched to Local mode.
func (s *dpapiESIMStore) ListAllSummary() ([]localESIMArchivedNotification, []localESIMDownloadReceipt, error) {
	if s == nil {
		return nil, nil, errors.New("local eSIM store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, nil, err
	}
	notifs := make([]localESIMArchivedNotification, 0, len(s.state.Notifications))
	for _, n := range s.state.Notifications {
		if n != nil {
			cp := *n
			cp.ReplayReceipts = append([]localESIMReplayReceipt(nil), n.ReplayReceipts...)
			notifs = append(notifs, cp)
		}
	}
	sort.Slice(notifs, func(i, j int) bool {
		if !notifs[i].LastSeenAt.Equal(notifs[j].LastSeenAt) {
			return notifs[i].LastSeenAt.After(notifs[j].LastSeenAt)
		}
		if notifs[i].EID != notifs[j].EID {
			return notifs[i].EID < notifs[j].EID
		}
		return notifs[i].SeqNumber > notifs[j].SeqNumber
	})
	receipts := make([]localESIMDownloadReceipt, 0, len(s.state.DownloadReceipts))
	for _, r := range s.state.DownloadReceipts {
		if r != nil {
			receipts = append(receipts, *r)
		}
	}
	sort.Slice(receipts, func(i, j int) bool {
		return receipts[i].UpdatedAt.After(receipts[j].UpdatedAt)
	})
	return notifs, receipts, nil
}
