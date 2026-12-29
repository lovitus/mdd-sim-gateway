//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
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
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/hostedmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/pintls"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

// --- Core Snapshot & Device Projection DTOs ---

type browserLineProjection struct {
	LineID             string                         `json:"line_id"`
	Name               string                         `json:"name,omitempty"`
	CardID             string                         `json:"card_id,omitempty"`
	Enabled            *bool                          `json:"enabled,omitempty"`
	Facts              []state.FactView               `json:"facts"`
	Operations         map[string]state.Readiness     `json:"operations"`
	Incoming           *vowifiipc.PendingIncomingCall `json:"incoming,omitempty"`
	Active             *vowifiipc.ActiveCall          `json:"active,omitempty"`
	ExecutionMode      string                         `json:"execution_mode,omitempty"`
	Management         string                         `json:"management,omitempty"`
	ProviderKind       string                         `json:"provider_kind,omitempty"`
	HostAgentID        string                         `json:"host_agent_id,omitempty"`
	HostLabel          string                         `json:"host_label,omitempty"`
	PresenceState      string                         `json:"presence_state,omitempty"`
	SMSReady           *bool                          `json:"sms_ready,omitempty"`
	BlockingReason     string                         `json:"blocking_reason,omitempty"`
	ExecutionRevision  uint64                         `json:"execution_revision,omitempty"`
	MSISDN             string                         `json:"msisdn,omitempty"`
	GrantID            string                         `json:"grant_id,omitempty"`
	Capabilities       *desktopLineCapabilities       `json:"capabilities,omitempty"`
	MediaPrivacyPolicy string                         `json:"media_privacy_policy,omitempty"`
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
	PresenceState      string                   `json:"presence_state,omitempty"`
	PreviousAgentID    string                   `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time               `json:"migrated_at,omitempty"`
	ConfirmedRemoved   bool                     `json:"confirmed_removed,omitempty"`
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
	Type                  string                           `json:"type"`
	SchemaVersion         int                              `json:"schema_version"`
	Sequence              uint64                           `json:"sequence"`
	At                    time.Time                        `json:"at"`
	Projection            string                           `json:"projection,omitempty"`
	PrincipalID           string                           `json:"principal_id,omitempty"`
	Role                  string                           `json:"role,omitempty"`
	GrantRevision         uint64                           `json:"grant_revision,omitempty"`
	Complete              *bool                            `json:"complete,omitempty"`
	Lines                 []browserLineProjection          `json:"lines"`
	HostedLines           []json.RawMessage                `json:"hosted_lines,omitempty"`
	Agents                []agentlink.ConnectionStatus     `json:"agents"`
	Messages              []providermessages.Record        `json:"messages,omitempty"`
	Catalog               linecatalog.Snapshot             `json:"catalog"`
	Devices               []coreDeviceProjection           `json:"devices,omitempty"`
	ConfirmedRemovedCards []string                         `json:"confirmed_removed_cards,omitempty"`
	CellularCalls         []cellularmedia.IncomingCallView `json:"cellular_calls,omitempty"`
	HostedCalls           []hostedmedia.IncomingCallView   `json:"hosted_calls,omitempty"`
	VoiceRoutes           []hostedVoiceRouteDescriptor     `json:"voice_routes,omitempty"`
	CellularCallError     string                           `json:"cellular_call_error,omitempty"`
}

const coreHTTPFallbackTimeout = 45 * time.Second

func isAmbiguousCallStartError(err error) bool {
	if err == nil {
		return false
	}
	if isDefinitiveNotDispatchedCoreError(err) {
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

// CertProbeResult describes the leaf certificate observed during a pre-auth
// TLS handshake probe (zero HTTP bytes or credentials sent).
type CertProbeResult struct {
	Origin        string
	BaseURL       string
	Secure        bool
	LeafSHA256    string
	Subject       string
	Issuer        string
	NotBefore     time.Time
	NotAfter      time.Time
	SystemTrusted bool
}

// ProbeServerCertificate performs a TLS handshake against rawURL without sending
// any HTTP payload or credentials and returns the leaf certificate SHA-256 pin
// and identity metadata for explicit TOFU / pin-change confirmation.
func ProbeServerCertificate(ctx context.Context, rawURL string) (CertProbeResult, error) {
	baseURL, origin, secure, err := pintls.ParseOriginURL(rawURL)
	if err != nil {
		return CertProbeResult{}, err
	}
	if !secure {
		return CertProbeResult{Origin: origin, BaseURL: baseURL, Secure: false}, nil
	}
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Hostname() == "" {
		return CertProbeResult{}, errors.New("invalid Core server URL")
	}
	addr := parsed.Host
	if parsed.Port() == "" {
		addr = net.JoinHostPort(parsed.Hostname(), "443")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	dialer := &net.Dialer{Timeout: 8 * time.Second}
	rawConn, err := dialer.DialContext(probeCtx, "tcp", addr)
	if err != nil {
		return CertProbeResult{}, fmt.Errorf("连接 Core 服务器失败：%w", err)
	}
	defer rawConn.Close()
	if dl, ok := probeCtx.Deadline(); ok {
		_ = rawConn.SetDeadline(dl)
	}

	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         parsed.Hostname(),
		InsecureSkipVerify: true, // #nosec G402 -- pre-auth leaf certificate inspection only; zero HTTP data sent.
	}
	tlsConn := tls.Client(rawConn, tlsCfg)
	if err := tlsConn.HandshakeContext(probeCtx); err != nil {
		return CertProbeResult{}, fmt.Errorf("TLS 握手探测失败：%w", err)
	}
	st := tlsConn.ConnectionState()
	_ = tlsConn.Close()
	if len(st.PeerCertificates) == 0 {
		return CertProbeResult{}, errors.New("Core 服务器未提供 TLS 证书")
	}
	leaf := st.PeerCertificates[0]
	sum := sha256.Sum256(leaf.Raw)
	intermediates := x509.NewCertPool()
	for _, cert := range st.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	_, verifyErr := leaf.Verify(x509.VerifyOptions{
		DNSName:       parsed.Hostname(),
		Intermediates: intermediates,
	})
	return CertProbeResult{
		Origin:        origin,
		BaseURL:       baseURL,
		Secure:        true,
		LeafSHA256:    hex.EncodeToString(sum[:]),
		Subject:       leaf.Subject.String(),
		Issuer:        leaf.Issuer.String(),
		NotBefore:     leaf.NotBefore,
		NotAfter:      leaf.NotAfter,
		SystemTrusted: verifyErr == nil,
	}, nil
}

func formatGroupedFingerprint(pin string) string {
	clean := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(pin), ":", ""))
	if len(clean) == 0 {
		return "-"
	}
	var b strings.Builder
	for i := 0; i < len(clean); i += 4 {
		if i > 0 {
			if i%32 == 0 {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		end := min(i+4, len(clean))
		b.WriteString(clean[i:end])
	}
	return b.String()
}

// parseOperatorConnectionInput accepts either an mdd-agent-connection JSON
// enrollment package (ignoring agent_id/token so Plane A secrets are never used)
// or a plain Core URL (https/wss/http/ws), returning canonical HTTPS base URL
// and TLS policy fields for Plane B operator login.
func parseOperatorConnectionInput(raw string) (serverURL, tlsMode, tlsPin string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", "", errors.New("剪贴板内容为空")
	}
	if strings.HasPrefix(trimmed, "{") {
		var pkg struct {
			Kind           string `json:"kind"`
			ServerURL      string `json:"server_url"`
			URL            string `json:"url"`
			BaseURL        string `json:"base_url"`
			TLSMode        string `json:"tls_mode"`
			TLSSHA256      string `json:"tls_sha256"`
			TLSFingerprint string `json:"tls_fingerprint"`
			TLSPin         string `json:"tls_pin"`
		}
		if jsonErr := json.Unmarshal([]byte(trimmed), &pkg); jsonErr != nil {
			return "", "", "", fmt.Errorf("解析接入配置 JSON 失败：%w", jsonErr)
		}
		candidateURL := firstNonEmpty(pkg.ServerURL, pkg.BaseURL, pkg.URL)
		baseURL, _, secure, urlErr := pintls.ParseOriginURL(candidateURL)
		if urlErr != nil {
			return "", "", "", fmt.Errorf("接入包中缺少有效的 Core 地址：%w", urlErr)
		}
		pin := firstNonEmpty(pkg.TLSSHA256, pkg.TLSFingerprint, pkg.TLSPin)
		mode := strings.ToLower(strings.TrimSpace(pkg.TLSMode))
		if secure && pin != "" {
			normalized, normErr := pintls.NormalizePin(pin)
			if normErr != nil {
				return "", "", "", fmt.Errorf("接入包中的 TLS 指纹无效：%w", normErr)
			}
			pin = normalized
			if mode == "" {
				mode = "pin"
			}
		}
		return baseURL, mode, pin, nil
	}
	baseURL, _, _, urlErr := pintls.ParseOriginURL(trimmed)
	if urlErr != nil {
		return "", "", "", fmt.Errorf("未识别的 Core 地址或接入包：%w", urlErr)
	}
	return baseURL, "", "", nil
}

func (e *desktopCommsEngine) buildDPAPIRecordLocked() dpapiSessionRecord {
	pinsCopy := make(map[string]string, len(e.trustedPins))
	for k, v := range e.trustedPins {
		pinsCopy[k] = v
	}
	rec := dpapiSessionRecord{
		Version:          2,
		BaseURL:          e.baseURL,
		TLSMode:          e.tlsMode,
		TLSPin:           e.tlsPin,
		TrustedPins:      pinsCopy,
		Username:         e.username,
		AccountID:        e.accountID,
		PrincipalID:      e.principalID,
		Role:             e.role,
		GrantRevision:    e.grantRevision,
		Remember:         e.rememberSession,
		OperatorOverride: e.operatorOverride,
		StreamPaused:     e.streamPaused,
	}
	if e.rememberSession && e.authenticated {
		rec.SessionToken = e.sessionToken
		rec.CSRFToken = e.csrfToken
	}
	return rec
}

func (e *desktopCommsEngine) buildDPAPITrustRecordLocked() dpapiTrustRecord {
	pinsCopy := make(map[string]string, len(e.trustedPins))
	for k, v := range e.trustedPins {
		pinsCopy[k] = v
	}
	return dpapiTrustRecord{
		Version:          2,
		BaseURL:          e.baseURL,
		TLSMode:          e.tlsMode,
		TLSPin:           e.tlsPin,
		Username:         e.username,
		OperatorOverride: e.operatorOverride,
		TrustedPins:      pinsCopy,
	}
}

type commsSessionIdentity struct {
	gen         uint64
	origin      string
	baseURL     string
	username    string
	accountID   string
	principalID string
	role        string
	token       string
	csrf        string
	client      *http.Client
	valid       bool
}

func (e *desktopCommsEngine) currentSessionIdentityLocked() commsSessionIdentity {
	if !e.authenticated || e.baseURL == "" || e.httpClient == nil || e.sessionToken == "" || e.authSessionGen == 0 {
		return commsSessionIdentity{}
	}
	return commsSessionIdentity{
		gen:         e.authSessionGen,
		origin:      strings.ToLower(strings.TrimSpace(e.origin)),
		baseURL:     e.baseURL,
		username:    e.username,
		accountID:   e.accountID,
		principalID: e.principalID,
		role:        e.role,
		token:       e.sessionToken,
		csrf:        e.csrfToken,
		client:      e.httpClient,
		valid:       true,
	}
}

func (e *desktopCommsEngine) matchesSessionLocked(ident commsSessionIdentity) bool {
	if !ident.valid || !e.authenticated || e.closed {
		return false
	}
	return e.authSessionGen == ident.gen &&
		strings.EqualFold(strings.TrimSpace(e.origin), ident.origin) &&
		strings.EqualFold(strings.TrimSpace(e.baseURL), ident.baseURL) &&
		e.username == ident.username &&
		e.sessionToken == ident.token &&
		e.csrfToken == ident.csrf &&
		e.httpClient == ident.client
}

func (e *desktopCommsEngine) clearDPAPISessionLocked(dpapi *dpapiSessionStore) error {
	if dpapi == nil {
		return nil
	}
	if err := dpapi.ClearWithError(); err != nil {
		e.sessionCleanupPending = true
		return err
	}
	e.sessionCleanupPending = false
	e.persistWriteSeq++
	return nil
}

func (e *desktopCommsEngine) RestoreSavedSession(ctx context.Context) error {
	dpapi := e.getDPAPI()
	if dpapi == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	e.dpapiMu.Lock()
	if e.sessionCleanupPending {
		if clearErr := e.clearDPAPISessionLocked(dpapi); clearErr != nil {
			e.dpapiMu.Unlock()
			return fmt.Errorf("DPAPI session cleanup still pending: %w", clearErr)
		}
	}
	e.dpapiMu.Unlock()

	e.mu.Lock()
	if e.closed || e.authenticated || e.authOpGen > 0 {
		e.mu.Unlock()
		return nil
	}
	myOpGen := e.authOpGen
	rCtx, rCancel := context.WithCancel(ctx)
	e.restoreCancel = rCancel
	e.mu.Unlock()
	defer func() {
		rCancel()
		e.mu.Lock()
		if e.authOpGen == myOpGen {
			e.restoreCancel = nil
		}
		e.mu.Unlock()
	}()

	// Load long-lived TOFU certificate pins & endpoint defaults first (if any).
	e.dpapiMu.Lock()
	if e.sessionCleanupPending {
		if clearErr := e.clearDPAPISessionLocked(dpapi); clearErr != nil {
			e.dpapiMu.Unlock()
			return fmt.Errorf("DPAPI session cleanup still pending: %w", clearErr)
		}
	}
	trustRec, trustErr := dpapi.LoadTrust()
	rec, err := dpapi.Load()
	e.dpapiMu.Unlock()

	e.mu.Lock()
	if e.closed || e.authenticated || e.authOpGen != myOpGen || rCtx.Err() != nil {
		e.mu.Unlock()
		return nil
	}
	if e.trustedPins == nil {
		e.trustedPins = make(map[string]string)
	}
	if trustErr == nil {
		for k, v := range trustRec.TrustedPins {
			if norm, normErr := pintls.NormalizePin(v); normErr == nil {
				e.trustedPins[strings.ToLower(strings.TrimSpace(k))] = norm
			}
		}
	}
	if err == nil {
		for k, v := range rec.TrustedPins {
			if norm, normErr := pintls.NormalizePin(v); normErr == nil {
				e.trustedPins[strings.ToLower(strings.TrimSpace(k))] = norm
			}
		}
		if rec.BaseURL != "" && rec.TLSPin != "" {
			if norm, normErr := pintls.NormalizePin(rec.TLSPin); normErr == nil {
				e.trustedPins[strings.ToLower(strings.TrimSpace(rec.BaseURL))] = norm
			}
		}
	}
	curBase := e.baseURL
	curMode := e.tlsMode
	curPin := e.tlsPin
	curClient := e.httpClient
	e.mu.Unlock()

	// Seed endpoint from trust record even when no active session token exists.
	if err != nil {
		if trustErr == nil && trustRec.BaseURL != "" && (curBase == "" || curClient == nil || trustRec.OperatorOverride) {
			effectiveMode := firstNonEmpty(trustRec.TLSMode, curMode)
			effectivePin := firstNonEmpty(trustRec.TLSPin, trustRec.TrustedPins[strings.ToLower(strings.TrimSpace(trustRec.BaseURL))], curPin)
			if effectivePin != "" && effectiveMode == "" {
				effectiveMode = "pin"
			}
			_ = e.configureOperatorEndpointInternal(trustRec.BaseURL, effectiveMode, effectivePin, trustRec.OperatorOverride, &myOpGen)
		}
		return err
	}

	if rec.BaseURL != "" && (curBase == "" || curClient == nil || rec.OperatorOverride || strings.EqualFold(rec.BaseURL, curBase)) {
		effectiveMode := firstNonEmpty(rec.TLSMode, trustRec.TLSMode, curMode)
		effectivePin := firstNonEmpty(rec.TLSPin, rec.TrustedPins[strings.ToLower(strings.TrimSpace(rec.BaseURL))], trustRec.TrustedPins[strings.ToLower(strings.TrimSpace(rec.BaseURL))], curPin)
		if strings.TrimSpace(effectivePin) != "" && effectiveMode == "" {
			effectiveMode = "pin"
		}
		if cfgErr := e.configureOperatorEndpointInternal(rec.BaseURL, effectiveMode, effectivePin, rec.OperatorOverride, &myOpGen); cfgErr != nil {
			if errors.Is(cfgErr, context.Canceled) {
				return nil
			}
			if curClient == nil {
				return cfgErr
			}
		}
	}

	e.mu.Lock()
	if e.closed || e.authenticated || e.authOpGen != myOpGen || rCtx.Err() != nil {
		e.mu.Unlock()
		return nil
	}
	baseURL := e.baseURL
	client := e.httpClient
	origin := e.origin
	e.mu.Unlock()
	if strings.TrimSpace(rec.SessionToken) == "" {
		return nil
	}
	if baseURL == "" || client == nil || !strings.EqualFold(rec.BaseURL, baseURL) {
		return errors.New("saved session does not match configured Core")
	}
	reqCtx, cancel := withCoreFallbackTimeout(rCtx)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/auth/status", nil)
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

	e.mu.Lock()
	superseded := e.closed || e.authenticated || e.authOpGen != myOpGen || rCtx.Err() != nil
	e.mu.Unlock()
	if superseded {
		return nil
	}

	if resp.StatusCode == http.StatusUnauthorized {
		e.dpapiMu.Lock()
		e.mu.Lock()
		stillCurrent := !e.closed && e.authOpGen == myOpGen && !e.authenticated
		e.mu.Unlock()
		var clearErr error
		if stillCurrent {
			clearErr = e.clearDPAPISessionLocked(dpapi)
		}
		if clearErr != nil {
			e.mu.Lock()
			if e.authOpGen == myOpGen && !e.authenticated {
				e.persistWarning = fmt.Sprintf("清理过期 DPAPI 会话文件失败：%v", clearErr)
			}
			e.mu.Unlock()
		}
		e.dpapiMu.Unlock()
		if clearErr != nil {
			return fmt.Errorf("saved session expired (cleanup failed: %w)", clearErr)
		}
		return errors.New("saved session expired")
	}
	var out struct {
		Authenticated bool   `json:"authenticated"`
		Username      string `json:"username"`
		AccountID     string `json:"account_id"`
		PrincipalID   string `json:"principal_id"`
		Role          string `json:"role"`
		GrantRevision uint64 `json:"grant_revision"`
		Token         string `json:"token"`
		CSRF          string `json:"csrf"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out); err != nil || !out.Authenticated {
		e.dpapiMu.Lock()
		e.mu.Lock()
		stillCurrent := !e.closed && e.authOpGen == myOpGen && !e.authenticated
		e.mu.Unlock()
		var clearErr error
		if stillCurrent {
			clearErr = e.clearDPAPISessionLocked(dpapi)
		}
		if clearErr != nil {
			e.mu.Lock()
			if e.authOpGen == myOpGen && !e.authenticated {
				e.persistWarning = fmt.Sprintf("清理无效 DPAPI 会话文件失败：%v", clearErr)
			}
			e.mu.Unlock()
		}
		e.dpapiMu.Unlock()
		if clearErr != nil {
			return fmt.Errorf("saved session rejected (cleanup failed: %w)", clearErr)
		}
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
	accountID := firstNonEmpty(out.AccountID, rec.AccountID, "default")
	role := normalizeCorePrincipalRole(firstNonEmpty(out.Role, rec.Role), firstNonEmpty(out.PrincipalID, rec.PrincipalID), true)
	principalID := firstNonEmpty(out.PrincipalID, rec.PrincipalID)
	if principalID == "" && role == "owner" {
		principalID = "owner"
	}
	grantRev := out.GrantRevision
	if grantRev == 0 {
		grantRev = rec.GrantRevision
	}
	e.mu.Lock()
	if e.closed || e.authenticated || e.authOpGen != myOpGen || rCtx.Err() != nil {
		e.mu.Unlock()
		return nil
	}
	e.rememberSession = true
	e.persistWarning = ""
	e.mu.Unlock()
	e.activateSessionWithPrincipalGuarded(user, accountID, principalID, role, grantRev, tok, csrf, rec.StreamPaused, &myOpGen)
	return nil
}

