// Package agentsim owns one high-level SIM authentication session per live
// PC/SC card attachment. It does not expose general APDU transport.
package agentsim

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
)

type Card interface {
	BeginTransaction() error
	EndTransaction() error
	Transmit([]byte) ([]byte, error)
	Close() error
}

type Connector interface {
	Connect(readerName string) (Card, error)
}

// ExclusiveConnector is implemented by connectors that can enforce exclusive
// WinSCard/PC/SC ownership without falling back to ShareShared.
type ExclusiveConnector interface {
	Connector
	ConnectExclusive(readerName string) (Card, error)
}

type PINResolver interface {
	PINForCard(context.Context, string) (string, error)
}

type PINResolverFunc func(context.Context, string) (string, error)

func (function PINResolverFunc) PINForCard(ctx context.Context, cardID string) (string, error) {
	return function(ctx, cardID)
}

type SessionView struct {
	ReaderName        string
	SessionGeneration string
	CardID            string
	Exclusive         bool
	SIM               *agentlink.ReaderSIMFact
	EUICC             *agentlink.EUICCFact
	SecureElements    []agentlink.EUICCSlotFact
}

// CardReadback is a fresh, read-only observation of one exact PC/SC session.
// It deliberately contains no PIN or raw APDU data.
type CardReadback struct {
	ReaderName        string
	SessionGeneration string
	CardID            string
	SIM               *agentlink.ReaderSIMFact
	ATR               []byte
	ATRHash           string
	EUICC             *agentlink.EUICCFact
	SecureElements    []agentlink.EUICCSlotFact
}

type readerReadbackError struct {
	code string
	err  error
}

func (failure readerReadbackError) Error() string { return failure.err.Error() }
func (failure readerReadbackError) Unwrap() error { return failure.err }

func readbackFailure(code string, err error) error {
	return readerReadbackError{code: code, err: err}
}

func readerReadbackErrorCode(err error) string {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "reader_readback_interrupted"
	}
	var failure readerReadbackError
	if errors.As(err, &failure) {
		return failure.code
	}
	return "reader_readback_failed"
}

type Manager struct {
	connector       Connector
	pins            PINResolver
	mutateProfile   func(context.Context, Card, []byte, string, agentlink.EUICCProfileAction, string) error
	downloadProfile func(context.Context, Card, agentlink.EUICCDownloadRequest, []byte,
		func(agentlink.EUICCDownloadStage), func(*agentlink.EUICCDownloadMetadata)) error
	discoverProfiles      func(context.Context, Card, agentlink.EUICCDiscoveryRequest, []byte) (string, []agentlink.EUICCDiscoveryEntry, error)
	listNotifications     func(context.Context, Card, []byte) ([]agentlink.EUICCNotificationEntry, error)
	deliverNotification   func(context.Context, Card, []byte, agentlink.EUICCNotificationEntry) (bool, bool, error)
	removeNotification    func(context.Context, Card, []byte, agentlink.EUICCNotificationEntry) (bool, error)
	downloadStore         *DownloadStore
	downloadTimeout       time.Duration
	downloadMu            sync.Mutex
	downloads             map[string]*downloadJob
	latestDownloads       map[string]agentlink.EUICCDownloadFact
	activeDownloadOps     map[string]int
	activeDownloadWorkers atomic.Int32
	downloadExecHook      func(context.Context, Card, agentlink.EUICCDownloadRequest, []byte, *ProxySOCKS5, func(agentlink.EUICCDownloadStage), func(*agentlink.EUICCDownloadMetadata)) error
	beforeMarkHook        func(string, agentlink.EUICCDownloadJob)
	mu                    sync.RWMutex
	requireExclusive      func(string) bool
	sessions              map[string]*session
	closing               map[*session]struct{}
	refreshExpected       map[string]string
	pinMu                 sync.Mutex
	pinFailed             map[string][sha256.Size]byte
}

type session struct {
	metadataRecoveryAttempts int
	metadataRecoveryNext     time.Time
	readerName               string
	generation               string
	cardID                   string
	exclusive                bool
	simIdentity              *agentlink.ReaderSIMFact
	secureElements           []secureElement
	atr                      []byte
	dirCache                 dirAIDCache
	card                     Card
	active                   atomic.Bool
	operation                sync.Mutex
	refresh                  chan struct{}
	refreshOnce              sync.Once
	closed                   chan struct{}
	closedOnce               sync.Once
	closeMu                  sync.Mutex
	closeErr                 error
	ctx                      context.Context
}

var errEUICCProfileChanged = errors.New("eUICC profile changed; reconnecting card session")

func NewManager(connector Connector, pins PINResolver) (*Manager, error) {
	return NewManagerWithDownloadStore(connector, pins, nil)
}

