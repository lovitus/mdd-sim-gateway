//go:build gui && windows

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"fyne.io/fyne/v2"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

func newDesktopOpID(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(raw[:])
}

var (
	reE164Target    = regexp.MustCompile(`^\+[1-9][0-9]{5,14}$`)
	reServiceTarget = regexp.MustCompile(`^[0-9]{2,6}$`)
)

// normalizeDialTarget matches webui/src/goCallMedia.js normalizeDialTarget.
func normalizeDialTarget(value string) (string, error) {
	replacer := strings.NewReplacer(" ", "", "\t", "", "\r", "", "\n", "", "(", "", ")", "", ".", "", "-", "")
	compact := replacer.Replace(strings.TrimSpace(value))
	if strings.HasPrefix(compact, "00") {
		compact = "+" + compact[2:]
	}
	if reE164Target.MatchString(compact) || reServiceTarget.MatchString(compact) {
		return compact, nil
	}
	return "", errors.New("number must use international E.164 format or be a 2-6 digit service code")
}

type activeCallSession struct {
	Source          string // "core" | "local"
	Mode            string // "vowifi" | "cellular" | "hosted"
	LineID          string
	ExpectedCardID  string
	CallID          string
	IncomingEventID string
	Direction       string // "out" | "in"
	Peer            string
	AdmissionID     string
	OwnerLeaseID    string
	ExecutionKind   string
	ProviderKind    string
	TransportTier   string
	SessionID       string
	WSPath          string
	StartOpID       string
	EndOpID         string
	Phase           string // "preparing" | "signalling" | "active" | "start_unknown" | "ending"
	Message         string
	Muted           bool
	StartedAt       time.Time
	AnsweredAt      *time.Time
	AdmissionOK     bool
	Media           desktopCallMediaHandle
	MediaStats      desktopmedia.AudioStats
	LastMediaEvents []string
}

type mediaLeaseResponse struct {
	SessionID string `json:"session_id"`
	WSPath    string `json:"ws_path"`
	ExpiresAt string `json:"expires_at"`
}

type desktopLineOption struct {
	Source             string // "core" | "local"
	ReaderName         string
	LineID             string
	Name               string
	CardID             string
	SessionGeneration  string
	MSISDN             string
	EgressCountry      string
	BlockedSummary     string
	Enabled            bool
	VoWiFiReady        bool
	VoWiFiSMS          bool
	CellularCall       bool
	CellularSMS        bool
	LocalState         string
	LocalDetail        string
	Carrier            string
	ServingNetwork     string
	ProfileName        string
	MCCMNC             string
	DeviceLabel        string
	AgentLabel         string
	ExecutionMode      string
	Management         string
	ProviderKind       string
	HostAgentID        string
	HostLabel          string
	PresenceState      string
	SMSReady           bool
	BlockingReason     string
	ExecutionRevision  uint64
	GrantID            string
	Capabilities       *desktopLineCapabilities
	MediaPrivacyPolicy string
}

type desktopCommsState struct {
	Authenticated         bool
	Username              string
	AccountID             string
	PrincipalID           string
	Role                  string
	GrantRevision         uint64
	Projection            string
	BaseURL               string
	CoreOwnerKey          string
	TLSMode               string
	TLSPin                string
	RememberSession       bool
	PersistWarning        string
	StreamPaused          bool
	AuthSessionGen        uint64
	SessionExpired        bool
	StatusBanner          string
	WSState               string // "disconnected" | "connecting" | "connected" | "paused" | "expired"
	UnreadSMSCount        int
	CatalogRevision       uint64
	Lines                 []desktopLineOption
	LineProjections       []browserLineProjection
	VoWiFiStatuses        map[string]vowifiipc.Snapshot
	Agents                []agentlink.ConnectionStatus
	IncomingCalls         []incomingCallItem
	ActiveCall            *activeCallSession
	CoreActiveCall        *activeCallSession
	LocalActiveCalls      []activeCallSession
	Devices               []coreDeviceProjection
	ConfirmedRemovedCards []string
	Messages              []providermessages.Record
	Conversations         []smsConversation
	ConvoNextBefore       map[string]string
	PendingSMS            []smsJournalEntry
	Calls                 []callhistory.Record
	LastSnapshotAt        time.Time
	LastRefreshAt         time.Time
	LastRefreshErr        string
	ConvsHydratedBefore   time.Time
	CallsHydratedBefore   time.Time
	CallsPageTruncated    bool
	OldestCallStartedAt   time.Time
	MediaEventCount       int
	WSSReconnects         int
}

// desktopCommsEngine owns Plane B (Core operator auth, /v1/browser/ws, delta
// refreshes, incoming call/SMS notifications, active calls, media leases, and
// idempotent SMS sending).
type desktopCommsEngine struct {
	dpapiMu         sync.Mutex // Always acquired before mu when serializing DPAPI persistence with auth transitions.
	mu              sync.Mutex
	ctx             context.Context
	app             fyne.App
	audioFactory    AudioDeviceFactory
	dpapi           *dpapiSessionStore
	reconnectDelays []time.Duration

	baseURL          string
	origin           string
	secure           bool
	tlsMode          string
	tlsPin           string
	operatorOverride bool
	trustedPins      map[string]string
	rememberSession  bool
	persistWarning   string
	streamPaused     bool
	httpClient       *http.Client
	sessionToken     string
	csrfToken        string
	username         string
	accountID        string
	principalID      string
	role             string
	grantRevision    uint64
	projection       string
	lastAuthIdentity string

	authOpGen             uint64
	persistWriteSeq       uint64 // Guarded strictly by dpapiMu; tracks ownership of desktop-session.dpapi.
	sessionCleanupPending bool   // Guarded strictly by dpapiMu; true when a prior DPAPI deletion failed.
	restoreCancel         context.CancelFunc
	sessionCtx            context.Context
	sessionCancel         context.CancelFunc
	sessionWG             *sync.WaitGroup

	wsCancel context.CancelFunc
	wsDone   chan struct{}

	authenticated  bool
	authSessionGen uint64
	sessionExpired bool
	statusBanner   string
	wsState        string
	wssReconnects  int

	seededMessages      bool
	seededDeltaMessages bool
	messageBaselineAt   time.Time
	seenMessageIDs      map[string]struct{}
	seenMessageOrder    []string
	seenIncomingCalls   map[string]struct{}
	unreadSMSCount      int

	catalog                 linecatalog.Snapshot
	lineProjections         []browserLineProjection
	hostedLineMeta          map[string]hostedLineMetadata
	coreMessageOrigins      map[string]string
	vowifiStatuses          map[string]vowifiipc.Snapshot
	agents                  []agentlink.ConnectionStatus
	cellularCalls           []cellularmedia.IncomingCallView
	hostedCalls             []hostedmedia.IncomingCallView
	voiceRoutes             []hostedVoiceRouteDescriptor
	devices                 []coreDeviceProjection
	confirmedRemovedCards   []string
	messages                []providermessages.Record
	serverConversations     []providermessages.Conversation
	convoNextBefore         map[string]string
	calls                   []callhistory.Record
	lastSnapshotAt          time.Time
	lastRefreshAt           time.Time
	lastRefreshErr          string
	lastSnapshotID          uint64
	convsHydratedBefore     time.Time
	callsHydratedBefore     time.Time
	callsPageTruncated      bool
	oldestCallStartedAt     time.Time
	refreshReqSeq           uint64
	appliedMessagesSeq      uint64
	appliedServerConvsSeq   uint64
	appliedCallsRefreshSeq  uint64
	deltaRefreshPending     bool
	testAfterClearAuthLocks func()

	activeCall       *activeCallSession
	selectedPlayback string
	selectedCapture  string
	smsJournal       map[string]*smsJournalEntry
	smsJournalOrder  []string

	deltaRefreshSem      chan struct{}
	onStateChange        func()
	onDesktopNotify      func(kind, title, body string)
	onCoreNewSMS         func(coreNotifyScope, providermessages.Record)
	onCoreIncoming       func(coreNotifyScope, []incomingCallItem)
	onCoreCallsRefreshed func(coreNotifyScope, bool, time.Time)
	onCoreAuthChange     func(coreNotifyScope)
	isLocalOriginEcho    func(providermessages.Record, string) bool
	answeredCalls        map[string]bool
	bgCtx                context.Context
	bgCancel             context.CancelFunc
	bgWG                 sync.WaitGroup
	closed               bool
}