// ProbeAccountUsername queries Core's public GET /api/auth/status endpoint
// using an isolated TLS-verified client (sending zero credentials and never
// mutating active session state) to auto-discover Core's configured operator
// username just like the Web UI login screen.
func (e *desktopCommsEngine) ProbeAccountUsername(ctx context.Context, rawURL, tlsMode, tlsPin string) (username string, configured bool, err error) {
	baseURL, origin, secure, urlErr := pintls.ParseOriginURL(rawURL)
	if urlErr != nil {
		return "", false, urlErr
	}
	mode := strings.ToLower(strings.TrimSpace(tlsMode))
	pin := strings.TrimSpace(tlsPin)
	if secure {
		switch mode {
		case "system":
			pin = ""
		case "", "pin":
			if pin == "" {
				pin = e.TrustedPinForOrigin(origin)
			}
			norm, normErr := pintls.NormalizePin(pin)
			if normErr != nil {
				return "", false, normErr
			}
			mode = "pin"
			pin = norm
		default:
			return "", false, fmt.Errorf("unsupported TLS mode %q", mode)
		}
	} else {
		mode = ""
		pin = ""
	}
	client, _, _, _, clientErr := pintls.NewOriginHTTPClient(baseURL, mode, pin, 8*time.Second)
	if clientErr != nil {
		return "", false, clientErr
	}
	defer client.CloseIdleConnections()
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURL+"/api/auth/status", nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Origin", origin)
	resp, err := client.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return "", false, parseCoreError(resp.StatusCode, raw)
	}
	var out struct {
		Configured bool   `json:"configured"`
		Username   string `json:"username"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&out); err != nil {
		return "", false, err
	}
	return strings.TrimSpace(out.Username), out.Configured, nil
}

func (e *desktopCommsEngine) Login(ctx context.Context, username, password string, remember bool) error {
	username = strings.TrimSpace(username)
	if username == "" || password == "" {
		return errors.New("username and password are required")
	}
	e.mu.Lock()
	e.authOpGen++
	myOpGen := e.authOpGen
	restoreCancel := e.restoreCancel
	e.restoreCancel = nil
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	e.mu.Unlock()
	if restoreCancel != nil {
		restoreCancel()
	}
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
		Username      string `json:"username"`
		AccountID     string `json:"account_id"`
		PrincipalID   string `json:"principal_id"`
		Role          string `json:"role"`
		GrantRevision uint64 `json:"grant_revision"`
		Token         string `json:"token"`
		CSRF          string `json:"csrf"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || !out.Authenticated || strings.TrimSpace(out.CSRF) == "" {
		return errors.New("invalid login response from Core")
	}
	if strings.TrimSpace(out.Username) != "" {
		username = strings.TrimSpace(out.Username)
	}
	accountID := firstNonEmpty(out.AccountID, "default")
	role := normalizeCorePrincipalRole(out.Role, out.PrincipalID, true)
	principalID := strings.TrimSpace(out.PrincipalID)
	if principalID == "" && role == "owner" {
		principalID = "owner"
	}
	grantRev := out.GrantRevision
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

	// Serialize DPAPI writes with concurrent Logout / clearAuthState so a stale
	// login write can never resurrect a session that was explicitly logged out.
	e.dpapiMu.Lock()
	e.mu.Lock()
	if e.closed || e.authOpGen != myOpGen {
		e.mu.Unlock()
		e.dpapiMu.Unlock()
		return context.Canceled
	}
	rec := e.buildDPAPIRecordLocked()
	rec.Username = username
	rec.AccountID = accountID
	rec.PrincipalID = principalID
	rec.Role = role
	rec.GrantRevision = grantRev
	rec.SessionToken = sessionToken
	rec.CSRFToken = out.CSRF
	rec.Remember = remember
	rec.StreamPaused = false
	trustRec := e.buildDPAPITrustRecordLocked()
	trustRec.Username = username
	prevPersistWarning := e.persistWarning
	e.mu.Unlock()

	effectiveRemember := remember
	persistWarn := ""
	if strings.Contains(prevPersistWarning, "证书指纹仅本次会话生效") {
		persistWarn = prevPersistWarning
	}
	wroteSession := false
	var myWriteSeq uint64
	dpapi := e.getDPAPI()
	if dpapi == nil {
		if remember {
			effectiveRemember = false
			persistWarn = "DPAPI 持久化存储不可用（当前仅本次会话有效，重启后需重新登录）"
		} else if (len(trustRec.TrustedPins) > 0 || trustRec.OperatorOverride) && persistWarn == "" {
			persistWarn = "DPAPI 持久化存储不可用（证书指纹仅本次会话生效）"
		}
	} else {
		if remember {
			if saveErr := dpapi.Save(rec); saveErr != nil {
				effectiveRemember = false
				rmErr := e.clearDPAPISessionLocked(dpapi)
				if errors.Is(rmErr, errDPAPIUnrevokedResidue) {
					e.dpapiMu.Unlock()
					return fmt.Errorf("无法保存新登录会话且无法清除或吊销本地旧登录凭证，已拒绝切换登录以防重启后恢复旧账号：%w", rmErr)
				}
				if rmErr != nil {
					persistWarn = fmt.Sprintf("DPAPI 记住登录写入失败且旧文件暂未删除（已写入吊销标记，仅本次会话有效）：%v；清理：%v", saveErr, rmErr)
				} else {
					persistWarn = fmt.Sprintf("DPAPI 记住登录写入失败（已清除旧会话，当前仅本次会话有效）：%v", saveErr)
				}
			} else {
				e.sessionCleanupPending = false
				e.persistWriteSeq++
				myWriteSeq = e.persistWriteSeq
				wroteSession = true
			}
		} else {
			if rmErr := e.clearDPAPISessionLocked(dpapi); rmErr != nil {
				if errors.Is(rmErr, errDPAPIUnrevokedResidue) {
					e.dpapiMu.Unlock()
					return fmt.Errorf("无法清除或吊销本地旧登录凭证，已拒绝切换为非持久化会话：%w", rmErr)
				}
				if persistWarn == "" {
					persistWarn = fmt.Sprintf("旧 DPAPI 会话文件暂未删除（已写入吊销标记，重启不会自动恢复）：%v", rmErr)
				}
			}
		}
		if len(trustRec.TrustedPins) > 0 || trustRec.OperatorOverride {
			if trustErr := dpapi.SaveTrust(trustRec); trustErr != nil && persistWarn == "" {
				persistWarn = fmt.Sprintf("DPAPI 证书指纹写入失败（重启后需重新确认）：%v", trustErr)
			}
		}
	}

	e.mu.Lock()
	if e.closed || e.authOpGen != myOpGen {
		e.mu.Unlock()
		if dpapi != nil && wroteSession && e.persistWriteSeq == myWriteSeq {
			_ = e.clearDPAPISessionLocked(dpapi)
		}
		e.dpapiMu.Unlock()
		return context.Canceled
	}
	e.rememberSession = effectiveRemember
	e.persistWarning = persistWarn
	e.mu.Unlock()
	e.dpapiMu.Unlock()

	if !e.activateSessionWithPrincipalGuarded(username, accountID, principalID, role, grantRev, sessionToken, out.CSRF, false, &myOpGen) {
		if dpapi != nil && wroteSession {
			e.rollbackOwnedSessionWrite(dpapi, myWriteSeq)
		}
		return context.Canceled
	}
	return nil
}

