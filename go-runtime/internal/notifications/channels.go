package notifications

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressstatus"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/netguard"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/updatenetwork"
	xproxy "golang.org/x/net/proxy"
)

const (
	deliveryTimeout    = 8 * time.Second
	maximumReplyBytes  = 32 << 10
	maximumTelegramLen = 4096
	maximumFeishuBytes = 20 << 10
)

var notificationPlaceholder = regexp.MustCompile(`\{\{\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*\}\}`)

type Outcome struct {
	State      string
	Code       string
	HTTPStatus int
	Retryable  bool
	Wrote      bool
}

type Sender interface {
	Send(context.Context, Delivery, Event, Config) Outcome
}

type HTTPSender struct {
	EgressStatusPath  string
	EgressRouteSource func() (egressconfig.Snapshot, egressstatus.Snapshot, string, error)
	transportFactory  func(proxyURL, tlsCertSHA256, serverName string, publicOnly bool) (*http.Transport, error)
	now               func() time.Time
}

type channelSpec struct {
	id           string
	enabled      func(Config, Event) bool
	configuredAt func(*Config) *time.Time
	equalConfig  func(Config, Config) bool
	send         func(context.Context, HTTPSender, Delivery, Event, Config) Outcome
}

var channelOrder = []string{
	ChannelWebhook,
	ChannelTelegram,
	ChannelPushPlus,
	ChannelFeishu,
	ChannelWeCom,
	ChannelBark,
}

var channelRegistry = map[string]channelSpec{
	ChannelWebhook: {
		id: ChannelWebhook,
		enabled: func(cfg Config, event Event) bool {
			return cfg.Webhook.Enabled && (event.Type == EventTest || cfg.Webhook.Events.Enabled(event.Type))
		},
		configuredAt: func(cfg *Config) *time.Time { return &cfg.Webhook.ConfiguredAt },
		equalConfig: func(left, right Config) bool {
			left.Webhook.ConfiguredAt, right.Webhook.ConfiguredAt = time.Time{}, time.Time{}
			return bytes.Equal(mustJSON(left.Webhook), mustJSON(right.Webhook))
		},
		send: func(ctx context.Context, sender HTTPSender, delivery Delivery, event Event, config Config) Outcome {
			return sender.sendWebhookWithConfig(ctx, delivery, event, config)
		},
	},
	ChannelTelegram: {
		id: ChannelTelegram,
		enabled: func(cfg Config, event Event) bool {
			return cfg.Telegram.Enabled && (event.Type == EventTest || cfg.Telegram.Events.Enabled(event.Type))
		},
		configuredAt: func(cfg *Config) *time.Time { return &cfg.Telegram.ConfiguredAt },
		equalConfig: func(left, right Config) bool {
			left.Telegram.ConfiguredAt, right.Telegram.ConfiguredAt = time.Time{}, time.Time{}
			return bytes.Equal(mustJSON(left.Telegram), mustJSON(right.Telegram))
		},
		send: func(ctx context.Context, sender HTTPSender, delivery Delivery, event Event, config Config) Outcome {
			return sender.sendTelegram(ctx, delivery, event, config)
		},
	},
	ChannelPushPlus: {
		id: ChannelPushPlus,
		enabled: func(cfg Config, event Event) bool {
			return cfg.PushPlus.Enabled && (event.Type == EventTest || cfg.PushPlus.Events.Enabled(event.Type))
		},
		configuredAt: func(cfg *Config) *time.Time { return &cfg.PushPlus.ConfiguredAt },
		equalConfig: func(left, right Config) bool {
			left.PushPlus.ConfiguredAt, right.PushPlus.ConfiguredAt = time.Time{}, time.Time{}
			return bytes.Equal(mustJSON(left.PushPlus), mustJSON(right.PushPlus))
		},
		send: func(ctx context.Context, sender HTTPSender, delivery Delivery, event Event, config Config) Outcome {
			return sender.sendPushPlus(ctx, delivery, event, config)
		},
	},
	ChannelFeishu: {
		id: ChannelFeishu,
		enabled: func(cfg Config, event Event) bool {
			if !cfg.Feishu.Enabled {
				return false
			}
			if event.Type == EventTest {
				return true
			}
			return cfg.Feishu.Events.Enabled(event.Type) && feishuMatchesLine(cfg.Feishu.LineIDs, event.LineID)
		},
		configuredAt: func(cfg *Config) *time.Time { return &cfg.Feishu.ConfiguredAt },
		equalConfig: func(left, right Config) bool {
			left.Feishu.ConfiguredAt, right.Feishu.ConfiguredAt = time.Time{}, time.Time{}
			return bytes.Equal(mustJSON(left.Feishu), mustJSON(right.Feishu))
		},
		send: func(ctx context.Context, sender HTTPSender, delivery Delivery, event Event, config Config) Outcome {
			return sender.sendFeishu(ctx, delivery, event, config)
		},
	},
	ChannelWeCom: {
		id: ChannelWeCom,
		enabled: func(cfg Config, event Event) bool {
			return cfg.WeCom.Enabled && (event.Type == EventTest || cfg.WeCom.Events.Enabled(event.Type))
		},
		configuredAt: func(cfg *Config) *time.Time { return &cfg.WeCom.ConfiguredAt },
		equalConfig: func(left, right Config) bool {
			left.WeCom.ConfiguredAt, right.WeCom.ConfiguredAt = time.Time{}, time.Time{}
			return bytes.Equal(mustJSON(left.WeCom), mustJSON(right.WeCom))
		},
		send: func(ctx context.Context, sender HTTPSender, delivery Delivery, event Event, config Config) Outcome {
			return sender.sendWeCom(ctx, delivery, event, config)
		},
	},
	ChannelBark: {
		id: ChannelBark,
		enabled: func(cfg Config, event Event) bool {
			return cfg.Bark.Enabled && (event.Type == EventTest || cfg.Bark.Events.Enabled(event.Type))
		},
		configuredAt: func(cfg *Config) *time.Time { return &cfg.Bark.ConfiguredAt },
		equalConfig: func(left, right Config) bool {
			left.Bark.ConfiguredAt, right.Bark.ConfiguredAt = time.Time{}, time.Time{}
			return bytes.Equal(mustJSON(left.Bark), mustJSON(right.Bark))
		},
		send: func(ctx context.Context, sender HTTPSender, delivery Delivery, event Event, config Config) Outcome {
			return sender.sendBark(ctx, delivery, event, config)
		},
	},
}

