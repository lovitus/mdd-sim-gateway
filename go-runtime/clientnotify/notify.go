// Package clientnotify implements client-local outbound notification delivery
// for Telegram Bot API and SMTP Email (Implicit TLS 465 and fail-closed
// STARTTLS 587) with optional clientproxy (embedded sing-box) egress routing
// and custom host DNS resolution for mobile environments without /etc/resolv.conf.
package clientnotify

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/netip"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	xproxy "golang.org/x/net/proxy"
)

const (
	ChannelTelegram = "telegram"
	ChannelEmail    = "email"

	SecurityAuto     = "auto"
	SecurityTLS      = "tls"
	SecuritySTARTTLS = "starttls"

	defaultTimeout         = 15 * time.Second
	minTimeout             = 3 * time.Second
	maxTimeout             = 30 * time.Second
	defaultTelegramAPIBase = "https://api.telegram.org"
	maxTelegramRunes       = 4096
	maxResponseBytes       = 32 << 10
)

type TelegramConfig struct {
	BotToken string `json:"bot_token"`
	ChatID   string `json:"chat_id"`
}

type EmailConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Security string `json:"security,omitempty"` // "auto" | "tls" | "starttls"
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	From     string `json:"from,omitempty"`
	To       string `json:"to"`
}

type DeliverRequest struct {
	Channel      string               `json:"channel"` // "telegram" | "email"
	Title        string               `json:"title,omitempty"`
	Body         string               `json:"body"`
	Telegram     *TelegramConfig      `json:"telegram,omitempty"`
	Email        *EmailConfig         `json:"email,omitempty"`
	ProxyProfile *clientproxy.Profile `json:"proxy_profile,omitempty"`
	DnsServers   []string             `json:"dns_servers,omitempty"`
	TimeoutSec   int                  `json:"timeout_sec,omitempty"`
}

type DeliverResult struct {
	OK         bool   `json:"ok"`
	Channel    string `json:"channel"`
	Code       string `json:"code"`
	HTTPStatus int    `json:"http_status,omitempty"`
	LatencyMS  int64  `json:"latency_ms,omitempty"`
	Error      string `json:"error,omitempty"`
}

type DeliverOptions struct {
	HostResolver            clientproxy.HostResolveFunc
	TelegramAPIBase         string
	AllowInsecureTLSForTest bool
}

type dialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Deliver sends one outbound notification over Telegram or SMTP Email.
// Credentials and BotTokens are always scrubbed from returned errors.
func Deliver(ctx context.Context, req DeliverRequest, opts DeliverOptions) DeliverResult {
	started := time.Now()
	channel := strings.ToLower(strings.TrimSpace(req.Channel))
	finish := func(res DeliverResult) DeliverResult {
		res.Channel = channel
		res.LatencyMS = time.Since(started).Milliseconds()
		if res.LatencyMS < 1 {
			res.LatencyMS = 1
		}
		return res
	}

	if ctx == nil {
		ctx = context.Background()
	}
	timeout := defaultTimeout
	if req.TimeoutSec > 0 {
		timeout = time.Duration(req.TimeoutSec) * time.Second
		if timeout < minTimeout {
			timeout = minTimeout
		}
		if timeout > maxTimeout {
			timeout = maxTimeout
		}
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	switch channel {
	case ChannelTelegram:
		if req.Telegram == nil {
			return finish(DeliverResult{Code: "telegram_config_missing", Error: "Telegram configuration is required"})
		}
		if err := validateTelegram(*req.Telegram); err != nil {
			return finish(DeliverResult{Code: "telegram_config_invalid", Error: err.Error()})
		}
		dialFn, cleanup, err := buildDialer(opCtx, req.ProxyProfile, opts.HostResolver)
		if err != nil {
			return finish(DeliverResult{Code: "proxy_connect_failed", Error: err.Error()})
		}
		defer cleanup()
		return finish(deliverTelegram(opCtx, dialFn, *req.Telegram, req.Title, req.Body, opts))

	case ChannelEmail:
		if req.Email == nil {
			return finish(DeliverResult{Code: "email_config_missing", Error: "SMTP Email configuration is required"})
		}
		normalized, fromAddr, recipients, err := validateEmail(*req.Email)
		if err != nil {
			return finish(DeliverResult{Code: "email_config_invalid", Error: err.Error()})
		}
		dialFn, cleanup, err := buildDialer(opCtx, req.ProxyProfile, opts.HostResolver)
		if err != nil {
			return finish(DeliverResult{Code: "proxy_connect_failed", Error: err.Error()})
		}
		defer cleanup()
		return finish(deliverEmail(opCtx, dialFn, normalized, fromAddr, recipients, req.Title, req.Body, opts))

	default:
		return finish(DeliverResult{Code: "unsupported_channel", Error: "Unsupported notification channel: " + channel})
	}
}

func buildDialer(ctx context.Context, profile *clientproxy.Profile, resolver clientproxy.HostResolveFunc) (dialContextFunc, func(), error) {
	if profile != nil {
		prof := profile.Normalized()
		if err := prof.Validate(); err != nil {
			return nil, func() {}, fmt.Errorf("invalid proxy profile: %w", err)
		}
		br, err := clientproxy.StartBridge(ctx, prof, clientproxy.BridgeOptions{
			HostResolver:   resolver,
			ConnectTimeout: 10 * time.Second,
		})
		if err != nil {
			return nil, func() {}, fmt.Errorf("proxy bridge startup failed: %w", err)
		}
		parsed, err := url.Parse(br.ProxyURL())
		if err != nil {
			_ = br.Close()
			return nil, func() {}, fmt.Errorf("proxy URL invalid: %w", err)
		}
		d, err := xproxy.FromURL(parsed, &net.Dialer{Timeout: 10 * time.Second})
		if err != nil {
			_ = br.Close()
			return nil, func() {}, fmt.Errorf("SOCKS5 dialer init failed: %w", err)
		}
		dialFn := func(dctx context.Context, network, addr string) (net.Conn, error) {
			if cd, ok := d.(xproxy.ContextDialer); ok {
				return cd.DialContext(dctx, network, addr)
			}
			return d.Dial(network, addr)
		}
		return dialFn, func() { _ = br.Close() }, nil
	}

	dialFn := func(dctx context.Context, network, addr string) (net.Conn, error) {
		return dialDirectWithResolver(dctx, resolver, network, addr)
	}
	return dialFn, func() {}, nil
}

func dialDirectWithResolver(ctx context.Context, resolver clientproxy.HostResolveFunc, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second}
	if resolver == nil {
		return d.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return d.DialContext(ctx, network, addr)
	}
	if _, parseErr := netip.ParseAddr(host); parseErr == nil {
		return d.DialContext(ctx, network, addr)
	}
	ips, err := resolver(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("DNS lookup failed for %s: %w", host, err)
	}
	var lastErr error
	for _, rawIP := range ips {
		ip := rawIP.Unmap()
		if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		conn, dialErr := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no usable IP addresses resolved for %s", host)
}

func validateTelegram(cfg TelegramConfig) error {
	tok := strings.TrimSpace(cfg.BotToken)
	chat := strings.TrimSpace(cfg.ChatID)
	if tok == "" || chat == "" {
		return errors.New("Telegram Bot Token and Chat ID are required")
	}
	if len(tok) > 512 || len(chat) > 256 || hasControl(tok) || hasControl(chat) {
		return errors.New("Telegram Bot Token or Chat ID contains invalid characters")
	}
	return nil
}

func deliverTelegram(ctx context.Context, dialFn dialContextFunc, cfg TelegramConfig, title, body string, opts DeliverOptions) DeliverResult {
	token := strings.TrimSpace(cfg.BotToken)
	chatID := strings.TrimSpace(cfg.ChatID)
	text := formatTelegramText(title, body)

	payload, err := json.Marshal(map[string]any{
		"chat_id":                  chatID,
		"text":                     truncateRunes(text, maxTelegramRunes),
		"disable_web_page_preview": true,
	})
	if err != nil {
		return DeliverResult{Code: "telegram_payload_invalid", Error: "failed to encode Telegram payload"}
	}

	apiBase := strings.TrimRight(strings.TrimSpace(opts.TelegramAPIBase), "/")
	if apiBase == "" {
		apiBase = defaultTelegramAPIBase
	}
	endpoint := apiBase + "/bot" + url.PathEscape(token) + "/sendMessage"

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return DeliverResult{Code: "telegram_request_invalid", Error: redactSecret(err.Error(), token)}
	}
	httpReq.Header.Set("Content-Type", "application/json")

	transport := &http.Transport{
		DialContext:         dialFn,
		DisableKeepAlives:   true,
		ForceAttemptHTTP2:   false,
		TLSHandshakeTimeout: 10 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: opts.AllowInsecureTLSForTest,
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport}
	resp, err := client.Do(httpReq)
	if err != nil {
		return DeliverResult{Code: "telegram_connect_failed", Error: redactSecret(err.Error(), token)}
	}
	defer resp.Body.Close()

	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	var parsed struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
	}
	_ = json.Unmarshal(rawResp, &parsed)

	if resp.StatusCode == http.StatusOK && parsed.OK {
		return DeliverResult{OK: true, Code: "delivered", HTTPStatus: resp.StatusCode}
	}
	desc := strings.TrimSpace(parsed.Description)
	if desc == "" {
		desc = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return DeliverResult{
		OK:         false,
		Code:       "telegram_rejected",
		HTTPStatus: resp.StatusCode,
		Error:      redactSecret(desc, token),
	}
}

