package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agenthost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
)

const (
	readerModeShared = "shared"
	readerModeLocal  = "local"

	remoteOwnershipNeverShared       = "never_shared"
	remoteOwnershipSharedActive      = "shared_active"
	remoteOwnershipReleasedConfirmed = "released_confirmed"

	readerModesSchemaVersion = 1
	callLeasesSchemaVersion  = 1
)

var (
	errReaderModeStateCorrupt      = errors.New("reader mode state is unreadable; quarantined fail-closed")
	errReaderQuarantined           = errors.New("reader mode state could not be persisted; quarantined fail-closed")
	errRemoteOwnershipUnconfirmed  = errors.New("Core connectivity is unavailable to confirm release of a previously shared reader")
	errReaderNotLocal              = errors.New("reader is not in local exclusive mode")
	errLocalCallLeaseConflict      = errors.New("local call lease is active or uncertain on this reader")
	errLocalCallLeaseNotFound      = errors.New("local call lease not found")
	errLocalCallLeaseOwnerMismatch = errors.New("local call lease is owned by a different caller or session")
	errLocalCoordinatorUnavailable = errors.New("local reader coordinator is unavailable")
)

type readerModeRecord struct {
	Mode                    string `json:"mode"`
	OwnershipGeneration     uint64 `json:"ownership_generation"`
	RemoteOwnershipState    string `json:"remote_ownership_state"`
	LastSharedAgentID       string `json:"last_shared_agent_id,omitempty"`
	LastSharedCardID        string `json:"last_shared_card_id,omitempty"`
	LastSharedEID           string `json:"last_shared_eid,omitempty"`
	LastSharedGeneration    string `json:"last_shared_generation,omitempty"`
	LastReleaseTokenHash    string `json:"last_release_token_hash,omitempty"`
	PendingTargetMode       string `json:"pending_target_mode,omitempty"`
	PendingDetachOpID       string `json:"pending_detach_op_id,omitempty"`
	PendingDetachProcessGen string `json:"pending_detach_process_gen,omitempty"`
	PendingDetachSessionGen string `json:"pending_detach_session_gen,omitempty"`
	PendingDetachCardID     string `json:"pending_detach_card_id,omitempty"`
	PendingDetachEID        string `json:"pending_detach_eid,omitempty"`
	QuarantineReason        string `json:"quarantine_reason,omitempty"`
	UpdatedAt               string `json:"updated_at,omitempty"`
}

type readerModesFile struct {
	Version int                         `json:"version"`
	Readers map[string]readerModeRecord `json:"readers"`
}

type readerModeStore struct {
	path           string
	coreConfigured bool
	agentID        string

	mu                 sync.Mutex
	unreadableErr      error
	quarantinedReaders map[string]error
	data               readerModesFile
	lastCanonical      string
}

func openReaderModeStore(path string, coreConfigured bool, agentID string) *readerModeStore {
	s := &readerModeStore{
		path:               strings.TrimSpace(path),
		coreConfigured:     coreConfigured,
		agentID:            strings.TrimSpace(agentID),
		quarantinedReaders: make(map[string]error),
		data:               readerModesFile{Version: readerModesSchemaVersion, Readers: map[string]readerModeRecord{}},
	}
	s.loadLocked()
	return s
}

func (s *readerModeStore) loadLocked() {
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
		s.unreadableErr = fmt.Errorf("%w: %v", errReaderModeStateCorrupt, err)
		return
	}
	var parsed readerModesFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil || dec.Decode(&struct{}{}) != io.EOF ||
		parsed.Version != readerModesSchemaVersion || parsed.Readers == nil {
		s.unreadableErr = errReaderModeStateCorrupt
		return
	}
	for name, rec := range parsed.Readers {
		if strings.TrimSpace(name) == "" || (rec.Mode != readerModeShared && rec.Mode != readerModeLocal) {
			s.unreadableErr = errReaderModeStateCorrupt
			return
		}
		if rec.PendingTargetMode != "" && rec.PendingTargetMode != readerModeShared && rec.PendingTargetMode != readerModeLocal {
			s.unreadableErr = errReaderModeStateCorrupt
			return
		}
		if rec.RemoteOwnershipState == "" {
			if s.coreConfigured && rec.Mode == readerModeShared {
				rec.RemoteOwnershipState = remoteOwnershipSharedActive
			} else if rec.Mode == readerModeLocal {
				rec.RemoteOwnershipState = remoteOwnershipReleasedConfirmed
			} else {
				rec.RemoteOwnershipState = remoteOwnershipNeverShared
			}
			parsed.Readers[name] = rec
		}
		if rec.QuarantineReason != "" || rec.PendingTargetMode != "" {
			reason := rec.QuarantineReason
			if reason == "" {
				reason = "interrupted reader handoff to " + rec.PendingTargetMode
			}
			s.quarantinedReaders[name] = fmt.Errorf("%w: %s", errReaderQuarantined, reason)
		}
	}
	s.data = parsed
	canon, _ := json.Marshal(s.data)
	s.lastCanonical = string(canon)
}

func writeProtectedJSONAtomic(path string, payload []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = protectSetupPath(dir)
	tmp, err := createSetupTemp(dir, "")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	success = true
	return nil
}

// commitNextRecordLocked enforces copy-before-commit persistence (HIGH 7):
// writes the candidate map to disk BEFORE updating in-memory state, and
// quarantines the reader fail-closed if persistence fails.
func (s *readerModeStore) commitNextRecordLocked(name string, next readerModeRecord) error {
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	candidate := readerModesFile{
		Version: readerModesSchemaVersion,
		Readers: make(map[string]readerModeRecord, len(s.data.Readers)+1),
	}
	for k, v := range s.data.Readers {
		candidate.Readers[k] = v
	}
	candidate.Readers[name] = next
	raw, err := json.Marshal(candidate)
	if err != nil {
		s.quarantinedReaders[name] = err
		return err
	}
	if string(raw) == s.lastCanonical {
		if next.QuarantineReason == "" && next.PendingTargetMode == "" {
			delete(s.quarantinedReaders, name)
		} else {
			reason := firstNonEmptyString(next.QuarantineReason, "interrupted reader handoff to "+next.PendingTargetMode)
			s.quarantinedReaders[name] = fmt.Errorf("%w: %s", errReaderQuarantined, reason)
		}
		s.data = candidate
		return nil // Zero idle disk writes when state is unchanged.
	}
	if s.path != "" {
		if err := writeProtectedJSONAtomic(s.path, raw); err != nil {
			s.quarantinedReaders[name] = fmt.Errorf("%w: %v", errReaderQuarantined, err)
			return err
		}
	}
	if next.QuarantineReason == "" && next.PendingTargetMode == "" {
		delete(s.quarantinedReaders, name)
	} else {
		reason := firstNonEmptyString(next.QuarantineReason, "interrupted reader handoff to "+next.PendingTargetMode)
		s.quarantinedReaders[name] = fmt.Errorf("%w: %s", errReaderQuarantined, reason)
	}
	s.data = candidate
	s.lastCanonical = string(raw)
	return nil
}

func (s *readerModeStore) getLocked(readerName string) readerModeRecord {
	rec, ok := s.data.Readers[readerName]
	if ok {
		return rec
	}
	remoteState := remoteOwnershipNeverShared
	if s.coreConfigured {
		remoteState = remoteOwnershipSharedActive
	}
	return readerModeRecord{
		Mode:                 readerModeShared,
		OwnershipGeneration:  1,
		RemoteOwnershipState: remoteState,
	}
}

func (s *readerModeStore) Record(readerName string) (readerModeRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return readerModeRecord{}, s.unreadableErr
	}
	if qErr := s.quarantinedReaders[readerName]; qErr != nil {
		return readerModeRecord{}, qErr
	}
	rec := s.getLocked(readerName)
	if rec.QuarantineReason != "" || rec.PendingTargetMode != "" {
		reason := firstNonEmptyString(rec.QuarantineReason, "interrupted reader handoff to "+rec.PendingTargetMode)
		return readerModeRecord{}, fmt.Errorf("%w: %s", errReaderQuarantined, reason)
	}
	return rec, nil
}

// rawRecord returns the underlying persisted record (even if currently
// quarantined by a prior interrupted handoff) while still failing closed if
// the backing JSON store itself is unreadable/corrupt (B4).
func (s *readerModeStore) rawRecord(readerName string) (readerModeRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return readerModeRecord{}, s.unreadableErr
	}
	return s.getLocked(readerName), nil
}

func (s *readerModeStore) QuarantineReader(readerName string, err error) {
	if s == nil || strings.TrimSpace(readerName) == "" {
		return
	}
	if err == nil {
		err = errReaderQuarantined
	}
	s.mu.Lock()
	s.quarantinedReaders[readerName] = err
	s.mu.Unlock()
}

func (s *readerModeStore) ClearQuarantine(readerName string) {
	if s == nil || strings.TrimSpace(readerName) == "" {
		return
	}
	s.mu.Lock()
	// Never drop in-memory quarantine while durable quarantine/pending handoff remains on disk.
	rec := s.getLocked(readerName)
	if rec.QuarantineReason == "" && rec.PendingTargetMode == "" {
		delete(s.quarantinedReaders, readerName)
	}
	s.mu.Unlock()
}

