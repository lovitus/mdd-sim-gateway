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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

const (
	maxNotifyDedupEntries = 512
	maxNotifyReceiptLog   = 20
	maxNotifyQueueSize    = 64
	notifyFaultCooldown   = 60 * time.Second
)

// coreNotifyScope binds session-scoped Core event forwarding consent, dedup
// state, attention ownership, and in-flight work to the exact Core base URL,
// account/principal identity, and authentication generation so logout/re-login
// never leaks consent or attention across accounts.
type coreNotifyScope struct {
	BaseURL          string
	Operator         string
	AccountID        string
	PrincipalID      string
	Role             string
	OwnerKey         string
	PreviousOwnerKey string
	AuthSessionGen   uint64
	ExplicitLogout   bool
}

func (s coreNotifyScope) Valid() bool {
	return strings.TrimSpace(s.BaseURL) != "" && strings.TrimSpace(s.Operator) != "" && s.AuthSessionGen > 0
}

func (s coreNotifyScope) Key() string {
	identity := strings.TrimSpace(s.OwnerKey)
	if identity == "" {
		identity = strings.ToLower(strings.TrimSpace(s.BaseURL)) + "|" + strings.TrimSpace(s.Operator)
	}
	return identity + "|" + strconv.FormatUint(s.AuthSessionGen, 10)
}

// desktopNotifyConfig persists Telegram and SMTP forwarding configuration in
// DPAPI (%APPDATA%\MDD\local-notify.dpapi). Note: ForwardRemoteEvents is NEVER
// persisted as true across restarts — it is strictly session-scoped opt-in bound
// to coreNotifyScope so desktop forwarding never silently duplicates Core server
// notifications or leaks across accounts.
type desktopNotifyConfig struct {
	SchemaVersion     int                         `json:"schema_version"`
	Enabled           bool                        `json:"enabled"`
	TelegramEnabled   bool                        `json:"telegram_enabled"`
	Telegram          clientnotify.TelegramConfig `json:"telegram"`
	TelegramProxyID   string                      `json:"telegram_proxy_id,omitempty"`
	EmailEnabled      bool                        `json:"email_enabled"`
	Email             clientnotify.EmailConfig    `json:"email"`
	EmailProxyID      string                      `json:"email_proxy_id,omitempty"`
	NotifyIncomingSMS bool                        `json:"notify_incoming_sms"`
	NotifyMissedCall  bool                        `json:"notify_missed_call"`
	NotifyFaultAlert  bool                        `json:"notify_fault_alert"`
	Receipts          []notifyDeliveryReceipt     `json:"receipts,omitempty"`
}

func defaultDesktopNotifyConfig() desktopNotifyConfig {
	return desktopNotifyConfig{
		SchemaVersion:     1,
		NotifyIncomingSMS: true,
		NotifyMissedCall:  true,
		NotifyFaultAlert:  true,
		Email: clientnotify.EmailConfig{
			Port:     587,
			Security: clientnotify.SecurityAuto,
		},
	}
}

// notifyDeliveryReceipt is strictly allowlisted — never contains BotToken,
// SMTP passwords, raw SMS bodies, phone numbers, or ICCIDs.
type notifyDeliveryReceipt struct {
	At         time.Time `json:"at"`
	EventKind  string    `json:"event_kind"`
	Channel    string    `json:"channel"`
	OK         bool      `json:"ok"`
	Code       string    `json:"code"`
	HTTPStatus int       `json:"http_status,omitempty"`
	LatencyMS  int64     `json:"latency_ms,omitempty"`
	Summary    string    `json:"summary,omitempty"`
}

type desktopNotifyEvent struct {
	DedupKey  string
	Source    string // "local" | "core"
	CoreScope coreNotifyScope
	Kind      string // "incoming_sms" | "missed_call" | "fault_alert" | "test"
	Title     string
	Body      string
}

