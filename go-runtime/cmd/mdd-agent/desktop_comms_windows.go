//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"fyne.io/fyne/v2"
	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
	"golang.org/x/sys/windows"
)

const browserAuthCloseCode = websocket.StatusCode(4401)

const (
	maxHistoricalSeenMessageIDs   = 500
	maxSubmittedSMSJournalEntries = 200
)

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

func newDesktopOpID(prefix string) string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + "-" + hex.EncodeToString(raw[:])
}

func coreHTTPBaseURL(serverURL string) (baseURL, origin string, secure bool, err error) {
	parsed, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil || parsed.Host == "" {
		return "", "", false, errors.New("invalid Core server URL")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "wss":
		return "https://" + parsed.Host, "https://" + parsed.Host, true, nil
	case "http", "ws":
		return "http://" + parsed.Host, "http://" + parsed.Host, false, nil
	default:
		return "", "", false, errors.New("Core URL scheme must be https, wss, http, or ws")
	}
}

func buildPinnedCoreHTTPClient(secure bool, tlsMode, tlsPin string) (*http.Client, error) {
	if !secure {
		return &http.Client{
			Timeout: 45 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("Core HTTP redirect refused")
			},
		}, nil
	}
	tlsConfig := &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	}
	switch strings.TrimSpace(tlsMode) {
	case "system":
		if strings.TrimSpace(tlsPin) != "" {
			return nil, errors.New("system TLS mode cannot also specify a certificate pin")
		}
	case "", "pin":
		normalized, err := desktopmedia.NormalizePin(tlsPin)
		if err != nil {
			return nil, err
		}
		expectedBytes, err := hex.DecodeString(normalized)
		if err != nil {
			return nil, err
		}
		tlsConfig.InsecureSkipVerify = true // #nosec G402 -- verified via exact SHA-256 pin below.
		tlsConfig.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("Core TLS server supplied no certificate")
			}
			actual := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if subtle.ConstantTimeCompare(actual[:], expectedBytes) != 1 {
				return errors.New("Core TLS certificate fingerprint mismatch")
			}
			return nil
		}
	default:
		return nil, errors.New("TLS mode must be system or pin")
	}
	return &http.Client{
		Timeout: 45 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig:     tlsConfig,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			ForceAttemptHTTP2:   false,
			TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("Core HTTP redirect refused")
		},
	}, nil
}

// --- User-SID DPAPI session persistence (never HKLM, agent.json, or agent_token) ---

type dpapiSessionRecord struct {
	BaseURL      string `json:"base_url"`
	Username     string `json:"username"`
	SessionToken string `json:"session_token"`
	CSRFToken    string `json:"csrf_token"`
}

type dpapiSessionStore struct {
	path      string
	protect   func([]byte) ([]byte, error)
	unprotect func([]byte) ([]byte, error)
}

func defaultDPAPISessionStore() *dpapiSessionStore {
	baseDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(baseDir) == "" {
		return nil
	}
	return &dpapiSessionStore{
		path:      filepath.Join(baseDir, "MDD", "desktop-session.dpapi"),
		protect:   protectUserDPAPI,
		unprotect: unprotectUserDPAPI,
	}
}

func protectUserDPAPI(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("empty DPAPI payload")
	}
	inBlob := windows.DataBlob{
		Size: uint32(len(plain)),
		Data: &plain[0],
	}
	var outBlob windows.DataBlob
	// User-SID scope only (no CRYPTPROTECT_LOCAL_MACHINE), UI forbidden.
	if err := windows.CryptProtectData(&inBlob, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &outBlob); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.Data)))
	return append([]byte(nil), unsafe.Slice(outBlob.Data, outBlob.Size)...), nil
}

func unprotectUserDPAPI(cipher []byte) ([]byte, error) {
	if len(cipher) == 0 {
		return nil, errors.New("empty DPAPI ciphertext")
	}
	inBlob := windows.DataBlob{
		Size: uint32(len(cipher)),
		Data: &cipher[0],
	}
	var outBlob windows.DataBlob
	if err := windows.CryptUnprotectData(&inBlob, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &outBlob); err != nil {
		return nil, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(outBlob.Data)))
	return append([]byte(nil), unsafe.Slice(outBlob.Data, outBlob.Size)...), nil
}

func (s *dpapiSessionStore) Save(rec dpapiSessionRecord) error {
	if s == nil || s.path == "" {
		return nil
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	cipher, err := s.protect(raw)
	clear(raw)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(cipher)
	return os.WriteFile(s.path, []byte(encoded), 0o600)
}

func (s *dpapiSessionStore) Load() (dpapiSessionRecord, error) {
	if s == nil || s.path == "" {
		return dpapiSessionRecord{}, os.ErrNotExist
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return dpapiSessionRecord{}, err
	}
	cipher, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil {
		return dpapiSessionRecord{}, err
	}
	plain, err := s.unprotect(cipher)
	if err != nil {
		return dpapiSessionRecord{}, err
	}
	defer clear(plain)
	var rec dpapiSessionRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return dpapiSessionRecord{}, err
	}
	return rec, nil
}

func (s *dpapiSessionStore) Clear() {
	if s == nil || s.path == "" {
		return
	}
	_ = os.Remove(s.path)
}

// --- Core Snapshot & API Models ---

type browserLineProjection struct {
	LineID     string                         `json:"line_id"`
	Facts      []state.FactView               `json:"facts"`
	Operations map[string]state.Readiness     `json:"operations"`
	Incoming   *vowifiipc.PendingIncomingCall `json:"incoming,omitempty"`
	Active     *vowifiipc.ActiveCall          `json:"active,omitempty"`
}

type coreDeviceLineProjection struct {
	ID         string                     `json:"id"`
	Name       string                     `json:"name,omitempty"`
	Enabled    bool                       `json:"enabled"`
	Operations map[string]state.Readiness `json:"operations"`
}

type coreEndpointProjection struct {
	ID                 string                    `json:"id"`
	Kind               string                    `json:"kind"`
	SlotID             string                    `json:"slot_id,omitempty"`
	SlotLabel          string                    `json:"slot_label,omitempty"`
	EID                string                    `json:"eid,omitempty"`
	CardIDs            []string                  `json:"card_ids"`
	Association        string                    `json:"association"`
	Code               string                    `json:"code,omitempty"`
	OperationCandidate bool                      `json:"operation_candidate"`
	Line               *coreDeviceLineProjection `json:"line,omitempty"`
}

type coreRawDeviceProjection struct {
	Binding                   *linecatalog.RawModemBinding  `json:"binding,omitempty"`
	Capture                   *agentlink.RawUSBRecoveryFact `json:"capture,omitempty"`
	SourceSessions            []agentlink.RawUSBSessionFact `json:"source_sessions,omitempty"`
	ImporterSessions          []agentlink.RawUSBSessionFact `json:"importer_sessions,omitempty"`
	ImporterAgentID           string                        `json:"importer_agent_id,omitempty"`
	ImporterProcessGeneration string                        `json:"importer_process_generation,omitempty"`
	ImportedModem             *agentlink.ModemFact          `json:"imported_modem,omitempty"`
	TransportReady            bool                          `json:"transport_ready"`
}

type coreDeviceProjection struct {
	ObservedOnly       bool                     `json:"observed_only,omitempty"`
	ObservationVersion string                   `json:"observation_version,omitempty"`
	LastObservedAt     time.Time                `json:"last_observed_at,omitempty"`
	ID                 string                   `json:"id"`
	Kind               string                   `json:"kind"`
	Mode               string                   `json:"mode"`
	AgentID            string                   `json:"agent_id"`
	ProcessGeneration  string                   `json:"process_generation"`
	Condition          string                   `json:"condition"`
	Code               string                   `json:"code,omitempty"`
	Reader             *agentlink.ReaderFact    `json:"reader,omitempty"`
	Modem              *agentlink.ModemFact     `json:"modem,omitempty"`
	Raw                *coreRawDeviceProjection `json:"raw,omitempty"`
	Endpoints          []coreEndpointProjection `json:"endpoints"`
}