func (s *readerModeStore) LocalReaderNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return nil
	}
	var out []string
	for name, rec := range s.data.Readers {
		if s.quarantinedReaders[name] != nil || rec.QuarantineReason != "" || rec.PendingTargetMode != "" {
			continue
		}
		if rec.Mode == readerModeLocal {
			out = append(out, name)
		}
	}
	return out
}

// ProtectedUSBReaderNames returns every reader that must hold a composite USB
// parent reservation on startup: all local-mode readers plus any reader with a
// durable pending handoff or quarantine record (B4, H11).
func (s *readerModeStore) ProtectedUSBReaderNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return nil
	}
	var out []string
	for name, rec := range s.data.Readers {
		if rec.Mode == readerModeLocal || rec.PendingTargetMode != "" || rec.QuarantineReason != "" {
			out = append(out, name)
		}
	}
	return out
}

func (s *readerModeStore) QuarantinedReaderNames() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return nil
	}
	var out []string
	for name, rec := range s.data.Readers {
		if s.quarantinedReaders[name] != nil || rec.PendingTargetMode != "" || rec.QuarantineReason != "" {
			out = append(out, name)
		}
	}
	return out
}

func (s *readerModeStore) HasNonSharedOrCorrupt() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return true, s.unreadableErr
	}
	if len(s.quarantinedReaders) > 0 {
		return true, errReaderQuarantined
	}
	for _, rec := range s.data.Readers {
		if rec.Mode != readerModeShared || rec.PendingTargetMode != "" || rec.QuarantineReason != "" {
			return true, nil
		}
	}
	return false, nil
}

// --- Service-side non-secret durable call busy/uncertain fence (B15, BLOCKER 3) ---

type localCallLease struct {
	ReaderName          string `json:"reader_name"`
	ICCID               string `json:"iccid"`
	SessionGeneration   string `json:"session_generation,omitempty"`
	OwnershipGeneration string `json:"ownership_generation"`
	OperationID         string `json:"operation_id"`
	CallerSID           string `json:"caller_sid"`
	GrantRevision       string `json:"grant_revision,omitempty"`
	ServiceSession      string `json:"service_session,omitempty"`
	State               string `json:"state"` // "active" | "uncertain"
	UpdatedAt           string `json:"updated_at"`
}

type localCallLeasesFile struct {
	Version int                       `json:"version"`
	Leases  map[string]localCallLease `json:"leases"` // keyed by reader_name
}

type localCallLeaseStore struct {
	path string

	mu            sync.Mutex
	unreadableErr error
	data          localCallLeasesFile
	lastCanonical string
}

func openLocalCallLeaseStore(path string) *localCallLeaseStore {
	s := &localCallLeaseStore{
		path: strings.TrimSpace(path),
		data: localCallLeasesFile{Version: callLeasesSchemaVersion, Leases: map[string]localCallLease{}},
	}
	s.loadAndRecoverLocked()
	return s
}

func (s *localCallLeaseStore) loadAndRecoverLocked() {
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
		s.unreadableErr = fmt.Errorf("local call lease state unreadable: %w", err)
		return
	}
	var parsed localCallLeasesFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil || dec.Decode(&struct{}{}) != io.EOF ||
		parsed.Version != callLeasesSchemaVersion || parsed.Leases == nil {
		s.unreadableErr = errors.New("local call lease state corrupt")
		return
	}
	changed := false
	now := time.Now().UTC().Format(time.RFC3339)
	for reader, lease := range parsed.Leases {
		if lease.State == "active" {
			lease.State = "uncertain"
			lease.UpdatedAt = now
			parsed.Leases[reader] = lease
			changed = true
		}
	}
	if changed {
		if err := s.commitCandidateLocked(parsed); err != nil {
			s.unreadableErr = err
		}
	} else {
		s.data = parsed
		canon, _ := json.Marshal(s.data)
		s.lastCanonical = string(canon)
	}
}

func (s *localCallLeaseStore) cloneLocked() localCallLeasesFile {
	out := localCallLeasesFile{
		Version: callLeasesSchemaVersion,
		Leases:  make(map[string]localCallLease, len(s.data.Leases)+1),
	}
	for k, v := range s.data.Leases {
		out.Leases[k] = v
	}
	return out
}

func (s *localCallLeaseStore) commitCandidateLocked(candidate localCallLeasesFile) error {
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	candidate.Version = callLeasesSchemaVersion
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

func (s *localCallLeaseStore) Get(readerName string) (localCallLease, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localCallLease{}, false, s.unreadableErr
	}
	lease, ok := s.data.Leases[readerName]
	return lease, ok, nil
}

func (s *localCallLeaseStore) Acquire(lease localCallLease) (localCallLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localCallLease{}, s.unreadableErr
	}
	if existing, busy := s.data.Leases[lease.ReaderName]; busy {
		if existing.OperationID == lease.OperationID && existing.CallerSID == lease.CallerSID && existing.State == "active" {
			return existing, nil
		}
		return existing, errLocalCallLeaseConflict
	}
	lease.State = "active"
	lease.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	cand := s.cloneLocked()
	cand.Leases[lease.ReaderName] = lease
	if err := s.commitCandidateLocked(cand); err != nil {
		return localCallLease{}, err
	}
	return lease, nil
}

func (s *localCallLeaseStore) MarkUncertain(readerName, operationID string) (localCallLease, error) {
	return s.markUncertainLockedCheck(readerName, operationID, nil)
}

func (s *localCallLeaseStore) MarkUncertainOwned(readerName, operationID string, caller localManagementCaller, serviceSession string) (localCallLease, error) {
	return s.markUncertainLockedCheck(readerName, operationID, func(existing localCallLease) error {
		return verifyLeaseMutationOwner(existing, caller, serviceSession, false)
	})
}

func (s *localCallLeaseStore) markUncertainLockedCheck(readerName, operationID string, check func(localCallLease) error) (localCallLease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return localCallLease{}, s.unreadableErr
	}
	existing, ok := s.data.Leases[readerName]
	if !ok {
		return localCallLease{}, errLocalCallLeaseNotFound
	}
	if check != nil {
		if err := check(existing); err != nil {
			return localCallLease{}, err
		}
	}
	if operationID != "" && existing.OperationID != operationID {
		return localCallLease{}, errLocalCallLeaseNotFound
	}
	existing.State = "uncertain"
	existing.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	cand := s.cloneLocked()
	cand.Leases[readerName] = existing
	if err := s.commitCandidateLocked(cand); err != nil {
		return localCallLease{}, err
	}
	return existing, nil
}

func (s *localCallLeaseStore) Release(readerName, operationID string, reconcileUncertain bool) error {
	return s.releaseLockedCheck(readerName, operationID, reconcileUncertain, nil)
}

func (s *localCallLeaseStore) ReleaseOwned(readerName, operationID string, reconcileUncertain bool, caller localManagementCaller, serviceSession string) error {
	return s.releaseLockedCheck(readerName, operationID, reconcileUncertain, func(existing localCallLease) error {
		return verifyLeaseMutationOwner(existing, caller, serviceSession, reconcileUncertain)
	})
}