func NewManagerWithDownloadStore(connector Connector, pins PINResolver, store *DownloadStore) (*Manager, error) {
	if connector == nil {
		return nil, errors.New("SIM card connector is required")
	}
	if store != nil {
		if err := store.RecoverInterrupted(time.Now()); err != nil {
			return nil, fmt.Errorf("recover interrupted eUICC downloads: %w", err)
		}
	}
	return &Manager{
		connector: connector, pins: pins, mutateProfile: mutateEUICCProfile,
		downloadProfile: downloadEUICCProfile, downloadStore: store, downloadTimeout: 5 * time.Minute,
		discoverProfiles: func(ctx context.Context, card Card, request agentlink.EUICCDiscoveryRequest,
			aid []byte) (string, []agentlink.EUICCDiscoveryEntry, error) {
			return discoverEUICCProfiles(ctx, card, request, aid, nil)
		},
		listNotifications: listEUICCNotifications, deliverNotification: deliverEUICCNotification,
		removeNotification: removeEUICCNotification,
		downloads:          make(map[string]*downloadJob),
		latestDownloads:    make(map[string]agentlink.EUICCDownloadFact),
		sessions:           make(map[string]*session),
		pinFailed:          make(map[string][sha256.Size]byte),
	}, nil
}

func (manager *Manager) HasSession(readerName, cardID, generation string) bool {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	current := manager.sessions[generation]
	return current != nil && current.active.Load() && current.readerName == readerName && current.cardID == cardID
}

func (manager *Manager) ClearPINFailure(cardID string) {
	manager.pinMu.Lock()
	defer manager.pinMu.Unlock()
	delete(manager.pinFailed, cardID)
}

// SetExclusiveReaderPolicy configures a predicate indicating which readers
// MUST acquire an exclusive PC/SC handle with zero ShareShared fallback.
func (manager *Manager) SetExclusiveReaderPolicy(fn func(readerName string) bool) {
	if manager == nil {
		return
	}
	manager.mu.Lock()
	manager.requireExclusive = fn
	manager.mu.Unlock()
}

// Run implements agentreader.SessionRunner. A reader name is used only to
// connect the current attachment; routing subsequently requires both the
// monitor generation and the discovered ICCID.
func (manager *Manager) Run(ctx context.Context, reader agentreader.Reader) error {
	if !reader.CardPresent || reader.Name == "" || reader.SessionGeneration == "" {
		return errors.New("invalid present-card session")
	}
	manager.mu.RLock()
	needExclusive := manager.requireExclusive != nil && manager.requireExclusive(reader.Name)
	manager.mu.RUnlock()

	var card Card
	var err error
	acquiredExclusive := false
	if needExclusive {
		ec, ok := manager.connector.(ExclusiveConnector)
		if !ok {
			return errors.New("connect PC/SC card exclusively: exclusive connector unavailable")
		}
		card, err = ec.ConnectExclusive(reader.Name)
		if err != nil {
			return fmt.Errorf("connect PC/SC card exclusively: %w", err)
		}
		if probe, ok := card.(interface{ IsExclusive() bool }); ok {
			if !probe.IsExclusive() {
				_ = card.Close()
				return errors.New("connect PC/SC card exclusively: card handle is not exclusive")
			}
			acquiredExclusive = true
		} else {
			acquiredExclusive = true
		}
	} else {
		card, err = manager.connector.Connect(reader.Name)
		if err != nil {
			return fmt.Errorf("connect PC/SC card: %w", err)
		}
		if probe, ok := card.(interface{ IsExclusive() bool }); ok {
			acquiredExclusive = probe.IsExclusive()
		}
	}
	current := &session{
		readerName: reader.Name, generation: reader.SessionGeneration, card: card, exclusive: acquiredExclusive,
		refresh: make(chan struct{}), closed: make(chan struct{}), ctx: ctx,
		atr: append([]byte(nil), reader.ATR...),
	}
	defer current.markClosed()
	current.active.Store(true)
	// Identity discovery is best effort: an empty eUICC legitimately has no
	// active profile ICCID, but must remain visible as a live attachment.
	if err := card.BeginTransaction(); err != nil {
		_ = card.Close()
		return fmt.Errorf("begin identity transaction: %w", err)
	}
	cardID, identityErr := readICCID(ctx, card)
	if identityErr != nil && !errors.Is(identityErr, errIdentityUnavailable) {
		endErr := card.EndTransaction()
		_ = card.Close()
		return errors.Join(fmt.Errorf("read card identity: %w", identityErr), endErr)
	}
	var simIdentity *agentlink.ReaderSIMFact
	if identityErr == nil {
		identity := readReaderSIMIdentity(ctx, card)
		simIdentity = &identity
	}
	initCtx := withChannelCloseFail(ctx, func() { current.invalidateLocked(true) })
	secureElements, inspectErr := inspectSecureElements(initCtx, card)
	endErr := card.EndTransaction()
	manager.mu.Lock()
	expected := manager.refreshExpected[reader.Name] == reader.SessionGeneration
	if !expected {
		delete(manager.refreshExpected, reader.Name)
	}
	manager.mu.Unlock()
	if expected && (inspectErr != nil || len(secureElements) == 0) {
		return errors.Join(errEUICCProfileChanged, inspectErr, endErr, card.Close())
	}
	if errors.Is(inspectErr, errEUICCChannelPoisoned) || !current.active.Load() {
		return errors.Join(inspectErr, endErr, card.Close())
	}
	if identityErr == nil {
		current.cardID = cardID
		current.simIdentity = simIdentity
	}
	current.secureElements = secureElements
	if endErr != nil {
		_ = card.Close()
		return fmt.Errorf("end identity transaction: %w", endErr)
	}

	manager.mu.Lock()
	if _, exists := manager.sessions[current.generation]; exists {
		manager.mu.Unlock()
		_ = card.Close()
		return fmt.Errorf("duplicate SIM session generation %q", current.generation)
	}
	manager.sessions[current.generation] = current
	delete(manager.refreshExpected, reader.Name)
	manager.mu.Unlock()

	runErr := ctx.Err()
	if runErr == nil {
		select {
		case <-ctx.Done():
			runErr = ctx.Err()
		case <-current.refresh:
			runErr = errEUICCProfileChanged
		}
	}
	manager.mu.Lock()
	if errors.Is(runErr, errEUICCProfileChanged) && len(current.secureElements) > 0 {
		if manager.refreshExpected == nil {
			manager.refreshExpected = make(map[string]string)
		}
		manager.refreshExpected[current.readerName] = current.generation
	}
	if manager.sessions[current.generation] == current {
		delete(manager.sessions, current.generation)
	}
	if manager.closing == nil {
		manager.closing = make(map[*session]struct{})
	}
	manager.closing[current] = struct{}{}
	current.active.Store(false)
	manager.mu.Unlock()
	current.operation.Lock()
	current.dirCache.invalidate()
	closeErr := card.Close()
	current.setCloseErr(closeErr)
	current.operation.Unlock()
	manager.mu.Lock()
	delete(manager.closing, current)
	manager.mu.Unlock()
	return errors.Join(runErr, closeErr)
}

