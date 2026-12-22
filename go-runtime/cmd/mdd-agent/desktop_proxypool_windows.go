//go:build gui && windows

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

// dpapiProxyPoolStore persists the Windows Desktop client-local proxy pool and
// per-SIM (ICCID) Local Mode egress + 15-digit registration IMEI (with built-in
// preset default IMEI) bindings encrypted under the current interactive Windows
// user's SID via DPAPI (%APPDATA%\MDD\local-proxy-pool.dpapi).
// It never touches HKLM, agent.json, or server-shared reader routing, performs
// zero idle writes when unchanged, and fails closed if existing encrypted state
// cannot be decrypted or parsed.
type dpapiProxyPoolStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)
	probeOpts *clientproxy.ProbeOptions

	mu            sync.Mutex
	loaded        bool
	unreadableErr error
	cached        clientproxy.PoolConfig
	lastCanonical string
}

func defaultDPAPIProxyPoolStore() *dpapiProxyPoolStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &dpapiProxyPoolStore{
			loaded:        true,
			unreadableErr: fmt.Errorf("local proxy pool config directory unavailable: %v", err),
			cached:        clientproxy.DefaultPoolConfig(),
		}
	}
	return newDPAPIProxyPoolStore(
		filepath.Join(baseDir, "MDD", "local-proxy-pool.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
}

func newDPAPIProxyPoolStore(path string, protect, unprotect func([]byte) ([]byte, error)) *dpapiProxyPoolStore {
	return &dpapiProxyPoolStore{
		path:      strings.TrimSpace(path),
		protect:   protect,
		unprotect: unprotect,
		cached:    clientproxy.DefaultPoolConfig(),
	}
}

func newInMemoryProxyPoolStoreForTest() *dpapiProxyPoolStore {
	cfg := clientproxy.DefaultPoolConfig()
	raw, _ := json.Marshal(cfg)
	return &dpapiProxyPoolStore{
		loaded:        true,
		cached:        cfg,
		lastCanonical: string(raw),
	}
}

func (s *dpapiProxyPoolStore) ensureLoadedLocked() error {
	if s.loaded {
		return s.unreadableErr
	}
	if s.path == "" {
		s.cached = clientproxy.DefaultPoolConfig()
		raw, _ := json.Marshal(s.cached)
		s.lastCanonical = string(raw)
		s.loaded = true
		return nil
	}
	rawFile, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.cached = clientproxy.DefaultPoolConfig()
			raw, _ := json.Marshal(s.cached)
			s.lastCanonical = string(raw)
			s.loaded = true
			s.unreadableErr = nil
			return nil
		}
		s.unreadableErr = fmt.Errorf("read local proxy pool failed: %w", err)
		return s.unreadableErr
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
	if err != nil {
		s.unreadableErr = fmt.Errorf("decode local proxy pool DPAPI envelope failed: %w", err)
		return s.unreadableErr
	}
	if s.unprotect == nil {
		s.unreadableErr = errors.New("DPAPI unprotect callback unavailable")
		return s.unreadableErr
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		s.unreadableErr = fmt.Errorf("decrypt local proxy pool DPAPI failed: %w", err)
		return s.unreadableErr
	}
	defer clear(plain)

	var cfg clientproxy.PoolConfig
	if err := json.Unmarshal(plain, &cfg); err != nil {
		s.unreadableErr = fmt.Errorf("parse local proxy pool JSON failed: %w", err)
		return s.unreadableErr
	}
	cfg.Normalize()
	canonical, err := json.Marshal(cfg)
	if err != nil {
		s.unreadableErr = err
		return err
	}
	s.cached = cfg
	s.lastCanonical = string(canonical)
	s.loaded = true
	s.unreadableErr = nil
	return nil
}

func (s *dpapiProxyPoolStore) commitLocked(next clientproxy.PoolConfig) error {
	if s.unreadableErr != nil {
		return fmt.Errorf("refusing to overwrite unreadable local proxy pool: %w", s.unreadableErr)
	}
	next.Normalize()
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	canonical := string(raw)
	if s.loaded && canonical == s.lastCanonical {
		clear(raw)
		s.cached = next.Clone()
		return nil // Zero idle writes when content is unchanged.
	}
	if s.path != "" {
		if s.protect == nil {
			clear(raw)
			return errors.New("DPAPI protect callback unavailable")
		}
		cipher, err := s.protect(raw)
		clear(raw)
		if err != nil {
			return err
		}
		dir := filepath.Dir(s.path)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		encoded := []byte(base64.StdEncoding.EncodeToString(cipher))
		tmpPath := s.path + ".tmp"
		if err := os.WriteFile(tmpPath, encoded, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmpPath, s.path); err != nil {
			_ = os.Remove(tmpPath)
			return err
		}
	} else {
		clear(raw)
	}
	s.cached = next.Clone()
	s.lastCanonical = canonical
	s.loaded = true
	return nil
}

func (s *dpapiProxyPoolStore) Snapshot() (clientproxy.PoolConfig, error) {
	if s == nil {
		return clientproxy.DefaultPoolConfig(), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return clientproxy.DefaultPoolConfig(), err
	}
	return s.cached.Clone(), nil
}

