package clientnotify

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
)

func selfSignedCertForTest(t *testing.T, dnsNames ...string) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     append([]string{"localhost"}, dnsNames...),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

type fakeSMTPServer struct {
	ln            net.Listener
	cert          tls.Certificate
	implicitTLS   bool
	allowSTARTTLS bool
	authMode      string // "PLAIN" | "LOGIN"
	wantUser      string
	wantPass      string

	mu             sync.Mutex
	sawAuth        bool
	sawCredentials bool
	mailFrom       string
	rcptTo         []string
	rawData        string
}

func startFakeSMTP(t *testing.T, implicitTLS, allowSTARTTLS bool, authMode, user, pass string) *fakeSMTPServer {
	t.Helper()
	cert := selfSignedCertForTest(t, "smtp.test.local")
	var ln net.Listener
	var err error
	if implicitTLS {
		ln, err = tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	} else {
		ln, err = net.Listen("tcp4", "127.0.0.1:0")
	}
	if err != nil {
		t.Fatal(err)
	}
	srv := &fakeSMTPServer{
		ln:            ln,
		cert:          cert,
		implicitTLS:   implicitTLS,
		allowSTARTTLS: allowSTARTTLS,
		authMode:      authMode,
		wantUser:      user,
		wantPass:      pass,
	}
	go srv.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return srv
}

func (s *fakeSMTPServer) port() int {
	return s.ln.Addr().(*net.TCPAddr).Port
}

func (s *fakeSMTPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *fakeSMTPServer) handleConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	writeLine := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
	writeLine("220 smtp.test.local ESMTP ready")

	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		upper := strings.ToUpper(cmd)
		switch {
		case strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO"):
			writeLine("250-smtp.test.local")
			if !s.implicitTLS && s.allowSTARTTLS {
				writeLine("250-STARTTLS")
			}
			writeLine("250 AUTH " + s.authMode)
		case upper == "STARTTLS":
			if !s.allowSTARTTLS {
				writeLine("502 STARTTLS unavailable")
				continue
			}
			writeLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{s.cert}})
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			r = bufio.NewReader(conn)
		case strings.HasPrefix(upper, "AUTH PLAIN"):
			s.mu.Lock()
			s.sawCredentials = true
			s.mu.Unlock()
			parts := strings.Fields(cmd)
			var raw []byte
			if len(parts) >= 3 {
				raw, _ = base64.StdEncoding.DecodeString(parts[2])
			} else {
				writeLine("334 ")
				resp, _ := r.ReadString('\n')
				raw, _ = base64.StdEncoding.DecodeString(strings.TrimSpace(resp))
			}
			fields := strings.Split(string(raw), "\x00")
			if len(fields) == 3 && fields[1] == s.wantUser && fields[2] == s.wantPass {
				s.mu.Lock()
				s.sawAuth = true
				s.mu.Unlock()
				writeLine("235 Authentication successful")
			} else {
				writeLine("535 Authentication failed")
			}
		case strings.HasPrefix(upper, "AUTH LOGIN"):
			s.mu.Lock()
			s.sawCredentials = true
			s.mu.Unlock()
			writeLine("334 " + base64.StdEncoding.EncodeToString([]byte("Username:")))
			uLine, err := r.ReadString('\n')
			if err != nil {
				return
			}
			uBytes, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(uLine))
			writeLine("334 " + base64.StdEncoding.EncodeToString([]byte("Password:")))
			pLine, err := r.ReadString('\n')
			if err != nil {
				return
			}
			pBytes, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(pLine))
			if string(uBytes) == s.wantUser && string(pBytes) == s.wantPass {
				s.mu.Lock()
				s.sawAuth = true
				s.mu.Unlock()
				writeLine("235 Authentication successful")
			} else {
				writeLine("535 Authentication failed")
			}
		case strings.HasPrefix(upper, "MAIL FROM:"):
			s.mu.Lock()
			s.mailFrom = strings.TrimSpace(cmd[len("MAIL FROM:"):])
			s.mu.Unlock()
			writeLine("250 OK")
		case strings.HasPrefix(upper, "RCPT TO:"):
			s.mu.Lock()
			s.rcptTo = append(s.rcptTo, strings.TrimSpace(cmd[len("RCPT TO:"):]))
			s.mu.Unlock()
			writeLine("250 OK")
		case upper == "DATA":
			writeLine("354 Start mail input")
			var data strings.Builder
			for {
				dl, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimRight(dl, "\r\n") == "." {
					break
				}
				data.WriteString(dl)
			}
			s.mu.Lock()
			s.rawData = data.String()
			s.mu.Unlock()
			writeLine("250 Queued")
		case upper == "QUIT":
			writeLine("221 Bye")
			return
		default:
			writeLine("250 OK")
		}
	}
}

