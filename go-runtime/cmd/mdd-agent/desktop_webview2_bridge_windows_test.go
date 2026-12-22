//go:build gui && windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jchv/go-webview2/webviewloader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"golang.org/x/sys/windows"
)

type stubBridgeLocalOps struct {
	mu             sync.Mutex
	mode           string
	ownGen         uint64
	cardIDOnMode   string
	simIdentity    agentsim.LocalSIMIdentity
	readIDCalls    int
	esimNotifCalls int
	dlStartCalls   int
	dlStatusCalls  int
	delResp        localESIMDeleteResponse
	dlResp         agentlink.EUICCDownloadResponse
	dlStatusResp   *agentlink.EUICCDownloadResponse
	dlFn           func(localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error)
	notifResp      agentlink.EUICCNotificationResponse
}

func (s *stubBridgeLocalOps) LocalStatus(_ context.Context) (localStatusResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mode := s.mode
	if mode == "" {
		mode = "shared"
	}
	ownGen := s.ownGen
	if ownGen == 0 {
		ownGen = 3
	}
	return localStatusResponse{
		Version:         1,
		AgentState:      "running",
		ConnectionState: "connected",
		Readers: []localReaderStatus{
			{
				ReaderName:          "Test Reader 0",
				ATRPresent:          true,
				CardPresent:         true,
				CardID:              s.cardIDOnMode,
				SharingMode:         mode,
				SharingState:        mode,
				OwnershipGeneration: ownGen,
				SessionGeneration:   "sess-3",
			},
		},
		PipeCapabilities: localPipeCapabilities{ConnectionAuthority: true, HardwareControl: true},
	}, nil
}

func (s *stubBridgeLocalOps) Diagnostics(_ context.Context) (localDiagnosticsResponse, error) {
	return localDiagnosticsResponse{Version: 1, BuildVersion: "test", Platform: "windows"}, nil
}

func (s *stubBridgeLocalOps) RescanReaders(ctx context.Context) ([]localReaderStatus, error) {
	st, err := s.LocalStatus(ctx)
	return st.Readers, err
}

func (s *stubBridgeLocalOps) ReconcileDataGuard(_ context.Context) (localDataGuardStatus, error) {
	return localDataGuardStatus{WFPEnforced: true, QuarantineActive: true}, nil
}

func (s *stubBridgeLocalOps) ReleaseRawMode(_ context.Context, _, _ string) error { return nil }

func (s *stubBridgeLocalOps) SetReaderMode(_ context.Context, req readerModeSwitchRequest) (readerModeSwitchResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mode = req.Mode
	return readerModeSwitchResponse{
		OK:                  true,
		ReaderName:          req.ReaderName,
		SharingMode:         req.Mode,
		OwnershipGeneration: 4,
		SessionGeneration:   "sess-4",
		Readers: []localReaderStatus{
			{
				ReaderName:          req.ReaderName,
				ATRPresent:          true,
				CardPresent:         true,
				CardID:              s.cardIDOnMode,
				SharingMode:         req.Mode,
				SharingState:        req.Mode,
				OwnershipGeneration: 4,
				SessionGeneration:   "sess-4",
			},
		},
	}, nil
}

func (s *stubBridgeLocalOps) ReadSIMIdentity(_ context.Context, _ localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readIDCalls++
	return s.simIdentity, nil
}

func (s *stubBridgeLocalOps) RunSIMAKA(_ context.Context, _ localSIMAKARequest) (localSIMAKAResponse, error) {
	return localSIMAKAResponse{}, nil
}

func (s *stubBridgeLocalOps) VerifySIMPIN(_ context.Context, _ localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error) {
	return agentlink.SIMPINResponse{}, nil
}

func (s *stubBridgeLocalOps) UpdateCallLease(_ context.Context, _ localCallLeaseRequest) (localCallLease, bool, error) {
	return localCallLease{}, false, nil
}

func (s *stubBridgeLocalOps) ESIMInventory(_ context.Context, _ localESIMInventoryRequest) (localESIMInventoryResponse, error) {
	return localESIMInventoryResponse{}, nil
}

func (s *stubBridgeLocalOps) ESIMProfileMutate(_ context.Context, _ localESIMProfileMutateRequest) (agentlink.EUICCProfileResponse, error) {
	return agentlink.EUICCProfileResponse{}, nil
}

func (s *stubBridgeLocalOps) DeleteESIMProfile(_ context.Context, _ localESIMDeleteRequest) (localESIMDeleteResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delResp, nil
}

func (s *stubBridgeLocalOps) ListESIMDeletions(_ context.Context) (localESIMDeletionsResponse, error) {
	return localESIMDeletionsResponse{}, nil
}

func (s *stubBridgeLocalOps) ESIMNotifications(_ context.Context, _ localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.esimNotifCalls++
	return s.notifResp, nil
}

func (s *stubBridgeLocalOps) ESIMDownload(_ context.Context, req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
	s.mu.Lock()
	switch req.Action {
	case agentlink.EUICCDownloadStart:
		s.dlStartCalls++
	case agentlink.EUICCDownloadStatus:
		s.dlStatusCalls++
	}
	fn := s.dlFn
	statusResp := s.dlStatusResp
	defaultResp := s.dlResp
	s.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	if req.Action == agentlink.EUICCDownloadStatus && statusResp != nil {
		return *statusResp, nil
	}
	return defaultResp, nil
}

func newTestDesktopCore(t *testing.T, ops localOpsPipeClient) *desktopAppCore {
	t.Helper()
	core := newDesktopAppCore(context.Background(), config{}, "")
	core.prefsPath = ""
	core.proxyPool = newInMemoryProxyPoolStoreForTest()
	core.mu.Lock()
	core.localOps = ops
	core.gateState = "ready"
	core.mu.Unlock()
	t.Cleanup(core.Close)
	return core
}

func TestCoreAPIErrorPreservesDetailAndProbeAccountUsername(t *testing.T) {
	err401 := &coreAPIError{Status: http.StatusUnauthorized, Detail: "invalid username or password"}
	if got := err401.Error(); got != "HTTP 401: invalid username or password" {
		t.Fatalf("unexpected 401 error string: %q", got)
	}
	errWithCode := &coreAPIError{Status: http.StatusConflict, Code: "pin_locked", Detail: "PUK required"}
	if got := errWithCode.Error(); got != "HTTP 409 (pin_locked): PUK required" {
		t.Fatalf("unexpected coded error string: %q", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/auth/status" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"authenticated":false,"configured":true,"username":"operator"}`))
	}))
	defer srv.Close()

	eng := newDesktopCommsEngine(context.Background(), config{}, nil, nil, nil, nil)
	defer eng.Close()
	user, configured, err := eng.ProbeAccountUsername(context.Background(), srv.URL, "", "")
	if err != nil {
		t.Fatalf("ProbeAccountUsername failed: %v", err)
	}
	if !configured || user != "operator" {
		t.Fatalf("got configured=%v user=%q, want true/operator", configured, user)
	}
}