// ConfirmTerminatedOwned clears an active OR previously uncertain lease when
// the live owning caller/session confirms terminal call termination for the
// exact lease OperationID (e.g. retry BYE 200 OK or RemoteEnded watcher).
func (s *localCallLeaseStore) ConfirmTerminatedOwned(readerName, operationID string, caller localManagementCaller, serviceSession string) error {
	opID := strings.TrimSpace(operationID)
	if opID == "" {
		return errLocalCallLeaseConflict
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	existing, ok := s.data.Leases[readerName]
	if !ok {
		return nil
	}
	if err := verifyLeaseMutationOwner(existing, caller, serviceSession, false); err != nil {
		return err
	}
	if existing.OperationID != opID {
		return errLocalCallLeaseConflict
	}
	cand := s.cloneLocked()
	delete(cand.Leases, readerName)
	return s.commitCandidateLocked(cand)
}

func verifyLeaseMutationOwner(existing localCallLease, caller localManagementCaller, serviceSession string, reconcileUncertain bool) error {
	if reconcileUncertain && existing.State == "uncertain" {
		if caller.IsElevatedAdmin {
			return nil
		}
		if existing.CallerSID != "" && caller.UserSID != "" && strings.EqualFold(existing.CallerSID, caller.UserSID) {
			return nil
		}
		return errLocalCallLeaseOwnerMismatch
	}
	if existing.ServiceSession != "" && serviceSession != "" && existing.ServiceSession != serviceSession {
		return errLocalCallLeaseOwnerMismatch
	}
	if existing.CallerSID != "" && !strings.EqualFold(existing.CallerSID, caller.UserSID) {
		return errLocalCallLeaseOwnerMismatch
	}
	if !caller.IsElevatedAdmin && existing.GrantRevision != "" && existing.GrantRevision != caller.GrantRevision {
		return errLocalCallLeaseOwnerMismatch
	}
	return nil
}

func (s *localCallLeaseStore) releaseLockedCheck(readerName, operationID string, reconcileUncertain bool, check func(localCallLease) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	existing, ok := s.data.Leases[readerName]
	if !ok {
		return nil
	}
	if check != nil {
		if err := check(existing); err != nil {
			return err
		}
	}
	if existing.State == "uncertain" && !reconcileUncertain {
		return errLocalCallLeaseConflict
	}
	if operationID != "" && existing.OperationID != operationID && !reconcileUncertain {
		return errLocalCallLeaseConflict
	}
	if !reconcileUncertain && operationID == "" && existing.OperationID != "" {
		return errLocalCallLeaseConflict
	}
	cand := s.cloneLocked()
	delete(cand.Leases, readerName)
	return s.commitCandidateLocked(cand)
}

// inspectReaderModesReadOnly inspects reader-modes.json strictly read-only with
// ZERO disk mutations (safe during pre-stop upgrade/rollback preflight).
func inspectReaderModesReadOnly(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var parsed readerModesFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil || dec.Decode(&struct{}{}) != io.EOF ||
		parsed.Version != readerModesSchemaVersion || parsed.Readers == nil {
		return nil, errReaderModeStateCorrupt
	}
	var reasons []string
	for name, rec := range parsed.Readers {
		if strings.TrimSpace(name) == "" || (rec.Mode != readerModeShared && rec.Mode != readerModeLocal) {
			return nil, errReaderModeStateCorrupt
		}
		if rec.Mode != readerModeShared {
			reasons = append(reasons, fmt.Sprintf("reader %q is in mode %q", name, rec.Mode))
		}
	}
	return reasons, nil
}

// inspectLocalCallLeasesReadOnly inspects local-call-leases.json strictly
// read-only with ZERO disk mutations (never transitions active->uncertain on disk).
func inspectLocalCallLeasesReadOnly(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var parsed localCallLeasesFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&parsed); err != nil || dec.Decode(&struct{}{}) != io.EOF ||
		parsed.Version != callLeasesSchemaVersion || parsed.Leases == nil {
		return nil, errors.New("local call lease state corrupt")
	}
	var reasons []string
	for name, lease := range parsed.Leases {
		if lease.State == "active" || lease.State == "uncertain" {
			reasons = append(reasons, fmt.Sprintf("local call lease %q is %q", name, lease.State))
		}
	}
	return reasons, nil
}

func (s *localCallLeaseStore) HasActiveOrUncertain() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unreadableErr != nil {
		return true, s.unreadableErr
	}
	for _, lease := range s.data.Leases {
		if lease.State == "active" || lease.State == "uncertain" {
			return true, nil
		}
	}
	return false, nil
}

// --- Coordinated Single-Owner Local Reader & ES10 Runtime ---

type readerModeSwitchRequest struct {
	ReaderName string `json:"reader_name"`
	Mode       string `json:"mode"` // "shared" | "local"
}

type readerModeSwitchResponse struct {
	OK                   bool                `json:"ok"`
	ReaderName           string              `json:"reader_name"`
	SharingMode          string              `json:"sharing_mode"`
	OwnershipGeneration  uint64              `json:"ownership_generation"`
	SessionGeneration    string              `json:"session_generation,omitempty"`
	RemoteOwnershipState string              `json:"remote_ownership_state"`
	Readers              []localReaderStatus `json:"readers,omitempty"`
}

// coreReaderDetacher abstracts Core's server-owned reader-detach-v1 RPC so
// production uses *agenthost.Worker and tests can inject deterministic fixtures.
type coreReaderDetacher interface {
	CoreConnected() bool
	ProcessGeneration() string
	DetachSharedReader(ctx context.Context, req agentlink.ReaderDetachRequest) (agentlink.ReaderDetachResponse, error)
	TriggerHealthReport()
}

type localDownloadBinding struct {
	ReaderName          string
	OwnershipGeneration uint64
	EID                 string
	OperationID         string
}

type localReaderCoordinator struct {
	modes                 *readerModeStore
	leases                *localCallLeaseStore
	esimDeletions         *localESIMDeleteStore
	usbParents            *usbParentReservation
	rescanner             *rescanMonitorFactory
	worker                *agenthost.Worker
	rawSnapshotFn         func() (rawcapture.Snapshot, error)
	ownerProxyStarter     func(ctx context.Context, rawProfile json.RawMessage) (*agentsim.ProxySOCKS5, func(), error)
	detacher              coreReaderDetacher
	standalone            *agentsim.Manager
	handoffMu             sync.Mutex
	switchingReaders      map[string]bool
	maintOwners           map[string]string
	shortOps              map[string]int
	downloadReaders       map[string]localDownloadBinding
	downloadBridges       map[string]func()
	unresolvedLineage     map[string]bool
	unresolvedRawSnapshot bool
	detachingMu           sync.RWMutex
	detachingNames        map[string]bool
}

func newLocalReaderCoordinator(stateDir string, coreConfigured bool, agentID string, rescanner *rescanMonitorFactory) *localReaderCoordinator {
	var modesPath, leasesPath, esimDeletePath string
	if strings.TrimSpace(stateDir) != "" {
		modesPath = filepath.Join(stateDir, "reader-modes.json")
		leasesPath = filepath.Join(stateDir, "local-call-leases.json")
		esimDeletePath = filepath.Join(stateDir, "local-esim-deletions.json")
	}
	coord := &localReaderCoordinator{
		modes:             openReaderModeStore(modesPath, coreConfigured, agentID),
		leases:            openLocalCallLeaseStore(leasesPath),
		esimDeletions:     openLocalESIMDeleteStore(esimDeletePath),
		usbParents:        newUSBParentReservation(nil),
		rescanner:         rescanner,
		switchingReaders:  make(map[string]bool),
		maintOwners:       make(map[string]string),
		shortOps:          make(map[string]int),
		downloadReaders:   make(map[string]localDownloadBinding),
		downloadBridges:   make(map[string]func()),
		unresolvedLineage: make(map[string]bool),
		detachingNames:    make(map[string]bool),
	}
	// B4 + H11: Reconstruct detaching fences and composite USB parent
	// reservations for every local reader AND every persisted pending/quarantined
	// handoff on startup.
	for _, readerName := range coord.modes.QuarantinedReaderNames() {
		coord.setDetaching(readerName, true)
	}
	coord.seedStartupLocalUSBReservationsLocked()
	return coord
}

func (c *localReaderCoordinator) seedStartupLocalUSBReservationsLocked() {
	for _, readerName := range c.modes.ProtectedUSBReaderNames() {
		if err := c.usbParents.ReserveLocal(readerName, readerName); err != nil {
			c.unresolvedLineage[readerName] = true
			c.modes.QuarantineReader(readerName, fmt.Errorf("startup USB parent reservation failed: %w", err))
		}
	}
}

// EnableLineageRequirement turns on fail-closed composite USB lineage
// verification and immediately re-verifies every persisted local/quarantined
// startup reservation against verified physical USB lineage (H11).
func (c *localReaderCoordinator) EnableLineageRequirement() {
	if c == nil || c.usbParents == nil || c.modes == nil {
		return
	}
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	c.usbParents.SetRequireLineage(true)
	c.seedStartupLocalUSBReservationsLocked()
}

func (c *localReaderCoordinator) ReconcileReaderLineage(readerName string) error {
	if c == nil || c.usbParents == nil || c.modes == nil {
		return nil
	}
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	return c.reconcileReaderLineageLocked(readerName)
}

func (c *localReaderCoordinator) currentRawSnapshotFnLocked() func() (rawcapture.Snapshot, error) {
	if c.rawSnapshotFn != nil {
		return c.rawSnapshotFn
	}
	if c.worker != nil {
		return c.worker.RawModeSnapshot
	}
	return nil
}

func (c *localReaderCoordinator) reconcileReaderLineageLocked(readerName string) error {
	// H11: If raw snapshot reconciliation previously failed, re-reconcile the
	// raw capture snapshot FIRST and refuse clearing ANY reader quarantine until
	// both raw ownership and local lineage succeed.
	if c.unresolvedRawSnapshot {
		snapFn := c.currentRawSnapshotFnLocked()
		if snapFn == nil {
			err := errors.New("raw mode worker unavailable for snapshot reconciliation")
			c.modes.QuarantineReader(readerName, err)
			return err
		}
		snapGen := c.usbParents.CurrentGeneration()
		snap, err := snapFn()
		if err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "unavailable") {
				c.modes.QuarantineReader(readerName, fmt.Errorf("raw mode snapshot unavailable: %w", err))
				return err
			}
		} else if recErr := c.usbParents.ReconcileRawSnapshotAt(snap, nil, snapGen); recErr != nil {
			c.modes.QuarantineReader(readerName, fmt.Errorf("raw mode composite USB conflict: %w", recErr))
			return recErr
		}
		c.unresolvedRawSnapshot = false
	}
	if !c.unresolvedLineage[readerName] {
		return nil
	}
	if err := c.usbParents.ReserveLocal(readerName, readerName); err != nil {
		c.modes.QuarantineReader(readerName, fmt.Errorf("USB parent lineage unresolved: %w", err))
		return err
	}
	delete(c.unresolvedLineage, readerName)
	c.modes.ClearQuarantine(readerName)
	return nil
}