type desktopNotifyEngine struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)
	deliverFn func(context.Context, clientnotify.DeliverRequest, clientnotify.DeliverOptions) clientnotify.DeliverResult
	proxyFn   func(proxyID string) (*clientproxy.Profile, error)

	mu                  sync.Mutex
	loaded              bool
	unreadableErr       error
	lastPersistErr      error
	droppedQueueCount   uint64
	cfg                 desktopNotifyConfig
	appliedCoreAuthGen  uint64
	currentCoreScope    coreNotifyScope
	remoteConsentScope  coreNotifyScope
	forwardRemoteEvents bool // session-only opt-in scoped to remoteConsentScope
	remoteCtx           context.Context
	remoteCancel        context.CancelFunc
	lastCanonical       string
	dedupSet            map[string]struct{}
	dedupOrder          []string
	lastFaultAt         map[string]time.Time
	receipts            []notifyDeliveryReceipt
	onReceipt           func()
	queue               chan desktopNotifyEvent
	workerCtx           context.Context
	workerCancel        context.CancelFunc
	workerDone          chan struct{}
	workerOnce          sync.Once
	closeOnce           sync.Once
	closed              bool
}

func defaultDesktopNotifyEngine(proxyFn func(string) (*clientproxy.Profile, error)) *desktopNotifyEngine {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return &desktopNotifyEngine{
			loaded:        true,
			unreadableErr: fmt.Errorf("local notify config directory unavailable: %v", err),
			cfg:           defaultDesktopNotifyConfig(),
			deliverFn:     clientnotify.Deliver,
			proxyFn:       proxyFn,
			dedupSet:      make(map[string]struct{}),
			lastFaultAt:   make(map[string]time.Time),
		}
	}
	return newDesktopNotifyEngine(
		filepath.Join(baseDir, "MDD", "local-notify.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
		clientnotify.Deliver,
		proxyFn,
	)
}

func newDesktopNotifyEngine(
	path string,
	protect, unprotect func([]byte) ([]byte, error),
	deliverFn func(context.Context, clientnotify.DeliverRequest, clientnotify.DeliverOptions) clientnotify.DeliverResult,
	proxyFn func(string) (*clientproxy.Profile, error),
) *desktopNotifyEngine {
	if deliverFn == nil {
		deliverFn = clientnotify.Deliver
	}
	wCtx, wCancel := context.WithCancel(context.Background())
	return &desktopNotifyEngine{
		path:         strings.TrimSpace(path),
		protect:      protect,
		unprotect:    unprotect,
		deliverFn:    deliverFn,
		proxyFn:      proxyFn,
		cfg:          defaultDesktopNotifyConfig(),
		dedupSet:     make(map[string]struct{}),
		lastFaultAt:  make(map[string]time.Time),
		queue:        make(chan desktopNotifyEvent, maxNotifyQueueSize),
		workerCtx:    wCtx,
		workerCancel: wCancel,
		workerDone:   make(chan struct{}),
	}
}

func (e *desktopNotifyEngine) startWorker() {
	if e == nil {
		return
	}
	e.workerOnce.Do(func() {
		if e.queue == nil {
			e.queue = make(chan desktopNotifyEvent, maxNotifyQueueSize)
		}
		if e.workerCtx == nil || e.workerCancel == nil {
			e.workerCtx, e.workerCancel = context.WithCancel(context.Background())
		}
		if e.workerDone == nil {
			e.workerDone = make(chan struct{})
		}
		go func() {
			defer close(e.workerDone)
			for {
				select {
				case <-e.workerCtx.Done():
					return
				case ev := <-e.queue:
					deliverCtx, cancel := context.WithTimeout(e.workerCtx, 25*time.Second)
					e.Dispatch(deliverCtx, ev)
					cancel()
				}
			}
		}()
	})
}

// Enqueue submits an event to the bounded fixed-concurrency notification worker
// (cap 64) instead of spawning unbounded goroutines per event (M4).
func (e *desktopNotifyEngine) Enqueue(ev desktopNotifyEvent) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return false
	}
	wCtx := e.workerCtx
	e.mu.Unlock()
	e.startWorker()
	var stopCh <-chan struct{}
	if wCtx != nil {
		stopCh = wCtx.Done()
	}
	select {
	case e.queue <- ev:
		return true
	case <-stopCh:
		return false
	default:
		// M4: Track queue overflow visibly instead of silently discarding notifications.
		e.mu.Lock()
		e.droppedQueueCount++
		cb := e.onReceipt
		e.mu.Unlock()
		if cb != nil {
			cb()
		}
		return false
	}
}