func TestDesktopBridgeTicketCookieOriginCSRFAndLifecycleZeroLeak(t *testing.T) {
	ops := &stubBridgeLocalOps{}
	core := newTestDesktopCore(t, ops)

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Timeout: 5 * time.Second,
	}

	for cycle := 0; cycle < 5; cycle++ {
		bridge, err := startDesktopBridgeServer(core, "calls")
		if err != nil {
			t.Fatalf("cycle %d startDesktopBridgeServer: %v", cycle, err)
		}
		addr := bridge.Addr()

		// 1. Bootstrap without session cookie must fail closed (403).
		resp, err := noRedirect.Get(bridge.origin + "/api/desktop/bootstrap")
		if err != nil {
			t.Fatalf("cycle %d unauth bootstrap: %v", cycle, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("cycle %d expected 403 without cookie, got %d", cycle, resp.StatusCode)
		}

		// 2. Single-use boot ticket launch sets HttpOnly SameSite=Strict cookie and redirects.
		launchURL := bridge.LaunchURL("calls")
		launchResp, err := noRedirect.Get(launchURL)
		if err != nil {
			t.Fatalf("cycle %d launch: %v", cycle, err)
		}
		_ = launchResp.Body.Close()
		if launchResp.StatusCode != http.StatusFound {
			t.Fatalf("cycle %d expected 302 on launch, got %d", cycle, launchResp.StatusCode)
		}
		if loc := launchResp.Header.Get("Location"); loc != "/desktop#calls" {
			t.Fatalf("cycle %d unexpected launch redirect: %q", cycle, loc)
		}
		var hostCookie *http.Cookie
		for _, ck := range launchResp.Cookies() {
			if ck.Name == desktopHostCookieName {
				hostCookie = ck
			}
		}
		if hostCookie == nil || !hostCookie.HttpOnly || hostCookie.SameSite != http.SameSiteStrictMode {
			t.Fatalf("cycle %d missing strict HttpOnly desktop cookie: %#v", cycle, hostCookie)
		}

		// 3. Replaying the exact same boot ticket MUST return 403 Forbidden.
		replayResp, err := noRedirect.Get(launchURL)
		if err != nil {
			t.Fatalf("cycle %d replay launch: %v", cycle, err)
		}
		_ = replayResp.Body.Close()
		if replayResp.StatusCode != http.StatusForbidden {
			t.Fatalf("cycle %d expected 403 on boot ticket replay, got %d", cycle, replayResp.StatusCode)
		}

		// 4. Authenticated bootstrap returns CSRF token and snapshot.
		bootReq, _ := http.NewRequest(http.MethodGet, bridge.origin+"/api/desktop/bootstrap", nil)
		bootReq.AddCookie(hostCookie)
		bootResp, err := noRedirect.Do(bootReq)
		if err != nil {
			t.Fatalf("cycle %d bootstrap: %v", cycle, err)
		}
		var bootPayload struct {
			OK        bool   `json:"ok"`
			CSRFToken string `json:"csrf_token"`
		}
		if err := json.NewDecoder(bootResp.Body).Decode(&bootPayload); err != nil {
			t.Fatalf("cycle %d decode bootstrap: %v", cycle, err)
		}
		_ = bootResp.Body.Close()
		if bootResp.StatusCode != http.StatusOK || !bootPayload.OK || bootPayload.CSRFToken == "" {
			t.Fatalf("cycle %d unexpected bootstrap response: %d %+v", cycle, bootResp.StatusCode, bootPayload)
		}

		// 5. Mutating endpoint rejects missing/wrong Origin and missing/wrong CSRF.
		postState := func(origin, csrf string) int {
			req, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop/ui/state", bytes.NewBufferString(`{"route":"calls"}`))
			req.AddCookie(hostCookie)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			if csrf != "" {
				req.Header.Set(desktopCSRFHeader, csrf)
			}
			r, err := noRedirect.Do(req)
			if err != nil {
				t.Fatalf("cycle %d post ui/state: %v", cycle, err)
			}
			_ = r.Body.Close()
			return r.StatusCode
		}
		if st := postState("", bootPayload.CSRFToken); st != http.StatusForbidden {
			t.Fatalf("cycle %d expected 403 for missing Origin, got %d", cycle, st)
		}
		if st := postState("https://evil.example", bootPayload.CSRFToken); st != http.StatusForbidden {
			t.Fatalf("cycle %d expected 403 for wrong Origin, got %d", cycle, st)
		}
		if st := postState(bridge.origin, ""); st != http.StatusForbidden {
			t.Fatalf("cycle %d expected 403 for missing CSRF, got %d", cycle, st)
		}
		if st := postState(bridge.origin, "wrong-token"); st != http.StatusForbidden {
			t.Fatalf("cycle %d expected 403 for wrong CSRF, got %d", cycle, st)
		}
		if st := postState(bridge.origin, bootPayload.CSRFToken); st != http.StatusOK {
			t.Fatalf("cycle %d expected 200 for valid cookie+Origin+CSRF, got %d", cycle, st)
		}

		// 6. Subscribe to SSE stream and verify ReleaseUI (bridge.Close) drops active subscribers to 0 and closes TCP port.
		sseCtx, sseCancel := context.WithCancel(context.Background())
		sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, bridge.origin+"/api/desktop/events", nil)
		sseReq.AddCookie(hostCookie)
		sseClient := &http.Client{}
		sseResp, err := sseClient.Do(sseReq)
		if err != nil {
			sseCancel()
			t.Fatalf("cycle %d SSE connect: %v", cycle, err)
		}
		scanner := bufio.NewScanner(sseResp.Body)
		if !scanner.Scan() || !strings.HasPrefix(scanner.Text(), "event: state") {
			sseCancel()
			_ = sseResp.Body.Close()
			t.Fatalf("cycle %d expected initial SSE event: state, got %q", cycle, scanner.Text())
		}
		if got := core.activeSubscribers.Load(); got != 1 {
			sseCancel()
			_ = sseResp.Body.Close()
			t.Fatalf("cycle %d expected activeSubscribers=1, got %d", cycle, got)
		}

		bridge.Close()
		sseCancel()
		_ = sseResp.Body.Close()

		deadline := time.Now().Add(2 * time.Second)
		for core.activeSubscribers.Load() != 0 && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if got := core.activeSubscribers.Load(); got != 0 {
			t.Fatalf("cycle %d leaked SSE subscriber after bridge.Close(): got %d", cycle, got)
		}
		if conn, dialErr := net.DialTimeout("tcp", addr, 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			t.Fatalf("cycle %d loopback bridge port %s still listening after Close()", cycle, addr)
		}
	}
}

