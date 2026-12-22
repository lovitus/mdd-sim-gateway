package clientproxy

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseBatchAndSubscriptionPayloadFormats(t *testing.T) {
	// 1. Multi-line plain share URIs (with comments and one unsupported line skipped)
	plain := strings.Join([]string{
		"# comment line",
		"socks5://user1:pass1@198.51.100.10:1080#UK-Socks",
		"ss://YWVzLTI1Ni1nY206c2VjcmV0@198.51.100.11:8388#UK-SS",
		"trojan://secretpass@198.51.100.12:443?sni=example.com#UK-Trojan",
		"unsupported://198.51.100.13:443#SkipMe",
	}, "\n")
	profiles, skipped, err := ParseBatchAndSubscriptionPayload([]byte(plain), "", "")
	if err != nil {
		t.Fatalf("plain batch parse failed: %v", err)
	}
	if len(profiles) != 3 || skipped != 1 {
		t.Fatalf("plain batch got len=%d skipped=%d want 3/1", len(profiles), skipped)
	}
	if profiles[0].Name != "UK-Socks" || profiles[1].Name != "UK-SS" || profiles[2].Name != "UK-Trojan" {
		t.Fatalf("unexpected profile names: %+v", profiles)
	}

	// 2. Base64-encoded multi-URI subscription feed
	b64 := base64.StdEncoding.EncodeToString([]byte(plain))
	b64Profiles, b64Skipped, err := ParseBatchAndSubscriptionPayload([]byte(b64), "sub-1", "UK")
	if err != nil {
		t.Fatalf("base64 subscription parse failed: %v", err)
	}
	if len(b64Profiles) != 3 || b64Skipped != 1 {
		t.Fatalf("base64 subscription got len=%d skipped=%d want 3/1", len(b64Profiles), b64Skipped)
	}
	if b64Profiles[0].SubscriptionID != "sub-1" || b64Profiles[0].Name != "UK · UK-Socks" {
		t.Fatalf("unexpected b64 profile metadata: %+v", b64Profiles[0])
	}

	// 3. Clash YAML feed with supported & unsupported nodes (udp:false, reality, hysteria2 skipped)
	clashYAML := `
proxies:
  - name: "London-SS"
    type: ss
    server: 198.51.100.20
    port: 8388
    cipher: aes-256-gcm
    password: "secret"
    udp: true
  - name: "London-Trojan"
    type: trojan
    server: 198.51.100.21
    port: 443
    password: "tpass"
    sni: "cdn.example.com"
    udp: true
  - name: "London-Socks"
    type: socks5
    server: 198.51.100.22
    port: 1080
    username: "u"
    password: "p"
  - name: "No-UDP"
    type: ss
    server: 198.51.100.23
    port: 8388
    cipher: aes-256-gcm
    password: "secret"
    udp: false
  - name: "Unsupported-HY2"
    type: hysteria2
    server: 198.51.100.24
    port: 443
    password: "hp"
`
	yamlProfiles, yamlSkipped, err := ParseBatchAndSubscriptionPayload([]byte(clashYAML), "sub-clash", "")
	if err != nil {
		t.Fatalf("clash yaml parse failed: %v", err)
	}
	if len(yamlProfiles) != 3 || yamlSkipped != 2 {
		t.Fatalf("clash yaml got len=%d skipped=%d want 3/2", len(yamlProfiles), yamlSkipped)
	}
	if yamlProfiles[2].Type != ProfileTypeSOCKS5 || yamlProfiles[2].Server != "198.51.100.22" {
		t.Fatalf("expected socks5 profile from clash yaml, got %+v", yamlProfiles[2])
	}
}

