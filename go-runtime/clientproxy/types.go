package clientproxy

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	PoolConfigVersion = 1
	ModeDirect        = "direct"
	// PresetDefaultIMEI is the built-in 15-digit Luhn-valid smartphone IMEI
	// (GSMA BABT TAC 35824005 + non-zero SNR 643809 + check digit 6) used for
	// 3GPP VoWiFi registration (IKEv2 DEVICE_IDENTITY 41101 and IMS SIP
	// +sip.instance) whenever a local SIM (ICCID) has not been assigned a
	// custom registration IMEI.
	PresetDefaultIMEI = "358240056438096"

	ProfileTypeSOCKS5 = "socks5"
	ProfileTypeNode   = "node"

	maxConfigBytes = 64 << 10
	maxHops        = 4
)

var (
	ErrInvalidProfile  = errors.New("invalid proxy profile configuration")
	ErrProfileNotFound = errors.New("bound proxy profile was not found in local proxy pool")
	ErrProfileInUse    = errors.New("proxy profile is currently bound to a local SIM (ICCID) or default local egress")
	ErrInvalidIMEI     = errors.New("IMEI must be 15 digits with a valid Luhn check digit")
)

type SubscriptionSource struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	UpdatedAt string `json:"updated_at,omitempty"`
	NodeCount int    `json:"node_count,omitempty"`
	LastError string `json:"last_error,omitempty"`
}

// Profile defines one reusable proxy entry in the client-local proxy pool,
// matching the WebUI proxy library formats (SOCKS5 form or node URI/JSON).
type Profile struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Type           string `json:"type"` // "socks5" | "node"
	SubscriptionID string `json:"subscription_id,omitempty"`
	Server         string `json:"server,omitempty"`
	Port           int    `json:"port,omitempty"`
	Username       string `json:"username,omitempty"`
	Password       string `json:"password,omitempty"`
	Value          string `json:"value,omitempty"` // ss://, socks5://, trojan://, vless://, vmess://, or sing-box outbound JSON (1..4 hops)
}

// CardBinding persists the client-local egress selection ("direct" or Profile.ID)
// and per-SIM 15-digit registration IMEI override for a SIM card (keyed by
// ICCID / CardID) in Local Mode. When IMEI is empty on a card binding,
// ResolveForCard falls back to DefaultIMEI / PresetDefaultIMEI so every VoWiFi
// registration always carries a valid 15-digit Luhn IMEI.
type CardBinding struct {
	CardID  string `json:"card_id,omitempty"`
	IMEI    string `json:"imei,omitempty"`
	ProxyID string `json:"proxy_id,omitempty"`
}

// PoolConfig is persisted locally on Android (EncryptedJsonStore) and Windows
// Desktop (current-user DPAPI) without touching server-shared reader flows.
// Egress routing is bound strictly to ICCID (CardBindings) with DefaultProxyID
// as fallback for unmatched SIMs; every ICCID registers with a mandatory
// 15-digit IMEI (custom per-ICCID override or DefaultIMEI / PresetDefaultIMEI),
// and IMEI never indexes or overrides egress routing.
type PoolConfig struct {
	Version        int                    `json:"version"`
	DefaultIMEI    string                 `json:"default_imei,omitempty"`
	DefaultProxyID string                 `json:"default_proxy_id,omitempty"`
	Profiles       []Profile              `json:"profiles,omitempty"`
	Subscriptions  []SubscriptionSource   `json:"subscriptions,omitempty"`
	CardBindings   map[string]CardBinding `json:"card_bindings,omitempty"` // ICCID/CardID -> CardBinding
}

func DefaultPoolConfig() PoolConfig {
	return PoolConfig{
		Version:        PoolConfigVersion,
		DefaultIMEI:    PresetDefaultIMEI,
		DefaultProxyID: ModeDirect,
		Profiles:       []Profile{},
		Subscriptions:  []SubscriptionSource{},
		CardBindings:   map[string]CardBinding{},
	}
}