func formatTelegramText(title, body string) string {
	t := strings.TrimSpace(title)
	b := strings.TrimSpace(body)
	switch {
	case t != "" && b != "":
		return t + "\n\n" + b
	case t != "":
		return t
	case b != "":
		return b
	default:
		return "MDD Notification"
	}
}

func validateEmail(cfg EmailConfig) (EmailConfig, string, []string, error) {
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Security = strings.ToLower(strings.TrimSpace(cfg.Security))
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.From = strings.TrimSpace(cfg.From)
	cfg.To = strings.TrimSpace(cfg.To)

	if cfg.Host == "" {
		return cfg, "", nil, errors.New("SMTP host is required")
	}
	if len(cfg.Host) > 255 || hasControl(cfg.Host) || strings.ContainsAny(cfg.Host, " \t") {
		return cfg, "", nil, errors.New("SMTP host is invalid")
	}
	switch cfg.Security {
	case "", SecurityAuto:
		cfg.Security = SecurityAuto
	case SecurityTLS, SecuritySTARTTLS:
	default:
		return cfg, "", nil, errors.New("SMTP security must be auto, tls, or starttls")
	}
	if cfg.Port <= 0 {
		if cfg.Security == SecuritySTARTTLS {
			cfg.Port = 587
		} else {
			cfg.Port = 465
		}
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return cfg, "", nil, errors.New("SMTP port must be between 1 and 65535")
	}
	if hasControl(cfg.Username) || hasControl(cfg.Password) {
		return cfg, "", nil, errors.New("SMTP credentials contain invalid control characters")
	}

	rawFrom := cfg.From
	if rawFrom == "" {
		rawFrom = cfg.Username
	}
	if rawFrom == "" {
		return cfg, "", nil, errors.New("SMTP From address (or Username email) is required")
	}
	if hasControl(rawFrom) {
		return cfg, "", nil, errors.New("SMTP From address contains invalid control characters")
	}
	parsedFrom, err := mail.ParseAddress(rawFrom)
	if err != nil || parsedFrom == nil || !isPlausibleEmail(parsedFrom.Address) {
		return cfg, "", nil, errors.New("SMTP From address is invalid")
	}

	if cfg.To == "" {
		return cfg, "", nil, errors.New("At least one recipient To address is required")
	}
	if hasControl(cfg.To) {
		return cfg, "", nil, errors.New("Recipient To address contains invalid control characters")
	}
	parts := strings.FieldsFunc(cfg.To, func(r rune) bool { return r == ',' || r == ';' })
	recipients := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		addr, err := mail.ParseAddress(p)
		if err != nil || addr == nil || !isPlausibleEmail(addr.Address) {
			return cfg, "", nil, fmt.Errorf("invalid recipient email address: %q", p)
		}
		key := strings.ToLower(addr.Address)
		if !seen[key] {
			seen[key] = true
			recipients = append(recipients, addr.Address)
		}
	}
	if len(recipients) == 0 || len(recipients) > 16 {
		return cfg, "", nil, errors.New("specify between 1 and 16 valid recipient email addresses")
	}
	return cfg, parsedFrom.Address, recipients, nil
}