// HealthStatus returns the number of notifications dropped due to a full
// bounded delivery queue and the latest durable DPAPI read/write error (M4).
func (e *desktopNotifyEngine) HealthStatus() (dropped uint64, persistErr error) {
	if e == nil {
		return 0, errors.New("notify engine unavailable")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.ensureLoadedLocked()
	if e.unreadableErr != nil {
		return e.droppedQueueCount, e.unreadableErr
	}
	return e.droppedQueueCount, e.lastPersistErr
}

func (e *desktopNotifyEngine) Close() {
	if e == nil {
		return
	}
	e.closeOnce.Do(func() {
		e.mu.Lock()
		e.closed = true
		if e.remoteCancel != nil {
			e.remoteCancel()
			e.remoteCancel = nil
			e.remoteCtx = nil
		}
		wCancel := e.workerCancel
		doneCh := e.workerDone
		e.mu.Unlock()
		if wCancel != nil {
			wCancel()
		}
		// Only wait on workerDone if worker was actually started.
		notStarted := false
		e.workerOnce.Do(func() { notStarted = true })
		if !notStarted && doneCh != nil {
			select {
			case <-doneCh:
			case <-time.After(5 * time.Second):
			}
		}
	})
}

func (e *desktopNotifyEngine) ensureLoadedLocked() error {
	if e.loaded {
		return e.unreadableErr
	}
	if e.path == "" {
		e.unreadableErr = errors.New("local notify config path unavailable")
		e.loaded = true
		return e.unreadableErr
	}
	rawFile, err := os.ReadFile(e.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			e.cfg = defaultDesktopNotifyConfig()
			raw, _ := json.Marshal(e.cfg)
			e.lastCanonical = string(raw)
			e.loaded = true
			return nil
		}
		e.unreadableErr = fmt.Errorf("read local notify config failed: %w", err)
		e.loaded = true
		return e.unreadableErr
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(rawFile)))
	if err != nil {
		e.unreadableErr = fmt.Errorf("decode local notify DPAPI envelope failed: %w", err)
		e.loaded = true
		return e.unreadableErr
	}
	if e.unprotect == nil {
		e.unreadableErr = errors.New("DPAPI unprotect callback unavailable")
		e.loaded = true
		return e.unreadableErr
	}
	plain, err := e.unprotect(cipher)
	if err != nil {
		e.unreadableErr = fmt.Errorf("decrypt local notify DPAPI failed: %w", err)
		e.loaded = true
		return e.unreadableErr
	}
	defer clear(plain)

	var loaded desktopNotifyConfig
	if err := json.Unmarshal(plain, &loaded); err != nil {
		e.unreadableErr = fmt.Errorf("parse local notify JSON failed: %w", err)
		e.loaded = true
		return e.unreadableErr
	}
	if loaded.SchemaVersion == 0 {
		loaded.SchemaVersion = 1
	}
	if len(loaded.Receipts) > maxNotifyReceiptLog {
		loaded.Receipts = loaded.Receipts[:maxNotifyReceiptLog]
	}
	canonical, _ := json.Marshal(loaded)
	e.cfg = loaded
	e.receipts = append([]notifyDeliveryReceipt(nil), loaded.Receipts...)
	e.lastCanonical = string(canonical)
	e.loaded = true
	return nil
}

func (e *desktopNotifyEngine) syncCoreScopeLocked(scope coreNotifyScope) {
	if scope.AuthSessionGen > 0 {
		if scope.AuthSessionGen < e.appliedCoreAuthGen {
			return
		}
		e.appliedCoreAuthGen = scope.AuthSessionGen
	}
	if scope == e.currentCoreScope {
		return
	}
	if e.remoteCancel != nil {
		e.remoteCancel()
		e.remoteCancel = nil
		e.remoteCtx = nil
	}
	e.currentCoreScope = scope
	e.forwardRemoteEvents = false
	e.remoteConsentScope = coreNotifyScope{}

	// Purge Core-scoped dedup and fault-cooldown entries on any auth/session change.
	keptOrder := e.dedupOrder[:0]
	for _, k := range e.dedupOrder {
		if strings.HasPrefix(k, "core|") || strings.HasPrefix(k, "core:") {
			delete(e.dedupSet, k)
			continue
		}
		keptOrder = append(keptOrder, k)
	}
	e.dedupOrder = keptOrder
	for k := range e.lastFaultAt {
		if strings.HasPrefix(k, "core|") || strings.HasPrefix(k, "core:") {
			delete(e.lastFaultAt, k)
		}
	}
	if scope.Valid() {
		e.remoteCtx, e.remoteCancel = context.WithCancel(context.Background())
	}
}

