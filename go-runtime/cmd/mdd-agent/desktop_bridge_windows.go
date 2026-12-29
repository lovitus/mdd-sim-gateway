//go:build gui && windows

package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/webui"
	"golang.org/x/sys/windows"
)

const (
	desktopHostCookieName = "mdd_desktop_host"
	desktopCSRFHeader     = "X-MDD-Desktop-CSRF"
	desktopTicketTTL      = 15 * time.Second
	desktopMaxBodyBytes   = 2 << 20
)

var bridgeGenSeq atomic.Uint64

// desktopBridgeServer is an ephemeral 127.0.0.1:0 HTTP + SSE + embedded WebUI
// bridge created strictly on-demand inside OpenUI and shut down completely
// inside ReleaseUI so zero listening ports or SSE streams exist while released.
type desktopBridgeServer struct {
	core       *desktopAppCore
	generation uint64
	addr       string
	origin     string
	listener   net.Listener
	server     *http.Server
	uiHandler  http.Handler

	ctx    context.Context
	cancel context.CancelFunc

	authMu         sync.Mutex
	bootTicket     string
	ticketExpiry   time.Time
	ticketConsumed bool
	sessionToken   string
	csrfToken      string
	initialRoute   string

	closeOnce sync.Once
	wg        sync.WaitGroup
}

func randomBridgeHex(nBytes int) (string, error) {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func startDesktopBridgeServer(core *desktopAppCore, initialRoute string) (*desktopBridgeServer, error) {
	if core == nil {
		return nil, errors.New("desktop core is required")
	}
	uiHandler, err := webui.New()
	if err != nil {
		return nil, fmt.Errorf("init embedded webui handler: %w", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback desktop bridge: %w", err)
	}
	ticket, err := randomBridgeHex(32)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	sessTok, err := randomBridgeHex(32)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	csrfTok, err := randomBridgeHex(32)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	ctx, cancel := context.WithCancel(core.baseCtx())
	addr := ln.Addr().String()
	b := &desktopBridgeServer{
		core:         core,
		generation:   bridgeGenSeq.Add(1),
		addr:         addr,
		origin:       "http://" + addr,
		listener:     ln,
		uiHandler:    uiHandler,
		ctx:          ctx,
		cancel:       cancel,
		bootTicket:   ticket,
		ticketExpiry: time.Now().Add(desktopTicketTTL),
		sessionToken: sessTok,
		csrfToken:    csrfTok,
		initialRoute: sanitizeDesktopRoute(initialRoute),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/desktop/launch", b.handleLaunch)
	mux.HandleFunc("/api/desktop/", b.handleAPI)
	mux.HandleFunc("/", b.handleStatic)

	b.server = &http.Server{
		Handler:           b.hostGuard(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		_ = b.server.Serve(ln)
	}()
	return b, nil
}

func sanitizeDesktopRoute(route string) string {
	r := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(route, "#")))
	switch r {
	case "overview", "calls", "messages", "readers", "proxypool", "esim", "fleet", "system":
		return r
	default:
		return "overview"
	}
}

func (b *desktopBridgeServer) LaunchURL(route string) string {
	b.authMu.Lock()
	ticket := b.bootTicket
	b.authMu.Unlock()
	r := sanitizeDesktopRoute(route)
	return fmt.Sprintf("%s/desktop/launch?ticket=%s&route=%s", b.origin, url.QueryEscape(ticket), url.QueryEscape(r))
}

func (b *desktopBridgeServer) RouteURL(route string) string {
	return fmt.Sprintf("%s/desktop#%s", b.origin, sanitizeDesktopRoute(route))
}

func (b *desktopBridgeServer) Addr() string {
	if b == nil {
		return ""
	}
	return b.addr
}

func (b *desktopBridgeServer) Close() {
	if b == nil {
		return
	}
	b.closeOnce.Do(func() {
		b.authMu.Lock()
		b.ticketConsumed = true
		b.bootTicket = ""
		b.authMu.Unlock()
		b.cancel()
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = b.server.Shutdown(shutCtx)
		cancel()
		_ = b.listener.Close()
		b.wg.Wait()
	})
}

func constantTimeEquals(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (b *desktopBridgeServer) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(strings.TrimSpace(r.Host), b.addr) {
			writeBridgeError(w, http.StatusForbidden, "invalid_host", "forbidden loopback host")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (b *desktopBridgeServer) handleLaunch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeBridgeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	ticket := strings.TrimSpace(r.URL.Query().Get("ticket"))
	route := sanitizeDesktopRoute(r.URL.Query().Get("route"))

	b.authMu.Lock()
	valid := !b.ticketConsumed &&
		time.Now().Before(b.ticketExpiry) &&
		constantTimeEquals(ticket, b.bootTicket)
	if valid {
		b.ticketConsumed = true
		b.bootTicket = ""
		if route != "" {
			b.initialRoute = route
		}
	}
	sessTok := b.sessionToken
	b.authMu.Unlock()

	if !valid {
		writeBridgeError(w, http.StatusForbidden, "invalid_boot_ticket", "desktop boot ticket is invalid, expired, or already used")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     desktopHostCookieName,
		Value:    sessTok,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/desktop#"+route, http.StatusFound)
}

func (b *desktopBridgeServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	b.uiHandler.ServeHTTP(w, r)
}

func (b *desktopBridgeServer) authorizeAPI(r *http.Request) (int, string, string) {
	cookie, err := r.Cookie(desktopHostCookieName)
	if err != nil || cookie == nil || !constantTimeEquals(cookie.Value, b.sessionToken) {
		return http.StatusForbidden, "missing_desktop_session", "desktop host session cookie required"
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if !strings.EqualFold(origin, b.origin) {
			return http.StatusForbidden, "invalid_origin", "cross-origin request rejected"
		}
		csrf := strings.TrimSpace(r.Header.Get(desktopCSRFHeader))
		if !constantTimeEquals(csrf, b.csrfToken) {
			return http.StatusForbidden, "invalid_csrf", "desktop CSRF token mismatch"
		}
	}
	return 0, "", ""
}

func writeBridgeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeBridgeError(w http.ResponseWriter, status int, code, detail string) {
	writeBridgeJSON(w, status, map[string]any{
		"ok":     false,
		"code":   code,
		"detail": detail,
	})
}

func writeBridgeCoreError(w http.ResponseWriter, fallbackStatus int, fallbackCode string, err error) {
	var apiErr *coreAPIError
	if errors.As(err, &apiErr) && apiErr != nil {
		status := fallbackStatus
		if apiErr.Status >= 400 && apiErr.Status < 600 {
			status = apiErr.Status
		}
		writeBridgeJSON(w, status, apiErr.BridgeErrorPayload(fallbackCode))
		return
	}
	writeBridgeError(w, fallbackStatus, fallbackCode, err.Error())
}

func decodeBridgeJSON(r *http.Request, out any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, desktopMaxBodyBytes))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// decodeStrictBridgeObject rejects empty bodies, non-objects (e.g. JSON null
// or arrays), unknown or wrong-case field names, and trailing garbage so
// malformed single-item payloads can never fall through into destructive
// bulk-clear operations. Bulk clear requires an explicit "{}" JSON object.
func decodeStrictBridgeObject(r *http.Request, out any, allowedKeys ...string) (map[string]json.RawMessage, error) {
	if r.Body == nil {
		return nil, errors.New("JSON object body '{}' required")
	}
	defer r.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(r.Body, desktopMaxBodyBytes))
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") || !strings.HasSuffix(trimmed, "}") {
		return nil, errors.New("JSON object body '{}' required")
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &rawFields); err != nil {
		return nil, err
	}
	if rawFields == nil {
		return nil, errors.New("JSON object required")
	}
	allowed := make(map[string]struct{}, len(allowedKeys))
	for _, k := range allowedKeys {
		allowed[k] = struct{}{}
	}
	for k := range rawFields {
		if _, ok := allowed[k]; !ok {
			return nil, fmt.Errorf("unknown field %q", k)
		}
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing JSON content")
	}
	return rawFields, nil
}