func isPlausibleEmail(addr string) bool {
	if addr == "" || len(addr) > 254 || hasControl(addr) || strings.ContainsAny(addr, " \t") {
		return false
	}
	local, domain, ok := strings.Cut(addr, "@")
	return ok && local != "" && domain != "" && !strings.Contains(domain, "@")
}

func deliverEmail(ctx context.Context, dialFn dialContextFunc, cfg EmailConfig, fromAddr string, recipients []string, title, body string, opts DeliverOptions) DeliverResult {
	targetAddr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	rawConn, err := dialFn(ctx, "tcp", targetAddr)
	if err != nil {
		return DeliverResult{Code: "smtp_connect_failed", Error: redactSecret(err.Error(), cfg.Password)}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	}

	tlsCfg := &tls.Config{
		ServerName:         cfg.Host,
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: opts.AllowInsecureTLSForTest,
	}

	useImplicitTLS := cfg.Security == SecurityTLS || (cfg.Security == SecurityAuto && cfg.Port == 465)

	var client *smtp.Client
	if useImplicitTLS {
		tlsConn := tls.Client(rawConn, tlsCfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = rawConn.Close()
			return DeliverResult{Code: "smtp_tls_failed", Error: redactSecret(err.Error(), cfg.Password)}
		}
		client, err = smtp.NewClient(tlsConn, cfg.Host)
		if err != nil {
			_ = tlsConn.Close()
			return DeliverResult{Code: "smtp_handshake_failed", Error: redactSecret(err.Error(), cfg.Password)}
		}
	} else {
		client, err = smtp.NewClient(rawConn, cfg.Host)
		if err != nil {
			_ = rawConn.Close()
			return DeliverResult{Code: "smtp_handshake_failed", Error: redactSecret(err.Error(), cfg.Password)}
		}
		// Fail closed: never send SMTP credentials or message bodies over cleartext.
		if ok, _ := client.Extension("STARTTLS"); !ok {
			_ = client.Close()
			return DeliverResult{
				Code:  "smtp_starttls_unsupported",
				Error: "SMTP server does not advertise STARTTLS; refusing cleartext transmission",
			}
		}
		if err := client.StartTLS(tlsCfg); err != nil {
			_ = client.Close()
			return DeliverResult{Code: "smtp_starttls_failed", Error: redactSecret(err.Error(), cfg.Password)}
		}
	}
	defer func() { _ = client.Close() }()

	if cfg.Username != "" || cfg.Password != "" {
		_, mechs := client.Extension("AUTH")
		auth := selectSMTPAuth(mechs, cfg.Username, cfg.Password, cfg.Host)
		if err := client.Auth(auth); err != nil {
			return DeliverResult{Code: "smtp_auth_failed", Error: redactSecret(err.Error(), cfg.Password)}
		}
	}

	if err := client.Mail(fromAddr); err != nil {
		return DeliverResult{Code: "smtp_mail_failed", Error: redactSecret(err.Error(), cfg.Password)}
	}
	for _, rcpt := range recipients {
		if err := client.Rcpt(rcpt); err != nil {
			return DeliverResult{Code: "smtp_rcpt_failed", Error: redactSecret(err.Error(), cfg.Password)}
		}
	}
	w, err := client.Data()
	if err != nil {
		return DeliverResult{Code: "smtp_data_failed", Error: redactSecret(err.Error(), cfg.Password)}
	}
	msg := buildRFC5322Message(fromAddr, recipients, title, body)
	if _, err := w.Write(msg); err != nil {
		_ = w.Close()
		return DeliverResult{Code: "smtp_write_failed", Error: redactSecret(err.Error(), cfg.Password)}
	}
	if err := w.Close(); err != nil {
		return DeliverResult{Code: "smtp_commit_failed", Error: redactSecret(err.Error(), cfg.Password)}
	}
	_ = client.Quit()
	return DeliverResult{OK: true, Code: "delivered"}
}