func (c *localReaderCoordinator) reconcileStartupRawSnapshot(snapFn func() (rawcapture.Snapshot, error)) {
	if c == nil || snapFn == nil {
		return
	}
	snapGen := c.usbParents.CurrentGeneration()
	snap, err := snapFn()
	if err != nil {
		// Ignore "raw mode is unavailable" on hosts without raw USB controller,
		// but fail closed on actual snapshot read errors by quarantining local readers.
		if !strings.Contains(strings.ToLower(err.Error()), "unavailable") {
			c.handoffMu.Lock()
			c.unresolvedRawSnapshot = true
			for _, readerName := range c.modes.ProtectedUSBReaderNames() {
				c.unresolvedLineage[readerName] = true
				c.modes.QuarantineReader(readerName, fmt.Errorf("raw mode snapshot unavailable: %w", err))
			}
			c.handoffMu.Unlock()
		}
		return
	}
	if recErr := c.usbParents.ReconcileRawSnapshotAt(snap, nil, snapGen); recErr != nil {
		c.handoffMu.Lock()
		c.unresolvedRawSnapshot = true
		for _, readerName := range c.modes.ProtectedUSBReaderNames() {
			c.unresolvedLineage[readerName] = true
			c.modes.QuarantineReader(readerName, fmt.Errorf("raw mode composite USB conflict: %w", recErr))
		}
		c.handoffMu.Unlock()
	}
}

func (c *localReaderCoordinator) BindWorker(w *agenthost.Worker) {
	if c == nil {
		return
	}
	c.handoffMu.Lock()
	c.worker = w
	if w != nil {
		c.detacher = w
	}
	c.handoffMu.Unlock()
	if w != nil {
		c.reconcileStartupRawSnapshot(w.RawModeSnapshot)
	}
}

func (c *localReaderCoordinator) startDownloadProxyBridge(ctx context.Context, rawProfile json.RawMessage) (*agentsim.ProxySOCKS5, func(), error) {
	if c != nil && c.ownerProxyStarter != nil {
		return c.ownerProxyStarter(ctx, rawProfile)
	}
	return startOwnerESIMProxyBridge(ctx, rawProfile)
}

func (c *localReaderCoordinator) simManagerLocked() *agentsim.Manager {
	if c == nil {
		return nil
	}
	if c.worker != nil {
		return c.worker.SIMManager()
	}
	return c.standalone
}

func (c *localReaderCoordinator) simManager() *agentsim.Manager {
	if c == nil {
		return nil
	}
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	return c.simManagerLocked()
}

func (c *localReaderCoordinator) setDetaching(readerName string, active bool) {
	c.detachingMu.Lock()
	if active {
		c.detachingNames[readerName] = true
	} else {
		delete(c.detachingNames, readerName)
	}
	c.detachingMu.Unlock()
}

func (c *localReaderCoordinator) isDetaching(readerName string) bool {
	c.detachingMu.RLock()
	active := c.detachingNames[readerName]
	c.detachingMu.RUnlock()
	return active
}

// AllowCoreShare implements agenthost.ReaderSharePolicy.
func (c *localReaderCoordinator) AllowCoreShare(readerName string) bool {
	if c == nil || c.modes == nil {
		return true
	}
	if c.isDetaching(readerName) {
		return false
	}
	rec, err := c.modes.Record(readerName)
	if err != nil {
		return false
	}
	return rec.Mode == readerModeShared
}

// DecorateSessionGeneration implements agenthost.ReaderSharePolicy (H3).
func (c *localReaderCoordinator) DecorateSessionGeneration(readerName, physicalGeneration string) string {
	if c == nil || c.modes == nil || physicalGeneration == "" {
		return physicalGeneration
	}
	rec, err := c.modes.Record(readerName)
	if err != nil {
		return physicalGeneration + "-o0"
	}
	gen := rec.OwnershipGeneration
	if gen == 0 {
		gen = 1
	}
	return physicalGeneration + "-o" + strconv.FormatUint(gen, 10)
}

// WillPublishSharedReader implements agenthost.ReaderSharePolicy (B16, HIGH 7):
// persists shared_active via copy-before-commit BEFORE Core topology publication.
func (c *localReaderCoordinator) WillPublishSharedReader(reader agentlink.ReaderFact) error {
	if c == nil || c.modes == nil {
		return nil
	}
	if c.isDetaching(reader.ReaderName) {
		return errors.New("reader detach in progress")
	}
	c.modes.mu.Lock()
	defer c.modes.mu.Unlock()
	if c.modes.unreadableErr != nil {
		return c.modes.unreadableErr
	}
	if qErr := c.modes.quarantinedReaders[reader.ReaderName]; qErr != nil {
		return qErr
	}
	rec := c.modes.getLocked(reader.ReaderName)
	if rec.Mode != readerModeShared {
		return errors.New("reader is not in shared mode")
	}
	eid := ""
	if reader.EUICC != nil {
		eid = reader.EUICC.EID
	} else if len(reader.SecureElements) > 0 {
		eid = reader.SecureElements[0].EUICC.EID
	}
	if rec.RemoteOwnershipState == remoteOwnershipSharedActive &&
		rec.LastSharedCardID == reader.CardID &&
		rec.LastSharedEID == eid &&
		rec.LastSharedGeneration == reader.SessionGeneration &&
		rec.LastSharedAgentID == c.modes.agentID {
		return nil
	}
	rec.RemoteOwnershipState = remoteOwnershipSharedActive
	rec.LastSharedAgentID = c.modes.agentID
	rec.LastSharedCardID = reader.CardID
	rec.LastSharedEID = eid
	rec.LastSharedGeneration = reader.SessionGeneration
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return c.modes.commitNextRecordLocked(reader.ReaderName, rec)
}

// AllowRawModeChange implements agenthost.ReaderSharePolicy (H17, H11).
// Raw parent release happens exclusively inside rawcapture.Controller.releaseOne
// after confirmed physical release and durable clearing, never before SetAdapted.
func (c *localReaderCoordinator) AllowRawModeChange(pair rawcapture.Pair, raw bool) error {
	if c == nil || c.usbParents == nil {
		return nil
	}
	if !raw {
		return nil
	}
	attachmentHint := ""
	if c.worker != nil {
		if snap, err := c.worker.RawModeSnapshot(); err == nil {
			for _, capRec := range snap.Captures {
				if capRec.Pair.EquipmentID == pair.EquipmentID {
					if capRec.PhysicalID != "" {
						attachmentHint = capRec.PhysicalID
						break
					}
					if capRec.AttachmentID != "" && attachmentHint == "" {
						attachmentHint = capRec.AttachmentID
					}
				}
			}
		}
		if attachmentHint == "" {
			for _, m := range c.worker.Topology().Modems {
				if m.EquipmentID == pair.EquipmentID {
					attachmentHint = m.AttachmentID
					break
				}
			}
		}
	}
	return c.usbParents.ReserveRawPreflight(pair.EquipmentID, attachmentHint)
}

func (c *localReaderCoordinator) CommitRawModePreflight(pair rawcapture.Pair) {
	if c == nil || c.usbParents == nil {
		return
	}
	c.usbParents.CommitRawPreflight(pair.EquipmentID)
}

func (c *localReaderCoordinator) AbortRawModePreflight(pair rawcapture.Pair) {
	if c == nil || c.usbParents == nil {
		return
	}
	c.usbParents.AbortRawPreflight(pair.EquipmentID)
}

func (c *localReaderCoordinator) EnrichLocalReaders(readers []localReaderStatus) []localReaderStatus {
	if c == nil || c.modes == nil {
		return readers
	}
	out := make([]localReaderStatus, len(readers))
	copy(out, readers)
	for i := range out {
		rec, err := c.modes.Record(out[i].ReaderName)
		if err != nil {
			out[i].SharingMode = "quarantined"
			out[i].SharingState = "mode_state_quarantined"
			continue
		}
		out[i].SharingMode = rec.Mode
		out[i].OwnershipGeneration = rec.OwnershipGeneration
		out[i].RemoteOwnershipState = rec.RemoteOwnershipState
		if rec.Mode == readerModeLocal {
			out[i].SharingState = "local_owned"
		}
		if mgr := c.simManager(); mgr != nil {
			if sess, ok := mgr.FindSessionByReader(out[i].ReaderName); ok {
				out[i].SessionGeneration = sess.SessionGeneration
				if out[i].CardID == "" {
					out[i].CardID = sess.CardID
				}
				if sess.EUICC != nil && sess.EUICC.EID != "" {
					out[i].EID = sess.EUICC.EID
				} else if len(sess.SecureElements) > 0 {
					out[i].EID = sess.SecureElements[0].EUICC.EID
				}
			}
		}
		if lease, ok, leaseErr := c.leases.Get(out[i].ReaderName); leaseErr == nil && ok {
			out[i].CallLeaseState = lease.State
			out[i].CallLeaseOperationID = lease.OperationID
		}
	}
	return out
}

