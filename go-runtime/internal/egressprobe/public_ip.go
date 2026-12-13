package egressprobe

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	xproxy "golang.org/x/net/proxy"
)

const (
	DefaultPublicIPEndpoint = "https://ipinfo.io/json"
	publicIPTimeout         = 5 * time.Second
	maxPublicIPBodyBytes    = 64 << 10
)

// PublicIPInfo describes the public exit IP/country observed strictly through an
// isolated loopback SOCKS5 proxy.
type PublicIPInfo struct {
	IP          string `json:"ip"`
	CountryCode string `json:"country_code,omitempty"`
	Region      string `json:"region,omitempty"`
	City        string `json:"city,omitempty"`
	Org         string `json:"org,omitempty"`
	Endpoint    string `json:"endpoint,omitempty"`
}

// LookupPublicIP performs an on-demand public-IP/country lookup strictly routed
// through the provided loopback SOCKS5 proxy URL. It must only be invoked in
// response to an explicit user test action.
func LookupPublicIP(ctx context.Context, proxyURL string) (PublicIPInfo, error) {
	return lookupPublicIP(ctx, proxyURL, DefaultPublicIPEndpoint, nil)
}

func lookupPublicIP(ctx context.Context, proxyURL, endpoint string, tlsConfig *tls.Config) (PublicIPInfo, error) {
	parsedProxy, err := url.Parse(strings.TrimSpace(proxyURL))
	if err != nil || (parsedProxy.Scheme != "socks5" && parsedProxy.Scheme != "socks5h") ||
		parsedProxy.User != nil || parsedProxy.Path != "" || parsedProxy.RawQuery != "" || parsedProxy.Fragment != "" {
		return PublicIPInfo{}, errors.New("public IP lookup requires an isolated loopback SOCKS5 proxy")
	}
	host, _, err := net.SplitHostPort(parsedProxy.Host)
	if err != nil {
		return PublicIPInfo{}, errors.New("public IP lookup requires a host:port loopback SOCKS5 proxy")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.IsLoopback() {
		return PublicIPInfo{}, errors.New("public IP lookup refuses non-loopback SOCKS5 proxies")
	}

	dialTimeout := publicIPTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 && remaining < dialTimeout {
			dialTimeout = remaining
		}
	}
	socksDialer, err := xproxy.SOCKS5("tcp", parsedProxy.Host, nil, &net.Dialer{Timeout: dialTimeout})
	if err != nil {
		return PublicIPInfo{}, fmt.Errorf("create SOCKS5 dialer: %w", err)
	}
	contextDialer, ok := socksDialer.(xproxy.ContextDialer)
	if !ok {
		return PublicIPInfo{}, errors.New("SOCKS5 dialer does not support context dialing")
	}

	probeCtx, cancel := context.WithTimeout(ctx, publicIPTimeout)
	defer cancel()

	transport := &http.Transport{
		Proxy:                 nil, // Never fall back to host env proxy or direct host connection.
		DialContext:           contextDialer.DialContext,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   dialTimeout,
		ResponseHeaderTimeout: dialTimeout,
		TLSClientConfig:       tlsConfig,
	}
	defer transport.CloseIdleConnections()

	request, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return PublicIPInfo{}, fmt.Errorf("build public IP request: %w", err)
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("User-Agent", "mdd-gateway-egress-probe/1")

	client := &http.Client{
		Transport: transport,
		Timeout:   publicIPTimeout,
	}
	response, err := client.Do(request)
	if err != nil {
		return PublicIPInfo{}, fmt.Errorf("query exit public IP via SOCKS5: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return PublicIPInfo{}, fmt.Errorf("public IP endpoint returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxPublicIPBodyBytes))
	if err != nil {
		return PublicIPInfo{}, fmt.Errorf("read public IP response: %w", err)
	}
	var raw struct {
		IP          string `json:"ip"`
		Country     string `json:"country"`
		CountryCode string `json:"country_code"`
		Region      string `json:"region"`
		City        string `json:"city"`
		Org         string `json:"org"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return PublicIPInfo{}, fmt.Errorf("decode public IP response: %w", err)
	}
	parsedIP, err := netip.ParseAddr(strings.TrimSpace(raw.IP))
	if err != nil {
		return PublicIPInfo{}, errors.New("public IP response did not contain a valid IP address")
	}
	cc := strings.ToUpper(strings.TrimSpace(raw.CountryCode))
	if cc == "" {
		cc = strings.ToUpper(strings.TrimSpace(raw.Country))
	}
	return PublicIPInfo{
		IP:          parsedIP.String(),
		CountryCode: cc,
		Region:      strings.TrimSpace(raw.Region),
		City:        strings.TrimSpace(raw.City),
		Org:         strings.TrimSpace(raw.Org),
		Endpoint:    endpoint,
	}, nil
}
