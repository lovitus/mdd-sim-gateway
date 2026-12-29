//go:build gui && windows

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	CoreOwnerKey        string              `json:"core_owner_key,omitempty"`
	UnreadSMS           map[string]string   `json:"unread_sms,omitempty"`         // event_id -> thread_key
	UnreadSMSSources    map[string]string   `json:"unread_sms_sources,omitempty"` // event_id -> "core" | "local"
	UnreadSMSOrder      []string            `json:"unread_sms_order,omitempty"`
	UnreadMissed        map[string]struct{} `json:"unread_missed,omitempty"` // call_event_id -> {}
	UnreadMissedOrder   []string            `json:"unread_missed_order,omitempty"`
	UnreadCombinedOrder []string            `json:"unread_combined_order,omitempty"`  // "sms:<id>" | "missed:<id>" (M5 single 200 cap)
	UnreadTimestamps    map[string]int64    `json:"unread_timestamps,omitempty"`      // "sms:<id>" | "missed:<id>" -> local UnixNano UTC
	UnreadCallStartedAt map[string]int64    `json:"unread_call_started_at,omitempty"` // "missed:<src>:<id>" -> authoritative call StartedAt UnixNano UTC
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

	mu                       sync.Mutex
	loaded                   bool
	unreadableErr            error
	pendingOwnerMigrationErr error
	lastWriteErr             error
	appliedAuthGen           uint64
	activeCoreOwner   string
	state             unreadAttentionState
	seenSMSSet        map[string]struct{}
	seenMissedSet     map[string]struct{}
	seededSources     map[string]bool
	ringingKeys       map[string]incomingCallItem // active ringing calls for ringing -> missed transition
	lastCanonical     string
	timestampResolver func(entryKey string) (time.Time, bool)
}

func attentionOwnerHash(ownerKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(ownerKey)))
	return hex.EncodeToString(sum[:8])
}

func attentionSeenSMSKey(source, ownerKey, eventID string) string {
	id := strings.TrimSpace(eventID)
	if strings.EqualFold(strings.TrimSpace(source), "core") {
		return "core:" + attentionOwnerHash(ownerKey) + ":" + id
	}
	return "local:" + id
}

func attentionSeenMissedKey(source, ownerKey, callEventID string) string {
	id := strings.TrimSpace(callEventID)
	if strings.EqualFold(strings.TrimSpace(source), "core") {
		return "missed:core:" + attentionOwnerHash(ownerKey) + ":" + id
	}
	return "missed:local:" + id
}

func attentionRawSMSIDFromSeenKey(seenKey string) string {
	if strings.HasPrefix(seenKey, "local:") {
		return strings.TrimPrefix(seenKey, "local:")
	}
	if strings.HasPrefix(seenKey, "core:") {
		parts := strings.SplitN(seenKey, ":", 3)
		if len(parts) == 3 {
			return parts[2]
		}
	}
	return seenKey
}