func (e *desktopNotifyEngine) SyncCoreScope(scope coreNotifyScope) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.syncCoreScopeLocked(scope)
	e.mu.Unlock()
}

func (e *desktopNotifyEngine) Config() (desktopNotifyConfig, bool, error) {
	if e == nil {
		return defaultDesktopNotifyConfig(), false, errors.New("notify engine unavailable")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ensureLoadedLocked(); err != nil {
		return defaultDesktopNotifyConfig(), false, err
	}
	fwd := e.forwardRemoteEvents && e.currentCoreScope.Valid() && e.remoteConsentScope == e.currentCoreScope
	return e.cfg, fwd, nil
}

func (e *desktopNotifyEngine) SetForwardRemoteEvents(scope coreNotifyScope, enabled bool) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.syncCoreScopeLocked(scope)
	if enabled && scope.Valid() && scope == e.currentCoreScope {
		e.forwardRemoteEvents = true
		e.remoteConsentScope = scope
		return true
	}
	e.forwardRemoteEvents = false
	e.remoteConsentScope = coreNotifyScope{}
	return false
}

func (e *desktopNotifyEngine) ForwardRemoteEnabledFor(scope coreNotifyScope) bool {
	if e == nil || !scope.Valid() {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.forwardRemoteEvents && e.currentCoreScope == scope && e.remoteConsentScope == scope
}

func (e *desktopNotifyEngine) SaveConfig(next desktopNotifyConfig) error {
	if e == nil {
		return errors.New("notify engine unavailable")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ensureLoadedLocked(); err != nil {
		return err
	}
	if next.SchemaVersion == 0 {
		next.SchemaVersion = 1
	}
	if len(next.Receipts) == 0 && len(e.receipts) > 0 {
		next.Receipts = append([]notifyDeliveryReceipt(nil), e.receipts...)
	}
	return e.commitConfigLocked(next)
}

func (e *desktopNotifyEngine) commitConfigLocked(next desktopNotifyConfig) error {
	if next.SchemaVersion == 0 {
		next.SchemaVersion = 1
	}
	if len(next.Receipts) > maxNotifyReceiptLog {
		next.Receipts = next.Receipts[:maxNotifyReceiptLog]
	}
	raw, err := json.Marshal(next)
	if err != nil {
		e.lastPersistErr = err
		return err
	}
	canonical := string(raw)
	if canonical == e.lastCanonical && e.lastPersistErr == nil {
		clear(raw)
		e.cfg = next
		return nil
	}
	if e.protect == nil {
		clear(raw)
		err = errors.New("DPAPI protect callback unavailable")
		e.lastPersistErr = err
		return err
	}
	cipher, err := e.protect(raw)
	clear(raw)
	if err != nil {
		e.lastPersistErr = err
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.path), 0o700); err != nil {
		e.lastPersistErr = err
		return err
	}
	tmpPath := e.path + ".tmp"
	if err := os.WriteFile(tmpPath, []byte(base64.StdEncoding.EncodeToString(cipher)), 0o600); err != nil {
		e.lastPersistErr = err
		return err
	}
	if err := os.Rename(tmpPath, e.path); err != nil {
		_ = os.Remove(tmpPath)
		e.lastPersistErr = err
		return err
	}
	e.cfg = next
	e.lastCanonical = canonical
	e.lastPersistErr = nil
	return nil
}

func (e *desktopNotifyEngine) Receipts() []notifyDeliveryReceipt {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.ensureLoadedLocked()
	return append([]notifyDeliveryReceipt(nil), e.receipts...)
}

func (e *desktopNotifyEngine) SetOnReceipt(fn func()) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.onReceipt = fn
	e.mu.Unlock()
}

