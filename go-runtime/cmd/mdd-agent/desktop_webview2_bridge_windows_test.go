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
	mu                sync.Mutex
	mode              string
	ownGen            uint64
	sessGen           string
	cardIDOnMode      string
	extraReaders      []localReaderStatus
	localStatusErr    error
	localStatusFn     func() (localStatusResponse, error)
	simIdentity       agentsim.LocalSIMIdentity
	readIDCalls       int
	readIDFn          func(localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error)
	esimNotifCalls    int
	dlStartCalls      int
	dlStatusCalls     int
	delResp           localESIMDeleteResponse
	dlResp            agentlink.EUICCDownloadResponse
	dlStatusResp      *agentlink.EUICCDownloadResponse
	dlFn              func(localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error)
	notifResp         agentlink.EUICCNotificationResponse
	callLeaseErr      error
	callLeaseFailOnce bool
	callLeaseFn       func(localCallLeaseRequest) (localCallLease, bool, error)
}

func (s *stubBridgeLocalOps) LocalStatus(_ context.Context) (localStatusResponse, error) {
	s.mu.Lock()
	fn := s.localStatusFn
	statusErr := s.localStatusErr
	mode := s.mode
	if mode == "" {
		mode = "shared"
	}
	ownGen := s.ownGen
	if ownGen == 0 {
		ownGen = 3
	}
	sessGen := s.sessGen
	if sessGen == "" {
		sessGen = "sess-3"
	}
	readers := []localReaderStatus{
		{
			ReaderName:          "Test Reader 0",
			ATRPresent:          true,
			CardPresent:         true,
			CardID:              s.cardIDOnMode,
			SharingMode:         mode,
			SharingState:        mode,
			OwnershipGeneration: ownGen,
			SessionGeneration:   sessGen,
		},
	}
	readers = append(readers, s.extraReaders...)
	s.mu.Unlock()
	if fn != nil {
		return fn()
	}
	if statusErr != nil {
		return localStatusResponse{}, statusErr
	}
	return localStatusResponse{
		Version:          1,
		AgentState:       "running",
		ConnectionState:  "connected",
		Readers:          readers,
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

func (s *stubBridgeLocalOps) ReadSIMIdentity(_ context.Context, req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
	s.mu.Lock()
	s.readIDCalls++
	fn := s.readIDFn
	id := s.simIdentity
	s.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return id, nil
}

func (s *stubBridgeLocalOps) RunSIMAKA(_ context.Context, _ localSIMAKARequest) (localSIMAKAResponse, error) {
	return localSIMAKAResponse{}, nil
}

func (s *stubBridgeLocalOps) VerifySIMPIN(_ context.Context, _ localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error) {
	return agentlink.SIMPINResponse{}, nil
}

func (s *stubBridgeLocalOps) UpdateCallLease(_ context.Context, req localCallLeaseRequest) (localCallLease, bool, error) {
	s.mu.Lock()
	fn := s.callLeaseFn
	err := s.callLeaseErr
	if err != nil && s.callLeaseFailOnce {
		s.callLeaseErr = nil
		s.callLeaseFailOnce = false
	}
	s.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	if err != nil {
		return localCallLease{}, false, err
	}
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

func TestDesktopCoreVoWiFiAutoStartApplyAndRetrySemantics(t *testing.T) {
	// 1. classifyLocalVoWiFiFailure covers all 7 diagnostic layers accurately.
	layerCases := []struct {
		errLayer string
		code     string
		detail   string
		sipCode  int
		want     string
	}{
		{"", "call_lease_uncertain", "active call pending", 0, "call_lease"},
		{"", "sim_pin_required", "PIN locked", 0, "sim"},
		{"", "proxy_bridge_failed", "socks5 connect refused", 0, "proxy"},
		{"", "ike_timeout", "epdg udp handshake timed out", 0, "epdg_ike"},
		{"", "eap_aka_auth_reject", "authentication rejected", 0, "eap_aka"},
		{"", "ims_register_failed", "forbidden", 403, "ims_sip"},
		{"sip", "unknown", "generic", 0, "ims_sip"},
		{"", "helper_exit", "unexpected exit", 0, "system"},
	}
	for _, tc := range layerCases {
		if got := classifyLocalVoWiFiFailure(tc.errLayer, tc.code, tc.detail, tc.sipCode); got != tc.want {
			t.Fatalf("classifyLocalVoWiFiFailure(%q,%q,%q,%d) = %q, want %q", tc.errLayer, tc.code, tc.detail, tc.sipCode, got, tc.want)
		}
	}

	// 2. Setup isolated core + bridge with present local-mode reader.
	const testICCID = "8944300123456789012"
	ops := &stubBridgeLocalOps{
		mode:         "local",
		cardIDOnMode: testICCID,
		simIdentity: agentsim.LocalSIMIdentity{
			ICCID:             testICCID,
			IMSI:              "234301234567890",
			MSISDN:            "+447700900123",
			SessionGeneration: "sess-3",
			PINRequired:       false,
		},
	}
	core := newTestDesktopCore(t, ops)
	core.vowifiOverrides = &dpapiVoWiFiOverridesStore{
		path:      filepath.Join(t.TempDir(), "vowifi-overrides.json"),
		protect:   func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		loaded:    true,
		state: localVoWiFiOverridesState{
			SchemaVersion:       1,
			AutoRegisterOnLocal: false,
			CardOverrides:       make(map[string]localVoWiFiCarrierOverrides),
		},
	}

	// RefreshLocalStatus with AutoRegisterOnLocal=false must leave reader stopped and count PendingSetupCount=1.
	core.RefreshLocalStatus(context.Background())
	if _, err := core.ReadLocalSIMIdentity(context.Background(), "Test Reader 0"); err != nil {
		t.Fatalf("ReadLocalSIMIdentity: %v", err)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("expected 0 VoWiFi runtimes while AutoRegisterOnLocal=false, got %+v", states)
	}
	snap := core.BuildSnapshot()
	if snap.Attention.PendingSetupCount != 1 {
		t.Fatalf("expected PendingSetupCount=1 for stopped local reader, got %d", snap.Attention.PendingSetupCount)
	}

	// 3. RetryNow must return false for "registered"/"starting"/"permanent_failed"/"pin_required"/"call_lease_uncertain"
	// and return true ONLY for "retrying" without call_lease_uncertain.
	fakeRT := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		retryNowCh: make(chan struct{}, 1),
		state: localVoWiFiSessionState{
			ReaderName: "Test Reader 0",
			ICCID:      testICCID,
			State:      "registered",
			Stage:      "ready",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = fakeRT
	core.localVoWiFi.mu.Unlock()

	if core.localVoWiFi.RetryNow("Test Reader 0") {
		t.Fatal("RetryNow returned true for registered session; must return false so ReconnectLocalVoWiFi restarts helper")
	}
	fakeRT.mu.Lock()
	fakeRT.state.State = "starting"
	fakeRT.mu.Unlock()
	if core.localVoWiFi.RetryNow("Test Reader 0") {
		t.Fatal("RetryNow returned true for starting session; must return false")
	}
	fakeRT.mu.Lock()
	fakeRT.state.State = "retrying"
	fakeRT.state.Code = "call_lease_uncertain"
	fakeRT.mu.Unlock()
	if core.localVoWiFi.RetryNow("Test Reader 0") {
		t.Fatal("RetryNow returned true while call_lease_uncertain")
	}
	fakeRT.mu.Lock()
	fakeRT.state.Code = "ike_timeout"
	fakeRT.mu.Unlock()
	if !core.localVoWiFi.RetryNow("Test Reader 0") {
		t.Fatal("RetryNow returned false for retrying session; expected true")
	}
	select {
	case <-fakeRT.retryNowCh:
	default:
		t.Fatal("expected RetryNow to signal retryNowCh")
	}

	// Verify PendingSetupCount drops to 0 when reader is registered, then rises when a searching modem is present.
	fakeRT.mu.Lock()
	fakeRT.state.State = "registered"
	fakeRT.state.Stage = "ready"
	fakeRT.mu.Unlock()
	if got := core.BuildSnapshot().Attention.PendingSetupCount; got != 0 {
		t.Fatalf("expected PendingSetupCount=0 when local reader is registered, got %d", got)
	}
	core.mu.Lock()
	core.localStatus.Modems = []localModemStatus{
		{EquipmentID: "modem-1", SIMState: "ready", Registration: "searching"},
	}
	core.mu.Unlock()
	if got := core.BuildSnapshot().Attention.PendingSetupCount; got != 1 {
		t.Fatalf("expected PendingSetupCount=1 for searching cellular modem, got %d", got)
	}
	core.mu.Lock()
	core.localStatus.Modems[0].Registration = "home"
	core.mu.Unlock()
	if got := core.BuildSnapshot().Attention.PendingSetupCount; got != 0 {
		t.Fatalf("expected PendingSetupCount=0 when cellular modem registered home, got %d", got)
	}

	// Clean fake session before testing bridge auto-start and binding apply.
	core.localVoWiFi.mu.Lock()
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()

	bridge, err := startDesktopBridgeServer(core, "readers")
	if err != nil {
		t.Fatalf("startDesktopBridgeServer: %v", err)
	}
	defer bridge.Close()

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       5 * time.Second,
	}
	launchResp, err := noRedirect.Get(bridge.LaunchURL("readers"))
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
	bootReq, _ := http.NewRequest(http.MethodGet, bridge.origin+"/api/desktop/bootstrap", nil)
	bootReq.AddCookie(hostCookie)
	bootResp, err := noRedirect.Do(bootReq)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	var bootPayload struct {
		CSRFToken string `json:"csrf_token"`
	}
	_ = json.NewDecoder(bootResp.Body).Decode(&bootPayload)
	_ = bootResp.Body.Close()

	postBridge := func(path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, bridge.origin+"/api/desktop"+path, bytes.NewBufferString(body))
		req.AddCookie(hostCookie)
		req.Header.Set("Origin", bridge.origin)
		req.Header.Set(desktopCSRFHeader, bootPayload.CSRFToken)
		r, err := noRedirect.Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}

	// 4. POST /proxypool/binding with skip_apply=true saves binding WITHOUT starting VoWiFi.
	st, out := postBridge("/proxypool/binding", `{"card_id":"`+testICCID+`","proxy_id":"direct","imei":"","skip_apply":true}`)
	if st != http.StatusOK || out["applied"] != false {
		t.Fatalf("skip_apply binding unexpected response: status=%d out=%+v", st, out)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("skip_apply unexpectedly started VoWiFi: %+v", states)
	}

	// 5. POST /proxypool/binding with start_if_stopped=true (empty apply_reader) auto-matches reader and starts VoWiFi.
	st, out = postBridge("/proxypool/binding", `{"card_id":"`+testICCID+`","proxy_id":"direct","imei":"","start_if_stopped":true}`)
	if st != http.StatusOK || out["applied"] != true {
		t.Fatalf("start_if_stopped binding unexpected response: status=%d out=%+v", st, out)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 1 {
		t.Fatalf("expected start_if_stopped to start VoWiFi runtime, got %+v", states)
	}

	// 6. StopLocalVoWiFi records manualStoppedGen so RefreshLocalStatus does NOT auto-restart,
	// while enabling auto_register=true via /readers/vowifi/overrides clears manualStoppedGen and starts immediately.
	if err := core.StopLocalVoWiFi("Test Reader 0"); err != nil {
		t.Fatalf("StopLocalVoWiFi: %v", err)
	}
	autoTrue := true
	if err := core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoTrue); err != nil {
		t.Fatalf("Save autoRegister: %v", err)
	}
	core.RefreshLocalStatus(context.Background())
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("manual stop was overridden by RefreshLocalStatus: %+v", states)
	}
	st, _ = postBridge("/readers/vowifi/overrides", `{"card_iccid":"","overrides":{},"auto_register":true}`)
	if st != http.StatusOK {
		t.Fatalf("POST /readers/vowifi/overrides status=%d", st)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(core.localVoWiFi.SnapshotStates()) == 0 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 1 {
		t.Fatalf("expected enabling auto_register via bridge to immediately start idle local reader, got %+v", states)
	}
	_ = core.StopLocalVoWiFi("Test Reader 0")

	// 7. Finding #1: Seeded carrier Retry-After holdoff MUST NOT be bypassed or deleted
	// by saving/applying a binding or per-card carrier override.
	holdoffRT := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		retryNowCh: make(chan struct{}, 1),
		state: localVoWiFiSessionState{
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-3",
			State:             "retrying",
			Stage:             "backoff",
			Code:              "carrier_retry_after",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = holdoffRT
	core.localVoWiFi.mu.Unlock()
	core.localVoWiFi.recordHoldoff(testICCID, "sess-3", 60_000, false, "carrier_retry_after", "429 Retry-After")

	st, out = postBridge("/proxypool/binding", `{"card_id":"`+testICCID+`","proxy_id":"direct","imei":"","apply_reader":"Test Reader 0","start_if_stopped":true}`)
	if st != http.StatusOK || out["applied"] != false {
		t.Fatalf("binding apply bypassed carrier Retry-After holdoff: status=%d out=%+v", st, out)
	}
	select {
	case <-holdoffRT.retryNowCh:
		t.Fatal("binding apply unexpectedly woke retryNowCh during carrier Retry-After holdoff")
	default:
	}
	if _, active := core.localVoWiFi.ActiveCarrierHoldoff(testICCID, "sess-3"); !active {
		t.Fatal("binding apply deleted active carrier Retry-After holdoff")
	}

	st, out = postBridge("/readers/vowifi/overrides", `{"card_iccid":"`+testICCID+`","overrides":{"ims_apn":"ims"},"apply_reader":"Test Reader 0","apply_running":true}`)
	if st != http.StatusOK || out["applied"] != false {
		t.Fatalf("override apply bypassed carrier Retry-After holdoff: status=%d out=%+v", st, out)
	}
	select {
	case <-holdoffRT.retryNowCh:
		t.Fatal("override apply unexpectedly woke retryNowCh during carrier Retry-After holdoff")
	default:
	}
	if _, active := core.localVoWiFi.ActiveCarrierHoldoff(testICCID, "sess-3"); !active {
		t.Fatal("override apply deleted active carrier Retry-After holdoff")
	}
	// Clean holdoff & fake runtime for next subtests.
	core.localVoWiFi.mu.Lock()
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	delete(core.localVoWiFi.holdoffs, localCarrierHoldoffKey(testICCID, "sess-3"))
	core.localVoWiFi.mu.Unlock()

	// 8. Round-2 Finding #1 & #3: Live SIM swap BEFORE teardown (cache still says SIM A while live owner
	// holds SIM B) MUST NOT tear down existing runtime or report applied=true; and explicit apply_reader
	// with start_if_stopped=false MUST NOT start a stopped reader.
	const otherICCID = "8944300999999999999"
	liveSwapRT := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		state: localVoWiFiSessionState{
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-3",
			State:             "registered",
			Stage:             "ready",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = liveSwapRT
	core.localVoWiFi.mu.Unlock()
	// Physically swap SIM in owner without refreshing desktop cache:
	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-swap"
	ops.simIdentity = agentsim.LocalSIMIdentity{
		ICCID:             otherICCID,
		IMSI:              "234309999999999",
		SessionGeneration: "sess-swap",
	}
	ops.mu.Unlock()
	st, out = postBridge("/proxypool/binding", `{"card_id":"`+testICCID+`","proxy_id":"direct","imei":"","apply_reader":"Test Reader 0","start_if_stopped":true}`)
	if st != http.StatusOK || out["applied"] != false || out["apply_warning"] == nil {
		t.Fatalf("live SIM swap before teardown should fail closed with warning: status=%d out=%+v", st, out)
	}
	core.localVoWiFi.mu.Lock()
	stillLiveSwapRT := core.localVoWiFi.sessions["Test Reader 0"] == liveSwapRT
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()
	if !stillLiveSwapRT {
		t.Fatal("ApplyLocalVoWiFiConfig tore down runtime before verifying live SIM")
	}

	// Restore SIM A in owner & refresh cache, then verify start_if_stopped=false with explicit apply_reader.
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-3"
	ops.simIdentity = agentsim.LocalSIMIdentity{
		ICCID:             testICCID,
		IMSI:              "234301234567890",
		MSISDN:            "+447700900123",
		SessionGeneration: "sess-3",
	}
	ops.mu.Unlock()
	autoFalse := false
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	core.RefreshLocalStatus(context.Background())

	st, out = postBridge("/proxypool/binding", `{"card_id":"`+testICCID+`","proxy_id":"direct","imei":"","apply_reader":"Test Reader 0","start_if_stopped":false}`)
	if st != http.StatusOK || out["applied"] != false {
		t.Fatalf("explicit apply_reader with start_if_stopped=false should not start stopped reader: status=%d out=%+v", st, out)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("start_if_stopped=false unexpectedly started stopped reader: %+v", states)
	}

	// 9. Round-2 Finding #2 & #3:
	// (a) Deterministic stop-before-admission waiting on actual worker exit (testAfterAutoStartAdmit);
	// (b) Stopping while SIM identity read is pending (empty CardID) MUST NOT be overridden when ICCID is learned;
	// (c) Same-slot SIM swap (SIM A -> SIM B while CardPresent stays true) invalidates SIM A cache & discards late SIM A read.
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoTrue)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	workerDone := make(chan struct{}, 1)
	core.mu.Lock()
	core.testBeforeAutoStartAdmit = func(string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
	}
	core.testAfterAutoStartAdmit = func(string) {
		select {
		case workerDone <- struct{}{}:
		default:
		}
	}
	core.mu.Unlock()

	core.MaybeAutoStartLocalReaders(true)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("queued auto-start did not reach admission hook")
	}
	if err := core.StopLocalVoWiFi("Test Reader 0"); err != nil {
		t.Fatalf("StopLocalVoWiFi while auto-start queued: %v", err)
	}
	close(release)
	select {
	case <-workerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("queued auto-start worker did not finish")
	}
	core.mu.Lock()
	core.testBeforeAutoStartAdmit = nil
	core.testAfterAutoStartAdmit = nil
	core.mu.Unlock()
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("queued auto-start overrode completed StopLocalVoWiFi: %+v", states)
	}

	// (9b) Stop while CardID is empty (identity read still pending), then ReadLocalSIMIdentity learns ICCID:
	ops.mu.Lock()
	ops.cardIDOnMode = ""
	ops.sessGen = "sess-pending"
	ops.simIdentity = agentsim.LocalSIMIdentity{
		ICCID:             testICCID,
		IMSI:              "234301234567890",
		SessionGeneration: "sess-pending",
	}
	idRelease := make(chan struct{})
	ops.readIDFn = func(localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		<-idRelease
		return agentsim.LocalSIMIdentity{
			ICCID:             testICCID,
			IMSI:              "234301234567890",
			SessionGeneration: "sess-pending",
		}, nil
	}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())
	if err := core.StopLocalVoWiFi("Test Reader 0"); err != nil {
		t.Fatalf("StopLocalVoWiFi while identity pending: %v", err)
	}
	ops.mu.Lock()
	ops.readIDFn = nil
	ops.mu.Unlock()
	close(idRelease)
	if _, err := core.ReadLocalSIMIdentity(context.Background(), "Test Reader 0"); err != nil {
		t.Fatalf("ReadLocalSIMIdentity after stop: %v", err)
	}
	time.Sleep(60 * time.Millisecond)
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("learning ICCID after StopLocalVoWiFi overrode manual stop: %+v", states)
	}

	// (9c) Round-3 Finding #3: Same-slot SIM swap while SIM A's runtime is STILL installed ("registered"):
	// BuildSnapshot must NOT project SIM A's registered state onto SIM B, late SIM A ReadLocalSIMIdentity
	// must be discarded, and RefreshLocalStatus must reconcile (stop SIM A under call-lease guard) and start SIM B.
	simACtx, simACancel := context.WithCancel(context.Background())
	simADone := make(chan struct{})
	go func() {
		<-simACtx.Done()
		close(simADone)
	}()
	simART := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		ctx:        simACtx,
		cancel:     simACancel,
		done:       simADone,
		state: localVoWiFiSessionState{
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			OwnershipGen:      3,
			SessionGeneration: "sess-pending",
			State:             "registered",
			Stage:             "ready",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = simART
	core.localVoWiFi.mu.Unlock()

	lateEntered := make(chan struct{}, 1)
	lateRelease := make(chan struct{})
	ops.mu.Lock()
	ops.readIDFn = func(localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		select {
		case lateEntered <- struct{}{}:
		default:
		}
		<-lateRelease
		return agentsim.LocalSIMIdentity{
			ICCID:             testICCID,
			SessionGeneration: "sess-pending",
		}, nil
	}
	ops.mu.Unlock()
	lateDone := make(chan struct{})
	go func() {
		defer close(lateDone)
		_, _ = core.ReadLocalSIMIdentity(context.Background(), "Test Reader 0")
	}()
	select {
	case <-lateEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("late ReadLocalSIMIdentity did not start")
	}
	ops.mu.Lock()
	ops.readIDFn = nil
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b"
	ops.simIdentity = agentsim.LocalSIMIdentity{
		ICCID:             otherICCID,
		IMSI:              "234309999999999",
		SessionGeneration: "sess-b",
	}
	ops.mu.Unlock()

	// Before RefreshLocalStatus reconciles, prove BuildSnapshot separates mismatched SIM A runtime from SIM B.
	core.mu.Lock()
	core.localStatus.Readers[0].CardID = otherICCID
	core.localStatus.Readers[0].SessionGeneration = "sess-b"
	core.mu.Unlock()
	mismatchSnap := core.BuildSnapshot()
	if mismatchSnap.LocalHardware.Readers[0].EffectiveCardID != otherICCID || mismatchSnap.LocalHardware.Readers[0].VoWiFiState == "registered" {
		t.Fatalf("BuildSnapshot projected SIM A registered state onto SIM B: %+v", mismatchSnap.LocalHardware.Readers[0])
	}
	for _, ln := range mismatchSnap.Lines {
		if ln.Source == "local" && ln.VoWiFiReady {
			t.Fatalf("mismatched SIM A local line should not report VoWiFiReady=true: %+v", ln)
		}
	}

	core.RefreshLocalStatus(context.Background())
	close(lateRelease)
	<-lateDone
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		stB := core.localVoWiFi.SnapshotStates()
		if len(stB) == 1 && stB[0].ICCID == otherICCID {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	statesB := core.localVoWiFi.SnapshotStates()
	if len(statesB) != 1 || statesB[0].ICCID != otherICCID {
		t.Fatalf("same-slot replacement SIM B failed to reconcile SIM A and auto-start: %+v", statesB)
	}

	// (9d) Round-3 Finding #2: Manual StartLocalVoWiFi fails closed on live verification failure
	// without tearing down an existing runtime.
	ops.mu.Lock()
	ops.localStatusErr = errors.New("status_pipe_timeout")
	ops.mu.Unlock()
	if err := core.StartLocalVoWiFi("Test Reader 0"); err == nil {
		t.Fatal("StartLocalVoWiFi should fail closed when live status check fails")
	}
	if statesAfterFail := core.localVoWiFi.SnapshotStates(); len(statesAfterFail) != 1 || statesAfterFail[0].ICCID != otherICCID {
		t.Fatalf("StartLocalVoWiFi tore down existing runtime after live check failure: %+v", statesAfterFail)
	}
	ops.mu.Lock()
	ops.localStatusErr = nil
	ops.mu.Unlock()

	// (9e) Round-3 Finding #4: Delayed out-of-order RefreshLocalStatus for older SIM A arriving AFTER
	// SIM B is refreshed and manually stopped MUST be discarded and MUST NOT erase SIM B's manual stop.
	staleEntered := make(chan struct{}, 1)
	staleRelease := make(chan struct{})
	ops.mu.Lock()
	ops.localStatusFn = func() (localStatusResponse, error) {
		select {
		case staleEntered <- struct{}{}:
		default:
		}
		<-staleRelease
		return localStatusResponse{
			Version:         1,
			AgentState:      "running",
			ConnectionState: "connected",
			Readers: []localReaderStatus{{
				ReaderName:          "Test Reader 0",
				ATRPresent:          true,
				CardPresent:         true,
				CardID:              testICCID,
				SharingMode:         "local",
				SharingState:        "local",
				OwnershipGeneration: 3,
				SessionGeneration:   "sess-old-a",
			}},
		}, nil
	}
	ops.mu.Unlock()
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		core.RefreshLocalStatus(context.Background())
	}()
	select {
	case <-staleEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("stale RefreshLocalStatus did not start")
	}
	ops.mu.Lock()
	ops.localStatusFn = nil
	ops.mu.Unlock()
	// Newer refresh for SIM B + manual stop of SIM B while older SIM A refresh is still in flight:
	core.RefreshLocalStatus(context.Background())
	if err := core.StopLocalVoWiFi("Test Reader 0"); err != nil {
		t.Fatalf("StopLocalVoWiFi SIM B: %v", err)
	}
	// Release older SIM A response now: must be discarded and must not erase SIM B's stop intent.
	close(staleRelease)
	<-staleDone
	core.MaybeAutoStartLocalReaders(false)
	time.Sleep(50 * time.Millisecond)
	if statesAfterStale := core.localVoWiFi.SnapshotStates(); len(statesAfterStale) != 0 {
		t.Fatalf("out-of-order status response erased SIM B manual stop: %+v", statesAfterStale)
	}
	if gotCard := core.BuildSnapshot().LocalHardware.Readers[0].EffectiveCardID; gotCard != otherICCID {
		t.Fatalf("out-of-order status response overwrote SIM B snapshot with %q", gotCard)
	}

	// Restore SIM A for remaining tests.
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-7"
	ops.simIdentity = agentsim.LocalSIMIdentity{
		ICCID:             testICCID,
		IMSI:              "234301234567890",
		MSISDN:            "+447700900123",
		SessionGeneration: "sess-7",
	}
	ops.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	core.RefreshLocalStatus(context.Background())

	// 10. Round-2/3 Finding #5 & #7 + Round-4 Finding #5: Transient call-lease check error triggers
	// bounded per-reader retry without manual refresh, AND with two readers, Reader 0's shorter timer
	// does NOT retry Reader 1 early (verified against Reader 1's actual scheduled retry deadline).
	const reader1ICCID = "8944300777777777777"
	var leaseCallsR0, leaseCallsR1 atomic.Int32
	var r1TimesMu sync.Mutex
	var r1AttemptTimes []time.Time
	ops.mu.Lock()
	ops.extraReaders = []localReaderStatus{{
		ReaderName:          "Test Reader 1",
		ATRPresent:          true,
		CardPresent:         true,
		CardID:              reader1ICCID,
		SharingMode:         "local",
		SharingState:        "local",
		OwnershipGeneration: 3,
		SessionGeneration:   "sess-r1",
	}}
	ops.readIDFn = func(req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		if req.ReaderName == "Test Reader 1" {
			return agentsim.LocalSIMIdentity{ICCID: reader1ICCID, IMSI: "234307777777777", SessionGeneration: "sess-r1"}, nil
		}
		return agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-7"}, nil
	}
	ops.callLeaseFn = func(req localCallLeaseRequest) (localCallLease, bool, error) {
		if req.ReaderName == "Test Reader 1" {
			r1TimesMu.Lock()
			r1AttemptTimes = append(r1AttemptTimes, time.Now())
			r1TimesMu.Unlock()
			n := leaseCallsR1.Add(1)
			if n <= 2 {
				return localCallLease{}, false, errors.New("r1_transient_lease_timeout")
			}
			return localCallLease{}, false, nil
		}
		n := leaseCallsR0.Add(1)
		if n == 1 {
			return localCallLease{}, false, errors.New("r0_transient_lease_timeout")
		}
		return localCallLease{}, false, nil
	}
	ops.mu.Unlock()
	core.mu.Lock()
	core.autoStartRetryDelay = 120 * time.Millisecond
	core.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoTrue)
	core.RefreshLocalStatus(context.Background())

	// Wait for Reader 0's single retry (120ms) to succeed AND Reader 1's 2nd backoff deadline to be scheduled.
	deadline = time.Now().Add(3 * time.Second)
	var deadlineR1 time.Time
	for time.Now().Before(deadline) {
		st0, ok0 := core.localVoWiFi.SessionStateForReader("Test Reader 0")
		core.mu.Lock()
		r1RetryCount := core.autoStartRetries["Test Reader 1"]
		r1Until := core.autoStartRetryUntil["Test Reader 1"]
		core.mu.Unlock()
		if ok0 && st0.ICCID == testICCID && st0.State != "" && r1RetryCount >= 2 && !r1Until.IsZero() {
			deadlineR1 = r1Until
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st0, ok0 := core.localVoWiFi.SessionStateForReader("Test Reader 0")
	if !ok0 || st0.ICCID != testICCID || st0.State == "" {
		t.Fatalf("expected Reader 0 bounded retry recovery with explicit state, got ok=%v state=%+v", ok0, st0)
	}
	// If we are still well before Reader 1's 2nd backoff deadline, trigger an ordinary RefreshLocalStatus
	// and verify it does NOT wake Reader 1 before deadlineR1.
	if !deadlineR1.IsZero() && time.Now().Before(deadlineR1.Add(-25*time.Millisecond)) {
		core.RefreshLocalStatus(context.Background())
		if time.Now().Before(deadlineR1.Add(-15*time.Millisecond)) && leaseCallsR1.Load() > 2 {
			t.Fatalf("Reader 1 was retried prematurely before its 2nd backoff deadline %v: calls=%d", deadlineR1, leaseCallsR1.Load())
		}
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st1, ok := core.localVoWiFi.SessionStateForReader("Test Reader 1"); ok && st1.ICCID == reader1ICCID && st1.State != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	st1, ok1 := core.localVoWiFi.SessionStateForReader("Test Reader 1")
	if !ok1 || st1.ICCID != reader1ICCID || st1.State == "" {
		t.Fatalf("expected Reader 1 bounded retry recovery, got ok=%v state=%+v", ok1, st1)
	}
	r1TimesMu.Lock()
	gotR1Times := append([]time.Time(nil), r1AttemptTimes...)
	r1TimesMu.Unlock()
	if leaseCallsR0.Load() != 2 || leaseCallsR1.Load() != 3 || len(gotR1Times) != 3 {
		t.Fatalf("unexpected per-reader lease retry counts: R0=%d (want 2) R1=%d times=%d (want 3)", leaseCallsR0.Load(), leaseCallsR1.Load(), len(gotR1Times))
	}
	if !deadlineR1.IsZero() && gotR1Times[2].Before(deadlineR1.Add(-15*time.Millisecond)) {
		t.Fatalf("Reader 1 3rd attempt (%v) fired before its scheduled 2nd backoff deadline (%v)", gotR1Times[2], deadlineR1)
	}
	if gotR1Times[2].Sub(gotR1Times[0]) < 260*time.Millisecond {
		t.Fatalf("Reader 1 total backoff elapsed too quickly: %v (expected >=260ms for 120ms+240ms)", gotR1Times[2].Sub(gotR1Times[0]))
	}
	_ = core.StopLocalVoWiFi("Test Reader 1")
	_ = core.StopLocalVoWiFi("Test Reader 0")
	ops.mu.Lock()
	ops.extraReaders = nil
	ops.readIDFn = nil
	ops.callLeaseFn = nil
	ops.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	core.RefreshLocalStatus(context.Background())

	// 11. Round-3 Finding #5 & #7: Seed a controlled running ("registered") runtime (so test does not
	// depend on mdd-local-vowifi-helper.exe beside go test), then verify global default override Patch
	// with apply_running=true restarts it AND preserves unexposed carrier settings (PCSCF/SIPNetwork/Codec).
	_ = core.vowifiOverrides.DeleteCardOverride(testICCID)
	if err := core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{
		PCSCF:      "10.0.0.5",
		SIPNetwork: "tcp",
		Codec:      "AMR-WB",
	}, &autoFalse); err != nil {
		t.Fatalf("seed default overrides: %v", err)
	}
	applyCtx, applyCancel := context.WithCancel(context.Background())
	applyDone := make(chan struct{})
	go func() {
		<-applyCtx.Done()
		close(applyDone)
	}()
	applyRT := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		ctx:        applyCtx,
		cancel:     applyCancel,
		done:       applyDone,
		state: localVoWiFiSessionState{
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			OwnershipGen:      3,
			SessionGeneration: "sess-7",
			State:             "registered",
			Stage:             "ready",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = applyRT
	core.localVoWiFi.mu.Unlock()

	st, out = postBridge("/readers/vowifi/overrides", `{"card_iccid":"","overrides":{"pdn_family":"v4"},"apply_running":true}`)
	if st != http.StatusOK || out["applied"] != true {
		t.Fatalf("default override apply_running=true failed to apply to running reader: status=%d out=%+v", st, out)
	}
	ovAfter := core.vowifiOverrides.Snapshot().DefaultOverrides
	if ovAfter.PDNFamily != "v4" || ovAfter.PCSCF != "10.0.0.5" || ovAfter.SIPNetwork != "tcp" || ovAfter.Codec != "AMR-WB" {
		t.Fatalf("Patch discarded unexposed carrier override fields: %+v", ovAfter)
	}

	// 11a. Round-3 Finding #6: Failed DPAPI commit during Patch MUST NOT mutate in-memory live policy,
	// trigger auto-start on refresh, or corrupt persisted store on reload.
	_ = core.StopLocalVoWiFi("Test Reader 0")
	failStorePath := filepath.Join(t.TempDir(), "fail-overrides.json")
	failProtect := false
	failStore := &dpapiVoWiFiOverridesStore{
		path: failStorePath,
		protect: func(b []byte) ([]byte, error) {
			if failProtect {
				return nil, errors.New("dpapi_protect_failed")
			}
			return append([]byte(nil), b...), nil
		},
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		loaded:    true,
		state:     localVoWiFiOverridesState{SchemaVersion: 1, AutoRegisterOnLocal: false, DefaultOverrides: localVoWiFiCarrierOverrides{PDNFamily: "v4"}, CardOverrides: map[string]localVoWiFiCarrierOverrides{}},
	}
	if err := failStore.Save("", localVoWiFiCarrierOverrides{PDNFamily: "v4"}, &autoFalse); err != nil {
		t.Fatalf("seed failStore: %v", err)
	}
	core.vowifiOverrides = failStore
	failProtect = true
	st, _ = postBridge("/readers/vowifi/overrides", `{"card_iccid":"","overrides":{"pdn_family":"v6"},"auto_register":true}`)
	if st == http.StatusOK {
		t.Fatal("expected failed DPAPI commit to return non-200 error")
	}
	snapFailOv := failStore.Snapshot()
	if snapFailOv.AutoRegisterOnLocal || snapFailOv.DefaultOverrides.PDNFamily != "v4" {
		t.Fatalf("failed Patch mutated live in-memory overrides state: %+v", snapFailOv)
	}
	core.RefreshLocalStatus(context.Background())
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("failed auto_register commit still triggered auto-start: %+v", states)
	}
	reloaded := &dpapiVoWiFiOverridesStore{
		path:      failStorePath,
		protect:   func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	}
	if rSnap := reloaded.Snapshot(); rSnap.AutoRegisterOnLocal || rSnap.DefaultOverrides.PDNFamily != "v4" {
		t.Fatalf("reloaded overrides store did not preserve committed state: %+v", rSnap)
	}
	failProtect = false

	// 11b. Round-2 Finding #4: SetReaderMode(shared) holds per-reader lock across stop, handoff, and publication.
	if _, err := core.SetReaderMode(context.Background(), "Test Reader 0", "shared"); err != nil {
		t.Fatalf("SetReaderMode(shared): %v", err)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("expected 0 VoWiFi runtimes after SetReaderMode(shared), got %+v", states)
	}
	ops.mu.Lock()
	ops.mode = "local"
	ops.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	core.RefreshLocalStatus(context.Background())

	// 12. Finding #6: Live tunnel_up -> ims_registering events and IMS 401 AKA challenge
	// appear in BuildSnapshot() and do NOT regress VoWiFiStage back to aka_auth.
	stageRT := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		ctx:            context.Background(),
		done:           make(chan struct{}),
		helper:         &helperProcess{instanceID: 42},
		helperInstance: 42,
		state: localVoWiFiSessionState{
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-7",
			OwnershipGen:      3,
			State:             "starting",
			Stage:             "epdg_connecting",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = stageRT
	core.localVoWiFi.mu.Unlock()

	core.localVoWiFi.handleHelperEvent(stageRT, 42, "sess-7", helperVoWiFiEvent{
		Kind:      "registration_state",
		State:     "registering",
		Code:      "tunnel_up",
		Detail:    "SWu 隧道已建立",
		LocalIP:   "2001:db8::9",
		PDNFamily: "v6",
	})
	snap = core.BuildSnapshot()
	if snap.LocalHardware.Readers[0].VoWiFiStage != "tunnel_up" || snap.LocalHardware.Readers[0].VoWiFiTunnelIP != "2001:db8::9" || snap.LocalHardware.Readers[0].VoWiFiPDNFamily != "v6" {
		t.Fatalf("expected tunnel_up stage & IP in snapshot, got %+v", snap.LocalHardware.Readers[0])
	}

	core.localVoWiFi.handleHelperEvent(stageRT, 42, "sess-7", helperVoWiFiEvent{
		Kind:      "registration_state",
		State:     "registering",
		Code:      "ims_registering",
		Detail:    "正在向运营商发起 IMS SIP REGISTER…",
		LocalIP:   "2001:db8::9",
		PDNFamily: "v6",
	})
	// Simulate an IMS 401 SIP AKA challenge while stage is already ims_registering: stage must stay ims_registering.
	stageRT.mu.Lock()
	stageRT.helper.ctrlQueue = make(chan []byte, 4)
	stageRT.mu.Unlock()
	core.localVoWiFi.handleHelperAKA(stageRT, 42, "sess-7", 3, testICCID, helperIPCEnvelope{
		Type:    "sim_aka_challenge",
		ID:      "aka-ims-1",
		App:     "ISIM",
		RandHex: strings.Repeat("00", 16),
		AutnHex: strings.Repeat("11", 16),
	})
	snap = core.BuildSnapshot()
	if snap.LocalHardware.Readers[0].VoWiFiStage != "ims_registering" {
		t.Fatalf("IMS 401 AKA challenge regressed stage from ims_registering to %q", snap.LocalHardware.Readers[0].VoWiFiStage)
	}
	core.localVoWiFi.mu.Lock()
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()

	// 13. Round-4 Finding #1: Delayed reconcileMismatchedRuntime queued when SIM B replaced SIM A
	// MUST NOT stop replacement SIM C's runtime after C replaces B and starts.
	const simCICCID = "8944300888888888888"
	rtADone := make(chan struct{})
	var rtAStopOnce sync.Once
	rtA := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		lineID:     localVoWiFiLineID("Test Reader 0"),
		cancel:     func() { rtAStopOnce.Do(func() { close(rtADone) }) },
		done:       rtADone,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-r4",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = rtA
	core.localVoWiFi.mu.Unlock()

	reconcilePaused := make(chan struct{}, 1)
	reconcileRelease := make(chan struct{})
	reconcileWorkerDone := make(chan struct{}, 1)
	core.mu.Lock()
	core.testBeforeReconcileRuntime = func(readerName string, target localVoWiFiSessionState) {
		if readerName == "Test Reader 0" && target.RuntimeID == rtA.state.RuntimeID {
			select {
			case reconcilePaused <- struct{}{}:
			default:
			}
			<-reconcileRelease
		}
	}
	core.testAfterReconcileRuntime = func(readerName string, target localVoWiFiSessionState) {
		if readerName == "Test Reader 0" && target.RuntimeID == rtA.state.RuntimeID {
			select {
			case reconcileWorkerDone <- struct{}{}:
			default:
			}
		}
	}
	core.mu.Unlock()

	waitSimReadIdle := func(readerName string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			core.mu.Lock()
			inFlight := core.simReadInFlight[readerName]
			core.mu.Unlock()
			if !inFlight {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for background ReadLocalSIMIdentity idle on %q", readerName)
	}

	// Refresh sees SIM B replacing SIM A -> queues reconcileMismatchedRuntime targeting rtA.
	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-r4"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-r4"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())
	select {
	case <-reconcilePaused:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed reconcileMismatchedRuntime did not pause as expected")
	}
	waitSimReadIdle("Test Reader 0")

	// Now SIM C replaces SIM B and starts a brand-new runtime rtC while B's cleanup of rtA is paused.
	rtCDone := make(chan struct{})
	var rtCStopOnce sync.Once
	rtC := &localVoWiFiRuntime{
		readerName: "Test Reader 0",
		lineID:     localVoWiFiLineID("Test Reader 0"),
		cancel:     func() { rtCStopOnce.Do(func() { close(rtCDone) }) },
		done:       rtCDone,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             simCICCID,
			SessionGeneration: "sess-c-r4",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	ops.mu.Lock()
	ops.cardIDOnMode = simCICCID
	ops.sessGen = "sess-c-r4"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: simCICCID, IMSI: "234308888888888", SessionGeneration: "sess-c-r4"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())
	waitSimReadIdle("Test Reader 0")
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = rtC
	core.localVoWiFi.mu.Unlock()

	// Release delayed B-cleanup targeting rtA and wait for ACTUAL worker completion: MUST leave rtC untouched!
	close(reconcileRelease)
	select {
	case <-reconcileWorkerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed reconcileMismatchedRuntime worker did not finish")
	}
	core.mu.Lock()
	core.testBeforeReconcileRuntime = nil
	core.testAfterReconcileRuntime = nil
	core.mu.Unlock()
	stC, okC := core.localVoWiFi.SessionStateForReader("Test Reader 0")
	if !okC || stC.RuntimeID != rtC.state.RuntimeID || stC.ICCID != simCICCID {
		t.Fatalf("delayed cleanup of rtA stopped replacement SIM C runtime: ok=%v state=%+v", okC, stC)
	}
	core.localVoWiFi.mu.Lock()
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()
	waitSimReadIdle("Test Reader 0")

	// 14. Round-4 Finding #2: Delayed verifyLiveLocalReader for SIM A finishing AFTER a newer
	// RefreshLocalStatus published SIM B MUST fail closed and MUST NOT overwrite SIM B.
	verifyEntered := make(chan struct{}, 1)
	verifyRelease := make(chan struct{})
	ops.mu.Lock()
	prevOwnGen := ops.ownGen
	ops.ownGen = 14
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-a-verify"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-verify"}
	ops.readIDFn = func(req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		if req.OwnershipGeneration != 14 {
			ops.mu.Lock()
			id := ops.simIdentity
			ops.mu.Unlock()
			return id, nil
		}
		select {
		case verifyEntered <- struct{}{}:
		default:
		}
		<-verifyRelease
		return agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-verify"}, nil
	}
	ops.mu.Unlock()

	verifyStartErrCh := make(chan error, 1)
	go func() {
		verifyStartErrCh <- core.StartLocalVoWiFi("Test Reader 0")
	}()
	select {
	case <-verifyEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("verifyLiveLocalReader did not enter ReadSIMIdentity")
	}

	// While SIM A's verifyLiveLocalReader is paused in ReadSIMIdentity, SIM B arrives and refreshes.
	ops.mu.Lock()
	ops.readIDFn = nil
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-verify"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-verify"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	// Release delayed SIM A verification: StartLocalVoWiFi MUST fail closed without overwriting SIM B!
	close(verifyRelease)
	if startErr := <-verifyStartErrCh; startErr == nil {
		t.Fatal("delayed verifyLiveLocalReader for SIM A unexpectedly succeeded after SIM B published")
	}
	ops.mu.Lock()
	ops.ownGen = prevOwnGen
	ops.mu.Unlock()
	waitSimReadIdle("Test Reader 0")
	if gotCard := core.BuildSnapshot().LocalHardware.Readers[0].EffectiveCardID; gotCard != otherICCID {
		t.Fatalf("delayed verifyLiveLocalReader overwrote SIM B with %q", gotCard)
	}
	if states := core.localVoWiFi.SnapshotStates(); len(states) != 0 {
		t.Fatalf("delayed verifyLiveLocalReader started obsolete SIM A runtime: %+v", states)
	}

	// 15. Round-4 Finding #3: Stale SIM A runtime kept alive while live reader now holds SIM B
	// MUST reject paid local SMS send BEFORE writing any DPAPI intent or sending helper RPC.
	staleHP := &helperProcess{
		instanceID: 88,
		ctrlQueue:  make(chan []byte, 4),
		pendingRPC: make(map[string]chan helperIPCEnvelope),
		done:       make(chan struct{}),
	}
	staleSMSRT := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helper:         staleHP,
		helperInstance: 88,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-stale",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = staleSMSRT
	core.localVoWiFi.mu.Unlock()

	// Live reader holds SIM B (otherICCID / sess-b-verify); attempt SMS send on stale SIM A runtime:
	if err := core.localVoWiFi.SendSMSWithConfirmedPrior(
		context.Background(),
		localVoWiFiLineID("Test Reader 0"),
		testICCID,
		"sess-a-stale",
		"+447700900888",
		"Must not reach carrier on stale SIM A",
		"compose-stale-sim-a",
		"",
	); err == nil {
		t.Fatal("SendSMSWithConfirmedPrior accepted paid SMS on stale SIM A while live reader held SIM B")
	}
	if len(staleHP.ctrlQueue) != 0 {
		t.Fatalf("stale SIM A SMS dispatched %d helper RPC frames, want 0", len(staleHP.ctrlQueue))
	}
	if intent, err := core.localJournals.FindSMSIntentByComposeID("compose-stale-sim-a"); err != nil || intent != nil {
		t.Fatalf("stale SIM A SMS persisted DPAPI intent before rejection: intent=%+v err=%v", intent, err)
	}
	core.localVoWiFi.mu.Lock()
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()

	// 16. Round-5 Finding #1 + Round-6 Finding #5: Delayed SMS verification for SIM A returning
	// consistent captured SIM A status + SIM A identity AFTER a concurrent RefreshLocalStatus
	// published SIM B MUST fail closed specifically via the publication sequence fence (zero intents, zero frames).
	smsIDEntered := make(chan struct{}, 1)
	smsIDRelease := make(chan struct{})
	var smsDelayOnce sync.Once
	delayedHP := &helperProcess{
		instanceID: 89,
		ctrlQueue:  make(chan []byte, 4),
		pendingRPC: make(map[string]chan helperIPCEnvelope),
		done:       make(chan struct{}),
	}
	delayedRT := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helper:         delayedHP,
		helperInstance: 89,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-delayed-sms",
			OwnershipGen:      3,
			State:             "registered",
			ActiveCall:        &activeCallSession{CallID: "call-protect-a", Phase: "active"},
		},
	}
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-a-delayed-sms"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-delayed-sms"}
	ops.readIDFn = func(req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		delayed := false
		smsDelayOnce.Do(func() { delayed = true })
		if delayed {
			// Capture consistent SIM A identity before pausing so the sequence fence (not a status/id mismatch) rejects it.
			capturedA := agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-delayed-sms"}
			smsIDEntered <- struct{}{}
			<-smsIDRelease
			return capturedA, nil
		}
		return agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-after-sms"}, nil
	}
	ops.mu.Unlock()
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = delayedRT
	core.localVoWiFi.mu.Unlock()

	delayedSMSErrCh := make(chan error, 1)
	go func() {
		delayedSMSErrCh <- core.localVoWiFi.SendSMSWithConfirmedPrior(
			context.Background(),
			localVoWiFiLineID("Test Reader 0"),
			testICCID,
			"sess-a-delayed-sms",
			"+447700900888",
			"Delayed SIM A SMS must not dispatch after SIM B published",
			"compose-delayed-sms-a",
			"",
		)
	}()
	select {
	case <-smsIDEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("delayed SMS admission did not enter ReadSIMIdentity")
	}

	// SIM B arrives and publishes while SIM A's captured identity reply is paused (ActiveCall keeps delayedRT alive):
	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-after-sms"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-after-sms"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	// Release SIM A's captured identity reply: MUST be rejected by the publication sequence fence!
	close(smsIDRelease)
	smsErr := <-delayedSMSErrCh
	if smsErr == nil || !strings.Contains(smsErr.Error(), "已过期") {
		t.Fatalf("expected sequence-fence stale error on delayed SIM A SMS, got %v", smsErr)
	}
	if len(delayedHP.ctrlQueue) != 0 {
		t.Fatalf("delayed stale SIM A SMS dispatched %d helper frames, want 0", len(delayedHP.ctrlQueue))
	}
	if intent, err := core.localJournals.FindSMSIntentByComposeID("compose-delayed-sms-a"); err != nil || intent != nil {
		t.Fatalf("delayed stale SIM A SMS persisted DPAPI intent: intent=%+v err=%v", intent, err)
	}
	ops.mu.Lock()
	ops.readIDFn = nil
	ops.mu.Unlock()
	core.localVoWiFi.mu.Lock()
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()

	// 17. Round-5 Finding #3: Per-reader publication sequences ensure verifying Reader 0 does NOT
	// discard an in-flight full RefreshLocalStatus that detected SIM B replacing SIM A on Reader 1.
	const r1OldICCID = "8944300777777777777"
	const r1NewICCID = "8944300666666666666"
	r1Done := make(chan struct{})
	var r1StopOnce sync.Once
	rtR1Old := &localVoWiFiRuntime{
		readerName: "Test Reader 1",
		lineID:     localVoWiFiLineID("Test Reader 1"),
		cancel:     func() { r1StopOnce.Do(func() { close(r1Done) }) },
		done:       r1Done,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 1"),
			ReaderName:        "Test Reader 1",
			ICCID:             r1OldICCID,
			SessionGeneration: "sess-r1-old",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-r0-stable"
	ops.extraReaders = []localReaderStatus{{
		ReaderName:          "Test Reader 1",
		ATRPresent:          true,
		CardPresent:         true,
		CardID:              r1OldICCID,
		SharingMode:         "local",
		SharingState:        "local",
		OwnershipGeneration: 3,
		SessionGeneration:   "sess-r1-old",
	}}
	ops.readIDFn = func(req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		if req.ReaderName == "Test Reader 1" {
			return agentsim.LocalSIMIdentity{ICCID: r1NewICCID, IMSI: "234306666666666", SessionGeneration: "sess-r1-new"}, nil
		}
		return agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-r0-stable"}, nil
	}
	ops.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	core.RefreshLocalStatus(context.Background())
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 1"] = rtR1Old
	core.localVoWiFi.mu.Unlock()

	fullEntered := make(chan struct{}, 1)
	fullRelease := make(chan struct{})
	var fullDelayOnce sync.Once
	ops.mu.Lock()
	ops.localStatusFn = func() (localStatusResponse, error) {
		isFull := false
		fullDelayOnce.Do(func() { isFull = true })
		if isFull {
			fullEntered <- struct{}{}
			<-fullRelease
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
					CardID:              testICCID,
					SharingMode:         "local",
					SharingState:        "local",
					OwnershipGeneration: 3,
					SessionGeneration:   "sess-r0-stable",
				},
				{
					ReaderName:          "Test Reader 1",
					ATRPresent:          true,
					CardPresent:         true,
					CardID:              r1NewICCID,
					SharingMode:         "local",
					SharingState:        "local",
					OwnershipGeneration: 3,
					SessionGeneration:   "sess-r1-new",
				},
			},
		}, nil
	}
	ops.mu.Unlock()

	fullRefreshDone := make(chan struct{})
	go func() {
		defer close(fullRefreshDone)
		core.RefreshLocalStatus(context.Background())
	}()
	select {
	case <-fullEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("two-reader full RefreshLocalStatus did not start")
	}

	// While full refresh (having sampled Reader 1's swap) is paused, complete a newer live verification on Reader 0:
	if err := core.StartLocalVoWiFi("Test Reader 0"); err != nil {
		t.Fatalf("StartLocalVoWiFi(Test Reader 0) during paused full refresh: %v", err)
	}
	// Release full refresh: Reader 1 MUST update to r1NewICCID and retire stale rtR1Old!
	close(fullRelease)
	<-fullRefreshDone
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, exists := core.localVoWiFi.SessionStateForReader("Test Reader 1"); !exists {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, exists := core.localVoWiFi.SessionStateForReader("Test Reader 1"); exists {
		t.Fatal("Reader 0 live verification discarded full refresh and left Reader 1 stale SIM A runtime running")
	}
	var gotR1Card string
	for _, r := range core.BuildSnapshot().LocalHardware.Readers {
		if r.ReaderName == "Test Reader 1" {
			gotR1Card = r.EffectiveCardID
		}
	}
	if gotR1Card != r1NewICCID {
		t.Fatalf("Reader 1 snapshot was not updated to %q after Reader 0 verification: got %q", r1NewICCID, gotR1Card)
	}
	_ = core.StopLocalVoWiFi("Test Reader 0")
	ops.mu.Lock()
	ops.localStatusFn = nil
	ops.extraReaders = nil
	ops.readIDFn = nil
	ops.mu.Unlock()

	// 18. Round-5 Finding #4: Clearing a protected call lease via confirmCallLeaseEnded MUST
	// automatically resume retained blocked stale-runtime cleanup and start the replacement SIM.
	leaseBlockDone := make(chan struct{})
	var leaseBlockStopOnce sync.Once
	rtBlockedA := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helperInstance: 99,
		cancel:         func() { leaseBlockStopOnce.Do(func() { close(leaseBlockDone) }) },
		done:           leaseBlockDone,
		state: localVoWiFiSessionState{
			RuntimeID:                 localVoWiFiRuntimeSeq.Add(1),
			LineID:                    localVoWiFiLineID("Test Reader 0"),
			ReaderName:                "Test Reader 0",
			ICCID:                     testICCID,
			SessionGeneration:         "sess-a-lease",
			OwnershipGen:              3,
			State:                     "registered",
			EndingUnknown:             true,
			UncertainCallID:           "call-lease-block-1",
			PendingLeaseConfirmInstID: 99,
			PendingLeaseConfirmCallID: "call-lease-block-1",
		},
	}
	rtBlockedA.markCallTerminatedLocked(99, "call-lease-block-1")
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = rtBlockedA
	core.localVoWiFi.mu.Unlock()

	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-after-lease"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-after-lease"}
	ops.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoTrue)

	// Refresh triggers reconcileMismatchedRuntime(rtBlockedA), which is refused by PendingLeaseConfirmCallID and retained.
	core.RefreshLocalStatus(context.Background())
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		core.mu.Lock()
		_, retained := core.pendingReconcileByReader["Test Reader 0"]
		core.mu.Unlock()
		if retained {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	core.mu.Lock()
	_, retained := core.pendingReconcileByReader["Test Reader 0"]
	// Simulate replacement SIM B's retries having already expired while blocked.
	core.autoStartRetries["Test Reader 0"] = maxAutoStartTransientRetries
	core.autoStartRetryKey["Test Reader 0"] = "3:sess-b-after-lease"
	core.mu.Unlock()
	if !retained {
		t.Fatal("expected blocked stale-runtime cleanup to be retained in pendingReconcileByReader")
	}

	// Confirm the call lease ended -> MUST resume retained cleanup and auto-start replacement SIM B without a new refresh!
	if err := core.localVoWiFi.RetryConfirmCallLease(context.Background(), "Test Reader 0", 99, "call-lease-block-1"); err != nil {
		t.Fatalf("RetryConfirmCallLease: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stB, ok := core.localVoWiFi.SessionStateForReader("Test Reader 0"); ok && stB.ICCID == otherICCID {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stAfterLease, okAfterLease := core.localVoWiFi.SessionStateForReader("Test Reader 0")
	if !okAfterLease || stAfterLease.ICCID != otherICCID {
		t.Fatalf("clearing call lease did not resume blocked cleanup and start replacement SIM B: ok=%v state=%+v", okAfterLease, stAfterLease)
	}
	_ = core.StopLocalVoWiFi("Test Reader 0")

	// 19. Round-6 Finding #2 + Round-7 Finding #2 & #4: SIM swap published AFTER live SMS verification
	// during DPAPI journaling MUST block final helper enqueue (0 helper frames, bounded send context)
	// and atomically persist "failed" on disk (verified after reopening the journal), AND propagate
	// commit failures if DPAPI protection fails on the rejection update.
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-a-journal"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-journal"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	origJournals := core.localJournals
	journalTestPath := filepath.Join(t.TempDir(), "local-journal-r7.dpapi")
	var failJournalProtect atomic.Bool
	testJournalStore := newDPAPILocalJournalsStore(
		journalTestPath,
		func(b []byte) ([]byte, error) {
			if failJournalProtect.Load() {
				return nil, errors.New("injected_dpapi_reject_commit_error")
			}
			return append([]byte(nil), b...), nil
		},
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	)
	core.localJournals = testJournalStore

	journalHP := &helperProcess{
		instanceID: 91,
		ctrlQueue:  make(chan []byte, 4),
		pendingRPC: make(map[string]chan helperIPCEnvelope),
		done:       make(chan struct{}),
	}
	journalRT := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helper:         journalHP,
		helperInstance: 91,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-journal",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = journalRT
	journalPaused := make(chan struct{}, 1)
	journalRelease := make(chan struct{})
	core.localVoWiFi.testAfterSMSJournalWrite = func(readerName, _ string) {
		if readerName == "Test Reader 0" {
			select {
			case journalPaused <- struct{}{}:
			default:
			}
			<-journalRelease
		}
	}
	core.localVoWiFi.mu.Unlock()

	journalSendCtx, journalSendCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer journalSendCancel()
	journalSMSErrCh := make(chan error, 1)
	go func() {
		journalSMSErrCh <- core.localVoWiFi.SendSMSWithConfirmedPrior(
			journalSendCtx,
			localVoWiFiLineID("Test Reader 0"),
			testICCID,
			"sess-a-journal",
			"+447700900888",
			"Swap during journaling must reject pre-dispatch",
			"compose-swap-during-journal",
			"",
		)
	}()
	select {
	case <-journalPaused:
	case <-time.After(2 * time.Second):
		t.Fatal("SendSMSWithConfirmedPrior did not reach testAfterSMSJournalWrite")
	}

	// SIM B arrives and refreshes while SIM A's SMS is paused after journaling (reservation keeps journalRT alive):
	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-journal"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-journal"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	close(journalRelease)
	select {
	case jErr := <-journalSMSErrCh:
		if jErr == nil {
			t.Fatal("SendSMSWithConfirmedPrior enqueued paid SMS after SIM swap during journaling")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SendSMSWithConfirmedPrior hung (unexpectedly enqueued into fake helper)")
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.testAfterSMSJournalWrite = nil
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()
	if len(journalHP.ctrlQueue) != 0 {
		t.Fatalf("post-journal SIM swap dispatched %d helper frames, want 0", len(journalHP.ctrlQueue))
	}
	// Reopen the journal cleanly from disk and assert no unresolved intent remains and persisted state is "failed".
	reloadedJournal := newDPAPILocalJournalsStore(
		journalTestPath,
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	)
	if activeIntent, err := reloadedJournal.FindSMSIntentByComposeID("compose-swap-during-journal"); err != nil || activeIntent != nil {
		t.Fatalf("reloaded journal still has unresolved/submitted intent after pre-dispatch rejection: intent=%+v err=%v", activeIntent, err)
	}
	reloadedMsgs, _, reloadErr := reloadedJournal.Snapshot()
	if reloadErr != nil || len(reloadedMsgs) != 1 || reloadedMsgs[0].State != "failed" {
		t.Fatalf("reloaded journal expected 1 failed pre-dispatch message, got msgs=%+v err=%v", reloadedMsgs, reloadErr)
	}
	reloadedJournal.mu.Lock()
	foundFailedIntent := false
	for _, it := range reloadedJournal.state.SMSIntents {
		if it.ComposeOpID == "compose-swap-during-journal" && it.State == "failed" {
			foundFailedIntent = true
		}
	}
	reloadedJournal.mu.Unlock()
	if !foundFailedIntent {
		t.Fatalf("reloaded journal missing persisted failed intent: %+v", reloadedJournal.state.SMSIntents)
	}

	// 19b. Round-7 Finding #1 & #2: Saturate helper ctrlQueue (cap 1), publish SIM B while gated
	// enqueue is waiting for space, AND inject DPAPI commit failure on the rejection save to prove:
	// (a) atomic publication+enqueue dispatches 0 SMS frames when a slot opens after SIM B arrives,
	// (b) pre-dispatch rejection commit failure is propagated to the caller (never silently discarded).
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-a-fullq"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-fullq"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	fullHP := &helperProcess{
		instanceID: 92,
		ctrlQueue:  make(chan []byte, 1),
		pendingRPC: make(map[string]chan helperIPCEnvelope),
		done:       make(chan struct{}),
	}
	fullHP.ctrlQueue <- []byte(`{"type":"dummy_filler"}`)
	fullRT := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helper:         fullHP,
		helperInstance: 92,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-fullq",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	queueFullSeen := make(chan struct{}, 1)
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = fullRT
	core.localVoWiFi.testOnSMSQueueFull = func(readerName string) {
		if readerName == "Test Reader 0" {
			select {
			case queueFullSeen <- struct{}{}:
			default:
			}
		}
	}
	core.localVoWiFi.mu.Unlock()

	fullCtx, fullCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer fullCancel()
	fullSMSErrCh := make(chan error, 1)
	go func() {
		fullSMSErrCh <- core.localVoWiFi.SendSMSWithConfirmedPrior(
			fullCtx,
			localVoWiFiLineID("Test Reader 0"),
			testICCID,
			"sess-a-fullq",
			"+447700900888",
			"Full queue swap must dispatch 0 frames",
			"compose-full-queue-swap",
			"",
		)
	}()
	select {
	case <-queueFullSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("SendSMSWithConfirmedPrior did not hit full ctrlQueue gate")
	}

	// Publish SIM B while enqueue is waiting for ctrlQueue space, fail DPAPI protect on rejection commit,
	// then free the dummy filler slot: next atomic gate attempt MUST reject without enqueuing!
	failJournalProtect.Store(true)
	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-fullq"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-fullq"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())
	<-fullHP.ctrlQueue // drain dummy filler after SIM B published

	select {
	case fqErr := <-fullSMSErrCh:
		if fqErr == nil ||
			!strings.Contains(fqErr.Error(), "injected_dpapi_reject_commit_error") ||
			(!strings.Contains(fqErr.Error(), "已变更") && !strings.Contains(fqErr.Error(), "已拦截")) {
			t.Fatalf("expected full-queue reader-change rejection with propagated commit error, got %v", fqErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("full-queue SendSMSWithConfirmedPrior did not return promptly")
	}
	failJournalProtect.Store(false)
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.testOnSMSQueueFull = nil
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()
	if len(fullHP.ctrlQueue) != 0 {
		t.Fatalf("full-queue SIM swap enqueued %d SMS frames, want 0", len(fullHP.ctrlQueue))
	}

	// 19c. Round-8 Finding #1 + Round-9 Finding #2: Context canceled AFTER passing the enqueue
	// loop-entry check (paused inside testBeforeSMSTryEnqueue right before withPublishedReaderGate)
	// MUST abort at the inner gated ctx.Err() check before hp.trySendControlRaw (0 frames, persisted failed).
	ops.mu.Lock()
	ops.cardIDOnMode = testICCID
	ops.sessGen = "sess-a-cancel"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: testICCID, IMSI: "234301234567890", SessionGeneration: "sess-a-cancel"}
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	cancelHP := &helperProcess{
		instanceID: 93,
		ctrlQueue:  make(chan []byte, 4),
		pendingRPC: make(map[string]chan helperIPCEnvelope),
		done:       make(chan struct{}),
	}
	cancelRT := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helper:         cancelHP,
		helperInstance: 93,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-cancel",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	cancelPaused := make(chan struct{}, 1)
	cancelRelease := make(chan struct{})
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = cancelRT
	core.localVoWiFi.testBeforeSMSTryEnqueue = func(readerName string) {
		if readerName == "Test Reader 0" {
			select {
			case cancelPaused <- struct{}{}:
			default:
			}
			<-cancelRelease
		}
	}
	core.localVoWiFi.mu.Unlock()

	cancelCtx, cancelFn := context.WithCancel(context.Background())
	cancelSMSErrCh := make(chan error, 1)
	go func() {
		cancelSMSErrCh <- core.localVoWiFi.SendSMSWithConfirmedPrior(
			cancelCtx,
			localVoWiFiLineID("Test Reader 0"),
			testICCID,
			"sess-a-cancel",
			"+447700900888",
			"Canceled send must never enter free helper queue",
			"compose-canceled-pre-enqueue",
			"",
		)
	}()
	select {
	case <-cancelPaused:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled SMS test did not reach testBeforeSMSTryEnqueue after loop-entry check")
	}
	// Cancel context AFTER loop-entry guard has passed, with the SAME SIM and a free queue slot:
	cancelFn()
	close(cancelRelease)
	select {
	case cErr := <-cancelSMSErrCh:
		if !errors.Is(cErr, context.Canceled) {
			t.Fatalf("expected context.Canceled from inner gated check, got %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled SendSMSWithConfirmedPrior did not return promptly")
	}
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.testBeforeSMSTryEnqueue = nil
	delete(core.localVoWiFi.sessions, "Test Reader 0")
	core.localVoWiFi.mu.Unlock()
	if len(cancelHP.ctrlQueue) != 0 {
		t.Fatalf("canceled SMS enqueued %d helper frames on free queue, want 0", len(cancelHP.ctrlQueue))
	}
	reloadedCancelJournal := newDPAPILocalJournalsStore(
		journalTestPath,
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	)
	if activeIntent, err := reloadedCancelJournal.FindSMSIntentByComposeID("compose-canceled-pre-enqueue"); err != nil || activeIntent != nil {
		t.Fatalf("reloaded journal retained unresolved intent for canceled pre-enqueue SMS: intent=%+v err=%v", activeIntent, err)
	}
	reloadedCancelJournal.mu.Lock()
	foundCanceledFailed := false
	for _, it := range reloadedCancelJournal.state.SMSIntents {
		if it.ComposeOpID == "compose-canceled-pre-enqueue" && it.State == "failed" {
			foundCanceledFailed = true
		}
	}
	reloadedCancelJournal.mu.Unlock()
	if !foundCanceledFailed {
		t.Fatalf("reloaded journal missing persisted failed intent for canceled SMS: %+v", reloadedCancelJournal.state.SMSIntents)
	}
	core.localJournals = origJournals

	// 20a. Round-6 Finding #3: Clearing the call lease in the window right after stopReaderLocked
	// refuses teardown MUST NOT be missed; reconcileMismatchedRuntime retries and starts replacement SIM B.
	winDone := make(chan struct{})
	var winStopOnce sync.Once
	rtWinA := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helperInstance: 101,
		cancel:         func() { winStopOnce.Do(func() { close(winDone) }) },
		done:           winDone,
		state: localVoWiFiSessionState{
			RuntimeID:                 localVoWiFiRuntimeSeq.Add(1),
			LineID:                    localVoWiFiLineID("Test Reader 0"),
			ReaderName:                "Test Reader 0",
			ICCID:                     testICCID,
			SessionGeneration:         "sess-a-win",
			OwnershipGen:              3,
			State:                     "registered",
			EndingUnknown:             true,
			UncertainCallID:           "call-win-1",
			PendingLeaseConfirmInstID: 101,
			PendingLeaseConfirmCallID: "call-win-1",
		},
	}
	rtWinA.markCallTerminatedLocked(101, "call-win-1")
	core.localVoWiFi.mu.Lock()
	core.localVoWiFi.sessions["Test Reader 0"] = rtWinA
	core.localVoWiFi.mu.Unlock()

	var clearInWindowOnce sync.Once
	core.mu.Lock()
	core.testAfterReconcileStopErr = func(readerName string, _ error) {
		if readerName == "Test Reader 0" {
			clearInWindowOnce.Do(func() {
				_ = core.localVoWiFi.RetryConfirmCallLease(context.Background(), "Test Reader 0", 101, "call-win-1")
			})
		}
	}
	core.mu.Unlock()

	ops.mu.Lock()
	ops.cardIDOnMode = otherICCID
	ops.sessGen = "sess-b-win"
	ops.simIdentity = agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-win"}
	ops.mu.Unlock()
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoTrue)
	core.RefreshLocalStatus(context.Background())

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stB, ok := core.localVoWiFi.SessionStateForReader("Test Reader 0"); ok && stB.ICCID == otherICCID {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	core.mu.Lock()
	core.testAfterReconcileStopErr = nil
	core.mu.Unlock()
	stWin, okWin := core.localVoWiFi.SessionStateForReader("Test Reader 0")
	if !okWin || stWin.ICCID != otherICCID {
		t.Fatalf("lease clearance in post-stopReaderLocked refusal window missed pending cleanup: ok=%v state=%+v", okWin, stWin)
	}
	_ = core.StopLocalVoWiFi("Test Reader 0")

	// 20b. Round-7 Finding #3 + Round-8 Finding #2 + Round-9 Finding #1:
	// Isolate in a fresh desktopAppCore with NO RefreshLocalStatus auto-start or retry workers!
	// Drive a REAL Answer() admission blocked inside UpdateCallLease("acquire") (inFlightCallAdmissions==1),
	// populate SIM B directly into core20b.localStatus, run reconcileMismatchedRuntime synchronously so it
	// refuses teardown and retains pendingReconcileByReader, then release Answer() so ONLY Answer()'s own
	// deferred admission-exit notification can tear down SIM A and start replacement SIM B!
	answerEnteredAcquire := make(chan struct{}, 1)
	answerReleaseAcquire := make(chan struct{})
	ops20b := &stubBridgeLocalOps{
		mode:         "local",
		ownGen:       3,
		sessGen:      "sess-b-admit",
		cardIDOnMode: otherICCID,
		simIdentity:  agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-admit"},
		callLeaseFn: func(req localCallLeaseRequest) (localCallLease, bool, error) {
			if req.Action == "acquire" {
				select {
				case answerEnteredAcquire <- struct{}{}:
				default:
				}
				<-answerReleaseAcquire
				return localCallLease{}, false, errors.New("injected_answer_acquire_abort")
			}
			return localCallLease{}, false, nil
		},
	}
	core20b := newTestDesktopCore(t, ops20b)
	core20b.vowifiOverrides = &dpapiVoWiFiOverridesStore{
		path:      filepath.Join(t.TempDir(), "ov-20b.dpapi"),
		protect:   func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	}
	_ = core20b.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoTrue)

	admitDone := make(chan struct{})
	var admitStopOnce sync.Once
	admitHP := &helperProcess{
		instanceID: 102,
		ctrlQueue:  make(chan []byte, 4),
		pendingRPC: make(map[string]chan helperIPCEnvelope),
		done:       make(chan struct{}),
	}
	rtAdmitA := &localVoWiFiRuntime{
		readerName:     "Test Reader 0",
		lineID:         localVoWiFiLineID("Test Reader 0"),
		helper:         admitHP,
		helperInstance: 102,
		cancel:         func() { admitStopOnce.Do(func() { close(admitDone) }) },
		done:           admitDone,
		state: localVoWiFiSessionState{
			RuntimeID:         localVoWiFiRuntimeSeq.Add(1),
			LineID:            localVoWiFiLineID("Test Reader 0"),
			ReaderName:        "Test Reader 0",
			ICCID:             testICCID,
			SessionGeneration: "sess-a-admit",
			OwnershipGen:      3,
			State:             "registered",
		},
	}
	core20b.localVoWiFi.mu.Lock()
	core20b.localVoWiFi.sessions["Test Reader 0"] = rtAdmitA
	core20b.localVoWiFi.mu.Unlock()

	answerErrCh := make(chan error, 1)
	go func() {
		answerErrCh <- core20b.localVoWiFi.Answer(context.Background(), incomingCallItem{
			Source: "local",
			LineID: localVoWiFiLineID("Test Reader 0"),
			CallID: "call-admit-exit-1",
			Caller: "+447700900555",
		})
	}()
	select {
	case <-answerEnteredAcquire:
	case <-time.After(2 * time.Second):
		t.Fatal("real Answer() admission did not reach UpdateCallLease(acquire)")
	}

	// Publish SIM B directly into core20b without calling RefreshLocalStatus (zero refresh/auto-start workers):
	core20b.mu.Lock()
	core20b.localStatus = &localStatusResponse{
		Version:         1,
		AgentState:      "running",
		ConnectionState: "connected",
		Readers: []localReaderStatus{{
			ReaderName:          "Test Reader 0",
			ATRPresent:          true,
			CardPresent:         true,
			CardID:              otherICCID,
			SharingMode:         "local",
			SharingState:        "local",
			OwnershipGeneration: 3,
			SessionGeneration:   "sess-b-admit",
		}},
	}
	core20b.observedSIMByReader["Test Reader 0"] = observedLocalSIM{
		Identity:            agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-admit"},
		OwnershipGeneration: 3,
		SessionGeneration:   "sess-b-admit",
	}
	core20b.mu.Unlock()

	// Run one reconciliation synchronously while Answer() holds inFlightCallAdmissions==1:
	core20b.reconcileMismatchedRuntime(rtAdmitA.state)
	core20b.mu.Lock()
	_, retained20b := core20b.pendingReconcileByReader["Test Reader 0"]
	core20b.mu.Unlock()
	if !retained20b {
		t.Fatal("synchronous reconcileMismatchedRuntime did not retain pending cleanup during Answer() admission")
	}
	if stStillA, okStillA := core20b.localVoWiFi.SessionStateForReader("Test Reader 0"); !okStillA || stStillA.ICCID != testICCID {
		t.Fatalf("reconcileMismatchedRuntime unexpectedly tore down rtAdmitA during Answer(): ok=%v state=%+v", okStillA, stStillA)
	}

	// Release Answer(): ONLY its own deferred admission exit notification can resume cleanup and start SIM B!
	close(answerReleaseAcquire)
	if ansErr := <-answerErrCh; ansErr == nil {
		t.Fatal("expected injected Answer() acquire abort error")
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if stB, ok := core20b.localVoWiFi.SessionStateForReader("Test Reader 0"); ok && stB.ICCID == otherICCID {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stAdmitB, okAdmitB := core20b.localVoWiFi.SessionStateForReader("Test Reader 0")
	if !okAdmitB || stAdmitB.ICCID != otherICCID {
		t.Fatalf("real Answer() deferred admission exit did not resume retained cleanup and start SIM B: ok=%v state=%+v", okAdmitB, stAdmitB)
	}
	_ = core20b.StopLocalVoWiFi("Test Reader 0")

	// 21. Round-6 Finding #4: Attach-and-remove regression — delayed verification for a newly attached
	// reader omitted by a newer full scan MUST fail closed and MUST NOT append the unplugged reader.
	const transientReader = "Transient Reader X"
	const transientICCID = "8944300555555555555"
	_ = core.vowifiOverrides.Save("", localVoWiFiCarrierOverrides{}, &autoFalse)
	ops.mu.Lock()
	ops.extraReaders = nil
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background()) // Baseline full scan WITHOUT Transient Reader X

	txEntered := make(chan struct{}, 1)
	txRelease := make(chan struct{})
	ops.mu.Lock()
	ops.extraReaders = []localReaderStatus{{
		ReaderName:          transientReader,
		ATRPresent:          true,
		CardPresent:         true,
		CardID:              transientICCID,
		SharingMode:         "local",
		SharingState:        "local",
		OwnershipGeneration: 1,
		SessionGeneration:   "sess-tx-1",
	}}
	ops.readIDFn = func(req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
		if req.ReaderName == transientReader {
			select {
			case txEntered <- struct{}{}:
			default:
			}
			<-txRelease
			return agentsim.LocalSIMIdentity{ICCID: transientICCID, IMSI: "234305555555555", SessionGeneration: "sess-tx-1"}, nil
		}
		return agentsim.LocalSIMIdentity{ICCID: otherICCID, IMSI: "234309999999999", SessionGeneration: "sess-b-win"}, nil
	}
	ops.mu.Unlock()

	txStartErrCh := make(chan error, 1)
	go func() {
		txStartErrCh <- core.StartLocalVoWiFi(transientReader)
	}()
	select {
	case <-txEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("StartLocalVoWiFi(Transient Reader X) did not enter ReadSIMIdentity")
	}

	// Unplug Transient Reader X and publish a newer full scan omitting it:
	ops.mu.Lock()
	ops.extraReaders = nil
	ops.mu.Unlock()
	core.RefreshLocalStatus(context.Background())

	// Release delayed verification: MUST fail closed and MUST NOT append unplugged reader!
	close(txRelease)
	if txErr := <-txStartErrCh; txErr == nil {
		t.Fatal("delayed verification for unplugged newly attached reader unexpectedly succeeded")
	}
	ops.mu.Lock()
	ops.readIDFn = nil
	ops.mu.Unlock()
	for _, r := range core.BuildSnapshot().LocalHardware.Readers {
		if r.ReaderName == transientReader {
			t.Fatalf("delayed verification republished unplugged reader %q: %+v", transientReader, r)
		}
	}
	if _, exists := core.localVoWiFi.SessionStateForReader(transientReader); exists {
		t.Fatalf("delayed verification started VoWiFi runtime for unplugged reader %q", transientReader)
	}
}