func newDetachOpID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "detachop-" + hex.EncodeToString(b)
}

func hashReleaseToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (c *localReaderCoordinator) pruneCompletedAsyncMaintLocked(readerName string) {
	owner := c.maintOwners[readerName]
	if !strings.HasPrefix(owner, "dl:") {
		return
	}
	opID := strings.TrimPrefix(owner, "dl:")
	binding, ok := c.downloadReaders[opID]
	if !ok {
		delete(c.maintOwners, readerName)
		return
	}
	mgr := c.simManagerLocked()
	if mgr == nil {
		return
	}
	resp := mgr.QueryEUICCDownloadStatus(binding.OperationID, binding.EID, "")
	if resp.Job == nil {
		return
	}
	switch resp.Job.State {
	case agentlink.EUICCDownloadCompleted, agentlink.EUICCDownloadFailed, agentlink.EUICCDownloadCanceled:
		delete(c.maintOwners, readerName)
		if fn := c.downloadBridges[opID]; fn != nil {
			delete(c.downloadBridges, opID)
			go fn()
		}
	}
}

// AttachDownloadBridge binds an owner-managed SM-DP+ SOCKS5 bridge to opID so
// quitting the desktop GUI never cuts the network path under an accepted
// service download (H7).
func (c *localReaderCoordinator) AttachDownloadBridge(opID string, closeFn func()) {
	if c == nil || strings.TrimSpace(opID) == "" || closeFn == nil {
		return
	}
	c.handoffMu.Lock()
	if c.downloadBridges == nil {
		c.downloadBridges = make(map[string]func())
	}
	prev := c.downloadBridges[opID]
	c.downloadBridges[opID] = closeFn
	c.handoffMu.Unlock()
	if prev != nil {
		prev()
	}
}