func (e *desktopCommsEngine) rollbackOwnedSessionWrite(dpapi *dpapiSessionStore, writeSeq uint64) {
	if dpapi == nil || writeSeq == 0 {
		return
	}
	e.dpapiMu.Lock()
	if e.persistWriteSeq == writeSeq {
		_ = e.clearDPAPISessionLocked(dpapi)
	}
	e.dpapiMu.Unlock()
}

func (e *desktopCommsEngine) activateSession(username, sessionToken, csrfToken string) {
	e.activateSessionWithPrincipalGuarded(username, "default", "owner", "owner", 0, sessionToken, csrfToken, false, nil)
}

func (e *desktopCommsEngine) activateSessionWithPause(username, sessionToken, csrfToken string, paused bool) {
	e.activateSessionWithPrincipalGuarded(username, "default", "owner", "owner", 0, sessionToken, csrfToken, paused, nil)
}

func (e *desktopCommsEngine) activateSessionWithPauseGuarded(username, sessionToken, csrfToken string, paused bool, expectedOpGen *uint64) bool {
	return e.activateSessionWithPrincipalGuarded(username, "default", "owner", "owner", 0, sessionToken, csrfToken, paused, expectedOpGen)
}

func (e *desktopCommsEngine) activateSessionWithPrincipalGuarded(username, accountID, principalID, role string, grantRev uint64, sessionToken, csrfToken string, paused bool, expectedOpGen *uint64) bool {
	if !e.stopSessionWorkersIfOpGen(expectedOpGen) {
		return false
	}

	e.mu.Lock()
	if e.closed || (expectedOpGen != nil && e.authOpGen != *expectedOpGen) {
		e.mu.Unlock()
		return false
	}
	var callToClose *activeCallSession
	normRole := normalizeCorePrincipalRole(role, principalID, true)
	normAccount := firstNonEmpty(accountID, "default")
	normPrincipal := firstNonEmpty(principalID, func() string {
		if normRole == "owner" {
			return "owner"
		}
		return username
	}())
	newIdentKey := strings.ToLower(strings.TrimSpace(e.origin)) + "|" + normAccount + "|" + normPrincipal + "|" + username
	if e.lastAuthIdentity != "" && e.lastAuthIdentity != newIdentKey {
		if e.activeCall != nil && e.activeCall.Source != "local" {
			callToClose = e.activeCall
			e.activeCall = nil
		}
		e.smsJournal = make(map[string]*smsJournalEntry)
		e.smsJournalOrder = nil
		e.answeredCalls = make(map[string]bool)
	}
	e.lastAuthIdentity = newIdentKey
	e.linesClearLocked()
	e.lastSnapshotAt = time.Time{}
	e.lastRefreshAt = time.Time{}
	e.lastRefreshErr = ""
	e.lastSnapshotID = 0
	e.username = username
	e.accountID = normAccount
	e.principalID = normPrincipal
	e.role = normRole
	e.grantRevision = grantRev
	e.projection = ""
	e.sessionToken = sessionToken
	e.csrfToken = csrfToken
	e.authenticated = true
	e.streamPaused = paused
	e.authSessionGen++
	e.sessionExpired = false
	e.statusBanner = ""
	if paused {
		e.wsState = "paused"
	} else {
		e.wsState = "connecting"
	}
	e.seededMessages = false
	e.seededDeltaMessages = false
	e.messageBaselineAt = time.Time{}
	e.seenMessageIDs = make(map[string]struct{})
	e.seenMessageOrder = nil
	e.seenIncomingCalls = make(map[string]struct{})
	e.unreadSMSCount = 0
	e.wssReconnects = 0

	sessCtx, sessCancel := context.WithCancel(e.ctx)
	e.sessionCtx = sessCtx
	e.sessionCancel = sessCancel
	e.sessionWG = &sync.WaitGroup{}
	ident := e.currentSessionIdentityLocked()

	var wsCtx context.Context
	var wsDone chan struct{}
	if !paused {
		var wsCancel context.CancelFunc
		wsCtx, wsCancel = context.WithCancel(sessCtx)
		wsDone = make(chan struct{})
		e.wsCancel = wsCancel
		e.wsDone = wsDone
	}
	scope := e.coreScopeLocked()
	onAuth := e.onCoreAuthChange
	e.mu.Unlock()

	if callToClose != nil && callToClose.Media != nil {
		_ = callToClose.Media.Close()
	}
	if onAuth != nil {
		onAuth(scope)
	}
	e.emitChange()
	if !paused {
		go e.runBrowserWSLoop(wsCtx, wsDone, ident)
	}
	return true
}

