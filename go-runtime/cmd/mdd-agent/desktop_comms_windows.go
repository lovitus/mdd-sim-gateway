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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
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

type incomingCallItem struct {
	Source               string // "core" | "local"
	EventKey             string
	Mode                 string // "vowifi" | "cellular"
	LineID               string
	LineName             string
	ExpectedCardID       string
	CallID               string // vowifi call_id or cellular incoming_event_id
	Caller               string
	Actionable           bool
	Blocked              string
	SIMSessionGeneration string
	NativeCallIndex      int
	CallOccurrence       uint64
}

type activeCallSession struct {
	Source          string // "core" | "local"
	Mode            string // "vowifi" | "cellular"
	LineID          string
	ExpectedCardID  string
	CallID          string
	Direction       string // "out" | "in"
	Peer            string
	SessionID       string
	WSPath          string
	StartOpID       string
	EndOpID         string
	Phase           string // "preparing" | "signalling" | "active" | "start_unknown" | "ending"
	Message         string
	Muted           bool
	StartedAt       time.Time
	AdmissionOK     bool
	Media           *desktopmedia.Client
	MediaStats      desktopmedia.AudioStats
	LastMediaEvents []string
}

type mediaLeaseResponse struct {
	SessionID string `json:"session_id"`
	WSPath    string `json:"ws_path"`
	ExpiresAt string `json:"expires_at"`
}

type desktopLineOption struct {
	Source            string // "core" | "local"
	ReaderName        string
	LineID            string
	Name              string
	CardID            string
	SessionGeneration string
	MSISDN            string
	Enabled           bool
	VoWiFiReady       bool
	VoWiFiSMS         bool
	CellularCall      bool
	CellularSMS       bool
	LocalState        string
	LocalDetail       string
}

type desktopCommsState struct {
	Authenticated    bool
	Username         string
	BaseURL          string
	AuthSessionGen   uint64
	SessionExpired   bool
	StatusBanner     string
	WSState          string // "disconnected" | "connecting" | "connected" | "expired"
	UnreadSMSCount   int
	Lines            []desktopLineOption
	IncomingCalls    []incomingCallItem
	ActiveCall       *activeCallSession
	CoreActiveCall   *activeCallSession
	LocalActiveCalls []activeCallSession
	Devices          []coreDeviceProjection
	Messages         []providermessages.Record
	Conversations    []smsConversation
	PendingSMS       []smsJournalEntry
	Calls            []callhistory.Record
	LastSnapshotAt   time.Time
	LastRefreshAt    time.Time
	LastRefreshErr   string
	MediaEventCount  int
	WSSReconnects    int
}

// desktopCommsEngine owns Plane B (Core operator auth, /v1/browser/ws, delta
// refreshes, incoming call/SMS notifications, active calls, media leases, and
// idempotent SMS sending).
type desktopCommsEngine struct {
	mu              sync.Mutex
	ctx             context.Context
	app             fyne.App
	audioFactory    AudioDeviceFactory
	dpapi           *dpapiSessionStore
	reconnectDelays []time.Duration

	baseURL      string
	origin       string
	secure       bool
	tlsMode      string
	tlsPin       string
	httpClient   *http.Client
	sessionToken string
	csrfToken    string
	username     string

	wsCancel context.CancelFunc
	wsDone   chan struct{}

	authenticated  bool
	authSessionGen uint64
	sessionExpired bool
	statusBanner   string
	wsState        string
	wssReconnects  int

	seededMessages    bool
	seenMessageIDs    map[string]struct{}
	seenMessageOrder  []string
	seenIncomingCalls map[string]struct{}
	unreadSMSCount    int

	catalog         linecatalog.Snapshot
	lineProjections []browserLineProjection
	vowifiStatuses  map[string]vowifiipc.Snapshot
	cellularCalls   []cellularmedia.IncomingCallView
	devices         []coreDeviceProjection
	messages        []providermessages.Record
	calls           []callhistory.Record
	lastSnapshotAt  time.Time
	lastRefreshAt   time.Time
	lastRefreshErr  string
	lastSnapshotID  uint64

	activeCall       *activeCallSession
	selectedPlayback string
	selectedCapture  string
	smsJournal       map[string]*smsJournalEntry
	smsJournalOrder  []string

	deltaRefreshSem  chan struct{}
	onStateChange    func()
	onCoreNewSMS     func(coreNotifyScope, providermessages.Record)
	onCoreIncoming   func(coreNotifyScope, []incomingCallItem)
	onCoreAuthChange func(coreNotifyScope)
	answeredCalls    map[string]bool
	bgCtx            context.Context
	bgCancel         context.CancelFunc
	bgWG             sync.WaitGroup
	closed           bool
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
		ctx:               bgCtx,
		bgCtx:             bgCtx,
		bgCancel:          bgCancel,
		app:               appInstance,
		audioFactory:      audioFactory,
		dpapi:             dpapi,
		reconnectDelays:   []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second},
		wsState:           "disconnected",
		seenMessageIDs:    make(map[string]struct{}),
		seenIncomingCalls: make(map[string]struct{}),
		answeredCalls:     make(map[string]bool),
		vowifiStatuses:    make(map[string]vowifiipc.Snapshot),
		smsJournal:        make(map[string]*smsJournalEntry),
		deltaRefreshSem:   make(chan struct{}, 1),
		onStateChange:     onChange,
	}
	eng.UpdateConnectionConfig(settings)
	return eng
}

