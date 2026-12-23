package clientproxy

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"
)

const (
	maxSubscriptionBytes = 8 << 20
	maxBatchProfiles     = 256
)

func generateSubscriptionID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "sub-local"
	}
	return fmt.Sprintf("sub-%x", b[:])
}

type clashSubscriptionNode struct {
	Name           string            `yaml:"name"`
	Type           string            `yaml:"type"`
	Server         string            `yaml:"server"`
	Port           int               `yaml:"port"`
	UDP            *bool             `yaml:"udp"`
	Plugin         string            `yaml:"plugin"`
	Network        string            `yaml:"network"`
	Password       string            `yaml:"password"`
	Username       string            `yaml:"username"`
	UUID           string            `yaml:"uuid"`
	Flow           string            `yaml:"flow"`
	Cipher         string            `yaml:"cipher"`
	AlterID        int               `yaml:"alterId"`
	TLS            bool              `yaml:"tls"`
	ServerName     string            `yaml:"servername"`
	SNI            string            `yaml:"sni"`
	SkipCertVerify bool              `yaml:"skip-cert-verify"`
	ALPN           []string          `yaml:"alpn"`
	Reality        map[string]string `yaml:"reality-opts"`
	WS             struct {
		Path    string            `yaml:"path"`
		Headers map[string]string `yaml:"headers"`
	} `yaml:"ws-opts"`
}

func (n clashSubscriptionNode) toProfile(subID, prefix string) (Profile, bool) {
	if n.UDP != nil && !*n.UDP {
		return Profile{}, false
	}
	if len(n.Reality) > 0 || strings.TrimSpace(n.Flow) != "" || strings.TrimSpace(n.Plugin) != "" {
		return Profile{}, false
	}
	netKind := strings.ToLower(strings.TrimSpace(n.Network))
	if netKind != "" && netKind != "tcp" && netKind != "ws" {
		return Profile{}, false
	}
	server := stripBrackets(strings.TrimSpace(n.Server))
	if validateEndpoint(server, n.Port) != nil || strings.IndexFunc(server, unicode.IsControl) >= 0 {
		return Profile{}, false
	}
	name := strings.TrimSpace(n.Name)
	if prefix != "" && name != "" {
		name = prefix + " · " + name
	}
	kind := strings.ToLower(strings.TrimSpace(n.Type))
	switch kind {
	case "socks", "socks5":
		p := Profile{
			Name:           name,
			Type:           ProfileTypeSOCKS5,
			SubscriptionID: subID,
			Server:         server,
			Port:           n.Port,
			Username:       strings.TrimSpace(n.Username),
			Password:       n.Password,
		}.Normalized()
		if p.Validate() != nil {
			return Profile{}, false
		}
		return p, true
	case "ss", "shadowsocks", "trojan", "vless", "vmess":
	default:
		return Profile{}, false
	}

	out := map[string]any{
		"type":        kind,
		"tag":         name,
		"server":      server,
		"server_port": n.Port,
	}
	switch kind {
	case "ss", "shadowsocks":
		out["type"] = "shadowsocks"
		out["method"] = strings.TrimSpace(n.Cipher)
		out["password"] = n.Password
	case "trojan":
		out["password"] = n.Password
	case "vless":
		out["uuid"] = strings.TrimSpace(n.UUID)
	case "vmess":
		out["uuid"] = strings.TrimSpace(n.UUID)
		sec := strings.TrimSpace(n.Cipher)
		if sec == "" {
			sec = "auto"
		}
		out["security"] = sec
		out["alter_id"] = n.AlterID
	}
	if n.TLS || kind == "trojan" {
		sni := firstNonEmptyStr(n.ServerName, n.SNI, server)
		tlsObj := map[string]any{
			"enabled":     true,
			"server_name": sni,
			"insecure":    n.SkipCertVerify,
		}
		if len(n.ALPN) > 0 {
			tlsObj["alpn"] = n.ALPN
		}
		out["tls"] = tlsObj
	}
	if netKind == "ws" {
		wsPath := strings.TrimSpace(n.WS.Path)
		if wsPath == "" {
			wsPath = "/"
		}
		if !strings.HasPrefix(wsPath, "/") {
			wsPath = "/" + wsPath
		}
		headers := map[string]string{}
		for k, v := range n.WS.Headers {
			headers[k] = v
		}
		out["transport"] = map[string]any{
			"type":    "ws",
			"path":    wsPath,
			"headers": headers,
		}
	}
	rawJSON, err := json.Marshal(out)
	if err != nil {
		return Profile{}, false
	}
	p := Profile{
		Name:           name,
		Type:           ProfileTypeNode,
		SubscriptionID: subID,
		Value:          string(rawJSON),
	}.Normalized()
	if p.Validate() != nil {
		return Profile{}, false
	}
	return p, true
}