type browserSnapshot struct {
	Type              string                           `json:"type"`
	SchemaVersion     int                              `json:"schema_version"`
	Sequence          uint64                           `json:"sequence"`
	At                time.Time                        `json:"at"`
	Lines             []browserLineProjection          `json:"lines"`
	Agents            []agentlink.ConnectionStatus     `json:"agents"`
	Messages          []providermessages.Record        `json:"messages,omitempty"`
	Catalog           linecatalog.Snapshot             `json:"catalog"`
	Devices           []coreDeviceProjection           `json:"devices,omitempty"`
	CellularCalls     []cellularmedia.IncomingCallView `json:"cellular_calls,omitempty"`
	CellularCallError string                           `json:"cellular_call_error,omitempty"`
}

type coreAPIError struct {
	Status int
	Code   string
	Detail string
}

func (e *coreAPIError) Error() string {
	if e.Detail != "" && e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Code, e.Detail)
	}
	if e.Code != "" {
		return fmt.Sprintf("HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func isAmbiguousCallStartError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	var apiErr *coreAPIError
	if !errors.As(err, &apiErr) {
		return true
	}
	if apiErr.Status >= 500 {
		return true
	}
	switch apiErr.Code {
	case "operation_timeout", "provider_transport_failed", "invalid_provider_response",
		"cellular_call_start_uncertain", "cellular_incoming_answer_uncertain":
		return true
	default:
		return false
	}
}

type desktopLineOption struct {
	LineID       string
	Name         string
	CardID       string
	Enabled      bool
	VoWiFiReady  bool
	VoWiFiSMS    bool
	CellularCall bool
	CellularSMS  bool
}

type incomingCallItem struct {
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
	LastMediaEvents []string
}

type smsJournalEntry struct {
	Key         string
	LineID      string
	Transport   string
	CardID      string
	Recipient   string
	Body        string
	OperationID string
	MessageID   string
	State       string // "pending" | "submitted" | "uncertain" | "failed"
	Error       string
}

type smsConversation struct {
	Key       string
	LineID    string
	Transport string
	Peer      string
	LastAt    time.Time
	Preview   string
	Unread    int
	Messages  []providermessages.Record
}

type desktopCommsState struct {
	Authenticated   bool
	Username        string
	BaseURL         string
	SessionExpired  bool
	StatusBanner    string
	WSState         string // "disconnected" | "connecting" | "connected" | "expired"
	UnreadSMSCount  int
	Lines           []desktopLineOption
	IncomingCalls   []incomingCallItem
	ActiveCall      *activeCallSession
	Devices         []coreDeviceProjection
	Messages        []providermessages.Record
	Conversations   []smsConversation
	Calls           []callhistory.Record
	LastSnapshotAt  time.Time
	LastRefreshAt   time.Time
	LastRefreshErr  string
	MediaEventCount int
	WSSReconnects   int
}

type mediaLeaseResponse struct {
	SessionID string `json:"session_id"`
	WSPath    string `json:"ws_path"`
	ExpiresAt string `json:"expires_at"`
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

	deltaRefreshSem chan struct{}
	onStateChange   func()
	bgCtx           context.Context
	bgCancel        context.CancelFunc
	bgWG            sync.WaitGroup
	closed          bool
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
		vowifiStatuses:    make(map[string]vowifiipc.Snapshot),
		smsJournal:        make(map[string]*smsJournalEntry),
		deltaRefreshSem:   make(chan struct{}, 1),
		onStateChange:     onChange,
	}
	eng.UpdateConnectionConfig(settings)
	return eng
}

