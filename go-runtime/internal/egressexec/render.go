// Package egressexec renders and runs the host-local country exit proxies.
// It deliberately owns no host routes, TUN interfaces, DNS settings, modems, or
// Provider lifecycle. VoWiFi Providers reach each exit only through a literal
// loopback SOCKS5 listener.
package egressexec

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressdesired"
)

const proxyPortBase = 22000

type ExitStatus struct {
	Ready          bool     `json:"ready"`
	Mode           string   `json:"mode,omitempty"`
	Node           string   `json:"node,omitempty"`
	CandidateCount int      `json:"candidate_count,omitempty"`
	Candidates     []string `json:"candidates,omitempty"`
	Error          string   `json:"error,omitempty"`
	HostProxyHost  string   `json:"host_proxy_host,omitempty"`
	ProxyPort      int      `json:"proxy_port,omitempty"`
}

type Status struct {
	AttemptID           string                `json:"attempt_id,omitempty"`
	RequestedAttempt    string                `json:"requested_attempt,omitempty"`
	Outcome             string                `json:"outcome,omitempty"`
	ExecutorID          string                `json:"executor_id,omitempty"`
	ConfigIdentity      string                `json:"config_identity,omitempty"`
	RuntimeConfirmed    bool                  `json:"runtime_confirmed"`
	ObservedAt          time.Time             `json:"observed_at"`
	PendingApply        bool                  `json:"pending_apply,omitempty"`
	SchemaVersion       int                   `json:"schema_version"`
	DesiredGeneration   string                `json:"desired_generation,omitempty"`
	RequestedGeneration string                `json:"requested_generation,omitempty"`
	Ready               bool                  `json:"ready"`
	Error               string                `json:"error,omitempty"`
	Exits               map[string]ExitStatus `json:"exits"`
}

type Rendered struct {
	PolicyIdentity  string
	CountryIdentity map[string]string
	XrayCountries   map[string]bool
	Config          []byte
	XrayConfig      []byte
	XrayPorts       []int
	Status          Status
	Ports           []int
}

func Render(document egressdesired.Document) (Rendered, error) {
	return RenderAtBase(document, proxyPortBase)
}

func RenderAtBase(document egressdesired.Document, portBase int) (Rendered, error) {
	return renderAtBase(document, portBase, nil, nil)
}