// ParseBatchAndSubscriptionPayload parses multi-line node URIs, Base64-encoded
// node URI subscription feeds, or Clash YAML subscription documents into
// validated clientproxy Profiles. Unsupported or invalid nodes are counted in
// skipped rather than failing the whole import unless zero valid nodes exist.
func ParseBatchAndSubscriptionPayload(raw []byte, subID, namePrefix string) ([]Profile, int, error) {
	if len(raw) == 0 || len(raw) > maxSubscriptionBytes {
		return nil, 0, errors.New("订阅或批量导入内容为空或超过 8 MiB 上限")
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, 0, errors.New("订阅或批量导入内容为空")
	}
	subID = strings.TrimSpace(subID)
	namePrefix = strings.TrimSpace(namePrefix)

	// 1. Try Clash YAML (`proxies:` list) first when it does not look like plain URIs or single JSON.
	if !strings.HasPrefix(trimmed, "{") && !looksLikeShareURILine(firstLineOf(trimmed)) {
		var clashDoc struct {
			Proxies []clashSubscriptionNode `yaml:"proxies"`
		}
		if err := yaml.Unmarshal(raw, &clashDoc); err == nil && len(clashDoc.Proxies) > 0 {
			profiles := make([]Profile, 0, min(len(clashDoc.Proxies), maxBatchProfiles))
			skipped := 0
			for _, node := range clashDoc.Proxies {
				if len(profiles) >= maxBatchProfiles {
					skipped++
					continue
				}
				p, ok := node.toProfile(subID, namePrefix)
				if !ok {
					skipped++
					continue
				}
				profiles = append(profiles, p)
			}
			if len(profiles) == 0 {
				return nil, skipped, errors.New("订阅中未包含客户端支持的 UDP 代理节点（支持 ss/trojan/vless/vmess/socks5，不含 reality/hysteria2/xhttp）")
			}
			return profiles, skipped, nil
		}
	}

	// 2. If payload looks like a single Base64 subscription blob (no scheme on first line), try decoding.
	content := trimmed
	if !strings.HasPrefix(content, "{") && !containsShareURILine(content) {
		compact := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return -1
			}
			return r
		}, content)
		if decoded, err := decodeFlexibleBase64(compact); err == nil && containsShareURILine(decoded) {
			content = strings.TrimSpace(decoded)
		}
	}

	// 3. Single JSON outbound object (possibly multi-line formatted JSON).
	if strings.HasPrefix(content, "{") {
		p := Profile{
			Type:           ProfileTypeNode,
			SubscriptionID: subID,
			Value:          content,
		}.Normalized()
		if p.Validate() == nil {
			if namePrefix != "" && p.Name != "" {
				p.Name = namePrefix + " · " + p.Name
			}
			return []Profile{p}, 0, nil
		}
	}

	// 4. Multi-line share URIs or single-line JSON outbounds.
	lines := splitNonEmptyLines(content)
	profiles := make([]Profile, 0, min(len(lines), maxBatchProfiles))
	skipped := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if len(profiles) >= maxBatchProfiles {
			skipped++
			continue
		}
		p := Profile{
			Type:           ProfileTypeNode,
			SubscriptionID: subID,
			Value:          line,
		}.Normalized()
		if p.Validate() != nil {
			skipped++
			continue
		}
		if namePrefix != "" && p.Name != "" {
			p.Name = namePrefix + " · " + p.Name
		}
		profiles = append(profiles, p)
	}
	if len(profiles) == 0 {
		return nil, skipped, errors.New("未解析到有效代理节点（支持 ss://、socks5://、trojan://、vless://、vmess://、sing-box JSON 或 Clash YAML 订阅）")
	}
	return profiles, skipped, nil
}

func containsShareURILine(s string) bool {
	for _, line := range strings.Split(s, "\n") {
		if looksLikeShareURILine(line) {
			return true
		}
	}
	return false
}

