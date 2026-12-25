package core

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// ReaderDetachJournal durably records Core's provider drain intent and the
// exact drained subset for every reader-detach operation until Core confirms
// the drain lease was released. A Core restart therefore never loses the
// knowledge that a line may still hold a persisted "reader-detach-<opID>"
// lease, so recovery keeps cleanup pending until that provider confirms
// release instead of trusting a transient provider_absent (H12).
type ReaderDetachJournal struct {
	mu      sync.Mutex
	path    string
	entries map[string]readerDetachJournalEntry
	// syncDir durably commits the rename; failure fails the write (tests inject).
	syncDir func(dir string) error
}

type readerDetachJournalEntry struct {
	AgentID          string            `json:"agent_id"`
	OperationID      string            `json:"operation_id"`
	LeaseID          string            `json:"lease_id"`
	CandidateLineIDs []string          `json:"candidate_line_ids"`
	DrainComplete    bool              `json:"drain_complete"`
	Drained          map[string]string `json:"drained,omitempty"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

type readerDetachJournalFile struct {
	Version int                        `json:"version"`
	Entries []readerDetachJournalEntry `json:"entries"`
}

const readerDetachJournalVersion = 1

// NewMemoryReaderDetachJournal returns a non-durable journal (tests and
// deployments without a state directory).
func NewMemoryReaderDetachJournal() *ReaderDetachJournal {
	return &ReaderDetachJournal{entries: map[string]readerDetachJournalEntry{}}
}

// OpenReaderDetachJournal loads (or creates on first write) a 0600 JSON
// journal at path. A corrupt journal fails closed.
func OpenReaderDetachJournal(path string) (*ReaderDetachJournal, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return nil, errors.New("reader detach journal path must be absolute")
	}
	journal := &ReaderDetachJournal{path: path, entries: map[string]readerDetachJournalEntry{}, syncDir: syncDirectory}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return journal, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read reader detach journal: %w", err)
	}
	var file readerDetachJournalFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil || dec.Decode(&struct{}{}) != io.EOF || file.Version != readerDetachJournalVersion {
		return nil, errors.New("reader detach journal is corrupt")
	}
	for _, entry := range file.Entries {
		if entry.AgentID == "" || entry.OperationID == "" || entry.LeaseID == "" {
			return nil, errors.New("reader detach journal is corrupt")
		}
		journal.entries[readerDetachJournalKey(entry.AgentID, entry.OperationID)] = entry
	}
	return journal, nil
}

func readerDetachJournalKey(agentID, operationID string) string {
	return agentID + "\x00" + operationID
}

func (j *ReaderDetachJournal) get(agentID, operationID string) (readerDetachJournalEntry, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	entry, ok := j.entries[readerDetachJournalKey(agentID, operationID)]
	return entry, ok
}

func (j *ReaderDetachJournal) hasPendingForAgentOrLines(agentID string, lineIDs map[string]struct{}) bool {
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, entry := range j.entries {
		if agentID != "" && entry.AgentID == agentID {
			return true
		}
		for _, id := range entry.CandidateLineIDs {
			if _, match := lineIDs[id]; match {
				return true
			}
		}
		for id := range entry.Drained {
			if _, match := lineIDs[id]; match {
				return true
			}
		}
	}
	return false
}

func (j *ReaderDetachJournal) put(entry readerDetachJournalEntry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := readerDetachJournalKey(entry.AgentID, entry.OperationID)
	previous, had := j.entries[key]
	j.entries[key] = entry
	if err := j.persistLocked(); err != nil {
		if had {
			j.entries[key] = previous
		} else {
			delete(j.entries, key)
		}
		return err
	}
	return nil
}

func (j *ReaderDetachJournal) remove(agentID, operationID string) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := readerDetachJournalKey(agentID, operationID)
	previous, had := j.entries[key]
	if !had {
		return nil
	}
	delete(j.entries, key)
	if err := j.persistLocked(); err != nil {
		j.entries[key] = previous
		return err
	}
	return nil
}

func (j *ReaderDetachJournal) persistLocked() error {
	if j.path == "" {
		return nil
	}
	file := readerDetachJournalFile{Version: readerDetachJournalVersion, Entries: make([]readerDetachJournalEntry, 0, len(j.entries))}
	keys := make([]string, 0, len(j.entries))
	for key := range j.entries {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		file.Entries = append(file.Entries, j.entries[key])
	}
	raw, err := json.Marshal(file)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(j.path), ".reader-detach-journal-*")
	if err != nil {
		return fmt.Errorf("persist reader detach journal: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, j.path); err != nil {
		return fmt.Errorf("persist reader detach journal: %w", err)
	}
	syncDir := j.syncDir
	if syncDir == nil {
		syncDir = syncDirectory
	}
	// The rename is durable only once the parent directory is synced; until
	// then the write is not committed and no drain may be dispatched.
	if err := syncDir(filepath.Dir(j.path)); err != nil {
		return fmt.Errorf("persist reader detach journal: sync directory: %w", err)
	}
	return nil
}

func syncDirectory(dir string) error {
	handle, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := handle.Sync()
	closeErr := handle.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

// WithReaderDetachJournal installs the durable reader-detach drain journal.
func WithReaderDetachJournal(journal *ReaderDetachJournal) Option {
	return func(server *Server) { server.readerDetachJournal = journal }
}

func (s *Server) detachJournal() *ReaderDetachJournal {
	return s.readerDetachJournal
}