func (current *session) setCloseErr(err error) {
	if current == nil {
		return
	}
	current.closeMu.Lock()
	current.closeErr = err
	current.closeMu.Unlock()
}

func (current *session) getCloseErr() error {
	if current == nil {
		return nil
	}
	current.closeMu.Lock()
	defer current.closeMu.Unlock()
	return current.closeErr
}

func (current *session) markClosed() {
	if current == nil || current.closed == nil {
		return
	}
	current.closedOnce.Do(func() {
		close(current.closed)
	})
}

// invalidateLocked synchronously disables further APDU/ES10 admission while the
// caller still holds current.operation, then signals physical session teardown
// (with optional card unpower) so no queued operation can execute before close.
func (current *session) invalidateLocked(unpower bool) {
	if current == nil {
		return
	}
	current.active.Store(false)
	current.dirCache.invalidate()
	if unpower {
		if power, ok := current.card.(interface{ UnpowerOnClose() }); ok {
			power.UnpowerOnClose()
		}
	}
	current.requestRefresh()
}

func (current *session) requestRefresh() {
	current.refreshOnce.Do(func() {
		current.dirCache.invalidate()
		if current.refresh != nil {
			close(current.refresh)
		}
	})
}

// IsRefreshPending reports whether readerName has an expected post-mutation
// card session replacement pending readback (B5).
func (manager *Manager) IsRefreshPending(readerName string) bool {
	if manager == nil {
		return false
	}
	name := strings.TrimSpace(readerName)
	if name == "" {
		return false
	}
	manager.mu.RLock()
	_, pending := manager.refreshExpected[name]
	manager.mu.RUnlock()
	return pending
}

