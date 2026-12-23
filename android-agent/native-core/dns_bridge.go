package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// DnsResolveFunc resolves a hostname via Android's Java ConnectivityManager / Network.getAllByName.
type DnsResolveFunc func(host string) ([]string, error)

// DnsBridge bridges Android DNS resolution into Go's net.DefaultResolver and
// explicit ResolveContext / HTTP transports because GOOS=android lacks /etc/resolv.conf.
type DnsBridge struct {
	mu              sync.RWMutex
	closed          bool
	resolveFn       DnsResolveFunc
	fallbackServers []string
	inflight        sync.WaitGroup
}

var (
	globalDnsMu         sync.RWMutex
	globalDnsBridge     *DnsBridge
	installedDnsBridges []*DnsBridge
	installOnce         sync.Once
)

func NewDnsBridge(resolveFn DnsResolveFunc, servers []string) *DnsBridge {
	b := &DnsBridge{resolveFn: resolveFn}
	b.SetServers(servers)
	return b
}

// Close clears the resolve callback and waits for any in-flight JNI callback
// invocations to finish so closed runtimes retain no freed callback closures.
func (b *DnsBridge) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.closed = true
	b.resolveFn = nil
	b.mu.Unlock()
	b.inflight.Wait()
}

func (b *DnsBridge) SetServers(servers []string) {
	cleaned := make([]string, 0, len(servers))
	for _, s := range servers {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(s); err == nil {
			cleaned = append(cleaned, s)
			continue
		}
		if addr, err := netip.ParseAddr(strings.Trim(s, "[]")); err == nil {
			cleaned = append(cleaned, net.JoinHostPort(addr.String(), "53"))
		}
	}
	b.mu.Lock()
	b.fallbackServers = cleaned
	b.mu.Unlock()
}

func (b *DnsBridge) Servers() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.fallbackServers) == 0 {
		return []string{"8.8.8.8:53", "1.1.1.1:53"}
	}
	return append([]string(nil), b.fallbackServers...)
}

func (b *DnsBridge) ResolveContext(ctx context.Context, network, host string) ([]netip.Addr, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return nil, errors.New("empty hostname")
	}
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		if matchesIPFamily(addr, network) {
			return []netip.Addr{addr}, nil
		}
		return nil, fmt.Errorf("address %s does not match network %s", addr, network)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	b.mu.RLock()
	var fn DnsResolveFunc
	if !b.closed && b.resolveFn != nil {
		fn = b.resolveFn
		b.inflight.Add(1)
	}
	b.mu.RUnlock()

	if fn != nil {
		var ips []string
		var fnErr error
		func() {
			defer b.inflight.Done()
			ips, fnErr = fn(host)
		}()
		if fnErr == nil && len(ips) > 0 {
			addrs := filterAddrs(ips, network)
			if len(addrs) > 0 {
				return addrs, nil
			}
		}
	}

	resolver := b.fallbackResolver()
	addrs, err := resolver.LookupNetIP(ctx, ipNetwork(network), host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no addresses resolved for %s", host)
	}
	return addrs, nil
}

func (b *DnsBridge) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, network, address)
	}
	addrs, err := b.ResolveContext(ctx, network, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var lastErr error
	for _, addr := range addrs {
		conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if dialErr == nil {
			return conn, nil
		}
		lastErr = dialErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("failed to dial %s", address)
	}
	return nil, lastErr
}

func (b *DnsBridge) HTTPClient(timeout time.Duration, rootCAs *x509.CertPool) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	transport := &http.Transport{
		DialContext: b.DialContext,
		TLSClientConfig: &tls.Config{
			RootCAs:    rootCAs,
			MinVersion: tls.VersionTLS12,
		},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
	}
}

func (b *DnsBridge) fallbackResolver() *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			servers := b.Servers()
			dialer := &net.Dialer{Timeout: 4 * time.Second}
			var lastErr error
			for _, server := range servers {
				conn, err := dialer.DialContext(ctx, network, server)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("no DNS servers available")
			}
			return nil, lastErr
		},
	}
}

// InstallGlobalDnsBridge hooks net.DefaultResolver for Android where /etc/resolv.conf is absent.
func InstallGlobalDnsBridge(bridge *DnsBridge) {
	globalDnsMu.Lock()
	if bridge != nil {
		filtered := installedDnsBridges[:0]
		for _, item := range installedDnsBridges {
			if item != nil && item != bridge {
				filtered = append(filtered, item)
			}
		}
		installedDnsBridges = append(filtered, bridge)
	}
	globalDnsBridge = bridge
	globalDnsMu.Unlock()

	installOnce.Do(func() {
		net.DefaultResolver.PreferGo = true
		net.DefaultResolver.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			globalDnsMu.RLock()
			active := globalDnsBridge
			globalDnsMu.RUnlock()
			dialer := &net.Dialer{Timeout: 4 * time.Second}
			if active != nil {
				for _, server := range active.Servers() {
					if conn, err := dialer.DialContext(ctx, network, server); err == nil {
						return conn, nil
					}
				}
			}
			return dialer.DialContext(ctx, network, address)
		}
	})
}

// UninstallGlobalDnsBridge removes bridge from active tracking and restores the most recent
// remaining installed bridge (or nil if none remain) when bridge was active.
func UninstallGlobalDnsBridge(bridge *DnsBridge) {
	if bridge == nil {
		return
	}
	globalDnsMu.Lock()
	filtered := installedDnsBridges[:0]
	for _, item := range installedDnsBridges {
		if item != nil && item != bridge {
			filtered = append(filtered, item)
		}
	}
	installedDnsBridges = filtered
	if globalDnsBridge == bridge {
		if len(installedDnsBridges) > 0 {
			globalDnsBridge = installedDnsBridges[len(installedDnsBridges)-1]
		} else {
			globalDnsBridge = nil
		}
	}
	globalDnsMu.Unlock()
}

func ipNetwork(network string) string {
	switch network {
	case "ip4", "tcp4", "udp4":
		return "ip4"
	case "ip6", "tcp6", "udp6":
		return "ip6"
	default:
		return "ip"
	}
}

func matchesIPFamily(addr netip.Addr, network string) bool {
	switch ipNetwork(network) {
	case "ip4":
		return addr.Is4()
	case "ip6":
		return addr.Is6()
	default:
		return true
	}
}

func filterAddrs(raw []string, network string) []netip.Addr {
	out := make([]netip.Addr, 0, len(raw))
	for _, item := range raw {
		addr, err := netip.ParseAddr(strings.TrimSpace(item))
		if err != nil || addr.IsUnspecified() {
			continue
		}
		if matchesIPFamily(addr, network) {
			out = append(out, addr)
		}
	}
	return out
}