func (e *desktopCommsEngine) UpdateConnectionConfig(settings config) {
	baseURL, origin, secure, err := coreHTTPBaseURL(settings.Agent.ServerURL)
	if err != nil {
		return
	}
	tlsMode := strings.TrimSpace(settings.Agent.TLSMode)
	tlsPin := strings.TrimSpace(settings.Agent.TLSFingerprint)
	if tlsPin != "" && tlsMode == "" {
		tlsMode = "pin"
	}
	if secure && (tlsMode == "" || tlsMode == "pin") {
		if normalized, normErr := desktopmedia.NormalizePin(tlsPin); normErr == nil {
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

	client, clientErr := buildPinnedCoreHTTPClient(secure, tlsMode, tlsPin)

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
	e.mu.Unlock()

	if oldClient != nil {
		oldClient.CloseIdleConnections()
	}
	if changed {
		e.emitChange()
	}
}

func (e *desktopCommsEngine) SetOnChange(fn func()) {
	e.mu.Lock()
	e.onStateChange = fn
	e.mu.Unlock()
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

func (e *desktopCommsEngine) RestoreSavedSession(ctx context.Context) error {
	dpapi := e.getDPAPI()
	if dpapi == nil {
		return nil
	}
	rec, err := dpapi.Load()
	if err != nil {
		return err
	}
	e.mu.Lock()
	baseURL := e.baseURL
	client := e.httpClient
	origin := e.origin
	e.mu.Unlock()
	if baseURL == "" || client == nil || !strings.EqualFold(rec.BaseURL, baseURL) || rec.SessionToken == "" {
		return errors.New("saved session does not match configured Core")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/auth/status", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("Cookie", "mdd_session="+rec.SessionToken)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		dpapi.Clear()
		return errors.New("saved session expired")
	}
	var out struct {
		Authenticated bool   `json:"authenticated"`
		Username      string `json:"username"`
		Token         string `json:"token"`
		CSRF          string `json:"csrf"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out); err != nil || !out.Authenticated {
		dpapi.Clear()
		return errors.New("saved session rejected")
	}
	tok := out.Token
	if tok == "" {
		tok = rec.SessionToken
	}
	csrf := out.CSRF
	if csrf == "" {
		csrf = rec.CSRFToken
	}
	user := out.Username
	if user == "" {
		user = rec.Username
	}
	e.activateSession(user, tok, csrf)
	return nil
}

func (e *desktopCommsEngine) Login(ctx context.Context, username, password string, remember bool) error {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return errors.New("username and password are required")
	}
	e.mu.Lock()
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	e.mu.Unlock()
	if baseURL == "" || client == nil {
		return errors.New("Core connection is not configured or TLS pin is invalid")
	}
	payload, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/auth/login", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return parseCoreError(resp.StatusCode, raw)
	}
	var out struct {
		OK            bool   `json:"ok"`
		Authenticated bool   `json:"authenticated"`
		Token         string `json:"token"`
		CSRF          string `json:"csrf"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || !out.Authenticated || strings.TrimSpace(out.CSRF) == "" {
		return errors.New("invalid login response from Core")
	}
	sessionToken := strings.TrimSpace(out.Token)
	for _, c := range resp.Cookies() {
		if c.Name == "mdd_session" && strings.TrimSpace(c.Value) != "" {
			sessionToken = strings.TrimSpace(c.Value)
			break
		}
	}
	if sessionToken == "" {
		return errors.New("Core login did not return mdd_session token")
	}
	dpapi := e.getDPAPI()
	if remember && dpapi != nil {
		_ = dpapi.Save(dpapiSessionRecord{
			BaseURL:      baseURL,
			Username:     username,
			SessionToken: sessionToken,
			CSRFToken:    out.CSRF,
		})
	} else if !remember && dpapi != nil {
		dpapi.Clear()
	}
	e.activateSession(username, sessionToken, out.CSRF)
	return nil
}

func (e *desktopCommsEngine) activateSession(username, sessionToken, csrfToken string) {
	e.stopWS()

	e.mu.Lock()
	e.username = username
	e.sessionToken = sessionToken
	e.csrfToken = csrfToken
	e.authenticated = true
	e.sessionExpired = false
	e.statusBanner = ""
	e.wsState = "connecting"
	e.seededMessages = false
	e.seenMessageIDs = make(map[string]struct{})
	e.seenMessageOrder = nil
	e.seenIncomingCalls = make(map[string]struct{})
	e.unreadSMSCount = 0
	e.wssReconnects = 0

	wsCtx, wsCancel := context.WithCancel(e.ctx)
	wsDone := make(chan struct{})
	e.wsCancel = wsCancel
	e.wsDone = wsDone
	e.mu.Unlock()

	e.emitChange()
	go e.runBrowserWSLoop(wsCtx, wsDone)
}

func (e *desktopCommsEngine) Logout(ctx context.Context) error {
	e.stopWS()

	e.mu.Lock()
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	tok := e.sessionToken
	csrf := e.csrfToken
	wasAuth := e.authenticated
	e.mu.Unlock()

	if wasAuth && baseURL != "" && client != nil && tok != "" {
		outCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		req, err := http.NewRequestWithContext(outCtx, http.MethodPost, baseURL+"/api/auth/logout", bytes.NewReader([]byte("{}")))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", origin)
			req.Header.Set("Cookie", "mdd_session="+tok)
			if csrf != "" {
				req.Header.Set("X-MDD-CSRF-Token", csrf)
			}
			if resp, doErr := client.Do(req); doErr == nil {
				_ = resp.Body.Close()
			}
		}
		cancel()
	}

	e.clearAuthState(false, "")
	return nil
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

func (e *desktopCommsEngine) stopWS() {
	e.mu.Lock()
	cancel := e.wsCancel
	done := e.wsDone
	e.wsCancel = nil
	e.wsDone = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
}

func (e *desktopCommsEngine) clearAuthState(expired bool, banner string) {
	if dpapi := e.getDPAPI(); dpapi != nil {
		dpapi.Clear()
	}
	e.mu.Lock()
	call := e.activeCall
	e.activeCall = nil
	e.authenticated = false
	e.sessionToken = ""
	e.csrfToken = ""
	e.username = ""
	e.sessionExpired = expired
	e.statusBanner = banner
	if expired {
		e.wsState = "expired"
	} else {
		e.wsState = "disconnected"
	}
	e.linesClearLocked()
	e.mu.Unlock()

	if call != nil && call.Media != nil {
		_ = call.Media.Close()
	}
	e.emitChange()
}

func (e *desktopCommsEngine) linesClearLocked() {
	e.lineProjections = nil
	e.catalog = linecatalog.Snapshot{}
	e.cellularCalls = nil
	e.vowifiStatuses = make(map[string]vowifiipc.Snapshot)
	e.devices = nil
	e.messages = nil
	e.calls = nil
	e.seededMessages = false
	e.seenMessageIDs = make(map[string]struct{})
	e.seenMessageOrder = nil
	e.seenIncomingCalls = make(map[string]struct{})
	e.unreadSMSCount = 0
}

func (e *desktopCommsEngine) handleAuthExpired() {
	e.mu.Lock()
	cancel := e.wsCancel
	e.wsCancel = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.clearAuthState(true, "Session expired — sign in again")
}

func (e *desktopCommsEngine) runBrowserWSLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		authExpired, gotSnapshot, err := e.runBrowserWSOnce(ctx)
		if authExpired {
			e.handleAuthExpired()
			return
		}
		if ctx.Err() != nil {
			return
		}
		if gotSnapshot {
			attempt = 0
		}
		e.mu.Lock()
		if ctx.Err() != nil || !e.authenticated {
			e.mu.Unlock()
			return
		}
		e.wssReconnects++
		e.wsState = "connecting"
		if err != nil {
			e.lastRefreshErr = err.Error()
		}
		delays := e.reconnectDelays
		e.mu.Unlock()
		e.emitChange()

		delay := 30 * time.Second
		if len(delays) > 0 {
			idx := min(attempt, len(delays)-1)
			delay = delays[idx]
		}
		attempt++
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (e *desktopCommsEngine) runBrowserWSOnce(ctx context.Context) (authExpired bool, gotSnapshot bool, err error) {
	e.mu.Lock()
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	tok := e.sessionToken
	e.mu.Unlock()
	if baseURL == "" || client == nil || tok == "" {
		return true, false, errors.New("missing authenticated session")
	}

	wsURL := strings.Replace(strings.Replace(baseURL, "https://", "wss://", 1), "http://", "ws://", 1) + "/v1/browser/ws?auth_close=1"
	headers := http.Header{
		"Origin": []string{origin},
		"Cookie": []string{"mdd_session=" + tok},
	}
	dialCtx, cancelDial := context.WithTimeout(ctx, 10*time.Second)
	sock, resp, err := websocket.Dial(dialCtx, wsURL, &websocket.DialOptions{
		HTTPClient:      client,
		HTTPHeader:      headers,
		CompressionMode: websocket.CompressionDisabled,
	})
	cancelDial()
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return true, false, err
		}
		return false, false, err
	}
	defer sock.CloseNow()
	sock.SetReadLimit(4 << 20)

	e.mu.Lock()
	e.wsState = "connected"
	e.lastRefreshErr = ""
	e.mu.Unlock()
	e.emitChange()

	for {
		kind, payload, readErr := sock.Read(ctx)
		if readErr != nil {
			var closeErr websocket.CloseError
			if errors.As(readErr, &closeErr) && closeErr.Code == browserAuthCloseCode {
				return true, gotSnapshot, readErr
			}
			return false, gotSnapshot, readErr
		}
		if kind != websocket.MessageText || len(payload) == 0 {
			continue
		}
		var snap browserSnapshot
		if unmarshalErr := json.Unmarshal(payload, &snap); unmarshalErr != nil {
			continue
		}
		if snap.Type != "" && snap.Type != "browser.snapshot" {
			continue
		}
		gotSnapshot = true
		e.applyBrowserSnapshot(snap)
		e.triggerDeltaRefresh()
	}
}

func (e *desktopCommsEngine) applyBrowserSnapshot(snap browserSnapshot) {
	var newSMS []providermessages.Record
	var newIncoming []incomingCallItem

	e.mu.Lock()
	e.lastSnapshotAt = snap.At
	if e.lastSnapshotAt.IsZero() {
		e.lastSnapshotAt = time.Now().UTC()
	}
	e.lastSnapshotID++
	if !sameLineProjections(e.lineProjections, snap.Lines) {
		e.lineProjections = append([]browserLineProjection(nil), snap.Lines...)
	}
	if !sameCatalog(e.catalog, snap.Catalog) {
		e.catalog = snap.Catalog
	}
	if snap.Devices != nil && !sameDevices(e.devices, snap.Devices) {
		e.devices = append([]coreDeviceProjection(nil), snap.Devices...)
	}
	if !sameCellularIncoming(e.cellularCalls, snap.CellularCalls) {
		e.cellularCalls = append([]cellularmedia.IncomingCallView(nil), snap.CellularCalls...)
	}
	if snap.Messages != nil {
		newSMS = e.mergeMessagesLocked(snap.Messages)
	}
	newIncoming = e.detectIncomingCallsLocked()
	e.mu.Unlock()

	for _, msg := range newSMS {
		e.notifyIncomingSMS(msg)
	}
	for _, call := range newIncoming {
		e.notifyIncomingCall(call)
	}
	e.emitChange()
}

func (e *desktopCommsEngine) mergeMessagesLocked(incoming []providermessages.Record) []providermessages.Record {
	var newlyReceived []providermessages.Record
	if !e.seededMessages {
		for _, m := range incoming {
			if _, seen := e.seenMessageIDs[m.EventID]; !seen {
				e.seenMessageIDs[m.EventID] = struct{}{}
				e.seenMessageOrder = append(e.seenMessageOrder, m.EventID)
			}
		}
		e.seededMessages = true
		if !sameMessages(e.messages, incoming) {
			e.messages = sortMessagesDesc(incoming)
		}
		e.pruneSeenMessageIDsLocked()
		e.pruneSMSJournalLocked()
		return nil
	}

	byID := make(map[string]providermessages.Record, len(e.messages)+len(incoming))
	for _, m := range e.messages {
		byID[m.EventID] = m
	}
	for _, m := range incoming {
		if _, seen := e.seenMessageIDs[m.EventID]; !seen {
			e.seenMessageIDs[m.EventID] = struct{}{}
			e.seenMessageOrder = append(e.seenMessageOrder, m.EventID)
			if m.Kind == providermessages.KindReceived {
				newlyReceived = append(newlyReceived, m)
				e.unreadSMSCount++
			}
		}
		byID[m.EventID] = m
	}
	merged := make([]providermessages.Record, 0, len(byID))
	for _, m := range byID {
		merged = append(merged, m)
	}
	merged = sortMessagesDesc(merged)
	if !sameMessages(e.messages, merged) {
		e.messages = merged
	}
	e.pruneSeenMessageIDsLocked()
	e.pruneSMSJournalLocked()
	return newlyReceived
}

func (e *desktopCommsEngine) pruneSeenMessageIDsLocked() {
	if len(e.seenMessageIDs) <= maxHistoricalSeenMessageIDs {
		return
	}
	active := make(map[string]struct{}, len(e.messages))
	for _, m := range e.messages {
		active[m.EventID] = struct{}{}
	}
	historicalCount := 0
	for _, id := range e.seenMessageOrder {
		if _, isActive := active[id]; !isActive {
			historicalCount++
		}
	}
	if historicalCount <= maxHistoricalSeenMessageIDs {
		return
	}
	toDrop := historicalCount - maxHistoricalSeenMessageIDs
	kept := e.seenMessageOrder[:0]
	for _, id := range e.seenMessageOrder {
		if _, isActive := active[id]; !isActive && toDrop > 0 {
			delete(e.seenMessageIDs, id)
			toDrop--
			continue
		}
		kept = append(kept, id)
	}
	e.seenMessageOrder = kept
}

func (e *desktopCommsEngine) removeSMSJournalKeyOrderLocked(key string) {
	kept := e.smsJournalOrder[:0]
	for _, existing := range e.smsJournalOrder {
		if existing != key {
			kept = append(kept, existing)
		}
	}
	e.smsJournalOrder = kept
}

func (e *desktopCommsEngine) pruneSMSJournalLocked() {
	if len(e.smsJournal) == 0 {
		e.smsJournalOrder = nil
		return
	}
	for key, entry := range e.smsJournal {
		if entry == nil || entry.State != "submitted" {
			continue
		}
		if e.smsJournalEntryReconciledLocked(entry) {
			delete(e.smsJournal, key)
		}
	}
	submittedCount := 0
	for _, entry := range e.smsJournal {
		if entry != nil && entry.State == "submitted" {
			submittedCount++
		}
	}
	if submittedCount > maxSubmittedSMSJournalEntries {
		toDrop := submittedCount - maxSubmittedSMSJournalEntries
		for _, key := range e.smsJournalOrder {
			if toDrop <= 0 {
				break
			}
			entry := e.smsJournal[key]
			if entry != nil && entry.State == "submitted" {
				delete(e.smsJournal, key)
				toDrop--
			}
		}
	}
	kept := e.smsJournalOrder[:0]
	seenInOrder := make(map[string]struct{}, len(e.smsJournal))
	for _, key := range e.smsJournalOrder {
		if _, ok := e.smsJournal[key]; ok {
			if _, dup := seenInOrder[key]; !dup {
				seenInOrder[key] = struct{}{}
				kept = append(kept, key)
			}
		}
	}
	e.smsJournalOrder = kept
}

func (e *desktopCommsEngine) smsJournalEntryReconciledLocked(entry *smsJournalEntry) bool {
	for _, m := range e.messages {
		if m.Kind != providermessages.KindSubmitted {
			continue
		}
		if entry.MessageID != "" && m.MessageID == entry.MessageID {
			return true
		}
		if m.LineID == entry.LineID && m.Transport == entry.Transport &&
			m.Recipient == entry.Recipient && m.Body == entry.Body {
			return true
		}
	}
	return false
}

func sortMessagesDesc(in []providermessages.Record) []providermessages.Record {
	out := append([]providermessages.Record(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		ti, tj := out[i].ObservedAt, out[j].ObservedAt
		if ti.IsZero() {
			ti = out[i].ReceivedAt
		}
		if tj.IsZero() {
			tj = out[j].ReceivedAt
		}
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		return out[i].EventID > out[j].EventID
	})
	return out
}

func (e *desktopCommsEngine) detectIncomingCallsLocked() []incomingCallItem {
	current := e.collectIncomingCallsLocked()
	activeKeys := make(map[string]struct{}, len(current))
	var fresh []incomingCallItem
	for _, item := range current {
		activeKeys[item.EventKey] = struct{}{}
		if _, seen := e.seenIncomingCalls[item.EventKey]; !seen {
			e.seenIncomingCalls[item.EventKey] = struct{}{}
			fresh = append(fresh, item)
		}
	}
	// Prune cleared incoming keys so future calls with different event IDs trigger cleanly.
	for key := range e.seenIncomingCalls {
		if _, stillActive := activeKeys[key]; !stillActive {
			delete(e.seenIncomingCalls, key)
		}
	}
	return fresh
}

func (e *desktopCommsEngine) collectIncomingCallsLocked() []incomingCallItem {
	lineByID := make(map[string]linecatalog.Line, len(e.catalog.Lines))
	for _, l := range e.catalog.Lines {
		lineByID[l.ID] = l
	}
	var out []incomingCallItem
	seenVoWiFi := make(map[string]struct{})
	for _, lp := range e.lineProjections {
		if lp.Incoming != nil && lp.Incoming.CallID != "" {
			line := lineByID[lp.LineID]
			key := "vowifi:" + lp.LineID + ":" + lp.Incoming.CallID
			seenVoWiFi[key] = struct{}{}
			out = append(out, incomingCallItem{
				EventKey:       key,
				Mode:           "vowifi",
				LineID:         lp.LineID,
				LineName:       firstNonEmpty(line.Name, lp.LineID),
				ExpectedCardID: line.CardID,
				CallID:         lp.Incoming.CallID,
				Caller:         firstNonEmpty(lp.Incoming.Caller, "未知号码"),
				Actionable:     true,
			})
		}
	}
	for lineID, st := range e.vowifiStatuses {
		if st.PendingIncomingCall != nil && st.PendingIncomingCall.CallID != "" {
			key := "vowifi:" + lineID + ":" + st.PendingIncomingCall.CallID
			if _, dup := seenVoWiFi[key]; dup {
				continue
			}
			line := lineByID[lineID]
			out = append(out, incomingCallItem{
				EventKey:       key,
				Mode:           "vowifi",
				LineID:         lineID,
				LineName:       firstNonEmpty(line.Name, lineID),
				ExpectedCardID: line.CardID,
				CallID:         st.PendingIncomingCall.CallID,
				Caller:         firstNonEmpty(st.PendingIncomingCall.Caller, "未知号码"),
				Actionable:     true,
			})
		}
	}
	for _, cc := range e.cellularCalls {
		if cc.State != "ringing_in" {
			continue
		}
		line := lineByID[cc.LineID]
		out = append(out, incomingCallItem{
			EventKey:             "cellular:" + cc.IncomingEventID,
			Mode:                 "cellular",
			LineID:               cc.LineID,
			LineName:             firstNonEmpty(line.Name, cc.LineID),
			ExpectedCardID:       firstNonEmpty(cc.CardID, line.CardID),
			CallID:               cc.IncomingEventID,
			Caller:               firstNonEmpty(cc.Number, "未知号码"),
			Actionable:           cc.Actionable,
			Blocked:              cc.Blocked,
			SIMSessionGeneration: cc.SIMSessionGeneration,
			NativeCallIndex:      cc.NativeCallIndex,
			CallOccurrence:       cc.Occurrence,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EventKey < out[j].EventKey })
	return out
}

func (e *desktopCommsEngine) triggerDeltaRefresh() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	select {
	case e.deltaRefreshSem <- struct{}{}:
		e.bgWG.Add(1)
		e.mu.Unlock()
		go func() {
			defer e.bgWG.Done()
			defer func() { <-e.deltaRefreshSem }()
			ctx, cancel := context.WithTimeout(e.bgCtx, 10*time.Second)
			defer cancel()
			_ = e.refreshDeltas(ctx)
		}()
	default:
		e.mu.Unlock()
	}
}

func (e *desktopCommsEngine) refreshDeltas(ctx context.Context) error {
	e.mu.Lock()
	auth := e.authenticated
	lines := append([]linecatalog.Line(nil), e.catalog.Lines...)
	e.mu.Unlock()
	if !auth {
		return nil
	}

	var msgOut struct {
		Messages []providermessages.Record `json:"messages"`
	}
	var callsOut struct {
		Calls []callhistory.Record `json:"calls"`
	}
	var devOut struct {
		Devices []coreDeviceProjection `json:"devices"`
	}

	var errs []error
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/messages?limit=50", nil, &msgOut, nil); err != nil {
		errs = append(errs, err)
	}
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/calls?limit=50", nil, &callsOut, nil); err != nil {
		errs = append(errs, err)
	}
	if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/devices", nil, &devOut, nil); err != nil {
		errs = append(errs, err)
	}

	vowifiUpdated := make(map[string]vowifiipc.Snapshot)
	for _, line := range lines {
		if !line.Enabled || line.Deleted {
			continue
		}
		var st vowifiipc.Snapshot
		if err := e.doCoreJSON(ctx, http.MethodGet, "/v1/lines/"+url.PathEscape(line.ID)+"/vowifi/status", nil, &st, nil); err == nil {
			vowifiUpdated[line.ID] = st
		}
	}

	var newSMS []providermessages.Record
	var newIncoming []incomingCallItem
	changed := false

	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return nil
	}
	e.lastRefreshAt = time.Now().UTC()
	if len(errs) > 0 {
		e.lastRefreshErr = errs[0].Error()
	} else {
		e.lastRefreshErr = ""
	}
	if msgOut.Messages != nil {
		beforeLen := len(e.messages)
		newSMS = e.mergeMessagesLocked(msgOut.Messages)
		if len(e.messages) != beforeLen || len(newSMS) > 0 {
			changed = true
		}
	}
	if callsOut.Calls != nil && !sameCalls(e.calls, callsOut.Calls) {
		e.calls = append([]callhistory.Record(nil), callsOut.Calls...)
		changed = true
	}
	if devOut.Devices != nil && !sameDevices(e.devices, devOut.Devices) {
		e.devices = append([]coreDeviceProjection(nil), devOut.Devices...)
		changed = true
	}
	for lineID, st := range vowifiUpdated {
		prev, ok := e.vowifiStatuses[lineID]
		if !ok || !sameVoWiFiStatus(prev, st) {
			e.vowifiStatuses[lineID] = st
			changed = true
		}
	}
	newIncoming = e.detectIncomingCallsLocked()
	e.mu.Unlock()

	for _, msg := range newSMS {
		e.notifyIncomingSMS(msg)
	}
	for _, call := range newIncoming {
		e.notifyIncomingCall(call)
	}
	if changed || len(newSMS) > 0 || len(newIncoming) > 0 || len(errs) > 0 {
		e.emitChange()
	}
	if len(errs) > 0 {
		return errs[0]
	}
	return nil
}