func RegisteredChannels() []string {
	return append([]string(nil), channelOrder...)
}

func IsRegisteredChannel(channel string) bool {
	_, ok := channelRegistry[channel]
	return ok
}

func feishuMatchesLine(filter []string, lineID string) bool {
	if len(filter) == 0 || strings.TrimSpace(lineID) == "" {
		return true
	}
	for _, allowed := range filter {
		if allowed == lineID {
			return true
		}
	}
	return false
}

func (sender HTTPSender) currentTime() time.Time {
	if sender.now != nil {
		return sender.now().UTC()
	}
	return time.Now().UTC()
}

func (sender HTTPSender) Send(ctx context.Context, delivery Delivery, event Event, config Config) Outcome {
	spec, ok := channelRegistry[delivery.Channel]
	if !ok {
		return Outcome{State: DeliveryFailed, Code: "notification_channel_invalid"}
	}
	return spec.send(ctx, sender, delivery, event, config)
}

func (sender HTTPSender) sendWebhook(ctx context.Context, delivery Delivery, event Event, config WebhookConfig) Outcome {
	return sender.sendWebhookWithConfig(ctx, delivery, event, Config{Webhook: config})
}

func (sender HTTPSender) sendWebhookWithConfig(ctx context.Context, delivery Delivery, event Event, fullConfig Config) Outcome {
	config := fullConfig.Webhook
	request, err := buildWebhookRequestWithConfig(ctx, delivery, event, fullConfig)
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "webhook_request_invalid"}
	}
	return sender.executeHTTP(request, "", config.TLSCertSHA256, false, func(status int, _ []byte) Outcome {
		if status >= 200 && status < 300 {
			return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
		}
		// A generic endpoint can perform the side effect and still return any
		// non-2xx status. Never claim it was definitely rejected or retry it.
		return Outcome{State: DeliveryUncertain, Code: "webhook_result_uncertain", HTTPStatus: status, Wrote: true}
	})
}