// Sessions implements agentreader.SessionSnapshotProvider.
func (manager *Manager) Sessions() []SessionView {
	latestByEID := manager.snapshotLatestDownloadsByEID()
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	views := make([]SessionView, 0, len(manager.sessions))
	for _, current := range manager.sessions {
		slots := cloneSecureElements(current.secureElements)
		for index := range slots {
			euicc := slots[index].fact
			if fact, ok := latestByEID[euicc.EID]; ok {
				euicc.Download = cloneEUICCDownloadFact(&fact)
			}
		}
		view := SessionView{
			ReaderName: current.readerName, SessionGeneration: current.generation, CardID: current.cardID, Exclusive: current.exclusive,
		}
		if current.simIdentity != nil {
			sim := *current.simIdentity
			view.SIM = &sim
		}
		if len(slots) == 1 && slots[0].id == "" {
			view.EUICC = cloneEUICCFact(slots[0].fact)
		} else {
			view.SecureElements = make([]agentlink.EUICCSlotFact, len(slots))
			for index, slot := range slots {
				view.SecureElements[index] = agentlink.EUICCSlotFact{SlotID: slot.id, Label: slot.label,
					EUICC: *cloneEUICCFact(slot.fact)}
			}
		}
		views = append(views, view)
	}
	sort.Slice(views, func(left, right int) bool {
		if views[left].ReaderName == views[right].ReaderName {
			return views[left].SessionGeneration < views[right].SessionGeneration
		}
		return views[left].ReaderName < views[right].ReaderName
	})
	return views
}

// ReadCardIdentity performs a fresh transaction on the exact live session.
// A reader name alone is never sufficient: generation and ICCID must match.
func (manager *Manager) ReadCardIdentity(ctx context.Context, readerName, generation, cardID string) (CardReadback, error) {
	return manager.readCardIdentity(ctx, readerName, generation, cardID, "")
}

func (manager *Manager) readCardIdentity(ctx context.Context, readerName, generation, cardID string, scope agentlink.ReaderReadbackScope) (CardReadback, error) {
	if readerName == "" || generation == "" || cardID == "" {
		return CardReadback{}, readbackFailure("reader_readback_identity_invalid", errors.New("reader readback requires exact session identity"))
	}
	manager.mu.RLock()
	current := manager.sessions[generation]
	manager.mu.RUnlock()
	if current == nil || current.readerName != readerName || current.cardID != cardID || !current.active.Load() {
		return CardReadback{}, readbackFailure("reader_readback_identity_stale", errors.New("reader session identity is stale"))
	}
	current.operation.Lock()
	defer current.operation.Unlock()
	return manager.readCardScopedLocked(ctx, current, readerName, generation, cardID, scope)
}

func (manager *Manager) readCardIdentityLocked(ctx context.Context, current *session, readerName, generation, cardID string) (CardReadback, error) {
	return manager.readCardScopedLocked(ctx, current, readerName, generation, cardID, "")
}

func (manager *Manager) readCardScopedLocked(ctx context.Context, current *session, readerName, generation, cardID string, scope agentlink.ReaderReadbackScope) (CardReadback, error) {
	if !current.active.Load() {
		return CardReadback{}, readbackFailure("reader_readback_identity_stale", errors.New("reader session is no longer active"))
	}
	if err := current.card.BeginTransaction(); err != nil {
		return CardReadback{}, readbackFailure("reader_readback_transaction_failed", fmt.Errorf("begin readback transaction: %w", err))
	}
	readID, identityErr := readICCID(ctx, current.card)
	var simIdentity *agentlink.ReaderSIMFact
	if identityErr == nil {
		identity := readReaderSIMIdentity(ctx, current.card)
		simIdentity = &identity
	}
	var secureElements []secureElement
	var secureErr error
	if scope != agentlink.ReaderReadbackSIMIdentity {
		opCtx := withChannelCloseFail(ctx, func() { current.invalidateLocked(true) })
		secureElements, secureErr = inspectSecureElements(opCtx, current.card)
	}
	endErr := current.card.EndTransaction()
	if endErr != nil {
		current.dirCache.invalidate()
		return CardReadback{}, readbackFailure("reader_readback_transaction_release_failed", fmt.Errorf("end readback transaction: %w", endErr))
	}
	if !current.active.Load() || current.ctx.Err() != nil {
		current.dirCache.invalidate()
		return CardReadback{}, readbackFailure("reader_readback_identity_stale", errors.New("reader session changed during readback"))
	}
	if identityErr != nil {
		current.dirCache.invalidate()
		return CardReadback{}, readbackFailure("reader_readback_iccid_failed", fmt.Errorf("readback ICCID: %w", identityErr))
	}
	if readID != cardID {
		current.dirCache.invalidate()
		return CardReadback{}, readbackFailure("reader_readback_identity_changed", errors.New("reader readback ICCID changed"))
	}
	if secureErr != nil {
		current.dirCache.invalidate()
		return CardReadback{}, readbackFailure("reader_readback_secure_element_failed", fmt.Errorf("readback secure elements: %w", secureErr))
	}
	probe := agentlink.ReaderFact{ReaderName: readerName, CardPresent: true, SessionGeneration: generation, CardID: readID,
		SIM: simIdentity, IdentityState: agentlink.CardIdentified}
	if len(secureElements) == 1 && secureElements[0].id == "" {
		probe.EUICC = cloneEUICCFact(secureElements[0].fact)
	} else {
		for _, slot := range secureElements {
			probe.SecureElements = append(probe.SecureElements, agentlink.EUICCSlotFact{SlotID: slot.id, Label: slot.label, EUICC: *cloneEUICCFact(slot.fact)})
		}
	}
	if err := (agentlink.TopologySnapshot{ReaderCondition: agentlink.ReaderReady, Readers: []agentlink.ReaderFact{probe}}).Validate(); err != nil {
		return CardReadback{}, readbackFailure("reader_readback_metadata_invalid", err)
	}
	manager.mu.Lock()
	// The optional SIM reads can return partial facts after cancellation. They
	// must not commit metadata after this request's observation window closed.
	if scope == agentlink.ReaderReadbackSIMIdentity && ctx.Err() != nil {
		manager.mu.Unlock()
		return CardReadback{}, readbackFailure("reader_readback_interrupted", ctx.Err())
	}
	if manager.sessions[generation] != current || !current.active.Load() {
		manager.mu.Unlock()
		return CardReadback{}, readbackFailure("reader_readback_identity_stale", errors.New("reader session changed before metadata commit"))
	}
	current.simIdentity = simIdentity
	if scope != agentlink.ReaderReadbackSIMIdentity {
		current.secureElements = cloneSecureElements(secureElements)
	}
	manager.mu.Unlock()
	atr := append([]byte(nil), current.atr...)
	digest := sha256.Sum256(atr)
	atrHash := hex.EncodeToString(digest[:])
	if len(atr) == 0 {
		atrHash = ""
	}
	return CardReadback{
		ReaderName: readerName, SessionGeneration: generation, CardID: readID,
		SIM: simIdentity, ATR: atr, ATRHash: atrHash, EUICC: probe.EUICC, SecureElements: probe.SecureElements,
	}, nil
}