func renderAtBase(document egressdesired.Document, portBase int, feeds map[string][]subscriptionNode, running map[string]string) (Rendered, error) {
	result := Rendered{Status: Status{
		SchemaVersion: 1, RequestedGeneration: document.Generation,
		AttemptID: document.AttemptID,
		Exits:     map[string]ExitStatus{},
	}}
	result.CountryIdentity = map[string]string{}
	result.XrayCountries = map[string]bool{}
	policy, _ := json.Marshal(document.Proxy)
	result.PolicyIdentity = fmt.Sprintf("%x", sha256.Sum256(policy))
	if (document.Version != 1 && document.Version != 2) || len(document.Generation) != 64 ||
		portBase < 1024 || portBase+675 > 65535 {
		return result, errors.New("country exit desired document is invalid")
	}
	if !document.Proxy.Enabled {
		result.Status.Ready = true
		result.Status.DesiredGeneration = document.Generation
		payload, err := json.MarshalIndent(baseConfig(nil, nil, nil), "", "  ")
		result.Config = append(payload, '\n')
		return result, err
	}
	for country, selection := range document.RecoverySelections {
		exit, exists := document.Proxy.Exits[country]
		if selection.Validate() != nil || country != selection.Country || !exists || !exit.Enabled || exit.Mode == "direct" ||
			document.Proxy.Profiles[exit.ProfileID].Type != "subscription" || (exit.PinnedNode != "" && exit.PinMode != "prefer") ||
			selection.ConfigRevision != document.EgressConfigRevision || selection.CatalogRevision != document.CatalogRevision {
			return result, errors.New("exit recovery selection does not match desired policy")
		}
	}

	var inbounds, outbounds, rules []map[string]any
	bridges := &xhttpBridges{reserved: map[int]bool{}}
	for port := portBase; port <= portBase+675; port++ {
		bridges.reserved[port] = true
	}
	allReady := true
	for _, country := range sortedCountries(document.Proxy.Exits) {
		exit := document.Proxy.Exits[country]
		if !exit.Enabled {
			continue
		}
		status := ExitStatus{HostProxyHost: "127.0.0.1", ProxyPort: countryProxyPort(country, portBase)}
		profile, mode, err := effectiveProfile(document.Proxy, exit)
		status.Mode = mode
		countryBridges := bridges.clone()
		if err == nil {
			var built []map[string]any
			if profile.Type == "existing" {
				built, status.Node, err = renderExisting(document.Proxy.ExistingSingboxConfig, profile.OutboundTag, "exit-"+country, document.ExistingConfigSHA256)
			} else if profile.Type == "subscription" {
				pinned, pinMode := exit.PinnedNode, exit.PinMode
				if selection, ok := document.RecoverySelections[country]; ok {
					// Exact runtime choice, not a rewrite of the user's pin policy.
					pinned, pinMode = selection.ToNode, "lock"
				}
				built, status.Candidates, status.Node, err = subscriptionPoolWithBridges(feeds[exit.ProfileID], exit.Keywords, "exit-"+country, pinned, pinMode, running[country], countryBridges)
				status.CandidateCount = len(status.Candidates)
			} else {
				built, status.Node, err = renderProfileWithBridges(profile, mode, "exit-"+country, countryBridges)
			}
			if err == nil {
				result.XrayCountries[country] = len(countryBridges.outbounds) > len(bridges.outbounds)
				identity, _ := json.Marshal(struct {
					Outbounds []map[string]any
					Xray      []map[string]any
				}{built, countryBridges.outbounds[len(bridges.outbounds):]})
				result.CountryIdentity[country] = fmt.Sprintf("%x", sha256.Sum256(identity))
				bridges = countryBridges
				outbounds = append(outbounds, built...)
				inboundTag := "proxy-" + country
				inbounds = append(inbounds, map[string]any{
					"type": "socks", "tag": inboundTag, "listen": "127.0.0.1",
					"listen_port": status.ProxyPort, "udp_timeout": "2m",
				})
				rules = append(rules, map[string]any{
					"inbound": []string{inboundTag}, "action": "route", "outbound": "exit-" + country,
				})
				result.Ports = append(result.Ports, status.ProxyPort)
				status.Ready = true
				if profile.RuntimeError != "" {
					// Keep the relay route in sing-box; only this exit reports the outage.
					status.Ready = false
					status.Error = profile.RuntimeError
					status.HostProxyHost, status.ProxyPort = "", 0
				}
			}
		}
		if err != nil {
			allReady = false
			status.Error = err.Error()
			status.HostProxyHost, status.ProxyPort = "", 0
		}
		if !status.Ready {
			allReady = false
		}
		result.Status.Exits[country] = status
	}
	if len(result.Status.Exits) == 0 {
		allReady = false
		result.Status.Error = "no enabled country exit"
	}
	result.Status.Ready = allReady
	if !allReady {
		result.Status.Error = "one or more country exits are unavailable"
	}
	config := baseConfig(inbounds, outbounds, rules)
	payload, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return result, err
	}
	result.Config = append(payload, '\n')
	result.XrayConfig, err = bridges.config()
	for _, inbound := range bridges.inbounds {
		result.XrayPorts = append(result.XrayPorts, inbound["port"].(int))
	}
	return result, err
}