func (sender HTTPSender) sendTelegram(ctx context.Context, delivery Delivery, event Event, fullConfig Config) Outcome {
	config := fullConfig.Telegram
	body, err := json.Marshal(map[string]any{
		"chat_id": config.ChatID, "text": truncateRunes(telegramTextWithConfig(event, fullConfig), maximumTelegramLen), "disable_web_page_preview": true,
	})
	if err != nil || len(body) > 16<<10 {
		return Outcome{State: DeliveryFailed, Code: "telegram_payload_invalid"}
	}
	endpoint := "https://api.telegram.org/bot" + url.PathEscape(config.BotToken) + "/sendMessage"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "telegram_request_invalid"}
	}
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/json")
	attachDeliveryHeaders(request, delivery, event)

	if config.ProxyMode == "library" {
		if sender.EgressRouteSource == nil {
			return Outcome{State: DeliveryFailed, Code: "telegram_library_egress_unavailable", Retryable: true}
		}
		exitsCfg, actualStatus, expectedGen, routeErr := sender.EgressRouteSource()
		if routeErr != nil {
			return Outcome{State: DeliveryFailed, Code: "telegram_library_egress_unavailable", Retryable: true}
		}
		routes, candErr := updatenetwork.Candidates(updatenetwork.Selection{Mode: "library", ProfileID: config.ProxyProfileID}, exitsCfg, actualStatus, expectedGen)
		if candErr != nil || len(routes) == 0 {
			return Outcome{State: DeliveryFailed, Code: "telegram_library_egress_unavailable", Retryable: true}
		}
		client, clientErr := routes[0].Client(deliveryTimeout)
		if clientErr != nil {
			return Outcome{State: DeliveryFailed, Code: "telegram_library_egress_unavailable", Retryable: true}
		}
		transport, ok := client.Transport.(*http.Transport)
		if !ok {
			return Outcome{State: DeliveryFailed, Code: "notification_transport_invalid"}
		}
		transport.DisableKeepAlives = true
		transport.ForceAttemptHTTP2 = false
		transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
		return executeHTTPWithTransport(request, transport, classifyTelegramResponse)
	}

	proxyURL := ""
	switch config.ProxyMode {
	case "direct":
	case "manual":
		proxyURL = config.ProxyURL
	case "country":
		snapshot, err := egressstatus.Load(sender.EgressStatusPath)
		if err != nil {
			return Outcome{State: DeliveryFailed, Code: "telegram_country_egress_unavailable", Retryable: true}
		}
		proxyURL, err = snapshot.ProxyURL(config.ProxyCountry)
		if err != nil {
			return Outcome{State: DeliveryFailed, Code: "telegram_country_egress_unavailable", Retryable: true}
		}
	default:
		return Outcome{State: DeliveryFailed, Code: "telegram_proxy_invalid"}
	}
	return sender.executeHTTP(request, proxyURL, "", false, classifyTelegramResponse)
}

func (sender HTTPSender) sendPushPlus(ctx context.Context, delivery Delivery, event Event, fullConfig Config) Outcome {
	config := fullConfig.PushPlus
	title, content := RenderEventMessage(event, fullConfig)
	body, err := json.Marshal(map[string]any{
		"token": config.Token, "title": title, "content": content,
		"topic": config.Topic, "template": config.Template, "channel": config.Channel,
	})
	if err != nil || len(body) > 40<<10 {
		return Outcome{State: DeliveryFailed, Code: "pushplus_payload_invalid"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://www.pushplus.plus/send/", bytes.NewReader(body))
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "pushplus_request_invalid"}
	}
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/json")
	attachDeliveryHeaders(request, delivery, event)
	return sender.executeHTTP(request, "", "", false, classifyPushPlusResponse)
}

func feishuSignature(timestamp int64, secret string) string {
	key := strconv.FormatInt(timestamp, 10) + "\n" + secret
	mac := hmac.New(sha256.New, []byte(key))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func (sender HTTPSender) sendFeishu(ctx context.Context, delivery Delivery, event Event, fullConfig Config) Outcome {
	config := fullConfig.Feishu
	parsed, err := validateFeishuURL(config.URL)
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "feishu_url_invalid"}
	}
	title, content := RenderEventMessage(event, fullConfig)
	text := joinTitleAndContent(title, content)
	payload := map[string]any{
		"msg_type": "text",
		"content":  map[string]string{"text": text},
	}
	if secret := strings.TrimSpace(config.Secret); secret != "" {
		ts := sender.currentTime().Unix()
		payload["timestamp"] = strconv.FormatInt(ts, 10)
		payload["sign"] = feishuSignature(ts, secret)
	}
	body, err := json.Marshal(payload)
	if err != nil || len(body) > maximumFeishuBytes {
		return Outcome{State: DeliveryFailed, Code: "feishu_payload_invalid"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(body))
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "feishu_request_invalid"}
	}
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	attachDeliveryHeaders(request, delivery, event)
	return sender.executeHTTP(request, "", "", true, classifyFeishuResponse)
}

