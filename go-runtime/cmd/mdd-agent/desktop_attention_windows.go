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
)

const (
	maxAttentionUnreadItems = 200
	maxAttentionTrackedIDs  = 600
)

type unreadAttentionState struct {
	SchemaVersion       int                 `json:"schema_version"`
	UnreadSMS           map[string]string   `json:"unread_sms,omitempty"` // event_id -> thread_key
	UnreadSMSOrder      []string            `json:"unread_sms_order,omitempty"`
	UnreadMissed        map[string]struct{} `json:"unread_missed,omitempty"` // call_event_id -> {}
	UnreadMissedOrder   []string            `json:"unread_missed_order,omitempty"`
	UnreadCombinedOrder []string            `json:"unread_combined_order,omitempty"` // "sms:<id>" | "missed:<id>" (M5 single 200 cap)
	UnreadTimestamps    map[string]int64    `json:"unread_timestamps,omitempty"`     // "sms:<id>" | "missed:<id>" -> UnixNano UTC
	SeenSMS             []string            `json:"seen_sms,omitempty"`
	SeenMissed          []string            `json:"seen_missed,omitempty"`
}

// dpapiAttentionStore persists unread SMS and unread missed-call attention sets
// encrypted under the interactive Windows user's SID via DPAPI
// (%APPDATA%\MDD\unread-attention.dpapi). It performs per-source baseline
// seeding so initial snapshots never create phantom unread counts, supports
// per-thread SMS clearing, and fails closed on corrupt or unwritable DPAPI state.
type dpapiAttentionStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)

	mu                sync.Mutex
	loaded            bool
	unreadableErr     error
	lastWriteErr      error
	state             unreadAttentionState
	seenSMSSet        map[string]struct{}
	seenMissedSet     map[string]struct{}
	seededSources     map[string]bool
	ringingKeys       map[string]incomingCallItem // active ringing calls for ringing -> missed transition
	lastCanonical     string
	timestampResolver func(entryKey string) (time.Time, bool)
}

func defaultDPAPIAttentionStore() *dpapiAttentionStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &dpapiAttentionStore{
			loaded:        true,
			unreadableErr: fmt.Errorf("unread attention config directory unavailable: %v", err),
			seenSMSSet:    make(map[string]struct{}),
			seenMissedSet: make(map[string]struct{}),
			seededSources: make(map[string]bool),
			ringingKeys:   make(map[string]incomingCallItem),
		}
	}
	return newDPAPIAttentionStore(
		filepath.Join(baseDir, "MDD", "unread-attention.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func newDPAPIAttentionStore(path string, protect, unprotect func([]byte) ([]byte, error)) *dpapiAttentionStore {
	return &dpapiAttentionStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		state: unreadAttentionState{
			SchemaVersion:    1,
			UnreadSMS:        make(map[string]string),
			UnreadMissed:     make(map[string]struct{}),
			UnreadTimestamps: make(map[string]int64),
		},
		seenSMSSet:    make(map[string]struct{}),
		seenMissedSet: make(map[string]struct{}),
		seededSources: make(map[string]bool),
		ringingKeys:   make(map[string]incomingCallItem),
	}
}

// SetTimestampResolver registers an optional lookup function used when
// migrating legacy v1 unread attention files (which lacked UnreadCombinedOrder)
// so chronology is reconstructed from persisted event timestamps before
// enforcing the combined 200-item cap (M5).
func (s *dpapiAttentionStore) SetTimestampResolver(fn func(entryKey string) (time.Time, bool)) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.timestampResolver = fn
	s.mu.Unlock()
}