// startTinySOCKS5Proxy relays TCP CONNECT to a fixed target address while
// recording the requested destination hostname (verifying domain ATYP=0x03).
func startTinySOCKS5Proxy(t *testing.T, forwardTo string) (int, *atomic.Value) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var lastHost atomic.Value
	lastHost.Store("")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var hdr [2]byte
				if _, err := io.ReadFull(conn, hdr[:]); err != nil {
					return
				}
				methods := make([]byte, hdr[1])
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00}) // no auth
				var req [4]byte
				if _, err := io.ReadFull(conn, req[:]); err != nil {
					return
				}
				var reqHost string
				switch req[3] {
				case 0x01:
					var ip [4]byte
					_, _ = io.ReadFull(conn, ip[:])
					reqHost = net.IP(ip[:]).String()
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(conn, l[:])
					dom := make([]byte, l[0])
					_, _ = io.ReadFull(conn, dom)
					reqHost = string(dom)
				default:
					return
				}
				var portBuf [2]byte
				_, _ = io.ReadFull(conn, portBuf[:])
				_ = binary.BigEndian.Uint16(portBuf[:])
				lastHost.Store(reqHost)

				up, err := net.DialTimeout("tcp", forwardTo, 5*time.Second)
				if err != nil {
					_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				defer up.Close()
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
				go func() { _, _ = io.Copy(up, conn) }()
				_, _ = io.Copy(conn, up)
			}(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().(*net.TCPAddr).Port, &lastHost
}

