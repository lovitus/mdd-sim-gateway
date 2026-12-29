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
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

const (
	maxLocalJournalMessages = 400
	maxLocalJournalCalls    = 200
)

type localSMSIntent struct {
	OperationID       string    `json:"operation_id"`
	ComposeOpID       string    `json:"compose_op_id,omitempty"`
	Source            string    `json:"source"`
	ReaderName        string    `json:"reader_name"`
	LineID            string    `json:"line_id"`
	ICCID             string    `json:"iccid"`
	SessionGeneration string    `json:"session_generation"`
	Recipient         string    `json:"recipient"`
	BodySHA256        string    `json:"body_sha256"`
	State             string    `json:"state"` // "dispatched_uncertain" | "submitted" | "failed"
	PartsSubmitted    int       `json:"parts_submitted,omitempty"`
	PartsTotal        int       `json:"parts_total,omitempty"`
	Error             string    `json:"error,omitempty"`
	CreatedAt         time.Time `json:"created_at"`
	UpdatedAt         time.Time `json:"updated_at"`
}

type localCommsJournalState struct {
	SchemaVersion int                       `json:"schema_version"`
	Messages      []providermessages.Record `json:"messages,omitempty"`
	Calls         []callhistory.Record      `json:"calls,omitempty"`
	CallCards     map[string]string         `json:"call_cards,omitempty"`
	SMSIntents    []localSMSIntent          `json:"sms_intents,omitempty"`
}

// dpapiLocalJournalsStore persists client-local VoWiFi call & SMS history
// encrypted under the current interactive Windows user's SID via DPAPI
// (%APPDATA%\MDD\local-comms-journal.dpapi). Fails closed on corrupt/unreadable files.
type dpapiLocalJournalsStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)

	mu            sync.Mutex
	loaded        bool
	unreadableErr error
	state         localCommsJournalState
	lastCanonical string
}

func defaultDPAPILocalJournalsStore() *dpapiLocalJournalsStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &dpapiLocalJournalsStore{
			loaded:        true,
			unreadableErr: fmt.Errorf("local comms journal config directory unavailable: %v", err),
		}
	}
	return newDPAPILocalJournalsStore(
		filepath.Join(baseDir, "MDD", "local-comms-journal.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func defaultDPAPIHostedInboundOutboxStore() *hostedInboundOutboxStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &hostedInboundOutboxStore{
			loaded:        true,
			unreadableErr: fmt.Errorf("hosted inbound outbox config directory unavailable: %v", err),
		}
	}
	return newHostedInboundOutboxStore(
		filepath.Join(baseDir, "MDD", "hosted-inbound-outbox.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func defaultDPAPIHostedOperationStore() *hostedOperationJournalStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &hostedOperationJournalStore{
			loaded:        true,
			unreadableErr: fmt.Errorf("hosted operation store config directory unavailable: %v", err),
		}
	}
	return newHostedOperationJournalStore(
		filepath.Join(baseDir, "MDD", "hosted-sms-ops.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func newDPAPILocalJournalsStore(path string, protect, unprotect func([]byte) ([]byte, error)) *dpapiLocalJournalsStore {
	return &dpapiLocalJournalsStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		state:     localCommsJournalState{SchemaVersion: 1},
	}
}