func newDesktopCommsEngine(ctx context.Context, settings config, appInstance fyne.App, audioFactory AudioDeviceFactory, dpapi *dpapiSessionStore, onChange func()) *desktopCommsEngine {
	if ctx == nil {
		ctx = context.Background()
	}
	bgCtx, bgCancel := context.WithCancel(ctx)
	if audioFactory == nil {
		audioFactory = defaultAudioDeviceFactory()
	}
	if dpapi == nil {
		dpapi = defaultDPAPISessionStore()
	}
	eng := &desktopCommsEngine{
		ctx:                bgCtx,
		bgCtx:              bgCtx,
		bgCancel:           bgCancel,
		app:                appInstance,
		audioFactory:       audioFactory,
		dpapi:              dpapi,
		reconnectDelays:    []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second},
		wsState:            "disconnected",
		trustedPins:        make(map[string]string),
		convoNextBefore:    make(map[string]string),
		seenMessageIDs:     make(map[string]struct{}),
		seenIncomingCalls:  make(map[string]struct{}),
		answeredCalls:      make(map[string]bool),
		hostedLineMeta:     make(map[string]hostedLineMetadata),
		coreMessageOrigins: make(map[string]string),
		vowifiStatuses:     make(map[string]vowifiipc.Snapshot),
		smsJournal:         make(map[string]*smsJournalEntry),
		deltaRefreshSem:    make(chan struct{}, 1),
		onStateChange:      onChange,
	}
	eng.UpdateConnectionConfig(settings)
	return eng
}

func (e *desktopCommsEngine) UpdateConnectionConfig(settings config) {
	// Never overwrite an active operator session or explicit operator-configured Core target
	// when Plane A service settings refresh (or are empty in Standalone/HardwareControl-only mode).
	e.mu.Lock()
	if e.operatorOverride || e.authenticated {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	baseURL, origin, secure, err := pintls.ParseOriginURL(settings.Agent.ServerURL)
	if err != nil {
		return
	}
	tlsMode := strings.TrimSpace(settings.Agent.TLSMode)
	tlsPin := strings.TrimSpace(settings.Agent.TLSFingerprint)
	if tlsPin != "" && tlsMode == "" {
		tlsMode = "pin"
	}
	if secure && (tlsMode == "" || tlsMode == "pin") {
		if normalized, normErr := pintls.NormalizePin(tlsPin); normErr == nil {
			tlsPin = normalized
		}
	}

	e.mu.Lock()
	if e.operatorOverride || e.authenticated {
		e.mu.Unlock()
		return
	}
	if e.baseURL == baseURL && e.origin == origin && e.secure == secure &&
		e.tlsMode == tlsMode && e.tlsPin == tlsPin && e.httpClient != nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	client, _, _, _, clientErr := pintls.NewOriginHTTPClient(baseURL, tlsMode, tlsPin, 10*time.Second)

	e.mu.Lock()
	if e.operatorOverride || e.authenticated {
		e.mu.Unlock()
		if clientErr == nil && client != nil {
			client.CloseIdleConnections()
		}
		return
	}
	if e.baseURL == baseURL && e.origin == origin && e.secure == secure &&
		e.tlsMode == tlsMode && e.tlsPin == tlsPin && e.httpClient != nil {
		e.mu.Unlock()
		if clientErr == nil && client != nil {
			client.CloseIdleConnections()
		}
		return
	}
	changed := e.baseURL != baseURL || e.tlsMode != tlsMode || e.tlsPin != tlsPin
	var oldClient *http.Client
	e.baseURL = baseURL
	e.origin = origin
	e.secure = secure
	e.tlsMode = tlsMode
	e.tlsPin = tlsPin
	if clientErr == nil {
		oldClient = e.httpClient
		e.httpClient = client
	}
	if changed {
		e.authSessionGen++
	}
	scope := e.coreScopeLocked()
	if !e.authenticated {
		scope.AuthSessionGen = e.authSessionGen
	}
	onAuth := e.onCoreAuthChange
	e.mu.Unlock()

	if oldClient != nil {
		oldClient.CloseIdleConnections()
	}
	if changed {
		if onAuth != nil {
			onAuth(scope)
		}
		e.emitChange()
	}
}

// ConfigureOperatorEndpoint explicitly sets the Plane B Core operator endpoint and
// TLS verification policy without modifying Plane A Agent service config.json.
func (e *desktopCommsEngine) ConfigureOperatorEndpoint(rawURL, tlsMode, tlsPin string, markOverride bool) error {
	return e.configureOperatorEndpointInternal(rawURL, tlsMode, tlsPin, markOverride, nil)
}

func (e *desktopCommsEngine) configureOperatorEndpointInternal(rawURL, tlsMode, tlsPin string, markOverride bool, expectedOpGen *uint64) error {
	baseURL, origin, secure, err := pintls.ParseOriginURL(rawURL)
	if err != nil {
		return fmt.Errorf("Core 地址无效：%w", err)
	}
	mode := strings.ToLower(strings.TrimSpace(tlsMode))
	pin := strings.TrimSpace(tlsPin)
	if secure {
		switch mode {
		case "system":
			pin = ""
		case "", "pin":
			mode = "pin"
			normalized, normErr := pintls.NormalizePin(pin)
			if normErr != nil {
				return fmt.Errorf("TLS SHA-256 指纹无效：%w", normErr)
			}
			pin = normalized
		default:
			return fmt.Errorf("不支持的 TLS 校验模式：%q", mode)
		}
	} else {
		mode = ""
		pin = ""
	}
	client, _, _, _, clientErr := pintls.NewOriginHTTPClient(baseURL, mode, pin, 10*time.Second)
	if clientErr != nil {
		return fmt.Errorf("构建 Core HTTPS 客户端失败：%w", clientErr)
	}

	e.mu.Lock()
	if expectedOpGen != nil && (e.authOpGen != *expectedOpGen || e.authenticated) {
		e.mu.Unlock()
		client.CloseIdleConnections()
		return context.Canceled
	}
	var restoreCancel context.CancelFunc
	if expectedOpGen == nil {
		e.authOpGen++
		restoreCancel = e.restoreCancel
		e.restoreCancel = nil
	}
	changed := e.baseURL != baseURL || e.tlsMode != mode || e.tlsPin != pin
	wasAuth := e.authenticated
	e.mu.Unlock()

	if restoreCancel != nil {
		restoreCancel()
	}
	if changed && wasAuth && expectedOpGen == nil {
		e.stopSessionWorkers()
	}

	e.mu.Lock()
	if expectedOpGen != nil && (e.authOpGen != *expectedOpGen || e.authenticated) {
		e.mu.Unlock()
		client.CloseIdleConnections()
		return context.Canceled
	}
	oldClient := e.httpClient
	changed = e.baseURL != baseURL || e.tlsMode != mode || e.tlsPin != pin
	e.baseURL = baseURL
	e.origin = origin
	e.secure = secure
	e.tlsMode = mode
	e.tlsPin = pin
	e.httpClient = client
	if markOverride {
		e.operatorOverride = true
	}
	if secure && mode == "pin" && pin != "" {
		if e.trustedPins == nil {
			e.trustedPins = make(map[string]string)
		}
		e.trustedPins[strings.ToLower(origin)] = pin
	}
	var callToClose *activeCallSession
	if changed {
		e.authSessionGen++
		if expectedOpGen == nil && e.authenticated {
			if e.activeCall != nil && e.activeCall.Source != "local" {
				callToClose = e.activeCall
				e.activeCall = nil
			}
			e.authenticated = false
			e.sessionToken = ""
			e.csrfToken = ""
			e.username = ""
			e.lastAuthIdentity = ""
			e.rememberSession = false
			e.persistWarning = ""
			e.streamPaused = false
			e.wsState = "disconnected"
			e.lastSnapshotAt = time.Time{}
			e.lastRefreshAt = time.Time{}
			e.lastRefreshErr = ""
			e.lastSnapshotID = 0
			e.smsJournal = make(map[string]*smsJournalEntry)
			e.smsJournalOrder = nil
			e.answeredCalls = make(map[string]bool)
			e.linesClearLocked()
		}
	}
	scope := e.coreScopeLocked()
	if !e.authenticated {
		scope.AuthSessionGen = e.authSessionGen
	}
	onAuth := e.onCoreAuthChange
	e.mu.Unlock()

	if callToClose != nil && callToClose.Media != nil {
		_ = callToClose.Media.Close()
	}
	if oldClient != nil {
		oldClient.CloseIdleConnections()
	}
	if changed {
		if onAuth != nil {
			onAuth(scope)
		}
		e.emitChange()
	}
	return nil
}

func (e *desktopCommsEngine) TrustedPinForOrigin(origin string) string {
	key := strings.ToLower(strings.TrimSpace(origin))
	if key == "" {
		return ""
	}
	e.mu.Lock()
	pin := e.trustedPins[key]
	e.mu.Unlock()
	if pin != "" {
		return pin
	}
	if dpapi := e.getDPAPI(); dpapi != nil {
		if trustRec, err := dpapi.LoadTrust(); err == nil {
			if p := strings.TrimSpace(trustRec.TrustedPins[key]); p != "" {
				return p
			}
			if strings.EqualFold(trustRec.BaseURL, key) && strings.TrimSpace(trustRec.TLSPin) != "" {
				return strings.TrimSpace(trustRec.TLSPin)
			}
		}
		if rec, err := dpapi.Load(); err == nil {
			if p := strings.TrimSpace(rec.TrustedPins[key]); p != "" {
				return p
			}
			if strings.EqualFold(rec.BaseURL, key) && strings.TrimSpace(rec.TLSPin) != "" {
				return strings.TrimSpace(rec.TLSPin)
			}
		}
	}
	return ""
}

func (e *desktopCommsEngine) SetTrustedPinForOrigin(origin, pin string) error {
	key := strings.ToLower(strings.TrimSpace(origin))
	if key == "" {
		return errors.New("origin is required")
	}
	normalized, err := pintls.NormalizePin(pin)
	if err != nil {
		return err
	}
	e.dpapiMu.Lock()
	defer e.dpapiMu.Unlock()
	dpapi := e.getDPAPI()
	if dpapi == nil {
		return errors.New("DPAPI 持久化存储不可用，无法永久保存受信任证书指纹")
	}
	e.mu.Lock()
	trustRec := e.buildDPAPITrustRecordLocked()
	if trustRec.TrustedPins == nil {
		trustRec.TrustedPins = make(map[string]string)
	}
	trustRec.TrustedPins[key] = normalized
	e.mu.Unlock()
	if saveErr := dpapi.SaveTrust(trustRec); saveErr != nil {
		return fmt.Errorf("DPAPI 保存受信任证书指纹失败：%w", saveErr)
	}
	e.mu.Lock()
	if e.trustedPins == nil {
		e.trustedPins = make(map[string]string)
	}
	e.trustedPins[key] = normalized
	e.mu.Unlock()
	return nil
}

// SetSessionOnlyTrustedPinForOrigin records an operator-approved certificate pin
// in process memory only when DPAPI persistence fails and the operator explicitly
// elects to continue in session-only mode.
func (e *desktopCommsEngine) SetSessionOnlyTrustedPinForOrigin(origin, pin string) error {
	key := strings.ToLower(strings.TrimSpace(origin))
	if key == "" {
		return errors.New("origin is required")
	}
	normalized, err := pintls.NormalizePin(pin)
	if err != nil {
		return err
	}
	e.mu.Lock()
	if e.trustedPins == nil {
		e.trustedPins = make(map[string]string)
	}
	e.trustedPins[key] = normalized
	e.persistWarning = "受信任 TLS 证书指纹仅本次会话生效（DPAPI 持久化失败，重启后需重新确认）"
	e.mu.Unlock()
	e.emitChange()
	return nil
}

func (e *desktopCommsEngine) LastPersistWarning() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.persistWarning
}