func TestTelegramDeliveryRedactionAndProxyRoutingTable(t *testing.T) {
	const secretToken = "999888777:AAH-SUPER-SECRET-BOT-TOKEN"
	var gotText atomic.Value
	var gotChat atomic.Value
	var failMode atomic.Bool

	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/bot"+secretToken+"/sendMessage") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Not Found"}`))
			return
		}
		if failMode.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"ok":false,"description":"Unauthorized token ` + secretToken + `"}`))
			return
		}
		var body struct {
			ChatID string `json:"chat_id"`
			Text   string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotChat.Store(body.ChatID)
		gotText.Store(body.Text)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1}}`))
	}))
	defer ts.Close()

	// 1. Direct success with custom HostResolver (Android DNS bridge simulation)
	resolverHits := atomic.Int32{}
	customResolver := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		resolverHits.Add(1)
		if host == "tg.local.test" {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		return nil, errors.New("unexpected host")
	}
	_, tsPort, _ := net.SplitHostPort(strings.TrimPrefix(ts.URL, "https://"))
	res := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelTelegram,
		Title:   "新短信 · CTExcel UK",
		Body:    "验证码 123456",
		Telegram: &TelegramConfig{
			BotToken: secretToken,
			ChatID:   "-1001234567890",
		},
	}, DeliverOptions{
		HostResolver:            customResolver,
		TelegramAPIBase:         "https://tg.local.test:" + tsPort,
		AllowInsecureTLSForTest: true,
	})
	if !res.OK || res.Code != "delivered" || res.HTTPStatus != 200 {
		t.Fatalf("Direct Telegram failed: %+v", res)
	}
	if resolverHits.Load() == 0 {
		t.Fatal("expected Direct Telegram to use custom HostResolver")
	}
	if gotChat.Load() != "-1001234567890" || !strings.Contains(gotText.Load().(string), "123456") {
		t.Fatalf("unexpected Telegram payload chat=%v text=%v", gotChat.Load(), gotText.Load())
	}

	// 2. Rejected response must scrub BotToken from Error
	failMode.Store(true)
	rej := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelTelegram,
		Body:    "test",
		Telegram: &TelegramConfig{
			BotToken: secretToken,
			ChatID:   "123",
		},
	}, DeliverOptions{
		TelegramAPIBase:         ts.URL,
		AllowInsecureTLSForTest: true,
	})
	if rej.OK || rej.Code != "telegram_rejected" || strings.Contains(rej.Error, secretToken) {
		t.Fatalf("Telegram failure leaked token or wrong code: %+v", rej)
	}
	failMode.Store(false)

	// 3. Proxy-pool routing must pass target hostname through SOCKS5 without calling host DNS for target
	socksPort, lastProxyHost := startTinySOCKS5Proxy(t, strings.TrimPrefix(ts.URL, "https://"))
	hostDnsCalledForTarget := atomic.Bool{}
	proxied := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelTelegram,
		Title:   "Proxy Test",
		Body:    "via sing-box",
		Telegram: &TelegramConfig{
			BotToken: secretToken,
			ChatID:   "456",
		},
		ProxyProfile: &clientproxy.Profile{
			ID:     "test-socks",
			Name:   "Test SOCKS5",
			Type:   clientproxy.ProfileTypeSOCKS5,
			Server: "127.0.0.1",
			Port:   socksPort,
		},
	}, DeliverOptions{
		HostResolver: func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			if host == "api.telegram.blocked.test" {
				hostDnsCalledForTarget.Store(true)
			}
			return nil, errors.New("host DNS must not resolve proxied target")
		},
		TelegramAPIBase:         "https://api.telegram.blocked.test:" + tsPort,
		AllowInsecureTLSForTest: true,
	})
	if !proxied.OK || proxied.Code != "delivered" {
		t.Fatalf("Proxied Telegram failed: %+v", proxied)
	}
	if hostDnsCalledForTarget.Load() {
		t.Fatal("proxied Telegram leaked target hostname to host DNS resolver")
	}
	if got := lastProxyHost.Load().(string); got != "api.telegram.blocked.test" {
		t.Fatalf("expected proxy to receive domain ATYP=0x03 api.telegram.blocked.test, got %q", got)
	}
}

func TestSMTPEmailTLSSTARTTLSSecurityAndProxyTable(t *testing.T) {
	// 1. Implicit TLS (465-style) with AUTH PLAIN & UTF-8 Chinese subject/body
	tlsSrv := startFakeSMTP(t, true, false, "PLAIN", "sender@example.test", "super-smtp-secret")
	resTLS := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelEmail,
		Title:   "未接来电 · CTExcel UK",
		Body:    "主叫: +447700900123\n验证码: 889900",
		Email: &EmailConfig{
			Host:     "127.0.0.1",
			Port:     tlsSrv.port(),
			Security: SecurityTLS,
			Username: "sender@example.test",
			Password: "super-smtp-secret",
			To:       "alice@example.test, bob@example.test",
		},
	}, DeliverOptions{AllowInsecureTLSForTest: true})
	if !resTLS.OK || resTLS.Code != "delivered" {
		t.Fatalf("Implicit TLS SMTP failed: %+v", resTLS)
	}
	tlsSrv.mu.Lock()
	if !tlsSrv.sawAuth || len(tlsSrv.rcptTo) != 2 {
		t.Fatalf("expected PLAIN auth + 2 recipients, got auth=%v rcpt=%v", tlsSrv.sawAuth, tlsSrv.rcptTo)
	}
	rawTLS := tlsSrv.rawData
	tlsSrv.mu.Unlock()
	var dec mime.WordDecoder
	subjLine := ""
	for _, ln := range strings.Split(rawTLS, "\r\n") {
		if strings.HasPrefix(ln, "Subject: ") {
			subjLine = strings.TrimPrefix(ln, "Subject: ")
			break
		}
	}
	decodedSubj, err := dec.DecodeHeader(subjLine)
	if err != nil || decodedSubj != "未接来电 · CTExcel UK" {
		t.Fatalf("UTF-8 Subject mismatch: raw=%q decoded=%q err=%v", subjLine, decodedSubj, err)
	}
	_, b64Body, hasBody := strings.Cut(rawTLS, "\r\n\r\n")
	if !hasBody {
		t.Fatalf("missing MIME body separator in %q", rawTLS)
	}
	decodedBody, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(b64Body, "\r\n", ""))
	if err != nil || !strings.Contains(string(decodedBody), "889900") {
		t.Fatalf("UTF-8 Base64 body mismatch: %q err=%v", string(decodedBody), err)
	}

	// 2. STARTTLS (587-style) with AUTH LOGIN-only server
	starttlsSrv := startFakeSMTP(t, false, true, "LOGIN", "qq@example.test", "auth-code-123")
	resStartTLS := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelEmail,
		Title:   "STARTTLS Login Test",
		Body:    "Hello via AUTH LOGIN",
		Email: &EmailConfig{
			Host:     "127.0.0.1",
			Port:     starttlsSrv.port(),
			Security: SecuritySTARTTLS,
			Username: "qq@example.test",
			Password: "auth-code-123",
			From:     "qq@example.test",
			To:       "dest@example.test",
		},
	}, DeliverOptions{AllowInsecureTLSForTest: true})
	if !resStartTLS.OK || resStartTLS.Code != "delivered" {
		t.Fatalf("STARTTLS + AUTH LOGIN failed: %+v", resStartTLS)
	}
	starttlsSrv.mu.Lock()
	if !starttlsSrv.sawAuth {
		t.Fatal("expected AUTH LOGIN authentication to succeed")
	}
	starttlsSrv.mu.Unlock()

	// 3. Fail-closed: plaintext-only SMTP server without STARTTLS MUST be rejected with zero credentials sent
	plainSrv := startFakeSMTP(t, false, false, "PLAIN", "u@example.test", "secret-never-sent")
	resPlain := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelEmail,
		Title:   "Must Fail Closed",
		Body:    "Secret",
		Email: &EmailConfig{
			Host:     "127.0.0.1",
			Port:     plainSrv.port(),
			Security: SecuritySTARTTLS,
			Username: "u@example.test",
			Password: "secret-never-sent",
			To:       "dest@example.test",
		},
	}, DeliverOptions{AllowInsecureTLSForTest: true})
	if resPlain.OK || resPlain.Code != "smtp_starttls_unsupported" {
		t.Fatalf("expected fail-closed smtp_starttls_unsupported, got %+v", resPlain)
	}
	plainSrv.mu.Lock()
	if plainSrv.sawCredentials {
		t.Fatal("SMTP client sent credentials over plaintext without STARTTLS!")
	}
	plainSrv.mu.Unlock()

	// 4. Security boundary: CRLF header injection in To / From / Host must be rejected before connecting
	injCases := []EmailConfig{
		{Host: "smtp.example.test\r\nQUIT", Port: 465, From: "a@b.test", To: "c@d.test"},
		{Host: "smtp.example.test", Port: 465, From: "a@b.test\r\nBcc: evil@x.test", To: "c@d.test"},
		{Host: "smtp.example.test", Port: 465, From: "a@b.test", To: "c@d.test\r\nBcc: evil@x.test"},
	}
	for i, tc := range injCases {
		r := Deliver(context.Background(), DeliverRequest{Channel: ChannelEmail, Body: "hi", Email: &tc}, DeliverOptions{})
		if r.OK || r.Code != "email_config_invalid" {
			t.Fatalf("case %d: expected email_config_invalid on CRLF injection, got %+v", i, r)
		}
	}

	// 5. SMTP routed through clientproxy SOCKS5 profile
	socksPort, lastHost := startTinySOCKS5Proxy(t, tlsSrv.ln.Addr().String())
	resProxy := Deliver(context.Background(), DeliverRequest{
		Channel: ChannelEmail,
		Title:   "Proxied Email",
		Body:    "Over local proxy pool",
		Email: &EmailConfig{
			Host:     "smtp.test.local",
			Port:     465,
			Security: SecurityTLS,
			Username: "sender@example.test",
			Password: "super-smtp-secret",
			To:       "bob@example.test",
		},
		ProxyProfile: &clientproxy.Profile{
			ID:     "mail-socks",
			Name:   "Mail Proxy",
			Type:   clientproxy.ProfileTypeSOCKS5,
			Server: "127.0.0.1",
			Port:   socksPort,
		},
	}, DeliverOptions{AllowInsecureTLSForTest: true})
	if !resProxy.OK || resProxy.Code != "delivered" {
		t.Fatalf("Proxied SMTP failed: %+v", resProxy)
	}
	if got := lastHost.Load().(string); got != "smtp.test.local" {
		t.Fatalf("expected proxied SMTP domain smtp.test.local, got %q", got)
	}
}
