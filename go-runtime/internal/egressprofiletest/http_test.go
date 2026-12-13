package egressprofiletest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressconfig"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressexec"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/egressprobe"
)

type testStore struct{ snapshot egressconfig.Snapshot }

func TestCellularProfileProbeUsesDraftCardOnceAndPreservesFailure(t *testing.T) {
	store := testStore{snapshot: egressconfig.Snapshot{Revision: 7, Config: egressconfig.Config{Profiles: map[string]egressconfig.Profile{
		"data": {Type: "cellular_sim", SIMICCID: "8985200000000000001"},
	}}}}
	calls := 0
	handler, err := NewHandler(store, "/usr/bin/sing-box", t.TempDir(), func(_ context.Context, card string) (egressprobe.Result, error) {
		calls++
		if card != "8985200000000000002" {
			t.Fatalf("wrong card: %q", card)
		}
		return egressprobe.Result{}, fmt.Errorf("prepare: %w", &agentlink.RemoteError{Kind: "not_ready", Code: "cellular_connection_disabled"})
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/egress/profiles/data/test", strings.NewReader(`{"profile":{"type":"cellular_sim","name":"test","sim_iccid":"8985200000000000002"}}`))
	request.SetPathValue("profileID", "data")
	request.Header.Set("If-Match", `"7"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if calls != 1 || response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), "cellular_connection_disabled") {
		t.Fatalf("calls=%d status=%d body=%s", calls, response.Code, response.Body.String())
	}
	if store.snapshot.Config.Profiles["data"].SIMICCID != "8985200000000000001" || store.snapshot.Revision != 7 {
		t.Fatal("test changed saved profile")
	}
	var failure map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	if failure["cause_code"] != "cellular_connection_disabled" || failure["cause_kind"] != "not_ready" || failure["layer"] != "agent" || failure["code"] != "cellular_data_probe_failed" {
		t.Fatal(failure)
	}
}

func (store testStore) Snapshot() (egressconfig.Snapshot, error) { return store.snapshot, nil }

func TestHandlerTestsExactSavedProfileWithoutApplying(t *testing.T) {
	store := testStore{snapshot: egressconfig.Snapshot{SchemaVersion: 2, Revision: 7,
		Config: egressconfig.Config{Profiles: map[string]egressconfig.Profile{
			"node-a": {Name: "Node A", Type: "node", Value: "ss://fixture"},
		}}}}
	handler, err := NewHandler(store, "/usr/local/bin/sing-box", filepath.Join(t.TempDir(), "tests"))
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	handler.probe = func(_ context.Context, binary, root string, profile egressconfig.Profile) (egressexec.ProfileProbeResult, error) {
		calls++
		if binary != "/usr/local/bin/sing-box" || !filepath.IsAbs(root) || profile.Name != "Node A" {
			t.Fatalf("unexpected probe binary=%q root=%q profile=%+v", binary, root, profile)
		}
		return egressexec.ProfileProbeResult{Node: profile.Name, LatencyMS: 12, Target: "1.1.1.1"}, nil
	}
	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/v1/egress/profiles/node-a/test", nil)
	request.SetPathValue("profileID", "node-a")
	request.Header.Set("If-Match", `"7"`)
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", response.Code, calls, response.Body.String())
	}
	if store.snapshot.Revision != 7 {
		t.Fatal("profile test mutated desired revision")
	}
}

func TestCellularProfileProbeAcceptsCheckPublicIPFlagAndReturnsResult(t *testing.T) {
	store := testStore{snapshot: egressconfig.Snapshot{Revision: 7, Config: egressconfig.Config{Profiles: map[string]egressconfig.Profile{
		"data": {Type: "cellular_sim", SIMICCID: "8985200000000000001"},
	}}}}
	handler, err := NewHandler(store, "/usr/bin/sing-box", t.TempDir(), func(_ context.Context, card string) (egressprobe.Result, error) {
		return egressprobe.Result{LatencyMS: 14, Target: "1.1.1.1"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/egress/profiles/data/test", strings.NewReader(`{"check_public_ip":true}`))
	request.SetPathValue("profileID", "data")
	request.Header.Set("If-Match", `"7"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload struct {
		Result struct {
			Node         string `json:"node"`
			LatencyMS    int    `json:"latency_ms"`
			PublicIPError string `json:"public_ip_error,omitempty"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	// Note: cellular_sim does not expose a local SOCKS5 relay for public_ip, so either public_ip or public_ip_error / result check confirms check_public_ip was accepted cleanly.
	if payload.Result.PublicIPError == "" {
		t.Fatalf("expected explicit check_public_ip handling on cellular_sim, got %s", response.Body.String())
	}
}

func TestNodeProfileProbeForwardsCheckPublicIPFlag(t *testing.T) {
	store := testStore{snapshot: egressconfig.Snapshot{Revision: 7, Config: egressconfig.Config{Profiles: map[string]egressconfig.Profile{
		"node-a": {Name: "Node A", Type: "node", Value: "ss://fixture"},
	}}}}
	handler, err := NewHandlerWithXray(store, "/usr/bin/sing-box", "/usr/bin/xray", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var gotOpts egressexec.ProfileProbeOptions
	handler.probeWithIP = func(_ context.Context, opts egressexec.ProfileProbeOptions) (egressexec.ProfileProbeResult, error) {
		gotOpts = opts
		return egressexec.ProfileProbeResult{
			Node:      opts.Profile.Name,
			LatencyMS: 18,
			Target:    "1.1.1.1",
			PublicIP:  &egressprobe.PublicIPInfo{IP: "203.0.113.5", CountryCode: "US"},
		}, nil
	}
	request := httptest.NewRequest(http.MethodPost, "/v1/egress/profiles/node-a/test", strings.NewReader(`{"check_public_ip":true}`))
	request.SetPathValue("profileID", "node-a")
	request.Header.Set("If-Match", `"7"`)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !gotOpts.CheckPublicIP || gotOpts.XrayBinary != "/usr/bin/xray" {
		t.Fatalf("status=%d opts=%+v body=%s", response.Code, gotOpts, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"203.0.113.5"`) {
		t.Fatalf("missing public_ip in body: %s", response.Body.String())
	}
}