func (s *dpapiProxyPoolStore) UpsertProfile(p clientproxy.Profile) (clientproxy.Profile, error) {
	if s == nil {
		return clientproxy.Profile{}, errors.New("local proxy pool store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return clientproxy.Profile{}, err
	}
	next := s.cached.Clone()
	saved, err := next.UpsertProfile(p)
	if err != nil {
		return clientproxy.Profile{}, err
	}
	if err := s.commitLocked(next); err != nil {
		return clientproxy.Profile{}, err
	}
	return saved, nil
}

func (s *dpapiProxyPoolStore) DeleteProfile(id string) error {
	if s == nil {
		return errors.New("local proxy pool store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	next := s.cached.Clone()
	if err := next.DeleteProfile(id); err != nil {
		return err
	}
	return s.commitLocked(next)
}

func (s *dpapiProxyPoolStore) SaveBinding(cardID, imei, proxyID string) error {
	if s == nil {
		return errors.New("local proxy pool store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	next := s.cached.Clone()
	if err := next.SaveBinding(cardID, imei, proxyID); err != nil {
		return err
	}
	return s.commitLocked(next)
}

func (s *dpapiProxyPoolStore) RemoveCardBinding(cardID string) error {
	if s == nil {
		return errors.New("local proxy pool store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return err
	}
	next := s.cached.Clone()
	if !next.RemoveCardBinding(cardID) {
		return nil
	}
	return s.commitLocked(next)
}

func (s *dpapiProxyPoolStore) ResolveForCard(cardID, explicitIMEI string) (string, string, *clientproxy.Profile, error) {
	snap, err := s.Snapshot()
	if err != nil {
		return "", "", nil, err
	}
	return snap.ResolveForCard(cardID, explicitIMEI)
}

func (s *dpapiProxyPoolStore) ProbeProfile(ctx context.Context, p clientproxy.Profile, checkExit bool) clientproxy.TestResult {
	opts := clientproxy.ProbeOptions{CheckExit: checkExit}
	if s != nil && s.probeOpts != nil {
		opts = *s.probeOpts
	}
	return clientproxy.TestProfile(ctx, p, opts)
}

func (s *dpapiProxyPoolStore) ProbeAllProfiles(ctx context.Context, checkExit bool) (map[string]clientproxy.TestResult, error) {
	snap, err := s.Snapshot()
	if err != nil {
		return nil, err
	}
	opts := clientproxy.ProbeOptions{CheckExit: checkExit}
	if s != nil && s.probeOpts != nil {
		opts = *s.probeOpts
	}
	return clientproxy.TestProfilesBatch(ctx, snap.Profiles, opts, 4), nil
}

func (s *dpapiProxyPoolStore) ImportBatch(raw string, asChain bool, customName string) (added int, updated int, skipped int, err error) {
	if s == nil {
		return 0, 0, 0, errors.New("local proxy pool store unavailable")
	}
	if asChain {
		p := clientproxy.Profile{
			Name:  strings.TrimSpace(customName),
			Type:  clientproxy.ProfileTypeNode,
			Value: strings.TrimSpace(raw),
		}
		if _, err := s.UpsertProfile(p); err != nil {
			return 0, 0, 0, err
		}
		return 1, 0, 0, nil
	}
	profiles, skipCnt, parseErr := clientproxy.ParseBatchAndSubscriptionPayload([]byte(raw), "", strings.TrimSpace(customName))
	if parseErr != nil {
		return 0, 0, skipCnt, parseErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return 0, 0, skipCnt, err
	}
	next := s.cached.Clone()
	addCnt, updCnt, impErr := next.ImportBatchProfiles(profiles)
	if impErr != nil {
		return 0, 0, skipCnt, impErr
	}
	if err := s.commitLocked(next); err != nil {
		return 0, 0, skipCnt, err
	}
	return addCnt, updCnt, skipCnt, nil
}

func (s *dpapiProxyPoolStore) UpsertAndSyncSubscription(ctx context.Context, sub clientproxy.SubscriptionSource, dialViaProxyID string) (clientproxy.SubscriptionSource, int, error) {
	if s == nil {
		return clientproxy.SubscriptionSource{}, 0, errors.New("local proxy pool store unavailable")
	}
	snap, err := s.Snapshot()
	if err != nil {
		return clientproxy.SubscriptionSource{}, 0, err
	}
	var dialVia *clientproxy.Profile
	if pid := strings.TrimSpace(dialViaProxyID); pid != "" && !strings.EqualFold(pid, clientproxy.ModeDirect) {
		p, ok := snap.FindProfile(pid)
		if !ok {
			return clientproxy.SubscriptionSource{}, 0, clientproxy.ErrProfileNotFound
		}
		dialVia = p
	}
	opts := clientproxy.ProbeOptions{}
	if s.probeOpts != nil {
		opts = *s.probeOpts
	}
	payload, fetchErr := clientproxy.FetchSubscriptionPayload(ctx, sub.URL, dialVia, opts)
	if fetchErr != nil {
		return clientproxy.SubscriptionSource{}, 0, fetchErr
	}
	profiles, skipped, parseErr := clientproxy.ParseBatchAndSubscriptionPayload(payload, sub.ID, "")
	if parseErr != nil {
		return clientproxy.SubscriptionSource{}, skipped, parseErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return clientproxy.SubscriptionSource{}, skipped, err
	}
	next := s.cached.Clone()
	savedSub, syncErr := next.SyncSubscription(sub, profiles)
	if syncErr != nil {
		return clientproxy.SubscriptionSource{}, skipped, syncErr
	}
	if err := s.commitLocked(next); err != nil {
		return clientproxy.SubscriptionSource{}, skipped, err
	}
	return savedSub, skipped, nil
}

func (s *dpapiProxyPoolStore) DeleteSubscription(subID string) (removedNodes int, keptBound int, err error) {
	if s == nil {
		return 0, 0, errors.New("local proxy pool store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureLoadedLocked(); err != nil {
		return 0, 0, err
	}
	next := s.cached.Clone()
	rem, kept := next.DeleteSubscription(subID)
	if err := s.commitLocked(next); err != nil {
		return 0, 0, err
	}
	return rem, kept, nil
}