func (e *desktopCommsEngine) MarkAllSMSRead() {
	if e.markAllSMSReadSilent() {
		e.emitChange()
	}
}

func (e *desktopCommsEngine) markAllSMSReadSilent() bool {
	e.mu.Lock()
	changed := e.unreadSMSCount != 0
	e.unreadSMSCount = 0
	e.mu.Unlock()
	return changed
}

func (e *desktopCommsEngine) notifyIncomingSMS(msg providermessages.Record) {
	if e.app == nil {
		return
	}
	preview := strings.TrimSpace(msg.Body)
	if len([]rune(preview)) > 80 {
		preview = string([]rune(preview)[:80]) + "…"
	}
	e.app.SendNotification(fyne.NewNotification("新短信 · "+firstNonEmpty(msg.Sender, msg.LineID), preview))
}

func (e *desktopCommsEngine) notifyIncomingCall(call incomingCallItem) {
	if e.app == nil {
		return
	}
	modeLabel := "VoWiFi"
	if call.Mode == "cellular" {
		modeLabel = "蜂窝"
	}
	e.app.SendNotification(fyne.NewNotification("来电 · "+modeLabel, fmt.Sprintf("%s (%s)", call.Caller, call.LineName)))
}

// --- Outbound / Incoming Call & Media Lifecycle ---

