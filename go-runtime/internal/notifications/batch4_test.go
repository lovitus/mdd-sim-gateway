package notifications

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressstatus"
)

func TestPutConfigAcceptsIfMatchHeaderWithoutBodyExpectedRevision(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	handler, err := NewHandler(store, func() time.Time { return now }, func() {}, func() {})
	if err != nil {
		t.Fatal(err)
	}

	get := httptest.NewRecorder()
	handler.ServeHTTP(get, httptest.NewRequest(http.MethodGet, "/v1/notifications/config", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("GET status=%d", get.Code)
	}
	var view ConfigView
	if err := json.Unmarshal(get.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}

	payload := map[string]any{
		"timezone": "UTC",
		"webhook": map[string]any{
			"enabled": view.Webhook.Enabled, "events": view.Webhook.Events, "format": view.Webhook.Format,
			"method": view.Webhook.Method, "body_mode": view.Webhook.BodyMode, "tls_cert_sha256": view.Webhook.TLSCertSHA256,
		},
		"telegram": map[string]any{
			"enabled": view.Telegram.Enabled, "events": view.Telegram.Events,
			"proxy_mode": view.Telegram.ProxyMode, "proxy_country": view.Telegram.ProxyCountry,
		},
		"pushplus": map[string]any{
			"enabled": view.PushPlus.Enabled, "events": view.PushPlus.Events,
			"template": view.PushPlus.Template, "channel": view.PushPlus.Channel,
		},
	}
	wire, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPut, "/v1/notifications/config", bytes.NewReader(wire))
	req.Header.Set("If-Match", `"1"`)
	put := httptest.NewRecorder()
	handler.ServeHTTP(put, req)
	if put.Code != http.StatusOK {
		t.Fatalf("PUT with If-Match failed: status=%d body=%s", put.Code, put.Body.String())
	}
	if put.Header().Get("ETag") != `"2"` {
		t.Fatalf("ETag=%q want %q", put.Header().Get("ETag"), `"2"`)
	}
}