// ReadReader adapts the local readback primitive to the authenticated Agent
// wire contract. It never exposes PIN material or raw APDU responses.
func (manager *Manager) ReadReader(ctx context.Context, request agentlink.ReaderReadbackRequest) agentlink.ReaderReadbackResponse {
	response := agentlink.ReaderReadbackResponse{
		Scope:       request.Scope,
		OperationID: request.OperationID, ProcessGeneration: request.ProcessGeneration,
		ReaderName: request.ReaderName, CardID: request.CardID,
		SIMSessionGeneration: request.SIMSessionGeneration, State: "unknown",
		ErrorCode: "reader_readback_failed",
	}
	if err := request.Validate(); err != nil {
		response.State = "failed"
		response.ErrorCode = "invalid_reader_readback_request"
		return response
	}
	readback, err := manager.readCardIdentity(ctx, request.ReaderName, request.SIMSessionGeneration, request.CardID, request.Scope)
	if err != nil {
		response.ErrorCode = readerReadbackErrorCode(err)
		return response
	}
	response.State = "applied"
	response.ErrorCode = ""
	response.Reader = &agentlink.ReaderFact{
		ReaderName: readback.ReaderName, CardPresent: true,
		SessionGeneration: readback.SessionGeneration, CardID: readback.CardID,
		SIM: readback.SIM, IdentityState: agentlink.CardIdentified,
		EUICC:          readback.EUICC,
		SecureElements: readback.SecureElements,
	}
	return response
}

func (manager *Manager) SupportsReaderSIMIdentity() bool { return true }