// UnmarshalJSON decodes PoolConfig and performs one-way migration from older v1
// configs that persisted legacy imei_bindings alongside card_bindings/default_imei.
func (c *PoolConfig) UnmarshalJSON(data []byte) error {
	type poolConfigAlias PoolConfig
	var wire struct {
		poolConfigAlias
		LegacyIMEIBindings map[string]string `json:"imei_bindings,omitempty"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	rawDefaultIMEI := strings.TrimSpace(wire.poolConfigAlias.DefaultIMEI)
	*c = PoolConfig(wire.poolConfigAlias)
	c.Normalize()
	if len(wire.LegacyIMEIBindings) > 0 {
		legacy := make(map[string]string, len(wire.LegacyIMEIBindings))
		for k, v := range wire.LegacyIMEIBindings {
			trimmed := strings.TrimSpace(k)
			if trimmed != "" {
				legacy[trimmed] = normalizeProxyID(v)
			}
		}
		for cid, cb := range c.CardBindings {
			if normalizeProxyID(cb.ProxyID) == ModeDirect && cb.IMEI != "" {
				if legacyPID, ok := legacy[cb.IMEI]; ok && legacyPID != ModeDirect {
					cb.ProxyID = legacyPID
					c.CardBindings[cid] = cb
				}
			}
		}
		if normalizeProxyID(c.DefaultProxyID) == ModeDirect && rawDefaultIMEI != "" {
			if legacyPID, ok := legacy[rawDefaultIMEI]; ok && legacyPID != ModeDirect {
				c.DefaultProxyID = legacyPID
			}
		}
	}
	return nil
}

func (c *PoolConfig) Normalize() {
	if c.Version <= 0 {
		c.Version = PoolConfigVersion
	}
	c.DefaultIMEI = strings.TrimSpace(c.DefaultIMEI)
	if c.DefaultIMEI == "" {
		c.DefaultIMEI = PresetDefaultIMEI
	}
	c.DefaultProxyID = normalizeProxyID(c.DefaultProxyID)
	if c.CardBindings == nil {
		c.CardBindings = map[string]CardBinding{}
	}
	for k, v := range c.CardBindings {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" {
			delete(c.CardBindings, k)
			continue
		}
		v.CardID = trimmed
		v.IMEI = strings.TrimSpace(v.IMEI)
		v.ProxyID = normalizeProxyID(v.ProxyID)
		c.CardBindings[trimmed] = v
	}
	for i := range c.Profiles {
		c.Profiles[i] = c.Profiles[i].Normalized()
	}
	if c.Subscriptions == nil {
		c.Subscriptions = []SubscriptionSource{}
	}
	for i := range c.Subscriptions {
		c.Subscriptions[i].ID = strings.TrimSpace(c.Subscriptions[i].ID)
		c.Subscriptions[i].Name = strings.TrimSpace(c.Subscriptions[i].Name)
		c.Subscriptions[i].URL = strings.TrimSpace(c.Subscriptions[i].URL)
		c.Subscriptions[i].UpdatedAt = strings.TrimSpace(c.Subscriptions[i].UpdatedAt)
		c.Subscriptions[i].LastError = strings.TrimSpace(c.Subscriptions[i].LastError)
	}
}

func normalizeProxyID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" || strings.EqualFold(id, ModeDirect) {
		return ModeDirect
	}
	return id
}

func (c PoolConfig) FindProfile(id string) (*Profile, bool) {
	id = strings.TrimSpace(id)
	for i := range c.Profiles {
		if c.Profiles[i].ID == id {
			cp := c.Profiles[i].Normalized()
			return &cp, true
		}
	}
	return nil, false
}

func (c PoolConfig) Clone() PoolConfig {
	c.Normalize()
	out := PoolConfig{
		Version:        c.Version,
		DefaultIMEI:    c.DefaultIMEI,
		DefaultProxyID: c.DefaultProxyID,
		Profiles:       make([]Profile, len(c.Profiles)),
		Subscriptions:  make([]SubscriptionSource, len(c.Subscriptions)),
		CardBindings:   make(map[string]CardBinding, len(c.CardBindings)),
	}
	copy(out.Profiles, c.Profiles)
	copy(out.Subscriptions, c.Subscriptions)
	for k, v := range c.CardBindings {
		out.CardBindings[k] = v
	}
	return out
}

func (c PoolConfig) IsProfileBound(id string) bool {
	id = strings.TrimSpace(id)
	if id == "" || strings.EqualFold(id, ModeDirect) {
		return false
	}
	if normalizeProxyID(c.DefaultProxyID) == id {
		return true
	}
	for _, cb := range c.CardBindings {
		if normalizeProxyID(cb.ProxyID) == id {
			return true
		}
	}
	return false
}

func generateProfileID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "proxy-local"
	}
	return fmt.Sprintf("proxy-%x", b[:])
}

func (c *PoolConfig) UpsertProfile(p Profile) (Profile, error) {
	c.Normalize()
	p = p.Normalized()
	if p.ID == "" {
		p.ID = generateProfileID()
	}
	if err := p.Validate(); err != nil {
		return Profile{}, err
	}
	for i := range c.Profiles {
		if c.Profiles[i].ID == p.ID {
			c.Profiles[i] = p
			return p, nil
		}
	}
	c.Profiles = append(c.Profiles, p)
	return p, nil
}

func (c *PoolConfig) DeleteProfile(id string) error {
	c.Normalize()
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if c.IsProfileBound(id) {
		return ErrProfileInUse
	}
	next := c.Profiles[:0]
	for _, item := range c.Profiles {
		if item.ID != id {
			next = append(next, item)
		}
	}
	c.Profiles = next
	return nil
}

func (c *PoolConfig) SaveBinding(cardID, imei, proxyID string) error {
	c.Normalize()
	cardID = strings.TrimSpace(cardID)
	imei = strings.TrimSpace(imei)
	proxyID = normalizeProxyID(proxyID)
	if imei != "" {
		if err := ValidateIMEI(imei); err != nil {
			return err
		}
	}
	if proxyID != ModeDirect {
		if _, ok := c.FindProfile(proxyID); !ok {
			return ErrProfileNotFound
		}
	}
	if cardID != "" {
		c.CardBindings[cardID] = CardBinding{
			CardID:  cardID,
			IMEI:    imei,
			ProxyID: proxyID,
		}
	} else {
		if imei == "" {
			c.DefaultIMEI = PresetDefaultIMEI
		} else {
			c.DefaultIMEI = imei
		}
		c.DefaultProxyID = proxyID
	}
	return nil
}

// RemoveCardBinding deletes the saved ICCID binding (or resets the default
// local binding to Direct + PresetDefaultIMEI when cardID is empty).
func (c *PoolConfig) RemoveCardBinding(cardID string) bool {
	c.Normalize()
	cardID = strings.TrimSpace(cardID)
	if cardID == "" {
		changed := c.DefaultIMEI != PresetDefaultIMEI || normalizeProxyID(c.DefaultProxyID) != ModeDirect
		c.DefaultIMEI = PresetDefaultIMEI
		c.DefaultProxyID = ModeDirect
		return changed
	}
	if _, ok := c.CardBindings[cardID]; ok {
		delete(c.CardBindings, cardID)
		return true
	}
	return false
}

// ResolveForCard resolves the mandatory 15-digit local registration IMEI and
// bound egress proxy profile strictly by SIM ICCID (CardID), with
// DefaultProxyID and DefaultIMEI / PresetDefaultIMEI as fallback for unmatched
// cards. IMEI never indexes or overrides egress routing. If a non-direct proxy
// ID is bound but missing from Profiles, it fails closed with
// ErrProfileNotFound instead of falling back to direct.
func (c PoolConfig) ResolveForCard(cardID, explicitIMEI string) (effectiveIMEI string, proxyID string, profile *Profile, err error) {
	c.Normalize()
	cardID = strings.TrimSpace(cardID)
	explicitIMEI = strings.TrimSpace(explicitIMEI)

	cardBind, hasCard := c.CardBindings[cardID]
	switch {
	case explicitIMEI != "":
		effectiveIMEI = explicitIMEI
	case hasCard && cardBind.IMEI != "":
		effectiveIMEI = cardBind.IMEI
	case c.DefaultIMEI != "":
		effectiveIMEI = c.DefaultIMEI
	default:
		effectiveIMEI = PresetDefaultIMEI
	}
	if err := ValidateIMEI(effectiveIMEI); err != nil {
		return "", "", nil, err
	}

	if hasCard {
		proxyID = normalizeProxyID(cardBind.ProxyID)
	} else {
		proxyID = normalizeProxyID(c.DefaultProxyID)
	}
	if proxyID == ModeDirect {
		return effectiveIMEI, ModeDirect, nil, nil
	}
	prof, ok := c.FindProfile(proxyID)
	if !ok {
		return effectiveIMEI, proxyID, nil, ErrProfileNotFound
	}
	if err := prof.Validate(); err != nil {
		return effectiveIMEI, proxyID, nil, err
	}
	return effectiveIMEI, proxyID, prof, nil
}

// ValidateIMEI checks that imei is a non-empty 15-digit Luhn-valid IMEI.
func ValidateIMEI(imei string) error {
	imei = strings.TrimSpace(imei)
	if len(imei) != 15 {
		return ErrInvalidIMEI
	}
	sum := 0
	for i := 0; i < 15; i++ {
		ch := imei[i]
		if ch < '0' || ch > '9' {
			return ErrInvalidIMEI
		}
		d := int(ch - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	if sum%10 != 0 {
		return ErrInvalidIMEI
	}
	return nil
}

// GenerateValidIMEI synthesizes a Luhn-valid 15-digit smartphone IMEI for local
// VoWiFi testing/configuration when the user taps Generate IMEI.
func GenerateValidIMEI() (string, error) {
	// GSMA standard TAC prefix (35 = BABT allocation, widely accepted by 3GPP ePDGs).
	const tac = "35824005"
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", err
	}
	var b strings.Builder
	b.Grow(15)
	b.WriteString(tac)
	for _, v := range rnd {
		b.WriteByte('0' + (v % 10))
	}
	base14 := b.String()
	sum := 0
	for i := 0; i < 14; i++ {
		d := int(base14[i] - '0')
		if i%2 == 1 {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	check := (10 - (sum % 10)) % 10
	b.WriteByte(byte('0' + check))
	return b.String(), nil
}

func (p Profile) Normalized() Profile {
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.Type = strings.ToLower(strings.TrimSpace(p.Type))
	p.SubscriptionID = strings.TrimSpace(p.SubscriptionID)
	p.Server = strings.TrimSpace(p.Server)
	p.Username = strings.TrimSpace(p.Username)
	p.Value = strings.TrimSpace(p.Value)
	if p.Type == "" {
		if p.Value != "" {
			p.Type = ProfileTypeNode
		} else {
			p.Type = ProfileTypeSOCKS5
		}
	}
	if p.Name == "" {
		if p.Type == ProfileTypeSOCKS5 && p.Server != "" {
			p.Name = fmt.Sprintf("SOCKS5 %s:%d", p.Server, p.Port)
		} else if p.Type == ProfileTypeNode && p.Value != "" {
			if _, inferred, err := parseProfileHops(p); err == nil && inferred != "" {
				p.Name = inferred
			} else {
				p.Name = "Proxy Node"
			}
		}
	}
	return p
}

func (p Profile) Validate() error {
	_, _, err := parseProfileHops(p.Normalized())
	return err
}

// RedactedSummary returns a UI-safe display summary containing zero credentials.
func (p Profile) RedactedSummary() string {
	p = p.Normalized()
	hops, _, err := parseProfileHops(p)
	if err != nil || len(hops) == 0 {
		if p.Type == ProfileTypeSOCKS5 {
			return fmt.Sprintf("SOCKS5 · %s:%d", p.Server, p.Port)
		}
		return "Invalid proxy configuration"
	}
	last := hops[len(hops)-1]
	proto := strings.ToUpper(last.Kind)
	if proto == "SOCKS" {
		proto = "SOCKS5"
	}
	if len(hops) > 1 {
		return fmt.Sprintf("%s (%d hops) · %s:%d", proto, len(hops), last.Server, last.Port)
	}
	return fmt.Sprintf("%s · %s:%d", proto, last.Server, last.Port)
}

type parsedHop struct {
	Kind       string
	Name       string
	Server     string
	Port       uint16
	Username   string
	Password   string
	Method     string
	UUID       string
	Security   string
	AlterID    int
	UDPOverTCP bool
	TLS        *parsedTLS
	WS         *parsedWS
}

type parsedTLS struct {
	Enabled    bool
	ServerName string
	Insecure   bool
	ALPN       []string
}

type parsedWS struct {
	Path string
	Host string
}

func parseProfileHops(p Profile) ([]parsedHop, string, error) {
	if len(p.Value) > maxConfigBytes || !utf8.ValidString(p.Value) || !utf8.ValidString(p.Server) {
		return nil, "", ErrInvalidProfile
	}
	switch p.Type {
	case ProfileTypeSOCKS5:
		if err := validateEndpoint(p.Server, p.Port); err != nil {
			return nil, "", err
		}
		if (p.Username == "") != (p.Password == "") && p.Password != "" && p.Username == "" {
			return nil, "", ErrInvalidProfile
		}
		hop := parsedHop{
			Kind:     "socks",
			Name:     p.Name,
			Server:   stripBrackets(p.Server),
			Port:     uint16(p.Port),
			Username: p.Username,
			Password: p.Password,
		}
		return []parsedHop{hop}, hop.Name, nil

	case ProfileTypeNode:
		raw := strings.TrimSpace(p.Value)
		if raw == "" {
			return nil, "", ErrInvalidProfile
		}
		if strings.HasPrefix(raw, "{") {
			hop, err := parseOutboundJSON(raw)
			if err != nil {
				return nil, "", err
			}
			return []parsedHop{hop}, hop.Name, nil
		}
		lines := splitNonEmptyLines(raw)
		if len(lines) == 0 || len(lines) > maxHops {
			return nil, "", ErrInvalidProfile
		}
		hops := make([]parsedHop, 0, len(lines))
		inferredName := ""
		for _, line := range lines {
			hop, err := parseSingleNode(line)
			if err != nil {
				return nil, "", err
			}
			if hop.Name != "" {
				inferredName = hop.Name
			}
			hops = append(hops, hop)
		}
		return hops, inferredName, nil

	default:
		return nil, "", ErrInvalidProfile
	}
}

func parseSingleNode(raw string) (parsedHop, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "{") {
		return parseOutboundJSON(raw)
	}
	scheme, _, ok := strings.Cut(raw, "://")
	if !ok {
		return parsedHop{}, ErrInvalidProfile
	}
	switch strings.ToLower(strings.TrimSpace(scheme)) {
	case "socks", "socks5", "socks5h":
		return parseSOCKSURI(raw)
	case "ss":
		return parseShadowsocksURI(raw)
	case "trojan":
		return parseTrojanURI(raw)
	case "vless":
		return parseVLESSURI(raw)
	case "vmess":
		return parseVMessURI(raw)
	default:
		return parsedHop{}, ErrInvalidProfile
	}
}

func parseSOCKSURI(raw string) (parsedHop, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return parsedHop{}, ErrInvalidProfile
	}
	port := 1080
	if u.Port() != "" {
		port, err = strconv.Atoi(u.Port())
		if err != nil {
			return parsedHop{}, ErrInvalidProfile
		}
	}
	if err := validateEndpoint(u.Hostname(), port); err != nil {
		return parsedHop{}, err
	}
	var user, pass string
	if u.User != nil {
		user = u.User.Username()
		pass, _ = u.User.Password()
	}
	name, _ := url.QueryUnescape(u.Fragment)
	return parsedHop{
		Kind:     "socks",
		Name:     strings.TrimSpace(name),
		Server:   u.Hostname(),
		Port:     uint16(port),
		Username: user,
		Password: pass,
	}, nil
}

func parseShadowsocksURI(raw string) (parsedHop, error) {
	body := raw[len("ss://"):]
	var fragment string
	if idx := strings.IndexByte(body, '#'); idx >= 0 {
		fragment, _ = url.QueryUnescape(body[idx+1:])
		body = body[:idx]
	}
	var rawQuery string
	if idx := strings.IndexByte(body, '?'); idx >= 0 {
		rawQuery = body[idx+1:]
		body = body[:idx]
	}
	body = strings.TrimSuffix(body, "/")

	var credentials, address string
	if idx := strings.LastIndexByte(body, '@'); idx >= 0 {
		credentials, address = body[:idx], body[idx+1:]
		if !strings.Contains(credentials, ":") {
			decoded, err := decodeFlexibleBase64(credentials)
			if err != nil {
				return parsedHop{}, ErrInvalidProfile
			}
			credentials = decoded
		} else {
			if unesc, err := url.PathUnescape(credentials); err == nil {
				credentials = unesc
			}
		}
	} else {
		decoded, err := decodeFlexibleBase64(body)
		if err != nil {
			return parsedHop{}, ErrInvalidProfile
		}
		var found bool
		credentials, address, found = strings.Cut(decoded, "@")
		if !found {
			return parsedHop{}, ErrInvalidProfile
		}
	}
	method, password, ok := strings.Cut(credentials, ":")
	host, portStr, splitErr := net.SplitHostPort(address)
	port, portErr := strconv.Atoi(portStr)
	if !ok || strings.TrimSpace(method) == "" || password == "" || splitErr != nil || portErr != nil {
		return parsedHop{}, ErrInvalidProfile
	}
	if err := validateEndpoint(host, port); err != nil {
		return parsedHop{}, err
	}
	q, _ := url.ParseQuery(rawQuery)
	if q.Get("plugin") != "" {
		// SIP003 external plugin binaries are disallowed on mobile/desktop clients.
		return parsedHop{}, ErrInvalidProfile
	}
	uot := isTruthyFlag(q.Get("uot")) || isTruthyFlag(q.Get("udp-over-tcp")) || isTruthyFlag(q.Get("udp_over_tcp"))
	return parsedHop{
		Kind:       "shadowsocks",
		Name:       strings.TrimSpace(fragment),
		Server:     stripBrackets(host),
		Port:       uint16(port),
		Method:     strings.TrimSpace(method),
		Password:   password,
		UDPOverTCP: uot,
	}, nil
}

func parseTrojanURI(raw string) (parsedHop, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil {
		return parsedHop{}, ErrInvalidProfile
	}
	password := u.User.Username()
	if p2, hasColon := u.User.Password(); hasColon {
		password = password + ":" + p2
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || password == "" {
		return parsedHop{}, ErrInvalidProfile
	}
	if err := validateEndpoint(u.Hostname(), port); err != nil {
		return parsedHop{}, err
	}
	q := u.Query()
	sni := firstNonEmptyStr(q.Get("sni"), q.Get("peer"), u.Hostname())
	insecure := isTruthyFlag(q.Get("allowInsecure")) || isTruthyFlag(q.Get("insecure"))
	ws, err := parseQueryWS(q)
	if err != nil {
		return parsedHop{}, err
	}
	name, _ := url.QueryUnescape(u.Fragment)
	return parsedHop{
		Kind:     "trojan",
		Name:     strings.TrimSpace(name),
		Server:   u.Hostname(),
		Port:     uint16(port),
		Password: password,
		TLS: &parsedTLS{
			Enabled:    true,
			ServerName: sni,
			Insecure:   insecure,
			ALPN:       splitCSV(q.Get("alpn")),
		},
		WS: ws,
	}, nil
}

func parseVLESSURI(raw string) (parsedHop, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User == nil {
		return parsedHop{}, ErrInvalidProfile
	}
	uuid := strings.TrimSpace(u.User.Username())
	port, err := strconv.Atoi(u.Port())
	if err != nil || !isValidUUID(uuid) {
		return parsedHop{}, ErrInvalidProfile
	}
	if err := validateEndpoint(u.Hostname(), port); err != nil {
		return parsedHop{}, err
	}
	q := u.Query()
	if flow := strings.TrimSpace(q.Get("flow")); flow != "" {
		return parsedHop{}, ErrInvalidProfile
	}
	var tlsOpt *parsedTLS
	sec := strings.ToLower(strings.TrimSpace(q.Get("security")))
	switch sec {
	case "", "none":
	case "tls":
		tlsOpt = &parsedTLS{
			Enabled:    true,
			ServerName: firstNonEmptyStr(q.Get("sni"), u.Hostname()),
			Insecure:   isTruthyFlag(q.Get("allowInsecure")) || isTruthyFlag(q.Get("insecure")),
			ALPN:       splitCSV(q.Get("alpn")),
		}
	default:
		return parsedHop{}, ErrInvalidProfile
	}
	ws, err := parseQueryWS(q)
	if err != nil {
		return parsedHop{}, err
	}
	name, _ := url.QueryUnescape(u.Fragment)
	return parsedHop{
		Kind:   "vless",
		Name:   strings.TrimSpace(name),
		Server: u.Hostname(),
		Port:   uint16(port),
		UUID:   uuid,
		TLS:    tlsOpt,
		WS:     ws,
	}, nil
}

func parseVMessURI(raw string) (parsedHop, error) {
	encoded := strings.TrimSpace(strings.TrimPrefix(raw, "vmess://"))
	decoded, err := decodeFlexibleBase64(encoded)
	if err != nil {
		return parsedHop{}, ErrInvalidProfile
	}
	var v struct {
		PS   string `json:"ps"`
		Add  string `json:"add"`
		Port any    `json:"port"`
		ID   string `json:"id"`
		Aid  any    `json:"aid"`
		Scy  string `json:"scy"`
		Net  string `json:"net"`
		Host string `json:"host"`
		Path string `json:"path"`
		TLS  string `json:"tls"`
		SNI  string `json:"sni"`
		ALPN string `json:"alpn"`
	}
	if err := json.Unmarshal([]byte(decoded), &v); err != nil {
		return parsedHop{}, ErrInvalidProfile
	}
	port, err := anyToInt(v.Port)
	if err != nil || !isValidUUID(strings.TrimSpace(v.ID)) {
		return parsedHop{}, ErrInvalidProfile
	}
	if err := validateEndpoint(v.Add, port); err != nil {
		return parsedHop{}, err
	}
	aid, _ := anyToInt(v.Aid)
	if aid < 0 || aid > 65535 {
		return parsedHop{}, ErrInvalidProfile
	}
	sec := strings.ToLower(strings.TrimSpace(v.Scy))
	if sec == "" {
		sec = "auto"
	}
	var ws *parsedWS
	switch strings.ToLower(strings.TrimSpace(v.Net)) {
	case "", "tcp":
	case "ws", "websocket":
		path := strings.TrimSpace(v.Path)
		if path == "" {
			path = "/"
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		ws = &parsedWS{Path: path, Host: strings.TrimSpace(v.Host)}
	default:
		return parsedHop{}, ErrInvalidProfile
	}
	var tlsOpt *parsedTLS
	if strings.EqualFold(strings.TrimSpace(v.TLS), "tls") {
		tlsOpt = &parsedTLS{
			Enabled:    true,
			ServerName: firstNonEmptyStr(v.SNI, v.Host, v.Add),
			ALPN:       splitCSV(v.ALPN),
		}
	}
	return parsedHop{
		Kind:     "vmess",
		Name:     strings.TrimSpace(v.PS),
		Server:   stripBrackets(strings.TrimSpace(v.Add)),
		Port:     uint16(port),
		UUID:     strings.TrimSpace(v.ID),
		Security: sec,
		AlterID:  aid,
		TLS:      tlsOpt,
		WS:       ws,
	}, nil
}

func parseOutboundJSON(raw string) (parsedHop, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	var obj struct {
		Type       string          `json:"type"`
		Tag        string          `json:"tag"`
		Server     string          `json:"server"`
		ServerPort int             `json:"server_port"`
		Method     string          `json:"method"`
		Password   string          `json:"password"`
		Username   string          `json:"username"`
		UUID       string          `json:"uuid"`
		Security   string          `json:"security"`
		AlterID    int             `json:"alter_id"`
		Flow       string          `json:"flow"`
		UDPOverTCP json.RawMessage `json:"udp_over_tcp"`
		TLS        *struct {
			Enabled    bool     `json:"enabled"`
			ServerName string   `json:"server_name"`
			Insecure   bool     `json:"insecure"`
			ALPN       []string `json:"alpn"`
		} `json:"tls"`
		Transport *struct {
			Type    string            `json:"type"`
			Path    string            `json:"path"`
			Headers map[string]string `json:"headers"`
		} `json:"transport"`
	}
	var trailing any
	if err := dec.Decode(&obj); err != nil || dec.Decode(&trailing) != io.EOF {
		return parsedHop{}, ErrInvalidProfile
	}
	if err := validateEndpoint(obj.Server, obj.ServerPort); err != nil || obj.Flow != "" {
		return parsedHop{}, ErrInvalidProfile
	}
	hop := parsedHop{
		Kind:   strings.ToLower(strings.TrimSpace(obj.Type)),
		Name:   strings.TrimSpace(obj.Tag),
		Server: stripBrackets(strings.TrimSpace(obj.Server)),
		Port:   uint16(obj.ServerPort),
	}
	if obj.TLS != nil && obj.TLS.Enabled {
		hop.TLS = &parsedTLS{
			Enabled:    true,
			ServerName: firstNonEmptyStr(obj.TLS.ServerName, hop.Server),
			Insecure:   obj.TLS.Insecure,
			ALPN:       obj.TLS.ALPN,
		}
	}
	if obj.Transport != nil && obj.Transport.Type != "" {
		if obj.Transport.Type != "ws" {
			return parsedHop{}, ErrInvalidProfile
		}
		path := strings.TrimSpace(obj.Transport.Path)
		if path == "" {
			path = "/"
		}
		if !strings.HasPrefix(path, "/") {
			return parsedHop{}, ErrInvalidProfile
		}
		hostHdr := ""
		for k, v := range obj.Transport.Headers {
			if strings.EqualFold(k, "Host") {
				hostHdr = strings.TrimSpace(v)
			}
		}
		hop.WS = &parsedWS{Path: path, Host: hostHdr}
	}
	switch hop.Kind {
	case "socks", "socks5":
		hop.Kind = "socks"
		hop.Username = obj.Username
		hop.Password = obj.Password
	case "shadowsocks":
		if strings.TrimSpace(obj.Method) == "" || obj.Password == "" {
			return parsedHop{}, ErrInvalidProfile
		}
		hop.Method = strings.TrimSpace(obj.Method)
		hop.Password = obj.Password
		hop.UDPOverTCP = parseUoTRaw(obj.UDPOverTCP)
	case "trojan":
		if obj.Password == "" {
			return parsedHop{}, ErrInvalidProfile
		}
		hop.Password = obj.Password
		if hop.TLS == nil {
			hop.TLS = &parsedTLS{Enabled: true, ServerName: hop.Server}
		}
	case "vless":
		if !isValidUUID(obj.UUID) {
			return parsedHop{}, ErrInvalidProfile
		}
		hop.UUID = obj.UUID
	case "vmess":
		if !isValidUUID(obj.UUID) || obj.AlterID < 0 || obj.AlterID > 65535 {
			return parsedHop{}, ErrInvalidProfile
		}
		hop.UUID = obj.UUID
		hop.Security = firstNonEmptyStr(obj.Security, "auto")
		hop.AlterID = obj.AlterID
	default:
		return parsedHop{}, ErrInvalidProfile
	}
	return hop, nil
}

func parseUoTRaw(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var b bool
	if json.Unmarshal(raw, &b) == nil {
		return b
	}
	var o struct {
		Enabled bool `json:"enabled"`
	}
	if json.Unmarshal(raw, &o) == nil {
		return o.Enabled
	}
	return false
}

func parseQueryWS(q url.Values) (*parsedWS, error) {
	netType := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(q.Get("type"), q.Get("network"))))
	switch netType {
	case "", "tcp":
		return nil, nil
	case "ws", "websocket":
		path := strings.TrimSpace(q.Get("path"))
		if path == "" {
			path = "/"
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		return &parsedWS{
			Path: path,
			Host: strings.TrimSpace(q.Get("host")),
		}, nil
	default:
		return nil, ErrInvalidProfile
	}
}

func validateEndpoint(host string, port int) error {
	host = stripBrackets(strings.TrimSpace(host))
	if host == "" || port < 1 || port > 65535 || strings.ContainsAny(host, " \t\r\n\x00/") {
		return ErrInvalidProfile
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsUnspecified() || ip.IsMulticast() {
			return ErrInvalidProfile
		}
		return nil
	}
	return nil
}

func stripBrackets(host string) string {
	return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(host), "["), "]")
}

func decodeFlexibleBase64(value string) (string, error) {
	value = strings.TrimSpace(value)
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.RawStdEncoding,
		base64.StdEncoding,
	} {
		if b, err := enc.DecodeString(value); err == nil {
			return string(b), nil
		}
	}
	return "", ErrInvalidProfile
}

func splitNonEmptyLines(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func splitCSV(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func isTruthyFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func isValidUUID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, ch := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if ch != '-' {
				return false
			}
			continue
		}
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') && (ch < 'A' || ch > 'F') {
			return false
		}
	}
	return true
}

func anyToInt(v any) (int, error) {
	switch val := v.(type) {
	case float64:
		return int(val), nil
	case string:
		return strconv.Atoi(strings.TrimSpace(val))
	case json.Number:
		n, err := val.Int64()
		return int(n), err
	default:
		return 0, ErrInvalidProfile
	}
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