func (c *localReaderCoordinator) CloseDownloadBridge(opID string) {
	if c == nil || strings.TrimSpace(opID) == "" {
		return
	}
	c.handoffMu.Lock()
	fn := c.downloadBridges[opID]
	delete(c.downloadBridges, opID)
	c.handoffMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (c *localReaderCoordinator) CloseAllDownloadBridges() {
	if c == nil {
		return
	}
	c.handoffMu.Lock()
	fns := make([]func(), 0, len(c.downloadBridges))
	for k, fn := range c.downloadBridges {
		if fn != nil {
			fns = append(fns, fn)
		}
		delete(c.downloadBridges, k)
	}
	c.handoffMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// WatchDownloadBridge closes the owner-managed proxy bridge for opID once the
// specific download worker for opID exits (covering completed, failed,
// canceled, uncertain, and Bolt persistence-error outcomes) regardless of
// unrelated idle card sessions (H7).
func (c *localReaderCoordinator) WatchDownloadBridge(mgr *agentsim.Manager, opID, eid string) {
	if c == nil || mgr == nil || strings.TrimSpace(opID) == "" {
		return
	}
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for range ticker.C {
			c.handoffMu.Lock()
			_, stillAttached := c.downloadBridges[opID]
			c.handoffMu.Unlock()
			if !stillAttached {
				return
			}
			if !mgr.IsDownloadWorkerActive(opID) {
				c.CloseDownloadBridge(opID)
				return
			}
		}
	}()
}

func (c *localReaderCoordinator) SetReaderMode(ctx context.Context, req readerModeSwitchRequest) (readerModeSwitchResponse, int, string) {
	if c == nil || c.modes == nil {
		return readerModeSwitchResponse{}, 503, "reader_mode_unavailable"
	}
	name := strings.TrimSpace(req.ReaderName)
	targetMode := strings.ToLower(strings.TrimSpace(req.Mode))
	if name == "" || (targetMode != readerModeShared && targetMode != readerModeLocal) {
		return readerModeSwitchResponse{}, 400, "invalid_reader_mode_request"
	}

	c.handoffMu.Lock()
	if lineageErr := c.reconcileReaderLineageLocked(name); lineageErr != nil {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 409, "composite_usb_lineage_unverified"
	}
	c.pruneCompletedAsyncMaintLocked(name)

	// B4: Read raw persisted record so an interrupted/quarantined handoff can be
	// explicitly retried and recovered once physical disconnect succeeds, while
	// still failing closed if the backing JSON store is corrupt.
	rec, err := c.modes.rawRecord(name)
	if err != nil {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 503, "reader_mode_state_corrupt"
	}
	if rec.Mode == targetMode && rec.PendingTargetMode == "" && rec.QuarantineReason == "" {
		resp := readerModeSwitchResponse{
			OK:                   true,
			ReaderName:           name,
			SharingMode:          rec.Mode,
			OwnershipGeneration:  rec.OwnershipGeneration,
			RemoteOwnershipState: rec.RemoteOwnershipState,
		}
		if mgr := c.simManagerLocked(); mgr != nil {
			if s, ok := mgr.FindSessionByReader(name); ok {
				resp.SessionGeneration = s.SessionGeneration
			}
		}
		c.handoffMu.Unlock()
		return resp, 200, ""
	}
	// B4: When an unresolved Shared -> Local Core detach is persisted, refuse
	// any opposite-target (shared) mode switch so Core publication stays fenced
	// and PendingDetach* stays preserved until the detach is authoritatively resolved!
	if rec.PendingDetachOpID != "" && targetMode != readerModeLocal {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 409, "core_detach_reconciliation_required"
	}

	if c.switchingReaders[name] {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 409, "reader_mode_switching"
	}
	if c.maintOwners[name] != "" {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 409, "reader_maintenance_active"
	}
	if c.shortOps[name] > 0 {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 409, "reader_busy"
	}

	if lease, hasLease, leaseErr := c.leases.Get(name); leaseErr != nil {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 503, "local_call_lease_state_unavailable"
	} else if hasLease && (lease.State == "active" || lease.State == "uncertain") {
		c.handoffMu.Unlock()
		return readerModeSwitchResponse{}, 409, "local_call_lease_active_or_uncertain"
	}

	mgr := c.simManagerLocked()
	var eids []string
	if mgr != nil {
		eids = mgr.EIDsForReader(name)
		if idleErr := mgr.CheckReaderIdle(name); idleErr != nil {
			c.handoffMu.Unlock()
			if errors.Is(idleErr, agentsim.ErrReaderSessionBusy) {
				return readerModeSwitchResponse{}, 409, "reader_busy"
			}
			return readerModeSwitchResponse{}, 409, "reader_handoff_blocked_by_pending_operation"
		}
	}
	if c.esimDeletions != nil {
		if unresolvedDel, delErr := c.esimDeletions.HasUnresolvedForReaderOrEIDs(name, eids); delErr != nil {
			c.handoffMu.Unlock()
			return readerModeSwitchResponse{}, 503, "esim_deletion_store_corrupt"
		} else if unresolvedDel {
			c.handoffMu.Unlock()
			return readerModeSwitchResponse{}, 409, "esim_deletion_unresolved"
		}
	}

	// Atomically reserve mode-switching admission and raise the Core detaching
	// fence BEFORE releasing handoffMu for network/hardware drain so no new call
	// lease, AKA, PIN, or eSIM operation can race into the handoff window (B4, B5).
	c.switchingReaders[name] = true
	c.setDetaching(name, true)
	det := c.detacher
	c.handoffMu.Unlock()

	defer func() {
		c.handoffMu.Lock()
		delete(c.switchingReaders, name)
		c.handoffMu.Unlock()
	}()

	releaseTokenHash := ""
	coreDetached := false
	preDetachPersisted := rec
	if targetMode == readerModeLocal {
		if err := c.usbParents.ReserveLocal(name, name); err != nil {
			c.setDetaching(name, false)
			if errors.Is(err, errUSBLineageUnavailable) {
				return readerModeSwitchResponse{}, 409, "composite_usb_lineage_unverified"
			}
			return readerModeSwitchResponse{}, 409, "composite_usb_parent_raw_mode_active"
		}

		if rec.RemoteOwnershipState == remoteOwnershipSharedActive {
			if det == nil || !det.CoreConnected() {
				if rec.PendingTargetMode == "" && rec.QuarantineReason == "" {
					c.setDetaching(name, false)
					c.usbParents.ReleaseLocal(name)
				}
				return readerModeSwitchResponse{}, 409, "remote_ownership_unconfirmed"
			}
			curProcGen := det.ProcessGeneration()
			hadPriorPendingDetach := rec.PendingDetachOpID != ""
			var detachReq agentlink.ReaderDetachRequest
			if hadPriorPendingDetach && rec.PendingDetachSessionGen != "" {
				// H12 + B4: Always reuse the exact persisted OperationID and tuple
				// across WebSocket reconnects AND Agent restarts, setting
				// ReconcilePriorDetach so Core retries its stored releaseAfter
				// closure or verifies zero live lease before issuing ReleaseToken.
				detachReq = agentlink.ReaderDetachRequest{
					OperationID:          rec.PendingDetachOpID,
					ProcessGeneration:    curProcGen,
					ReaderName:           name,
					SessionGeneration:    rec.PendingDetachSessionGen,
					CardID:               rec.PendingDetachCardID,
					EID:                  rec.PendingDetachEID,
					ReconcilePriorDetach: true,
				}
			} else {
				sessionGen := rec.LastSharedGeneration
				cardID := rec.LastSharedCardID
				eid := rec.LastSharedEID
				if mgr != nil {
					if sess, ok := mgr.FindSessionByReader(name); ok {
						if sess.SessionGeneration != "" {
							sessionGen = sess.SessionGeneration
						}
						if sess.CardID != "" {
							cardID = sess.CardID
						}
						if sess.EUICC != nil && sess.EUICC.EID != "" {
							eid = sess.EUICC.EID
						} else if len(sess.SecureElements) > 0 && sess.SecureElements[0].EUICC.EID != "" {
							eid = sess.SecureElements[0].EUICC.EID
						}
					}
				}
				if sessionGen == "" {
					sessionGen = "detach-unknown-gen"
				}
				detachReq = agentlink.ReaderDetachRequest{
					OperationID:       newDetachOpID(),
					ProcessGeneration: curProcGen,
					ReaderName:        name,
					SessionGeneration: sessionGen,
					CardID:            cardID,
					EID:               eid,
				}
			}

			// B4: Durably persist PendingTargetMode AND exact detach OperationID
			// BEFORE sending the Core detach RPC so a crash/exit after Core
			// accepts NEVER leaves reader-modes.json claiming clean shared mode.
			preDetachRec := rec
			preDetachRec.PendingTargetMode = readerModeLocal
			preDetachRec.PendingDetachOpID = detachReq.OperationID
			preDetachRec.PendingDetachProcessGen = detachReq.ProcessGeneration
			preDetachRec.PendingDetachSessionGen = detachReq.SessionGeneration
			preDetachRec.PendingDetachCardID = detachReq.CardID
			preDetachRec.PendingDetachEID = detachReq.EID
			preDetachRec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			c.modes.mu.Lock()
			prePersistErr := c.modes.commitNextRecordLocked(name, preDetachRec)
			c.modes.mu.Unlock()
			if prePersistErr != nil {
				if rec.PendingTargetMode == "" && rec.QuarantineReason == "" {
					c.setDetaching(name, false)
					c.usbParents.ReleaseLocal(name)
				} else {
					c.modes.QuarantineReader(name, fmt.Errorf("failed to persist pre-detach intent: %w", prePersistErr))
				}
				return readerModeSwitchResponse{}, 500, "reader_mode_persist_failed"
			}
			preDetachPersisted = preDetachRec

			detachResp, detachErr := det.DetachSharedReader(ctx, detachReq)
			if detachErr != nil || !detachResp.Accepted || detachResp.ReleaseToken == "" {
				var remote *agentlink.RemoteError
				hasRemote := errors.As(detachErr, &remote) && remote != nil && remote.Code != ""
				confirmedPreAcceptReject := !hadPriorPendingDetach && rec.PendingTargetMode == "" && rec.QuarantineReason == "" &&
					(errors.Is(detachErr, agentlink.ErrReaderDetachUnsupported) ||
						(hasRemote && remote.Code != "core_detach_release_failed"))
				if confirmedPreAcceptReject {
					c.modes.mu.Lock()
					_ = c.modes.commitNextRecordLocked(name, rec)
					c.modes.mu.Unlock()
					c.setDetaching(name, false)
					c.usbParents.ReleaseLocal(name)
					if errors.Is(detachErr, agentlink.ErrReaderDetachUnsupported) {
						return readerModeSwitchResponse{}, 409, "core_detach_unsupported"
					}
					return readerModeSwitchResponse{}, 409, remote.Code
				}
				// B4 + H12: NEVER clear PendingTargetMode / PendingDetachOpID /
				// detaching fence on any unconfirmed error (including
				// core_reader_not_found, core_reader_topology_unavailable, or
				// core_detach_release_failed); require confirmed ReleaseToken!
				quarRec := preDetachRec
				if hasRemote {
					quarRec.QuarantineReason = fmt.Sprintf("core reader detach pending reconciliation: %s", remote.Code)
				} else if detachErr != nil {
					quarRec.QuarantineReason = fmt.Sprintf("core reader detach unconfirmed: %v", detachErr)
				} else {
					quarRec.QuarantineReason = "core reader detach response incomplete"
				}
				quarRec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
				c.modes.mu.Lock()
				_ = c.modes.commitNextRecordLocked(name, quarRec)
				c.modes.mu.Unlock()
				c.modes.QuarantineReader(name, fmt.Errorf("%s", quarRec.QuarantineReason))
				if hasRemote {
					return readerModeSwitchResponse{}, 409, remote.Code
				}
				return readerModeSwitchResponse{}, 409, "remote_ownership_unconfirmed"
			}
			releaseTokenHash = hashReleaseToken(detachResp.ReleaseToken)
			coreDetached = true
		}
	}

	// B4: Durably persist PendingTargetMode (plus Core release evidence when
	// Core already released shared ownership) BEFORE physical PC/SC disconnect
	// so a crash or restart mid-handoff NEVER forgets the fence or re-advertises
	// an interrupted transfer back to Core.
	pendingRec := preDetachPersisted
	pendingRec.PendingTargetMode = targetMode
	pendingRec.QuarantineReason = ""
	if targetMode == readerModeLocal && coreDetached {
		pendingRec.RemoteOwnershipState = remoteOwnershipReleasedConfirmed
		if releaseTokenHash != "" {
			pendingRec.LastReleaseTokenHash = releaseTokenHash
		}
	}
	pendingRec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	c.modes.mu.Lock()
	pendingPersistErr := c.modes.commitNextRecordLocked(name, pendingRec)
	c.modes.mu.Unlock()
	if pendingPersistErr != nil {
		c.modes.QuarantineReader(name, fmt.Errorf("failed to persist pending handoff: %w", pendingPersistErr))
		if targetMode == readerModeLocal && !coreDetached && rec.PendingTargetMode == "" && rec.QuarantineReason == "" {
			c.setDetaching(name, false)
			c.usbParents.ReleaseLocal(name)
		}
		return readerModeSwitchResponse{}, 500, "reader_mode_persist_failed"
	}

	// B4: Drain and confirm physical PC/SC disconnect BEFORE committing or
	// publishing the new mode. Request card unpower when leaving local mode.
	if mgr != nil {
		drainCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		drainErr := mgr.DrainAndDisconnectReader(drainCtx, name, targetMode == readerModeShared)
		cancel()
		if drainErr != nil {
			if targetMode == readerModeLocal && !coreDetached && rec.PendingTargetMode == "" && rec.QuarantineReason == "" && errors.Is(drainErr, agentsim.ErrReaderSessionBusy) {
				// Cleanly roll back uncommitted local handoff before Core detach occurred.
				c.modes.mu.Lock()
				_ = c.modes.commitNextRecordLocked(name, rec)
				c.modes.mu.Unlock()
				c.setDetaching(name, false)
				c.usbParents.ReleaseLocal(name)
				return readerModeSwitchResponse{}, 409, "reader_busy"
			}
			// Fail closed: durably persist QuarantineReason + PendingTargetMode,
			// KEEP detaching fence raised, and RETAIN USB parent reservation across restarts!
			quarRec := pendingRec
			quarRec.QuarantineReason = fmt.Sprintf("physical reader disconnect unconfirmed: %v", drainErr)
			quarRec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			c.modes.mu.Lock()
			_ = c.modes.commitNextRecordLocked(name, quarRec)
			c.modes.mu.Unlock()
			c.modes.QuarantineReader(name, fmt.Errorf("%s", quarRec.QuarantineReason))
			return readerModeSwitchResponse{}, 503, "reader_disconnect_unconfirmed"
		}
	}

	next := pendingRec
	next.Mode = targetMode
	next.PendingTargetMode = ""
	next.PendingDetachOpID = ""
	next.PendingDetachProcessGen = ""
	next.PendingDetachSessionGen = ""
	next.PendingDetachCardID = ""
	next.PendingDetachEID = ""
	next.QuarantineReason = ""
	next.OwnershipGeneration++
	if next.OwnershipGeneration == 0 {
		next.OwnershipGeneration = 1
	}
	if targetMode == readerModeLocal {
		next.RemoteOwnershipState = remoteOwnershipReleasedConfirmed
		if releaseTokenHash != "" {
			next.LastReleaseTokenHash = releaseTokenHash
		}
	}
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	// Copy-before-commit persistence (HIGH 7): disk write succeeds BEFORE in-memory state flips.
	c.modes.mu.Lock()
	saveErr := c.modes.commitNextRecordLocked(name, next)
	c.modes.mu.Unlock()
	if saveErr != nil {
		// Retain fence & pending/quarantine state fail-closed on persistence failure.
		c.modes.QuarantineReader(name, fmt.Errorf("reader mode persist failed: %w", saveErr))
		return readerModeSwitchResponse{}, 500, "reader_mode_persist_failed"
	}

	if targetMode == readerModeShared {
		c.usbParents.ReleaseLocal(name)
	}
	c.setDetaching(name, false)

	// Publish updated Core topology immediately (pruning detached reader or re-advertising shared reader).
	if det != nil {
		det.TriggerHealthReport()
	}
	if c.rescanner != nil {
		_ = c.rescanner.RescanReaders(ctx)
	}

	resp := readerModeSwitchResponse{
		OK:                   true,
		ReaderName:           name,
		SharingMode:          next.Mode,
		OwnershipGeneration:  next.OwnershipGeneration,
		RemoteOwnershipState: next.RemoteOwnershipState,
	}
	if mgr != nil {
		deadline := time.Now().Add(2 * time.Second)
		wantSuffix := "-o" + strconv.FormatUint(next.OwnershipGeneration, 10)
		for time.Now().Before(deadline) {
			if s, ok := mgr.FindSessionByReader(name); ok && strings.HasSuffix(s.SessionGeneration, wantSuffix) && (targetMode != readerModeLocal || s.Exclusive) {
				resp.SessionGeneration = s.SessionGeneration
				break
			}
			select {
			case <-ctx.Done():
				return resp, 200, ""
			case <-time.After(60 * time.Millisecond):
			}
		}
	}
	return resp, 200, ""
}

// localAuthorizedSession holds the coordinator-verified hardware session tuple
// bound to one exact local-exclusive reader, card/EID, ownership generation,
// and authenticated caller (BLOCKER 3).
type localAuthorizedSession struct {
	Manager    *agentsim.Manager
	Record     readerModeRecord
	Session    agentsim.SessionView
	Caller     localManagementCaller
	MaintToken string
}

type localAuthzRequirements struct {
	ReaderName            string
	SessionGeneration     string
	RequireSessionGen     bool
	OwnershipGeneration   uint64
	RequireOwnershipGen   bool
	CardID                string
	RequireCardID         bool
	EID                   string
	RequireEID            bool
	AllowNonExclusiveTest bool
}

func (c *localReaderCoordinator) AuthorizeLocalCardOperation(
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	req localAuthzRequirements,
) (localAuthorizedSession, int, string) {
	if c == nil || c.modes == nil {
		return localAuthorizedSession{}, 503, "reader_mode_unavailable"
	}
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	return c.authorizeLocalCardOpLocked(caller, hasCaller, serviceSession, req)
}

func (c *localReaderCoordinator) authorizeLocalCardOpLocked(
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	req localAuthzRequirements,
) (localAuthorizedSession, int, string) {
	if c == nil || c.modes == nil {
		return localAuthorizedSession{}, 503, "reader_mode_unavailable"
	}
	if !hasCaller || (!caller.IsElevatedAdmin && !caller.HardwareControl) {
		return localAuthorizedSession{}, 403, "hardware_control_forbidden"
	}
	if serviceSession != "" && caller.ServiceSession != "" && caller.ServiceSession != serviceSession {
		return localAuthorizedSession{}, 403, "management_authorization_changed"
	}
	readerName := strings.TrimSpace(req.ReaderName)
	if readerName == "" {
		return localAuthorizedSession{}, 400, "invalid_reader_name"
	}
	_ = c.reconcileReaderLineageLocked(readerName)

	rec, err := c.modes.Record(readerName)
	if err != nil {
		return localAuthorizedSession{}, 503, "reader_mode_state_corrupt"
	}
	if rec.Mode != readerModeLocal {
		return localAuthorizedSession{}, 409, "reader_not_local"
	}
	if req.RequireOwnershipGen && req.OwnershipGeneration == 0 {
		return localAuthorizedSession{}, 400, "ownership_generation_required"
	}
	if req.OwnershipGeneration != 0 && req.OwnershipGeneration != rec.OwnershipGeneration {
		return localAuthorizedSession{}, 409, "ownership_generation_mismatch"
	}

	mgr := c.simManagerLocked()
	if mgr == nil {
		return localAuthorizedSession{}, 503, "reader_manager_unavailable"
	}
	sess, ok := mgr.FindSessionByReader(readerName)
	if !ok {
		return localAuthorizedSession{}, 409, "card_session_unavailable"
	}
	if sess.ReaderName != readerName {
		return localAuthorizedSession{}, 409, "reader_session_mismatch"
	}
	if !req.AllowNonExclusiveTest && !sess.Exclusive {
		return localAuthorizedSession{}, 409, "reader_exclusive_ownership_required"
	}
	if req.RequireSessionGen && strings.TrimSpace(req.SessionGeneration) == "" {
		return localAuthorizedSession{}, 400, "session_generation_required"
	}
	if strings.TrimSpace(req.SessionGeneration) != "" && sess.SessionGeneration != strings.TrimSpace(req.SessionGeneration) {
		return localAuthorizedSession{}, 409, "card_session_replaced"
	}
	if mgr.IsRefreshPending(sess.ReaderName) {
		return localAuthorizedSession{}, 409, "sim_session_refresh_pending"
	}
	if req.RequireCardID {
		wantCard := strings.TrimSpace(req.CardID)
		if wantCard == "" || sess.CardID == "" || sess.CardID != wantCard {
			return localAuthorizedSession{}, 409, "card_identity_mismatch"
		}
	} else if strings.TrimSpace(req.CardID) != "" && sess.CardID != "" && sess.CardID != strings.TrimSpace(req.CardID) {
		return localAuthorizedSession{}, 409, "card_identity_mismatch"
	}
	if req.RequireEID {
		wantEID := strings.TrimSpace(req.EID)
		eids := mgr.EIDsForReader(readerName)
		if wantEID == "" || !slices.Contains(eids, wantEID) {
			return localAuthorizedSession{}, 409, "euicc_identity_mismatch"
		}
	} else if strings.TrimSpace(req.EID) != "" {
		eids := mgr.EIDsForReader(readerName)
		if !slices.Contains(eids, strings.TrimSpace(req.EID)) {
			return localAuthorizedSession{}, 409, "euicc_identity_mismatch"
		}
	}
	return localAuthorizedSession{
		Manager: mgr,
		Record:  rec,
		Session: sess,
		Caller:  caller,
	}, 200, ""
}

// BeginShortSIMOp atomically validates hardware ownership and reserves a short
// card operation slot (SIM identity, AKA, PIN, read-only inventory) so mode
// switching and eSIM maintenance cannot interleave (B5).
func (c *localReaderCoordinator) BeginShortSIMOp(
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	req localAuthzRequirements,
) (localAuthorizedSession, func(), int, string) {
	if c == nil || c.modes == nil {
		return localAuthorizedSession{}, nil, 503, "reader_mode_unavailable"
	}
	readerName := strings.TrimSpace(req.ReaderName)
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	c.pruneCompletedAsyncMaintLocked(readerName)
	if c.switchingReaders[readerName] {
		return localAuthorizedSession{}, nil, 409, "reader_mode_switching"
	}
	if c.maintOwners[readerName] != "" {
		return localAuthorizedSession{}, nil, 409, "reader_maintenance_active"
	}
	authz, code, errCode := c.authorizeLocalCardOpLocked(caller, hasCaller, serviceSession, req)
	if errCode != "" {
		return localAuthorizedSession{}, nil, code, errCode
	}
	name := authz.Session.ReaderName
	c.shortOps[name]++
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.handoffMu.Lock()
			if c.shortOps[name] > 0 {
				c.shortOps[name]--
			}
			if c.shortOps[name] == 0 {
				delete(c.shortOps, name)
			}
			c.handoffMu.Unlock()
		})
	}
	return authz, release, 200, ""
}