func (e *desktopCommsEngine) StartCall(ctx context.Context, lineID, mode, rawCallee string) error {
	callee, err := normalizeDialTarget(rawCallee)
	if err != nil {
		return err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "vowifi" && mode != "cellular" {
		return errors.New("call mode must be vowifi or cellular")
	}

	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return errors.New("请先登录 Core 操作员会话")
	}
	if e.activeCall != nil {
		e.mu.Unlock()
		return errors.New("已有通话在进行中")
	}
	line, ok := e.findCatalogLineLocked(lineID)
	if !ok {
		e.mu.Unlock()
		return errors.New("未找到所选线路")
	}
	playbackID, captureID := e.selectedPlayback, e.selectedCapture
	callID := newDesktopOpID("desktop-call")
	startOpID := newDesktopOpID("desktop-call-start")
	session := &activeCallSession{
		Mode:           mode,
		LineID:         line.ID,
		ExpectedCardID: line.CardID,
		CallID:         callID,
		Direction:      "out",
		Peer:           callee,
		StartOpID:      startOpID,
		Phase:          "preparing",
		Message:        "正在打开音频设备并校验双向媒体",
	}
	e.activeCall = session
	e.mu.Unlock()
	e.emitChange()

	return e.beginCallWithSession(ctx, session, playbackID, captureID, nil)
}

func (e *desktopCommsEngine) AnswerIncoming(ctx context.Context, incoming incomingCallItem) error {
	if incoming.Mode == "cellular" && !incoming.Actionable {
		return errors.New(firstNonEmpty(incoming.Blocked, "incoming cellular call is not actionable"))
	}
	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return errors.New("请先登录 Core 操作员会话")
	}
	if e.activeCall != nil {
		e.mu.Unlock()
		return errors.New("已有通话在进行中")
	}
	playbackID, captureID := e.selectedPlayback, e.selectedCapture
	session := &activeCallSession{
		Mode:           incoming.Mode,
		LineID:         incoming.LineID,
		ExpectedCardID: incoming.ExpectedCardID,
		CallID:         incoming.CallID,
		Direction:      "in",
		Peer:           incoming.Caller,
		StartOpID:      newDesktopOpID("desktop-call-answer"),
		Phase:          "preparing",
		Message:        "正在建立来电双向语音",
	}
	e.activeCall = session
	e.mu.Unlock()
	e.emitChange()

	return e.beginCallWithSession(ctx, session, playbackID, captureID, &incoming)
}