func (e *desktopNotifyEngine) recordReceipt(kind string, res clientnotify.DeliverResult) {
	summary := "OK"
	if !res.OK {
		// Allowlisted non-secret error summary: prefer code + HTTP status only.
		summary = firstNonEmpty(res.Code, "delivery_failed")
		if res.HTTPStatus > 0 {
			summary = fmt.Sprintf("%s (HTTP %d)", summary, res.HTTPStatus)
		}
	}
	rec := notifyDeliveryReceipt{
		At:         time.Now().UTC(),
		EventKind:  kind,
		Channel:    res.Channel,
		OK:         res.OK,
		Code:       res.Code,
		HTTPStatus: res.HTTPStatus,
		LatencyMS:  res.LatencyMS,
		Summary:    summary,
	}
	e.mu.Lock()
	_ = e.ensureLoadedLocked()
	e.receipts = append([]notifyDeliveryReceipt{rec}, e.receipts...)
	if len(e.receipts) > maxNotifyReceiptLog {
		e.receipts = e.receipts[:maxNotifyReceiptLog]
	}
	if e.unreadableErr == nil && e.path != "" && e.protect != nil {
		nextCfg := e.cfg
		nextCfg.Receipts = append([]notifyDeliveryReceipt(nil), e.receipts...)
		_ = e.commitConfigLocked(nextCfg)
	}
	cb := e.onReceipt
	e.mu.Unlock()
	if cb != nil {
		cb()
	}
}

// resolveBoundProxy enforces fail-closed proxy resolution: whenever a non-empty
// proxyID is configured, missing/unreadable proxy pool entries MUST fail with
// proxy_binding_unavailable rather than silently falling back to direct egress.
func (e *desktopNotifyEngine) resolveBoundProxy(channel, proxyID string) (*clientproxy.Profile, *clientnotify.DeliverResult) {
	id := strings.TrimSpace(proxyID)
	if id == "" {
		return nil, nil
	}
	if e.proxyFn == nil {
		return nil, &clientnotify.DeliverResult{
			Channel: channel,
			OK:      false,
			Code:    "proxy_binding_unavailable",
			Error:   "proxy pool resolver unavailable for configured proxy binding",
		}
	}
	prof, err := e.proxyFn(id)
	if err != nil {
		return nil, &clientnotify.DeliverResult{
			Channel: channel,
			OK:      false,
			Code:    "proxy_binding_unavailable",
			Error:   err.Error(),
		}
	}
	if prof == nil {
		return nil, &clientnotify.DeliverResult{
			Channel: channel,
			OK:      false,
			Code:    "proxy_binding_unavailable",
			Error:   fmt.Sprintf("configured proxy profile %q not found", id),
		}
	}
	return prof, nil
}

func (e *desktopNotifyEngine) TestChannel(ctx context.Context, cfg desktopNotifyConfig, channel string) clientnotify.DeliverResult {
	var req clientnotify.DeliverRequest
	req.Channel = channel
	req.Title = "MDD Agent 桌面端测试通知"
	req.Body = "这是一条来自 Windows MDD Agent 本机通知转发的连通性测试消息。"
	switch channel {
	case clientnotify.ChannelTelegram:
		tg := cfg.Telegram
		req.Telegram = &tg
		prof, failRes := e.resolveBoundProxy(channel, cfg.TelegramProxyID)
		if failRes != nil {
			e.recordReceipt("test", *failRes)
			return *failRes
		}
		req.ProxyProfile = prof
	case clientnotify.ChannelEmail:
		em := cfg.Email
		req.Email = &em
		prof, failRes := e.resolveBoundProxy(channel, cfg.EmailProxyID)
		if failRes != nil {
			e.recordReceipt("test", *failRes)
			return *failRes
		}
		req.ProxyProfile = prof
	}
	res := e.deliverFn(ctx, req, clientnotify.DeliverOptions{})
	e.recordReceipt("test", res)
	return res
}