// HealthError reports whether the DPAPI attention store is currently unreadable
// or failed its latest durable write so callers surface visible error UI and
// refuse to claim synchronized or cleared counts.
func (s *dpapiAttentionStore) HealthError() error {
	if s == nil {
		return errors.New("unread attention store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ensureLoadedLocked()
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	return s.lastWriteErr
}

func (s *dpapiAttentionStore) ensureLoadedLocked() error {
	if s.loaded {
		return s.unreadableErr
	}
	if s.path == "" {
		s.unreadableErr = errors.New("unread attention store path unavailable")
		s.loaded = true
		return s.unreadableErr
	}
	rawFile, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.state = unreadAttentionState{
				SchemaVersion:    1,
				UnreadSMS:        make(map[string]string),
				UnreadMissed:     make(map[string]struct{}),
				UnreadTimestamps: make(map[string]int64),
			}
			raw, _ := json.Marshal(s.state)
			s.lastCanonical = string(raw)
			s.loaded = true
			return nil
		}
		s.unreadableErr = fmt.Errorf("read unread attention store failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
	if err != nil {
		s.unreadableErr = fmt.Errorf("decode unread attention DPAPI envelope failed: %w", err)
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
		s.unreadableErr = fmt.Errorf("decrypt unread attention DPAPI failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	defer clear(plain)

	var loaded unreadAttentionState
	if err := json.Unmarshal(plain, &loaded); err != nil {
		s.unreadableErr = fmt.Errorf("parse unread attention JSON failed: %w", err)
		s.loaded = true
		return s.unreadableErr
	}
	if loaded.SchemaVersion == 0 {
		loaded.SchemaVersion = 1
	}
	if loaded.UnreadSMS == nil {
		loaded.UnreadSMS = make(map[string]string)
	}
	if loaded.UnreadMissed == nil {
		loaded.UnreadMissed = make(map[string]struct{})
	}
	if loaded.UnreadTimestamps == nil {
		loaded.UnreadTimestamps = make(map[string]int64)
	}
	normalizeUnreadOrdersWithResolver(&loaded, s.timestampResolver)
	s.seenSMSSet = make(map[string]struct{}, len(loaded.SeenSMS))
	for _, id := range loaded.SeenSMS {
		s.seenSMSSet[id] = struct{}{}
	}
	s.seenMissedSet = make(map[string]struct{}, len(loaded.SeenMissed))
	for _, id := range loaded.SeenMissed {
		s.seenMissedSet[id] = struct{}{}
	}
	canonical, _ := json.Marshal(loaded)
	s.state = loaded
	s.lastCanonical = string(canonical)
	s.loaded = true
	return nil
}

func normalizeUnreadOrders(st *unreadAttentionState) {
	normalizeUnreadOrdersWithResolver(st, nil)
}

func normalizeUnreadOrdersWithResolver(st *unreadAttentionState, resolveFn func(entryKey string) (time.Time, bool)) {
	if st == nil {
		return
	}
	if st.UnreadTimestamps == nil {
		st.UnreadTimestamps = make(map[string]int64)
	}
	// M5: Enforce ONE single oldest-first cap (maxAttentionUnreadItems = 200)
	// across BOTH unread SMS and missed calls together, keeping thread indexes
	// and legacy order slices consistent.
	seenCombined := make(map[string]struct{}, len(st.UnreadSMS)+len(st.UnreadMissed))
	combined := make([]string, 0, len(st.UnreadSMS)+len(st.UnreadMissed))
	appendCombined := func(entry string) {
		if strings.HasPrefix(entry, "sms:") {
			id := strings.TrimPrefix(entry, "sms:")
			if _, ok := st.UnreadSMS[id]; !ok {
				return
			}
		} else if strings.HasPrefix(entry, "missed:") {
			id := strings.TrimPrefix(entry, "missed:")
			if _, ok := st.UnreadMissed[id]; !ok {
				return
			}
		} else {
			return
		}
		if _, dup := seenCombined[entry]; dup {
			return
		}
		seenCombined[entry] = struct{}{}
		combined = append(combined, entry)
	}

	if len(st.UnreadCombinedOrder) == 0 && (len(st.UnreadSMS) > 0 || len(st.UnreadMissed) > 0) {
		// M5: Legacy v1 migration when UnreadCombinedOrder is absent.
		// Reconstruct oldest-first chronology from persisted timestamps when
		// available (UnreadTimestamps or resolveFn). When timestamps are absent,
		// apply an explicit tail-rank rule (highest tailRank = oldest first,
		// tailRank == 0 = newest tail of each legacy queue) so newer SMS and
		// missed calls survive eviction fairly rather than evicting all SMS first.
		buildLegacyQueue := func(order []string, exists func(string) bool, keys []string) []string {
			seen := make(map[string]struct{}, len(keys))
			q := make([]string, 0, len(keys))
			for _, id := range order {
				if !exists(id) {
					continue
				}
				if _, dup := seen[id]; dup {
					continue
				}
				seen[id] = struct{}{}
				q = append(q, id)
			}
			var extras []string
			for _, id := range keys {
				if _, ok := seen[id]; !ok {
					extras = append(extras, id)
				}
			}
			sort.Strings(extras)
			return append(q, extras...)
		}
		smsKeys := make([]string, 0, len(st.UnreadSMS))
		for id := range st.UnreadSMS {
			smsKeys = append(smsKeys, id)
		}
		missedKeys := make([]string, 0, len(st.UnreadMissed))
		for id := range st.UnreadMissed {
			missedKeys = append(missedKeys, id)
		}
		smsQueue := buildLegacyQueue(st.UnreadSMSOrder, func(id string) bool { _, ok := st.UnreadSMS[id]; return ok }, smsKeys)
		missedQueue := buildLegacyQueue(st.UnreadMissedOrder, func(id string) bool { _, ok := st.UnreadMissed[id]; return ok }, missedKeys)

		type legacyUnreadItem struct {
			entry    string
			kind     string
			tailRank int
			ts       int64
			hasTS    bool
		}
		items := make([]legacyUnreadItem, 0, len(smsQueue)+len(missedQueue))
		resolveTS := func(entry string) (int64, bool) {
			if ts := st.UnreadTimestamps[entry]; ts > 0 {
				return ts, true
			}
			if resolveFn != nil {
				if t, ok := resolveFn(entry); ok && !t.IsZero() {
					ns := t.UTC().UnixNano()
					if ns > 0 {
						st.UnreadTimestamps[entry] = ns
						return ns, true
					}
				}
			}
			return 0, false
		}
		for i, id := range smsQueue {
			entry := "sms:" + id
			ts, hasTS := resolveTS(entry)
			items = append(items, legacyUnreadItem{
				entry:    entry,
				kind:     "sms",
				tailRank: len(smsQueue) - 1 - i,
				ts:       ts,
				hasTS:    hasTS,
			})
		}
		for i, id := range missedQueue {
			entry := "missed:" + id
			ts, hasTS := resolveTS(entry)
			items = append(items, legacyUnreadItem{
				entry:    entry,
				kind:     "missed",
				tailRank: len(missedQueue) - 1 - i,
				ts:       ts,
				hasTS:    hasTS,
			})
		}
		sort.SliceStable(items, func(i, j int) bool {
			a, b := items[i], items[j]
			if a.hasTS && b.hasTS {
				if a.ts != b.ts {
					return a.ts < b.ts
				}
			} else if a.hasTS != b.hasTS {
				// Untimestamped legacy entries evict before entries with known timestamps.
				return !a.hasTS
			}
			if a.tailRank != b.tailRank {
				return a.tailRank > b.tailRank
			}
			if a.kind != b.kind {
				return a.kind < b.kind // "missed" before "sms"
			}
			return a.entry < b.entry
		})
		for _, it := range items {
			appendCombined(it.entry)
		}
	} else {
		for _, entry := range st.UnreadCombinedOrder {
			appendCombined(entry)
		}
		for _, id := range st.UnreadSMSOrder {
			appendCombined("sms:" + id)
		}
		for _, id := range st.UnreadMissedOrder {
			appendCombined("missed:" + id)
		}
		var extraSMS []string
		for id := range st.UnreadSMS {
			if _, ok := seenCombined["sms:"+id]; !ok {
				extraSMS = append(extraSMS, id)
			}
		}
		sort.Strings(extraSMS)
		for _, id := range extraSMS {
			appendCombined("sms:" + id)
		}
		var extraMissed []string
		for id := range st.UnreadMissed {
			if _, ok := seenCombined["missed:"+id]; !ok {
				extraMissed = append(extraMissed, id)
			}
		}
		sort.Strings(extraMissed)
		for _, id := range extraMissed {
			appendCombined("missed:" + id)
		}
	}

	for len(combined) > maxAttentionUnreadItems {
		evict := combined[0]
		combined = combined[1:]
		delete(st.UnreadTimestamps, evict)
		if strings.HasPrefix(evict, "sms:") {
			delete(st.UnreadSMS, strings.TrimPrefix(evict, "sms:"))
		} else if strings.HasPrefix(evict, "missed:") {
			delete(st.UnreadMissed, strings.TrimPrefix(evict, "missed:"))
		}
	}
	st.UnreadCombinedOrder = combined

	surviving := make(map[string]struct{}, len(combined))
	smsOrder := make([]string, 0, len(st.UnreadSMS))
	missedOrder := make([]string, 0, len(st.UnreadMissed))
	for _, entry := range combined {
		surviving[entry] = struct{}{}
		if strings.HasPrefix(entry, "sms:") {
			smsOrder = append(smsOrder, strings.TrimPrefix(entry, "sms:"))
		} else if strings.HasPrefix(entry, "missed:") {
			missedOrder = append(missedOrder, strings.TrimPrefix(entry, "missed:"))
		}
	}
	for k := range st.UnreadTimestamps {
		if _, ok := surviving[k]; !ok {
			delete(st.UnreadTimestamps, k)
		}
	}
	st.UnreadSMSOrder = smsOrder
	st.UnreadMissedOrder = missedOrder
}

func cloneUnreadAttentionState(src unreadAttentionState) unreadAttentionState {
	dst := unreadAttentionState{
		SchemaVersion:       src.SchemaVersion,
		UnreadSMS:           make(map[string]string, len(src.UnreadSMS)),
		UnreadSMSOrder:      append([]string(nil), src.UnreadSMSOrder...),
		UnreadMissed:        make(map[string]struct{}, len(src.UnreadMissed)),
		UnreadMissedOrder:   append([]string(nil), src.UnreadMissedOrder...),
		UnreadCombinedOrder: append([]string(nil), src.UnreadCombinedOrder...),
		UnreadTimestamps:    make(map[string]int64, len(src.UnreadTimestamps)),
		SeenSMS:             append([]string(nil), src.SeenSMS...),
		SeenMissed:          append([]string(nil), src.SeenMissed...),
	}
	for k, v := range src.UnreadSMS {
		dst.UnreadSMS[k] = v
	}
	for k := range src.UnreadMissed {
		dst.UnreadMissed[k] = struct{}{}
	}
	for k, v := range src.UnreadTimestamps {
		dst.UnreadTimestamps[k] = v
	}
	return dst
}

func (s *dpapiAttentionStore) persistStateLocked(next unreadAttentionState) error {
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	raw, err := json.Marshal(next)
	if err != nil {
		s.lastWriteErr = err
		return err
	}
	canonical := string(raw)
	if s.loaded && s.lastWriteErr == nil && canonical == s.lastCanonical {
		clear(raw)
		return nil
	}
	if s.protect == nil {
		clear(raw)
		s.lastWriteErr = errors.New("DPAPI protect callback unavailable")
		return s.lastWriteErr
	}
	cipher, err := s.protect(raw)
	clear(raw)
	if err != nil {
		s.lastWriteErr = err
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		s.lastWriteErr = err
		return err
	}
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(base64.StdEncoding.EncodeToString(cipher)), 0o600); err != nil {
		s.lastWriteErr = err
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		_ = os.Remove(tmpPath)
		s.lastWriteErr = err
		return err
	}
	s.state = next
	s.lastCanonical = canonical
	s.lastWriteErr = nil
	s.loaded = true
	return nil
}

func (s *dpapiAttentionStore) commitLocked() error {
	if s.unreadableErr != nil {
		return s.unreadableErr
	}
	// M5: Strictly bound unread SMS and missed-call collections to 200 items
	// with oldest-first eviction consistent across thread indexes & dedup state.
	normalizeUnreadOrdersWithResolver(&s.state, s.timestampResolver)
	if len(s.state.SeenSMS) > maxAttentionTrackedIDs {
		drop := s.state.SeenSMS[:len(s.state.SeenSMS)-maxAttentionTrackedIDs]
		s.state.SeenSMS = s.state.SeenSMS[len(s.state.SeenSMS)-maxAttentionTrackedIDs:]
		for _, id := range drop {
			if _, unread := s.state.UnreadSMS[id]; !unread {
				delete(s.seenSMSSet, id)
			}
		}
	}
	if len(s.state.SeenMissed) > maxAttentionTrackedIDs {
		drop := s.state.SeenMissed[:len(s.state.SeenMissed)-maxAttentionTrackedIDs]
		s.state.SeenMissed = s.state.SeenMissed[len(s.state.SeenMissed)-maxAttentionTrackedIDs:]
		for _, id := range drop {
			if _, unread := s.state.UnreadMissed[id]; !unread {
				delete(s.seenMissedSet, id)
			}
		}
	}
	return s.persistStateLocked(s.state)
}

func (s *dpapiAttentionStore) SeedSourceSMS(source string, eventIDs []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	for _, id := range eventIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, seen := s.seenSMSSet[id]; !seen {
			s.seenSMSSet[id] = struct{}{}
			s.state.SeenSMS = append(s.state.SeenSMS, id)
		}
	}
	s.seededSources["sms:"+source] = true
	return s.commitLocked()
}

func (s *dpapiAttentionStore) RecordIncomingSMS(source, eventID, threadKey string) (bool, error) {
	if s == nil || strings.TrimSpace(eventID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	id := strings.TrimSpace(eventID)
	if _, seen := s.seenSMSSet[id]; seen {
		return false, s.lastWriteErr
	}
	s.seenSMSSet[id] = struct{}{}
	s.state.SeenSMS = append(s.state.SeenSMS, id)
	s.state.UnreadSMS[id] = strings.TrimSpace(threadKey)
	s.state.UnreadSMSOrder = append(s.state.UnreadSMSOrder, id)
	s.state.UnreadCombinedOrder = append(s.state.UnreadCombinedOrder, "sms:"+id)
	if s.state.UnreadTimestamps == nil {
		s.state.UnreadTimestamps = make(map[string]int64)
	}
	s.state.UnreadTimestamps["sms:"+id] = time.Now().UTC().UnixNano()
	return true, s.commitLocked()
}

func (s *dpapiAttentionStore) SeedSourceMissed(source string, callEventIDs []string) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	for _, id := range callEventIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, seen := s.seenMissedSet[id]; !seen {
			s.seenMissedSet[id] = struct{}{}
			s.state.SeenMissed = append(s.state.SeenMissed, id)
		}
	}
	s.seededSources["missed:"+source] = true
	return s.commitLocked()
}

func (s *dpapiAttentionStore) IsSourceSeeded(kind, source string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seededSources[kind+":"+source]
}

// TrackRingingAndDetectMissed tracks live ringing calls, reports any call that
// transitioned out of ringing without being answered or explicitly rejected,
// and propagates load/persist errors instead of silently losing missed calls.
func (s *dpapiAttentionStore) TrackRingingAndDetectMissed(source string, current []incomingCallItem, answeredOrRejected map[string]bool) ([]incomingCallItem, error) {
	if s == nil {
		return nil, errors.New("unread attention store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	prefix := source + "|"
	activeNow := make(map[string]struct{}, len(current))
	for _, item := range current {
		k := prefix + item.EventKey
		activeNow[k] = struct{}{}
		s.ringingKeys[k] = item
	}
	var missed []incomingCallItem
	for k, prev := range s.ringingKeys {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if _, stillRinging := activeNow[k]; stillRinging {
			continue
		}
		delete(s.ringingKeys, k)
		if answeredOrRejected[prev.CallID] || answeredOrRejected[prev.EventKey] {
			continue
		}
		eventID := "missed:" + source + ":" + firstNonEmpty(prev.CallID, prev.EventKey)
		if _, seen := s.seenMissedSet[eventID]; !seen {
			s.seenMissedSet[eventID] = struct{}{}
			s.state.SeenMissed = append(s.state.SeenMissed, eventID)
			s.state.UnreadMissed[eventID] = struct{}{}
			s.state.UnreadMissedOrder = append(s.state.UnreadMissedOrder, eventID)
			s.state.UnreadCombinedOrder = append(s.state.UnreadCombinedOrder, "missed:"+eventID)
			if s.state.UnreadTimestamps == nil {
				s.state.UnreadTimestamps = make(map[string]int64)
			}
			s.state.UnreadTimestamps["missed:"+eventID] = time.Now().UTC().UnixNano()
			missed = append(missed, prev)
		}
	}
	if len(missed) > 0 {
		if err := s.commitLocked(); err != nil {
			return missed, err
		}
	}
	return missed, s.lastWriteErr
}

func (s *dpapiAttentionStore) RecordMissedCall(source, callEventID string) (bool, error) {
	if s == nil || strings.TrimSpace(callEventID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	id := "missed:" + source + ":" + strings.TrimSpace(callEventID)
	if _, seen := s.seenMissedSet[id]; seen {
		return false, s.lastWriteErr
	}
	s.seenMissedSet[id] = struct{}{}
	s.state.SeenMissed = append(s.state.SeenMissed, id)
	s.state.UnreadMissed[id] = struct{}{}
	s.state.UnreadMissedOrder = append(s.state.UnreadMissedOrder, id)
	s.state.UnreadCombinedOrder = append(s.state.UnreadCombinedOrder, "missed:"+id)
	if s.state.UnreadTimestamps == nil {
		s.state.UnreadTimestamps = make(map[string]int64)
	}
	s.state.UnreadTimestamps["missed:"+id] = time.Now().UTC().UnixNano()
	return true, s.commitLocked()
}

func (s *dpapiAttentionStore) ClearThreadSMS(threadKey string) (bool, error) {
	if s == nil || strings.TrimSpace(threadKey) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	target := strings.TrimSpace(threadKey)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id, tk := range next.UnreadSMS {
		if tk == target {
			delete(next.UnreadSMS, id)
			changed = true
		}
	}
	if !changed {
		return false, s.lastWriteErr
	}
	normalizeUnreadOrdersWithResolver(&next, s.timestampResolver)
	if err := s.persistStateLocked(next); err != nil {
		return false, err
	}
	return true, nil
}

func (s *dpapiAttentionStore) ClearAllSMS() (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	if len(s.state.UnreadSMS) == 0 {
		return false, s.lastWriteErr
	}
	next := cloneUnreadAttentionState(s.state)
	next.UnreadSMS = make(map[string]string)
	next.UnreadSMSOrder = nil
	normalizeUnreadOrdersWithResolver(&next, s.timestampResolver)
	if err := s.persistStateLocked(next); err != nil {
		return false, err
	}
	return true, nil
}

func (s *dpapiAttentionStore) ClearAllMissed() (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	if len(s.state.UnreadMissed) == 0 {
		return false, s.lastWriteErr
	}
	next := cloneUnreadAttentionState(s.state)
	next.UnreadMissed = make(map[string]struct{})
	next.UnreadMissedOrder = nil
	normalizeUnreadOrdersWithResolver(&next, s.timestampResolver)
	if err := s.persistStateLocked(next); err != nil {
		return false, err
	}
	return true, nil
}

func (s *dpapiAttentionStore) Counts() (unreadSMS int, unreadMissed int, perThread map[string]int) {
	perThread = make(map[string]int)
	if s == nil {
		return 0, 0, perThread
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return 0, 0, perThread
	}
	for _, tk := range s.state.UnreadSMS {
		if tk != "" {
			perThread[tk]++
		}
	}
	return len(s.state.UnreadSMS), len(s.state.UnreadMissed), perThread
}