func (e *desktopCommsEngine) beginCallWithSession(ctx context.Context, session *activeCallSession, playbackID, captureID string, incoming *incomingCallItem) error {
	dev, err := e.getAudioFactory().OpenDuplex(playbackID, captureID)
	if err != nil {
		e.retireActiveCall(ctx, session)
		return fmt.Errorf("打开本机音频失败：%w", err)
	}

	var leasePath string
	var leaseReq any
	if session.Mode == "cellular" {
		leasePath = "/v1/cellular/media/leases"
		req := map[string]any{
			"line_id":          session.LineID,
			"call_id":          session.CallID,
			"expected_card_id": session.ExpectedCardID,
		}
		if incoming != nil {
			req["operation_id"] = session.StartOpID
			req["incoming_event_id"] = incoming.CallID
			req["sim_session_generation"] = incoming.SIMSessionGeneration
			req["native_call_index"] = incoming.NativeCallIndex
			req["call_occurrence"] = incoming.CallOccurrence
		}
		leaseReq = req
	} else {
		leasePath = "/v1/media/leases"
		leaseReq = map[string]any{
			"line_id": session.LineID,
			"call_id": session.CallID,
		}
	}

	var lease mediaLeaseResponse
	if err := e.doCoreJSON(ctx, http.MethodPost, leasePath, leaseReq, &lease, nil); err != nil {
		_ = dev.Close()
		e.retireActiveCall(ctx, session)
		return fmt.Errorf("申请媒体租约失败：%w", err)
	}

	e.mu.Lock()
	baseURL := e.baseURL
	tlsMode := e.tlsMode
	tlsPin := e.tlsPin
	httpClient := e.httpClient
	cookie := e.sessionToken
	if e.activeCall != session {
		e.mu.Unlock()
		_ = dev.Close()
		_ = e.releaseLease(context.Background(), session.Mode, lease.SessionID)
		return errors.New("call cancelled")
	}
	session.SessionID = lease.SessionID
	session.WSPath = lease.WSPath
	e.mu.Unlock()

	mediaClient, err := desktopmedia.NewClient(desktopmedia.Config{
		BaseURL:       baseURL,
		WSPath:        lease.WSPath,
		SessionID:     lease.SessionID,
		Ticket:        session.CallID,
		SessionCookie: cookie,
		TLSMode:       tlsMode,
		TLSPin:        tlsPin,
		HTTPClient:    httpClient,
		Device:        dev,
		OnEvent: func(ev desktopmedia.Event) {
			e.handleMediaEvent(session, ev)
		},
	})
	if err != nil {
		_ = dev.Close()
		e.retireActiveCall(ctx, session)
		return err
	}

	e.mu.Lock()
	if e.activeCall != session {
		e.mu.Unlock()
		_ = mediaClient.Close()
		_ = e.releaseLease(context.Background(), session.Mode, lease.SessionID)
		return errors.New("call cancelled")
	}
	session.Media = mediaClient
	e.mu.Unlock()

	if err := mediaClient.Start(ctx); err != nil {
		e.retireActiveCall(ctx, session)
		return fmt.Errorf("双向语音探针未就绪：%w", err)
	}

	e.mu.Lock()
	if e.activeCall != session {
		e.mu.Unlock()
		e.retireActiveCall(ctx, session)
		return errors.New("call cancelled")
	}
	session.Phase = "signalling"
	session.Message = "语音就绪，正在发起呼叫信令"
	e.mu.Unlock()
	e.emitChange()

	var callPath string
	var callBody any
	if session.Mode == "cellular" {
		if incoming != nil {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/answer"
			callBody = map[string]any{
				"operation_id":           session.StartOpID,
				"session_id":             session.SessionID,
				"incoming_event_id":      incoming.CallID,
				"expected_card_id":       session.ExpectedCardID,
				"sim_session_generation": incoming.SIMSessionGeneration,
				"native_call_index":      incoming.NativeCallIndex,
				"call_occurrence":        incoming.CallOccurrence,
			}
		} else {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/start"
			callBody = map[string]any{
				"operation_id":     session.StartOpID,
				"session_id":       session.SessionID,
				"expected_card_id": session.ExpectedCardID,
				"callee":           session.Peer,
			}
		}
	} else {
		if incoming != nil {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/incoming/answer"
			callBody = map[string]any{
				"operation_id":     session.StartOpID,
				"call_id":          session.CallID,
				"media_session_id": session.SessionID,
				"media_buffer_ms":  200,
			}
		} else {
			callPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/start"
			callBody = map[string]any{
				"operation_id":     session.StartOpID,
				"call_id":          session.CallID,
				"media_session_id": session.SessionID,
				"callee":           session.Peer,
				"media_buffer_ms":  200,
				"expected_card_id": session.ExpectedCardID,
			}
		}
	}

	var result map[string]any
	if err := e.doCoreJSON(ctx, http.MethodPost, callPath, callBody, &result, nil); err != nil {
		if isAmbiguousCallStartError(err) {
			e.mu.Lock()
			if e.activeCall == session {
				session.Phase = "start_unknown"
				session.Message = "Call status uncertain — verifying"
			}
			e.mu.Unlock()
			e.emitChange()
			e.reconcileAmbiguousCall(ctx, session)
			return err
		}
		e.retireActiveCall(ctx, session)
		return err
	}

	mediaClient.MarkActive()
	e.mu.Lock()
	if e.activeCall == session {
		session.Phase = "active"
		session.AdmissionOK = true
		session.StartedAt = time.Now()
		session.Message = "通话中"
	}
	e.mu.Unlock()
	e.emitChange()
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) reconcileAmbiguousCall(ctx context.Context, session *activeCallSession) {
	baseCtx := e.ctx
	if baseCtx == nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	recCtx, cancel := context.WithTimeout(baseCtx, 10*time.Second)
	defer cancel()

	statusPath := "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/status"
	if session.Mode == "cellular" {
		statusPath = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/status"
	}
	var statusPayload map[string]any
	if err := e.doCoreJSON(recCtx, http.MethodGet, statusPath, nil, &statusPayload, nil); err == nil {
		if session.Mode == "vowifi" {
			if active, ok := statusPayload["active_call"].(map[string]any); ok {
				if cid, _ := active["call_id"].(string); cid == session.CallID {
					if session.Media != nil {
						session.Media.MarkActive()
					}
					e.mu.Lock()
					if e.activeCall == session {
						session.Phase = "active"
						session.AdmissionOK = true
						session.StartedAt = time.Now()
						session.Message = "已对账确认通话进行中"
					}
					e.mu.Unlock()
					e.emitChange()
					return
				}
			}
		} else {
			if sessions, ok := statusPayload["sessions"].([]any); ok {
				for _, raw := range sessions {
					if m, ok := raw.(map[string]any); ok && m["session_id"] == session.SessionID && m["phase"] == "active" {
						if session.Media != nil {
							session.Media.MarkActive()
						}
						e.mu.Lock()
						if e.activeCall == session {
							session.Phase = "active"
							session.AdmissionOK = true
							session.StartedAt = time.Now()
							session.Message = "已对账确认蜂窝通话进行中"
						}
						e.mu.Unlock()
						e.emitChange()
						return
					}
				}
			}
		}
	}

	var callsOut struct {
		Calls []callhistory.Record `json:"calls"`
	}
	if err := e.doCoreJSON(recCtx, http.MethodGet, "/v1/calls?limit=50", nil, &callsOut, nil); err == nil {
		for _, rec := range callsOut.Calls {
			if rec.CallID == session.CallID && rec.EndedAt != nil {
				e.retireActiveCall(recCtx, session)
				return
			}
		}
	}
}

func (e *desktopCommsEngine) RejectIncoming(ctx context.Context, incoming incomingCallItem) error {
	e.mu.Lock()
	auth := e.authenticated
	e.mu.Unlock()
	if !auth {
		return errors.New("请先登录 Core 操作员会话")
	}

	var path string
	var body any
	if incoming.Mode == "cellular" {
		path = "/v1/lines/" + url.PathEscape(incoming.LineID) + "/cellular/calls/reject"
		body = map[string]any{
			"operation_id":           newDesktopOpID("desktop-reject"),
			"incoming_event_id":      incoming.CallID,
			"expected_card_id":       incoming.ExpectedCardID,
			"sim_session_generation": incoming.SIMSessionGeneration,
			"native_call_index":      incoming.NativeCallIndex,
			"call_occurrence":        incoming.CallOccurrence,
		}
	} else {
		path = "/v1/lines/" + url.PathEscape(incoming.LineID) + "/vowifi/calls/incoming/reject"
		body = map[string]any{
			"operation_id": newDesktopOpID("desktop-reject"),
			"call_id":      incoming.CallID,
			"reason_code":  "user_rejected",
		}
	}
	var out map[string]any
	if err := e.doCoreJSON(ctx, http.MethodPost, path, body, &out, nil); err != nil {
		return err
	}
	e.triggerDeltaRefresh()
	return nil
}