func TestDesktopCoreSwitchToLocalAutoReadsSIMIdentityAndResolvesIMEIProxy(t *testing.T) {
	ops := &stubBridgeLocalOps{
		mode:         "shared",
		cardIDOnMode: "", // Intentionally empty on SetReaderMode to prove automatic ReadSIMIdentity fills it.
		simIdentity: agentsim.LocalSIMIdentity{
			ICCID:       "8944300123456789012",
			IMSI:        "234301234567890",
			MSISDN:      "+447700900123",
			PINRequired: false,
		},
	}
	core := newTestDesktopCore(t, ops)

	if _, err := core.SetReaderMode(context.Background(), "Test Reader 0", "local"); err != nil {
		t.Fatalf("SetReaderMode(local) failed: %v", err)
	}
	snap := core.BuildSnapshot()
	if len(snap.LocalHardware.Readers) != 1 {
		t.Fatalf("expected 1 local reader, got %d", len(snap.LocalHardware.Readers))
	}
	r := snap.LocalHardware.Readers[0]
	if r.ObservedICCID != "8944300123456789012" || r.EffectiveCardID != "8944300123456789012" {
		t.Fatalf("expected auto-read ICCID on local switch, got observed=%q effective=%q", r.ObservedICCID, r.EffectiveCardID)
	}
	if r.ObservedMSISDN != "+447700900123" {
		t.Fatalf("expected auto-read MSISDN, got %q", r.ObservedMSISDN)
	}
	if r.EffectiveIMEI != clientproxy.PresetDefaultIMEI || !r.UsingDefaultIMEI {
		t.Fatalf("expected preset default IMEI %q, got %q (usingDefault=%v)", clientproxy.PresetDefaultIMEI, r.EffectiveIMEI, r.UsingDefaultIMEI)
	}

	saved, err := core.proxyPool.UpsertProfile(clientproxy.Profile{
		Name:   "UK-London",
		Type:   clientproxy.ProfileTypeSOCKS5,
		Server: "127.0.0.1",
		Port:   1080,
	})
	if err != nil {
		t.Fatalf("UpsertProfile: %v", err)
	}
	customIMEI, err := clientproxy.GenerateValidIMEI()
	if err != nil {
		t.Fatalf("GenerateValidIMEI: %v", err)
	}
	if err := core.proxyPool.SaveBinding(r.EffectiveCardID, customIMEI, saved.ID); err != nil {
		t.Fatalf("SaveBinding: %v", err)
	}
	snap2 := core.BuildSnapshot()
	r2 := snap2.LocalHardware.Readers[0]
	if r2.BoundProxyID != saved.ID || r2.EffectiveProxyLabel != "UK-London" {
		t.Fatalf("expected bound proxy UK-London (%s), got id=%q label=%q", saved.ID, r2.BoundProxyID, r2.EffectiveProxyLabel)
	}
	if r2.EffectiveIMEI != customIMEI || r2.UsingDefaultIMEI {
		t.Fatalf("expected custom IMEI %q, got %q (usingDefault=%v)", customIMEI, r2.EffectiveIMEI, r2.UsingDefaultIMEI)
	}
}

func launchTestBridgeSession(t *testing.T, core *desktopAppCore) (*desktopBridgeServer, *http.Client, *http.Cookie, string) {
	t.Helper()
	bridge, err := startDesktopBridgeServer(core, "overview")
	if err != nil {
		t.Fatalf("startDesktopBridgeServer: %v", err)
	}
	t.Cleanup(bridge.Close)

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	launchResp, err := client.Get(bridge.LaunchURL("overview"))
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	_ = launchResp.Body.Close()
	var hostCookie *http.Cookie
	for _, ck := range launchResp.Cookies() {
		if ck.Name == desktopHostCookieName {
			hostCookie = ck
		}
	}
	if hostCookie == nil {
		t.Fatal("missing host session cookie")
	}
	bootReq, _ := http.NewRequest(http.MethodGet, bridge.origin+"/api/desktop/bootstrap", nil)
	bootReq.AddCookie(hostCookie)
	bootResp, err := client.Do(bootReq)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	var bootPayload struct {
		CSRFToken string `json:"csrf_token"`
	}
	if err := json.NewDecoder(bootResp.Body).Decode(&bootPayload); err != nil {
		t.Fatalf("decode bootstrap: %v", err)
	}
	_ = bootResp.Body.Close()
	return bridge, client, hostCookie, bootPayload.CSRFToken
}