// AcquireLocalCallLease atomically authorizes ownership, checks that no mode
// switch, eSIM maintenance, unresolved download, or unresolved deletion is
// active on the reader, and acquires the durable call lease under handoffMu (B5).
func (c *localReaderCoordinator) AcquireLocalCallLease(
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	req localAuthzRequirements,
	operationID, iccid string,
) (localCallLease, int, string) {
	if c == nil || c.modes == nil || c.leases == nil {
		return localCallLease{}, 503, "reader_mode_unavailable"
	}
	opID := strings.TrimSpace(operationID)
	if opID == "" {
		return localCallLease{}, 400, "invalid_call_lease_request"
	}
	readerName := strings.TrimSpace(req.ReaderName)
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	c.pruneCompletedAsyncMaintLocked(readerName)
	if c.switchingReaders[readerName] {
		return localCallLease{}, 409, "reader_mode_switching"
	}
	if c.maintOwners[readerName] != "" {
		return localCallLease{}, 409, "reader_maintenance_active"
	}
	// B5: Always require captured ICCID, non-zero OwnershipGeneration, AND
	// current PC/SC SessionGeneration before admitting a paid call lease.
	req.RequireOwnershipGen = true
	req.RequireSessionGen = true
	req.RequireCardID = true
	if strings.TrimSpace(req.CardID) == "" {
		req.CardID = strings.TrimSpace(iccid)
	}
	authz, code, errCode := c.authorizeLocalCardOpLocked(caller, hasCaller, serviceSession, req)
	if errCode != "" {
		return localCallLease{}, code, errCode
	}
	eids := authz.Manager.EIDsForReader(authz.Session.ReaderName)
	for _, eid := range eids {
		if unresolved, dlErr := authz.Manager.HasUnresolvedDownload(eid); dlErr != nil || unresolved {
			return localCallLease{}, 409, "euicc_download_unresolved"
		}
	}
	if c.esimDeletions != nil {
		if unresolvedDel, delErr := c.esimDeletions.HasUnresolvedForReaderOrEIDs(authz.Session.ReaderName, eids); delErr != nil {
			return localCallLease{}, 503, "esim_deletion_store_corrupt"
		} else if unresolvedDel {
			return localCallLease{}, 409, "esim_deletion_unresolved"
		}
	}
	lease, err := c.leases.Acquire(localCallLease{
		ReaderName:          authz.Session.ReaderName,
		ICCID:               firstNonEmptyString(authz.Session.CardID, strings.TrimSpace(iccid)),
		SessionGeneration:   authz.Session.SessionGeneration,
		OwnershipGeneration: strconv.FormatUint(authz.Record.OwnershipGeneration, 10),
		OperationID:         opID,
		CallerSID:           caller.UserSID,
		GrantRevision:       caller.GrantRevision,
		ServiceSession:      serviceSession,
	})
	if err != nil {
		if errors.Is(err, errLocalCallLeaseConflict) {
			return localCallLease{}, 409, "local_call_lease_conflict"
		}
		return localCallLease{}, 503, "local_call_lease_state_unavailable"
	}
	return lease, 200, ""
}

