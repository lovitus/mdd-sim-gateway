//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

// --- Core Snapshot & Device Projection DTOs ---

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

const coreHTTPFallbackTimeout = 45 * time.Second

type coreAPIError struct {
	Status              int
	Code                string
	Detail              string
	PreDispatchRejected bool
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

func withCoreFallbackTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, coreHTTPFallbackTimeout)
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
	ctx, cancel := withCoreFallbackTimeout(ctx)
	defer cancel()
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
	ctx, cancel := withCoreFallbackTimeout(ctx)
	defer cancel()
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
	e.authSessionGen++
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
	scope := e.coreScopeLocked()
	onAuth := e.onCoreAuthChange
	e.mu.Unlock()

	if onAuth != nil {
		onAuth(scope)
	}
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
		if ctx == nil {
			ctx = context.Background()
		}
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
	var call *activeCallSession
	if e.activeCall != nil && e.activeCall.Source != "local" {
		call = e.activeCall
		e.activeCall = nil
	}
	e.authenticated = false
	e.authSessionGen++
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
	onAuth := e.onCoreAuthChange
	e.mu.Unlock()

	if call != nil && call.Media != nil {
		_ = call.Media.Close()
	}
	if onAuth != nil {
		onAuth(coreNotifyScope{})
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

// --- Core HTTP Helpers ---

func (e *desktopCommsEngine) doCoreJSON(ctx context.Context, method, path string, reqBody any, respOut any, extraHeaders map[string]string) error {
	_, err := e.doCoreJSONWithHeaders(ctx, method, path, reqBody, respOut, extraHeaders)
	return err
}

func (e *desktopCommsEngine) doCoreJSONWithHeaders(ctx context.Context, method, path string, reqBody any, respOut any, extraHeaders map[string]string) (http.Header, error) {
	ctx, cancel := withCoreFallbackTimeout(ctx)
	defer cancel()

	e.mu.Lock()
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	tok := e.sessionToken
	csrf := e.csrfToken
	auth := e.authenticated
	e.mu.Unlock()

	if !auth || baseURL == "" || client == nil || tok == "" {
		return nil, errors.New("Core operator session is not active")
	}

	var bodyReader io.Reader
	if reqBody != nil {
		encoded, err := json.Marshal(reqBody)
		if err != nil {
			return nil, err
		}
		bodyReader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+path, bodyReader)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		e.handleAuthExpired()
		return nil, &coreAPIError{Status: resp.StatusCode, Code: "session_expired", Detail: "Session expired — sign in again"}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseCoreError(resp.StatusCode, raw)
	}
	if respOut != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return nil, err
		}
	}
	return resp.Header, nil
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