func TestDesktopBridgeRedactsProxyCredentialsAndPreservesBlankSecrets(t *testing.T) {
	ops := &stubBridgeLocalOps{}
	core := newTestDesktopCore(t, ops)

	socksSaved, err := core.proxyPool.UpsertProfile(clientproxy.Profile{
		Name:     "UK-SOCKS",
		Type:     clientproxy.ProfileTypeSOCKS5,
		Server:   "127.0.0.1",
		Port:     1080,
		Username: "alice",
		Password: "SUPER_SECRET_SOCKS_PASS",
	})
	if err != nil {
		t.Fatalf("UpsertProfile socks5: %v", err)
	}
	if _, err := core.proxyPool.UpsertProfile(clientproxy.Profile{
		Name:  "UK-Trojan",
		Type:  clientproxy.ProfileTypeNode,
		Value: "trojan://SUPER_SECRET_TROJAN_KEY@proxy.example.com:443#UK-Trojan",
	}); err != nil {
		t.Fatalf("UpsertProfile trojan: %v", err)
	}
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("trojan://SUB_NODE_SECRET_999@subnode.example.com:443#SubNode\n"))
	}))
	defer subSrv.Close()
	parsedSubURL, err := url.Parse(subSrv.URL + "/api/v1/subscribe?token=SUPER_SECRET_SUB_TOKEN")
	if err != nil {
		t.Fatalf("parse sub URL: %v", err)
	}
	parsedSubURL.User = url.UserPassword("subuser", "SUB_URL_PASS")
	fullSubURL := parsedSubURL.String()
	savedSub, _, err := core.proxyPool.UpsertAndSyncSubscription(context.Background(), clientproxy.SubscriptionSource{
		Name: "MySub",
		URL:  fullSubURL,
	}, "")
	if err != nil {
		t.Fatalf("UpsertAndSyncSubscription: %v", err)
	}

	snapJSON, err := json.Marshal(core.BuildSnapshot())
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	rawSnap := string(snapJSON)
	for _, secret := range []string{
		"SUPER_SECRET_SOCKS_PASS",
		"alice",
		"SUPER_SECRET_TROJAN_KEY",
		"SUB_NODE_SECRET_999",
		"SUPER_SECRET_SUB_TOKEN",
		"subuser",
		"SUB_URL_PASS",
		"/api/v1/subscribe",
		fullSubURL,
	} {
		if strings.Contains(rawSnap, secret) {
			t.Fatalf("snapshot leaked secret %q in browser-visible DTO", secret)
		}
	}
	if !strings.Contains(rawSnap, `"has_username":true`) || !strings.Contains(rawSnap, `"has_password":true`) {
		t.Fatalf("expected has_username=true and has_password=true in snapshot DTO, got: %s", rawSnap)
	}
	if strings.Contains(rawSnap, `"username":"alice"`) {
		t.Fatal("snapshot exposed username field on proxy profile DTO")
	}

	// Updating SOCKS5 node name with blank username and blank password must preserve both stored credentials and never echo them back.
	bridge, client, cookie, csrf := launchTestBridgeSession(t, core)
	body := `{"id":"` + socksSaved.ID + `","name":"UK-SOCKS-Renamed","type":"socks5","server":"127.0.0.1","port":1080,"username":"","password":""}`
	req, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop/proxypool/profile", bytes.NewBufferString(body))
	req.AddCookie(cookie)
	req.Header.Set("Origin", bridge.origin)
	req.Header.Set(desktopCSRFHeader, csrf)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("update socks5 profile: %v", err)
	}
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(resp.Body)
	_ = resp.Body.Close()
	respStr := buf.String()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on redacted profile update, got %d: %s", resp.StatusCode, respStr)
	}
	for _, secret := range []string{"alice", "SUPER_SECRET_SOCKS_PASS", `"username":`} {
		if strings.Contains(respStr, secret) {
			t.Fatalf("profile mutation response leaked %q", secret)
		}
	}
	if !strings.Contains(respStr, `"has_username":true`) || !strings.Contains(respStr, `"has_password":true`) {
		t.Fatalf("expected has_username/has_password flags in profile mutation response, got: %s", respStr)
	}
	poolAfter, _ := core.proxyPool.Snapshot()
	found, ok := poolAfter.FindProfile(socksSaved.ID)
	if !ok || found.Username != "alice" || found.Password != "SUPER_SECRET_SOCKS_PASS" || found.Name != "UK-SOCKS-Renamed" {
		t.Fatalf("expected preserved username+password and updated name, got %+v", found)
	}

	// Re-syncing subscription by ID with blank URL must also never echo URL credentials, path, or query tokens.
	subBody := `{"id":"` + savedSub.ID + `","name":"MySub","url":""}`
	subReq, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop/proxypool/subscription", bytes.NewBufferString(subBody))
	subReq.AddCookie(cookie)
	subReq.Header.Set("Origin", bridge.origin)
	subReq.Header.Set(desktopCSRFHeader, csrf)
	subResp, err := client.Do(subReq)
	if err != nil {
		t.Fatalf("resync subscription: %v", err)
	}
	var subBuf bytes.Buffer
	_, _ = subBuf.ReadFrom(subResp.Body)
	_ = subResp.Body.Close()
	subRespStr := subBuf.String()
	if subResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on subscription resync, got %d: %s", subResp.StatusCode, subRespStr)
	}
	for _, secret := range []string{"subuser", "SUB_URL_PASS", "SUPER_SECRET_SUB_TOKEN", "/api/v1/subscribe", fullSubURL, "SUB_NODE_SECRET_999"} {
		if strings.Contains(subRespStr, secret) {
			t.Fatalf("subscription mutation response leaked %q", secret)
		}
	}

	// Batch import response must never echo imported credentials or usernames.
	batchBody := `{"raw":"socks5://batchuser:BATCH_SECRET_PASS@127.0.0.1:1#BatchSocks\ntrojan://BATCH_TROJAN_SECRET@127.0.0.1:1#BatchTrojan","as_chain":false,"custom_name":""}`
	batchReq, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop/proxypool/import-batch", bytes.NewBufferString(batchBody))
	batchReq.AddCookie(cookie)
	batchReq.Header.Set("Origin", bridge.origin)
	batchReq.Header.Set(desktopCSRFHeader, csrf)
	batchResp, err := client.Do(batchReq)
	if err != nil {
		t.Fatalf("import batch: %v", err)
	}
	var batchBuf bytes.Buffer
	_, _ = batchBuf.ReadFrom(batchResp.Body)
	_ = batchResp.Body.Close()
	batchRespStr := batchBuf.String()
	if batchResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on import-batch, got %d: %s", batchResp.StatusCode, batchRespStr)
	}
	for _, secret := range []string{"batchuser", "BATCH_SECRET_PASS", "BATCH_TROJAN_SECRET", "alice", "SUPER_SECRET_SOCKS_PASS", `"username":`} {
		if strings.Contains(batchRespStr, secret) {
			t.Fatalf("import-batch response leaked %q", secret)
		}
	}

	// Probing a credential-bearing profile (failing against unreachable loopback port) must scrub all secrets from TestResult.
	core.proxyPool.mu.Lock()
	core.proxyPool.probeOpts = &clientproxy.ProbeOptions{
		Timeout:    300 * time.Millisecond,
		DNSServers: []string{"127.0.0.1:1"},
	}
	core.proxyPool.mu.Unlock()
	probeBody := `{"id":"` + socksSaved.ID + `","check_exit":false}`
	probeReq, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop/proxypool/probe", bytes.NewBufferString(probeBody))
	probeReq.AddCookie(cookie)
	probeReq.Header.Set("Origin", bridge.origin)
	probeReq.Header.Set(desktopCSRFHeader, csrf)
	probeResp, err := client.Do(probeReq)
	if err != nil {
		t.Fatalf("probe profile: %v", err)
	}
	var probeBuf bytes.Buffer
	_, _ = probeBuf.ReadFrom(probeResp.Body)
	_ = probeResp.Body.Close()
	probeRespStr := probeBuf.String()
	if probeResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on probe, got %d: %s", probeResp.StatusCode, probeRespStr)
	}
	for _, secret := range []string{"alice", "SUPER_SECRET_SOCKS_PASS", "batchuser", "BATCH_SECRET_PASS"} {
		if strings.Contains(probeRespStr, secret) {
			t.Fatalf("probe response leaked %q: %s", secret, probeRespStr)
		}
	}
}

func TestDesktopCoreUpsertProxyProfileFailsClosedOnTransientSnapshotError(t *testing.T) {
	dpapiPath := filepath.Join(t.TempDir(), "proxy-pool.dpapi")
	identityCodec := func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil }
	seedStore := newDPAPIProxyPoolStore(dpapiPath, identityCodec, identityCodec)
	saved, err := seedStore.UpsertProfile(clientproxy.Profile{
		Name:     "UK-SOCKS",
		Type:     clientproxy.ProfileTypeSOCKS5,
		Server:   "127.0.0.1",
		Port:     1080,
		Username: "alice",
		Password: "SUPER_SECRET_SOCKS_PASS",
	})
	if err != nil {
		t.Fatalf("seed UpsertProfile: %v", err)
	}

	var unprotectCalls atomic.Int32
	flakyStore := newDPAPIProxyPoolStore(dpapiPath, identityCodec, func(in []byte) ([]byte, error) {
		if unprotectCalls.Add(1) == 1 {
			return nil, errors.New("simulated transient DPAPI decrypt error")
		}
		return append([]byte(nil), in...), nil
	})
	core := newTestDesktopCore(t, &stubBridgeLocalOps{})
	core.proxyPool = flakyStore

	// Call #1 hits transient Snapshot() failure; must fail closed instead of clobbering stored credentials with blanks.
	if _, err := core.UpsertProxyProfileRedacted(desktopProxyProfileUpsertInput{
		ID:       saved.ID,
		Name:     "UK-SOCKS-Renamed",
		Type:     clientproxy.ProfileTypeSOCKS5,
		Server:   "127.0.0.1",
		Port:     1080,
		Username: "",
		Password: "",
	}); err == nil {
		t.Fatal("expected UpsertProxyProfileRedacted to fail closed when Snapshot() fails")
	}

	// Call #2 succeeds and must preserve both stored username and password.
	dto, err := core.UpsertProxyProfileRedacted(desktopProxyProfileUpsertInput{
		ID:       saved.ID,
		Name:     "UK-SOCKS-Renamed",
		Type:     clientproxy.ProfileTypeSOCKS5,
		Server:   "127.0.0.1",
		Port:     1080,
		Username: "",
		Password: "",
	})
	if err != nil {
		t.Fatalf("retry UpsertProxyProfileRedacted: %v", err)
	}
	if !dto.HasUsername || !dto.HasPassword {
		t.Fatalf("expected HasUsername=true and HasPassword=true, got %+v", dto)
	}
	snap, err := flakyStore.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot after retry: %v", err)
	}
	got, ok := snap.FindProfile(saved.ID)
	if !ok || got.Username != "alice" || got.Password != "SUPER_SECRET_SOCKS_PASS" || got.Name != "UK-SOCKS-Renamed" {
		t.Fatalf("stored credentials were lost or corrupted after transient Snapshot failure: %+v", got)
	}
}