func (sender HTTPSender) sendWeCom(ctx context.Context, delivery Delivery, event Event, fullConfig Config) Outcome {
	config := fullConfig.WeCom
	parsed, err := validateWeComURL(config.URL)
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "wecom_url_invalid"}
	}
	title, content := RenderEventMessage(event, fullConfig)
	text := joinTitleAndContent(title, content)
	body, err := json.Marshal(map[string]any{
		"msgtype": "text",
		"text":    map[string]string{"content": text},
	})
	if err != nil || len(body) > 16<<10 {
		return Outcome{State: DeliveryFailed, Code: "wecom_payload_invalid"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(body))
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "wecom_request_invalid"}
	}
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	attachDeliveryHeaders(request, delivery, event)
	return sender.executeHTTP(request, "", "", true, classifyWeComResponse)
}

func (sender HTTPSender) sendBark(ctx context.Context, delivery Delivery, event Event, fullConfig Config) Outcome {
	config := fullConfig.Bark
	parsed, err := validateBarkURL(config.URL)
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "bark_url_invalid"}
	}
	title, content := RenderEventMessage(event, fullConfig)
	if strings.TrimSpace(title) == "" {
		title = "MDD"
	}
	payload := map[string]any{
		"title": title,
		"body":  content,
	}
	if strings.TrimSpace(config.Group) != "" {
		payload["group"] = strings.TrimSpace(config.Group)
	}
	if strings.TrimSpace(config.Icon) != "" {
		payload["icon"] = strings.TrimSpace(config.Icon)
	}
	if strings.TrimSpace(config.Level) != "" {
		payload["level"] = strings.TrimSpace(config.Level)
	}
	body, err := json.Marshal(payload)
	if err != nil || len(body) > 16<<10 {
		return Outcome{State: DeliveryFailed, Code: "bark_payload_invalid"}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(body))
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "bark_request_invalid"}
	}
	request.GetBody = nil
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	attachDeliveryHeaders(request, delivery, event)
	return sender.executeHTTP(request, "", "", true, classifyBarkResponse)
}

func attachDeliveryHeaders(request *http.Request, delivery Delivery, event Event) {
	if delivery.DeliveryID != "" {
		request.Header.Set("Idempotency-Key", delivery.DeliveryID)
		request.Header.Set("X-MDD-Delivery-ID", delivery.DeliveryID)
	}
	if event.EventID != "" {
		request.Header.Set("X-MDD-Event-ID", event.EventID)
	}
}

func classifyFeishuResponse(status int, response []byte) Outcome {
	var result struct {
		Code       json.RawMessage `json:"code"`
		StatusCode json.RawMessage `json:"StatusCode"`
		Status     string          `json:"status"`
	}
	validJSON := json.Unmarshal(response, &result) == nil
	if validJSON {
		if code, explicit := explicitAPICode(result.Code); explicit {
			if status >= 200 && status < 300 && code == "0" {
				return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
			}
			return Outcome{State: DeliveryFailed, Code: "feishu_rejected", HTTPStatus: status, Wrote: true}
		}
		if code, explicit := explicitAPICode(result.StatusCode); explicit {
			if status >= 200 && status < 300 && code == "0" {
				return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
			}
			return Outcome{State: DeliveryFailed, Code: "feishu_rejected", HTTPStatus: status, Wrote: true}
		}
		if lowered := strings.ToLower(strings.TrimSpace(result.Status)); lowered != "" {
			if status >= 200 && status < 300 && (lowered == "ok" || lowered == "success") {
				return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
			}
			return Outcome{State: DeliveryFailed, Code: "feishu_rejected", HTTPStatus: status, Wrote: true}
		}
	}
	return Outcome{State: DeliveryUncertain, Code: "feishu_result_uncertain", HTTPStatus: status, Wrote: true}
}