func baseConfig(inbounds, outbounds, rules []map[string]any) map[string]any {
	if inbounds == nil {
		inbounds = []map[string]any{}
	}
	if outbounds == nil {
		outbounds = []map[string]any{}
	}
	if rules == nil {
		rules = []map[string]any{}
	}
	return map[string]any{
		"log": map[string]any{"disabled": false, "level": "warn"},
		// Use the system resolver configuration, not resolved's default-link
		// DBus path: the default route may have no DNS while another link does.
		"dns":      map[string]any{"servers": []map[string]any{{"type": "local", "tag": "dns-bootstrap", "prefer_go": true}}},
		"inbounds": inbounds, "outbounds": outbounds,
		"route": map[string]any{"rules": rules, "default_domain_resolver": "dns-bootstrap"},
	}
}

func effectiveProfile(config egressconfig.Config, exit egressconfig.Exit) (egressconfig.Profile, string, error) {
	if exit.Mode == "direct" {
		return egressconfig.Profile{Name: "Direct", Type: "direct"}, "direct", nil
	}
	profile, ok := config.Profiles[exit.ProfileID]
	if !ok {
		return profile, "", errors.New("country exit references an unknown profile")
	}
	// The fixed relay endpoint is always renderable; lease availability is
	// reported on the exit status instead of changing the shared route.
	if profile.RuntimeMode == "cellular_sim" && profile.Type == "socks5" {
		return profile, "cellular_sim", nil
	}
	if profile.RuntimeError != "" {
		return profile, "cellular_sim", errors.New(profile.RuntimeError)
	}
	switch profile.Type {
	case "node", "socks5":
		return profile, "manual", nil
	case "subscription":
		return profile, "subscription", nil
	case "existing":
		return profile, "existing", nil
	case "cellular_sim":
		return profile, "cellular_sim", errors.New("cellular SIM exit has no Go data-session route")
	default:
		return profile, profile.Type, errors.New("country exit profile type is unsupported")
	}
}

func renderProfile(profile egressconfig.Profile, mode, finalTag string) ([]map[string]any, string, error) {
	return renderProfileWithBridges(profile, mode, finalTag, nil)
}

func renderProfileWithBridges(profile egressconfig.Profile, mode, finalTag string, bridges *xhttpBridges) ([]map[string]any, string, error) {
	if profile.Type == "direct" {
		return []map[string]any{{"type": "direct", "tag": finalTag}}, profile.Name, nil
	}
	if profile.Type == "socks5" {
		outbound := map[string]any{
			"type": "socks", "tag": finalTag, "version": "5",
			"server": profile.Server, "server_port": profile.Port,
		}
		if profile.Username != "" {
			outbound["username"] = profile.Username
		}
		if profile.Password != "" {
			outbound["password"] = profile.Password
		}
		return []map[string]any{outbound}, profile.Name, nil
	}
	if profile.Type != "node" {
		return nil, "", fmt.Errorf("%s profile execution is unavailable", mode)
	}
	hops := splitNonemptyLines(profile.Value)
	if len(hops) == 0 || len(hops) > 4 {
		return nil, "", errors.New("node profile must contain between one and four hops")
	}
	result := make([]map[string]any, 0, len(hops))
	previous := ""
	for index, raw := range hops {
		tag := finalTag
		if index != len(hops)-1 {
			tag = finalTag + "-hop-" + strconv.Itoa(index+1)
		}
		var outbound map[string]any
		var err error
		if strings.HasPrefix(strings.ToLower(raw), "vless://") {
			var node subscriptionNode
			node, err = parseVLESSLink(raw)
			if err == nil && strings.EqualFold(node.Network, "xhttp") {
				if index != 0 || bridges == nil {
					err = errors.New("XHTTP requires its managed bridge and must be the first hop")
				} else {
					outbound, err = bridges.outbound(node, tag, finalTag+"/manual-first-hop")
				}
			} else if err == nil {
				outbound, err = node.outbound(tag)
			}
		} else {
			outbound, err = parseNode(raw, tag)
		}
		if err != nil {
			return nil, "", fmt.Errorf("node hop %d: %w", index+1, err)
		}
		if previous != "" {
			outbound["detour"] = previous
		}
		result = append(result, outbound)
		previous = tag
	}
	return result, profile.Name, nil
}