func TestDesktopBridgeEnforcesBootstrapGateFailClosed(t *testing.T) {
	ops := &stubBridgeLocalOps{}
	core := newTestDesktopCore(t, ops)
	bridge, client, cookie, csrf := launchTestBridgeSession(t, core)

	nonReadyStates := []string{
		"connecting",
		"service_not_running",
		"access_denied",
		"standalone_setup",
		"config_mismatch",
		"invalid_config_path",
		"error",
	}
	blockedEndpoints := []string{
		"/api/desktop/calls/start",
		"/api/desktop/messages/send",
		"/api/desktop/esim/local/delete",
		"/api/desktop/core/logout",
		"/api/desktop/proxypool/profile",
	}

	for _, gs := range nonReadyStates {
		core.mu.Lock()
		core.gateState = gs
		core.mu.Unlock()
		for _, ep := range blockedEndpoints {
			req, _ := http.NewRequest(http.MethodPost, bridge.origin+ep, bytes.NewBufferString(`{}`))
			req.AddCookie(cookie)
			req.Header.Set("Origin", bridge.origin)
			req.Header.Set(desktopCSRFHeader, csrf)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("state=%s ep=%s: %v", gs, ep, err)
			}
			var payload struct {
				Code string `json:"code"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&payload)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusConflict || payload.Code != "desktop_gate_not_ready" {
				t.Fatalf("state=%s ep=%s expected 409 desktop_gate_not_ready, got %d (%q)", gs, ep, resp.StatusCode, payload.Code)
			}
		}
	}
}

func TestDesktopBridgeRejectsGETOnAllActionRoutes(t *testing.T) {
	ops := &stubBridgeLocalOps{}
	core := newTestDesktopCore(t, ops)
	bridge, client, cookie, _ := launchTestBridgeSession(t, core)

	actionRoutes := []string{
		"/api/desktop/core/logout",
		"/api/desktop/gate/standalone",
		"/api/desktop/gate/remote-only",
		"/api/desktop/esim/local/delete",
		"/api/desktop/calls/start",
		"/api/desktop/messages/send",
		"/api/desktop/proxypool/profile",
		"/api/desktop/proxypool/subscription",
	}
	for _, ep := range actionRoutes {
		req, _ := http.NewRequest(http.MethodGet, bridge.origin+ep, nil)
		req.AddCookie(cookie)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", ep, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s expected 405 Method Not Allowed, got %d", ep, resp.StatusCode)
		}
	}
}

func TestDesktopBridgeStandaloneSetupAllowsRemoteCoreLoginWithoutLocalHardware(t *testing.T) {
	t.Setenv("APPDATA", t.TempDir())
	mockCore := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/status":
			_, _ = w.Write([]byte(`{"configured":true,"username":"operator","authenticated":false}`))
		case "/api/auth/login":
			_, _ = w.Write([]byte(`{"ok":true,"authenticated":true,"token":"tok-standalone-test","csrf":"csrf-standalone-test"}`))
		case "/api/v1/snapshot":
			_, _ = w.Write([]byte(`{"lines":[],"agents":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockCore.Close()

	core := newDesktopAppCore(context.Background(), config{}, "")
	core.prefsPath = ""
	core.proxyPool = newInMemoryProxyPoolStoreForTest()
	core.hooks.installedService = func() (managementInstallation, error) {
		return managementInstallation{}, windows.ERROR_SERVICE_DOES_NOT_EXIST
	}
	t.Cleanup(core.Close)

	core.RefreshBootstrap(context.Background())
	if got := core.GateState(); got != "standalone_setup" {
		t.Fatalf("expected standalone_setup when service absent, got %q", got)
	}
	if core.getLocalOps() != nil {
		t.Fatal("expected nil localOps in standalone_setup before opting into Local-Only")
	}

	bridge, client, cookie, csrf := launchTestBridgeSession(t, core)
	postJSON := func(ep, payload string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, bridge.origin+ep, bytes.NewBufferString(payload))
		req.AddCookie(cookie)
		req.Header.Set("Origin", bridge.origin)
		req.Header.Set(desktopCSRFHeader, csrf)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", ep, err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, buf.Bytes()
	}

	// 1. /core/probe -> /core/trust-pin -> /core/login succeed directly from standalone_setup.
	st, raw := postJSON("/api/desktop/core/probe", `{"url":"`+mockCore.URL+`"}`)
	if st != http.StatusOK {
		t.Fatalf("expected 200 on /core/probe in standalone_setup, got %d: %s", st, string(raw))
	}
	var probeOut struct {
		LeafSHA256 string `json:"leaf_sha256"`
	}
	if err := json.Unmarshal(raw, &probeOut); err != nil || probeOut.LeafSHA256 == "" {
		t.Fatalf("missing leaf_sha256 from /core/probe: %s", string(raw))
	}

	st, raw = postJSON("/api/desktop/core/trust-pin", `{"url":"`+mockCore.URL+`","pin":"`+probeOut.LeafSHA256+`","session_only":true}`)
	if st != http.StatusOK {
		t.Fatalf("expected 200 on /core/trust-pin in standalone_setup, got %d: %s", st, string(raw))
	}

	st, raw = postJSON("/api/desktop/core/login", `{"url":"`+mockCore.URL+`","tls_mode":"pin","tls_pin":"`+probeOut.LeafSHA256+`","username":"operator","password":"secret","remember":false}`)
	if st != http.StatusOK {
		t.Fatalf("expected 200 on /core/login in standalone_setup, got %d: %s", st, string(raw))
	}
	if !core.BuildSnapshot().Core.Authenticated {
		t.Fatal("expected Core.Authenticated=true after /core/login from standalone_setup")
	}
	if core.getLocalOps() != nil {
		t.Fatal("remote Core login from standalone_setup must not enable Local-Only hardware ownership")
	}

	// 2. Business routes remain fail-closed while gateState == standalone_setup.
	for _, ep := range []string{"/api/desktop/calls/start", "/api/desktop/esim/local/delete", "/api/desktop/proxypool/profile"} {
		st, _ := postJSON(ep, `{}`)
		if st != http.StatusConflict {
			t.Fatalf("expected 409 desktop_gate_not_ready on %s in standalone_setup, got %d", ep, st)
		}
	}

	// 3. When an installed service exists (e.g. access_denied), /core/login, /gate/standalone, and /gate/remote-only MUST fail closed.
	core.hooks.installedService = func() (managementInstallation, error) {
		return managementInstallation{path: `C:\ProgramData\MDD\GoAgent\config.json`}, nil
	}
	core.mu.Lock()
	core.gateState = "access_denied"
	core.mu.Unlock()
	for _, ep := range []string{"/api/desktop/core/login", "/api/desktop/gate/standalone", "/api/desktop/gate/remote-only"} {
		st, _ := postJSON(ep, `{}`)
		if st != http.StatusConflict {
			t.Fatalf("expected 409 fail-closed on %s when service is installed, got %d", ep, st)
		}
	}
}

func TestDesktopCoreLocalESIMPersistenceFailureFailsClosed(t *testing.T) {
	var failProtect atomic.Bool
	dpapiPath := filepath.Join(t.TempDir(), "local-esim-store.dpapi")
	store := newDPAPIESIMStore(
		dpapiPath,
		func(in []byte) ([]byte, error) {
			if failProtect.Load() {
				return nil, errors.New("simulated DPAPI disk full")
			}
			return append([]byte(nil), in...), nil
		},
		func(in []byte) ([]byte, error) {
			return append([]byte(nil), in...), nil
		},
	)

	ops := &stubBridgeLocalOps{
		delResp: localESIMDeleteResponse{
			OK: true,
			Archives: []localESIMNotificationArchive{
				{
					EID:    "89049032000001000000000000000001",
					SHA256: strings.Repeat("a", 64),
					Entry: agentlink.EUICCNotificationEntry{
						SequenceNumber: 7,
						Event:          "delete",
						ICCID:          "8944300123456789012",
						Address:        "smdp.example.com",
					},
				},
			},
		},
		notifResp: agentlink.EUICCNotificationResponse{Acknowledged: true},
	}
	core := newTestDesktopCore(t, ops)
	core.esimStore = store
	core.mu.Lock()
	core.localESIMState = &localESIMState{
		ReaderName:          "Test Reader 0",
		SessionGeneration:   "sess-4",
		OwnershipGeneration: 4,
		EID:                 "89049032000001000000000000000001",
		ArchivedNotifs: []localESIMArchivedNotification{
			{
				EID:           "89049032000001000000000000000001",
				SeqNumber:     7,
				Operation:     "delete",
				ICCID:         "8944300123456789012",
				Address:       "smdp.example.com",
				PayloadB64:    "AQID",
				PayloadSHA256: strings.Repeat("a", 64),
			},
		},
	}
	core.mu.Unlock()

	// Ensure initial HealthError passes before enabling write failures.
	if err := store.HealthError(); err != nil {
		t.Fatalf("unexpected initial health error: %v", err)
	}
	failProtect.Store(true)

	// 1. DeleteLocalESIMProfile must NOT return nil error when archive upsert fails.
	if _, err := core.DeleteLocalESIMProfile(context.Background(), "8944300123456789012", "8944300123456789012", "9012", ""); err == nil {
		t.Fatal("expected DeleteLocalESIMProfile to fail closed when DPAPI archive persistence fails")
	}

	// 2. StartLocalESIMDownload must fail closed BEFORE dispatch when initial receipt write fails.
	if _, err := core.StartLocalESIMDownload(context.Background(), "LPA:1$smdp.example.com$MATCHING123", "", "", ""); err == nil {
		t.Fatal("expected StartLocalESIMDownload to fail closed when DPAPI receipt persistence fails")
	}

	// 3. ReplayLocalESIMNotification must fail closed when pre-dispatch durable intent fails.
	if _, err := core.ReplayLocalESIMNotification(context.Background(), 7, "8944300123456789012", strings.Repeat("a", 64), "", "", false); err == nil {
		t.Fatal("expected ReplayLocalESIMNotification to fail closed when DPAPI intent persistence fails")
	}
}

func TestDesktopCoreLocalESIMReplayRequiresExactArchiveSHA256(t *testing.T) {
	dpapiPath := filepath.Join(t.TempDir(), "local-esim-store.dpapi")
	store := newDPAPIESIMStore(
		dpapiPath,
		func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil },
		func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil },
	)

	archiveSHA := strings.Repeat("a", 64)
	wrongSHA := strings.Repeat("b", 64)
	eid := "89049032000001000000000000000001"
	iccid := "8944300123456789012"

	ops := &stubBridgeLocalOps{
		notifResp: agentlink.EUICCNotificationResponse{Acknowledged: true},
	}
	core := newTestDesktopCore(t, ops)
	core.esimStore = store
	core.mu.Lock()
	core.localESIMState = &localESIMState{
		ReaderName:          "Test Reader 0",
		SessionGeneration:   "sess-4",
		OwnershipGeneration: 4,
		EID:                 eid,
		ArchivedNotifs: []localESIMArchivedNotification{
			{
				EID:           eid,
				SeqNumber:     7,
				Operation:     "delete",
				ICCID:         iccid,
				Address:       "smdp.example.com",
				PayloadB64:    "AQID",
				PayloadSHA256: archiveSHA,
			},
		},
	}
	core.mu.Unlock()

	// 1. Direct call with omitted expected_sha256 must fail closed before dispatching or recording intent.
	if _, err := core.ReplayLocalESIMNotification(context.Background(), 7, iccid, "", "", "", false); err == nil {
		t.Fatal("expected ReplayLocalESIMNotification to reject omitted expected_sha256")
	}
	// 2. Direct call with wrong 64-hex SHA must also fail closed.
	if _, err := core.ReplayLocalESIMNotification(context.Background(), 7, iccid, wrongSHA, "", "", false); err == nil {
		t.Fatal("expected ReplayLocalESIMNotification to reject mismatched expected_sha256")
	}
	// 3. HTTP bridge route omitting expected_sha256 must return 409 and never dispatch.
	bridge, client, cookie, csrf := launchTestBridgeSession(t, core)
	req, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop/esim/local/notifications/replay", bytes.NewBufferString(`{"seq_number":7,"confirm_iccid":"`+iccid+`"}`))
	req.AddCookie(cookie)
	req.Header.Set("Origin", bridge.origin)
	req.Header.Set(desktopCSRFHeader, csrf)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("replay bridge request: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 when expected_sha256 omitted, got %d", resp.StatusCode)
	}

	ops.mu.Lock()
	calls := ops.esimNotifCalls
	ops.mu.Unlock()
	if calls != 0 {
		t.Fatalf("expected 0 ESIMNotifications dispatches when expected_sha256 missing/mismatched, got %d", calls)
	}
	if store.HasUnresolvedReplayIntent(eid, 7, archiveSHA, "smdp.example.com") {
		t.Fatal("expected zero replay intents persisted when expected_sha256 validation failed")
	}
}