func (e *desktopCommsEngine) RetryPersistSession() error {
	e.dpapiMu.Lock()
	dpapi := e.getDPAPI()
	if dpapi == nil {
		e.dpapiMu.Unlock()
		return errors.New("DPAPI session store unavailable")
	}
	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		e.dpapiMu.Unlock()
		return errors.New("Core operator session is not active")
	}
	sessGen := e.authSessionGen
	rec := e.buildDPAPIRecordLocked()
	rec.Remember = true
	rec.SessionToken = e.sessionToken
	rec.CSRFToken = e.csrfToken
	trustRec := e.buildDPAPITrustRecordLocked()
	e.mu.Unlock()

	if err := dpapi.Save(rec); err != nil {
		rmErr := e.clearDPAPISessionLocked(dpapi)
		e.mu.Lock()
		if e.authenticated && e.authSessionGen == sessGen {
			e.rememberSession = false
			if rmErr != nil {
				e.persistWarning = fmt.Sprintf("DPAPI 记住登录写入失败且清理旧文件失败（仅本次会话有效）：%v；清理：%v", err, rmErr)
			} else {
				e.persistWarning = fmt.Sprintf("DPAPI 记住登录写入失败（仅本次会话有效）：%v", err)
			}
		}
		e.mu.Unlock()
		e.dpapiMu.Unlock()
		e.emitChange()
		return err
	}
	e.sessionCleanupPending = false
	e.persistWriteSeq++
	myWriteSeq := e.persistWriteSeq
	e.mu.Lock()
	if !e.authenticated || e.authSessionGen != sessGen {
		e.mu.Unlock()
		if e.persistWriteSeq == myWriteSeq {
			_ = e.clearDPAPISessionLocked(dpapi)
		}
		e.dpapiMu.Unlock()
		return context.Canceled
	}
	e.mu.Unlock()
	if len(trustRec.TrustedPins) > 0 || trustRec.OperatorOverride {
		if err := dpapi.SaveTrust(trustRec); err != nil {
			e.mu.Lock()
			if e.authenticated && e.authSessionGen == sessGen {
				e.rememberSession = true
				e.persistWarning = fmt.Sprintf("DPAPI 证书指纹写入失败（重启后需重新确认）：%v", err)
			}
			e.mu.Unlock()
			e.dpapiMu.Unlock()
			e.emitChange()
			return err
		}
	}
	e.mu.Lock()
	if e.authenticated && e.authSessionGen == sessGen {
		e.rememberSession = true
		e.persistWarning = ""
	}
	e.mu.Unlock()
	e.dpapiMu.Unlock()
	e.emitChange()
	return nil
}