func TestFeishuSignatureAndDispatchWithLineFilter(t *testing.T) {
	fixedNow := time.Unix(1_700_000_123, 0).UTC()
	var gotBody map[string]any
	var gotIdempotency string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotIdempotency = r.Header.Get("Idempotency-Key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"StatusCode":0,"StatusMessage":"success"}`))
	}))
	defer server.Close()

	sender := HTTPSender{
		now: func() time.Time { return fixedNow },
		transportFactory: func(_, _, _ string, publicOnly bool) (*http.Transport, error) {
			if !publicOnly {
				t.Fatal("expected Feishu to require publicOnly transport")
			}
			base := server.Client().Transport.(*http.Transport).Clone()
			if base.TLSClientConfig != nil {
				base.TLSClientConfig.ServerName = "127.0.0.1"
			}
			base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			return base, nil
		},
	}

	cfg := DefaultConfig()
	cfg.Revision = 2
	cfg.Feishu = FeishuConfig{
		Enabled: true,
		Events:  defaultSubscriptions(),
		URL:     "https://open.feishu.cn/open-apis/bot/v2/hook/test-hook-token",
		Secret:  "feishu-hmac-secret",
		LineIDs: []string{"line-uk"},
	}
	cfg.Templates.IncomingSMS = &EventTemplate{
		Title:   "SMS on {{line_name}}",
		Content: "From {{from}}: {{text}}",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid Feishu config failed validation: %v", err)
	}

	// Line filter: line-other must NOT target feishu; line-uk MUST target feishu.
	otherTargets := cfg.TargetsForEvent(Event{Type: EventIncomingSMS, LineID: "line-other"})
	if len(otherTargets) != 0 {
		t.Fatalf("expected line-other to be filtered out, got %v", otherTargets)
	}
	ukTargets := cfg.TargetsForEvent(Event{Type: EventIncomingSMS, LineID: "line-uk"})
	if len(ukTargets) != 1 || ukTargets[0] != ChannelFeishu {
		t.Fatalf("expected line-uk to target feishu, got %v", ukTargets)
	}
	// Test event ignores per-line filter.
	testTargets := cfg.TargetsForEvent(Event{Type: EventTest})
	if len(testTargets) != 1 || testTargets[0] != ChannelFeishu {
		t.Fatalf("expected test event to target feishu, got %v", testTargets)
	}

	event := Event{
		SchemaVersion: SchemaVersion, EventID: "evt-feishu-1", SourceID: "src-1", Kind: KindEvent,
		Type: EventIncomingSMS, LineID: "line-uk", LineName: "UK O2", CardID: "8944100000000000001",
		Transport: "vowifi", Title: "Default Title", Text: "OTP {{iccid}} 123456", Peer: "+447700900001",
		OccurredAt: fixedNow, IntakeRevision: 2, Targets: []string{ChannelFeishu},
	}
	delivery := Delivery{
		SchemaVersion: SchemaVersion, DeliveryID: "del-feishu-1", EventID: event.EventID,
		Kind: KindEvent, EventType: event.Type, LineID: event.LineID, Channel: ChannelFeishu,
		ConfigRevision: 2, State: DeliverySending, Attempts: 1, NotBefore: fixedNow, CreatedAt: fixedNow, UpdatedAt: fixedNow,
	}

	outcome := sender.Send(context.Background(), delivery, event, cfg)
	if outcome.State != DeliveryDelivered || !outcome.Wrote {
		t.Fatalf("unexpected Feishu outcome: %+v", outcome)
	}
	if gotIdempotency != delivery.DeliveryID {
		t.Fatalf("Idempotency-Key=%q want %q", gotIdempotency, delivery.DeliveryID)
	}
	if gotBody["msg_type"] != "text" {
		t.Fatalf("unexpected msg_type: %+v", gotBody)
	}
	contentMap, _ := gotBody["content"].(map[string]any)
	renderedText, _ := contentMap["text"].(string)
	// Verify single-pass placeholder substitution (no double expansion of {{iccid}} inside SMS text).
	wantText := "SMS on UK O2\n\nFrom +447700900001: OTP {{iccid}} 123456"
	if renderedText != wantText {
		t.Fatalf("rendered text=%q want %q", renderedText, wantText)
	}
	// Verify HMAC signature matches Feishu contract.
	key := strconv.FormatInt(fixedNow.Unix(), 10) + "\nfeishu-hmac-secret"
	mac := hmac.New(sha256.New, []byte(key))
	wantSign := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if gotBody["timestamp"] != strconv.FormatInt(fixedNow.Unix(), 10) || gotBody["sign"] != wantSign {
		t.Fatalf("Feishu signature mismatch: got timestamp=%v sign=%v want sign=%s", gotBody["timestamp"], gotBody["sign"], wantSign)
	}
}