func (e *desktopCommsEngine) UpdateConnectionConfig(settings config) {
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
	if e.baseURL == baseURL && e.origin == origin && e.secure == secure &&
		e.tlsMode == tlsMode && e.tlsPin == tlsPin && e.httpClient != nil {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	client, _, _, _, clientErr := pintls.NewOriginHTTPClient(baseURL, tlsMode, tlsPin, 10*time.Second)

	e.mu.Lock()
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

func (e *desktopCommsEngine) SetOnChange(fn func()) {
	e.mu.Lock()
	e.onStateChange = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetCoreAttentionHooks(onNewSMS func(coreNotifyScope, providermessages.Record), onIncoming func(coreNotifyScope, []incomingCallItem)) {
	e.mu.Lock()
	e.onCoreNewSMS = onNewSMS
	e.onCoreIncoming = onIncoming
	e.mu.Unlock()
}

func (e *desktopCommsEngine) SetOnCoreAuthChange(fn func(coreNotifyScope)) {
	e.mu.Lock()
	e.onCoreAuthChange = fn
	e.mu.Unlock()
}

func (e *desktopCommsEngine) coreScopeLocked() coreNotifyScope {
	if !e.authenticated || strings.TrimSpace(e.baseURL) == "" || strings.TrimSpace(e.username) == "" || e.authSessionGen == 0 {
		return coreNotifyScope{}
	}
	return coreNotifyScope{
		BaseURL:        e.baseURL,
		Operator:       e.username,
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
	cancel := e.bgCancel
	call := e.activeCall
	e.activeCall = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.stopWS()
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

	modemMSISDNByCard := make(map[string]string)
	for _, dev := range e.devices {
		if dev.ObservedOnly || dev.Modem == nil {
			continue
		}
		cardID := strings.TrimSpace(dev.Modem.SIM.ICCID)
		if cardID == "" || modemMSISDNByCard[cardID] != "" {
			continue
		}
		for _, num := range dev.Modem.SIM.MSISDNs {
			if clean := strings.TrimSpace(num); clean != "" {
				modemMSISDNByCard[cardID] = clean
				break
			}
		}
	}

	var lines []desktopLineOption
	for _, line := range e.catalog.Lines {
		if line.Deleted {
			continue
		}
		lp := projByLine[line.ID]
		msisdn := strings.TrimSpace(line.SIM.MSISDN)
		if msisdn == "" {
			msisdn = modemMSISDNByCard[strings.TrimSpace(line.CardID)]
		}
		lines = append(lines, desktopLineOption{
			Source:       "core",
			LineID:       line.ID,
			Name:         firstNonEmpty(line.Name, line.ID),
			CardID:       line.CardID,
			MSISDN:       msisdn,
			Enabled:      line.Enabled,
			VoWiFiReady:  lp.Operations["vowifi_call"].Ready,
			VoWiFiSMS:    lp.Operations["vowifi_sms"].Ready,
			CellularCall: lp.Operations["cellular_call"].Ready,
			CellularSMS:  lp.Operations["cellular_sms"].Ready,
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

	return desktopCommsState{
		Authenticated:   e.authenticated,
		Username:        e.username,
		BaseURL:         e.baseURL,
		AuthSessionGen:  e.authSessionGen,
		SessionExpired:  e.sessionExpired,
		StatusBanner:    e.statusBanner,
		WSState:         e.wsState,
		UnreadSMSCount:  e.unreadSMSCount,
		Lines:           lines,
		IncomingCalls:   e.collectIncomingCallsLocked(),
		ActiveCall:      callCopy,
		CoreActiveCall:  callCopy,
		Devices:         append([]coreDeviceProjection(nil), e.devices...),
		Messages:        append([]providermessages.Record(nil), e.messages...),
		Conversations:   buildConversations(e.messages),
		PendingSMS:      pendingSMS,
		Calls:           append([]callhistory.Record(nil), e.calls...),
		LastSnapshotAt:  e.lastSnapshotAt,
		LastRefreshAt:   e.lastRefreshAt,
		LastRefreshErr:  e.lastRefreshErr,
		MediaEventCount: mediaEventCount,
		WSSReconnects:   e.wssReconnects,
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
	for _, l := range e.catalog.Lines {
		if !l.Deleted && l.ID == lineID {
			return l, true
		}
	}
	return linecatalog.Line{}, false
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