func TestSyncSubscriptionPreservesICCIDBindingAndRetainsBoundRemovedNode(t *testing.T) {
	cfg := DefaultPoolConfig()
	initial, _, err := ParseBatchAndSubscriptionPayload([]byte(
		"socks5://198.51.100.1:1080#London-A\nsocks5://198.51.100.2:1080#London-B\n",
	), "", "")
	if err != nil {
		t.Fatalf("parse initial failed: %v", err)
	}
	sub, err := cfg.SyncSubscription(SubscriptionSource{Name: "UK Feed", URL: "https://sub.example.com/feed"}, initial)
	if err != nil {
		t.Fatalf("sync initial failed: %v", err)
	}
	if sub.ID == "" || sub.NodeCount != 2 || len(cfg.Profiles) != 2 {
		t.Fatalf("unexpected initial sync: sub=%+v profiles=%d", sub, len(cfg.Profiles))
	}
	idA := cfg.Profiles[0].ID
	idB := cfg.Profiles[1].ID

	// Bind ICCID-1 to London-A and ICCID-2 to London-B.
	if err := cfg.SaveBinding("8944300000000000001", PresetDefaultIMEI, idA); err != nil {
		t.Fatalf("bind A failed: %v", err)
	}
	if err := cfg.SaveBinding("8944300000000000002", PresetDefaultIMEI, idB); err != nil {
		t.Fatalf("bind B failed: %v", err)
	}

	// Upstream refreshes: London-A changes port, London-B is removed, London-C is added.
	refreshed, _, err := ParseBatchAndSubscriptionPayload([]byte(
		"socks5://198.51.100.1:2080#London-A\nsocks5://198.51.100.3:1080#London-C\n",
	), sub.ID, "")
	if err != nil {
		t.Fatalf("parse refreshed failed: %v", err)
	}
	sub2, err := cfg.SyncSubscription(sub, refreshed)
	if err != nil {
		t.Fatalf("sync refresh failed: %v", err)
	}
	if sub2.NodeCount != 2 {
		t.Fatalf("expected 2 synced nodes, got %d", sub2.NodeCount)
	}

	// ICCID-1 must still resolve cleanly to London-A's preserved ID with updated port 2080.
	_, pidA, profA, err := cfg.ResolveForCard("8944300000000000001", "")
	if err != nil || pidA != idA || profA == nil || !strings.Contains(profA.Value, ":2080") {
		t.Fatalf("London-A binding not preserved across refresh: err=%v pid=%s prof=%+v", err, pidA, profA)
	}
	// ICCID-2's London-B disappeared upstream, so it must remain retained (detached) rather than breaking ResolveForCard.
	_, pidB, profB, err := cfg.ResolveForCard("8944300000000000002", "")
	if err != nil || pidB != idB || profB == nil || profB.SubscriptionID != "" {
		t.Fatalf("bound removed node London-B should be detached and preserved: err=%v pid=%s prof=%+v", err, pidB, profB)
	}

	// Deleting subscription prunes unbound London-C while keeping bound London-A detached.
	removed, kept := cfg.DeleteSubscription(sub.ID)
	if removed != 1 || kept != 1 || len(cfg.Subscriptions) != 0 {
		t.Fatalf("DeleteSubscription got removed=%d kept=%d subs=%d, want 1/1/0", removed, kept, len(cfg.Subscriptions))
	}
}

func TestFetchSubscriptionAndImportBatchAndBatchProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("socks5://198.51.100.30:1080#Node-1\nsocks5://198.51.100.31:1080#Node-2\n"))
	}))
	defer srv.Close()

	raw, err := FetchSubscriptionPayload(context.Background(), srv.URL, nil, ProbeOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("FetchSubscriptionPayload failed: %v", err)
	}
	parsed, skipped, err := ParseBatchAndSubscriptionPayload(raw, "", "")
	if err != nil || len(parsed) != 2 || skipped != 0 {
		t.Fatalf("parse fetched payload failed: len=%d skipped=%d err=%v", len(parsed), skipped, err)
	}

	cfg := DefaultPoolConfig()
	added, updated, err := cfg.ImportBatchProfiles(parsed)
	if err != nil || added != 2 || updated != 0 {
		t.Fatalf("first import got added=%d updated=%d err=%v", added, updated, err)
	}
	added2, updated2, err := cfg.ImportBatchProfiles(parsed)
	if err != nil || added2 != 0 || updated2 != 2 {
		t.Fatalf("second import deduplication got added=%d updated=%d err=%v", added2, updated2, err)
	}

	// Verify TestProfilesBatch returns one result per profile without panicking on cancelled context.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	batchRes := TestProfilesBatch(cancelCtx, cfg.Profiles, ProbeOptions{Timeout: 500 * time.Millisecond}, 4)
	if len(batchRes) != 2 {
		t.Fatalf("expected 2 batch probe results, got %d", len(batchRes))
	}
	for _, p := range cfg.Profiles {
		r, ok := batchRes[p.ID]
		if !ok || r.OK {
			t.Fatalf("expected cancelled probe failure for %s, got ok=%v res=%+v", p.ID, ok, r)
		}
	}
}