func TestDesktopCoreLocalESIMDownloadPostDispatchReceiptFailureRecoveryAndDuplicateBlock(t *testing.T) {
	var failProtect atomic.Bool
	dpapiPath := filepath.Join(t.TempDir(), "local-esim-download-recovery.dpapi")
	newStore := func() *dpapiESIMStore {
		return newDPAPIESIMStore(
			dpapiPath,
			func(in []byte) ([]byte, error) {
				if failProtect.Load() {
					return nil, errors.New("simulated post-dispatch DPAPI write failure")
				}
				return append([]byte(nil), in...), nil
			},
			func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil },
		)
	}

	eid := "89049032000001000000000000000001"
	var jobDone atomic.Bool
	var zeroGenStatusRejects atomic.Int32
	var mismatchStatusRejects atomic.Int32
	var requiredGen atomic.Uint64
	ops := &stubBridgeLocalOps{}
	ops.dlFn = func(req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
		if req.Action == agentlink.EUICCDownloadStart {
			return agentlink.EUICCDownloadResponse{
				OperationID: req.OperationID,
				EID:         req.EID,
				Job: &agentlink.EUICCDownloadJob{
					State: agentlink.EUICCDownloadRunning,
					Stage: agentlink.EUICCDownloadStageAuthenticateClient,
				},
			}, nil
		}
		if req.OwnershipGeneration == 0 {
			zeroGenStatusRejects.Add(1)
			return agentlink.EUICCDownloadResponse{}, &coreAPIError{
				Status: http.StatusBadRequest,
				Code:   "ownership_generation_required",
			}
		}
		if want := requiredGen.Load(); want > 0 && req.OwnershipGeneration != want {
			mismatchStatusRejects.Add(1)
			return agentlink.EUICCDownloadResponse{}, &coreAPIError{
				Status: http.StatusConflict,
				Code:   "ownership_generation_mismatch",
			}
		}
		state := agentlink.EUICCDownloadRunning
		if jobDone.Load() {
			state = agentlink.EUICCDownloadCompleted
		}
		return agentlink.EUICCDownloadResponse{
			OperationID: req.OperationID,
			EID:         req.EID,
			Job: &agentlink.EUICCDownloadJob{
				State: state,
				Stage: agentlink.EUICCDownloadStageCompleted,
			},
		}, nil
	}

	// Core 1: pre-dispatch queued receipt succeeds; then receipt writes fail right as download completes.
	core1 := newTestDesktopCore(t, ops)
	core1.esimStore = newStore()
	core1.downloadPollInterval = 25 * time.Millisecond
	core1.mu.Lock()
	core1.localESIMState = &localESIMState{
		ReaderName:          "Test Reader 0",
		SessionGeneration:   "sess-4",
		OwnershipGeneration: 4,
		EID:                 eid,
	}
	core1.mu.Unlock()

	if _, err := core1.StartLocalESIMDownload(context.Background(), "LPA:1$smdp.example.com$MATCHING123", "", "", ""); err != nil {
		t.Fatalf("initial StartLocalESIMDownload failed: %v", err)
	}
	failProtect.Store(true)
	jobDone.Store(true)

	// Wait until background poller has observed completed status and failed to persist the terminal receipt.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ops.mu.Lock()
		sc := ops.dlStatusCalls
		ops.mu.Unlock()
		if sc >= 1 && core1.BuildSnapshot().ESIM.LocalError != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap1 := core1.BuildSnapshot()
	if snap1.ESIM.ActiveDownloadOp == "" {
		t.Fatal("expected ActiveDownloadOp to remain set when terminal receipt DPAPI write failed")
	}
	if snap1.ESIM.LocalError == "" {
		t.Fatal("expected explicit unknown/receipt-write error in ESIM.LocalError")
	}

	// Duplicate start while terminal receipt is uncommitted MUST be rejected fail-closed.
	if _, err := core1.StartLocalESIMDownload(context.Background(), "LPA:1$smdp.example.com$MATCHING999", "", "", ""); err == nil {
		t.Fatal("expected duplicate StartLocalESIMDownload to be rejected while receipt commit is pending")
	}
	ops.mu.Lock()
	startsAfterDup1 := ops.dlStartCalls
	ops.mu.Unlock()
	if startsAfterDup1 != 1 {
		t.Fatalf("expected 1 total EUICCDownloadStart dispatch, got %d", startsAfterDup1)
	}

	// Simulate restart: close core1 and construct core2 pointing at the same DPAPI file (still queued on disk).
	core1.Close()

	// Also verify the production startup ordering case: start recovery when neither localStatus
	// nor localESIMState nor a persisted OwnershipGeneration is present yet, then supply
	// localStatus afterward via RefreshLocalStatus.
	legacyPath := filepath.Join(t.TempDir(), "legacy-zero-gen-esim.dpapi")
	identityCodec := func(in []byte) ([]byte, error) { return append([]byte(nil), in...), nil }
	legacySeed := newDPAPIESIMStore(legacyPath, identityCodec, identityCodec)
	if err := legacySeed.UpsertDownloadReceipt(localESIMDownloadReceipt{
		OperationID: "esim-dl-legacy-zero-gen",
		ReaderName:  "Test Reader 0",
		EID:         eid,
		SMDPAddress: "smdp.example.com",
		State:       string(agentlink.EUICCDownloadQueued),
		StartedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed legacy zero-gen receipt: %v", err)
	}
	coreLegacy := newTestDesktopCore(t, ops)
	coreLegacy.esimStore = newDPAPIESIMStore(legacyPath, identityCodec, identityCodec)
	coreLegacy.downloadPollInterval = 25 * time.Millisecond
	// Invoke recovery with localStatus == nil and localESIMState == nil; must defer cleanly without wedging.
	coreLegacy.StartESIMDownloadRecovery()
	if got := coreLegacy.BuildSnapshot().ESIM.ActiveDownloadOp; got != "" {
		t.Fatalf("expected StartESIMDownloadRecovery to defer when OwnershipGeneration unavailable, got active=%q", got)
	}
	if z := zeroGenStatusRejects.Load(); z != 0 {
		t.Fatalf("expected 0 generation-0 status polls while deferred, got %d", z)
	}
	// Now supply local status (OwnershipGeneration == 3 from stubBridgeLocalOps.LocalStatus) and verify recovery settles to completed.
	coreLegacy.RefreshLocalStatus(context.Background())
	deadline = time.Now().Add(3 * time.Second)
	legacyResolved := false
	for time.Now().Before(deadline) {
		receipts, err := coreLegacy.esimStore.ListDownloadReceiptsByEID(eid)
		if err == nil && len(receipts) == 1 && receipts[0].State == string(agentlink.EUICCDownloadCompleted) && coreLegacy.BuildSnapshot().ESIM.ActiveDownloadOp == "" {
			legacyResolved = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !legacyResolved {
		receipts, _ := coreLegacy.esimStore.ListDownloadReceiptsByEID(eid)
		t.Fatalf("expected deferred startup recovery to settle after RefreshLocalStatus; active=%q receipts=%+v", coreLegacy.BuildSnapshot().ESIM.ActiveDownloadOp, receipts)
	}
	if z := zeroGenStatusRejects.Load(); z != 0 {
		t.Fatalf("expected 0 generation-0 status polls throughout deferred recovery, got %d", z)
	}
	coreLegacy.Close()

	// Verify production error-return path for ownership_generation_mismatch: receipt starts with
	// stale generation 3, local owner has moved to generation 5 and returns *coreAPIError with
	// empty response body on generation != 5. Reconciliation must refresh LocalStatus to generation 5
	// and commit the durable terminal completed receipt.
	mismatchPath := filepath.Join(t.TempDir(), "stale-gen-mismatch-esim.dpapi")
	mismatchSeed := newDPAPIESIMStore(mismatchPath, identityCodec, identityCodec)
	if err := mismatchSeed.UpsertDownloadReceipt(localESIMDownloadReceipt{
		OperationID:         "esim-dl-stale-gen-3",
		ReaderName:          "Test Reader 0",
		OwnershipGeneration: 3,
		EID:                 eid,
		SMDPAddress:         "smdp.example.com",
		State:               string(agentlink.EUICCDownloadQueued),
		StartedAt:           time.Now().UTC(),
		UpdatedAt:           time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed stale-gen receipt: %v", err)
	}
	ops.mu.Lock()
	ops.ownGen = 5
	ops.mu.Unlock()
	requiredGen.Store(5)
	coreMismatch := newTestDesktopCore(t, ops)
	coreMismatch.esimStore = newDPAPIESIMStore(mismatchPath, identityCodec, identityCodec)
	coreMismatch.downloadPollInterval = 25 * time.Millisecond
	coreMismatch.StartESIMDownloadRecovery()

	deadline = time.Now().Add(3 * time.Second)
	mismatchResolved := false
	for time.Now().Before(deadline) {
		receipts, err := coreMismatch.esimStore.ListDownloadReceiptsByEID(eid)
		if err == nil && len(receipts) == 1 &&
			receipts[0].State == string(agentlink.EUICCDownloadCompleted) &&
			receipts[0].OwnershipGeneration == 5 &&
			coreMismatch.BuildSnapshot().ESIM.ActiveDownloadOp == "" {
			mismatchResolved = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !mismatchResolved {
		receipts, _ := coreMismatch.esimStore.ListDownloadReceiptsByEID(eid)
		t.Fatalf("expected ownership_generation_mismatch error path to refresh generation to 5 and commit completed; active=%q receipts=%+v", coreMismatch.BuildSnapshot().ESIM.ActiveDownloadOp, receipts)
	}
	if m := mismatchStatusRejects.Load(); m < 1 {
		t.Fatalf("expected at least 1 ownership_generation_mismatch error before generation refresh, got %d", m)
	}
	coreMismatch.Close()
	requiredGen.Store(0)
	ops.mu.Lock()
	ops.ownGen = 3
	ops.mu.Unlock()

	// Now verify restarted core2 over core1's DPAPI file (starting with no localStatus/localESIMState):
	core2 := newTestDesktopCore(t, ops)
	core2.esimStore = newStore()
	core2.downloadPollInterval = 25 * time.Millisecond

	// Re-enable DPAPI writes AFTER proving duplicate start is rejected once localESIMState is set.
	core2.mu.Lock()
	core2.localESIMState = &localESIMState{
		ReaderName:          "Test Reader 0",
		SessionGeneration:   "sess-4",
		OwnershipGeneration: 4,
		EID:                 eid,
	}
	core2.mu.Unlock()
	if _, err := core2.StartLocalESIMDownload(context.Background(), "LPA:1$smdp.example.com$MATCHING888", "", "", ""); err == nil {
		t.Fatal("expected duplicate StartLocalESIMDownload on restarted core to fail closed while durable receipt is queued")
	}
	ops.mu.Lock()
	startsAfterDup2 := ops.dlStartCalls
	ops.mu.Unlock()
	if startsAfterDup2 != 1 {
		t.Fatalf("expected still 1 total EUICCDownloadStart dispatch after restart duplicate attempt, got %d", startsAfterDup2)
	}

	failProtect.Store(false)
	core2.RefreshLocalStatus(context.Background())

	deadline = time.Now().Add(3 * time.Second)
	resolved := false
	for time.Now().Before(deadline) {
		receipts, err := core2.esimStore.ListDownloadReceiptsByEID(eid)
		if err == nil && len(receipts) == 1 && receipts[0].State == string(agentlink.EUICCDownloadCompleted) && core2.BuildSnapshot().ESIM.ActiveDownloadOp == "" {
			resolved = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !resolved {
		receipts, _ := core2.esimStore.ListDownloadReceiptsByEID(eid)
		t.Fatalf("expected startup recovery to commit terminal completed receipt and clear ActiveDownloadOp; active=%q receipts=%+v", core2.BuildSnapshot().ESIM.ActiveDownloadOp, receipts)
	}
	if z := zeroGenStatusRejects.Load(); z != 0 {
		t.Fatalf("expected 0 generation-0 status polls, got %d", z)
	}
}

func TestWebView2HostOpenReleaseReopenLifecycle(t *testing.T) {
	requireLive := os.Getenv("MDD_REQUIRE_WEBVIEW2_LIFECYCLE_TEST") == "1"
	skipOrFatal := func(format string, args ...any) {
		t.Helper()
		if requireLive {
			t.Fatalf(format, args...)
		}
		t.Skipf(format, args...)
	}

	ver, err := webviewloader.GetInstalledVersion()
	if err != nil || strings.TrimSpace(ver) == "" {
		skipOrFatal("Evergreen WebView2 Runtime unavailable in test environment (ver=%q err=%v)", ver, err)
	}

	if strings.TrimSpace(os.Getenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS")) == "" {
		t.Setenv("WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS", "--disable-gpu --no-first-run")
	}

	tmpLocalAppData := t.TempDir()
	t.Setenv("LOCALAPPDATA", tmpLocalAppData)

	done := make(chan error, 1)
	stopNudge := make(chan struct{})
	defer close(stopNudge)
	go func() {
		ensureWin32STA()
		var hInst windows.Handle
		if err := windows.GetModuleHandleEx(0, nil, &hInst); err != nil {
			done <- err
			return
		}
		core := newDesktopAppCore(context.Background(), config{}, "")
		core.prefsPath = ""
		core.proxyPool = newInMemoryProxyPoolStoreForTest()
		core.mu.Lock()
		core.localOps = &stubBridgeLocalOps{}
		core.gateState = "ready"
		core.mu.Unlock()
		defer core.Close()

		host := &win32WebView2Host{
			core:      core,
			hInstance: hInst,
		}
		setActiveWebView2Host(host)
		defer setActiveWebView2Host(nil)

		if err := host.registerWindowClasses(); err != nil {
			done <- err
			return
		}
		if err := host.createTrayWindow(); err != nil {
			done <- err
			return
		}
		// Periodically post a harmless WM_NULL to the tray message window so
		// edge.Chromium.Embed's GetMessageW loop wakes promptly in quiet headless sessions.
		go func(hwnd uintptr) {
			ticker := time.NewTicker(200 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopNudge:
					return
				case <-ticker.C:
					if hwnd != 0 {
						_, _, _ = procPostMessageW.Call(hwnd, 0, 0, 0)
					}
				}
			}
		}(host.trayHwnd)
		defer func() {
			host.releaseUIOnMain("test_cleanup")
			if host.trayHwnd != 0 {
				_, _, _ = procDestroyWindow.Call(host.trayHwnd)
			}
		}()

		pid := uint32(os.Getpid())

		// Cycle 1: Open -> Close -> verify 0 descendant msedgewebview2.exe processes.
		host.openUIOnMain("overview")
		if host.uiHwnd == 0 || host.chromium == nil {
			done <- errors.New("skip: non-interactive desktop session could not embed WebView2 window")
			return
		}
		host.releaseUIOnMain("window_close")
		deadline := time.Now().Add(6 * time.Second)
		for countDescendantWebView2Processes(pid) > 0 && time.Now().Before(deadline) {
			time.Sleep(150 * time.Millisecond)
		}
		if rem := countDescendantWebView2Processes(pid); rem != 0 {
			done <- errors.New("descendant msedgewebview2.exe remained after first ReleaseUI")
			return
		}

		// Cycle 2: Reopen -> Idle release -> verify telemetry & 0 descendant processes.
		host.openUIOnMain("calls")
		if host.uiHwnd == 0 || host.chromium == nil {
			done <- errors.New("failed to reopen WebView2 after ReleaseUI")
			return
		}
		host.releaseUIOnMain("idle_minimized")
		deadline = time.Now().Add(6 * time.Second)
		for countDescendantWebView2Processes(pid) > 0 && time.Now().Before(deadline) {
			time.Sleep(150 * time.Millisecond)
		}
		if rem := countDescendantWebView2Processes(pid); rem != 0 {
			done <- errors.New("descendant msedgewebview2.exe remained after second ReleaseUI")
			return
		}

		snap := core.BuildSnapshot()
		if snap.Runtime.WebView2Active || snap.Runtime.WebView2LoadCount != 2 || snap.Runtime.WebView2ReleaseCount != 2 {
			done <- errors.New("unexpected WebView2 load/release telemetry counts")
			return
		}
		done <- nil
	}()

	select {
	case runErr := <-done:
		if runErr != nil {
			if strings.HasPrefix(runErr.Error(), "skip:") {
				skipOrFatal("%s", runErr.Error())
			}
			t.Fatal(runErr)
		}
	case <-time.After(30 * time.Second):
		skipOrFatal("WebView2 COM initialization timed out in headless CI session")
	}
}