func classifyWeComResponse(status int, response []byte) Outcome {
	var result struct {
		ErrCode json.RawMessage `json:"errcode"`
	}
	validJSON := json.Unmarshal(response, &result) == nil
	code, explicit := explicitAPICode(result.ErrCode)
	if status >= 200 && status < 300 && validJSON && explicit && code == "0" {
		return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
	}
	if validJSON && explicit && code != "0" {
		return Outcome{State: DeliveryFailed, Code: "wecom_rejected", HTTPStatus: status, Wrote: true}
	}
	return Outcome{State: DeliveryUncertain, Code: "wecom_result_uncertain", HTTPStatus: status, Wrote: true}
}

func classifyBarkResponse(status int, response []byte) Outcome {
	var result struct {
		Code json.RawMessage `json:"code"`
	}
	validJSON := json.Unmarshal(response, &result) == nil
	code, explicit := explicitAPICode(result.Code)
	if status >= 200 && status < 300 && validJSON && explicit && code == "200" {
		return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
	}
	if validJSON && explicit && code != "200" {
		return Outcome{State: DeliveryFailed, Code: "bark_rejected", HTTPStatus: status, Wrote: true}
	}
	return Outcome{State: DeliveryUncertain, Code: "bark_result_uncertain", HTTPStatus: status, Wrote: true}
}

func classifyTelegramResponse(status int, response []byte) Outcome {
	var result struct {
		OK *bool `json:"ok"`
	}
	valid := json.Unmarshal(response, &result) == nil && result.OK != nil
	if status >= 200 && status < 300 && valid && *result.OK {
		return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
	}
	if valid && !*result.OK {
		return Outcome{State: DeliveryFailed, Code: "telegram_rejected", HTTPStatus: status, Wrote: true}
	}
	return Outcome{State: DeliveryUncertain, Code: "telegram_result_uncertain", HTTPStatus: status, Wrote: true}
}

func classifyPushPlusResponse(status int, response []byte) Outcome {
	var result struct {
		Code json.RawMessage `json:"code"`
	}
	validJSON := json.Unmarshal(response, &result) == nil
	code, explicit := explicitAPICode(result.Code)
	if status >= 200 && status < 300 && validJSON && explicit && code == "200" {
		return Outcome{State: DeliveryDelivered, Code: "notification_delivered", HTTPStatus: status, Wrote: true}
	}
	if validJSON && explicit && code != "200" {
		return Outcome{State: DeliveryFailed, Code: "pushplus_rejected", HTTPStatus: status, Wrote: true}
	}
	return Outcome{State: DeliveryUncertain, Code: "pushplus_result_uncertain", HTTPStatus: status, Wrote: true}
}

func explicitAPICode(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false
	}
	var text string
	if json.Unmarshal(raw, &text) == nil && strings.TrimSpace(text) != "" {
		return strings.TrimSpace(text), true
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil && strings.TrimSpace(number.String()) != "" {
		return number.String(), true
	}
	return "", false
}

func (sender HTTPSender) executeHTTP(request *http.Request, proxyURL, tlsCertSHA256 string, publicOnly bool,
	classify func(int, []byte) Outcome) Outcome {
	var transport *http.Transport
	var err error
	if sender.transportFactory != nil {
		transport, err = sender.transportFactory(proxyURL, tlsCertSHA256, request.URL.Hostname(), publicOnly)
	} else {
		transport, err = notificationTransportWithGuard(proxyURL, tlsCertSHA256, request.URL.Hostname(), publicOnly)
	}
	if err != nil {
		return Outcome{State: DeliveryFailed, Code: "notification_transport_invalid"}
	}
	return executeHTTPWithTransport(request, transport, classify)
}

