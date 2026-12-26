package turnrelay

import (
	"net"
	"net/netip"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/netguard"
	"github.com/pion/turn/v5"
)

// Supplemental IANA special-use IPv6 prefixes beyond netguard.IsPublicIP:
// - 3fff::/20     RFC 9637 documentation prefix
// - 2001:2::/48   RFC 5180 benchmarking prefix
// - 100:0:0:1::/64 RFC 9780 dummy IPv6 prefix
var supplementalBlockedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("100:0:0:1::/64"),
}

// PermissionConfig configures the multi-layer TURN PermissionHandler installed
// on EVERY UDP, TCP, and TLS TURN listener.
type PermissionConfig struct {
	// DeniedPrefixes blocks operator Core, gateway, TURN host, and internal
	// infrastructure networks (including public IPs owned by Core/gateway!).
	DeniedPrefixes []netip.Prefix
	// DeniedIPs blocks individual operator Core/gateway/infrastructure IPs.
	DeniedIPs []net.IP
	// AllowLoopbackForTest permits ONLY loopback (127.0.0.1 / ::1) for local
	// unit/integration loopback tests while still blocking all RFC1918 LANs,
	// link-local, IPv4-mapped private IPv6, IANA special-use, and DeniedIPs.
	// MUST be false in production!
	AllowLoopbackForTest bool
}

// PermissionAllowed evaluates whether a TURN CreatePermission / ChannelBind
// target peerIP is allowed under cfg.
func PermissionAllowed(cfg PermissionConfig, peerIP net.IP) bool {
	if peerIP == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(peerIP)
	if !ok {
		return false
	}
	// Normalize IPv4-mapped IPv6 (e.g. ::ffff:127.0.0.1, ::ffff:192.168.1.1).
	unmapped := addr.Unmap()
	if !unmapped.IsValid() {
		return false
	}

	// Explicit operator Core/gateway/infrastructure IP & prefix denylist ALWAYS wins
	// (even for public Core host IPs or loopback when explicitly denied).
	for _, denied := range cfg.DeniedIPs {
		if dAddr, ok := netip.AddrFromSlice(denied); ok && dAddr.Unmap() == unmapped {
			return false
		}
	}
	for _, prefix := range cfg.DeniedPrefixes {
		if prefix.IsValid() && prefix.Contains(unmapped) {
			return false
		}
	}

	// Supplemental IANA special-use prefixes.
	for _, prefix := range supplementalBlockedPrefixes {
		if prefix.Contains(unmapped) {
			return false
		}
	}

	// Explicit test-only loopback opt-in (strictly false in production).
	if cfg.AllowLoopbackForTest && unmapped.IsLoopback() {
		return true
	}

	// Core public-unicast check (blocks loopback, RFC1918, CGNAT 100.64/10,
	// link-local, ULA fc00::/7, multicast, documentation, IPv4-mapped private).
	return netguard.IsPublicIP(peerIP)
}

// NewPermissionHandler returns a pion/turn/v5.PermissionHandler enforcing cfg.
func NewPermissionHandler(cfg PermissionConfig) turn.PermissionHandler {
	// Defensive copy of slices.
	copied := PermissionConfig{
		DeniedPrefixes:       append([]netip.Prefix(nil), cfg.DeniedPrefixes...),
		DeniedIPs:            append([]net.IP(nil), cfg.DeniedIPs...),
		AllowLoopbackForTest: cfg.AllowLoopbackForTest,
	}
	return func(_ net.Addr, peerIP net.IP) bool {
		return PermissionAllowed(copied, peerIP)
	}
}