// ExecuteSIMPIN verifies PIN1 on one live PC/SC session. The reader name,
// card identity and session generation are all checked before the APDU is
// sent; no generic APDU transport is exposed.
func (manager *Manager) ExecuteSIMPIN(ctx context.Context, request agentlink.SIMPINRequest) agentlink.SIMPINResponse {
	response := agentlink.SIMPINResponse{OperationID: request.OperationID, CardID: request.CardID,
		ReaderName: request.ReaderName, SIMSessionGeneration: request.SIMSessionGeneration, Action: request.Action}
	if request.ReaderName == "" {
		response.Failure = failure("not_ready", "sim_pin_action_unavailable", false)
		return response
	}
	manager.mu.RLock()
	var current *session
	for _, candidate := range manager.sessions {
		if candidate.readerName == request.ReaderName && candidate.generation == request.SIMSessionGeneration && candidate.cardID == request.CardID {
			current = candidate
			break
		}
	}
	manager.mu.RUnlock()
	if current == nil || !current.active.Load() {
		response.Failure = failure("conflict", "sim_pin_session_replaced", false)
		return response
	}
	current.operation.Lock()
	defer current.operation.Unlock()
	if !current.active.Load() || current.ctx.Err() != nil {
		response.Failure = failure("conflict", "sim_pin_session_replaced", false)
		return response
	}
	if err := current.card.BeginTransaction(); err != nil {
		response.Failure = failure("transport", "sim_pin_transaction_failed", true)
		return response
	}
	ready, err := false, error(nil)
	var refreshedSIM *agentlink.ReaderSIMFact
	switch request.Action {
	case agentlink.SIMPINStatus:
		response.State, response.AttemptsRemaining, err = readPINStatus(ctx, current.card)
		ready = err == nil
	case agentlink.SIMPINVerify:
		ready, err = verifyPIN(ctx, current.card, request.PIN, true)
		if err == nil && ready {
			identity := readReaderSIMIdentity(ctx, current.card)
			refreshedSIM = &identity
		}
	case agentlink.SIMPINChange:
		err = changePIN(ctx, current.card, request.PIN, request.NewPIN)
		ready = err == nil
	case agentlink.SIMPINSetEnabled:
		err = setPINEnabled(ctx, current.card, request.PIN, request.Enabled != nil && *request.Enabled)
		ready = err == nil
	default:
		err = errors.New("unsupported SIM PIN action")
	}
	endErr := current.card.EndTransaction()
	if err != nil || endErr != nil {
		response.State = "failed"
		code := "sim_pin_verification_failed"
		kind := "rejected"
		if request.Action == agentlink.SIMPINStatus {
			response.State, response.AttemptsRemaining = "unavailable", nil
			code, kind = "sim_pin_status_failed", "transport"
			if endErr != nil {
				code = "sim_pin_transaction_release_failed"
			}
		} else if errors.Is(err, errPINOutcomeUnknown) || endErr != nil {
			response.State, code, kind = "unknown", "sim_pin_outcome_unknown", "transport"
		} else if !ready {
			response.State, code, kind = "unavailable", "sim_pin_prewrite_status_unavailable", "transport"
		}
		response.Failure = failure(kind, code, kind == "transport" && response.State != "unknown")
		if endErr != nil && request.Action != agentlink.SIMPINStatus {
			response.Failure = failure("transport", "sim_pin_outcome_unknown", false)
		}
		return response
	}
	if !ready {
		response.State = "failed"
		response.Failure = failure("rejected", "sim_pin_verification_failed", false)
		return response
	}
	if refreshedSIM != nil {
		manager.mu.Lock()
		if current.active.Load() {
			current.simIdentity = refreshedSIM
		}
		manager.mu.Unlock()
	}
	if request.Action == agentlink.SIMPINStatus {
		return response
	}
	response.State = "verified"
	return response
}

func cloneSecureElements(source []secureElement) []secureElement {
	result := make([]secureElement, len(source))
	for index, slot := range source {
		result[index] = secureElement{id: slot.id, label: slot.label, aid: append([]byte(nil), slot.aid...),
			fact: cloneEUICCFact(slot.fact)}
	}
	return result
}

func findSecureElement(elements []secureElement, eid string) (*secureElement, bool) {
	var found *secureElement
	for index := range elements {
		if elements[index].fact == nil || elements[index].fact.EID != eid {
			continue
		}
		if found != nil {
			return nil, false
		}
		found = &elements[index]
	}
	return found, found != nil
}

func cloneEUICCFact(source *agentlink.EUICCFact) *agentlink.EUICCFact {
	if source == nil {
		return nil
	}
	profiles := make([]agentlink.EUICCProfileFact, len(source.Profiles))
	copy(profiles, source.Profiles)
	var info *agentlink.EUICCInfoFact
	if source.Info != nil {
		value := *source.Info
		info = &value
	}
	return &agentlink.EUICCFact{
		ProfileDeletion:  source.ProfileDeletion,
		SoftDelete:       source.SoftDelete,
		InventoryRefresh: source.InventoryRefresh,
		Info:             info,
		EID:              source.EID, ProfilesAvailable: source.ProfilesAvailable, ProfileManagement: source.ProfileManagement,
		ProfileDownload: source.ProfileDownload, ProfileDiscovery: source.ProfileDiscovery,
		NotificationInventory: source.NotificationInventory, NotificationDelivery: source.NotificationDelivery,
		NotificationRemoval: source.NotificationRemoval,
		Download:            cloneEUICCDownloadFact(source.Download), Profiles: profiles,
	}
}

func cloneEUICCDownloadFact(source *agentlink.EUICCDownloadFact) *agentlink.EUICCDownloadFact {
	if source == nil {
		return nil
	}
	copy := *source
	copy.Job = cloneDownloadJob(source.Job)
	return &copy
}