func executeHTTPWithTransport(request *http.Request, transport *http.Transport, classify func(int, []byte) Outcome) Outcome {
	defer transport.CloseIdleConnections()
	var gotConnection, wroteHeaders, wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:      func(httptrace.GotConnInfo) { gotConnection.Store(true) },
		WroteHeaders: func() { wroteHeaders.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { wroteRequest.Store(true) },
	}
	request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	client := &http.Client{
		Transport: transport, Timeout: deliveryTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	wrote := wroteHeaders.Load() || wroteRequest.Load()
	if err != nil {
		if wrote {
			return Outcome{State: DeliveryUncertain, Code: "notification_result_uncertain", Wrote: true}
		}
		code := "notification_connect_failed"
		if gotConnection.Load() {
			code = "notification_prewrite_failed"
		}
		return Outcome{State: DeliveryFailed, Code: code, Retryable: true}
	}
	defer response.Body.Close()
	payload, readErr := io.ReadAll(io.LimitReader(response.Body, maximumReplyBytes+1))
	if readErr != nil || len(payload) > maximumReplyBytes {
		return Outcome{State: DeliveryUncertain, Code: "notification_response_uncertain", HTTPStatus: response.StatusCode, Wrote: true}
	}
	outcome := classify(response.StatusCode, payload)
	outcome.Wrote = true
	return outcome
}

func notificationTransport(proxyURL, tlsCertSHA256, serverName string) (*http.Transport, error) {
	return notificationTransportWithGuard(proxyURL, tlsCertSHA256, serverName, false)
}

func notificationTransportWithGuard(proxyURL, tlsCertSHA256, serverName string, publicOnly bool) (*http.Transport, error) {
	dialContext := (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: -1}).DialContext
	if publicOnly {
		dialContext = netguard.PublicDialer(5*time.Second, nil)
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialContext,
		ForceAttemptHTTP2:     false,
		DisableKeepAlives:     true,
		MaxIdleConns:          0,
		IdleConnTimeout:       time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 0,
		TLSNextProto:          map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	if proxyURL != "" {
		parsed, err := url.Parse(proxyURL)
		if err != nil || parsed.Host == "" {
			return nil, errors.New("invalid notification proxy")
		}
		switch parsed.Scheme {
		case "http", "https":
			transport.Proxy = http.ProxyURL(parsed)
		case "socks5", "socks5h":
			var auth *xproxy.Auth
			if parsed.User != nil {
				password, _ := parsed.User.Password()
				auth = &xproxy.Auth{User: parsed.User.Username(), Password: password}
			}
			dialer, err := xproxy.SOCKS5("tcp", parsed.Host, auth, &net.Dialer{Timeout: 5 * time.Second, KeepAlive: -1})
			if err != nil {
				return nil, errors.New("invalid notification SOCKS proxy")
			}
			if contextual, ok := dialer.(xproxy.ContextDialer); ok {
				transport.DialContext = contextual.DialContext
			} else {
				transport.DialContext = func(_ context.Context, network, address string) (net.Conn, error) {
					return dialer.Dial(network, address)
				}
			}
		default:
			return nil, errors.New("invalid notification proxy scheme")
		}
	}
	if tlsCertSHA256 != "" {
		expected, err := hex.DecodeString(tlsCertSHA256)
		if err != nil || len(expected) != sha256.Size {
			return nil, errors.New("invalid notification TLS pin")
		}
		transport.TLSClientConfig = &tls.Config{
			MinVersion: tls.VersionTLS12, ServerName: serverName, InsecureSkipVerify: true, // exact pin and hostname are verified below
			VerifyConnection: func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 {
					return errors.New("notification TLS peer has no certificate")
				}
				actual := sha256.Sum256(state.PeerCertificates[0].Raw)
				if !bytes.Equal(actual[:], expected) {
					return errors.New("notification TLS certificate pin mismatch")
				}
				if err := state.PeerCertificates[0].VerifyHostname(serverName); err != nil {
					return x509.HostnameError{Certificate: state.PeerCertificates[0], Host: serverName}
				}
				return nil
			},
		}
	}
	return transport, nil
}

func buildWebhookRequest(ctx context.Context, delivery Delivery, event Event, config WebhookConfig) (*http.Request, error) {
	return buildWebhookRequestWithConfig(ctx, delivery, event, Config{Webhook: config})
}

