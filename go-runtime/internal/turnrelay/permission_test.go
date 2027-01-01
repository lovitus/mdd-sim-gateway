package turnrelay

import (
	"net"
	"net/netip"
	"strings"
	"testing"
)

func TestPermissionAllowedPeerPrefixes(t *testing.T) {
	baseCfg := PermissionConfig{
		DeniedIPs: []net.IP{
			net.ParseIP("10.0.0.5"),
			net.ParseIP("203.0.113.9"),
		},
		DeniedPrefixes: []netip.Prefix{
			netip.MustParsePrefix("10.0.0.128/25"),
			netip.MustParsePrefix("fd00:1234:0:1::/64"),
		},
		AllowedPeerPrefixes: []netip.Prefix{
			netip.MustParsePrefix("10.0.0.0/24"),
			netip.MustParsePrefix("100.64.0.0/10"),
			netip.MustParsePrefix("fd00:1234::/48"),
		},
	}

	cases := []struct {
		name string
		cfg  PermissionConfig
		ip   string
		want bool
	}{
		{name: "allowed RFC1918 peer", cfg: baseCfg, ip: "10.0.0.42", want: true},
		{name: "allowed IPv4-mapped IPv6 peer in allowed prefix", cfg: baseCfg, ip: "::ffff:10.0.0.42", want: true},
		{name: "allowed CGNAT peer", cfg: baseCfg, ip: "100.64.0.10", want: true},
		{name: "allowed ULA peer", cfg: baseCfg, ip: "fd00:1234::5", want: true},
		{name: "public IPv4 still allowed", cfg: baseCfg, ip: "8.8.8.8", want: true},
		{name: "public IPv6 still allowed", cfg: baseCfg, ip: "2606:4700:4700::1111", want: true},
		{name: "denied IP wins over overlapping allowed prefix", cfg: baseCfg, ip: "10.0.0.5", want: false},
		{name: "denied IPv4-mapped IPv6 wins over overlapping allowed prefix", cfg: baseCfg, ip: "::ffff:10.0.0.5", want: false},
		{name: "denied prefix wins over overlapping allowed prefix", cfg: baseCfg, ip: "10.0.0.200", want: false},
		{name: "denied IPv6 prefix wins over overlapping allowed prefix", cfg: baseCfg, ip: "fd00:1234:0:1::42", want: false},
		{name: "denied public IP still blocked", cfg: baseCfg, ip: "203.0.113.9", want: false},
		{name: "private IPv4 outside allowed prefix stays blocked", cfg: baseCfg, ip: "10.0.1.42", want: false},
		{name: "other RFC1918 range stays blocked", cfg: baseCfg, ip: "192.168.1.10", want: false},
		{name: "other ULA range stays blocked", cfg: baseCfg, ip: "fd00:9999::1", want: false},
		{name: "invalid empty IP rejected", cfg: baseCfg, ip: "", want: false},

		// Hard safety rejections MUST hold even if caller manually populates overly broad AllowedPeerPrefixes.
		{
			name: "loopback IPv4 rejected before wildcard allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("127.0.0.0/8")}},
			ip:   "127.0.0.1",
			want: false,
		},
		{
			name: "loopback IPv4-mapped IPv6 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("127.0.0.0/8")}},
			ip:   "::ffff:127.0.0.1",
			want: false,
		},
		{
			name: "loopback IPv6 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("::/0"), netip.MustParsePrefix("::1/128")}},
			ip:   "::1",
			want: false,
		},
		{
			name: "link-local IPv4 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("169.254.0.0/16")}},
			ip:   "169.254.169.254",
			want: false,
		},
		{
			name: "link-local IPv6 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("fe80::/10")}},
			ip:   "fe80::1",
			want: false,
		},
		{
			name: "multicast IPv4 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("224.0.0.0/4")}},
			ip:   "224.0.0.1",
			want: false,
		},
		{
			name: "multicast IPv6 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("ff00::/8")}},
			ip:   "ff02::1",
			want: false,
		},
		{
			name: "unspecified 0.0.0.0 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/8")}},
			ip:   "0.0.0.0",
			want: false,
		},
		{
			name: "RFC1122 0.0.0.1 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/8")}},
			ip:   "0.0.0.1",
			want: false,
		},
		{
			name: "unspecified IPv6 rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("::/128")}},
			ip:   "::",
			want: false,
		},
		{
			name: "supplemental IANA special-use prefix rejected before allowlist",
			cfg:  PermissionConfig{AllowedPeerPrefixes: []netip.Prefix{netip.MustParsePrefix("3fff::/20")}},
			ip:   "3fff::1",
			want: false,
		},
		{
			name: "AllowLoopbackForTest still permits loopback while honoring denylist",
			cfg: PermissionConfig{
				AllowLoopbackForTest: true,
				AllowedPeerPrefixes:  []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")},
			},
			ip:   "127.0.0.1",
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var ip net.IP
			if tc.ip != "" {
				ip = net.ParseIP(tc.ip)
			}
			if got := PermissionAllowed(tc.cfg, ip); got != tc.want {
				t.Fatalf("PermissionAllowed(%q) = %v, want %v", tc.ip, got, tc.want)
			}
		})
	}
}

func TestNewPermissionHandlerDefensivelyCopiesAllowedPeerPrefixes(t *testing.T) {
	prefixes := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")}
	handler := NewPermissionHandler(PermissionConfig{AllowedPeerPrefixes: prefixes})
	// Mutating caller slice after handler creation MUST NOT affect the handler.
	prefixes[0] = netip.MustParsePrefix("192.168.0.0/24")

	client := &net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 50000}
	if !handler(client, net.ParseIP("10.0.0.42")) {
		t.Fatal("handler lost original allowed prefix after caller mutated slice")
	}
	if handler(client, net.ParseIP("192.168.0.42")) {
		t.Fatal("handler adopted mutated caller slice prefix")
	}
}

func TestStartAutoDeniesRelayAddressEvenWhenInAllowedPeerPrefixes(t *testing.T) {
	minter, err := NewCredentialMinter(strings.Repeat("a", 32), "mdd-allow-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// RFC 2544 benchmarking range: non-public by default, safe from host interface collision.
	relayIP := net.ParseIP("198.18.0.5")
	srv, err := Start(ServerConfig{
		Minter:        minter,
		RelayAddress:  relayIP,
		ListenAddress: "127.0.0.1",
		UDPListenAddr: "127.0.0.1:0",
		Permission: PermissionConfig{
			AllowedPeerPrefixes:  []netip.Prefix{netip.MustParsePrefix("198.18.0.0/24")},
			AllowLoopbackForTest: false,
		},
	})
	if err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer srv.Close()

	perm := srv.PermissionHandler()
	client := &net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 50000}
	if perm(client, relayIP) {
		t.Fatalf("PermissionHandler allowed own RelayAddress %s despite auto-denylist", relayIP)
	}
	if !perm(client, net.ParseIP("198.18.0.42")) {
		t.Fatal("PermissionHandler blocked non-self peer inside AllowedPeerPrefixes")
	}
	if perm(client, net.ParseIP("198.18.1.42")) {
		t.Fatal("PermissionHandler allowed non-public peer outside AllowedPeerPrefixes")
	}
}