// Dispatch evaluates auth-scoped remote consent, dedup, fault cooldown, and
// fail-closed proxy bindings BEFORE independently fanning out to Telegram/SMTP.
func (e *desktopNotifyEngine) Dispatch(ctx context.Context, ev desktopNotifyEvent) []clientnotify.DeliverResult {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	if err := e.ensureLoadedLocked(); err != nil {
		e.mu.Unlock()
		return nil
	}
	cfg := e.cfg
	if !cfg.Enabled || (!cfg.TelegramEnabled && !cfg.EmailEnabled) {
		e.mu.Unlock()
		return nil
	}
	isCore := strings.EqualFold(ev.Source, "core")
	var remoteCtx context.Context
	if isCore {
		if !ev.CoreScope.Valid() || !e.forwardRemoteEvents ||
			ev.CoreScope != e.remoteConsentScope || ev.CoreScope != e.currentCoreScope || e.remoteCtx == nil {
			e.mu.Unlock()
			return nil
		}
		remoteCtx = e.remoteCtx
	}
	dedupPrefix := ""
	if isCore {
		dedupPrefix = "core|" + ev.CoreScope.Key() + "|"
	}
	switch ev.Kind {
	case "incoming_sms":
		if !cfg.NotifyIncomingSMS {
			e.mu.Unlock()
			return nil
		}
	case "missed_call":
		if !cfg.NotifyMissedCall {
			e.mu.Unlock()
			return nil
		}
	case "fault_alert":
		if !cfg.NotifyFaultAlert {
			e.mu.Unlock()
			return nil
		}
		coolKey := dedupPrefix + firstNonEmpty(ev.DedupKey, ev.Title)
		if prev, ok := e.lastFaultAt[coolKey]; ok && time.Since(prev) < notifyFaultCooldown {
			e.mu.Unlock()
			return nil
		}
		e.lastFaultAt[coolKey] = time.Now()
	}
	// 512-event LRU dedup scoped per Core auth session BEFORE independent per-channel fan-out.
	if ev.Kind != "fault_alert" && strings.TrimSpace(ev.DedupKey) != "" {
		dk := dedupPrefix + strings.TrimSpace(ev.DedupKey)
		if _, dup := e.dedupSet[dk]; dup {
			e.mu.Unlock()
			return nil
		}
		e.dedupSet[dk] = struct{}{}
		e.dedupOrder = append(e.dedupOrder, dk)
		for len(e.dedupOrder) > maxNotifyDedupEntries {
			evict := e.dedupOrder[0]
			e.dedupOrder = e.dedupOrder[1:]
			delete(e.dedupSet, evict)
		}
	}
	e.mu.Unlock()

	deliverCtx := ctx
	var cancelDeliver context.CancelFunc
	if isCore && remoteCtx != nil {
		deliverCtx, cancelDeliver = context.WithCancel(ctx)
		stopWatch := context.AfterFunc(remoteCtx, cancelDeliver)
		defer func() {
			stopWatch()
			cancelDeliver()
		}()
		if remoteCtx.Err() != nil {
			return nil
		}
	}

	type channelWork struct {
		req     clientnotify.DeliverRequest
		failRes *clientnotify.DeliverResult
	}
	var works []channelWork
	if cfg.TelegramEnabled {
		tg := cfg.Telegram
		prof, failRes := e.resolveBoundProxy(clientnotify.ChannelTelegram, cfg.TelegramProxyID)
		works = append(works, channelWork{
			req: clientnotify.DeliverRequest{
				Channel:      clientnotify.ChannelTelegram,
				Title:        ev.Title,
				Body:         ev.Body,
				Telegram:     &tg,
				ProxyProfile: prof,
			},
			failRes: failRes,
		})
	}
	if cfg.EmailEnabled {
		em := cfg.Email
		prof, failRes := e.resolveBoundProxy(clientnotify.ChannelEmail, cfg.EmailProxyID)
		works = append(works, channelWork{
			req: clientnotify.DeliverRequest{
				Channel:      clientnotify.ChannelEmail,
				Title:        ev.Title,
				Body:         ev.Body,
				Email:        &em,
				ProxyProfile: prof,
			},
			failRes: failRes,
		})
	}

	// Fixed-concurrency sequential delivery across configured channels inside the
	// bounded worker (M4) so bursts never spawn unbounded goroutines.
	results := make([]clientnotify.DeliverResult, len(works))
	for i, work := range works {
		if work.failRes != nil {
			results[i] = *work.failRes
			e.recordReceipt(ev.Kind, *work.failRes)
			continue
		}
		res := e.deliverFn(deliverCtx, work.req, clientnotify.DeliverOptions{})
		results[i] = res
		e.recordReceipt(ev.Kind, res)
	}
	return results
}