func (e *desktopCommsEngine) SendDTMF(ctx context.Context, signal string) error {
	signal = strings.ToUpper(strings.TrimSpace(signal))
	if signal == "" {
		return nil
	}
	e.mu.Lock()
	session := e.activeCall
	e.mu.Unlock()
	if session == nil || session.Phase != "active" {
		return errors.New("当前无进行中通话")
	}
	var path string
	var body any
	if session.Mode == "cellular" {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/dtmf"
		body = map[string]any{
			"operation_id": newDesktopOpID("desktop-dtmf"),
			"session_id":   session.SessionID,
			"signal":       signal,
		}
	} else {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/dtmf"
		body = map[string]any{
			"operation_id": newDesktopOpID("desktop-dtmf"),
			"call_id":      session.CallID,
			"signal":       signal,
			"duration_ms":  160,
		}
	}
	return e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil)
}

func (e *desktopCommsEngine) SetMuted(muted bool) {
	e.setMutedSilent(muted)
	e.emitChange()
}

func (e *desktopCommsEngine) setMutedSilent(muted bool) {
	e.mu.Lock()
	session := e.activeCall
	if session != nil {
		session.Muted = muted
		if session.Media != nil {
			session.Media.SetMuted(muted)
		}
	}
	e.mu.Unlock()
}

func (e *desktopCommsEngine) Hangup(ctx context.Context) error {
	e.mu.Lock()
	session := e.activeCall
	if session == nil {
		e.mu.Unlock()
		return nil
	}
	if session.EndOpID == "" {
		session.EndOpID = newDesktopOpID("desktop-call-end")
	}
	endOpID := session.EndOpID
	session.Phase = "ending"
	session.Message = "正在挂断并释放媒体租约"
	e.mu.Unlock()
	e.emitChange()

	if session.Media != nil {
		_ = session.Media.Close()
	}

	var path string
	var body any
	if session.Mode == "cellular" {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/cellular/calls/hangup"
		body = map[string]any{
			"operation_id": endOpID,
			"session_id":   session.SessionID,
		}
	} else {
		path = "/v1/lines/" + url.PathEscape(session.LineID) + "/vowifi/calls/end"
		body = map[string]any{
			"operation_id": endOpID,
			"call_id":      session.CallID,
			"reason_code":  "user_hangup",
		}
	}

	var hangupErr error
	if session.SessionID != "" || session.Mode == "vowifi" {
		hangupErr = e.doCoreJSON(ctx, http.MethodPost, path, body, nil, nil)
		if hangupErr != nil {
			var apiErr *coreAPIError
			if errors.As(hangupErr, &apiErr) && (apiErr.Code == "call_not_found" || apiErr.Code == "cellular_call_not_found") {
				hangupErr = nil
			}
		}
	}
	e.retireActiveCall(ctx, session)
	e.triggerDeltaRefresh()
	return hangupErr
}

func (e *desktopCommsEngine) retireActiveCall(ctx context.Context, session *activeCallSession) {
	if session.Media != nil {
		_ = session.Media.Close()
	}
	if session.SessionID != "" {
		_ = e.releaseLease(ctx, session.Mode, session.SessionID)
	}
	e.mu.Lock()
	if e.activeCall == session {
		e.activeCall = nil
	}
	e.mu.Unlock()
	e.emitChange()
}