func (e *desktopCommsEngine) SetStreamPaused(paused bool) {
	e.mu.Lock()
	if !e.authenticated || e.streamPaused == paused {
		e.mu.Unlock()
		return
	}
	sessGen := e.authSessionGen
	e.streamPaused = paused
	if paused {
		e.wsState = "paused"
	} else {
		e.wsState = "connecting"
	}
	rec := e.buildDPAPIRecordLocked()
	e.mu.Unlock()

	if rec.Remember {
		e.dpapiMu.Lock()
		dpapi := e.getDPAPI()
		e.mu.Lock()
		stillSame := !e.closed && e.authenticated && e.authSessionGen == sessGen
		e.mu.Unlock()
		if stillSame {
			if dpapi == nil {
				e.mu.Lock()
				if e.authenticated && e.authSessionGen == sessGen {
					e.rememberSession = false
					e.persistWarning = "DPAPI 持久化存储不可用，无法更新实时流暂停状态"
				}
				e.mu.Unlock()
			} else if err := dpapi.Save(rec); err != nil {
				e.mu.Lock()
				if e.authenticated && e.authSessionGen == sessGen {
					e.persistWarning = fmt.Sprintf("DPAPI 更新实时流暂停状态失败：%v", err)
				}
				e.mu.Unlock()
			} else {
				e.sessionCleanupPending = false
				e.persistWriteSeq++
				pauseWriteSeq := e.persistWriteSeq
				e.mu.Lock()
				staleAfterWrite := e.closed || !e.authenticated || e.authSessionGen != sessGen
				e.mu.Unlock()
				if staleAfterWrite && e.persistWriteSeq == pauseWriteSeq {
					_ = e.clearDPAPISessionLocked(dpapi)
				}
			}
		}
		e.dpapiMu.Unlock()
	}

	if paused {
		e.stopWS()
		e.emitChange()
		return
	}
	e.stopWS()
	e.mu.Lock()
	if !e.authenticated || e.streamPaused || e.closed {
		e.mu.Unlock()
		return
	}
	baseCtx := e.sessionCtx
	if baseCtx == nil {
		baseCtx = e.ctx
	}
	wsCtx, wsCancel := context.WithCancel(baseCtx)
	wsDone := make(chan struct{})
	e.wsCancel = wsCancel
	e.wsDone = wsDone
	e.wsState = "connecting"
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	e.emitChange()
	go e.runBrowserWSLoop(wsCtx, wsDone, ident)
	e.triggerDeltaRefreshFor(ident)
}