func (manager *Manager) AuthenticateAKA(ctx context.Context, request agentlink.AKARequest) agentlink.AKAResponse {
	result := agentlink.AKAResponse{
		OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
	}
	if err := request.Validate(); err != nil {
		result.Failure = failure("rejected", "invalid_aka_request", false)
		return result
	}
	manager.mu.RLock()
	current := manager.sessions[request.SessionGeneration]
	manager.mu.RUnlock()
	if current == nil || !current.active.Load() {
		result.Failure = failure("not_ready", "card_session_replaced", true)
		return result
	}
	if current.cardID == "" {
		result.Failure = failure("not_ready", "card_identity_unavailable", false)
		return result
	}
	if current.cardID != request.CardID {
		result.Failure = failure("conflict", "card_identity_mismatch", false)
		return result
	}
	current.operation.Lock()
	defer current.operation.Unlock()
	if !current.active.Load() {
		result.Failure = failure("not_ready", "card_session_replaced", true)
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Failure = failure("transport", "operation_canceled", true)
		return result
	}
	if err := current.card.BeginTransaction(); err != nil {
		result.Failure = failure("transport", "pcsc_transaction_failed", true)
		return result
	}
	result = manager.authenticateInTransaction(ctx, current, request, result)
	if err := current.card.EndTransaction(); err != nil {
		current.dirCache.invalidate()
		result.Body, result.SW1, result.SW2 = nil, 0, 0
		result.Failure = failure("transport", "pcsc_transaction_release_failed", true)
	}
	return result
}

func (manager *Manager) ExecuteEUICCProfile(ctx context.Context,
	request agentlink.EUICCProfileRequest) agentlink.EUICCProfileResponse {
	result := agentlink.EUICCProfileResponse{
		OperationID: request.OperationID, SessionGeneration: request.SessionGeneration,
		EID: request.EID, ICCID: request.ICCID, Action: request.Action,
	}
	if err := request.Validate(); err != nil {
		result.Failure = failure("rejected", "invalid_euicc_profile_request", false)
		return result
	}
	manager.mu.RLock()
	current := manager.sessions[request.SessionGeneration]
	manager.mu.RUnlock()
	if current == nil || !current.active.Load() {
		result.Failure = failure("not_ready", "card_session_replaced", true)
		return result
	}
	current.operation.Lock()
	defer current.operation.Unlock()
	if !current.active.Load() {
		result.Failure = failure("not_ready", "card_session_replaced", true)
		return result
	}
	if err := ctx.Err(); err != nil {
		result.Failure = failure("transport", "operation_canceled", true)
		return result
	}
	if err := current.card.BeginTransaction(); err != nil {
		result.Failure = failure("transport", "pcsc_transaction_failed", true)
		return result
	}
	target, unique := findSecureElement(current.secureElements, request.EID)
	if !unique {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		result.Failure = failure("conflict", "euicc_identity_mismatch", false)
		return result
	}
	opCtx := withChannelCloseFail(ctx, func() { current.invalidateLocked(true) })
	live, inspectErr := inspectEUICCDetails(opCtx, current.card, target.aid, request.Action == agentlink.EUICCProfileRefresh)
	if inspectErr != nil || live == nil || !live.ProfilesAvailable || (!live.ProfileManagement && request.Action != agentlink.EUICCProfileRefresh) {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		result.Failure = failure("not_ready", "euicc_inventory_unavailable", true)
		return result
	}
	if live.EID != request.EID {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		result.Failure = failure("conflict", "euicc_identity_mismatch", false)
		return result
	}
	if request.Action == agentlink.EUICCProfileRefresh {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		manager.mu.Lock()
		if manager.sessions[current.generation] != current || !current.active.Load() {
			manager.mu.Unlock()
			result.Failure = failure("not_ready", "card_session_replaced", true)
			return result
		}
		if stored, ok := findSecureElement(current.secureElements, request.EID); ok {
			stored.fact = cloneEUICCFact(live)
		}
		manager.mu.Unlock()
		result.Outcome = agentlink.EUICCProfileRefreshed
		result.Inventory = cloneEUICCFact(live)
		return result
	}
	profile, found := findEUICCProfile(live.Profiles, request.ICCID)
	if !found {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		result.Failure = failure("conflict", "euicc_profile_not_found", false)
		return result
	}
	manager.mu.Lock()
	if manager.sessions[current.generation] == current && current.active.Load() {
		if stored, ok := findSecureElement(current.secureElements, request.EID); ok {
			stored.fact = cloneEUICCFact(live)
		}
	}
	manager.mu.Unlock()
	if request.Action == agentlink.EUICCProfileEnable && agentlink.EUICCProfileSoftDeleted(profile.Nickname) {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		result.Failure = failure("conflict", "euicc_profile_soft_deleted", false)
		return result
	}
	if request.Action == agentlink.EUICCProfileNickname && agentlink.EUICCProfileSoftDeleted(request.Nickname) && profile.State != agentlink.EUICCProfileDisabled {
		if !releaseEUICCTransaction(current, &result) {
			return result
		}
		result.Failure = failure("conflict", "euicc_soft_delete_requires_disabled_profile", false)
		return result
	}
	if request.Action == agentlink.EUICCProfileNickname {
		if profile.Nickname == request.Nickname {
			if !releaseEUICCTransaction(current, &result) {
				return result
			}
			result.Outcome, result.Nickname = agentlink.EUICCProfileAlreadyApplied, request.Nickname
			return result
		}
		if profile.Nickname != request.ExpectedNickname {
			if !releaseEUICCTransaction(current, &result) {
				return result
			}
			result.Failure = failure("conflict", "euicc_profile_nickname_changed", false)
			return result
		}
	} else {
		desired := agentlink.EUICCProfileEnabled
		if request.Action == agentlink.EUICCProfileDisable {
			desired = agentlink.EUICCProfileDisabled
		}
		if request.Action != agentlink.EUICCProfileDelete && profile.State == desired {
			if !releaseEUICCTransaction(current, &result) {
				return result
			}
			result.Outcome, result.State = agentlink.EUICCProfileAlreadyApplied, desired
			return result
		}
		if profile.State != request.ExpectedState {
			if !releaseEUICCTransaction(current, &result) {
				return result
			}
			result.Failure = failure("conflict", "euicc_profile_state_changed", false)
			return result
		}
	}
	mutationErr := manager.mutateProfile(opCtx, current.card, target.aid, request.ICCID, request.Action, request.Nickname)
	endErr := current.card.EndTransaction()
	if mutationErr == nil {
		unpower := request.Action == agentlink.EUICCProfileEnable || request.Action == agentlink.EUICCProfileDisable
		current.invalidateLocked(unpower)
		result.Outcome, result.Changed = agentlink.EUICCProfileRefreshPending, true
		return result
	}
	if endErr == nil {
		if classified := classifyEUICCProfileError(mutationErr); classified != nil {
			result.Failure = classified
			return result
		}
	}
	current.invalidateLocked(true)
	result.Outcome = agentlink.EUICCProfileUncertain
	result.Code = uncertainProfileCode(errors.Join(mutationErr, endErr))
	return result
}