func buildWebhookRequestWithConfig(ctx context.Context, delivery Delivery, event Event, fullConfig Config) (*http.Request, error) {
	config := fullConfig.Webhook
	fields := notificationFieldsWithConfig(delivery, event, fullConfig)
	renderedURL := renderPlaceholders(config.URL, fields)
	configuredURL, configuredErr := url.Parse(config.URL)
	parsed, err := url.Parse(renderedURL)
	if configuredErr != nil || err != nil || parsed.Host == "" || parsed.Fragment != "" ||
		parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, errors.New("invalid rendered webhook URL")
	}
	configuredUser, renderedUser := "", ""
	if configuredURL.User != nil {
		configuredUser = configuredURL.User.String()
	}
	if parsed.User != nil {
		renderedUser = parsed.User.String()
	}
	if parsed.Scheme != configuredURL.Scheme || parsed.Host != configuredURL.Host || renderedUser != configuredUser {
		return nil, errors.New("webhook placeholders cannot change the destination authority")
	}
	var payload any = fields
	rawPayload := false
	if config.Format == "custom" {
		if config.BodyMode == "raw" {
			payload, rawPayload = renderPlaceholders(config.PayloadTemplate, fields), true
		} else if payload, err = renderStructuredTemplate(config.PayloadTemplate, fields); err != nil {
			return nil, err
		}
	}
	body, contentType, err := encodeWebhookPayload(payload, config.BodyMode)
	if err != nil {
		return nil, err
	}
	if len(body) > 64<<10 {
		return nil, errors.New("webhook body is too large")
	}
	if config.Method == http.MethodGet {
		query := parsed.Query()
		if config.Format == "generic" {
			for key, value := range fields {
				query.Set(key, value)
			}
		} else if rawPayload {
			query.Set("payload", fmt.Sprint(payload))
		} else if values, ok := payload.(map[string]any); ok {
			for key, value := range values {
				query.Set(key, fmt.Sprint(value))
			}
		} else {
			return nil, errors.New("custom GET webhook payload must be an object or raw text")
		}
		parsed.RawQuery = query.Encode()
		body = nil
	}
	if len(parsed.String()) > 64<<10 {
		return nil, errors.New("rendered webhook URL is too large")
	}
	request, err := http.NewRequestWithContext(ctx, config.Method, parsed.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.GetBody = nil
	if config.Method == http.MethodPost {
		request.Header.Set("Content-Type", contentType)
	}
	request.Header.Set("Idempotency-Key", delivery.DeliveryID)
	request.Header.Set("X-MDD-Event-ID", event.EventID)
	request.Header.Set("X-MDD-Delivery-ID", delivery.DeliveryID)
	for name, value := range config.Headers {
		rendered := renderPlaceholders(value, fields)
		if len(rendered) > 4096 || hasControl(rendered) {
			return nil, errors.New("rendered webhook header is invalid")
		}
		request.Header.Set(name, rendered)
	}
	return request, nil
}

func notificationFields(delivery Delivery, event Event) map[string]string {
	occurred := event.OccurredAt.UTC().Format(time.RFC3339Nano)
	return map[string]string{
		"delivery_id": delivery.DeliveryID, "event_id": event.EventID, "event": event.Type, "event_type": event.Type,
		"line_id": event.LineID, "instance": event.LineID, "line_name": event.LineName, "sim_name": event.LineName,
		"card_id": event.CardID, "iccid": event.CardID, "msisdn": event.MSISDN, "recipient": event.MSISDN, "transport": event.Transport,
		"title": event.Title, "text": event.Text, "content": notificationContent(event), "from": event.Peer, "peer": event.Peer, "sender": event.Peer,
		"occurred_at": occurred, "time": occurred,
	}
}

func notificationFieldsWithConfig(delivery Delivery, event Event, fullConfig Config) map[string]string {
	title, content := RenderEventMessage(event, fullConfig)
	fields := notificationFields(delivery, event)
	fields["title"] = title
	fields["content"] = content
	return fields
}

func RenderEventMessage(event Event, fullConfig Config) (string, string) {
	defaultTitle := event.Title
	defaultContent := notificationContent(event)
	tmpl := fullConfig.Templates.ForEvent(event.Type)
	if tmpl == nil {
		return defaultTitle, defaultContent
	}
	fields := notificationFields(Delivery{}, event)
	title, content := defaultTitle, defaultContent
	if strings.TrimSpace(tmpl.Title) != "" {
		title = renderPlaceholders(tmpl.Title, fields)
	}
	if strings.TrimSpace(tmpl.Content) != "" {
		content = renderPlaceholders(tmpl.Content, fields)
	}
	return title, content
}

func joinTitleAndContent(title, content string) string {
	title = strings.TrimSpace(title)
	content = strings.TrimSpace(content)
	switch {
	case title == "":
		return content
	case content == "":
		return title
	default:
		return title + "\n\n" + content
	}
}