// ForgetSavedLogin clears all persisted DPAPI session tokens, endpoint overrides,
// and user-approved TOFU certificate pins (matching Android's Forget Login).
func (e *desktopCommsEngine) ForgetSavedLogin(ctx context.Context) error {
	completed, logoutErr := e.logoutGuarded(ctx)
	if !completed {
		return context.Canceled
	}
	e.dpapiMu.Lock()
	e.mu.Lock()
	if e.authenticated {
		e.mu.Unlock()
		e.dpapiMu.Unlock()
		return context.Canceled
	}
	e.authOpGen++
	e.trustedPins = make(map[string]string)
	e.operatorOverride = false
	e.rememberSession = false
	e.mu.Unlock()

	var cleanupErrs []error
	if logoutErr != nil {
		cleanupErrs = append(cleanupErrs, logoutErr)
	}
	if dpapi := e.getDPAPI(); dpapi != nil {
		if err := e.clearDPAPISessionLocked(dpapi); err != nil && logoutErr == nil {
			cleanupErrs = append(cleanupErrs, err)
		}
		if err := dpapi.ClearTrustWithError(); err != nil {
			cleanupErrs = append(cleanupErrs, err)
		}
	}
	combinedErr := errors.Join(cleanupErrs...)
	e.mu.Lock()
	if combinedErr != nil {
		e.persistWarning = "清除本地 DPAPI 登录凭证或证书指纹失败：" + combinedErr.Error()
		e.statusBanner = e.persistWarning
	} else {
		e.persistWarning = ""
	}
	e.mu.Unlock()
	e.dpapiMu.Unlock()
	e.emitChange()
	return combinedErr
}