func parseNode(raw, tag string) (map[string]any, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "{") {
		var outbound map[string]any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		var trailing any
		if err := decoder.Decode(&outbound); err != nil || len(outbound) == 0 || decoder.Decode(&trailing) != io.EOF {
			return nil, errors.New("raw sing-box outbound is invalid")
		}
		kind, ok := outbound["type"].(string)
		if !ok || strings.TrimSpace(kind) == "" {
			return nil, errors.New("raw sing-box outbound has no type")
		}
		outbound["tag"] = tag
		return outbound, nil
	}
	scheme := strings.ToLower(strings.SplitN(raw, "://", 2)[0])
	switch scheme {
	case "ss":
		return parseShadowsocks(raw, tag)
	case "socks", "socks5":
		return parseSOCKS(raw, tag)
	default:
		return nil, fmt.Errorf("unsupported node scheme %q", scheme)
	}
}

func parseSOCKS(raw, tag string) (map[string]any, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return nil, errors.New("SOCKS5 node is invalid")
	}
	port := 1080
	if parsed.Port() != "" {
		port, err = strconv.Atoi(parsed.Port())
	}
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("SOCKS5 node port is invalid")
	}
	outbound := map[string]any{
		"type": "socks", "tag": tag, "version": "5",
		"server": parsed.Hostname(), "server_port": port,
	}
	if parsed.User != nil {
		outbound["username"] = parsed.User.Username()
		if password, ok := parsed.User.Password(); ok {
			outbound["password"] = password
		}
	}
	return outbound, nil
}

func parseShadowsocks(raw, tag string) (map[string]any, error) {
	body := strings.TrimPrefix(raw, "ss://")
	if index := strings.IndexAny(body, "?#"); index >= 0 {
		body = body[:index]
	}
	var credentials, address string
	if index := strings.LastIndex(body, "@"); index >= 0 {
		credentials, address = body[:index], body[index+1:]
		if !strings.Contains(credentials, ":") {
			decoded, err := decodeBase64(credentials)
			if err != nil {
				return nil, errors.New("Shadowsocks credentials are invalid")
			}
			credentials = decoded
		}
	} else {
		decoded, err := decodeBase64(body)
		if err != nil {
			return nil, errors.New("Shadowsocks node is invalid")
		}
		var found bool
		credentials, address, found = strings.Cut(decoded, "@")
		if !found {
			return nil, errors.New("Shadowsocks node has no server address")
		}
	}
	method, password, ok := strings.Cut(credentials, ":")
	host, portText, addressErr := net.SplitHostPort(address)
	port, portErr := strconv.Atoi(portText)
	if !ok || method == "" || password == "" || addressErr != nil || host == "" || portErr != nil || port < 1 || port > 65535 {
		return nil, errors.New("Shadowsocks node fields are invalid")
	}
	return map[string]any{
		"type": "shadowsocks", "tag": tag, "server": host, "server_port": port,
		"method": method, "password": password, "udp_fragment": true,
	}, nil
}

func decodeBase64(value string) (string, error) {
	value = strings.TrimSpace(value)
	for _, encoding := range []*base64.Encoding{base64.RawURLEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.StdEncoding} {
		if payload, err := encoding.DecodeString(value); err == nil {
			return string(payload), nil
		}
	}
	return "", errors.New("invalid base64")
}

func countryProxyPort(country string, base int) int {
	return base + int(country[0]-'a')*26 + int(country[1]-'a')
}

func splitNonemptyLines(value string) []string {
	var result []string
	for _, line := range strings.Split(strings.TrimSpace(value), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			result = append(result, line)
		}
	}
	return result
}

func sortedCountries(exits map[string]egressconfig.Exit) []string {
	result := make([]string, 0, len(exits))
	for country := range exits {
		result = append(result, country)
	}
	for i := 1; i < len(result); i++ {
		for j := i; j > 0 && result[j] < result[j-1]; j-- {
			result[j], result[j-1] = result[j-1], result[j]
		}
	}
	return result
}