func renderPlaceholders(value string, fields map[string]string) string {
	return notificationPlaceholder.ReplaceAllStringFunc(value, func(token string) string {
		matches := notificationPlaceholder.FindStringSubmatch(token)
		if len(matches) != 2 {
			return ""
		}
		return fields[matches[1]]
	})
}

func renderStructuredTemplate(template string, fields map[string]string) (any, error) {
	decoder := json.NewDecoder(strings.NewReader(template))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, errors.New("webhook payload template is not valid JSON")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("webhook payload template has trailing JSON")
	}
	return renderTemplateValue(value, fields)
}

func renderTemplateValue(value any, fields map[string]string) (any, error) {
	switch typed := value.(type) {
	case string:
		return renderPlaceholders(typed, fields), nil
	case []any:
		result := make([]any, len(typed))
		for index, item := range typed {
			rendered, err := renderTemplateValue(item, fields)
			if err != nil {
				return nil, err
			}
			result[index] = rendered
		}
		return result, nil
	case map[string]any:
		result := make(map[string]any, len(typed))
		for key, item := range typed {
			renderedKey := renderPlaceholders(key, fields)
			if _, duplicate := result[renderedKey]; duplicate {
				return nil, errors.New("rendered webhook payload has duplicate keys")
			}
			rendered, err := renderTemplateValue(item, fields)
			if err != nil {
				return nil, err
			}
			result[renderedKey] = rendered
		}
		return result, nil
	default:
		return value, nil
	}
}

func encodeWebhookPayload(value any, mode string) ([]byte, string, error) {
	switch mode {
	case "json":
		body, err := json.Marshal(value)
		return body, "application/json", err
	case "form":
		values, ok := value.(map[string]any)
		if !ok {
			return nil, "", errors.New("form webhook payload must be an object")
		}
		form := url.Values{}
		for key, item := range values {
			form.Set(key, fmt.Sprint(item))
		}
		return []byte(form.Encode()), "application/x-www-form-urlencoded", nil
	case "raw":
		if text, ok := value.(string); ok {
			return []byte(text), "text/plain; charset=utf-8", nil
		}
		body, err := json.Marshal(value)
		return body, "application/json", err
	default:
		return nil, "", errors.New("unsupported webhook body mode")
	}
}

func telegramText(event Event) string {
	return telegramTextWithConfig(event, Config{})
}

func telegramTextWithConfig(event Event, fullConfig Config) string {
	title, content := RenderEventMessage(event, fullConfig)
	if tmpl := fullConfig.Templates.ForEvent(event.Type); tmpl != nil && (strings.TrimSpace(tmpl.Title) != "" || strings.TrimSpace(tmpl.Content) != "") {
		return strings.TrimSpace(joinTitleAndContent(title, content))
	}
	switch event.Type {
	case EventIncomingSMS:
		return strings.TrimSpace("📩 " + title + "\n" + content)
	case EventIncomingCall:
		return strings.TrimSpace("📞 " + title + "\n" + content)
	case EventHostAlert:
		return strings.TrimSpace("⚠️ MDD 主机告警\n" + title + "\n" + event.Text)
	case EventActivationReminder:
		return strings.TrimSpace("⏰ SIM 即将到期\n" + title + "\n" + event.Text)
	default:
		return strings.TrimSpace(title + "\n" + event.Text)
	}
}

func notificationContent(event Event) string {
	if event.Type != EventIncomingSMS && event.Type != EventIncomingCall {
		return event.Text
	}
	lines := []string{"SIM: " + fallback(event.LineName, fallback(event.CardID, fallback(event.LineID, "SIM")))}
	if strings.TrimSpace(event.MSISDN) != "" {
		lines = append(lines, "本机号码: "+event.MSISDN)
	}
	lines = append(lines, "来源号码: "+fallback(event.Peer, "unknown"))
	if event.Type == EventIncomingSMS {
		lines = append(lines, "", event.Text)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func fallback(value, replacement string) string {
	if strings.TrimSpace(value) == "" {
		return replacement
	}
	return value
}

func truncateRunes(value string, maximum int) string {
	runes := []rune(value)
	if maximum < 1 || len(runes) <= maximum {
		return value
	}
	return string(runes[:maximum-1]) + "…"
}