// BeginLocalMaintenance atomically reserves exclusive maintenance ownership on
// the reader under handoffMu after verifying no mode switch, competing
// maintenance, in-flight short SIM op, active/uncertain call lease, or
// unresolved download blocks admission (B5).
func (c *localReaderCoordinator) BeginLocalMaintenance(
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	req localAuthzRequirements,
	opKey string,
	checkUnresolvedDownload bool,
) (localAuthorizedSession, func(), int, string) {
	if c == nil || c.modes == nil || c.leases == nil {
		return localAuthorizedSession{}, nil, 503, "reader_mode_unavailable"
	}
	readerName := strings.TrimSpace(req.ReaderName)
	if strings.TrimSpace(opKey) == "" {
		opKey = newServiceSubOpID("maint")
	}
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	c.pruneCompletedAsyncMaintLocked(readerName)
	if c.switchingReaders[readerName] {
		return localAuthorizedSession{}, nil, 409, "reader_mode_switching"
	}
	// B5: Give every executing maintenance request a unique reservation token
	// and NEVER allow a concurrent duplicate request (even with the same opKey)
	// to enter or release another in-flight request's fence.
	if c.maintOwners[readerName] != "" {
		return localAuthorizedSession{}, nil, 409, "reader_maintenance_active"
	}
	if c.shortOps[readerName] > 0 {
		return localAuthorizedSession{}, nil, 409, "reader_busy"
	}
	authz, code, errCode := c.authorizeLocalCardOpLocked(caller, hasCaller, serviceSession, req)
	if errCode != "" {
		return localAuthorizedSession{}, nil, code, errCode
	}
	name := authz.Session.ReaderName
	if c.maintOwners[name] != "" {
		return localAuthorizedSession{}, nil, 409, "reader_maintenance_active"
	}
	if lease, busy, leaseErr := c.leases.Get(name); leaseErr != nil {
		return localAuthorizedSession{}, nil, 503, "local_call_lease_state_unavailable"
	} else if busy && (lease.State == "active" || lease.State == "uncertain") {
		return localAuthorizedSession{}, nil, 409, "local_call_lease_active_or_uncertain"
	}
	if checkUnresolvedDownload {
		checkEID := strings.TrimSpace(req.EID)
		if checkEID != "" {
			if unresolved, dlErr := authz.Manager.HasUnresolvedDownload(checkEID); dlErr != nil || unresolved {
				return localAuthorizedSession{}, nil, 409, "euicc_download_unresolved"
			}
		}
	}
	reservationToken := newServiceSubOpID("maint-tok")
	authz.MaintToken = reservationToken
	c.maintOwners[name] = reservationToken
	var once sync.Once
	release := func() {
		once.Do(func() {
			c.handoffMu.Lock()
			if c.maintOwners[name] == reservationToken {
				delete(c.maintOwners, name)
			}
			c.handoffMu.Unlock()
		})
	}
	return authz, release, 200, ""
}

// RetainAsyncDownloadMaintenance binds an active asynchronous eUICC download's
// maintenance fence to the reader until the download reaches a terminal
// resolved state (completed/failed/canceled), and records the reader/EID
// ownership mapping for post-refresh status queries (B5, H7).
func (c *localReaderCoordinator) RetainAsyncDownloadMaintenance(readerName string, ownershipGen uint64, eid, opID, fromOpKey string) {
	if c == nil || strings.TrimSpace(readerName) == "" || strings.TrimSpace(opID) == "" {
		return
	}
	c.handoffMu.Lock()
	c.downloadReaders[opID] = localDownloadBinding{
		ReaderName:          readerName,
		OwnershipGeneration: ownershipGen,
		EID:                 strings.TrimSpace(eid),
		OperationID:         strings.TrimSpace(opID),
	}
	if c.maintOwners[readerName] == fromOpKey || c.maintOwners[readerName] == "" {
		c.maintOwners[readerName] = "dl:" + strings.TrimSpace(opID)
	}
	c.handoffMu.Unlock()
}

// AuthorizeLocalDownloadStatus authorizes a read-only download status query
// bound to (ReaderName, OwnershipGeneration, EID, OperationID) without
// requiring the original PC/SC SessionGeneration to still be active (H7).
func (c *localReaderCoordinator) AuthorizeLocalDownloadStatus(
	caller localManagementCaller,
	hasCaller bool,
	serviceSession string,
	readerName string,
	ownershipGen uint64,
	eid, opID string,
) (*agentsim.Manager, string, int, string) {
	if c == nil || c.modes == nil {
		return nil, "", 503, "reader_mode_unavailable"
	}
	if !hasCaller || (!caller.IsElevatedAdmin && !caller.HardwareControl) {
		return nil, "", 403, "hardware_control_forbidden"
	}
	if serviceSession != "" && caller.ServiceSession != "" && caller.ServiceSession != serviceSession {
		return nil, "", 403, "management_authorization_changed"
	}
	readerName = strings.TrimSpace(readerName)
	eid = strings.TrimSpace(eid)
	opID = strings.TrimSpace(opID)
	if readerName == "" || eid == "" || opID == "" {
		return nil, "", 400, "invalid_esim_download_request"
	}
	if ownershipGen == 0 {
		return nil, "", 400, "ownership_generation_required"
	}
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	c.pruneCompletedAsyncMaintLocked(readerName)
	rec, err := c.modes.Record(readerName)
	if err != nil {
		return nil, "", 503, "reader_mode_state_corrupt"
	}
	if rec.Mode != readerModeLocal {
		return nil, "", 409, "reader_not_local"
	}
	if ownershipGen != rec.OwnershipGeneration {
		return nil, "", 409, "ownership_generation_mismatch"
	}
	mgr := c.simManagerLocked()
	if mgr == nil {
		return nil, "", 503, "reader_manager_unavailable"
	}
	sessionGen := ""
	if sess, ok := mgr.FindSessionByReader(readerName); ok {
		sessionGen = sess.SessionGeneration
	}
	bound, hasBinding := c.downloadReaders[opID]
	if hasBinding {
		if bound.ReaderName != readerName || bound.OwnershipGeneration != ownershipGen || bound.EID != eid {
			return nil, "", 409, "euicc_identity_mismatch"
		}
		return mgr, sessionGen, 200, ""
	}
	if eids := mgr.EIDsForReader(readerName); len(eids) > 0 && !slices.Contains(eids, eid) {
		return nil, "", 409, "euicc_identity_mismatch"
	}
	return mgr, sessionGen, 200, ""
}

// --- Process-wide registry binding running worker's coordinator to localManagementHandler ---

var activeLocalCoordinatorRegistry = struct {
	mu      sync.RWMutex
	byPath  map[string]*localReaderCoordinator
	current *localReaderCoordinator
}{byPath: map[string]*localReaderCoordinator{}}

func registerLocalReaderCoordinator(configPath string, coord *localReaderCoordinator) {
	activeLocalCoordinatorRegistry.mu.Lock()
	defer activeLocalCoordinatorRegistry.mu.Unlock()
	if coord == nil {
		return
	}
	if configPath != "" {
		activeLocalCoordinatorRegistry.byPath[configPath] = coord
	}
	activeLocalCoordinatorRegistry.current = coord
}

func lookupLocalReaderCoordinator(configPath string) *localReaderCoordinator {
	activeLocalCoordinatorRegistry.mu.RLock()
	defer activeLocalCoordinatorRegistry.mu.RUnlock()
	if configPath != "" {
		if found := activeLocalCoordinatorRegistry.byPath[configPath]; found != nil {
			return found
		}
	}
	return activeLocalCoordinatorRegistry.current
}