func (e *desktopCommsEngine) releaseLease(ctx context.Context, mode, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	path := "/v1/media/leases"
	if mode == "cellular" {
		path = "/v1/cellular/media/leases"
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	relCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
	defer cancel()
	return e.doCoreJSON(relCtx, http.MethodDelete, path, map[string]string{"session_id": sessionID}, nil, nil)
}

func (e *desktopCommsEngine) handleMediaEvent(session *activeCallSession, ev desktopmedia.Event) {
	e.mu.Lock()
	if e.activeCall == session {
		session.LastMediaEvents = append(session.LastMediaEvents, string(ev.Kind))
		if len(session.LastMediaEvents) > 16 {
			session.LastMediaEvents = session.LastMediaEvents[len(session.LastMediaEvents)-16:]
		}
		if ev.Kind == desktopmedia.EventReconnecting {
			session.Message = "媒体重连中"
		} else if ev.Kind == desktopmedia.EventReconnected {
			session.Message = "媒体已恢复"
		}
	}
	if ev.Kind == desktopmedia.EventEnded {
		if e.closed {
			e.mu.Unlock()
			return
		}
		bgCtx := e.bgCtx
		if bgCtx == nil {
			bgCtx = context.Background()
		}
		e.bgWG.Add(1)
		e.mu.Unlock()
		go func() {
			defer e.bgWG.Done()
			e.retireActiveCall(bgCtx, session)
		}()
		return
	}
	e.mu.Unlock()
	e.emitChange()
}

// --- Idempotent SMS Send Journal ---

func (e *desktopCommsEngine) SendSMS(ctx context.Context, lineID, transportPref, rawRecipient, body string) error {
	recipient, err := normalizeDialTarget(rawRecipient)
	if err != nil {
		return err
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return errors.New("短信内容不能为空")
	}

	e.mu.Lock()
	if !e.authenticated {
		e.mu.Unlock()
		return errors.New("请先登录 Core 操作员会话")
	}
	line, ok := e.findCatalogLineLocked(lineID)
	if !ok {
		e.mu.Unlock()
		return errors.New("未找到所选线路")
	}
	transport := e.resolveSMSTransportLocked(line.ID, transportPref)
	if transport == "" {
		e.mu.Unlock()
		return errors.New("当前线路没有就绪的短信传输通道")
	}
	journalKey := line.ID + "\x00" + transport + "\x00" + recipient + "\x00" + body
	entry := e.smsJournal[journalKey]
	if entry == nil || entry.State == "submitted" {
		entry = &smsJournalEntry{
			Key:         journalKey,
			LineID:      line.ID,
			Transport:   transport,
			CardID:      line.CardID,
			Recipient:   recipient,
			Body:        body,
			OperationID: newDesktopOpID("desktop-sms"),
			MessageID:   newDesktopOpID("desktop-msg"),
			State:       "pending",
		}
		e.smsJournal[journalKey] = entry
		e.removeSMSJournalKeyOrderLocked(journalKey)
		e.smsJournalOrder = append(e.smsJournalOrder, journalKey)
	}
	opID := entry.OperationID
	msgID := entry.MessageID
	cardID := entry.CardID
	e.mu.Unlock()

	var path string
	if transport == "cellular" {
		path = "/v1/lines/" + url.PathEscape(line.ID) + "/cellular/messages"
	} else {
		path = "/v1/lines/" + url.PathEscape(line.ID) + "/vowifi/messages/send"
	}
	reqBody := map[string]any{
		"operation_id":     opID,
		"message_id":       msgID,
		"expected_card_id": cardID,
		"recipient":        recipient,
		"body":             body,
	}
	var res map[string]any
	sendErr := e.doCoreJSON(ctx, http.MethodPost, path, reqBody, &res, nil)

	e.mu.Lock()
	if sendErr == nil {
		entry.State = "submitted"
		entry.Error = ""
		e.pruneSMSJournalLocked()
	} else if isAmbiguousCallStartError(sendErr) {
		entry.State = "uncertain"
		entry.Error = sendErr.Error()
	} else {
		// Definite 4xx rejection: allow a fresh operation_id on next user edit/attempt.
		delete(e.smsJournal, journalKey)
		e.removeSMSJournalKeyOrderLocked(journalKey)
	}
	e.mu.Unlock()

	if sendErr == nil {
		e.triggerDeltaRefresh()
	}
	return sendErr
}

func (e *desktopCommsEngine) resolveSMSTransportLocked(lineID, pref string) string {
	pref = strings.ToLower(strings.TrimSpace(pref))
	if pref == "vowifi" || pref == "cellular" {
		return pref
	}
	for _, lp := range e.lineProjections {
		if lp.LineID != lineID {
			continue
		}
		if lp.Operations["vowifi_sms"].Ready {
			return "vowifi"
		}
		if lp.Operations["cellular_sms"].Ready {
			return "cellular"
		}
	}
	return "vowifi"
}

func (e *desktopCommsEngine) RefreshDeviceSMS(ctx context.Context, deviceID string) error {
	return e.doCoreJSON(ctx, http.MethodPost, "/v1/devices/"+url.PathEscape(deviceID)+"/sms/refresh", map[string]any{}, nil, nil)
}

// --- Core HTTP Helper ---

func (e *desktopCommsEngine) doCoreJSON(ctx context.Context, method, path string, reqBody any, respOut any, extraHeaders map[string]string) error {
	e.mu.Lock()
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	tok := e.sessionToken
	csrf := e.csrfToken
	auth := e.authenticated
	e.mu.Unlock()

	if !auth || baseURL == "" || client == nil || tok == "" {
		return errors.New("Core operator session is not active")
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Origin", origin)
	req.Header.Set("Cookie", "mdd_session="+tok)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead && csrf != "" {
		req.Header.Set("X-MDD-CSRF-Token", csrf)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		e.handleAuthExpired()
		return &coreAPIError{Status: resp.StatusCode, Code: "session_expired", Detail: "Session expired — sign in again"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseCoreError(resp.StatusCode, raw)
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return err
		}
	}
	return nil
}

func parseCoreError(status int, raw []byte) error {
	var parsed struct {
		Code   string `json:"code"`
		Detail any    `json:"detail"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(raw, &parsed)
	detail := parsed.Error
	switch d := parsed.Detail.(type) {
	case string:
		detail = d
	case map[string]any:
		if msg, ok := d["message"].(string); ok {
			detail = msg
		} else if code, ok := d["code"].(string); ok && parsed.Code == "" {
			parsed.Code = code
		}
	}
	return &coreAPIError{
		Status: status,
		Code:   parsed.Code,
		Detail: detail,
	}
}

// --- Snapshot Projection for UI ---

func (e *desktopCommsEngine) Snapshot() desktopCommsState {
	e.mu.Lock()
	defer e.mu.Unlock()

	projByLine := make(map[string]browserLineProjection, len(e.lineProjections))
	for _, lp := range e.lineProjections {
		projByLine[lp.LineID] = lp
	}

	var lines []desktopLineOption
	for _, line := range e.catalog.Lines {
		if line.Deleted {
			continue
		}
		lp := projByLine[line.ID]
		lines = append(lines, desktopLineOption{
			LineID:       line.ID,
			Name:         firstNonEmpty(line.Name, line.ID),
			CardID:       line.CardID,
			Enabled:      line.Enabled,
			VoWiFiReady:  lp.Operations["vowifi_call"].Ready,
			VoWiFiSMS:    lp.Operations["vowifi_sms"].Ready,
			CellularCall: lp.Operations["cellular_call"].Ready,
			CellularSMS:  lp.Operations["cellular_sms"].Ready,
		})
	}
	sort.Slice(lines, func(i, j int) bool { return lines[i].Name < lines[j].Name })

	var callCopy *activeCallSession
	mediaEventCount := 0
	if e.activeCall != nil {
		cp := *e.activeCall
		cp.LastMediaEvents = append([]string(nil), e.activeCall.LastMediaEvents...)
		callCopy = &cp
		mediaEventCount = len(cp.LastMediaEvents)
	}

	return desktopCommsState{
		Authenticated:   e.authenticated,
		Username:        e.username,
		BaseURL:         e.baseURL,
		SessionExpired:  e.sessionExpired,
		StatusBanner:    e.statusBanner,
		WSState:         e.wsState,
		UnreadSMSCount:  e.unreadSMSCount,
		Lines:           lines,
		IncomingCalls:   e.collectIncomingCallsLocked(),
		ActiveCall:      callCopy,
		Devices:         append([]coreDeviceProjection(nil), e.devices...),
		Messages:        append([]providermessages.Record(nil), e.messages...),
		Conversations:   buildConversations(e.messages),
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

func buildConversations(messages []providermessages.Record) []smsConversation {
	grouped := make(map[string]*smsConversation)
	for _, m := range messages {
		if m.Kind == providermessages.KindDelivery {
			continue
		}
		peer := m.Sender
		if m.Kind == providermessages.KindSubmitted {
			peer = m.Recipient
		}
		peer = firstNonEmpty(peer, "unknown")
		key := m.LineID + "|" + m.Transport + "|" + peer
		conv := grouped[key]
		if conv == nil {
			conv = &smsConversation{
				Key:       key,
				LineID:    m.LineID,
				Transport: m.Transport,
				Peer:      peer,
			}
			grouped[key] = conv
		}
		conv.Messages = append(conv.Messages, m)
		ts := m.ObservedAt
		if ts.IsZero() {
			ts = m.ReceivedAt
		}
		if ts.After(conv.LastAt) {
			conv.LastAt = ts
			conv.Preview = m.Body
		}
	}
	out := make([]smsConversation, 0, len(grouped))
	for _, c := range grouped {
		sort.Slice(c.Messages, func(i, j int) bool {
			ti, tj := c.Messages[i].ObservedAt, c.Messages[j].ObservedAt
			if ti.IsZero() {
				ti = c.Messages[i].ReceivedAt
			}
			if tj.IsZero() {
				tj = c.Messages[j].ReceivedAt
			}
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return c.Messages[i].EventID < c.Messages[j].EventID
		})
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastAt.Equal(out[j].LastAt) {
			return out[i].LastAt.After(out[j].LastAt)
		}
		return out[i].Key < out[j].Key
	})
	return out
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

// --- sameRows Equality Checks (zero idle scroll thrashing / zero idle disk writes) ---

func sameLineProjections(a, b []browserLineProjection) bool {
	if len(a) != len(b) {
		return false
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Equal(aj, bj)
}

func sameCatalog(a, b linecatalog.Snapshot) bool {
	if a.Revision != b.Revision || len(a.Lines) != len(b.Lines) {
		return false
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Equal(aj, bj)
}

func sameDevices(a, b []coreDeviceProjection) bool {
	if len(a) != len(b) {
		return false
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Equal(aj, bj)
}

func sameCellularIncoming(a, b []cellularmedia.IncomingCallView) bool {
	if len(a) != len(b) {
		return false
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	return bytes.Equal(aj, bj)
}

func sameMessages(a, b []providermessages.Record) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].EventID != b[i].EventID || a[i].State != b[i].State || a[i].Body != b[i].Body {
			return false
		}
	}
	return true
}

func sameCalls(a, b []callhistory.Record) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Status != b[i].Status || a[i].CallID != b[i].CallID {
			return false
		}
	}
	return true
}

func sameVoWiFiStatus(a, b vowifiipc.Snapshot) bool {
	if a.LineID != b.LineID || a.Sequence != b.Sequence || a.IMS.Condition != b.IMS.Condition {
		return false
	}
	if (a.PendingIncomingCall == nil) != (b.PendingIncomingCall == nil) {
		return false
	}
	if a.PendingIncomingCall != nil && a.PendingIncomingCall.CallID != b.PendingIncomingCall.CallID {
		return false
	}
	if (a.ActiveCall == nil) != (b.ActiveCall == nil) {
		return false
	}
	if a.ActiveCall != nil && (a.ActiveCall.CallID != b.ActiveCall.CallID || a.ActiveCall.Condition != b.ActiveCall.Condition) {
		return false
	}
	return true
}