func TestWeComAndBarkDispatchAndClassifiers(t *testing.T) {
	fixedNow := time.Unix(1_700_000_200, 0).UTC()
	var lastPath string
	var lastBody map[string]any
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.RequestURI()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &lastBody)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/cgi-bin/webhook/send") {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":200,"message":"success"}`))
	}))
	defer server.Close()

	sender := HTTPSender{
		transportFactory: func(_, _, _ string, publicOnly bool) (*http.Transport, error) {
			if !publicOnly {
				t.Fatal("expected WeCom/Bark to require publicOnly transport")
			}
			base := server.Client().Transport.(*http.Transport).Clone()
			if base.TLSClientConfig != nil {
				base.TLSClientConfig.ServerName = "127.0.0.1"
			}
			base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			return base, nil
		},
	}

	cfg := DefaultConfig()
	cfg.Revision = 2
	cfg.WeCom = WeComConfig{
		Enabled: true, Events: defaultSubscriptions(),
		URL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=wecom-test-key",
	}
	cfg.Bark = BarkConfig{
		Enabled: true, Events: defaultSubscriptions(),
		URL: "https://api.day.app/bark-device-key", Group: "mdd", Level: "timeSensitive",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid WeCom/Bark config failed validation: %v", err)
	}

	event := Event{
		SchemaVersion: SchemaVersion, EventID: "evt-1", SourceID: "src-1", Kind: KindEvent,
		Type: EventIncomingCall, LineID: "line-1", LineName: "US Line", CardID: "89011234",
		Transport: "vowifi", Title: "Incoming Call", Peer: "+14155550100",
		OccurredAt: fixedNow, IntakeRevision: 2, Targets: []string{ChannelWeCom, ChannelBark},
	}

	wecomDelivery := Delivery{
		SchemaVersion: SchemaVersion, DeliveryID: "del-wecom-1", EventID: event.EventID,
		Kind: KindEvent, EventType: event.Type, LineID: event.LineID, Channel: ChannelWeCom,
		ConfigRevision: 2, State: DeliverySending, Attempts: 1, NotBefore: fixedNow, CreatedAt: fixedNow, UpdatedAt: fixedNow,
	}
	out := sender.Send(context.Background(), wecomDelivery, event, cfg)
	if out.State != DeliveryDelivered || lastPath != "/cgi-bin/webhook/send?key=wecom-test-key" || lastBody["msgtype"] != "text" {
		t.Fatalf("WeCom outcome=%+v path=%q body=%+v", out, lastPath, lastBody)
	}

	barkDelivery := wecomDelivery
	barkDelivery.DeliveryID, barkDelivery.Channel = "del-bark-1", ChannelBark
	out = sender.Send(context.Background(), barkDelivery, event, cfg)
	if out.State != DeliveryDelivered || lastPath != "/bark-device-key" || lastBody["group"] != "mdd" || lastBody["level"] != "timeSensitive" {
		t.Fatalf("Bark outcome=%+v path=%q body=%+v", out, lastPath, lastBody)
	}

	// Table-driven classifier checks for Feishu, WeCom, Bark.
	for _, tc := range []struct {
		name    string
		outcome Outcome
		want    string
	}{
		{"feishu code 0", classifyFeishuResponse(200, []byte(`{"code":0}`)), DeliveryDelivered},
		{"feishu status ok", classifyFeishuResponse(200, []byte(`{"status":"ok"}`)), DeliveryDelivered},
		{"feishu reject", classifyFeishuResponse(200, []byte(`{"code":19021}`)), DeliveryFailed},
		{"feishu unknown", classifyFeishuResponse(500, []byte(`bad`)), DeliveryUncertain},
		{"wecom ok", classifyWeComResponse(200, []byte(`{"errcode":0}`)), DeliveryDelivered},
		{"wecom reject", classifyWeComResponse(200, []byte(`{"errcode":93000}`)), DeliveryFailed},
		{"wecom unknown", classifyWeComResponse(200, []byte(`{}`)), DeliveryUncertain},
		{"bark ok", classifyBarkResponse(200, []byte(`{"code":200}`)), DeliveryDelivered},
		{"bark reject", classifyBarkResponse(400, []byte(`{"code":400}`)), DeliveryFailed},
		{"bark unknown", classifyBarkResponse(200, []byte(`{}`)), DeliveryUncertain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.outcome.State != tc.want || !tc.outcome.Wrote {
				t.Fatalf("got=%+v want=%s", tc.outcome, tc.want)
			}
		})
	}
}

func TestNewChannelConfigRejectsSSRFAndBadTemplates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(*Config)
	}{
		{
			name:  "feishu non-whitelisted host",
			build: func(c *Config) { c.Feishu.Enabled = true; c.Feishu.URL = "https://127.0.0.1/open-apis/bot/v2/hook/abc" },
		},
		{
			name:  "feishu http scheme",
			build: func(c *Config) { c.Feishu.Enabled = true; c.Feishu.URL = "http://open.feishu.cn/open-apis/bot/v2/hook/abc" },
		},
		{
			name:  "wecom wrong host",
			build: func(c *Config) { c.WeCom.Enabled = true; c.WeCom.URL = "https://169.254.169.254/cgi-bin/webhook/send?key=k" },
		},
		{
			name:  "bark loopback SSRF",
			build: func(c *Config) { c.Bark.Enabled = true; c.Bark.URL = "https://127.0.0.1:8080/key" },
		},
		{
			name:  "bark RFC1918 SSRF",
			build: func(c *Config) { c.Bark.Enabled = true; c.Bark.URL = "https://10.0.0.5/key" },
		},
		{
			name:  "bark localhost SSRF",
			build: func(c *Config) { c.Bark.Enabled = true; c.Bark.URL = "https://localhost/key" },
		},
		{
			name:  "template unknown placeholder",
			build: func(c *Config) { c.Templates.IncomingSMS = &EventTemplate{Title: "{{secret_token}}"} },
		},
		{
			name:  "template go text/template syntax rejected",
			build: func(c *Config) { c.Templates.IncomingSMS = &EventTemplate{Content: "{{.LineID}}"} },
		},
		{
			name:  "telegram library missing profile_id",
			build: func(c *Config) { c.Telegram.Enabled = true; c.Telegram.BotToken = "t"; c.Telegram.ChatID = "c"; c.Telegram.ProxyMode = "library" },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.build(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected validation failure for %s", tc.name)
			}
		})
	}
}

func TestTelegramLibraryProxyModeRoutesThroughUpdateNetworkWithoutDirectFallback(t *testing.T) {
	// Start a minimal HTTP CONNECT proxy on loopback to prove updatenetwork SOCKS5/proxy routing is used.
	// Note: updatenetwork.Candidates for profile type "socks5" produces socks5h://host:port.
	// We use a tiny SOCKS5 server on 127.0.0.1 that accepts CONNECT to api.telegram.org:443
	// and rejects/fails cleanly at TLS or returns a controlled failure so we prove the proxy was dialed!
	var proxyHits int
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			proxyHits++
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				ver, _ := r.ReadByte()
				nmethods, _ := r.ReadByte()
				if ver == 5 && nmethods > 0 {
					_, _ = io.CopyN(io.Discard, r, int64(nmethods))
					_, _ = c.Write([]byte{5, 0}) // no auth
					hdr := make([]byte, 4)
					if _, err := io.ReadFull(r, hdr); err == nil && hdr[1] == 1 {
						_, _ = c.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0}) // connection refused via proxy
					}
				}
			}(conn)
		}
	}()

	proxyAddr, _ := ln.Addr().(*net.TCPAddr)
	egressCfg := egressconfig.Snapshot{
		SchemaVersion: egressconfig.SchemaVersion,
		Revision:      3,
		Config: egressconfig.Config{
			Enabled: true,
			Profiles: map[string]egressconfig.Profile{
				"tg-socks": {Name: "TG Socks", Type: "socks5", Server: "127.0.0.1", Port: proxyAddr.Port},
			},
		},
	}

	sender := HTTPSender{
		EgressRouteSource: func() (egressconfig.Snapshot, egressstatus.Snapshot, string, error) {
			return egressCfg, egressstatus.Snapshot{}, "", nil
		},
	}
	cfg := DefaultConfig()
	cfg.Revision = 2
	cfg.Telegram = TelegramConfig{
		Enabled: true, Events: defaultSubscriptions(),
		BotToken: "123456:ABC", ChatID: "999",
		ProxyMode: "library", ProxyProfileID: "tg-socks",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_700_000_300, 0).UTC()
	event := Event{
		SchemaVersion: SchemaVersion, EventID: "evt-tg-1", SourceID: "src-tg-1", Kind: KindEvent,
		Type: EventHostAlert, Title: "Alert", Text: "Disk full", OccurredAt: now, IntakeRevision: 2, Targets: []string{ChannelTelegram},
	}
	delivery := Delivery{
		SchemaVersion: SchemaVersion, DeliveryID: "del-tg-1", EventID: event.EventID,
		Kind: KindEvent, EventType: event.Type, Channel: ChannelTelegram,
		ConfigRevision: 2, State: DeliverySending, Attempts: 1, NotBefore: now, CreatedAt: now, UpdatedAt: now,
	}

	outcome := sender.Send(context.Background(), delivery, event, cfg)
	if proxyHits == 0 {
		t.Fatal("Telegram proxy_mode=library did not dial the configured updatenetwork SOCKS5 proxy")
	}
	if outcome.Wrote || !outcome.Retryable || outcome.State != DeliveryFailed {
		t.Fatalf("expected prewrite retryable failure when proxy refused connection, got %+v", outcome)
	}

	// Missing egress source must fail closed without falling back to direct.
	senderMissing := HTTPSender{EgressRouteSource: func() (egressconfig.Snapshot, egressstatus.Snapshot, string, error) {
		return egressconfig.Snapshot{}, egressstatus.Snapshot{}, "", errors.New("egress unavailable")
	}}
	outMissing := senderMissing.Send(context.Background(), delivery, event, cfg)
	if outMissing.Code != "telegram_library_egress_unavailable" || !outMissing.Retryable || outMissing.Wrote {
		t.Fatalf("expected telegram_library_egress_unavailable without direct fallback, got %+v", outMissing)
	}
	_ = url.URL{}
}

func TestStoreSummaryExcludesSecretsAndCountsStates(t *testing.T) {
	store := openNotificationStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	cfg, err := store.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Feishu = FeishuConfig{
		Enabled: true, Events: defaultSubscriptions(),
		URL: "https://open.feishu.cn/open-apis/bot/v2/hook/secret-hook", Secret: "super-secret-hmac",
	}
	cfg, _, err = store.PutConfigExpected(cfg.Revision, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	_, deliveries, _, err := store.Intake(Event{
		SourceID: "sum-1", Type: EventIncomingSMS, LineID: "line-1", CardID: "12345678",
		Transport: "vowifi", Title: "SMS", Text: "hi", Peer: "+100", OccurredAt: now,
	}, now)
	if err != nil || len(deliveries) != 1 {
		t.Fatalf("intake deliveries=%+v err=%v", deliveries, err)
	}
	summary, err := store.Summary()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(summary)
	if strings.Contains(string(raw), "secret-hook") || strings.Contains(string(raw), "super-secret-hmac") {
		t.Fatalf("summary leaked secrets: %s", raw)
	}
	if !summary.Channels[ChannelFeishu] || summary.Channels[ChannelWebhook] || summary.DeliveryCounts[DeliveryPending] != 1 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
}

func TestTemplatesAcceptAndRenderDocumentedPlaceholdersViaHTTPAndDispatch(t *testing.T) {
	store := openNotificationStore(t)
	handler, err := NewHandler(store, time.Now, func() {}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	body := `{
		"timezone": "UTC",
		"webhook": {"enabled": false, "events": {"incoming_sms": true}, "format": "generic", "method": "POST", "body_mode": "json"},
		"telegram": {"enabled": false, "events": {"incoming_sms": true}, "proxy_mode": "direct"},
		"pushplus": {"enabled": false, "events": {"incoming_sms": true}, "template": "html", "channel": "wechat"},
		"templates": {
			"incoming_sms": {
				"title": "{{event_type}} from {{sender}} -> {{recipient}}",
				"content": "[{{time}}] {{line_name}} ({{line_id}}): {{text}}"
			}
		}
	}`
	putReq := httptest.NewRequest(http.MethodPut, "/v1/notifications/config", strings.NewReader(body))
	putReq.Header.Set("If-Match", `"1"`)
	putRec := httptest.NewRecorder()
	handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT documented placeholders failed status=%d body=%s", putRec.Code, putRec.Body.String())
	}

	cfg, err := store.Config()
	if err != nil {
		t.Fatal(err)
	}
	occurred := time.Date(2026, 12, 13, 10, 30, 0, 0, time.UTC)
	event := Event{
		EventID:    "evt-tpl-1",
		Type:       EventIncomingSMS,
		LineID:     "line-uk",
		LineName:   "UK Primary",
		MSISDN:     "+447700900111",
		Peer:       "+447700900222",
		Title:      "Default",
		Text:       "OTP 847291",
		OccurredAt: occurred,
	}
	title, content := RenderEventMessage(event, cfg)
	if title != "incoming_sms from +447700900222 -> +447700900111" {
		t.Fatalf("unexpected rendered title=%q", title)
	}
	wantTime := occurred.UTC().Format(time.RFC3339Nano)
	wantContent := "[" + wantTime + "] UK Primary (line-uk): OTP 847291"
	if content != wantContent {
		t.Fatalf("unexpected rendered content=%q want=%q", content, wantContent)
	}

	// Clearing templates via empty object must clear persisted templates cleanly.
	clearBody := `{
		"timezone": "UTC",
		"webhook": {"enabled": false, "events": {"incoming_sms": true}, "format": "generic", "method": "POST", "body_mode": "json"},
		"telegram": {"enabled": false, "events": {"incoming_sms": true}, "proxy_mode": "direct"},
		"pushplus": {"enabled": false, "events": {"incoming_sms": true}, "template": "html", "channel": "wechat"},
		"templates": {}
	}`
	clearReq := httptest.NewRequest(http.MethodPut, "/v1/notifications/config", strings.NewReader(clearBody))
	clearReq.Header.Set("If-Match", `"2"`)
	clearRec := httptest.NewRecorder()
	handler.ServeHTTP(clearRec, clearReq)
	if clearRec.Code != http.StatusOK {
		t.Fatalf("PUT clear templates status=%d body=%s", clearRec.Code, clearRec.Body.String())
	}
	clearedCfg, err := store.Config()
	if err != nil {
		t.Fatal(err)
	}
	if clearedCfg.Templates.IncomingSMS != nil {
		t.Fatalf("expected cleared templates, got %+v", clearedCfg.Templates)
	}
}