func (e *desktopCommsEngine) Logout(ctx context.Context) error {
	_, err := e.logoutGuarded(ctx)
	return err
}

func (e *desktopCommsEngine) logoutGuarded(ctx context.Context) (bool, error) {
	e.mu.Lock()
	e.authOpGen++
	logoutOpGen := e.authOpGen
	restoreCancel := e.restoreCancel
	e.restoreCancel = nil
	baseURL := e.baseURL
	origin := e.origin
	client := e.httpClient
	tok := e.sessionToken
	csrf := e.csrfToken
	wasAuth := e.authenticated
	e.mu.Unlock()

	if restoreCancel != nil {
		restoreCancel()
	}
	if !e.stopSessionWorkersIfOpGen(&logoutOpGen) {
		return false, nil
	}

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

	return e.clearAuthStateGuarded(0, &logoutOpGen, false, "", true)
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

func (e *desktopCommsEngine) stopSessionWorkers() {
	_ = e.stopSessionWorkersIfOpGen(nil)
}

func (e *desktopCommsEngine) stopSessionWorkersIfOpGen(expectedOpGen *uint64) bool {
	e.mu.Lock()
	if expectedOpGen != nil && (e.closed || e.authOpGen != *expectedOpGen) {
		e.mu.Unlock()
		return false
	}
	wsCancel := e.wsCancel
	wsDone := e.wsDone
	e.wsCancel = nil
	e.wsDone = nil
	sessCancel := e.sessionCancel
	sessWG := e.sessionWG
	e.sessionCancel = nil
	e.sessionCtx = nil
	e.sessionWG = nil
	e.mu.Unlock()
	if wsCancel != nil {
		wsCancel()
	}
	if sessCancel != nil {
		sessCancel()
	}
	if wsDone != nil {
		select {
		case <-wsDone:
		case <-time.After(2 * time.Second):
		}
	}
	if sessWG != nil {
		done := make(chan struct{})
		go func() {
			sessWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return true
}

func (e *desktopCommsEngine) clearAuthState(expired bool, banner string) {
	_, _ = e.clearAuthStateGuarded(0, nil, expired, banner, false)
}

func (e *desktopCommsEngine) clearAuthStateForGen(expectedSessionGen uint64, expired bool, banner string) bool {
	cleared, _ := e.clearAuthStateGuarded(expectedSessionGen, nil, expired, banner, false)
	return cleared
}

func (e *desktopCommsEngine) clearAuthStateGuarded(expectedSessionGen uint64, expectedOpGen *uint64, expired bool, banner string, explicitLogout bool) (bool, error) {
	e.dpapiMu.Lock()
	dpapi := e.getDPAPI()

	e.mu.Lock()
	if expectedSessionGen != 0 && (!e.authenticated || e.authSessionGen != expectedSessionGen) {
		e.mu.Unlock()
		e.dpapiMu.Unlock()
		return false, nil
	}
	if expectedOpGen != nil && (e.closed || e.authOpGen != *expectedOpGen) {
		e.mu.Unlock()
		e.dpapiMu.Unlock()
		return false, nil
	}
	wsCancel := e.wsCancel
	e.wsCancel = nil
	sessCancel := e.sessionCancel
	e.sessionCancel = nil
	var call *activeCallSession
	if e.activeCall != nil && e.activeCall.Source != "local" {
		call = e.activeCall
		e.activeCall = nil
	}
	prevOwner := desktopCoreOwnerKey(e.baseURL, e.accountID, e.principalID, e.role, e.username)
	e.authenticated = false
	e.streamPaused = false
	e.rememberSession = false
	e.persistWarning = ""
	e.authOpGen++
	e.authSessionGen++
	committedGen := e.authSessionGen
	e.sessionToken = ""
	e.csrfToken = ""
	e.username = ""
	e.accountID = ""
	e.principalID = ""
	e.role = ""
	e.grantRevision = 0
	e.projection = ""
	e.sessionExpired = expired
	e.statusBanner = banner
	e.lastSnapshotAt = time.Time{}
	e.lastRefreshAt = time.Time{}
	e.lastRefreshErr = ""
	e.lastSnapshotID = 0
	if !expired {
		e.lastAuthIdentity = ""
		e.smsJournal = make(map[string]*smsJournalEntry)
		e.smsJournalOrder = nil
		e.answeredCalls = make(map[string]bool)
	}
	if expired {
		e.wsState = "expired"
	} else {
		e.wsState = "disconnected"
	}
	e.linesClearLocked()
	onAuth := e.onCoreAuthChange
	afterLocksHook := e.testAfterClearAuthLocks
	e.mu.Unlock()

	clearErr := e.clearDPAPISessionLocked(dpapi)
	if clearErr != nil {
		e.mu.Lock()
		e.persistWarning = "清理本地 DPAPI 会话文件失败：" + clearErr.Error()
		if e.statusBanner == "" {
			e.statusBanner = e.persistWarning
		}
		e.mu.Unlock()
	}
	e.dpapiMu.Unlock()

	if afterLocksHook != nil {
		afterLocksHook()
	}
	if wsCancel != nil {
		wsCancel()
	}
	if sessCancel != nil {
		sessCancel()
	}
	if call != nil && call.Media != nil {
		_ = call.Media.Close()
	}
	if onAuth != nil {
		onAuth(coreNotifyScope{
			AuthSessionGen:   committedGen,
			PreviousOwnerKey: prevOwner,
			ExplicitLogout:   explicitLogout,
		})
	}
	e.emitChange()
	return true, clearErr
}

func (e *desktopCommsEngine) linesClearLocked() {
	e.lineProjections = nil
	e.hostedLineMeta = make(map[string]hostedLineMetadata)
	e.coreMessageOrigins = make(map[string]string)
	e.catalog = linecatalog.Snapshot{}
	e.agents = nil
	e.cellularCalls = nil
	e.hostedCalls = nil
	e.voiceRoutes = nil
	e.vowifiStatuses = make(map[string]vowifiipc.Snapshot)
	e.devices = nil
	e.confirmedRemovedCards = nil
	e.messages = nil
	e.serverConversations = nil
	e.convoNextBefore = make(map[string]string)
	e.calls = nil
	e.convsHydratedBefore = time.Time{}
	e.callsHydratedBefore = time.Time{}
	e.callsPageTruncated = false
	e.oldestCallStartedAt = time.Time{}
	e.appliedMessagesSeq = 0
	e.appliedServerConvsSeq = 0
	e.appliedCallsRefreshSeq = 0
	e.deltaRefreshPending = false
	e.seededMessages = false
	e.seededDeltaMessages = false
	e.messageBaselineAt = time.Time{}
	e.seenMessageIDs = make(map[string]struct{})
	e.seenMessageOrder = nil
	e.seenIncomingCalls = make(map[string]struct{})
	e.unreadSMSCount = 0
}

func (e *desktopCommsEngine) handleAuthExpired() {
	e.handleAuthExpiredForGen(0)
}

func (e *desktopCommsEngine) handleAuthExpiredForGen(gen uint64) {
	_ = e.clearAuthStateForGen(gen, true, "Session expired — sign in again")
}

// --- Core HTTP Helpers ---

func (e *desktopCommsEngine) doCoreJSON(ctx context.Context, method, path string, reqBody any, respOut any, extraHeaders map[string]string) error {
	_, err := e.doCoreJSONWithHeaders(ctx, method, path, reqBody, respOut, extraHeaders)
	return err
}

func (e *desktopCommsEngine) doCoreJSONWithHeaders(ctx context.Context, method, path string, reqBody any, respOut any, extraHeaders map[string]string) (http.Header, error) {
	e.mu.Lock()
	ident := e.currentSessionIdentityLocked()
	e.mu.Unlock()
	return e.doCoreJSONForSession(ctx, ident, method, path, reqBody, respOut, extraHeaders)
}

func (e *desktopCommsEngine) doCoreJSONForSession(ctx context.Context, ident commsSessionIdentity, method, path string, reqBody any, respOut any, extraHeaders map[string]string) (http.Header, error) {
	ctx, cancel := withCoreFallbackTimeout(ctx)
	defer cancel()

	if !ident.valid || ident.baseURL == "" || ident.client == nil || ident.token == "" {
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
	req, err := http.NewRequestWithContext(ctx, method, ident.baseURL+path, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Origin", ident.origin)
	req.Header.Set("Cookie", "mdd_session="+ident.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead && ident.csrf != "" {
		req.Header.Set("X-MDD-CSRF-Token", ident.csrf)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := ident.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		e.handleAuthExpiredForGen(ident.gen)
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
	return parseStructuredCoreAPIError(status, raw)
}
