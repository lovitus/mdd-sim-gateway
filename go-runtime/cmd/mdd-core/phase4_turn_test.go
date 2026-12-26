package main

import (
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