func (e *desktopCommsEngine) OperatorConnectionDefaults(serviceSettings config) (rawURL, tlsMode, tlsPin, username string, remember bool) {
	if dpapi := e.getDPAPI(); dpapi != nil {
		if rec, err := dpapi.Load(); err == nil {
			rawURL = strings.TrimSpace(rec.BaseURL)
			tlsMode = strings.TrimSpace(rec.TLSMode)
			tlsPin = strings.TrimSpace(rec.TLSPin)
			username = strings.TrimSpace(rec.Username)
			remember = rec.Remember || rec.SessionToken != ""
		}
		if trustRec, err := dpapi.LoadTrust(); err == nil {
			if rawURL == "" {
				rawURL = strings.TrimSpace(trustRec.BaseURL)
			}
			if tlsMode == "" {
				tlsMode = strings.TrimSpace(trustRec.TLSMode)
			}
			if tlsPin == "" {
				tlsPin = strings.TrimSpace(trustRec.TLSPin)
			}
			if username == "" {
				username = strings.TrimSpace(trustRec.Username)
			}
		}
	}
	e.mu.Lock()
	if rawURL == "" {
		rawURL = e.baseURL
	}
	if tlsMode == "" {
		tlsMode = e.tlsMode
	}
	if tlsPin == "" {
		tlsPin = e.tlsPin
	}
	if username == "" {
		username = e.username
	}
	e.mu.Unlock()

	if rawURL == "" && strings.TrimSpace(serviceSettings.Agent.ServerURL) != "" {
		if baseURL, _, _, err := pintls.ParseOriginURL(serviceSettings.Agent.ServerURL); err == nil {
			rawURL = baseURL
		}
	}
	if tlsMode == "" {
		tlsMode = strings.TrimSpace(serviceSettings.Agent.TLSMode)
	}
	if tlsPin == "" && strings.TrimSpace(serviceSettings.Agent.ServerURL) != "" {
		if svcBase, _, _, err := pintls.ParseOriginURL(serviceSettings.Agent.ServerURL); err == nil && strings.EqualFold(svcBase, rawURL) {
			tlsPin = strings.TrimSpace(serviceSettings.Agent.TLSFingerprint)
		}
	}
	if username == "" {
		username = "admin"
	}
	return rawURL, tlsMode, tlsPin, username, remember
}

func (e *desktopCommsEngine) releaseDeltaRefreshSem() {
	<-e.deltaRefreshSem
	e.mu.Lock()
	needAgain := e.deltaRefreshPending && !e.closed
	var nextIdent commsSessionIdentity
	if needAgain {
		nextIdent = e.currentSessionIdentityLocked()
		e.deltaRefreshPending = false
		if !nextIdent.valid {
			needAgain = false
		}
	}
	e.mu.Unlock()
	if needAgain {
		e.triggerDeltaRefreshFor(nextIdent)
	}
}

