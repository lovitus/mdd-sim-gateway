package main

import (
	"encoding/json"
	"net"
	"net/netip"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/turnrelay"
)

func TestM2ParseTURNDeniedTargetsFailClosedAndIncludesPublicListen(t *testing.T) {
	// 1. Valid IP, valid CIDR, and literal public listen IP are parsed cleanly.
	ips, prefixes, err := parseTURNDeniedTargets("203.0.113.5:8443", []string{"198.51.100.10", "198.51.100.0/24", "  "})
	if err != nil {
		t.Fatalf("expected valid targets to parse, got %v", err)
	}
	if len(ips) != 2 || len(prefixes) != 1 {
		t.Fatalf("expected 2 IPs and 1 prefix, got ips=%v prefixes=%v", ips, prefixes)
	}
	cfg := turnrelay.PermissionConfig{DeniedIPs: ips, DeniedPrefixes: prefixes}
	if turnrelay.PermissionAllowed(cfg, ips[0]) {
		t.Fatalf("expected public listen IP %s to be denied", ips[0])
	}

	// 2. Unparseable turn.denied_ips entry MUST fail closed instead of silently ignoring!
	if _, _, err := parseTURNDeniedTargets(":8443", []string{"198.51.100.10", "not-a-valid-ip-or-cidr"}); err == nil {
		t.Fatal("expected unparseable turn.denied_ips entry to fail closed with error")
	}
}

func TestParseTURNAllowedPrefixes(t *testing.T) {
	cases := []struct {
		name    string
		raw     []string
		want    []string
		wantErr bool
	}{
		{name: "empty", raw: nil, want: nil},
		{name: "whitespace only", raw: []string{"", "   "}, want: nil},
		{
			name: "valid private and overlay CIDRs normalized",
			raw:  []string{" 10.0.0.5/24 ", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fd00:1234::1/48", "10.20.30.40/32"},
			want: []string{"10.0.0.0/24", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "fd00:1234::/48", "10.20.30.40/32"},
		},
		{name: "reject bare IP without mask", raw: []string{"10.0.0.1"}, wantErr: true},
		{name: "reject malformed CIDR", raw: []string{"not-a-cidr"}, wantErr: true},
		{name: "reject IPv4 wildcard", raw: []string{"0.0.0.0/0"}, wantErr: true},
		{name: "reject IPv6 wildcard", raw: []string{"::/0"}, wantErr: true},
		{name: "reject IPv4 loopback", raw: []string{"127.0.0.0/8"}, wantErr: true},
		{name: "reject IPv4 loopback host", raw: []string{"127.0.0.1/32"}, wantErr: true},
		{name: "reject supernet overlapping IPv4 loopback", raw: []string{"126.0.0.0/7"}, wantErr: true},
		{name: "reject IPv6 loopback", raw: []string{"::1/128"}, wantErr: true},
		{name: "reject supernet overlapping IPv6 loopback", raw: []string{"::/120"}, wantErr: true},
		{name: "reject IPv4 link-local", raw: []string{"169.254.0.0/16"}, wantErr: true},
		{name: "reject IPv4 metadata link-local", raw: []string{"169.254.169.254/32"}, wantErr: true},
		{name: "reject IPv6 link-local", raw: []string{"fe80::/10"}, wantErr: true},
		{name: "reject IPv6 link-local subnet", raw: []string{"fe80::/64"}, wantErr: true},
		{name: "reject IPv4 multicast", raw: []string{"224.0.0.0/4"}, wantErr: true},
		{name: "reject IPv4 multicast subnet", raw: []string{"239.0.0.0/8"}, wantErr: true},
		{name: "reject IPv6 multicast", raw: []string{"ff00::/8"}, wantErr: true},
		{name: "reject IPv6 multicast subnet", raw: []string{"ff02::/16"}, wantErr: true},
		{name: "reject IPv4 unspecified range", raw: []string{"0.0.0.0/8"}, wantErr: true},
		{name: "reject IPv4 unspecified host", raw: []string{"0.0.0.0/32"}, wantErr: true},
		{name: "reject IPv4 half space overlapping unspecified", raw: []string{"0.0.0.0/1"}, wantErr: true},
		{name: "reject IPv6 unspecified", raw: []string{"::/128"}, wantErr: true},
		{name: "reject IPv4-mapped IPv6 prefix", raw: []string{"::ffff:10.0.0.0/104"}, wantErr: true},
		{name: "fail closed when any entry is invalid", raw: []string{"10.0.0.0/24", "127.0.0.0/8"}, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTURNAllowedPrefixes(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseTURNAllowedPrefixes(%v) succeeded with %v, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseTURNAllowedPrefixes(%v) unexpected error: %v", tc.raw, err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("len(got)=%d want %d (%v)", len(got), len(tc.want), got)
			}
			for i, wantStr := range tc.want {
				wantPrefix := netip.MustParsePrefix(wantStr)
				if got[i] != wantPrefix {
					t.Fatalf("got[%d]=%s, want %s", i, got[i], wantPrefix)
				}
			}
		})
	}
}

func TestTURNConfigAllowedPeerPrefixesJSONAndPermissionWiring(t *testing.T) {
	rawJSON := `{
		"public": {"listen": "203.0.113.5:8443", "tls_cert": "/var/lib/mdd/cert.pem", "tls_key": "/var/lib/mdd/key.pem"},
		"local": {"listen": "127.0.0.1:18443", "token": "0123456789abcdef0123456789abcdef"},
		"auth_path": "/var/lib/mdd/auth.json",
		"events_path": "/var/lib/mdd/events.db",
		"turn": {
			"denied_ips": ["10.0.0.5"],
			"allowed_peer_prefixes": ["10.0.0.0/24", "100.64.0.0/10"]
		}
	}`
	var settings config
	if err := json.Unmarshal([]byte(rawJSON), &settings); err != nil {
		t.Fatalf("unmarshal config: %v", err)
	}
	if err := settings.validate(); err != nil {
		t.Fatalf("validate valid turn.allowed_peer_prefixes: %v", err)
	}
	deniedIPs, deniedPrefixes, err := parseTURNDeniedTargets(settings.Public.Listen, settings.TURN.DeniedIPs)
	if err != nil {
		t.Fatal(err)
	}
	allowedPrefixes, err := parseTURNAllowedPrefixes(settings.TURN.AllowedPeerPrefixes)
	if err != nil {
		t.Fatal(err)
	}
	perm := turnrelay.PermissionConfig{
		DeniedIPs:            deniedIPs,
		DeniedPrefixes:       deniedPrefixes,
		AllowedPeerPrefixes:  allowedPrefixes,
		AllowLoopbackForTest: false,
	}
	if !turnrelay.PermissionAllowed(perm, net.ParseIP("10.0.0.42")) {
		t.Fatal("expected peer in allowed_peer_prefixes to be permitted")
	}
	if turnrelay.PermissionAllowed(perm, net.ParseIP("10.0.0.5")) {
		t.Fatal("expected denied_ips entry to override allowed_peer_prefixes")
	}
	if turnrelay.PermissionAllowed(perm, net.ParseIP("127.0.0.1")) {
		t.Fatal("expected loopback to remain blocked")
	}

	// Config validation must also fail closed on forbidden allowed_peer_prefixes.
	settings.TURN.AllowedPeerPrefixes = []string{"0.0.0.0/0"}
	if err := settings.validate(); err == nil {
		t.Fatal("expected config.validate() to reject wildcard allowed_peer_prefixes")
	}
}