func attentionUnreadMissedKeyFromSeenKey(seenKey string) string {
	if strings.HasPrefix(seenKey, "missed:core:") {
		parts := strings.SplitN(seenKey, ":", 4)
		if len(parts) == 4 {
			return "missed:core:" + parts[3]
		}
	}
	return seenKey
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
			SchemaVersion:       1,
			UnreadSMS:           make(map[string]string),
			UnreadSMSSources:    make(map[string]string),
			UnreadMissed:        make(map[string]struct{}),
			UnreadTimestamps:    make(map[string]int64),
			UnreadCallStartedAt: make(map[string]int64),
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
	if s.pendingOwnerMigrationErr != nil {
		return s.pendingOwnerMigrationErr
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
				SchemaVersion:       1,
				UnreadSMS:           make(map[string]string),
				UnreadSMSSources:    make(map[string]string),
				UnreadMissed:        make(map[string]struct{}),
				UnreadTimestamps:    make(map[string]int64),
				UnreadCallStartedAt: make(map[string]int64),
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
	if loaded.UnreadSMSSources == nil {
		loaded.UnreadSMSSources = make(map[string]string, len(loaded.UnreadSMS))
	}
	for id, tk := range loaded.UnreadSMS {
		loaded.UnreadSMSSources[id] = classifyAttentionSMSThreadSource(loaded.UnreadSMSSources[id], tk)
	}
	if loaded.UnreadMissed == nil {
		loaded.UnreadMissed = make(map[string]struct{})
	}
	if loaded.UnreadTimestamps == nil {
		loaded.UnreadTimestamps = make(map[string]int64)
	}
	if loaded.UnreadCallStartedAt == nil {
		loaded.UnreadCallStartedAt = make(map[string]int64)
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
			smsID := strings.TrimPrefix(evict, "sms:")
			delete(st.UnreadSMS, smsID)
			delete(st.UnreadSMSSources, smsID)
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
	for id := range st.UnreadSMSSources {
		if _, ok := st.UnreadSMS[id]; !ok {
			delete(st.UnreadSMSSources, id)
		}
	}
	for mk := range st.UnreadCallStartedAt {
		if _, ok := st.UnreadMissed[mk]; !ok {
			delete(st.UnreadCallStartedAt, mk)
		}
	}
	st.UnreadSMSOrder = smsOrder
	st.UnreadMissedOrder = missedOrder
}

func cloneUnreadAttentionState(src unreadAttentionState) unreadAttentionState {
	dst := unreadAttentionState{
		SchemaVersion:       src.SchemaVersion,
		CoreOwnerKey:        src.CoreOwnerKey,
		UnreadSMS:           make(map[string]string, len(src.UnreadSMS)),
		UnreadSMSSources:    make(map[string]string, len(src.UnreadSMSSources)),
		UnreadSMSOrder:      append([]string(nil), src.UnreadSMSOrder...),
		UnreadMissed:        make(map[string]struct{}, len(src.UnreadMissed)),
		UnreadMissedOrder:   append([]string(nil), src.UnreadMissedOrder...),
		UnreadCombinedOrder: append([]string(nil), src.UnreadCombinedOrder...),
		UnreadTimestamps:    make(map[string]int64, len(src.UnreadTimestamps)),
		UnreadCallStartedAt: make(map[string]int64, len(src.UnreadCallStartedAt)),
		SeenSMS:             append([]string(nil), src.SeenSMS...),
		SeenMissed:          append([]string(nil), src.SeenMissed...),
	}
	for k, v := range src.UnreadSMS {
		dst.UnreadSMS[k] = v
	}
	for k, v := range src.UnreadSMSSources {
		dst.UnreadSMSSources[k] = v
	}
	for k := range src.UnreadMissed {
		dst.UnreadMissed[k] = struct{}{}
	}
	for k, v := range src.UnreadTimestamps {
		dst.UnreadTimestamps[k] = v
	}
	for k, v := range src.UnreadCallStartedAt {
		dst.UnreadCallStartedAt[k] = v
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
		for _, k := range drop {
			rawID := attentionRawSMSIDFromSeenKey(k)
			if _, unread := s.state.UnreadSMS[rawID]; !unread {
				delete(s.seenSMSSet, k)
			}
		}
	}
	if len(s.state.SeenMissed) > maxAttentionTrackedIDs {
		drop := s.state.SeenMissed[:len(s.state.SeenMissed)-maxAttentionTrackedIDs]
		s.state.SeenMissed = s.state.SeenMissed[len(s.state.SeenMissed)-maxAttentionTrackedIDs:]
		for _, k := range drop {
			unreadKey := attentionUnreadMissedKeyFromSeenKey(k)
			if _, unread := s.state.UnreadMissed[unreadKey]; !unread {
				delete(s.seenMissedSet, k)
			}
		}
	}
	return s.persistStateLocked(s.state)
}

func (s *dpapiAttentionStore) rebuildSeenSetsFromStateLocked() {
	s.seenSMSSet = make(map[string]struct{}, len(s.state.SeenSMS))
	for _, id := range s.state.SeenSMS {
		s.seenSMSSet[id] = struct{}{}
	}
	s.seenMissedSet = make(map[string]struct{}, len(s.state.SeenMissed))
	for _, id := range s.state.SeenMissed {
		s.seenMissedSet[id] = struct{}{}
	}
}

func purgeCoreEntriesFromAttentionState(next *unreadAttentionState) bool {
	changed := false
	for id, tk := range next.UnreadSMS {
		if isCoreAttentionSMSThread(next.UnreadSMSSources[id], tk) {
			delete(next.UnreadSMS, id)
			delete(next.UnreadSMSSources, id)
			changed = true
		}
	}
	for id := range next.UnreadMissed {
		if isCoreAttentionMissedKey(id) {
			delete(next.UnreadMissed, id)
			delete(next.UnreadCallStartedAt, id)
			changed = true
		}
	}
	if len(next.SeenSMS) > 0 {
		kept := make([]string, 0, len(next.SeenSMS))
		for _, k := range next.SeenSMS {
			if strings.HasPrefix(k, "core:") {
				changed = true
				continue
			}
			kept = append(kept, k)
		}
		next.SeenSMS = kept
	}
	if len(next.SeenMissed) > 0 {
		kept := make([]string, 0, len(next.SeenMissed))
		for _, k := range next.SeenMissed {
			if strings.HasPrefix(k, "missed:core:") {
				changed = true
				continue
			}
			kept = append(kept, k)
		}
		next.SeenMissed = kept
	}
	return changed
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
	src := strings.ToLower(strings.TrimSpace(source))
	owner := s.activeCoreOwner
	if owner == "" {
		owner = s.state.CoreOwnerKey
	}
	for _, id := range eventIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		seenKey := attentionSeenSMSKey(src, owner, id)
		if _, seen := s.seenSMSSet[seenKey]; !seen {
			if src != "core" {
				if _, legacySeen := s.seenSMSSet[id]; legacySeen {
					continue
				}
			}
			s.seenSMSSet[seenKey] = struct{}{}
			s.state.SeenSMS = append(s.state.SeenSMS, seenKey)
		}
	}
	s.seededSources["sms:"+source] = true
	return s.commitLocked()
}

func (s *dpapiAttentionStore) RecordIncomingSMS(source, eventID, threadKey string) (bool, error) {
	return s.RecordIncomingSMSForSession(source, coreNotifyScope{}, eventID, threadKey)
}

func (s *dpapiAttentionStore) RecordIncomingSMSForOwner(source, ownerKey, eventID, threadKey string) (bool, error) {
	return s.RecordIncomingSMSForSession(source, coreNotifyScope{OwnerKey: ownerKey}, eventID, threadKey)
}

func (s *dpapiAttentionStore) RecordIncomingSMSForSession(source string, scope coreNotifyScope, eventID, threadKey string) (bool, error) {
	if s == nil || strings.TrimSpace(eventID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.ToLower(strings.TrimSpace(source))
	owner := strings.TrimSpace(scope.OwnerKey)
	if src == "core" {
		if scope.AuthSessionGen > 0 && scope.AuthSessionGen < s.appliedAuthGen {
			return false, nil
		}
		if owner != "" {
			if err := s.ensureCoreOwnerMigratedLocked(owner); err != nil {
				return false, err
			}
		} else {
			owner = strings.TrimSpace(s.state.CoreOwnerKey)
		}
	}
	id := strings.TrimSpace(eventID)
	seenKey := attentionSeenSMSKey(src, owner, id)
	if _, seen := s.seenSMSSet[seenKey]; seen {
		return false, s.lastWriteErr
	}
	if src != "core" {
		if _, legacySeen := s.seenSMSSet[id]; legacySeen {
			return false, s.lastWriteErr
		}
	}
	tk := strings.TrimSpace(threadKey)
	s.seenSMSSet[seenKey] = struct{}{}
	s.state.SeenSMS = append(s.state.SeenSMS, seenKey)
	s.state.UnreadSMS[id] = tk
	if s.state.UnreadSMSSources == nil {
		s.state.UnreadSMSSources = make(map[string]string)
	}
	s.state.UnreadSMSSources[id] = classifyAttentionSMSThreadSource(src, tk)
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
	src := strings.ToLower(strings.TrimSpace(source))
	owner := s.activeCoreOwner
	if owner == "" {
		owner = s.state.CoreOwnerKey
	}
	for _, id := range callEventIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		seenKey := id
		if !strings.HasPrefix(id, "missed:") {
			seenKey = attentionSeenMissedKey(src, owner, id)
		}
		if _, seen := s.seenMissedSet[seenKey]; !seen {
			s.seenMissedSet[seenKey] = struct{}{}
			s.state.SeenMissed = append(s.state.SeenMissed, seenKey)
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

// ObserveRingingAndTakeDisappeared tracks live ringing calls and returns any
// calls that disappeared without being in answeredOrRejected, without recording
// them as missed yet so Core sessions can reconcile against /v1/calls before
// persisting badges or firing external notifications.
func (s *dpapiAttentionStore) ObserveRingingAndTakeDisappeared(source, ownerKey string, current []incomingCallItem, answeredOrRejected map[string]bool) ([]incomingCallItem, error) {
	if s == nil {
		return nil, errors.New("unread attention store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return nil, err
	}
	src := strings.ToLower(strings.TrimSpace(source))
	owner := strings.TrimSpace(ownerKey)
	if src == "core" && owner != "" {
		if err := s.ensureCoreOwnerMigratedLocked(owner); err != nil {
			return nil, err
		}
	}
	prefix := src + "|"
	activeNow := make(map[string]struct{}, len(current))
	for _, item := range current {
		k := prefix + item.EventKey
		activeNow[k] = struct{}{}
		s.ringingKeys[k] = item
	}
	var disappeared []incomingCallItem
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
		disappeared = append(disappeared, prev)
	}
	return disappeared, s.lastWriteErr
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
	return s.RecordMissedCallForSession(source, coreNotifyScope{}, callEventID, time.Time{})
}

func (s *dpapiAttentionStore) RecordMissedCallForOwner(source, ownerKey, callEventID string) (bool, error) {
	return s.RecordMissedCallForSession(source, coreNotifyScope{OwnerKey: ownerKey}, callEventID, time.Time{})
}

func (s *dpapiAttentionStore) RecordMissedCallForSession(source string, scope coreNotifyScope, callEventID string, callStartedAt time.Time) (bool, error) {
	if s == nil || strings.TrimSpace(callEventID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.ToLower(strings.TrimSpace(source))
	owner := strings.TrimSpace(scope.OwnerKey)
	if src == "core" {
		if scope.AuthSessionGen > 0 && scope.AuthSessionGen < s.appliedAuthGen {
			return false, nil
		}
		if owner != "" {
			if err := s.ensureCoreOwnerMigratedLocked(owner); err != nil {
				return false, err
			}
		} else {
			owner = strings.TrimSpace(s.state.CoreOwnerKey)
		}
	}
	cleanCallID := strings.TrimSpace(callEventID)
	id := "missed:" + src + ":" + cleanCallID
	seenKey := attentionSeenMissedKey(src, owner, cleanCallID)
	if _, seen := s.seenMissedSet[seenKey]; seen {
		return false, s.lastWriteErr
	}
	if src != "core" {
		if _, legacySeen := s.seenMissedSet[id]; legacySeen {
			return false, s.lastWriteErr
		}
	}
	s.seenMissedSet[seenKey] = struct{}{}
	s.state.SeenMissed = append(s.state.SeenMissed, seenKey)
	s.state.UnreadMissed[id] = struct{}{}
	s.state.UnreadMissedOrder = append(s.state.UnreadMissedOrder, id)
	s.state.UnreadCombinedOrder = append(s.state.UnreadCombinedOrder, "missed:"+id)
	if s.state.UnreadTimestamps == nil {
		s.state.UnreadTimestamps = make(map[string]int64)
	}
	s.state.UnreadTimestamps["missed:"+id] = time.Now().UTC().UnixNano()
	if !callStartedAt.IsZero() {
		if s.state.UnreadCallStartedAt == nil {
			s.state.UnreadCallStartedAt = make(map[string]int64)
		}
		s.state.UnreadCallStartedAt[id] = callStartedAt.UTC().UnixNano()
	}
	return true, s.commitLocked()
}

var (
	errCoreAttentionAuthRequired  = errors.New("Core session is not authenticated")
	errCoreAttentionOwnerMismatch = errors.New("Core session changed during operation")
)

func (s *dpapiAttentionStore) coreOwnerMatchesLocked(expectedCoreOwner string) bool {
	exp := strings.TrimSpace(expectedCoreOwner)
	stored := strings.TrimSpace(s.state.CoreOwnerKey)
	if exp == "" || stored == "" || stored != exp {
		return false
	}
	if s.activeCoreOwner != "" && s.activeCoreOwner != exp {
		return false
	}
	return true
}

// ensureCoreOwnerMigratedLocked retries an interrupted atomic purge-and-claim
// migration when storage recovers for the currently active Core owner. If
// persistence still fails, it keeps pendingOwnerMigrationErr sticky so local
// writes cannot mask the incomplete migration, and refuses to adopt legacy or
// foreign Core entries.
func (s *dpapiAttentionStore) ensureCoreOwnerMigratedLocked(owner string) error {
	exp := strings.TrimSpace(owner)
	if exp == "" {
		return errCoreAttentionOwnerMismatch
	}
	if s.coreOwnerMatchesLocked(exp) {
		s.pendingOwnerMigrationErr = nil
		return nil
	}
	if s.activeCoreOwner != exp {
		return errCoreAttentionOwnerMismatch
	}
	next := cloneUnreadAttentionState(s.state)
	purgeCoreEntriesFromAttentionState(&next)
	next.CoreOwnerKey = exp
	normalizeUnreadOrdersWithResolver(&next, s.timestampResolver)
	if err := s.persistStateLocked(next); err != nil {
		s.pendingOwnerMigrationErr = err
		return err
	}
	s.pendingOwnerMigrationErr = nil
	s.rebuildSeenSetsFromStateLocked()
	for k := range s.ringingKeys {
		if strings.HasPrefix(k, "core|") {
			delete(s.ringingKeys, k)
		}
	}
	delete(s.seededSources, "sms:core")
	delete(s.seededSources, "missed:core")
	return nil
}

func (s *dpapiAttentionStore) ClearThreadSMS(threadKey string) (bool, error) {
	return s.ClearThreadSMSForAuth(threadKey, true)
}

func (s *dpapiAttentionStore) ClearThreadSMSForAuth(threadKey string, allowCore bool) (bool, error) {
	if s == nil || strings.TrimSpace(threadKey) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	return s.clearThreadSMSLocked(threadKey, allowCore, false, "")
}

func (s *dpapiAttentionStore) ClearThreadSMSForOwner(threadKey string, allowCore bool, expectedCoreOwner string) (bool, error) {
	if s == nil || strings.TrimSpace(threadKey) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	return s.clearThreadSMSLocked(threadKey, allowCore, true, expectedCoreOwner)
}

func (s *dpapiAttentionStore) clearThreadSMSLocked(threadKey string, allowCore bool, checkOwner bool, expectedCoreOwner string) (bool, error) {
	target := strings.TrimSpace(threadKey)
	if isCoreAttentionSMSThread("", target) {
		if !allowCore {
			return false, errCoreAttentionAuthRequired
		}
		if checkOwner && !s.coreOwnerMatchesLocked(expectedCoreOwner) {
			return false, errCoreAttentionOwnerMismatch
		}
	}
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id, tk := range next.UnreadSMS {
		if tk == target {
			if isCoreAttentionSMSThread(next.UnreadSMSSources[id], tk) {
				if !allowCore {
					return false, errCoreAttentionAuthRequired
				}
				if checkOwner && !s.coreOwnerMatchesLocked(expectedCoreOwner) {
					return false, errCoreAttentionOwnerMismatch
				}
			}
			delete(next.UnreadSMS, id)
			delete(next.UnreadSMSSources, id)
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
	next.UnreadSMSSources = make(map[string]string)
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

func (s *dpapiAttentionStore) ClearMissedCall(source, callEventID string) (bool, error) {
	if s == nil || strings.TrimSpace(callEventID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.TrimSpace(source)
	id := strings.TrimSpace(callEventID)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	if src != "" {
		key := "missed:" + src + ":" + id
		if _, ok := next.UnreadMissed[key]; ok {
			delete(next.UnreadMissed, key)
			changed = true
		}
	} else {
		for _, candidate := range []string{"missed:core:" + id, "missed:local:" + id, id} {
			if _, ok := next.UnreadMissed[candidate]; ok {
				delete(next.UnreadMissed, candidate)
				changed = true
			}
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

func (s *dpapiAttentionStore) ClearSourceSMS(source string) (bool, error) {
	if s == nil || strings.TrimSpace(source) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.TrimSpace(source)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id, tk := range next.UnreadSMS {
		isCore := isCoreAttentionSMSThread(next.UnreadSMSSources[id], tk)
		if (src == "core" && isCore) || (src != "core" && !isCore) {
			delete(next.UnreadSMS, id)
			delete(next.UnreadSMSSources, id)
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

func (s *dpapiAttentionStore) ClearSourceMissed(source string) (bool, error) {
	if s == nil || strings.TrimSpace(source) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.TrimSpace(source)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id := range next.UnreadMissed {
		isCore := isCoreAttentionMissedKey(id)
		if (src == "core" && isCore) || (src != "core" && !isCore) {
			delete(next.UnreadMissed, id)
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

func (s *dpapiAttentionStore) ClearSource(source string) (bool, error) {
	if s == nil || strings.TrimSpace(source) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.TrimSpace(source)
	ringPrefix := src + "|"
	for k := range s.ringingKeys {
		if strings.HasPrefix(k, ringPrefix) {
			delete(s.ringingKeys, k)
		}
	}
	delete(s.seededSources, "sms:"+src)
	delete(s.seededSources, "missed:"+src)

	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id, tk := range next.UnreadSMS {
		isCore := isCoreAttentionSMSThread(next.UnreadSMSSources[id], tk)
		if (src == "core" && isCore) || (src != "core" && !isCore) {
			delete(next.UnreadSMS, id)
			delete(next.UnreadSMSSources, id)
			changed = true
		}
	}
	for id := range next.UnreadMissed {
		isCore := isCoreAttentionMissedKey(id)
		if (src == "core" && isCore) || (src != "core" && !isCore) {
			delete(next.UnreadMissed, id)
			changed = true
		}
	}
	if src == "core" && next.CoreOwnerKey != "" {
		next.CoreOwnerKey = ""
		changed = true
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

func (s *dpapiAttentionStore) ClearAllSMSForOwner(includeCore bool, expectedCoreOwner string) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	allowCore := includeCore && s.coreOwnerMatchesLocked(expectedCoreOwner)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id, tk := range next.UnreadSMS {
		if isCoreAttentionSMSThread(next.UnreadSMSSources[id], tk) && !allowCore {
			continue
		}
		delete(next.UnreadSMS, id)
		delete(next.UnreadSMSSources, id)
		changed = true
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

func (s *dpapiAttentionStore) ClearAllMissedForOwner(includeCore bool, expectedCoreOwner string) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	allowCore := includeCore && s.coreOwnerMatchesLocked(expectedCoreOwner)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id := range next.UnreadMissed {
		if isCoreAttentionMissedKey(id) && !allowCore {
			continue
		}
		delete(next.UnreadMissed, id)
		delete(next.UnreadCallStartedAt, id)
		changed = true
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

func (s *dpapiAttentionStore) ClearMissedCallForOwner(source, expectedCoreOwner, callEventID string) (bool, error) {
	if s == nil || strings.TrimSpace(callEventID) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "core" && !s.coreOwnerMatchesLocked(expectedCoreOwner) {
		return false, errCoreAttentionOwnerMismatch
	}
	id := strings.TrimSpace(callEventID)
	next := cloneUnreadAttentionState(s.state)
	changed := false
	key := "missed:" + src + ":" + id
	if _, ok := next.UnreadMissed[key]; ok {
		delete(next.UnreadMissed, key)
		delete(next.UnreadCallStartedAt, key)
		changed = true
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

func (s *dpapiAttentionStore) ClearSourceMissedForOwner(source, expectedCoreOwner string) (bool, error) {
	if s == nil || strings.TrimSpace(source) == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	src := strings.ToLower(strings.TrimSpace(source))
	if src == "core" && !s.coreOwnerMatchesLocked(expectedCoreOwner) {
		return false, errCoreAttentionOwnerMismatch
	}
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id := range next.UnreadMissed {
		isCore := isCoreAttentionMissedKey(id)
		if (src == "core" && isCore) || (src != "core" && !isCore) {
			delete(next.UnreadMissed, id)
			delete(next.UnreadCallStartedAt, id)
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

// BindCoreOwner reconciles persisted Core attention ownership. Any legacy
// unowned (CoreOwnerKey == "") or foreign Core attention/dedup entries are
// purged before binding ownerKey so another account's records are never adopted.
func (s *dpapiAttentionStore) BindCoreOwner(ownerKey string) error {
	return s.ApplyCoreAuthTransition(coreNotifyScope{
		BaseURL:        "owner-bind",
		Operator:       "owner-bind",
		OwnerKey:       strings.TrimSpace(ownerKey),
		AuthSessionGen: 0,
	})
}

func (s *dpapiAttentionStore) ClearCoreForExplicitLogout() error {
	return s.ApplyCoreAuthTransition(coreNotifyScope{
		ExplicitLogout: true,
	})
}

// ApplyCoreAuthTransition applies Core login, explicit logout, and session
// expiry transitions in strict monotonic AuthSessionGen order so delayed
// post-lock callbacks from an earlier logout can never clear a newer account.
func (s *dpapiAttentionStore) ApplyCoreAuthTransition(scope coreNotifyScope) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if scope.AuthSessionGen > 0 {
		if scope.AuthSessionGen < s.appliedAuthGen {
			return nil
		}
		s.appliedAuthGen = scope.AuthSessionGen
	}

	if scope.ExplicitLogout {
		prevOwner := strings.TrimSpace(scope.PreviousOwnerKey)
		if prevOwner != "" && s.activeCoreOwner != "" && s.activeCoreOwner != prevOwner {
			return nil
		}
		s.activeCoreOwner = ""
		if err := s.ensureLoadedLocked(); err != nil {
			return err
		}
		stored := strings.TrimSpace(s.state.CoreOwnerKey)
		if prevOwner != "" && stored != "" && stored != prevOwner {
			s.pendingOwnerMigrationErr = nil
			return s.lastWriteErr
		}
		next := cloneUnreadAttentionState(s.state)
		changed := purgeCoreEntriesFromAttentionState(&next)
		if next.CoreOwnerKey != "" {
			next.CoreOwnerKey = ""
			changed = true
		}
		if changed {
			normalizeUnreadOrdersWithResolver(&next, s.timestampResolver)
			if err := s.persistStateLocked(next); err != nil {
				s.pendingOwnerMigrationErr = err
				return err
			}
			s.rebuildSeenSetsFromStateLocked()
		}
		s.pendingOwnerMigrationErr = nil
		for k := range s.ringingKeys {
			if strings.HasPrefix(k, "core|") {
				delete(s.ringingKeys, k)
			}
		}
		delete(s.seededSources, "sms:core")
		delete(s.seededSources, "missed:core")
		return s.lastWriteErr
	}

	owner := strings.TrimSpace(scope.OwnerKey)
	if owner != "" {
		if err := s.ensureLoadedLocked(); err != nil {
			s.pendingOwnerMigrationErr = err
			return err
		}
		s.activeCoreOwner = owner
		stored := strings.TrimSpace(s.state.CoreOwnerKey)
		if stored == owner {
			s.pendingOwnerMigrationErr = nil
			return s.lastWriteErr
		}
		return s.ensureCoreOwnerMigratedLocked(owner)
	}

	// Unauthenticated expiry / endpoint reset: clear live Core ringing state
	// without wiping persisted Core records owned by the expired session.
	s.activeCoreOwner = ""
	s.pendingOwnerMigrationErr = nil
	for k := range s.ringingKeys {
		if strings.HasPrefix(k, "core|") {
			delete(s.ringingKeys, k)
		}
	}
	return s.lastWriteErr
}

func (s *dpapiAttentionStore) PruneCoreSMSByDelete(eventIDs []string, lineID, transport, peer string, all bool) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	owner := s.activeCoreOwner
	if owner == "" {
		owner = s.state.CoreOwnerKey
	}
	s.mu.Unlock()
	return s.PruneCoreSMSByDeleteForOwner(owner, eventIDs, lineID, transport, peer, all)
}

func (s *dpapiAttentionStore) PruneCoreSMSByDeleteForOwner(expectedCoreOwner string, eventIDs []string, lineID, transport, peer string, all bool) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	if !s.coreOwnerMatchesLocked(expectedCoreOwner) {
		return false, nil
	}
	idSet := make(map[string]struct{}, len(eventIDs))
	for _, id := range eventIDs {
		if clean := strings.TrimSpace(id); clean != "" {
			idSet[clean] = struct{}{}
		}
	}
	cleanLine := strings.TrimSpace(lineID)
	cleanTransport := strings.TrimSpace(transport)
	cleanPeer := strings.TrimSpace(peer)

	next := cloneUnreadAttentionState(s.state)
	changed := false
	for id, tk := range next.UnreadSMS {
		if !isCoreAttentionSMSThread(next.UnreadSMSSources[id], tk) {
			continue
		}
		// Mode 1: specific event IDs
		if len(idSet) > 0 {
			if _, matched := idSet[id]; matched {
				delete(next.UnreadSMS, id)
				delete(next.UnreadSMSSources, id)
				changed = true
			}
			continue
		}
		// Mode 2 (entire conversation: !all && peer != "") OR Mode 3 (entire line/transport: all && peer == "")
		if all || cleanPeer != "" {
			if all && cleanLine == "" && cleanPeer == "" {
				delete(next.UnreadSMS, id)
				delete(next.UnreadSMSSources, id)
				changed = true
				continue
			}
			parts := strings.Split(tk, "|")
			var tkLine, tkTransport, tkPeer string
			if len(parts) == 5 && parts[0] == "core" {
				tkLine, tkTransport, tkPeer = parts[1], parts[3], parts[4]
			} else if len(parts) == 3 {
				tkLine, tkTransport, tkPeer = parts[0], parts[1], parts[2]
			}
			if tkLine == cleanLine &&
				(cleanTransport == "" || tkTransport == cleanTransport) &&
				(cleanPeer == "" || tkPeer == cleanPeer) {
				delete(next.UnreadSMS, id)
				delete(next.UnreadSMSSources, id)
				changed = true
			}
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

func (s *dpapiAttentionStore) PruneCoreMissedByDelete(callIDs []string, all bool) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	owner := s.activeCoreOwner
	if owner == "" {
		owner = s.state.CoreOwnerKey
	}
	s.mu.Unlock()
	return s.PruneCoreMissedByDeleteForOwner(owner, callIDs, all)
}

func (s *dpapiAttentionStore) PruneCoreMissedByDeleteForOwner(expectedCoreOwner string, callIDs []string, all bool) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return false, err
	}
	if !s.coreOwnerMatchesLocked(expectedCoreOwner) {
		return false, nil
	}
	idSet := make(map[string]struct{}, len(callIDs))
	for _, id := range callIDs {
		if clean := strings.TrimSpace(id); clean != "" {
			idSet[clean] = struct{}{}
		}
	}
	next := cloneUnreadAttentionState(s.state)
	changed := false
	for mk := range next.UnreadMissed {
		callID, isCore := extractMissedAttentionCallID("core", mk)
		if !isCore {
			continue
		}
		if all {
			delete(next.UnreadMissed, mk)
			delete(next.UnreadCallStartedAt, mk)
			changed = true
			continue
		}
		if _, matched := idSet[callID]; matched {
			delete(next.UnreadMissed, mk)
			delete(next.UnreadCallStartedAt, mk)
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

func (s *dpapiAttentionStore) Counts() (unreadSMS int, unreadMissed int, perThread map[string]int) {
	return s.CountsForAuth(true)
}

func (s *dpapiAttentionStore) CountsForAuth(includeCore bool) (unreadSMS int, unreadMissed int, perThread map[string]int) {
	sms, missed, threads, _ := s.ProjectAndPrune(desktopCoreAttentionHydration{
		IncludeCore: includeCore,
	})
	return sms, missed, threads
}

func (s *dpapiAttentionStore) ProjectAndPrune(hyd desktopCoreAttentionHydration) (unreadSMS int, unreadMissed int, perThread map[string]int, visibleMissedKeys map[string]bool) {
	perThread = make(map[string]int)
	visibleMissedKeys = make(map[string]bool)
	if s == nil {
		return 0, 0, perThread, visibleMissedKeys
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return 0, 0, perThread, visibleMissedKeys
	}
	hyd.StoredCoreOwnerKey = s.state.CoreOwnerKey
	if strings.TrimSpace(hyd.ExpectedCoreOwnerKey) == "" {
		hyd.ExpectedCoreOwnerKey = s.activeCoreOwner
	}
	smsCnt, missedCnt, threads, visMissed, staleSMS, staleMissed := projectVisibleDesktopAttention(
		s.state.UnreadSMS,
		s.state.UnreadSMSSources,
		s.state.UnreadMissed,
		s.state.UnreadTimestamps,
		s.state.UnreadCallStartedAt,
		hyd,
	)
	if len(staleSMS) > 0 || len(staleMissed) > 0 {
		next := cloneUnreadAttentionState(s.state)
		for _, id := range staleSMS {
			delete(next.UnreadSMS, id)
			delete(next.UnreadSMSSources, id)
		}
		for _, mk := range staleMissed {
			delete(next.UnreadMissed, mk)
			delete(next.UnreadCallStartedAt, mk)
		}
		normalizeUnreadOrdersWithResolver(&next, s.timestampResolver)
		_ = s.persistStateLocked(next)
	}
	return smsCnt, missedCnt, threads, visMissed
}

func buildCoreAttentionHydration(commsSnap desktopCommsState) desktopCoreAttentionHydration {
	hyd := desktopCoreAttentionHydration{
		IncludeCore:          commsSnap.Authenticated,
		ExpectedCoreOwnerKey: commsSnap.CoreOwnerKey,
	}
	if !commsSnap.Authenticated {
		return hyd
	}
	if len(commsSnap.Conversations) > 0 {
		hyd.VisibleConvKeys = make(map[string]struct{}, len(commsSnap.Conversations))
		for _, cv := range commsSnap.Conversations {
			if cv.Key != "" {
				hyd.VisibleConvKeys[cv.Key] = struct{}{}
			}
		}
	}
	hyd.ConvsHydratedBefore = commsSnap.ConvsHydratedBefore
	hyd.CallsHydratedBefore = commsSnap.CallsHydratedBefore
	hyd.CallsPageTruncated = commsSnap.CallsPageTruncated
	hyd.OldestCallStartedAt = commsSnap.OldestCallStartedAt

	if len(commsSnap.Calls) > 0 {
		hyd.AnsweredCoreCallIDs = make(map[string]struct{})
		hyd.VisibleCoreCallIDs = make(map[string]struct{}, len(commsSnap.Calls)*2)
		for _, rec := range commsSnap.Calls {
			cid := strings.TrimSpace(rec.CallID)
			rid := strings.TrimSpace(rec.ID)
			if isExternallyAnsweredCallHistoryRecord(rec.Status, rec.AnsweredAt != nil) {
				if cid != "" {
					hyd.AnsweredCoreCallIDs[cid] = struct{}{}
				}
				if rid != "" {
					hyd.AnsweredCoreCallIDs[rid] = struct{}{}
				}
				continue
			}
			if cid != "" {
				hyd.VisibleCoreCallIDs[cid] = struct{}{}
			}
			if rid != "" {
				hyd.VisibleCoreCallIDs[rid] = struct{}{}
			}
		}
	}
	return hyd
}

func syncAttentionOnCoreAuthChange(att *dpapiAttentionStore, scope coreNotifyScope) {
	if att == nil {
		return
	}
	_ = att.ApplyCoreAuthTransition(scope)
}

const (
	maxPendingCoreMissedEntries = 64
	pendingCoreMissedTTL        = 2 * time.Minute
)

type corePendingMissedEntry struct {
	scope         coreNotifyScope
	item          incomingCallItem
	key           string
	disappearedAt time.Time
	retryTimers   []*time.Timer
}

func (e *corePendingMissedEntry) stopTimers() {
	if e == nil {
		return
	}
	for _, tm := range e.retryTimers {
		if tm != nil {
			tm.Stop()
		}
	}
	e.retryTimers = nil
}

// corePendingMissedTracker holds disappearing Core ringing calls in a bounded
// provisional set until Core /v1/calls confirms terminal outcome ("missed" vs
// "answered" vs "rejected"). Unconfirmed disappearances (empty history,
// restricted member history, cached "ringing", or slow REST) NEVER persist a
// false missed badge or dispatch an irreversible external notification.
type corePendingMissedTracker struct {
	mu             sync.Mutex
	appliedAuthGen uint64
	retryDelays    []time.Duration
	pending        map[string]*corePendingMissedEntry
	closed         bool
}

func newCorePendingMissedTracker(_ time.Duration) *corePendingMissedTracker {
	return &corePendingMissedTracker{
		retryDelays: []time.Duration{1500 * time.Millisecond, 4500 * time.Millisecond},
		pending:     make(map[string]*corePendingMissedEntry),
	}
}

func (t *corePendingMissedTracker) ApplyAuthScope(scope coreNotifyScope) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if scope.AuthSessionGen > 0 {
		if scope.AuthSessionGen < t.appliedAuthGen {
			return
		}
		t.appliedAuthGen = scope.AuthSessionGen
	}
	for k, e := range t.pending {
		if e == nil || !scope.Valid() || e.scope.AuthSessionGen != scope.AuthSessionGen || e.scope.OwnerKey != scope.OwnerKey {
			e.stopTimers()
			delete(t.pending, k)
		}
	}
}

func (t *corePendingMissedTracker) Reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.pending {
		e.stopTimers()
		delete(t.pending, k)
	}
}

func (t *corePendingMissedTracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	for k, e := range t.pending {
		e.stopTimers()
		delete(t.pending, k)
	}
}

func (t *corePendingMissedTracker) pruneStaleLocked(now time.Time) {
	for k, e := range t.pending {
		if e == nil || now.Sub(e.disappearedAt) > pendingCoreMissedTTL {
			e.stopTimers()
			delete(t.pending, k)
		}
	}
	for len(t.pending) > maxPendingCoreMissedEntries {
		var oldestKey string
		var oldestTime time.Time
		for k, e := range t.pending {
			if oldestKey == "" || e.disappearedAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = e.disappearedAt
			}
		}
		if oldestKey == "" {
			break
		}
		t.pending[oldestKey].stopTimers()
		delete(t.pending, oldestKey)
	}
}

func (t *corePendingMissedTracker) ObserveIncoming(
	scope coreNotifyScope,
	incoming []incomingCallItem,
	comms *desktopCommsEngine,
	att *dpapiAttentionStore,
	onCommit func(coreNotifyScope, incomingCallItem),
	onScheduleRender func(),
) {
	if t == nil || att == nil {
		return
	}
	if comms != nil && !comms.MatchesNotifyScope(scope) {
		return
	}
	var handled map[string]bool
	if comms != nil {
		handled = comms.HandledCallsSnapshot()
	}
	disappeared, err := att.ObserveRingingAndTakeDisappeared("core", scope.OwnerKey, incoming, handled)
	if err != nil {
		if onScheduleRender != nil {
			onScheduleRender()
		}
		return
	}

	ringingNow := make(map[string]struct{}, len(incoming)*2)
	for _, it := range incoming {
		if it.CallID != "" {
			ringingNow[it.CallID] = struct{}{}
		}
		if it.EventKey != "" {
			ringingNow[it.EventKey] = struct{}{}
		}
	}

	now := time.Now().UTC()
	t.mu.Lock()
	if scope.AuthSessionGen > 0 && scope.AuthSessionGen < t.appliedAuthGen {
		t.mu.Unlock()
		return
	}
	t.pruneStaleLocked(now)
	for k, e := range t.pending {
		drop := e == nil ||
			e.scope.AuthSessionGen != scope.AuthSessionGen ||
			e.scope.OwnerKey != scope.OwnerKey ||
			handled[e.item.CallID] ||
			handled[e.item.EventKey]
		if !drop {
			if _, ok := ringingNow[e.item.CallID]; ok {
				drop = true
			} else if _, ok := ringingNow[e.item.EventKey]; ok {
				drop = true
			}
		}
		if drop {
			e.stopTimers()
			delete(t.pending, k)
		}
	}
	t.mu.Unlock()

	if len(disappeared) == 0 {
		return
	}

	needRefresh := false
	committedAny := false
	for _, m := range disappeared {
		key := firstNonEmpty(m.CallID, m.EventKey)
		if key == "" {
			continue
		}
		outcome := "pending"
		var callStartedAt time.Time
		if comms != nil {
			outcome, callStartedAt = comms.ClassifyCoreCallOutcome(m.CallID, m.IncomingEventID)
		}
		if callStartedAt.IsZero() {
			callStartedAt = m.FirstObservedAt
		}
		if outcome == "answered" || outcome == "rejected" {
			if comms != nil {
				comms.MarkCallHandled(m.CallID, m.EventKey)
			}
			continue
		}
		if outcome == "missed" {
			added, recErr := att.RecordMissedCallForSession("core", scope, key, callStartedAt)
			if recErr == nil && added {
				committedAny = true
				if onCommit != nil {
					onCommit(scope, m)
				}
			} else if recErr != nil {
				committedAny = true
			}
			continue
		}

		// Outcome is still "pending" (not yet finalized in /v1/calls, cached "ringing",
		// or restricted history): hold provisionally and request bounded refreshes.
		if !scope.Valid() || comms == nil || !comms.CanRefreshSession(scope) {
			continue
		}
		t.mu.Lock()
		if t.closed || (scope.AuthSessionGen > 0 && scope.AuthSessionGen < t.appliedAuthGen) {
			t.mu.Unlock()
			return
		}
		if prev := t.pending[key]; prev != nil {
			prev.stopTimers()
		}
		entry := &corePendingMissedEntry{
			scope:         scope,
			item:          m,
			key:           key,
			disappearedAt: now,
		}
		for _, delay := range t.retryDelays {
			d := delay
			entry.retryTimers = append(entry.retryTimers, time.AfterFunc(d, func() {
				t.triggerRetryIfStillPending(key, scope, comms)
			}))
		}
		t.pending[key] = entry
		t.pruneStaleLocked(now)
		t.mu.Unlock()
		needRefresh = true
	}

	if committedAny && onScheduleRender != nil {
		onScheduleRender()
	}
	if needRefresh && comms != nil {
		comms.RequestDeltaRefresh()
	}
}

func (t *corePendingMissedTracker) triggerRetryIfStillPending(key string, scope coreNotifyScope, comms *desktopCommsEngine) {
	if t == nil || comms == nil {
		return
	}
	t.mu.Lock()
	entry, ok := t.pending[key]
	stillWaiting := ok && entry != nil && !t.closed &&
		entry.scope.AuthSessionGen == scope.AuthSessionGen &&
		entry.scope.OwnerKey == scope.OwnerKey
	t.mu.Unlock()
	if stillWaiting && comms.MatchesNotifyScope(scope) {
		comms.RequestDeltaRefresh()
	}
}

func (t *corePendingMissedTracker) ReconcileAfterCallsRefresh(
	scope coreNotifyScope,
	_ bool,
	_ time.Time,
	comms *desktopCommsEngine,
	att *dpapiAttentionStore,
	onCommit func(coreNotifyScope, incomingCallItem),
	onScheduleRender func(),
) {
	if t == nil || att == nil {
		return
	}
	if comms != nil && !comms.MatchesNotifyScope(scope) {
		return
	}
	var handled map[string]bool
	if comms != nil {
		handled = comms.HandledCallsSnapshot()
	}

	type confirmedMissed struct {
		entry     *corePendingMissedEntry
		startedAt time.Time
	}
	var toCommit []confirmedMissed
	now := time.Now().UTC()
	t.mu.Lock()
	if scope.AuthSessionGen > 0 && scope.AuthSessionGen < t.appliedAuthGen {
		t.mu.Unlock()
		return
	}
	t.pruneStaleLocked(now)
	for k, e := range t.pending {
		if e == nil || e.scope.AuthSessionGen != scope.AuthSessionGen || e.scope.OwnerKey != scope.OwnerKey {
			e.stopTimers()
			delete(t.pending, k)
			continue
		}
		if handled[e.item.CallID] || handled[e.item.EventKey] {
			e.stopTimers()
			delete(t.pending, k)
			continue
		}
		outcome := "pending"
		var startedAt time.Time
		if comms != nil {
			outcome, startedAt = comms.ClassifyCoreCallOutcome(e.item.CallID, e.item.IncomingEventID)
		}
		if startedAt.IsZero() {
			startedAt = e.item.FirstObservedAt
		}
		if outcome == "answered" || outcome == "rejected" {
			e.stopTimers()
			delete(t.pending, k)
			if comms != nil {
				comms.MarkCallHandled(e.item.CallID, e.item.EventKey)
			}
			continue
		}
		if outcome == "missed" {
			e.stopTimers()
			delete(t.pending, k)
			toCommit = append(toCommit, confirmedMissed{entry: e, startedAt: startedAt})
		}
	}
	t.mu.Unlock()

	if len(toCommit) == 0 {
		return
	}
	for _, c := range toCommit {
		added, err := att.RecordMissedCallForSession("core", scope, c.entry.key, c.startedAt)
		if err == nil && added && onCommit != nil {
			onCommit(scope, c.entry.item)
		}
	}
	if onScheduleRender != nil {
		onScheduleRender()
	}
}