func releaseEUICCTransaction(current *session, result *agentlink.EUICCProfileResponse) bool {
	if err := current.card.EndTransaction(); err != nil {
		current.invalidateLocked(true)
		result.Failure = failure("transport", "pcsc_transaction_release_failed", true)
		return false
	}
	return true
}

func findEUICCProfile(profiles []agentlink.EUICCProfileFact, iccid string) (agentlink.EUICCProfileFact, bool) {
	for _, profile := range profiles {
		if profile.ICCID == iccid {
			return profile, true
		}
	}
	return agentlink.EUICCProfileFact{}, false
}

func (manager *Manager) authenticateInTransaction(ctx context.Context, current *session,
	request agentlink.AKARequest, result agentlink.AKAResponse) agentlink.AKAResponse {
	if err := selectApplicationWithCache(ctx, current.card, request.Application, &current.dirCache, current.generation, current.atr, current.cardID); err != nil {
		if errors.Is(err, errApplicationUnavailable) || isAPDUStatus(err) {
			result.Failure = failure("not_ready", "sim_application_unavailable", false)
		} else {
			result.Failure = failure("transport", "sim_select_transport_failed", true)
		}
		return result
	}
	if manager.pins != nil {
		pin, err := manager.pins.PINForCard(ctx, current.cardID)
		if err != nil {
			result.Failure = failure("not_ready", "pin_configuration_unavailable", false)
			return result
		}
		if pin != "" {
			pinHash := sha256.Sum256([]byte(pin))
			manager.pinMu.Lock()
			previousHash, failedBefore := manager.pinFailed[current.cardID]
			blockedByFailure := failedBefore && previousHash == pinHash
			attempted, pinErr := verifyPIN(ctx, current.card, pin, !blockedByFailure)
			if attempted {
				if pinErr != nil {
					manager.pinFailed[current.cardID] = pinHash
				} else {
					delete(manager.pinFailed, current.cardID)
				}
			}
			manager.pinMu.Unlock()
			if pinErr != nil {
				result.Failure = failure("rejected", "pin_verification_failed", false)
				return result
			}
		}
	}
	response, err := authenticate(ctx, current.card, request.RAND, request.AUTN)
	if err != nil {
		result.Failure = failure("transport", "sim_auth_transport_failed", true)
		return result
	}
	result.Body, result.SW1, result.SW2 = response.body, response.sw1, response.sw2
	return result
}

func failure(kind, code string, retryable bool) *agentlink.RemoteError {
	return &agentlink.RemoteError{Kind: kind, Code: code, Retryable: retryable}
}