func (b *desktopBridgeServer) handleAPI(w http.ResponseWriter, r *http.Request) {
	if status, code, msg := b.authorizeAPI(r); status != 0 {
		writeBridgeError(w, status, code, msg)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/desktop")
	ctx := r.Context()

	switch {
	case path == "/bootstrap" && r.Method == http.MethodGet:
		b.authMu.Lock()
		csrf := b.csrfToken
		initRoute := b.initialRoute
		b.authMu.Unlock()
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"generation":    b.generation,
			"csrf_token":    csrf,
			"initial_route": initRoute,
			"state":         b.core.BuildSnapshot(),
		})
		return

	case path == "/events" && r.Method == http.MethodGet:
		b.handleSSE(w, r)
		return

	case path == "/diagnostics/export" && r.Method == http.MethodGet:
		data, err := b.core.BuildRedactedDiagnosticsZip(ctx)
		if err != nil {
			writeBridgeError(w, http.StatusInternalServerError, "diagnostics_export_failed", err.Error())
			return
		}
		filename := fmt.Sprintf("mdd-diagnostics-redacted-%s.zip", time.Now().UTC().Format("20060102-150405"))
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	// Enforce strict HTTP methods on all state-changing/action routes so GET
	// can NEVER bypass Origin + X-MDD-Desktop-CSRF verification.
	allowsDelete := path == "/proxypool/profile" || path == "/proxypool/subscription" || path == "/proxypool/binding"
	if r.Method != http.MethodPost && !(allowsDelete && r.Method == http.MethodDelete) {
		writeBridgeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required for desktop action endpoint")
		return
	}

	// Enforce Service Bootstrap Gate server-side: while gate != ready, permit
	// ONLY gate recovery endpoints (/gate/refresh, /gate/elevate, /gate/standalone,
	// /gate/remote-only), shell lifecycle endpoints (/ui/*), and — strictly when
	// no MDDAgent service is installed (gateState == "standalone_setup") — the
	// remote Core login bootstrap endpoints (/core/probe, /core/trust-pin, /core/login).
	// Hardware operations, paid communications, eSIM mutations, proxy mutations, and
	// fleet operations remain fail-closed until the bootstrap gate is ready.
	gateState := b.core.GateState()
	gateAllowedBeforeReady := path == "/gate/refresh" ||
		path == "/gate/elevate" ||
		path == "/gate/standalone" ||
		path == "/gate/remote-only" ||
		strings.HasPrefix(path, "/ui/") ||
		(gateState == "standalone_setup" && (path == "/core/probe" || path == "/core/trust-pin" || path == "/core/login"))
	if !gateAllowedBeforeReady && !b.core.IsGateReady() {
		writeBridgeError(w, http.StatusConflict, "desktop_gate_not_ready", fmt.Sprintf("本机服务安全引导尚未就绪（当前状态：%s），已拒绝执行业务操作", gateState))
		return
	}

	// Enforce Core member boundary for remote admin/fleet/eSIM/history-delete
	// routes while preserving independent local-exclusive Windows VoWiFi,
	// reader, proxy-pool, and local eSIM workflows without forcing remote-only mode.
	if b.core != nil && b.core.comms != nil && isCoreMemberRole(b.core.comms.CoreRole()) && isMemberBlockedDesktopBridgePath(path) {
		writeBridgeJSON(w, http.StatusForbidden, map[string]any{
			"ok":             false,
			"code":           "owner_required",
			"layer":          "authorization",
			"dispatch_state": "not_dispatched",
			"dispatched":     false,
			"retryable":      false,
			"detail":         "该远程管理操作仅限线路所有者执行；本机独占 VoWiFi 与硬件控制不受影响",
		})
		return
	}

	switch path {
	// --- Service Gate & Delegation ---
	case "/gate/refresh":
		b.core.RefreshBootstrap(ctx)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/gate/elevate":
		if err := b.core.RelaunchElevated(); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "elevate_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/gate/standalone":
		if err := b.core.EnterStandaloneLocalOnly(ctx); err != nil {
			writeBridgeError(w, http.StatusConflict, "standalone_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/gate/remote-only":
		if err := b.core.EnterRemoteOnlyMode(ctx); err != nil {
			writeBridgeError(w, http.StatusConflict, "remote_only_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/gate/service-config":
		var req connectionChange
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		updated, err := b.core.UpdateServiceConnection(ctx, req)
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "service_config_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "service_state": updated, "state": b.core.BuildSnapshot()})

	case "/gate/service-access/grant":
		var req struct {
			Account             string `json:"account"`
			ConnectionAuthority bool   `json:"connection_authority"`
			HardwareControl     bool   `json:"hardware_control"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		msg, err := b.core.GrantServiceAccess(req.Account, req.ConnectionAuthority, req.HardwareControl)
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "service_access_grant_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "state": b.core.BuildSnapshot()})

	case "/gate/service-access/revoke":
		if err := b.core.RevokeServiceAccess(); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "service_access_revoke_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	// --- Core Auth (TLS Probe + TOFU + Username Auto-Discovery) ---
	case "/core/probe":
		var req struct {
			Input   string `json:"input"`
			URL     string `json:"url"`
			TLSMode string `json:"tls_mode"`
			TLSPin  string `json:"tls_pin"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		rawURL := strings.TrimSpace(req.URL)
		tlsMode := strings.TrimSpace(req.TLSMode)
		tlsPin := strings.TrimSpace(req.TLSPin)
		if strings.TrimSpace(req.Input) != "" {
			parsedURL, pMode, pPin, err := parseOperatorConnectionInput(req.Input)
			if err != nil {
				writeBridgeError(w, http.StatusBadRequest, "invalid_connection_input", err.Error())
				return
			}
			rawURL = parsedURL
			if pMode != "" {
				tlsMode = pMode
			}
			if pPin != "" {
				tlsPin = pPin
			}
		}
		probe, err := ProbeServerCertificate(ctx, rawURL)
		if err != nil {
			writeBridgeError(w, http.StatusBadGateway, "tls_probe_failed", err.Error())
			return
		}
		storedPin := b.core.comms.TrustedPinForOrigin(probe.Origin)
		pinMatch := storedPin != "" && strings.EqualFold(storedPin, probe.LeafSHA256)
		effectiveMode := tlsMode
		effectivePin := tlsPin
		if probe.Secure {
			if effectivePin == "" {
				if storedPin != "" && pinMatch {
					effectiveMode = "pin"
					effectivePin = storedPin
				} else if probe.SystemTrusted {
					effectiveMode = "system"
				}
			} else if effectiveMode == "" {
				effectiveMode = "pin"
			}
		}
		discoveredUser := ""
		accountConfigured := false
		if !probe.Secure || effectiveMode == "system" || (effectiveMode == "pin" && effectivePin != "") {
			if u, cfg, uErr := b.core.comms.ProbeAccountUsername(ctx, probe.BaseURL, effectiveMode, effectivePin); uErr == nil {
				discoveredUser = u
				accountConfigured = cfg
			}
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"ok":                  true,
			"base_url":            probe.BaseURL,
			"origin":              probe.Origin,
			"secure":              probe.Secure,
			"leaf_sha256":         probe.LeafSHA256,
			"formatted_pin":       formatGroupedFingerprint(probe.LeafSHA256),
			"subject":             probe.Subject,
			"issuer":              probe.Issuer,
			"not_before":          probe.NotBefore,
			"not_after":           probe.NotAfter,
			"system_trusted":      probe.SystemTrusted,
			"stored_pin":          storedPin,
			"pin_trusted":         pinMatch,
			"pin_changed":         storedPin != "" && !pinMatch,
			"effective_tls_mode":  effectiveMode,
			"effective_tls_pin":   effectivePin,
			"discovered_username": discoveredUser,
			"account_configured":  accountConfigured,
		})

	case "/core/trust-pin":
		var req struct {
			URL         string `json:"url"`
			Origin      string `json:"origin"`
			Pin         string `json:"pin"`
			SessionOnly bool   `json:"session_only"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		targetOrigin := strings.TrimSpace(req.Origin)
		if targetOrigin == "" && strings.TrimSpace(req.URL) != "" {
			if _, origin, _, err := pintls.ParseOriginURL(req.URL); err == nil {
				targetOrigin = origin
			}
		}
		var err error
		if req.SessionOnly {
			err = b.core.comms.SetSessionOnlyTrustedPinForOrigin(targetOrigin, req.Pin)
		} else {
			err = b.core.comms.SetTrustedPinForOrigin(targetOrigin, req.Pin)
		}
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "trust_pin_failed", err.Error())
			return
		}
		discoveredUser := ""
		if strings.TrimSpace(req.URL) != "" {
			if u, _, uErr := b.core.comms.ProbeAccountUsername(ctx, req.URL, "pin", req.Pin); uErr == nil {
				discoveredUser = u
			}
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "discovered_username": discoveredUser})

	case "/core/login":
		var req struct {
			URL      string `json:"url"`
			TLSMode  string `json:"tls_mode"`
			TLSPin   string `json:"tls_pin"`
			Username string `json:"username"`
			Password string `json:"password"`
			Remember bool   `json:"remember"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if strings.TrimSpace(req.URL) != "" {
			mode := strings.TrimSpace(req.TLSMode)
			pin := strings.TrimSpace(req.TLSPin)
			if pin == "" && mode != "system" {
				if _, origin, secure, err := pintls.ParseOriginURL(req.URL); err == nil && secure {
					if stored := b.core.comms.TrustedPinForOrigin(origin); stored != "" {
						mode = "pin"
						pin = stored
					}
				}
			}
			if err := b.core.comms.ConfigureOperatorEndpoint(req.URL, mode, pin, true); err != nil {
				writeBridgeError(w, http.StatusBadRequest, "endpoint_config_failed", err.Error())
				return
			}
		}
		if err := b.core.comms.Login(ctx, req.Username, req.Password, req.Remember); err != nil {
			writeBridgeCoreError(w, http.StatusUnauthorized, "login_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/core/logout":
		if err := b.core.comms.Logout(ctx); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "logout_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/core/stream-pause":
		var req struct {
			Paused bool `json:"paused"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		b.core.comms.SetStreamPaused(req.Paused)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/core/refresh":
		if err := b.core.comms.RefreshNow(ctx); err != nil {
			writeBridgeError(w, http.StatusBadGateway, "core_refresh_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	// --- Readers & Local Mode & Local VoWiFi ---
	case "/readers/rescan":
		readers, err := b.core.RescanReaders(ctx)
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "rescan_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "readers": readers, "state": b.core.BuildSnapshot()})

	case "/readers/mode":
		var req struct {
			ReaderName string `json:"reader_name"`
			Mode       string `json:"mode"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		resp, err := b.core.SetReaderMode(ctx, req.ReaderName, req.Mode)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "reader_mode_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/readers/sim-identity":
		var req struct {
			ReaderName string `json:"reader_name"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		id, err := b.core.ReadLocalSIMIdentity(ctx, req.ReaderName)
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "sim_identity_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "identity": id, "state": b.core.BuildSnapshot()})

	case "/readers/sim-pin":
		var req struct {
			ReaderName string `json:"reader_name"`
			PIN        string `json:"pin"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		resp, err := b.core.VerifyLocalSIMPIN(ctx, req.ReaderName, req.PIN)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "sim_pin_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/readers/vowifi/start":
		var req struct {
			ReaderName string `json:"reader_name"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.StartLocalVoWiFi(req.ReaderName); err != nil {
			writeBridgeError(w, http.StatusConflict, "vowifi_start_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/readers/vowifi/stop":
		var req struct {
			ReaderName string `json:"reader_name"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.StopLocalVoWiFi(req.ReaderName); err != nil {
			writeBridgeError(w, http.StatusConflict, "vowifi_stop_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/readers/vowifi/reconnect":
		var req struct {
			ReaderName string `json:"reader_name"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.ReconnectLocalVoWiFi(req.ReaderName); err != nil {
			writeBridgeError(w, http.StatusConflict, "vowifi_reconnect_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/readers/vowifi/retry-lease":
		var req struct {
			ReaderName string `json:"reader_name"`
			InstID     uint64 `json:"inst_id"`
			CallID     string `json:"call_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.localVoWiFi.RetryConfirmCallLease(ctx, req.ReaderName, req.InstID, req.CallID); err != nil {
			writeBridgeError(w, http.StatusConflict, "retry_lease_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/readers/vowifi/overrides":
		var req struct {
			CardICCID    string                           `json:"card_iccid"`
			Overrides    localVoWiFiCarrierOverridesPatch `json:"overrides"`
			AutoRegister *bool                            `json:"auto_register,omitempty"`
			DeleteCard   bool                             `json:"delete_card,omitempty"`
			ApplyReader  string                           `json:"apply_reader,omitempty"`
			ApplyRunning bool                             `json:"apply_running,omitempty"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if req.DeleteCard {
			err = b.core.vowifiOverrides.DeleteCardOverride(req.CardICCID)
		} else {
			err = b.core.vowifiOverrides.Patch(req.CardICCID, req.Overrides, req.AutoRegister)
		}
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "overrides_save_failed", err.Error())
			return
		}
		applyWarning := ""
		applied := false
		if req.AutoRegister != nil && *req.AutoRegister {
			b.core.MaybeAutoStartLocalReaders(true)
		}
		cardICCID := strings.TrimSpace(req.CardICCID)
		applyReader := strings.TrimSpace(req.ApplyReader)
		if cardICCID != "" && (req.ApplyRunning || applyReader != "") {
			applied, applyWarning = b.core.ApplyLocalVoWiFiConfig(cardICCID, applyReader, false)
		} else if cardICCID == "" && req.ApplyRunning {
			count, warns := b.core.ApplyDefaultVoWiFiOverridesToRunning()
			applied = count > 0
			applyWarning = strings.Join(warns, "; ")
		} else if applyReader != "" {
			applied, applyWarning = b.core.ApplyLocalVoWiFiConfig(cardICCID, applyReader, false)
		}
		b.core.scheduleRender()
		respObj := map[string]any{"ok": true, "applied": applied, "state": b.core.BuildSnapshot()}
		if applyWarning != "" {
			respObj["apply_warning"] = applyWarning
		}
		writeBridgeJSON(w, http.StatusOK, respObj)

	// --- Local Proxy Pool (Profiles, Batch Import, Subscriptions, Batch Probe, ICCID Bindings) ---
	case "/proxypool/profile":
		if r.Method == http.MethodDelete {
			var req struct {
				ID string `json:"id"`
			}
			if err := decodeBridgeJSON(r, &req); err != nil {
				writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
				return
			}
			if err := b.core.proxyPool.DeleteProfile(req.ID); err != nil {
				writeBridgeError(w, http.StatusConflict, "proxy_delete_failed", err.Error())
				return
			}
			b.core.scheduleRender()
			writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})
			return
		}
		var in desktopProxyProfileUpsertInput
		if err := decodeBridgeJSON(r, &in); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		saved, err := b.core.UpsertProxyProfileRedacted(in)
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "proxy_save_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": saved, "state": b.core.BuildSnapshot()})

	case "/proxypool/import-batch":
		var req struct {
			Raw        string `json:"raw"`
			AsChain    bool   `json:"as_chain"`
			CustomName string `json:"custom_name"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		added, updated, skipped, err := b.core.proxyPool.ImportBatch(req.Raw, req.AsChain, req.CustomName)
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "batch_import_failed", err.Error())
			return
		}
		b.core.scheduleRender()
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"added":   added,
			"updated": updated,
			"skipped": skipped,
			"state":   b.core.BuildSnapshot(),
		})

	case "/proxypool/subscription":
		if r.Method == http.MethodDelete {
			var req struct {
				ID string `json:"id"`
			}
			if err := decodeBridgeJSON(r, &req); err != nil {
				writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
				return
			}
			rem, kept, err := b.core.proxyPool.DeleteSubscription(req.ID)
			if err != nil {
				writeBridgeError(w, http.StatusBadRequest, "subscription_delete_failed", err.Error())
				return
			}
			b.core.scheduleRender()
			writeBridgeJSON(w, http.StatusOK, map[string]any{
				"ok":            true,
				"removed_nodes": rem,
				"kept_bound":    kept,
				"state":         b.core.BuildSnapshot(),
			})
			return
		}
		var req struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			URL            string `json:"url"`
			DialViaProxyID string `json:"dial_via_proxy_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		subURL := strings.TrimSpace(req.URL)
		if subURL == "" && strings.TrimSpace(req.ID) != "" {
			resolvedURL, resolveErr := b.core.ResolveStoredSubscriptionURL(req.ID)
			if resolveErr != nil {
				writeBridgeError(w, http.StatusBadRequest, "subscription_url_missing", resolveErr.Error())
				return
			}
			subURL = resolvedURL
		}
		sub, skipped, err := b.core.proxyPool.UpsertAndSyncSubscription(ctx, clientproxy.SubscriptionSource{
			ID:   req.ID,
			Name: req.Name,
			URL:  subURL,
		}, req.DialViaProxyID)
		if err != nil {
			writeBridgeError(w, http.StatusBadGateway, "subscription_sync_failed", err.Error())
			return
		}
		b.core.scheduleRender()
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"subscription": redactSubscriptionSource(sub),
			"skipped":      skipped,
			"state":        b.core.BuildSnapshot(),
		})

	case "/proxypool/probe":
		var req struct {
			ID        string               `json:"id"`
			Profile   *clientproxy.Profile `json:"profile,omitempty"`
			CheckExit bool                 `json:"check_exit"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var target clientproxy.Profile
		if req.Profile != nil {
			target = *req.Profile
		} else {
			snap, err := b.core.proxyPool.Snapshot()
			if err != nil {
				writeBridgeError(w, http.StatusInternalServerError, "proxy_store_error", err.Error())
				return
			}
			p, ok := snap.FindProfile(req.ID)
			if !ok || p == nil {
				writeBridgeError(w, http.StatusNotFound, "proxy_not_found", "未找到代理节点")
				return
			}
			target = *p
		}
		res := b.core.proxyPool.ProbeProfile(ctx, target, req.CheckExit)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})

	case "/proxypool/probe-all":
		var req struct {
			CheckExit bool `json:"check_exit"`
		}
		_ = decodeBridgeJSON(r, &req)
		results, err := b.core.proxyPool.ProbeAllProfiles(ctx, req.CheckExit)
		if err != nil {
			writeBridgeError(w, http.StatusInternalServerError, "probe_all_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "results": results})

	case "/proxypool/binding":
		if r.Method == http.MethodDelete {
			var req struct {
				CardID string `json:"card_id"`
			}
			if err := decodeBridgeJSON(r, &req); err != nil {
				writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
				return
			}
			if err := b.core.proxyPool.RemoveCardBinding(req.CardID); err != nil {
				writeBridgeError(w, http.StatusBadRequest, "binding_remove_failed", err.Error())
				return
			}
			b.core.scheduleRender()
			writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})
			return
		}
		var req struct {
			CardID         string `json:"card_id"`
			IMEI           string `json:"imei"`
			ProxyID        string `json:"proxy_id"`
			ApplyReader    string `json:"apply_reader,omitempty"`
			StartIfStopped bool   `json:"start_if_stopped,omitempty"`
			SkipApply      bool   `json:"skip_apply,omitempty"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.proxyPool.SaveBinding(req.CardID, req.IMEI, req.ProxyID); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "binding_save_failed", err.Error())
			return
		}
		applyWarning := ""
		applied := false
		if !req.SkipApply {
			applied, applyWarning = b.core.ApplyLocalVoWiFiConfig(req.CardID, req.ApplyReader, req.StartIfStopped)
		}
		b.core.scheduleRender()
		respObj := map[string]any{"ok": true, "applied": applied, "state": b.core.BuildSnapshot()}
		if applyWarning != "" {
			respObj["apply_warning"] = applyWarning
		}
		writeBridgeJSON(w, http.StatusOK, respObj)

	case "/proxypool/generate-imei":
		imei, err := clientproxy.GenerateValidIMEI()
		if err != nil {
			writeBridgeError(w, http.StatusInternalServerError, "imei_gen_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "imei": imei, "preset_default": clientproxy.PresetDefaultIMEI})

	// --- Calls & WASAPI Audio ---
	case "/calls/start":
		var req struct {
			Source                    string `json:"source"`
			LineID                    string `json:"line_id"`
			Mode                      string `json:"mode"`
			Callee                    string `json:"callee"`
			ExpectedCardID            string `json:"expected_card_id"`
			ExpectedSessGen           string `json:"expected_session_generation"`
			ExpectedExecutionRevision uint64 `json:"expected_execution_revision"`
			ProviderKind              string `json:"provider_kind"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if req.Source == "local" || isLocalVoWiFiLineID(req.LineID) {
			err = b.core.localVoWiFi.DialWithExpected(ctx, req.LineID, req.ExpectedCardID, req.ExpectedSessGen, req.Callee)
		} else {
			err = b.core.comms.StartCallWithOptions(ctx, req.LineID, firstNonEmpty(req.Mode, "vowifi"), req.Callee, req.ExpectedCardID, req.ExpectedExecutionRevision, req.ProviderKind)
		}
		if err != nil {
			writeBridgeCoreError(w, http.StatusConflict, "call_start_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/calls/answer":
		var inc incomingCallItem
		if err := decodeBridgeJSON(r, &inc); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if inc.Source == "local" || isLocalVoWiFiLineID(inc.LineID) {
			err = b.core.localVoWiFi.Answer(ctx, inc)
		} else {
			err = b.core.comms.AnswerIncoming(ctx, inc)
		}
		if err != nil {
			writeBridgeCoreError(w, http.StatusConflict, "call_answer_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/calls/reject":
		var inc incomingCallItem
		if err := decodeBridgeJSON(r, &inc); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if inc.Source == "local" || isLocalVoWiFiLineID(inc.LineID) {
			err = b.core.localVoWiFi.Reject(ctx, inc)
		} else {
			err = b.core.comms.RejectIncoming(ctx, inc)
		}
		if err != nil {
			writeBridgeCoreError(w, http.StatusConflict, "call_reject_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/calls/hangup":
		var req struct {
			Source string `json:"source"`
			LineID string `json:"line_id"`
			CallID string `json:"call_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if req.Source == "local" || isLocalVoWiFiLineID(req.LineID) {
			err = b.core.localVoWiFi.Hangup(ctx, req.LineID, req.CallID)
		} else {
			err = b.core.comms.HangupCall(ctx, req.LineID, req.CallID)
		}
		if err != nil {
			writeBridgeCoreError(w, http.StatusConflict, "call_hangup_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/calls/mute":
		var req struct {
			Source string `json:"source"`
			LineID string `json:"line_id"`
			CallID string `json:"call_id"`
			Muted  bool   `json:"muted"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if req.Source == "local" || isLocalVoWiFiLineID(req.LineID) {
			err = b.core.localVoWiFi.SetMuted(req.LineID, req.CallID, req.Muted)
		} else {
			err = b.core.comms.SetCallMuted(req.LineID, req.CallID, req.Muted)
		}
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "call_mute_failed", err.Error())
			return
		}
		b.core.scheduleRender()
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/calls/dtmf":
		var req struct {
			Source string `json:"source"`
			LineID string `json:"line_id"`
			CallID string `json:"call_id"`
			Signal string `json:"signal"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		if req.Source == "local" || isLocalVoWiFiLineID(req.LineID) {
			err = b.core.localVoWiFi.SendDTMF(ctx, req.LineID, req.CallID, req.Signal)
		} else {
			err = b.core.comms.SendCallDTMF(ctx, req.LineID, req.CallID, req.Signal)
		}
		if err != nil {
			writeBridgeCoreError(w, http.StatusConflict, "dtmf_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/calls/reconcile":
		var req struct {
			Source string `json:"source"`
			LineID string `json:"line_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if req.Source == "local" || isLocalVoWiFiLineID(req.LineID) {
			msg, err := b.core.localVoWiFi.ReconcileActiveCall(ctx, req.LineID)
			if err != nil {
				writeBridgeError(w, http.StatusConflict, "call_reconcile_failed", err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg, "state": b.core.BuildSnapshot()})
			return
		}
		_ = b.core.comms.RefreshNow(ctx)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/calls/history/refresh":
		if _, err := b.core.comms.FetchCoreCalls(ctx, 200); err != nil {
			writeBridgeError(w, http.StatusBadGateway, "calls_refresh_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/calls/history/delete":
		var req struct {
			IDs                    []string `json:"ids"`
			LineID                 string   `json:"line_id"`
			Transport              string   `json:"transport"`
			All                    bool     `json:"all"`
			ExpectedAuthSessionGen uint64   `json:"expected_auth_session_gen"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		preSnap := b.core.comms.Snapshot()
		if req.ExpectedAuthSessionGen > 0 && (!preSnap.Authenticated || preSnap.AuthSessionGen != req.ExpectedAuthSessionGen) {
			writeBridgeError(w, http.StatusConflict, "core_session_changed", "Core session changed before deletion")
			return
		}
		delScope := coreNotifyScope{
			BaseURL:        preSnap.BaseURL,
			Operator:       preSnap.Username,
			AccountID:      preSnap.AccountID,
			PrincipalID:    preSnap.PrincipalID,
			Role:           preSnap.Role,
			OwnerKey:       preSnap.CoreOwnerKey,
			AuthSessionGen: preSnap.AuthSessionGen,
		}
		preDeleteCalls := preSnap.Calls
		deleted, err := b.core.comms.DeleteCoreCallHistoryForScope(ctx, delScope, req.IDs, req.LineID, req.Transport, req.All)
		if err != nil {
			writeBridgeCoreError(w, http.StatusBadRequest, "calls_delete_failed", err)
			return
		}
		pruneAll := req.All && strings.TrimSpace(req.LineID) == "" && strings.TrimSpace(req.Transport) == ""
		var pruneCallIDs []string
		if !pruneAll {
			idSet := make(map[string]struct{}, len(req.IDs))
			for _, id := range req.IDs {
				if clean := strings.TrimSpace(id); clean != "" {
					idSet[clean] = struct{}{}
					pruneCallIDs = append(pruneCallIDs, clean)
				}
			}
			for _, rec := range preDeleteCalls {
				matched := false
				if req.All {
					matched = rec.LineID == strings.TrimSpace(req.LineID) &&
						(strings.TrimSpace(req.Transport) == "" || rec.Transport == strings.TrimSpace(req.Transport))
				} else {
					_, matched = idSet[strings.TrimSpace(rec.ID)]
				}
				if matched {
					if cid := strings.TrimSpace(rec.CallID); cid != "" {
						pruneCallIDs = append(pruneCallIDs, cid)
					}
					if rid := strings.TrimSpace(rec.ID); rid != "" {
						pruneCallIDs = append(pruneCallIDs, rid)
					}
				}
			}
		}
		_, _ = b.core.attentionStore.PruneCoreMissedByDeleteForOwner(preSnap.CoreOwnerKey, pruneCallIDs, pruneAll)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "state": b.core.BuildSnapshot()})

	case "/calls/clear-missed":
		var req struct {
			Source *string `json:"source"`
			CallID *string `json:"call_id"`
		}
		rawFields, err := decodeStrictBridgeObject(r, &req, "source", "call_id")
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		src := ""
		if _, hasSource := rawFields["source"]; hasSource {
			if req.Source == nil {
				writeBridgeError(w, http.StatusBadRequest, "invalid_source", "source must be 'core' or 'local'")
				return
			}
			src = strings.ToLower(strings.TrimSpace(*req.Source))
			if src != "core" && src != "local" {
				writeBridgeError(w, http.StatusBadRequest, "invalid_source", "source must be 'core' or 'local'")
				return
			}
		}
		callID := ""
		if _, hasCallID := rawFields["call_id"]; hasCallID {
			if req.CallID == nil || strings.TrimSpace(*req.CallID) == "" {
				writeBridgeError(w, http.StatusBadRequest, "invalid_call_id", "call_id must be a non-empty string")
				return
			}
			callID = strings.TrimSpace(*req.CallID)
		}
		st := b.core.comms.Snapshot()
		if callID != "" {
			if src == "" {
				writeBridgeError(w, http.StatusBadRequest, "missing_source", "source is required when call_id is specified")
				return
			}
			if src == "core" && !st.Authenticated {
				writeBridgeError(w, http.StatusConflict, "core_not_authenticated", "Core session is not authenticated")
				return
			}
			if _, err := b.core.attentionStore.ClearMissedCallForOwner(src, st.CoreOwnerKey, callID); err != nil {
				if errors.Is(err, errCoreAttentionOwnerMismatch) {
					writeBridgeError(w, http.StatusConflict, "core_session_changed", err.Error())
					return
				}
				writeBridgeError(w, http.StatusInternalServerError, "clear_missed_failed", err.Error())
				return
			}
		} else if src == "core" {
			if !st.Authenticated {
				writeBridgeError(w, http.StatusConflict, "core_not_authenticated", "Core session is not authenticated")
				return
			}
			if _, err := b.core.attentionStore.ClearSourceMissedForOwner("core", st.CoreOwnerKey); err != nil {
				if errors.Is(err, errCoreAttentionOwnerMismatch) {
					writeBridgeError(w, http.StatusConflict, "core_session_changed", err.Error())
					return
				}
				writeBridgeError(w, http.StatusInternalServerError, "clear_missed_failed", err.Error())
				return
			}
		} else if src == "local" {
			if _, err := b.core.attentionStore.ClearSourceMissedForOwner("local", ""); err != nil {
				writeBridgeError(w, http.StatusInternalServerError, "clear_missed_failed", err.Error())
				return
			}
		} else {
			if _, err := b.core.attentionStore.ClearAllMissedForOwner(st.Authenticated, st.CoreOwnerKey); err != nil {
				writeBridgeError(w, http.StatusInternalServerError, "clear_missed_failed", err.Error())
				return
			}
		}
		b.core.scheduleRender()
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/audio/refresh":
		b.core.RefreshAudioEndpoints()
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/audio/select":
		var req struct {
			PlaybackID string `json:"playback_id"`
			CaptureID  string `json:"capture_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		b.core.SelectAudioEndpoints(req.PlaybackID, req.CaptureID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/audio/probe":
		res, err := b.core.ProbeAudio(ctx)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "audio_probe_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})

	// --- Messages ---
	case "/messages/send":
		var req struct {
			Source                    string `json:"source"`
			LineID                    string `json:"line_id"`
			Transport                 string `json:"transport"`
			Recipient                 string `json:"recipient"`
			Body                      string `json:"body"`
			ExpectedCardID            string `json:"expected_card_id"`
			ExpectedSessGen           string `json:"expected_session_generation"`
			ExpectedExecutionMode     string `json:"expected_execution_mode"`
			ExpectedExecutionRevision uint64 `json:"expected_execution_revision"`
			ExpectedHostAgentID       string `json:"expected_host_agent_id"`
			ComposeOpID               string `json:"compose_op_id"`
			ConfirmedPriorOpID        string `json:"confirmed_prior_op_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		var err error
		var threadKey string
		if req.Source == "local" || isLocalVoWiFiLineID(req.LineID) {
			err = b.core.localVoWiFi.SendSMSWithConfirmedPrior(ctx, req.LineID, req.ExpectedCardID, req.ExpectedSessGen, req.Recipient, req.Body, req.ComposeOpID, req.ConfirmedPriorOpID)
			if err == nil {
				peer, normErr := normalizeDialTarget(req.Recipient)
				if normErr != nil {
					peer = strings.TrimSpace(req.Recipient)
				}
				threadKey = conversationThreadKey("local", req.LineID, req.ExpectedCardID, "vowifi", peer)
			}
		} else {
			err = b.core.comms.SendSMSWithFence(ctx, req.LineID, req.Transport, req.Recipient, req.Body, desktopCoreSMSSendFence{
				ExpectedCardID:            req.ExpectedCardID,
				ExpectedExecutionMode:     req.ExpectedExecutionMode,
				ExpectedExecutionRevision: req.ExpectedExecutionRevision,
				ExpectedHostAgentID:       req.ExpectedHostAgentID,
				ComposeOpID:               req.ComposeOpID,
			})
			if err == nil {
				threadKey = b.core.comms.ResolveCoreSMSThreadKey(req.LineID, req.Transport, req.Recipient, req.ExpectedCardID)
			}
		}
		if err != nil {
			writeBridgeCoreError(w, http.StatusConflict, "sms_send_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "thread_key": threadKey, "state": b.core.BuildSnapshot()})

	case "/messages/page":
		var req struct {
			LineID    string `json:"line_id"`
			Transport string `json:"transport"`
			Peer      string `json:"peer"`
			Before    string `json:"before"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		page, err := b.core.comms.LoadCoreConversationPage(ctx, req.LineID, req.Transport, req.Peer, req.Before)
		if err != nil {
			writeBridgeCoreError(w, http.StatusBadGateway, "sms_page_failed", err)
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "page": page, "state": b.core.BuildSnapshot()})

	case "/messages/delete":
		var req struct {
			LineID                 string   `json:"line_id"`
			Transport              string   `json:"transport"`
			Peer                   string   `json:"peer"`
			EventIDs               []string `json:"event_ids"`
			All                    bool     `json:"all"`
			ExpectedAuthSessionGen uint64   `json:"expected_auth_session_gen"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		delScope := b.core.comms.CoreScope()
		if req.ExpectedAuthSessionGen > 0 && (!delScope.Valid() || delScope.AuthSessionGen != req.ExpectedAuthSessionGen) {
			writeBridgeError(w, http.StatusConflict, "core_session_changed", "Core session changed before deletion")
			return
		}
		deleted, err := b.core.comms.DeleteCoreMessagesForScope(ctx, delScope, req.LineID, req.Transport, req.Peer, req.EventIDs, req.All)
		if err != nil {
			writeBridgeCoreError(w, http.StatusBadRequest, "sms_delete_failed", err)
			return
		}
		_, _ = b.core.attentionStore.PruneCoreSMSByDeleteForOwner(delScope.OwnerKey, req.EventIDs, req.LineID, req.Transport, req.Peer, req.All)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": deleted, "state": b.core.BuildSnapshot()})

	case "/messages/clear-unread":
		var req struct {
			ThreadKey *string `json:"thread_key"`
		}
		rawFields, err := decodeStrictBridgeObject(r, &req, "thread_key")
		if err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		tk := ""
		if _, hasTK := rawFields["thread_key"]; hasTK {
			if req.ThreadKey == nil || strings.TrimSpace(*req.ThreadKey) == "" {
				writeBridgeError(w, http.StatusBadRequest, "invalid_thread_key", "thread_key must be a non-empty string")
				return
			}
			tk = strings.TrimSpace(*req.ThreadKey)
		}
		st := b.core.comms.Snapshot()
		if tk != "" {
			if _, err := b.core.attentionStore.ClearThreadSMSForOwner(tk, st.Authenticated, st.CoreOwnerKey); err != nil {
				if errors.Is(err, errCoreAttentionAuthRequired) {
					writeBridgeError(w, http.StatusConflict, "core_not_authenticated", "Core session is not authenticated")
					return
				}
				if errors.Is(err, errCoreAttentionOwnerMismatch) {
					writeBridgeError(w, http.StatusConflict, "core_session_changed", err.Error())
					return
				}
				writeBridgeError(w, http.StatusInternalServerError, "clear_unread_failed", err.Error())
				return
			}
		} else {
			if _, err := b.core.attentionStore.ClearAllSMSForOwner(st.Authenticated, st.CoreOwnerKey); err != nil {
				writeBridgeError(w, http.StatusInternalServerError, "clear_unread_failed", err.Error())
				return
			}
			if st.Authenticated {
				b.core.comms.MarkAllSMSRead()
			}
		}
		b.core.scheduleRender()
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/messages/refresh-device":
		var req struct {
			DeviceID string `json:"device_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.comms.RefreshDeviceSMS(ctx, req.DeviceID); err != nil {
			writeBridgeError(w, http.StatusBadGateway, "sms_refresh_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	// --- Local eSIM (ESIM_FINAL) ---
	case "/esim/local/inventory":
		var req struct {
			ReaderName   string `json:"reader_name"`
			PreferredEID string `json:"preferred_eid"`
			Refresh      bool   `json:"refresh"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		st, err := b.core.LoadLocalESIMInventory(ctx, req.ReaderName, req.PreferredEID, req.Refresh)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_inventory_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "local_state": st, "state": b.core.BuildSnapshot()})

	case "/esim/local/profile":
		var req struct {
			ICCID            string                       `json:"iccid"`
			Action           agentlink.EUICCProfileAction `json:"action"`
			ExpectedState    agentlink.EUICCProfileState  `json:"expected_state"`
			Nickname         string                       `json:"nickname"`
			ExpectedNickname string                       `json:"expected_nickname"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		ops := b.core.getLocalOps()
		b.core.mu.Lock()
		st := b.core.localESIMState
		b.core.mu.Unlock()
		if ops == nil || st == nil {
			writeBridgeError(w, http.StatusConflict, "esim_not_loaded", "请先加载本机 eUICC 库存")
			return
		}
		resp, err := ops.ESIMProfileMutate(ctx, localESIMProfileMutateRequest{
			OperationID:         newDesktopOpID("esim-prof"),
			ReaderName:          st.ReaderName,
			SessionGeneration:   st.SessionGeneration,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			ICCID:               req.ICCID,
			Action:              req.Action,
			ExpectedState:       req.ExpectedState,
			Nickname:            req.Nickname,
			ExpectedNickname:    req.ExpectedNickname,
		})
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_profile_failed", err.Error())
			return
		}
		_, _ = b.core.LoadLocalESIMInventory(ctx, st.ReaderName, st.EID, true)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/local/delete":
		var req struct {
			ICCID        string `json:"iccid"`
			ConfirmICCID string `json:"confirm_iccid"`
			ConfirmLast4 string `json:"confirm_last4"`
			RecoverOpID  string `json:"recover_op_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		resp, err := b.core.DeleteLocalESIMProfile(ctx, req.ICCID, req.ConfirmICCID, req.ConfirmLast4, req.RecoverOpID)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_delete_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/local/download":
		var req struct {
			ActivationCode   string `json:"activation_code"`
			ConfirmationCode string `json:"confirmation_code"`
			IMEI             string `json:"imei"`
			ProxyID          string `json:"proxy_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		resp, err := b.core.StartLocalESIMDownload(ctx, req.ActivationCode, req.ConfirmationCode, req.IMEI, req.ProxyID)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_download_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/local/download/cancel":
		var req struct {
			OperationID string `json:"operation_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		ops := b.core.getLocalOps()
		b.core.mu.Lock()
		st := b.core.localESIMState
		b.core.mu.Unlock()
		if ops == nil || st == nil {
			writeBridgeError(w, http.StatusConflict, "esim_not_loaded", "请先加载本机 eUICC 库存")
			return
		}
		resp, err := ops.ESIMDownload(ctx, localESIMDownloadRequest{
			OperationID:         req.OperationID,
			ReaderName:          st.ReaderName,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			Action:              agentlink.EUICCDownloadCancel,
		})
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_download_cancel_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/local/notifications/replay":
		var req struct {
			SeqNumber    int64  `json:"seq_number"`
			ConfirmICCID string `json:"confirm_iccid"`
			ExpectedSHA  string `json:"expected_sha256"`
			ProxyID      string `json:"proxy_id"`
			ExistingOpID string `json:"existing_op_id"`
			ForceRetry   bool   `json:"force_retry"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		resp, err := b.core.ReplayLocalESIMNotification(ctx, req.SeqNumber, req.ConfirmICCID, req.ExpectedSHA, req.ProxyID, req.ExistingOpID, req.ForceRetry)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_replay_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/local/notifications/deliver", "/esim/local/notifications/remove":
		var req struct {
			Entry agentlink.EUICCNotificationEntry `json:"entry"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if strings.EqualFold(req.Entry.Event, "delete") {
			writeBridgeError(w, http.StatusForbidden, "esim_final_delete_retained", "ESIM_FINAL：删除通知永久保留，必须通过归档列表多重确认手动重放")
			return
		}
		ops := b.core.getLocalOps()
		b.core.mu.Lock()
		st := b.core.localESIMState
		b.core.mu.Unlock()
		if ops == nil || st == nil {
			writeBridgeError(w, http.StatusConflict, "esim_not_loaded", "请先加载本机 eUICC 库存")
			return
		}
		action := agentlink.EUICCNotificationDeliver
		if strings.HasSuffix(path, "/remove") {
			action = agentlink.EUICCNotificationRemove
		}
		resp, err := ops.ESIMNotifications(ctx, localESIMNotificationRequest{
			OperationID:         newDesktopOpID("esim-notif"),
			ReaderName:          st.ReaderName,
			SessionGeneration:   st.SessionGeneration,
			OwnershipGeneration: st.OwnershipGeneration,
			EID:                 st.EID,
			Action:              action,
			Expected:            &req.Entry,
		})
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_local_notif_failed", err.Error())
			return
		}
		_, _ = b.core.LoadLocalESIMInventory(ctx, st.ReaderName, st.EID, false)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/hosted/publish-local-lines":
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.SetPublishLocalLines(req.Enabled); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "publish_local_lines_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	// --- Remote Core eSIM (ESIM_FINAL) ---
	case "/esim/remote/list":
		var req struct {
			EID string `json:"eid"`
		}
		_ = decodeBridgeJSON(r, &req)
		if err := b.core.RefreshRemoteEUICCs(ctx, req.EID); err != nil {
			writeBridgeError(w, http.StatusBadGateway, "esim_remote_list_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/esim/remote/refresh":
		var req struct {
			EID string `json:"eid"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, ""); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		if _, err := b.core.comms.RefreshCoreEUICC(ctx, req.EID); err != nil {
			writeBridgeError(w, http.StatusBadGateway, "esim_remote_refresh_failed", err.Error())
			return
		}
		_ = b.core.RefreshRemoteEUICCs(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/esim/remote/profile":
		var req struct {
			EID              string                      `json:"eid"`
			ICCID            string                      `json:"iccid"`
			Action           string                      `json:"action"`
			ExpectedState    agentlink.EUICCProfileState `json:"expected_state"`
			Nickname         string                      `json:"nickname"`
			ExpectedNickname string                      `json:"expected_nickname"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, req.ICCID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		resp, err := b.core.comms.MutateCoreEUICCProfile(ctx, req.EID, req.ICCID, req.Action, req.ExpectedState, req.Nickname, req.ExpectedNickname)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_profile_failed", err.Error())
			return
		}
		_ = b.core.RefreshRemoteEUICCs(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/remote/delete":
		var req struct {
			EID   string `json:"eid"`
			ICCID string `json:"iccid"`
			OpID  string `json:"operation_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, req.ICCID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		resp, err := b.core.comms.DeleteCoreEUICCProfile(ctx, req.EID, req.ICCID, req.OpID)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_delete_failed", err.Error())
			return
		}
		_ = b.core.RefreshRemoteEUICCs(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/remote/deletions/recover":
		var req struct {
			EID  string `json:"eid"`
			OpID string `json:"operation_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, ""); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		resp, err := b.core.comms.RecoverCoreEUICCDeletion(ctx, req.EID, req.OpID)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_recover_failed", err.Error())
			return
		}
		_ = b.core.RefreshRemoteEUICCs(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp, "state": b.core.BuildSnapshot()})

	case "/esim/remote/download":
		var req struct {
			EID string                    `json:"eid"`
			Req coreEUICCDownloadStartReq `json:"req"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, ""); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		resp, err := b.core.comms.StartCoreEUICCDownload(ctx, req.EID, req.Req)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_download_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp})

	case "/esim/remote/download/status":
		var req struct {
			EID  string `json:"eid"`
			OpID string `json:"operation_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		resp, err := b.core.comms.GetCoreEUICCDownloadStatus(ctx, req.EID, req.OpID)
		if err != nil {
			writeBridgeError(w, http.StatusBadGateway, "esim_remote_dl_status_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp})

	case "/esim/remote/download/cancel":
		var req struct {
			EID  string `json:"eid"`
			OpID string `json:"operation_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, ""); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		resp, err := b.core.comms.CancelCoreEUICCDownload(ctx, req.EID, req.OpID)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_dl_cancel_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": resp})

	case "/esim/remote/notifications/deliver":
		var req struct {
			EID     string `json:"eid"`
			Seq     int64  `json:"seq_number"`
			Event   string `json:"event"`
			ICCID   string `json:"iccid"`
			Address string `json:"address"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, req.ICCID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		if err := b.core.comms.DeliverCoreEUICCNotification(ctx, req.EID, req.Seq, req.Event, req.ICCID, req.Address); err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_deliver_failed", err.Error())
			return
		}
		b.core.LoadRemoteEIDDetails(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/esim/remote/notifications/remove":
		var req struct {
			EID     string `json:"eid"`
			Seq     int64  `json:"seq_number"`
			Event   string `json:"event"`
			ICCID   string `json:"iccid"`
			Address string `json:"address"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, req.ICCID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		if err := b.core.comms.RemoveCoreEUICCNotification(ctx, req.EID, req.Seq, req.Event, req.ICCID, req.Address); err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_remove_failed", err.Error())
			return
		}
		b.core.LoadRemoteEIDDetails(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/esim/remote/notifications/replay":
		var req struct {
			EID           string `json:"eid"`
			Seq           int64  `json:"seq_number"`
			OpID          string `json:"operation_id"`
			ArchiveSHA256 string `json:"archive_sha256"`
			ConfirmICCID  string `json:"confirm_iccid"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteEIDHostOnly(req.EID, req.ConfirmICCID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		b.core.mu.Lock()
		detail := b.core.remoteDetails[req.EID]
		b.core.mu.Unlock()
		var matched *coreEUICCNotificationArchive
		if detail != nil {
			for i := range detail.Archives {
				if detail.Archives[i].Entry.SequenceNumber == req.Seq {
					cp := detail.Archives[i]
					matched = &cp
					break
				}
			}
		}
		stateStr, err := b.core.comms.ReplayCoreEUICCNotificationArchive(ctx, matched, req.EID, req.Seq, req.OpID, req.ArchiveSHA256, req.ConfirmICCID)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "esim_remote_replay_failed", err.Error())
			return
		}
		b.core.LoadRemoteEIDDetails(ctx, req.EID)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "replay_state": stateStr, "state": b.core.BuildSnapshot()})

	// --- Fleet, Core Lines, 4G WFP, USB/IP ---
	case "/fleet/line/vowifi-runtime":
		var req struct {
			LineID         string `json:"line_id"`
			Action         string `json:"action"`
			ExpectedCardID string `json:"expected_card_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteLineHostOnly(req.LineID, req.ExpectedCardID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		if err := b.core.comms.SetCoreLineVoWiFiRuntime(ctx, req.LineID, req.Action, req.ExpectedCardID); err != nil {
			writeBridgeError(w, http.StatusConflict, "vowifi_runtime_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/fleet/line/vowifi-register":
		var req struct {
			LineID         string `json:"line_id"`
			ExpectedCardID string `json:"expected_card_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteLineHostOnly(req.LineID, req.ExpectedCardID); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		if err := b.core.comms.TriggerCoreLineVoWiFiRegister(ctx, req.LineID, req.ExpectedCardID); err != nil {
			writeBridgeError(w, http.StatusConflict, "vowifi_register_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/fleet/line/recovery":
		var req struct {
			LineID string `json:"line_id"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteLineHostOnly(req.LineID, ""); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		if err := b.core.comms.RetryCoreLineExitRecovery(ctx, req.LineID); err != nil {
			writeBridgeError(w, http.StatusConflict, "line_recovery_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/fleet/line/update":
		var req struct {
			LineID        string  `json:"line_id"`
			Name          *string `json:"name,omitempty"`
			Enabled       *bool   `json:"enabled,omitempty"`
			EgressCountry *string `json:"egress_country,omitempty"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.guardRemoteLineHostOnly(req.LineID, ""); err != nil {
			writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
			return
		}
		err := b.core.comms.UpdateCoreCatalogLine(ctx, req.LineID, func(line *linecatalog.Line) {
			if req.Name != nil {
				line.Name = strings.TrimSpace(*req.Name)
			}
			if req.Enabled != nil {
				line.Enabled = *req.Enabled
			}
			if req.EgressCountry != nil {
				line.Network.EgressCountry = strings.ToLower(strings.TrimSpace(*req.EgressCountry))
			}
		})
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "line_update_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/fleet/candidates/list":
		cands, rev, err := b.core.comms.ListCoreLineCandidates(ctx)
		if err != nil {
			writeBridgeError(w, http.StatusBadGateway, "candidates_list_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "candidates": cands, "catalog_revision": rev})

	case "/fleet/candidates/claim":
		var req struct {
			CandidateID     string `json:"candidate_id"`
			Name            string `json:"name"`
			CatalogRevision uint64 `json:"catalog_revision"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.comms.ClaimCoreLineCandidate(ctx, req.CandidateID, req.Name, req.CatalogRevision); err != nil {
			writeBridgeError(w, http.StatusConflict, "candidate_claim_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/fleet/agent/restart":
		var req struct {
			AgentID           string `json:"agent_id"`
			ProcessGeneration string `json:"process_generation"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.comms.RestartCoreAgent(ctx, req.AgentID, req.ProcessGeneration); err != nil {
			writeBridgeError(w, http.StatusConflict, "agent_restart_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/fleet/resource/lifecycle/list":
		raw, err := b.core.comms.GetCoreResourceLifecycle(ctx)
		if err != nil {
			writeBridgeError(w, http.StatusBadGateway, "resource_lifecycle_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "lifecycle": raw})

	case "/fleet/resource/lifecycle":
		var req struct {
			Kind       string `json:"kind"`
			ResourceID string `json:"resource_id"`
			Action     string `json:"action"`
			Label      string `json:"label"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		switch strings.ToLower(strings.TrimSpace(req.Kind)) {
		case "cards":
			if err := b.guardRemoteLineHostOnly("", req.ResourceID); err != nil {
				writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
				return
			}
		case "lines":
			if err := b.guardRemoteLineHostOnly(req.ResourceID, ""); err != nil {
				writeBridgeError(w, http.StatusForbidden, "host_only", err.Error())
				return
			}
		}
		if err := b.core.comms.MutateCoreResourceLifecycle(ctx, req.Kind, req.ResourceID, req.Action, req.Label); err != nil {
			writeBridgeError(w, http.StatusConflict, "resource_lifecycle_mutate_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/fleet/data-guard/reconcile":
		ops := b.core.getLocalOps()
		if ops == nil {
			writeBridgeError(w, http.StatusConflict, "local_ops_unavailable", "本机硬件通道不可用")
			return
		}
		dg, err := ops.ReconcileDataGuard(ctx)
		if err != nil {
			writeBridgeError(w, http.StatusConflict, "data_guard_reconcile_failed", err.Error())
			return
		}
		b.core.RefreshLocalStatus(ctx)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "data_guard": dg, "state": b.core.BuildSnapshot()})

	case "/fleet/raw-mode/release":
		var req struct {
			EquipmentID string `json:"equipment_id"`
			ICCID       string `json:"iccid"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		ops := b.core.getLocalOps()
		if ops == nil {
			writeBridgeError(w, http.StatusConflict, "local_ops_unavailable", "本机硬件通道不可用")
			return
		}
		if err := ops.ReleaseRawMode(ctx, req.EquipmentID, req.ICCID); err != nil {
			writeBridgeError(w, http.StatusConflict, "raw_mode_release_failed", err.Error())
			return
		}
		b.core.RefreshLocalStatus(ctx)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	// --- Local Outbound Notifications (Telegram / SMTP) ---
	case "/notify/config":
		var req desktopNotifySaveInput
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		if err := b.core.SaveNotifyConfig(req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "notify_save_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": b.core.BuildSnapshot()})

	case "/notify/remote-consent":
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		ok := b.core.notifyEngine.SetForwardRemoteEvents(b.core.comms.CoreScope(), req.Enabled)
		b.core.scheduleRender()
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": ok, "state": b.core.BuildSnapshot()})

	case "/notify/test":
		var req struct {
			Channel string `json:"channel"` // "telegram" | "email"
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		cfg, _, err := b.core.notifyEngine.Config()
		if err != nil {
			writeBridgeError(w, http.StatusInternalServerError, "notify_config_err", err.Error())
			return
		}
		res := b.core.notifyEngine.TestChannel(ctx, cfg, req.Channel)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": res.OK, "result": res, "state": b.core.BuildSnapshot()})

	// --- UI State, Memory Release & Shell Actions ---
	case "/ui/state":
		var req struct {
			Route                  string `json:"route"`
			Busy                   *bool  `json:"busy,omitempty"`
			AutoReleaseIdleMinutes *int   `json:"auto_release_idle_minutes,omitempty"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		b.core.UpdateUIState(req.Route, req.Busy, req.AutoReleaseIdleMinutes)
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/ui/release":
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true, "releasing": true})
		b.core.mu.Lock()
		rel := b.core.onReleaseUI
		b.core.mu.Unlock()
		if rel != nil {
			go func() {
				time.Sleep(60 * time.Millisecond)
				rel("manual_button")
			}()
		}

	case "/ui/open-external":
		var req struct {
			URL string `json:"url"`
		}
		if err := decodeBridgeJSON(r, &req); err != nil {
			writeBridgeError(w, http.StatusBadRequest, "bad_json", err.Error())
			return
		}
		parsed, err := url.Parse(strings.TrimSpace(req.URL))
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" || parsed.User != nil {
			writeBridgeError(w, http.StatusBadRequest, "invalid_external_url", "仅允许打开合法的 http/https 网关地址")
			return
		}
		if err := openExternalURLWindows(parsed.String()); err != nil {
			writeBridgeError(w, http.StatusInternalServerError, "open_url_failed", err.Error())
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})

	case "/ui/switch-fyne":
		writeBridgeJSON(w, http.StatusOK, map[string]any{"ok": true})
		b.core.mu.Lock()
		sw := b.core.onSwitchFyne
		b.core.mu.Unlock()
		if sw != nil {
			go func() {
				time.Sleep(80 * time.Millisecond)
				sw()
			}()
		}

	default:
		writeBridgeError(w, http.StatusNotFound, "not_found", "unknown desktop API endpoint")
	}
}

func (b *desktopBridgeServer) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeBridgeError(w, http.StatusInternalServerError, "sse_unsupported", "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch, unsub := b.core.Subscribe()
	defer unsub()

	sendState := func() bool {
		raw, err := json.Marshal(b.core.BuildSnapshot())
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !sendState() {
		return
	}

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-b.ctx.Done():
			_, _ = fmt.Fprint(w, "event: released\ndata: {}\n\n")
			flusher.Flush()
			return
		case <-r.Context().Done():
			return
		case _, open := <-ch:
			if !open {
				return
			}
			// Coalesce burst updates within 120ms so WebView2 never floods.
			debounce := time.NewTimer(120 * time.Millisecond)
			select {
			case <-b.ctx.Done():
				debounce.Stop()
				return
			case <-r.Context().Done():
				debounce.Stop()
				return
			case <-debounce.C:
			}
			// Drain any extra tick queued during debounce.
			select {
			case <-ch:
			default:
			}
			if !sendState() {
				return
			}
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (b *desktopBridgeServer) guardRemoteLineHostOnly(lineID, cardID string) error {
	if b == nil || b.core == nil || b.core.comms == nil {
		return nil
	}
	return guardRemoteHostOnlyTarget(lineID, cardID, b.core.comms.HostedLineMetadataSnapshot())
}

func (b *desktopBridgeServer) guardRemoteEIDHostOnly(eid, iccid string) error {
	if b == nil || b.core == nil || b.core.comms == nil {
		return nil
	}
	meta := b.core.comms.HostedLineMetadataSnapshot()
	if err := guardRemoteHostOnlyTarget("", iccid, meta); err != nil {
		return err
	}
	eid = strings.TrimSpace(eid)
	if eid == "" {
		return nil
	}
	b.core.mu.Lock()
	euiccs := append([]coreEUICCInventoryEntry(nil), b.core.remoteEUICCs...)
	b.core.mu.Unlock()
	for _, entry := range euiccs {
		if strings.TrimSpace(entry.EUICC.EID) != eid {
			continue
		}
		if err := guardRemoteHostOnlyTarget("", entry.CardID, meta); err != nil {
			return err
		}
		for _, prof := range entry.EUICC.Profiles {
			if err := guardRemoteHostOnlyTarget("", prof.ICCID, meta); err != nil {
				return err
			}
		}
	}
	return nil
}

func openExternalURLWindows(target string) error {
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		return err
	}
	urlPtr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, urlPtr, nil, nil, windows.SW_SHOWNORMAL)
}