func firstLineOf(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func looksLikeShareURILine(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	for _, prefix := range []string{"ss://", "socks://", "socks5://", "socks5h://", "trojan://", "vless://", "vmess://", "hy2://", "hysteria2://"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// FetchSubscriptionPayload downloads a subscription URL with a bounded timeout
// and 8 MiB payload limit. Credential-bearing or non-loopback HTTP feeds are
// rejected (HTTPS required), and HTTPS-to-HTTP redirect downgrades are refused.
// If dialVia is non-nil, the request is routed through an isolated local Bridge
// for that proxy profile.
func FetchSubscriptionPayload(ctx context.Context, subURL string, dialVia *Profile, opts ProbeOptions) ([]byte, error) {
	subURL = strings.TrimSpace(subURL)
	u, err := url.Parse(subURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Hostname()) == "" {
		return nil, errors.New("订阅地址必须是有效的 https:// URL")
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		hasCredOrToken := u.User != nil || u.RawQuery != "" || (u.Path != "" && u.Path != "/")
		if hasCredOrToken {
			return nil, errors.New("含凭据或路径令牌的订阅必须使用 https://（已拒绝明文 http://）")
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	transport := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	var bridge *Bridge
	if dialVia != nil {
		var bErr error
		bridge, bErr = StartBridge(reqCtx, *dialVia, BridgeOptions{
			HostResolver:   opts.HostResolver,
			ConnectTimeout: minDuration(timeout, 10*time.Second),
		})
		if bErr != nil {
			return nil, fmt.Errorf("启动订阅拉取代理失败：%w", bErr)
		}
		defer bridge.Close()
		proxyURL := bridge.ProxyURL()
		transport.Proxy = nil
		transport.DialContext = func(dCtx context.Context, network, addr string) (net.Conn, error) {
			return dialLoopbackSOCKS5Connect(dCtx, proxyURL, addr)
		}
	} else if opts.HostResolver != nil {
		// Wire the request-owned HostResolver into direct subscription dials so
		// Android standalone fetches resolve hostnames without relying on process-global DNS.
		dialer := &net.Dialer{
			Timeout:   minDuration(timeout, 10*time.Second),
			KeepAlive: 30 * time.Second,
		}
		transport.DialContext = func(dCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil || net.ParseIP(host) != nil {
				return dialer.DialContext(dCtx, network, addr)
			}
			ips, resErr := opts.HostResolver(dCtx, "ip", host)
			if resErr != nil || len(ips) == 0 {
				if resErr == nil {
					resErr = fmt.Errorf("resolve %s: no addresses", host)
				}
				return nil, resErr
			}
			var lastErr error
			for _, ip := range ips {
				if !ip.IsValid() {
					continue
				}
				conn, dErr := dialer.DialContext(dCtx, network, net.JoinHostPort(ip.String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("dial %s: no usable resolved address", addr)
		}
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: validateSubscriptionRedirect,
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, subURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "clash.meta/1.18 mdd-clientproxy/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取订阅失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("订阅服务器返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSubscriptionBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取订阅响应失败：%w", err)
	}
	if len(body) > maxSubscriptionBytes {
		return nil, errors.New("订阅响应体超过 8 MiB 上限")
	}
	return body, nil
}

func validateSubscriptionRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if req == nil || req.URL == nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return errors.New("unsupported redirect scheme")
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return errors.New("refusing HTTPS-to-HTTP redirect downgrade")
	}
	if strings.EqualFold(req.URL.Scheme, "http") && !isLoopbackHost(req.URL.Hostname()) {
		if req.URL.User != nil || req.URL.RawQuery != "" || (req.URL.Path != "" && req.URL.Path != "/") {
			return errors.New("refusing cleartext HTTP redirect for credential-bearing subscription")
		}
	}
	// Never disclose original tokenized subscription URLs or credentials across redirects.
	req.Header.Del("Referer")
	req.Header.Del("Authorization")
	req.Header.Del("Cookie")
	return nil
}

func profileMatchKey(p Profile) string {
	p = p.Normalized()
	if p.Name != "" {
		return "name:" + strings.ToLower(p.Name)
	}
	return fmt.Sprintf("val:%s:%s:%d:%s", p.Type, strings.ToLower(p.Server), p.Port, p.Value)
}

// ImportBatchProfiles inserts or updates multiple standalone profiles into the
// local proxy pool without touching subscription-managed profiles or breaking
// existing ICCID bindings.
func (c *PoolConfig) ImportBatchProfiles(incoming []Profile) (added int, updated int, err error) {
	c.Normalize()
	if len(incoming) == 0 {
		return 0, 0, errors.New("导入列表为空")
	}
	existingIdxByKey := make(map[string]int, len(c.Profiles))
	for i, existing := range c.Profiles {
		if existing.SubscriptionID != "" {
			continue
		}
		existingIdxByKey[profileMatchKey(existing)] = i
	}
	for _, raw := range incoming {
		p := raw.Normalized()
		p.SubscriptionID = ""
		if err := p.Validate(); err != nil {
			return added, updated, err
		}
		key := profileMatchKey(p)
		if idx, exists := existingIdxByKey[key]; exists {
			p.ID = c.Profiles[idx].ID
			c.Profiles[idx] = p
			updated++
		} else {
			if p.ID == "" {
				p.ID = generateProfileID()
			}
			existingIdxByKey[key] = len(c.Profiles)
			c.Profiles = append(c.Profiles, p)
			added++
		}
	}
	return added, updated, nil
}

// SyncSubscription upserts a subscription source and replaces its nodes while
// preserving Profile.IDs for matching node names/endpoints (so ICCID bindings
// stay intact) and retaining any previously bound profile that disappeared from
// the upstream feed (fail-closed without silently unbinding active SIMs).
func (c *PoolConfig) SyncSubscription(sub SubscriptionSource, incoming []Profile) (SubscriptionSource, error) {
	c.Normalize()
	sub.ID = strings.TrimSpace(sub.ID)
	sub.Name = strings.TrimSpace(sub.Name)
	sub.URL = strings.TrimSpace(sub.URL)
	if sub.URL == "" {
		return SubscriptionSource{}, errors.New("订阅地址不能为空")
	}
	if sub.ID == "" {
		sub.ID = generateSubscriptionID()
	}
	if sub.Name == "" {
		if u, err := url.Parse(sub.URL); err == nil && u.Hostname() != "" {
			sub.Name = u.Hostname()
		} else {
			sub.Name = "Subscription"
		}
	}

	oldSubByKey := make(map[string]Profile)
	oldSubByID := make(map[string]Profile)
	keptOthers := make([]Profile, 0, len(c.Profiles))
	for _, existing := range c.Profiles {
		if existing.SubscriptionID == sub.ID {
			oldSubByKey[profileMatchKey(existing)] = existing
			oldSubByID[existing.ID] = existing
			continue
		}
		keptOthers = append(keptOthers, existing)
	}

	seenNewIDs := make(map[string]bool, len(incoming))
	synced := make([]Profile, 0, len(incoming))
	for _, raw := range incoming {
		p := raw.Normalized()
		p.SubscriptionID = sub.ID
		if err := p.Validate(); err != nil {
			return SubscriptionSource{}, err
		}
		if prev, ok := oldSubByKey[profileMatchKey(p)]; ok && !seenNewIDs[prev.ID] {
			p.ID = prev.ID
		} else {
			p.ID = generateProfileID()
		}
		seenNewIDs[p.ID] = true
		synced = append(synced, p)
	}

	// Preserve any previously bound subscription node that vanished upstream by
	// detaching it into a standalone profile so existing ICCID bindings do not break.
	for id, old := range oldSubByID {
		if !seenNewIDs[id] && c.IsProfileBound(id) {
			old.SubscriptionID = ""
			keptOthers = append(keptOthers, old)
		}
	}

	c.Profiles = append(keptOthers, synced...)
	sub.NodeCount = len(synced)
	sub.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	sub.LastError = ""

	replaced := false
	for i := range c.Subscriptions {
		if c.Subscriptions[i].ID == sub.ID {
			c.Subscriptions[i] = sub
			replaced = true
			break
		}
	}
	if !replaced {
		c.Subscriptions = append(c.Subscriptions, sub)
	}
	return sub, nil
}

// DeleteSubscription removes a subscription source and prunes its unbound
// nodes. Any node currently bound to a SIM (ICCID) or default local egress is
// detached and retained as a standalone profile so active bindings stay intact.
func (c *PoolConfig) DeleteSubscription(subID string) (removedNodes int, keptBound int) {
	c.Normalize()
	subID = strings.TrimSpace(subID)
	if subID == "" {
		return 0, 0
	}
	nextSubs := make([]SubscriptionSource, 0, len(c.Subscriptions))
	for _, s := range c.Subscriptions {
		if s.ID != subID {
			nextSubs = append(nextSubs, s)
		}
	}
	c.Subscriptions = nextSubs

	nextProfiles := make([]Profile, 0, len(c.Profiles))
	for _, p := range c.Profiles {
		if p.SubscriptionID != subID {
			nextProfiles = append(nextProfiles, p)
			continue
		}
		if c.IsProfileBound(p.ID) {
			p.SubscriptionID = ""
			nextProfiles = append(nextProfiles, p)
			keptBound++
			continue
		}
		removedNodes++
	}
	c.Profiles = nextProfiles
	return removedNodes, keptBound
}