func (e *desktopCommsEngine) RefreshNow(ctx context.Context) error {
	if e == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case e.deltaRefreshSem <- struct{}{}:
		defer e.releaseDeltaRefreshSem()
		return e.refreshDeltas(ctx)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *desktopCommsEngine) SetOnChange(fn func()) {
	e.mu.Lock()
	e.onStateChange = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetOnDesktopNotify(fn func(kind, title, body string)) {
	e.mu.Lock()
	e.onDesktopNotify = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetCoreAttentionHooks(onNewSMS func(coreNotifyScope, providermessages.Record), onIncoming func(coreNotifyScope, []incomingCallItem)) {
	e.mu.Lock()
	e.onCoreNewSMS = onNewSMS
	e.onCoreIncoming = onIncoming
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetOnCoreCallsRefreshed(fn func(coreNotifyScope, bool, time.Time)) {
	e.mu.Lock()
	e.onCoreCallsRefreshed = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetOnCoreAuthChange(fn func(coreNotifyScope)) {
	e.mu.Lock()
	e.onCoreAuthChange = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetLocalOriginEchoMatcher(fn func(providermessages.Record, string) bool) {
	e.mu.Lock()
	e.isLocalOriginEcho = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) CoreRole() string {
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.role
}

func (e *desktopCommsEngine) GrantRevision() uint64 {
	if e == nil {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.grantRevision
}

func (e *desktopCommsEngine) lineCapabilitiesLocked(lineID string) desktopLineCapabilities {
	for _, lp := range e.lineProjections {
		if lp.LineID == lineID {
			return resolveDesktopLineCapabilities(e.role, lp.Capabilities, lp.MediaPrivacyPolicy)
		}
	}
	return resolveDesktopLineCapabilities(e.role, nil, "")
}

func (e *desktopCommsEngine) HostedLineMetadataSnapshot() map[string]hostedLineMetadata {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]hostedLineMetadata, len(e.hostedLineMeta))
	for k, v := range e.hostedLineMeta {
		out[k] = v
	}
	for _, lp := range e.lineProjections {
		if lp.LineID == "" {
			continue
		}
		out[lp.LineID] = mergeHostedLineMetadata(out[lp.LineID], hostedLineMetaFromProjection(lp))
	}
	return out
}

func (e *desktopCommsEngine) CoreMessageOriginsSnapshot() map[string]string {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]string, len(e.coreMessageOrigins))
	for k, v := range e.coreMessageOrigins {
		out[k] = v
	}
	return out
}

func (e *desktopCommsEngine) CoreMessageOrigin(eventID string) string {
	if e == nil || strings.TrimSpace(eventID) == "" {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.coreMessageOrigins[strings.TrimSpace(eventID)]
}

func hostedLineMetaFromProjection(lp browserLineProjection) hostedLineMetadata {
	return hostedLineMetadata{
		LineID:            lp.LineID,
		ID:                lp.LineID,
		ExecutionMode:     lp.ExecutionMode,
		Management:        lp.Management,
		ProviderKind:      lp.ProviderKind,
		HostAgentID:       lp.HostAgentID,
		HostLabel:         lp.HostLabel,
		PresenceState:     lp.PresenceState,
		SMSReady:          lp.SMSReady,
		BlockingReason:    lp.BlockingReason,
		ExecutionRevision: lp.ExecutionRevision,
		MSISDN:            lp.MSISDN,
	}
}

func (e *desktopCommsEngine) hostedLineMetaLocked(lineID string) hostedLineMetadata {
	meta := e.hostedLineMeta[lineID]
	for _, lp := range e.lineProjections {
		if lp.LineID == lineID {
			meta = mergeHostedLineMetadata(meta, hostedLineMetaFromProjection(lp))
			break
		}
	}
	return meta
}

func (e *desktopCommsEngine) coreScopeLocked() coreNotifyScope {
	if !e.authenticated || strings.TrimSpace(e.baseURL) == "" || strings.TrimSpace(e.username) == "" || e.authSessionGen == 0 {
		return coreNotifyScope{}
	}
	return coreNotifyScope{
		BaseURL:        e.baseURL,
		Operator:       e.username,
		AccountID:      e.accountID,
		PrincipalID:    e.principalID,
		Role:           e.role,
		OwnerKey:       desktopCoreOwnerKey(e.baseURL, e.accountID, e.principalID, e.role, e.username),
		AuthSessionGen: e.authSessionGen,
	}
}

func (e *desktopCommsEngine) CoreScope() coreNotifyScope {
	if e == nil {
		return coreNotifyScope{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.coreScopeLocked()
}

func (e *desktopCommsEngine) MatchesNotifyScope(scope coreNotifyScope) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if scope.AuthSessionGen == 0 {
		return !e.authenticated && e.authSessionGen == 0
	}
	if !e.authenticated || e.authSessionGen != scope.AuthSessionGen {
		return false
	}
	cur := e.coreScopeLocked()
	return cur.OwnerKey == scope.OwnerKey
}

func (e *desktopCommsEngine) CanRefreshSession(scope coreNotifyScope) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.authenticated || e.closed || e.authSessionGen != scope.AuthSessionGen {
		return false
	}
	return strings.TrimSpace(e.baseURL) != "" && e.httpClient != nil && strings.TrimSpace(e.sessionToken) != ""
}

func (e *desktopCommsEngine) RequestDeltaRefresh() {
	if e == nil {
		return
	}
	e.mu.Lock()
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	if !ident.valid {
		return
	}
	e.triggerDeltaRefreshFor(ident)
}

func (e *desktopCommsEngine) ClassifyCoreCallOutcome(callID, incomingEventID string) (string, time.Time) {
	if e == nil {
		return "pending", time.Time{}
	}
	cid := strings.TrimSpace(callID)
	incID := strings.TrimSpace(incomingEventID)
	if cid == "" && incID == "" {
		return "pending", time.Time{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, rec := range e.calls {
		recCID := strings.TrimSpace(rec.CallID)
		recID := strings.TrimSpace(rec.ID)
		matched := (cid != "" && (recCID == cid || recID == cid)) ||
			(incID != "" && (recCID == incID || recID == incID))
		if !matched {
			continue
		}
		return classifyCoreCallHistoryRecordOutcome(rec.Status, rec.AnsweredAt != nil), rec.StartedAt
	}
	return "pending", time.Time{}
}

func (e *desktopCommsEngine) MarkCallHandled(callID, eventKey string) {
	e.mu.Lock()
	e.markCallHandledLocked(callID, eventKey)
	e.mu.Unlock()
}

func (e *desktopCommsEngine) markCallHandledLocked(callID, eventKey string) {
	if e.answeredCalls == nil {
		e.answeredCalls = make(map[string]bool)
	}
	if strings.TrimSpace(callID) != "" {
		e.answeredCalls[strings.TrimSpace(callID)] = true
	}
	if strings.TrimSpace(eventKey) != "" {
		e.answeredCalls[strings.TrimSpace(eventKey)] = true
	}
}

func (e *desktopCommsEngine) HandledCallsSnapshot() map[string]bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]bool, len(e.answeredCalls))
	for k, v := range e.answeredCalls {
		out[k] = v
	}
	return out
}

func (e *desktopCommsEngine) getAudioFactory() AudioDeviceFactory {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.audioFactory
}

func (e *desktopCommsEngine) getDPAPI() *dpapiSessionStore {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dpapi
}

func (e *desktopCommsEngine) SetAudioEndpoints(playbackID, captureID string) {
	e.mu.Lock()
	e.selectedPlayback = strings.TrimSpace(playbackID)
	e.selectedCapture = strings.TrimSpace(captureID)
	e.mu.Unlock()
}

func (e *desktopCommsEngine) Close() {
	e.mu.Lock()
	e.closed = true
	e.authOpGen++
	cancel := e.bgCancel
	restoreCancel := e.restoreCancel
	e.restoreCancel = nil
	call := e.activeCall
	e.activeCall = nil
	e.mu.Unlock()
	if restoreCancel != nil {
		restoreCancel()
	}
	if cancel != nil {
		cancel()
	}
	e.stopSessionWorkers()
	e.bgWG.Wait()
	if call != nil && call.Media != nil {
		_ = call.Media.Close()
	}
}

func (e *desktopCommsEngine) Snapshot() desktopCommsState {
	e.mu.Lock()
	defer e.mu.Unlock()

	projByLine := make(map[string]browserLineProjection, len(e.lineProjections))
	for _, lp := range e.lineProjections {
		projByLine[lp.LineID] = lp
	}

	type cardDeviceMeta struct {
		msisdn       string
		operatorName string
		spn          string
		nickname     string
		profileName  string
		mcc          string
		mnc          string
		deviceLabel  string
		agentID      string
		live         bool
	}
	cardMetaByICCID := make(map[string]cardDeviceMeta)
	mergeCardMeta := func(cardID string, next cardDeviceMeta) {
		cardID = strings.TrimSpace(cardID)
		if cardID == "" {
			return
		}
		cur, exists := cardMetaByICCID[cardID]
		if !exists {
			cardMetaByICCID[cardID] = next
			return
		}
		// Prefer live device metadata over observed-only projections while still
		// preserving any non-empty fields missing from the other entry.
		if next.live && !cur.live {
			if next.msisdn == "" {
				next.msisdn = cur.msisdn
			}
			if next.operatorName == "" {
				next.operatorName = cur.operatorName
			}
			if next.spn == "" {
				next.spn = cur.spn
			}
			if next.nickname == "" {
				next.nickname = cur.nickname
			}
			if next.profileName == "" {
				next.profileName = cur.profileName
			}
			if next.mcc == "" {
				next.mcc = cur.mcc
			}
			if next.mnc == "" {
				next.mnc = cur.mnc
			}
			if next.deviceLabel == "" {
				next.deviceLabel = cur.deviceLabel
			}
			if next.agentID == "" {
				next.agentID = cur.agentID
			}
			cardMetaByICCID[cardID] = next
			return
		}
		if cur.msisdn == "" {
			cur.msisdn = next.msisdn
		}
		if cur.operatorName == "" {
			cur.operatorName = next.operatorName
		}
		if cur.spn == "" {
			cur.spn = next.spn
		}
		if cur.nickname == "" {
			cur.nickname = next.nickname
		}
		if cur.profileName == "" {
			cur.profileName = next.profileName
		}
		if cur.mcc == "" {
			cur.mcc = next.mcc
		}
		if cur.mnc == "" {
			cur.mnc = next.mnc
		}
		if cur.deviceLabel == "" {
			cur.deviceLabel = next.deviceLabel
		}
		if cur.agentID == "" {
			cur.agentID = next.agentID
		}
		cardMetaByICCID[cardID] = cur
	}
	collectEUICCMeta := func(eu *agentlink.EUICCFact, activeCardID, readerName, agentID string, live bool) {
		if eu == nil {
			return
		}
		for _, prof := range eu.Profiles {
			cid := strings.TrimSpace(prof.ICCID)
			if cid == "" {
				continue
			}
			mergeCardMeta(cid, cardDeviceMeta{
				spn:         strings.TrimSpace(prof.ServiceProviderName),
				nickname:    strings.TrimSpace(prof.Nickname),
				profileName: strings.TrimSpace(prof.ProfileName),
				deviceLabel: readerName,
				agentID:     agentID,
				live:        live && cid == activeCardID,
			})
		}
	}
	for _, dev := range e.devices {
		live := !dev.ObservedOnly
		if dev.Modem != nil {
			cardID := strings.TrimSpace(dev.Modem.SIM.ICCID)
			msisdn := ""
			for _, num := range dev.Modem.SIM.MSISDNs {
				if clean := strings.TrimSpace(num); clean != "" {
					msisdn = clean
					break
				}
			}
			modelLabel := strings.TrimSpace(strings.TrimSpace(dev.Modem.Manufacturer) + " " + strings.TrimSpace(dev.Modem.Model))
			if modelLabel == "" {
				modelLabel = "4G 蜂窝模组"
			}
			mergeCardMeta(cardID, cardDeviceMeta{
				msisdn:       msisdn,
				operatorName: strings.TrimSpace(dev.Modem.Network.OperatorName),
				deviceLabel:  modelLabel,
				agentID:      strings.TrimSpace(dev.AgentID),
				live:         live,
			})
		}
		if dev.Reader != nil {
			cardID := strings.TrimSpace(dev.Reader.CardID)
			readerName := strings.TrimSpace(dev.Reader.ReaderName)
			mcc, mnc := "", ""
			if dev.Reader.SIM != nil {
				mcc = strings.TrimSpace(dev.Reader.SIM.MCC)
				mnc = strings.TrimSpace(dev.Reader.SIM.MNC)
			}
			if cardID != "" {
				mergeCardMeta(cardID, cardDeviceMeta{
					mcc:         mcc,
					mnc:         mnc,
					deviceLabel: readerName,
					agentID:     strings.TrimSpace(dev.AgentID),
					live:        live,
				})
			}
			collectEUICCMeta(dev.Reader.EUICC, cardID, readerName, strings.TrimSpace(dev.AgentID), live)
			for i := range dev.Reader.SecureElements {
				collectEUICCMeta(&dev.Reader.SecureElements[i].EUICC, cardID, readerName, strings.TrimSpace(dev.AgentID), live)
			}
		}
	}

	agentLabelByID := make(map[string]string, len(e.agents))
	for _, ag := range e.agents {
		lbl := compactAgentDisplayLabel(ag.Label, agentTopologyHostname(ag), ag.AgentID)
		if ag.AgentID != "" && lbl != "" {
			agentLabelByID[ag.AgentID] = lbl
		}
	}
	resolveHostLabel := func(rawLabel, hostAgentID string) string {
		cleanLabel := strings.TrimSpace(rawLabel)
		cleanID := strings.TrimSpace(hostAgentID)
		if cleanLabel != "" && !strings.EqualFold(cleanLabel, cleanID) && !isRawGeneratedAgentID(cleanLabel) {
			return cleanLabel
		}
		if mapped := agentLabelByID[cleanID]; mapped != "" {
			return mapped
		}
		return compactAgentDisplayLabel(cleanLabel, "", cleanID)
	}

	var lines []desktopLineOption
	voiceRouteByLine := make(map[string]hostedVoiceRouteDescriptor, len(e.voiceRoutes))
	for _, vr := range e.voiceRoutes {
		if vr.LineID == "" {
			continue
		}
		if vr.ExecutionKind == string(telephony.ExecutionAgentHosted) {
			voiceRouteByLine[vr.LineID] = vr
		} else if _, exists := voiceRouteByLine[vr.LineID]; !exists {
			voiceRouteByLine[vr.LineID] = vr
		}
	}
	seenCatalogLines := make(map[string]bool, len(e.catalog.Lines))
	for _, line := range e.catalog.Lines {
		if line.Deleted {
			continue
		}
		seenCatalogLines[line.ID] = true
		lp := projByLine[line.ID]
		meta := e.hostedLineMetaLocked(line.ID)
		if meta.CardID == "" {
			meta.CardID = line.CardID
		}
		cmeta := cardMetaByICCID[strings.TrimSpace(line.CardID)]
		msisdn := firstNonEmpty(meta.MSISDN, meta.Number, lp.MSISDN, strings.TrimSpace(line.SIM.MSISDN), cmeta.msisdn, extractE164FromIMSURI(line.IMS.IMPU))
		blockedSummary := summarizeLineBlockers(lp, e.vowifiStatuses[line.ID])
		if meta.BlockingReason != "" && blockedSummary == "" {
			blockedSummary = meta.BlockingReason
		}
		smsReady := lp.Operations["vowifi_sms"].Ready
		if meta.SMSReady != nil {
			smsReady = *meta.SMSReady
		}
		voiceReady := lp.Operations["vowifi_call"].Ready
		execRev := meta.ExecutionRevision
		blockingReason := meta.BlockingReason
		providerKind := meta.ProviderKind
		presenceState := meta.PresenceState
		hostAgentID := meta.HostAgentID
		hostLabel := resolveHostLabel(meta.HostLabel, meta.HostAgentID)
		if vr, ok := voiceRouteByLine[line.ID]; ok && vr.ExecutionKind == string(telephony.ExecutionAgentHosted) {
			voiceReady = vr.VoiceReady && !vr.Quarantined
			if vr.ExecutionRevision > execRev {
				execRev = vr.ExecutionRevision
			}
			if vr.BlockingReason != "" {
				blockingReason = vr.BlockingReason
				if blockedSummary == "" {
					blockedSummary = vr.BlockingReason
				}
			}
			if vr.ProviderKind != "" {
				providerKind = vr.ProviderKind
			}
			if vr.PresenceState != "" {
				presenceState = vr.PresenceState
			}
			if vr.HostAgentID != "" {
				hostAgentID = vr.HostAgentID
			}
			if vr.HostLabel != "" || vr.HostAgentID != "" {
				hostLabel = resolveHostLabel(firstNonEmpty(vr.HostLabel, meta.HostLabel), hostAgentID)
			}
		}
		mcc := firstNonEmpty(line.SIM.MCC, cmeta.mcc)
		mnc := firstNonEmpty(line.SIM.MNC, cmeta.mnc)
		mccMNC := ""
		if mcc != "" && mnc != "" {
			mccMNC = mcc + "-" + mnc
		}
		carrier := firstNonEmpty(cmeta.spn, knownCarrierFromMCCMNC(mcc, mnc), cmeta.operatorName)
		servingNetwork := ""
		if cmeta.operatorName != "" && !strings.EqualFold(cmeta.operatorName, carrier) {
			servingNetwork = cmeta.operatorName
		}
		profileName := firstNonEmpty(cmeta.nickname, cmeta.profileName)
		lineName := firstNonEmpty(line.Name, line.ID)
		if isSyntheticCoreLineID(lineName, line.ID) && profileName != "" {
			lineName = profileName
		}
		deviceLabel := cmeta.deviceLabel
		if deviceLabel == "" && strings.EqualFold(strings.TrimSpace(providerKind), "phonelink_internal_sim") {
			deviceLabel = "手机内置卡槽"
		}
		agentLabel := firstNonEmpty(agentLabelByID[cmeta.agentID], compactAgentDisplayLabel("", "", cmeta.agentID))
		lines = append(lines, desktopLineOption{
			Source:             "core",
			LineID:             line.ID,
			Name:               lineName,
			CardID:             line.CardID,
			MSISDN:             msisdn,
			EgressCountry:      strings.ToLower(strings.TrimSpace(line.Network.EgressCountry)),
			BlockedSummary:     blockedSummary,
			Enabled:            line.Enabled,
			VoWiFiReady:        voiceReady,
			VoWiFiSMS:          smsReady,
			CellularCall:       lp.Operations["cellular_call"].Ready,
			CellularSMS:        lp.Operations["cellular_sms"].Ready,
			Carrier:            carrier,
			ServingNetwork:     servingNetwork,
			ProfileName:        profileName,
			MCCMNC:             mccMNC,
			DeviceLabel:        deviceLabel,
			AgentLabel:         agentLabel,
			ExecutionMode:      meta.normalizedExecutionMode(),
			Management:         meta.normalizedManagement(),
			ProviderKind:       providerKind,
			HostAgentID:        hostAgentID,
			HostLabel:          hostLabel,
			PresenceState:      presenceState,
			SMSReady:           smsReady || lp.Operations["cellular_sms"].Ready,
			BlockingReason:     blockingReason,
			ExecutionRevision:  execRev,
			GrantID:            lp.GrantID,
			Capabilities:       lp.Capabilities,
			MediaPrivacyPolicy: lp.MediaPrivacyPolicy,
		})
	}
	for _, lp := range e.lineProjections {
		id := strings.TrimSpace(lp.LineID)
		if id == "" || seenCatalogLines[id] {
			continue
		}
		meta := e.hostedLineMetaLocked(id)
		if meta.Deleted {
			continue
		}
		seenCatalogLines[id] = true
		smsReady := lp.Operations["vowifi_sms"].Ready
		if lp.SMSReady != nil {
			smsReady = *lp.SMSReady
		} else if meta.SMSReady != nil {
			smsReady = *meta.SMSReady
		}
		voiceReady := lp.Operations["vowifi_call"].Ready
		execRev := meta.ExecutionRevision
		if lp.ExecutionRevision > execRev {
			execRev = lp.ExecutionRevision
		}
		blockingReason := firstNonEmpty(lp.BlockingReason, meta.BlockingReason)
		providerKind := firstNonEmpty(lp.ProviderKind, meta.ProviderKind)
		presenceState := firstNonEmpty(lp.PresenceState, meta.PresenceState)
		hostAgentID := firstNonEmpty(lp.HostAgentID, meta.HostAgentID)
		hostLabel := resolveHostLabel(firstNonEmpty(lp.HostLabel, meta.HostLabel), hostAgentID)
		if vr, ok := voiceRouteByLine[id]; ok && vr.ExecutionKind == string(telephony.ExecutionAgentHosted) {
			voiceReady = vr.VoiceReady && !vr.Quarantined
			if vr.ExecutionRevision > execRev {
				execRev = vr.ExecutionRevision
			}
			if vr.BlockingReason != "" {
				blockingReason = vr.BlockingReason
			}
			if vr.ProviderKind != "" {
				providerKind = vr.ProviderKind
			}
			if vr.PresenceState != "" {
				presenceState = vr.PresenceState
			}
			if vr.HostAgentID != "" {
				hostAgentID = vr.HostAgentID
			}
			if vr.HostLabel != "" || vr.HostAgentID != "" {
				hostLabel = resolveHostLabel(firstNonEmpty(vr.HostLabel, lp.HostLabel, meta.HostLabel), hostAgentID)
			}
		}
		enabled := true
		if lp.Enabled != nil {
			enabled = *lp.Enabled
		}
		cardID := firstNonEmpty(lp.CardID, meta.CardID)
		cmeta := cardMetaByICCID[strings.TrimSpace(cardID)]
		mccMNC := ""
		if cmeta.mcc != "" && cmeta.mnc != "" {
			mccMNC = cmeta.mcc + "-" + cmeta.mnc
		}
		carrier := firstNonEmpty(cmeta.spn, knownCarrierFromMCCMNC(cmeta.mcc, cmeta.mnc), cmeta.operatorName)
		servingNetwork := ""
		if cmeta.operatorName != "" && !strings.EqualFold(cmeta.operatorName, carrier) {
			servingNetwork = cmeta.operatorName
		}
		profileName := firstNonEmpty(cmeta.nickname, cmeta.profileName)
		lineName := firstNonEmpty(lp.Name, meta.Name, id)
		if isSyntheticCoreLineID(lineName, id) && profileName != "" {
			lineName = profileName
		}
		deviceLabel := cmeta.deviceLabel
		if deviceLabel == "" && strings.EqualFold(strings.TrimSpace(providerKind), "phonelink_internal_sim") {
			deviceLabel = "手机内置卡槽"
		}
		agentLabel := firstNonEmpty(agentLabelByID[cmeta.agentID], compactAgentDisplayLabel("", "", cmeta.agentID))
		lines = append(lines, desktopLineOption{
			Source:             "core",
			LineID:             id,
			Name:               lineName,
			CardID:             cardID,
			MSISDN:             firstNonEmpty(lp.MSISDN, meta.MSISDN, meta.Number, cmeta.msisdn),
			BlockedSummary:     firstNonEmpty(summarizeLineBlockers(lp, e.vowifiStatuses[id]), blockingReason),
			Enabled:            enabled,
			VoWiFiReady:        voiceReady,
			VoWiFiSMS:          smsReady,
			CellularCall:       lp.Operations["cellular_call"].Ready,
			CellularSMS:        lp.Operations["cellular_sms"].Ready,
			Carrier:            carrier,
			ServingNetwork:     servingNetwork,
			ProfileName:        profileName,
			MCCMNC:             mccMNC,
			DeviceLabel:        deviceLabel,
			AgentLabel:         agentLabel,
			ExecutionMode:      firstNonEmpty(lp.ExecutionMode, meta.normalizedExecutionMode()),
			Management:         firstNonEmpty(lp.Management, meta.normalizedManagement()),
			ProviderKind:       providerKind,
			HostAgentID:        hostAgentID,
			HostLabel:          hostLabel,
			PresenceState:      presenceState,
			SMSReady:           smsReady || lp.Operations["cellular_sms"].Ready,
			BlockingReason:     blockingReason,
			ExecutionRevision:  execRev,
			GrantID:            lp.GrantID,
			Capabilities:       lp.Capabilities,
			MediaPrivacyPolicy: lp.MediaPrivacyPolicy,
		})
	}
	for id, rawMeta := range e.hostedLineMeta {
		if id == "" || seenCatalogLines[id] || rawMeta.Deleted {
			continue
		}
		meta := e.hostedLineMetaLocked(id)
		if !meta.isHostOnly() {
			continue
		}
		seenCatalogLines[id] = true
		lp := projByLine[id]
		smsReady := lp.Operations["vowifi_sms"].Ready
		if meta.SMSReady != nil {
			smsReady = *meta.SMSReady
		}
		voiceReady := lp.Operations["vowifi_call"].Ready
		execRev := meta.ExecutionRevision
		blockingReason := meta.BlockingReason
		providerKind := meta.ProviderKind
		presenceState := meta.PresenceState
		hostAgentID := meta.HostAgentID
		hostLabel := resolveHostLabel(meta.HostLabel, meta.HostAgentID)
		if vr, ok := voiceRouteByLine[id]; ok {
			voiceReady = vr.VoiceReady && !vr.Quarantined
			if vr.ExecutionRevision > execRev {
				execRev = vr.ExecutionRevision
			}
			if vr.BlockingReason != "" {
				blockingReason = vr.BlockingReason
			}
			if vr.ProviderKind != "" {
				providerKind = vr.ProviderKind
			}
			if vr.PresenceState != "" {
				presenceState = vr.PresenceState
			}
			if vr.HostAgentID != "" {
				hostAgentID = vr.HostAgentID
			}
			if vr.HostLabel != "" || vr.HostAgentID != "" {
				hostLabel = resolveHostLabel(firstNonEmpty(vr.HostLabel, meta.HostLabel), hostAgentID)
			}
		}
		deviceLabel := ""
		if strings.EqualFold(strings.TrimSpace(providerKind), "phonelink_internal_sim") {
			deviceLabel = "手机内置卡槽"
		}
		lines = append(lines, desktopLineOption{
			Source:            "core",
			LineID:            id,
			Name:              firstNonEmpty(meta.Name, id),
			CardID:            meta.CardID,
			MSISDN:            firstNonEmpty(meta.MSISDN, meta.Number),
			BlockedSummary:    blockingReason,
			Enabled:           true,
			VoWiFiReady:       voiceReady,
			VoWiFiSMS:         smsReady,
			DeviceLabel:       deviceLabel,
			ExecutionMode:     meta.normalizedExecutionMode(),
			Management:        meta.normalizedManagement(),
			ProviderKind:      providerKind,
			HostAgentID:       hostAgentID,
			HostLabel:         hostLabel,
			PresenceState:     presenceState,
			SMSReady:          smsReady,
			BlockingReason:    blockingReason,
			ExecutionRevision: execRev,
		})
	}
	lineSortRank := func(o desktopLineOption) int {
		switch {
		case o.Enabled && (o.VoWiFiReady || o.CellularCall):
			return 0
		case o.Enabled && (o.VoWiFiSMS || o.CellularSMS):
			return 1
		case o.Enabled:
			return 2
		default:
			return 3
		}
	}
	sort.Slice(lines, func(i, j int) bool {
		ri, rj := lineSortRank(lines[i]), lineSortRank(lines[j])
		if ri != rj {
			return ri < rj
		}
		if lines[i].Name != lines[j].Name {
			return lines[i].Name < lines[j].Name
		}
		return lines[i].LineID < lines[j].LineID
	})

	var callCopy *activeCallSession
	mediaEventCount := 0
	if e.activeCall != nil {
		cp := *e.activeCall
		if cp.Source == "" {
			cp.Source = "core"
		}
		if e.activeCall.Media != nil {
			cp.MediaStats = e.activeCall.Media.Stats()
		}
		cp.LastMediaEvents = append([]string(nil), e.activeCall.LastMediaEvents...)
		callCopy = &cp
		mediaEventCount = len(cp.LastMediaEvents)
	}

	pendingSMS := make([]smsJournalEntry, 0, len(e.smsJournal))
	for _, entry := range e.smsJournal {
		if entry == nil {
			continue
		}
		if entry.State == "pending" || entry.State == "uncertain" || entry.State == "failed" {
			pendingSMS = append(pendingSMS, *entry)
		}
	}
	sort.Slice(pendingSMS, func(i, j int) bool {
		if pendingSMS[i].State != pendingSMS[j].State {
			return pendingSMS[i].State < pendingSMS[j].State
		}
		return pendingSMS[i].OperationID < pendingSMS[j].OperationID
	})
	if len(pendingSMS) > 50 {
		pendingSMS = pendingSMS[:50]
	}

	vowifiCopy := make(map[string]vowifiipc.Snapshot, len(e.vowifiStatuses))
	for k, v := range e.vowifiStatuses {
		vowifiCopy[k] = v
	}
	nextBeforeCopy := make(map[string]string, len(e.convoNextBefore))
	for k, v := range e.convoNextBefore {
		nextBeforeCopy[k] = v
	}
	allMsgs := e.messages
	if projected := e.projectedJournalMessagesLocked(); len(projected) > 0 {
		allMsgs = make([]providermessages.Record, 0, len(e.messages)+len(projected))
		allMsgs = append(allMsgs, e.messages...)
		allMsgs = append(allMsgs, projected...)
	}
	convs := mergeServerConversationSummaries(buildConversations(allMsgs), e.serverConversations, e.catalog.Lines)

	return desktopCommsState{
		Authenticated:         e.authenticated,
		Username:              e.username,
		AccountID:             e.accountID,
		PrincipalID:           e.principalID,
		Role:                  e.role,
		GrantRevision:         e.grantRevision,
		Projection:            e.projection,
		BaseURL:               e.baseURL,
		CoreOwnerKey:          desktopCoreOwnerKey(e.baseURL, e.accountID, e.principalID, e.role, e.username),
		TLSMode:               e.tlsMode,
		TLSPin:                e.tlsPin,
		RememberSession:       e.rememberSession,
		PersistWarning:        e.persistWarning,
		StreamPaused:          e.streamPaused,
		AuthSessionGen:        e.authSessionGen,
		SessionExpired:        e.sessionExpired,
		StatusBanner:          e.statusBanner,
		WSState:               e.wsState,
		UnreadSMSCount:        e.unreadSMSCount,
		CatalogRevision:       e.catalog.Revision,
		Lines:                 lines,
		LineProjections:       append([]browserLineProjection(nil), e.lineProjections...),
		VoWiFiStatuses:        vowifiCopy,
		Agents:                append([]agentlink.ConnectionStatus(nil), e.agents...),
		IncomingCalls:         e.collectIncomingCallsLocked(),
		ActiveCall:            callCopy,
		CoreActiveCall:        callCopy,
		Devices:               append([]coreDeviceProjection(nil), e.devices...),
		ConfirmedRemovedCards: append([]string(nil), e.confirmedRemovedCards...),
		Messages:              append([]providermessages.Record(nil), e.messages...),
		Conversations:         convs,
		ConvoNextBefore:       nextBeforeCopy,
		PendingSMS:            pendingSMS,
		Calls:                 append([]callhistory.Record(nil), e.calls...),
		LastSnapshotAt:        e.lastSnapshotAt,
		LastRefreshAt:         e.lastRefreshAt,
		LastRefreshErr:        e.lastRefreshErr,
		ConvsHydratedBefore:   e.convsHydratedBefore,
		CallsHydratedBefore:   e.callsHydratedBefore,
		CallsPageTruncated:    e.callsPageTruncated,
		OldestCallStartedAt:   e.oldestCallStartedAt,
		MediaEventCount:       mediaEventCount,
		WSSReconnects:         e.wssReconnects,
	}
}

func (e *desktopCommsEngine) DiagnosticExtras() map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	callPhase := "idle"
	mediaStats := desktopmedia.AudioStats{}
	if e.activeCall != nil {
		callPhase = e.activeCall.Phase
		if e.activeCall.Media != nil {
			mediaStats = e.activeCall.Media.Stats()
		}
	}
	return map[string]any{
		"operator_authenticated": e.authenticated,
		"browser_ws_state":       e.wsState,
		"browser_ws_reconnects":  e.wssReconnects,
		"session_expired":        e.sessionExpired,
		"unread_sms_count":       e.unreadSMSCount,
		"line_count":             len(e.catalog.Lines),
		"device_count":           len(e.devices),
		"active_call_phase":      callPhase,
		"media_stats":            mediaStats,
	}
}

func (e *desktopCommsEngine) findCatalogLineLocked(lineID string) (linecatalog.Line, bool) {
	catCands := make([]desktopCatalogLineCandidate, 0, len(e.catalog.Lines))
	for _, l := range e.catalog.Lines {
		catCands = append(catCands, desktopCatalogLineCandidate{
			ID:      l.ID,
			Name:    l.Name,
			CardID:  l.CardID,
			MSISDN:  l.SIM.MSISDN,
			Enabled: l.Enabled,
			Deleted: l.Deleted,
		})
	}
	projCands := make([]desktopProjectedLineCandidate, 0, len(e.lineProjections))
	for _, lp := range e.lineProjections {
		en := true
		if lp.Enabled != nil {
			en = *lp.Enabled
		}
		projCands = append(projCands, desktopProjectedLineCandidate{
			LineID:             lp.LineID,
			Name:               lp.Name,
			CardID:             lp.CardID,
			MSISDN:             lp.MSISDN,
			Enabled:            en,
			GrantID:            lp.GrantID,
			Capabilities:       lp.Capabilities,
			MediaPrivacyPolicy: lp.MediaPrivacyPolicy,
		})
	}
	resolved, ok := resolveDesktopCoreLine(lineID, catCands, projCands, e.hostedLineMeta)
	if !ok {
		return linecatalog.Line{}, false
	}
	for _, l := range e.catalog.Lines {
		if !l.Deleted && l.ID == resolved.ID {
			if l.CardID == "" && resolved.CardID != "" {
				l.CardID = resolved.CardID
			}
			return l, true
		}
	}
	return linecatalog.Line{
		ID:      resolved.ID,
		Name:    resolved.Name,
		CardID:  resolved.CardID,
		Enabled: resolved.Enabled,
		SIM: linecatalog.SIMConfig{
			MSISDN: resolved.MSISDN,
		},
	}, true
}

func (e *desktopCommsEngine) emitChange() {
	e.mu.Lock()
	closed := e.closed
	cb := e.onStateChange
	e.mu.Unlock()
	if !closed && cb != nil {
		cb()
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