func (s *dpapiLocalJournalsStore) ensureLoadedLocked() error {
	if s.loaded {
		return s.unreadableErr
	}
	if s.path == "" {
		s.unreadableErr = errors.New("local comms journal path unavailable")
		s.loaded = true
		return s.unreadableErr
	}
	rawFile, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.state = localCommsJournalState{SchemaVersion: 1}
			raw, _ := json.Marshal(s.state)
			s.lastCanonical = string(raw)
			s.loaded = true
			return nil
		}
		s.unreadableErr = fmt.Errorf("read local comms journal failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
	if err != nil {
		s.unreadableErr = fmt.Errorf("decode local comms journal DPAPI envelope failed: %w", err)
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
		s.unreadableErr = fmt.Errorf("decrypt local comms journal DPAPI failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	defer clear(plain)

	var loaded localCommsJournalState
	if err := json.Unmarshal(plain, &loaded); err != nil {
		s.unreadableErr = fmt.Errorf("parse local comms journal JSON failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	if loaded.SchemaVersion == 0 {
		loaded.SchemaVersion = 1
	}
	// Mark any leftover open (non-terminal) call rows from a prior process exit
	// as interrupted while preserving AnsweredAt and without inventing EndedAt.
	for i := range loaded.Calls {
		if loaded.Calls[i].EndedAt != nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(loaded.Calls[i].Status)) {
		case "answered", "active", "in_call", "connected", "dialing", "dialing_intent", "answering_intent", "ringing", "ending":
			loaded.Calls[i].Status = "interrupted"
		}
	}
	canonical, _ := json.Marshal(loaded)
	s.state = loaded
	s.lastCanonical = string(canonical)
	s.loaded = true
	return nil
}

func (s *dpapiLocalJournalsStore) commitLocked() error {
	if s.unreadableErr != nil {
		return fmt.Errorf("refusing to overwrite unreadable local comms journal: %w", s.unreadableErr)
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

func (s *dpapiLocalJournalsStore) Snapshot() ([]providermessages.Record, []callhistory.Record, error) {
	if s == nil {
		return nil, nil, errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, nil, err
	}
	return append([]providermessages.Record(nil), s.state.Messages...),
		append([]callhistory.Record(nil), s.state.Calls...), nil
}

func (s *dpapiLocalJournalsStore) CallCardsSnapshot() map[string]string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil
	}
	if len(s.state.CallCards) == 0 {
		return nil
	}
	out := make(map[string]string, len(s.state.CallCards))
	for k, v := range s.state.CallCards {
		out[k] = v
	}
	return out
}

func cloneJournalState(st localCommsJournalState) localCommsJournalState {
	var callCards map[string]string
	if len(st.CallCards) > 0 {
		callCards = make(map[string]string, len(st.CallCards))
		for k, v := range st.CallCards {
			callCards[k] = v
		}
	}
	return localCommsJournalState{
		SchemaVersion: st.SchemaVersion,
		Messages:      append([]providermessages.Record(nil), st.Messages...),
		Calls:         append([]callhistory.Record(nil), st.Calls...),
		CallCards:     callCards,
		SMSIntents:    append([]localSMSIntent(nil), st.SMSIntents...),
	}
}

func (s *dpapiLocalJournalsStore) applyMessageLocked(rec providermessages.Record) {
	if rec.ObservedAt.IsZero() {
		rec.ObservedAt = time.Now().UTC()
	}
	replaced := false
	for i := range s.state.Messages {
		if (rec.EventID != "" && s.state.Messages[i].EventID == rec.EventID) ||
			(rec.MessageID != "" && s.state.Messages[i].MessageID == rec.MessageID && s.state.Messages[i].Kind == rec.Kind) {
			s.state.Messages[i] = rec
			replaced = true
			break
		}
	}
	if !replaced {
		s.state.Messages = append(s.state.Messages, rec)
	}
	s.state.Messages = sortMessagesDesc(s.state.Messages)
	if len(s.state.Messages) > maxLocalJournalMessages {
		s.state.Messages = s.state.Messages[:maxLocalJournalMessages]
	}
}

func (s *dpapiLocalJournalsStore) applySMSIntentLocked(intent localSMSIntent) {
	now := time.Now().UTC()
	if intent.CreatedAt.IsZero() {
		intent.CreatedAt = now
	}
	intent.UpdatedAt = now
	replaced := false
	for i := range s.state.SMSIntents {
		if s.state.SMSIntents[i].OperationID == intent.OperationID {
			if !s.state.SMSIntents[i].CreatedAt.IsZero() {
				intent.CreatedAt = s.state.SMSIntents[i].CreatedAt
			}
			s.state.SMSIntents[i] = intent
			replaced = true
			break
		}
	}
	if !replaced {
		s.state.SMSIntents = append(s.state.SMSIntents, intent)
	}
	// B3: Keep ALL unresolved (dispatched_uncertain) paid SMS intents outside
	// terminal-history recency eviction so later sends can never push unresolved
	// intents out of duplicate-confirmation protection!
	unresolved := make([]localSMSIntent, 0)
	terminal := make([]localSMSIntent, 0, len(s.state.SMSIntents))
	for _, it := range s.state.SMSIntents {
		if it.State == "dispatched_uncertain" {
			unresolved = append(unresolved, it)
		} else {
			terminal = append(terminal, it)
		}
	}
	sort.Slice(unresolved, func(i, j int) bool {
		return unresolved[i].UpdatedAt.After(unresolved[j].UpdatedAt)
	})
	sort.Slice(terminal, func(i, j int) bool {
		return terminal[i].UpdatedAt.After(terminal[j].UpdatedAt)
	})
	if len(terminal) > maxLocalJournalMessages {
		terminal = terminal[:maxLocalJournalMessages]
	}
	s.state.SMSIntents = append(unresolved, terminal...)
}

func (s *dpapiLocalJournalsStore) UpsertMessage(rec providermessages.Record) error {
	if s == nil {
		return errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	prev := cloneJournalState(s.state)
	s.applyMessageLocked(rec)
	if err := s.commitLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

func (s *dpapiLocalJournalsStore) UpdateMessageDelivery(messageID, state, detail string) error {
	if s == nil || strings.TrimSpace(messageID) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	changed := false
	for i := range s.state.Messages {
		if s.state.Messages[i].MessageID == messageID && s.state.Messages[i].Kind == providermessages.KindSubmitted {
			if strings.TrimSpace(state) != "" {
				s.state.Messages[i].State = state
			}
			if strings.TrimSpace(detail) != "" {
				s.state.Messages[i].Error = detail
			}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.commitLocked()
}

func (s *dpapiLocalJournalsStore) UpsertCall(rec callhistory.Record) error {
	return s.UpsertCallWithCard(rec, "")
}

func (s *dpapiLocalJournalsStore) UpsertCallWithCard(rec callhistory.Record, cardID string) error {
	if s == nil {
		return errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	if rec.StartedAt.IsZero() {
		rec.StartedAt = time.Now().UTC()
	}
	replaced := false
	for i := range s.state.Calls {
		if (rec.ID != "" && s.state.Calls[i].ID == rec.ID) ||
			(rec.CallID != "" && s.state.Calls[i].CallID == rec.CallID) {
			existing := s.state.Calls[i]
			// Never let a late non-terminal write (e.g. Dial/Answer writing "answered"
			// after call_ended already committed) overwrite a terminal row or clear EndedAt.
			if existing.EndedAt != nil && rec.EndedAt == nil {
				if existing.AnsweredAt == nil && rec.AnsweredAt != nil {
					t := *rec.AnsweredAt
					existing.AnsweredAt = &t
				}
				s.state.Calls[i] = existing
			} else {
				if rec.AnsweredAt == nil && existing.AnsweredAt != nil {
					t := *existing.AnsweredAt
					rec.AnsweredAt = &t
				}
				s.state.Calls[i] = rec
			}
			replaced = true
			break
		}
	}
	if !replaced {
		s.state.Calls = append(s.state.Calls, rec)
	}
	if cid := strings.TrimSpace(cardID); cid != "" {
		if s.state.CallCards == nil {
			s.state.CallCards = make(map[string]string)
		}
		if strings.TrimSpace(rec.CallID) != "" {
			s.state.CallCards[strings.TrimSpace(rec.CallID)] = cid
		}
		if strings.TrimSpace(rec.ID) != "" {
			s.state.CallCards[strings.TrimSpace(rec.ID)] = cid
		}
	}
	sort.Slice(s.state.Calls, func(i, j int) bool {
		if !s.state.Calls[i].StartedAt.Equal(s.state.Calls[j].StartedAt) {
			return s.state.Calls[i].StartedAt.After(s.state.Calls[j].StartedAt)
		}
		return s.state.Calls[i].ID > s.state.Calls[j].ID
	})
	if len(s.state.Calls) > maxLocalJournalCalls {
		s.state.Calls = s.state.Calls[:maxLocalJournalCalls]
		if len(s.state.CallCards) > 0 {
			liveKeys := make(map[string]struct{}, len(s.state.Calls)*2)
			for _, c := range s.state.Calls {
				if strings.TrimSpace(c.CallID) != "" {
					liveKeys[strings.TrimSpace(c.CallID)] = struct{}{}
				}
				if strings.TrimSpace(c.ID) != "" {
					liveKeys[strings.TrimSpace(c.ID)] = struct{}{}
				}
			}
			for k := range s.state.CallCards {
				if _, ok := liveKeys[k]; !ok {
					delete(s.state.CallCards, k)
				}
			}
		}
	}
	return s.commitLocked()
}

func (s *dpapiLocalJournalsStore) UpsertSMSIntent(intent localSMSIntent) error {
	if s == nil {
		return errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	prev := cloneJournalState(s.state)
	s.applySMSIntentLocked(intent)
	if err := s.commitLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

// UpsertSMSIntentAndMessage atomically commits both the SMS intent transition
// and its corresponding message record in a single DPAPI write, rolling back
// in-memory state if persistence fails.
func (s *dpapiLocalJournalsStore) UpsertSMSIntentAndMessage(intent localSMSIntent, rec providermessages.Record) error {
	if s == nil {
		return errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	prev := cloneJournalState(s.state)
	s.applySMSIntentLocked(intent)
	s.applyMessageLocked(rec)
	if err := s.commitLocked(); err != nil {
		s.state = prev
		return err
	}
	return nil
}

func (s *dpapiLocalJournalsStore) FindSMSIntentByComposeID(composeOpID string) (*localSMSIntent, error) {
	if s == nil {
		return nil, errors.New("local comms journal store unavailable")
	}
	composeOpID = strings.TrimSpace(composeOpID)
	if composeOpID == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	for i := range s.state.SMSIntents {
		it := s.state.SMSIntents[i]
		if it.ComposeOpID == composeOpID && (it.State == "submitted" || it.State == "dispatched_uncertain") {
			cp := it
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *dpapiLocalJournalsStore) FindUncertainSMSIntent(lineID, iccid, recipient, bodySHA256 string) (*localSMSIntent, error) {
	if s == nil {
		return nil, errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	iccid = strings.TrimSpace(iccid)
	lineID = strings.TrimSpace(lineID)
	recipient = strings.TrimSpace(recipient)
	if norm, err := normalizeDialTarget(recipient); err == nil && norm != "" {
		recipient = norm
	}
	bodySHA256 = strings.TrimSpace(bodySHA256)
	for i := range s.state.SMSIntents {
		it := s.state.SMSIntents[i]
		if it.State != "dispatched_uncertain" {
			continue
		}
		// B3: Match duplicates by stable SIM identity (ICCID) across readers so
		// moving the same SIM to a different reader cannot bypass confirmation;
		// fall back to LineID only when SIM ICCID provenance is absent.
		if iccid != "" && strings.TrimSpace(it.ICCID) != "" {
			if strings.TrimSpace(it.ICCID) != iccid {
				continue
			}
		} else if lineID != "" && it.LineID != lineID {
			continue
		}
		if recipient != "" {
			storedRecv := strings.TrimSpace(it.Recipient)
			if norm, err := normalizeDialTarget(storedRecv); err == nil && norm != "" {
				storedRecv = norm
			}
			if storedRecv != recipient {
				continue
			}
		}
		if bodySHA256 != "" && it.BodySHA256 != bodySHA256 {
			continue
		}
		cp := it
		return &cp, nil
	}
	return nil, nil
}

func (s *dpapiLocalJournalsStore) UncertainSMSIntents() ([]localSMSIntent, error) {
	if s == nil {
		return nil, errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	var out []localSMSIntent
	for _, it := range s.state.SMSIntents {
		if it.State == "dispatched_uncertain" {
			out = append(out, it)
		}
	}
	return out, nil
}

func (s *dpapiLocalJournalsStore) DeleteMessages(eventIDs []string, lineID, transport, peer string, allThread bool) (int, error) {
	if s == nil {
		return 0, errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return 0, err
	}
	idSet := make(map[string]bool, len(eventIDs))
	for _, id := range eventIDs {
		idSet[strings.TrimSpace(id)] = true
	}
	kept := make([]providermessages.Record, 0, len(s.state.Messages))
	deleted := 0
	for _, m := range s.state.Messages {
		if len(idSet) > 0 && idSet[m.EventID] {
			deleted++
			continue
		}
		if allThread && m.LineID == lineID &&
			(transport == "" || m.Transport == transport) &&
			(peer == "" || m.Sender == peer || m.Recipient == peer) {
			deleted++
			continue
		}
		kept = append(kept, m)
	}
	if deleted == 0 {
		return 0, nil
	}
	s.state.Messages = kept
	return deleted, s.commitLocked()
}

func (s *dpapiLocalJournalsStore) DeleteCalls(ids []string, lineID string, allLine bool) (int, error) {
	if s == nil {
		return 0, errors.New("local comms journal store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return 0, err
	}
	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[strings.TrimSpace(id)] = true
	}
	kept := make([]callhistory.Record, 0, len(s.state.Calls))
	deleted := 0
	for _, c := range s.state.Calls {
		if !allLine && (idSet[c.ID] || (c.CallID != "" && idSet[c.CallID])) {
			deleted++
			continue
		}
		if allLine && (lineID == "" || c.LineID == lineID) {
			deleted++
			continue
		}
		kept = append(kept, c)
	}
	if deleted == 0 {
		return 0, nil
	}
	s.state.Calls = kept
	if len(s.state.CallCards) > 0 {
		liveKeys := make(map[string]struct{}, len(kept)*2)
		for _, c := range kept {
			if strings.TrimSpace(c.CallID) != "" {
				liveKeys[strings.TrimSpace(c.CallID)] = struct{}{}
			}
			if strings.TrimSpace(c.ID) != "" {
				liveKeys[strings.TrimSpace(c.ID)] = struct{}{}
			}
		}
		for k := range s.state.CallCards {
			if _, ok := liveKeys[k]; !ok {
				delete(s.state.CallCards, k)
			}
		}
		if len(s.state.CallCards) == 0 {
			s.state.CallCards = nil
		}
	}
	return deleted, s.commitLocked()
}