func selectSMTPAuth(mechs, username, password, host string) smtp.Auth {
	upper := " " + strings.ToUpper(mechs) + " "
	if strings.Contains(upper, " LOGIN ") && !strings.Contains(upper, " PLAIN ") {
		return &loginAuth{username: username, password: password}
	}
	return smtp.PlainAuth("", username, password, host)
}

type loginAuth struct {
	username string
	password string
}

func (a *loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, errors.New("unencrypted SMTP LOGIN connection refused")
	}
	return "LOGIN", nil, nil
}

func (a *loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	prompt := strings.ToLower(strings.TrimSpace(string(fromServer)))
	switch {
	case strings.Contains(prompt, "username") || strings.Contains(prompt, "user"):
		return []byte(a.username), nil
	case strings.Contains(prompt, "password") || strings.Contains(prompt, "pass"):
		return []byte(a.password), nil
	default:
		return nil, fmt.Errorf("unexpected SMTP LOGIN challenge: %q", prompt)
	}
}

func buildRFC5322Message(fromAddr string, recipients []string, title, body string) []byte {
	subject := sanitizeHeaderValue(title)
	if subject == "" {
		subject = "MDD Notification"
	}
	encodedSubject := mime.BEncoding.Encode("UTF-8", subject)
	msgID := generateMessageID(fromAddr)
	if strings.TrimSpace(body) == "" {
		body = subject
	}
	encodedBody := wrapBase64(base64.StdEncoding.EncodeToString([]byte(body)), 76)

	var b strings.Builder
	b.WriteString("From: <" + fromAddr + ">\r\n")
	formattedTo := make([]string, len(recipients))
	for i, r := range recipients {
		formattedTo[i] = "<" + r + ">"
	}
	b.WriteString("To: " + strings.Join(formattedTo, ", ") + "\r\n")
	b.WriteString("Subject: " + encodedSubject + "\r\n")
	b.WriteString("Date: " + time.Now().UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: " + msgID + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	b.WriteString(encodedBody)
	if !strings.HasSuffix(encodedBody, "\r\n") {
		b.WriteString("\r\n")
	}
	return []byte(b.String())
}

func generateMessageID(fromAddr string) string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	domain := "mdd.local"
	if _, d, ok := strings.Cut(fromAddr, "@"); ok && d != "" && !hasControl(d) {
		domain = d
	}
	return fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), hex.EncodeToString(rnd[:]), domain)
}

func sanitizeHeaderValue(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func wrapBase64(encoded string, width int) string {
	if len(encoded) <= width {
		return encoded + "\r\n"
	}
	var b strings.Builder
	b.Grow(len(encoded) + (len(encoded)/width+1)*2)
	for i := 0; i < len(encoded); i += width {
		end := i + width
		if end > len(encoded) {
			end = len(encoded)
		}
		b.WriteString(encoded[i:end])
		b.WriteString("\r\n")
	}
	return b.String()
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func redactSecret(msg, secret string) string {
	if secret == "" {
		return msg
	}
	out := strings.ReplaceAll(msg, secret, "[REDACTED]")
	if escaped := url.PathEscape(secret); escaped != "" && escaped != secret {
		out = strings.ReplaceAll(out, escaped, "[REDACTED]")
	}
	return out
}
