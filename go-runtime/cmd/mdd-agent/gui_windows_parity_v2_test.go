//go:build gui && windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/widget"
	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
)

func TestGuiWindowsParityV2CoreLoginCertProbeEnrollmentPasteStandaloneRestoreAndStreamPause(t *testing.T) {
	var httpHits atomic.Int32
	var wsConnects atomic.Int32
	var wsClosed atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "mdd_session", Value: "sess-v2-1", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            true,
				"authenticated": true,
				"token":         "sess-v2-1",
				"csrf":          "csrf-v2-1",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/auth/status":
			c, _ := r.Cookie("mdd_session")
			if c == nil || c.Value != "sess-v2-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authenticated": true,
				"username":      "operator1",
				"token":         "sess-v2-1",
				"csrf":          "csrf-v2-1",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/browser/ws":
			wsConnects.Add(1)
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer func() {
				wsClosed.Add(1)
				_ = sock.CloseNow()
			}()
			snap := browserSnapshot{Type: "browser.snapshot", SchemaVersion: 1, Sequence: 1, At: time.Now().UTC()}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			for {
				if _, _, err := sock.Read(r.Context()); err != nil {
					return
				}
			}
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	expectedPin := serverCertPin(srv)

	// 1. ProbeServerCertificate must inspect TLS leaf SHA-256 without sending any HTTP request or credentials.
	probe, err := ProbeServerCertificate(t.Context(), srv.URL)
	if err != nil {
		t.Fatalf("ProbeServerCertificate failed: %v", err)
	}
	if !probe.Secure || !strings.EqualFold(probe.LeafSHA256, expectedPin) {
		t.Fatalf("ProbeServerCertificate pin=%q, want %q", probe.LeafSHA256, expectedPin)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("ProbeServerCertificate sent HTTP traffic (%d hits), want 0", httpHits.Load())
	}

	// 2. parseOperatorConnectionInput must parse mdd-agent-connection JSON (ignoring Plane A agent_id/token) and plain URLs.
	pkgJSON := `{"kind":"mdd-agent-connection","version":1,"agent_id":"a-secret","token":"tok-secret","server_url":"` +
		strings.Replace(srv.URL, "https://", "wss://", 1) + `/v1/agent/ws","tls_mode":"pin","tls_sha256":"` + expectedPin + `"}`
	parsedURL, parsedMode, parsedPin, err := parseOperatorConnectionInput(pkgJSON)
	if err != nil {
		t.Fatalf("parseOperatorConnectionInput JSON failed: %v", err)
	}
	if parsedURL != srv.URL || parsedMode != "pin" || !strings.EqualFold(parsedPin, expectedPin) {
		t.Fatalf("parseOperatorConnectionInput = (%q,%q,%q), want (%q,pin,%q)", parsedURL, parsedMode, parsedPin, srv.URL, expectedPin)
	}

	// 3. Standalone / unconfigured engine (empty ServerURL) configures operator endpoint, logs in, and persists DPAPI v2.
	dpapi := &dpapiSessionStore{
		path:      filepath.Join(t.TempDir(), "desktop-session.dpapi"),
		protect:   protectUserDPAPI,
		unprotect: unprotectUserDPAPI,
	}
	emptyCfg := config{}
	eng1 := newDesktopCommsEngine(t.Context(), emptyCfg, nil, &testHeadlessAudioFactory{}, dpapi, nil)
	defer eng1.Close()

	if err := eng1.ConfigureOperatorEndpoint(parsedURL, parsedMode, parsedPin, true); err != nil {
		t.Fatalf("ConfigureOperatorEndpoint failed: %v", err)
	}
	if err := eng1.Login(t.Context(), "operator1", "secret", true); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && eng1.Snapshot().WSState != "connected" {
		time.Sleep(15 * time.Millisecond)
	}
	if eng1.Snapshot().WSState != "connected" {
		t.Fatalf("WSState=%q, want connected", eng1.Snapshot().WSState)
	}

	// 4. Plane A onSnapshot UpdateConnectionConfig with empty or different service settings MUST NOT clobber OperatorOverride!
	otherSvcCfg := config{}
	otherSvcCfg.Agent.ServerURL = "wss://127.0.0.1:9999/v1/agent/ws"
	otherSvcCfg.Agent.TLSMode = "pin"
	otherSvcCfg.Agent.TLSFingerprint = strings.Repeat("a", 64)
	eng1.UpdateConnectionConfig(otherSvcCfg)
	if st := eng1.Snapshot(); st.BaseURL != srv.URL || !st.Authenticated {
		t.Fatalf("UpdateConnectionConfig clobbered active OperatorOverride session: %+v", st)
	}

	// 5. Pause and resume realtime WS stream cleanly.
	eng1.SetStreamPaused(true)
	if st := eng1.Snapshot(); !st.StreamPaused || st.WSState != "paused" {
		t.Fatalf("SetStreamPaused(true) state=%+v, want paused", st)
	}
	eng1.SetStreamPaused(false)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && eng1.Snapshot().WSState != "connected" {
		time.Sleep(15 * time.Millisecond)
	}
	if st := eng1.Snapshot(); st.StreamPaused || st.WSState != "connected" || wsConnects.Load() < 2 {
		t.Fatalf("SetStreamPaused(false) did not resume WS: state=%+v connects=%d", st, wsConnects.Load())
	}
	eng1.Close()

	// 6. Fresh Standalone engine (ServerURL == "") MUST restore DPAPI v2 session across restart!
	eng2 := newDesktopCommsEngine(t.Context(), emptyCfg, nil, &testHeadlessAudioFactory{}, dpapi, nil)
	defer eng2.Close()
	if err := eng2.RestoreSavedSession(t.Context()); err != nil {
		t.Fatalf("RestoreSavedSession in Standalone mode failed: %v", err)
	}
	if st := eng2.Snapshot(); !st.Authenticated || st.BaseURL != srv.URL || st.Username != "operator1" {
		t.Fatalf("restored Standalone state mismatch: %+v", st)
	}

	// 7. Normal Logout removes desktop-session.dpapi (no retained token) while preserving TOFU trust pin in .trust!
	if err := eng2.Logout(t.Context()); err != nil {
		t.Fatalf("Logout failed: %v", err)
	}
	if _, err := dpapi.Load(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("desktop-session.dpapi must be removed on Logout, got err=%v", err)
	}
	if gotPin := eng2.TrustedPinForOrigin(srv.URL); !strings.EqualFold(gotPin, expectedPin) {
		t.Fatalf("TOFU trust pin lost on Logout: got %q, want %q", gotPin, expectedPin)
	}

	// 8. ForgetSavedLogin removes both session and TOFU trust store.
	if err := eng2.ForgetSavedLogin(t.Context()); err != nil {
		t.Fatalf("ForgetSavedLogin failed: %v", err)
	}
	if gotPin := eng2.TrustedPinForOrigin(srv.URL); gotPin != "" {
		t.Fatalf("ForgetSavedLogin retained trust pin %q", gotPin)
	}
}

func TestGuiWindowsParityV2LocalVoWiFiOverridesFailClosedAndRetryNow(t *testing.T) {
	// 1. Default Auto codec MUST omit hardcoded "AMR-WB" so carrier-compat resolves codec;
	// explicit overrides forward ePDG, P-CSCF, APN, PDN (v6), SIP, IDr, and user=phone.
	autoReq := map[string]any{"imsi": "234300000000001"}
	applyOverridesToRegisterRequest(autoReq, localVoWiFiCarrierOverrides{Preset: "auto"})
	if _, hasCodec := autoReq["codec"]; hasCodec {
		t.Fatalf("Auto carrier override unexpectedly injected hardcoded codec: %+v", autoReq)
	}

	customReq := map[string]any{"imsi": "208150000000001"}
	applyOverridesToRegisterRequest(customReq, localVoWiFiCarrierOverrides{
		Preset:              "custom",
		EPDGAddress:         "epdg.custom.test",
		PCSCF:               "10.0.0.1, 10.0.0.2",
		IMSAPN:              "ims",
		AccessNetworkInfo:   "IEEE-802.11;country=FR",
		Codec:               "PCMA",
		PDNFamily:           "ipv6", // normalized to "v6"
		SIPNetwork:          "UDP",  // normalized to "udp"
		IDRMode:             "FQDN", // normalized to "fqdn"
		UserEqualsPhoneMode: "true",
	})
	if customReq["epdg_address"] != "epdg.custom.test" || customReq["pdn_family"] != "v6" ||
		customReq["sip_network"] != "udp" || customReq["idr_mode"] != "fqdn" ||
		customReq["codec"] != "PCMA" || customReq["user_equals_phone"] != true {
		t.Fatalf("custom carrier overrides not applied cleanly: %+v", customReq)
	}
	pcscfSlice, ok := customReq["pcscf"].([]string)
	if !ok || len(pcscfSlice) != 2 || pcscfSlice[0] != "10.0.0.1" || pcscfSlice[1] != "10.0.0.2" {
		t.Fatalf("pcscf parse mismatch: %#v", customReq["pcscf"])
	}

	// 2. DPAPI overrides store round-trip and fail-closed on corrupt file.
	dir := t.TempDir()
	ovPath := filepath.Join(dir, "vowifi-overrides.dpapi")
	store := newDPAPIVoWiFiOverridesStore(ovPath, protectUserDPAPI, unprotectUserDPAPI)
	autoReg := true
	if err := store.Save("8944100000000000001", localVoWiFiCarrierOverrides{
		Preset:    "uk_carriers",
		PDNFamily: "v6",
	}, &autoReg); err != nil {
		t.Fatalf("Save overrides failed: %v", err)
	}
	reloaded := newDPAPIVoWiFiOverridesStore(ovPath, protectUserDPAPI, unprotectUserDPAPI)
	if err := reloaded.HealthError(); err != nil {
		t.Fatalf("reloaded HealthError=%v", err)
	}
	if !reloaded.Snapshot().AutoRegisterOnLocal || reloaded.EffectiveForCard("8944100000000000001").PDNFamily != "v6" {
		t.Fatalf("reloaded overrides mismatch: %+v", reloaded.Snapshot())
	}

	corruptPath := filepath.Join(dir, "corrupt-overrides.dpapi")
	_ = os.WriteFile(corruptPath, []byte("not-valid-base64!!!"), 0o600)
	corruptStore := newDPAPIVoWiFiOverridesStore(corruptPath, protectUserDPAPI, unprotectUserDPAPI)
	if err := corruptStore.HealthError(); err == nil {
		t.Fatal("expected HealthError on corrupt DPAPI overrides file")
	}
	if err := corruptStore.Save("", localVoWiFiCarrierOverrides{}, nil); err == nil {
		t.Fatal("corrupt DPAPI overrides store must fail closed and refuse silent overwrite")
	}

	// 3. RetryNow wakes backoff channel immediately and refuses permanent_failed.
	mgr := newLocalVoWiFiManager(nil)
	rtRetry := &localVoWiFiRuntime{
		readerName: "Reader Retry",
		retryNowCh: make(chan struct{}, 1),
		state:      localVoWiFiSessionState{State: "retrying", ICCID: "89441", SessionGeneration: "sg-1"},
	}
	rtPerm := &localVoWiFiRuntime{
		readerName: "Reader Perm",
		retryNowCh: make(chan struct{}, 1),
		state:      localVoWiFiSessionState{State: "permanent_failed"},
	}
	mgr.mu.Lock()
	mgr.sessions["Reader Retry"] = rtRetry
	mgr.sessions["Reader Perm"] = rtPerm
	mgr.mu.Unlock()

	if !mgr.RetryNow("Reader Retry") {
		t.Fatal("RetryNow returned false for retrying reader")
	}
	select {
	case <-rtRetry.retryNowCh:
	default:
		t.Fatal("RetryNow did not signal retryNowCh")
	}
	if mgr.RetryNow("Reader Perm") {
		t.Fatal("RetryNow must refuse permanent_failed reader")
	}
}

func TestGuiWindowsParityV2DualSourceESIMAndUnknownOutcomePreservation(t *testing.T) {
	const testEID = "89049032001001234500012345678901"
	const testICCID = "8944100000000000009"
	const testSHA = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	var mu sync.Mutex
	var gotDeleteBody map[string]any
	var gotReplayBody map[string]any
	var deleteCalls int
	var cancelDownloadCalled bool

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-esim", "csrf": "csrf-esim"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/euiccs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"euiccs": []coreEUICCInventoryEntry{{
					AgentID:    "agent-remote-1",
					ReaderName: "Remote Reader 0",
					EUICC: agentlink.EUICCFact{
						EID:               testEID,
						ProfilesAvailable: true,
						ProfileManagement: true,
						ProfileDownload:   true,
						Profiles: []agentlink.EUICCProfileFact{{
							ICCID:               testICCID,
							State:               agentlink.EUICCProfileDisabled,
							Nickname:            "UK eSIM",
							ServiceProviderName: "CTExcel",
						}},
					},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+testEID+"/refresh":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"outcome": "refreshed",
				"inventory": agentlink.EUICCFact{
					EID:               testEID,
					ProfilesAvailable: true,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+testEID+"/profiles/"+testICCID+"/enable":
			_ = json.NewEncoder(w).Encode(agentlink.EUICCProfileResponse{Outcome: agentlink.EUICCProfileRefreshPending, Changed: true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+testEID+"/profiles/"+testICCID+"/delete":
			mu.Lock()
			deleteCalls++
			_ = json.NewDecoder(r.Body).Decode(&gotDeleteBody)
			n := deleteCalls
			mu.Unlock()
			stateVal := "unknown"
			if n > 1 {
				stateVal = "deleted"
			}
			w.WriteHeader(http.StatusAccepted)
			_ = json.NewEncoder(w).Encode(coreEUICCDeleteResult{
				Operation: events.EUICCDeletion{EID: testEID, ICCID: testICCID, OperationID: "del-op-1", State: stateVal, Code: "deletion_outcome_" + stateVal},
				Delivery:  "pending_delivery",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+testEID+"/downloads":
			_ = json.NewEncoder(w).Encode(coreEUICCDownloadJobResp{
				OperationID: "dl-1",
				EID:         testEID,
				Job:         &agentlink.EUICCDownloadJob{State: agentlink.EUICCDownloadRunning, Stage: agentlink.EUICCDownloadStageAuthenticateServer},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+testEID+"/downloads/dl-1/cancel":
			mu.Lock()
			cancelDownloadCalled = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(coreEUICCDownloadJobResp{
				OperationID: "dl-1",
				Job:         &agentlink.EUICCDownloadJob{State: agentlink.EUICCDownloadCanceled},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/euiccs/"+testEID+"/notification-archives":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"archives": []coreEUICCNotificationArchive{{
					EID:    testEID,
					SHA256: testSHA,
					Entry:  agentlink.EUICCNotificationEntry{SequenceNumber: 7, Event: "delete", ICCID: testICCID, Address: "smdp.example.com"},
				}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+testEID+"/notifications/7/replay":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&gotReplayBody)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": "rep-7", "state": "unknown", "notification_retained": true, "removed": false})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	// 1. Offline local DPAPI retained deletion notification MUST remain visible even when reader is in Shared mode!
	if err := ws.getESIMStore().UpsertNotification(localESIMArchivedNotification{
		EID:               testEID,
		SeqNumber:         42,
		Operation:         "delete",
		Address:           "smdp.example.com",
		ICCID:             testICCID,
		PayloadSHA256:     testSHA,
		RetainPermanently: true,
		LastSeenAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("seed local ESIM archive: %v", err)
	}
	doFyneUIAndWait(func() {
		ws.renderESIMTab(&localStatusResponse{
			Readers: []localReaderStatus{{ReaderName: "Shared Reader 0", SharingMode: readerModeShared, CardPresent: true, CardID: testICCID}},
		})
	})
	foundOfflineArchive := false
	for _, obj := range ws.esimNotifsBox.Objects {
		if lbl, ok := obj.(*widget.Label); ok && strings.Contains(lbl.Text, "#42") && strings.Contains(lbl.Text, "永久保留") {
			foundOfflineArchive = true
			break
		}
	}
	if !foundOfflineArchive {
		t.Fatalf("retained local ESIM deletion archive #42 was hidden in Shared reader mode (objs=%d)", len(ws.esimNotifsBox.Objects))
	}

	// 2. Remote Core eSIM API contracts + ESIM_FINAL safety guards + unknown outcome preservation.
	if err := ws.comms.Login(t.Context(), "admin", "secret", false); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	entries, err := ws.comms.ListCoreEUICCs(t.Context())
	if err != nil || len(entries) != 1 || entries[0].EUICC.EID != testEID {
		t.Fatalf("ListCoreEUICCs = (%+v, %v)", entries, err)
	}
	if _, err := ws.comms.RefreshCoreEUICC(t.Context(), testEID); err != nil {
		t.Fatalf("RefreshCoreEUICC failed: %v", err)
	}
	if _, err := ws.comms.MutateCoreEUICCProfile(t.Context(), testEID, testICCID, "enable", agentlink.EUICCProfileDisabled, "", ""); err != nil {
		t.Fatalf("MutateCoreEUICCProfile failed: %v", err)
	}

	// Client-side ESIM_FINAL guard MUST refuse removing or ordinary-delivering a delete notification.
	if err := ws.comms.RemoveCoreEUICCNotification(t.Context(), testEID, 7, "delete", testICCID, "smdp.example.com"); err == nil {
		t.Fatal("RemoveCoreEUICCNotification must refuse delete notifications")
	}
	if err := ws.comms.DeliverCoreEUICCNotification(t.Context(), testEID, 7, "delete", testICCID, "smdp.example.com"); err == nil {
		t.Fatal("DeliverCoreEUICCNotification must refuse delete notifications")
	}

	// Physical deletion sends full confirm_iccid + both booleans and preserves unknown state accurately.
	delRes, err := ws.comms.DeleteCoreEUICCProfile(t.Context(), testEID, testICCID, "del-op-1")
	if err != nil {
		t.Fatalf("DeleteCoreEUICCProfile failed: %v", err)
	}
	if delRes.Operation.State != "unknown" {
		t.Fatalf("expected unknown deletion state to be preserved, got %+v", delRes.Operation)
	}
	mu.Lock()
	if gotDeleteBody["confirm_iccid"] != testICCID || gotDeleteBody["confirm_permanent_delete"] != true || gotDeleteBody["confirm_delivery_may_be_pending"] != true {
		t.Fatalf("DeleteCoreEUICCProfile body mismatch: %+v", gotDeleteBody)
	}
	mu.Unlock()

	// Download start + cancel.
	dlResp, err := ws.comms.StartCoreEUICCDownload(t.Context(), testEID, coreEUICCDownloadStartReq{
		OperationID:    "dl-1",
		ActivationCode: "LPA:1$smdp.example.com$MATCH123",
	})
	if err != nil || dlResp.Job == nil || dlResp.Job.State != agentlink.EUICCDownloadRunning {
		t.Fatalf("StartCoreEUICCDownload = (%+v, %v)", dlResp, err)
	}
	if _, err := ws.comms.CancelCoreEUICCDownload(t.Context(), testEID, "dl-1"); err != nil || !cancelDownloadCalled {
		t.Fatalf("CancelCoreEUICCDownload failed: err=%v called=%t", err, cancelDownloadCalled)
	}

	// Archive replay requires loaded archive record and sends exact archive_sha256 + confirm_iccid + both confirmations.
	archives, err := ws.comms.ListCoreEUICCNotificationArchives(t.Context(), testEID)
	if err != nil || len(archives) != 1 {
		t.Fatalf("ListCoreEUICCNotificationArchives = (%+v, %v)", archives, err)
	}
	repState, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), &archives[0], testEID, 7, "rep-7", testSHA, testICCID)
	if err != nil || repState != "unknown" {
		t.Fatalf("ReplayCoreEUICCNotificationArchive = (%q, %v), want (unknown, nil)", repState, err)
	}
	mu.Lock()
	if gotReplayBody["archive_sha256"] != testSHA || gotReplayBody["confirm_iccid"] != testICCID ||
		gotReplayBody["confirm_operator_deactivation"] != true || gotReplayBody["confirm_retain_notification"] != true {
		t.Fatalf("ReplayCoreEUICCNotificationArchive body mismatch: %+v", gotReplayBody)
	}
	mu.Unlock()
}

func TestGuiWindowsParityV2RemoteFleetConversationsPaginationAndHistoryDelete(t *testing.T) {
	var mu sync.Mutex
	var sawAllConvo bool
	var sawPageCursor string
	var gotDeleteSMS map[string]any
	var gotDeleteCalls map[string]any
	var gotReadbackAgent string
	var gotClaimIfMatch string
	var gotAgentRestart bool
	var gotHideObs string

	oldTime := time.Now().UTC().Add(-48 * time.Hour)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-m5", "csrf": "csrf-m5"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages/conversations" && r.URL.Query().Get("all") == "true":
			mu.Lock()
			sawAllConvo = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conversations": []providermessages.Conversation{{
					LineID:    "line-1",
					Transport: "vowifi",
					Peer:      "+447700900888",
					Count:     12,
					Last: providermessages.Record{
						Event:     providermessages.Event{EventID: "old-evt-1", LineID: "line-1", Kind: providermessages.KindReceived, Sender: "+447700900888", Body: "Older archived SMS", ObservedAt: oldTime},
						Transport: "vowifi",
					},
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages" && r.URL.Query().Get("page") == "true":
			mu.Lock()
			sawPageCursor = r.URL.Query().Get("before")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(providermessages.HistoryPage{
				Messages: []providermessages.Record{{
					Event:     providermessages.Event{EventID: "old-evt-0", LineID: "line-1", Kind: providermessages.KindReceived, Sender: "+447700900888", Body: "Even older SMS", ObservedAt: oldTime.Add(-time.Hour)},
					Transport: "vowifi",
				}},
				NextBefore: "cursor-next-2",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/messages":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&gotDeleteSMS)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": 1})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/calls":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&gotDeleteCalls)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": 1})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/readers/readback":
			mu.Lock()
			gotReadbackAgent = r.Header.Get("X-MDD-Agent-ID")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "applied"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/line-candidates/cand-1/claim":
			mu.Lock()
			gotClaimIfMatch = r.Header.Get("If-Match")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/agents/agent-1/restart":
			mu.Lock()
			gotAgentRestart = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/devices/dev-offline-1/hide":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			gotHideObs = body["expected_observation"]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/agents":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"agents": []agentlink.ConnectionStatus{{
					AgentID:           "agent-1",
					ProcessGeneration: "gen-1",
					LastSeen:          time.Now().UTC(),
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	if err := ws.comms.Login(t.Context(), "admin", "secret", false); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	ws.comms.mu.Lock()
	ws.comms.catalog = linecatalog.Snapshot{
		Revision: 9,
		Lines:    []linecatalog.Line{{ID: "line-1", Name: "UK Line", CardID: "8944100000000000001", Enabled: true}},
	}
	ws.comms.mu.Unlock()

	if err := ws.comms.RefreshNow(t.Context()); err != nil {
		t.Fatalf("RefreshNow failed: %v", err)
	}
	st := ws.comms.Snapshot()
	if !sawAllConvo || len(st.Conversations) == 0 || st.Conversations[0].Peer != "+447700900888" {
		t.Fatalf("all-conversations merge failed: saw=%t convs=%+v", sawAllConvo, st.Conversations)
	}
	if len(st.Agents) != 1 || st.Agents[0].AgentID != "agent-1" {
		t.Fatalf("agents snapshot missing: %+v", st.Agents)
	}

	page, err := ws.comms.LoadCoreConversationPage(t.Context(), "line-1", "vowifi", "+447700900888", "cursor-1")
	if err != nil || page.NextBefore != "cursor-next-2" || sawPageCursor != "cursor-1" {
		t.Fatalf("LoadCoreConversationPage = (%+v, %v, cursor=%q)", page, err, sawPageCursor)
	}

	if _, err := ws.comms.DeleteCoreMessages(t.Context(), "line-1", "vowifi", "+447700900888", []string{"old-evt-0"}, false); err != nil {
		t.Fatalf("DeleteCoreMessages failed: %v", err)
	}
	if _, err := ws.comms.DeleteCoreCallHistory(t.Context(), []string{"call-1"}, "", "", false); err != nil {
		t.Fatalf("DeleteCoreCallHistory failed: %v", err)
	}
	if err := ws.comms.ReadbackCoreReader(t.Context(), coreDeviceProjection{
		AgentID:           "agent-1",
		ProcessGeneration: "gen-1",
		Reader:            &agentlink.ReaderFact{ReaderName: "Reader 0", CardID: "8944100000000000001", SessionGeneration: "sg-1"},
	}); err != nil || gotReadbackAgent != "agent-1" {
		t.Fatalf("ReadbackCoreReader failed: err=%v header=%q", err, gotReadbackAgent)
	}
	if err := ws.comms.ClaimCoreLineCandidate(t.Context(), "cand-1", "New UK SIM", 9); err != nil || gotClaimIfMatch != `"9"` {
		t.Fatalf("ClaimCoreLineCandidate failed: err=%v ifMatch=%q", err, gotClaimIfMatch)
	}
	if err := ws.comms.RestartCoreAgent(t.Context(), "agent-1", "gen-1"); err != nil || !gotAgentRestart {
		t.Fatalf("RestartCoreAgent failed: err=%v called=%t", err, gotAgentRestart)
	}
	if err := ws.comms.HideOfflineCoreDevice(t.Context(), coreDeviceProjection{ID: "dev-offline-1", ObservedOnly: true, ObservationVersion: "obs-7"}); err != nil || gotHideObs != "obs-7" {
		t.Fatalf("HideOfflineCoreDevice failed: err=%v obs=%q", err, gotHideObs)
	}
	mu.Lock()
	if gotDeleteSMS["line_id"] != "line-1" || gotDeleteCalls["ids"] == nil {
		t.Fatalf("delete contracts mismatch: sms=%+v calls=%+v", gotDeleteSMS, gotDeleteCalls)
	}
	mu.Unlock()

	// Verify local DPAPI journal delete helpers remove exact SMS and Call records cleanly.
	jStore := ws.getLocalJournalsStore()
	_ = jStore.UpsertMessage(providermessages.Record{
		Event:     providermessages.Event{EventID: "loc-msg-1", LineID: "local:R1", Kind: providermessages.KindReceived, Sender: "+44123456", Body: "Hi"},
		Transport: "vowifi",
	})
	_ = jStore.UpsertCall(callhistory.Record{ID: "local-call:c1", LineID: "local:R1", Peer: "+44123456"})
	if n, err := jStore.DeleteMessages([]string{"loc-msg-1"}, "local:R1", "vowifi", "+44123456", false); err != nil || n != 1 {
		t.Fatalf("local DeleteMessages = (%d, %v)", n, err)
	}
	if n, err := jStore.DeleteCalls([]string{"local-call:c1"}, "", false); err != nil || n != 1 {
		t.Fatalf("local DeleteCalls = (%d, %v)", n, err)
	}
}

func TestGuiWindowsParityV2RestoreSavedSessionDoesNotOverwriteExplicitLogin(t *testing.T) {
	restoreEntered := make(chan struct{})
	releaseRestore := make(chan struct{})

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/auth/status":
			close(restoreEntered)
			<-releaseRestore
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authenticated": true,
				"username":      "alice",
				"token":         "tok-alice",
				"csrf":          "csrf-alice",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            true,
				"authenticated": true,
				"token":         "tok-bob",
				"csrf":          "csrf-bob",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	pin := serverCertPin(srv)
	dpapi := &dpapiSessionStore{
		path:      filepath.Join(t.TempDir(), "session.dpapi"),
		protect:   func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	}
	if err := dpapi.Save(dpapiSessionRecord{
		Version:      2,
		BaseURL:      srv.URL,
		TLSMode:      "pin",
		TLSPin:       pin,
		Username:     "alice",
		SessionToken: "tok-alice",
		CSRFToken:    "csrf-alice",
		Remember:     true,
	}); err != nil {
		t.Fatalf("seed saved alice session: %v", err)
	}

	eng := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, dpapi, nil)
	defer eng.Close()

	restoreDone := make(chan error, 1)
	go func() {
		restoreDone <- eng.RestoreSavedSession(t.Context())
	}()

	select {
	case <-restoreEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("RestoreSavedSession did not reach /api/auth/status")
	}

	// While Alice's saved-session restore is blocked in-flight, operator explicitly logs in as Bob.
	if err := eng.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatalf("ConfigureOperatorEndpoint: %v", err)
	}
	if err := eng.Login(t.Context(), "bob", "bob-pass", false); err != nil {
		t.Fatalf("explicit Login(bob) failed: %v", err)
	}

	// Release delayed Alice restore response and wait for RestoreSavedSession to finish.
	close(releaseRestore)
	select {
	case <-restoreDone:
	case <-time.After(3 * time.Second):
		t.Fatal("RestoreSavedSession did not return after release")
	}

	if st := eng.Snapshot(); !st.Authenticated || st.Username != "bob" {
		t.Fatalf("stale RestoreSavedSession overwrote explicit login: got auth=%t user=%q, want bob", st.Authenticated, st.Username)
	}
}

func TestGuiWindowsParityV2WSAndDeltaIsolatedAcrossAccountSwitch(t *testing.T) {
	aliceDeltaEntered := make(chan struct{})
	releaseAliceDelta := make(chan struct{})
	var aliceDeltaOnce sync.Once

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie := r.Header.Get("Cookie")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			var body struct {
				Username string `json:"username"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            true,
				"authenticated": true,
				"token":         "tok-" + body.Username,
				"csrf":          "csrf-" + body.Username,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages":
			if strings.Contains(cookie, "tok-alice") {
				aliceDeltaOnce.Do(func() { close(aliceDeltaEntered) })
				<-releaseAliceDelta
				_ = json.NewEncoder(w).Encode(map[string]any{
					"messages": []providermessages.Record{{
						Event:     providermessages.Event{EventID: "alice-secret-msg", LineID: "line-alice", Kind: providermessages.KindReceived, Sender: "+44111111111", Body: "Alice private SMS", ObservedAt: time.Now().UTC()},
						Transport: "vowifi",
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []providermessages.Record{{
					Event:     providermessages.Event{EventID: "bob-msg", LineID: "line-bob", Kind: providermessages.KindReceived, Sender: "+44222222222", Body: "Bob SMS", ObservedAt: time.Now().UTC()},
					Transport: "vowifi",
				}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	pin := serverCertPin(srv)
	eng := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, nil, nil)
	defer eng.Close()

	if err := eng.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatal(err)
	}
	if err := eng.Login(t.Context(), "alice", "pw", false); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	aliceIdent := eng.currentSessionIdentityLocked()
	eng.mu.Unlock()

	// Start a slow HTTP delta refresh under Alice (detached ctx simulating response arriving late).
	aliceDeltaDone := make(chan error, 1)
	go func() {
		aliceDeltaDone <- eng.refreshDeltasForSession(t.Context(), aliceIdent)
	}()

	select {
	case <-aliceDeltaEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("Alice delta refresh did not start")
	}

	// Switch to Bob while Alice's delta request is still blocked in flight.
	if err := eng.Logout(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := eng.Login(t.Context(), "bob", "pw", false); err != nil {
		t.Fatal(err)
	}
	if err := eng.RefreshNow(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Also attempt applying a stale Alice WS snapshot directly after Bob is logged in.
	appliedStaleWS := eng.applyBrowserSnapshotForSession(aliceIdent, browserSnapshot{
		Type: "browser.snapshot",
		Messages: []providermessages.Record{{
			Event:     providermessages.Event{EventID: "alice-ws-msg", LineID: "line-alice", Kind: providermessages.KindReceived, Sender: "+44111111111", Body: "Stale Alice WS", ObservedAt: time.Now().UTC()},
			Transport: "vowifi",
		}},
	})
	if appliedStaleWS {
		t.Fatal("stale Alice WS snapshot was accepted after switching to Bob")
	}

	// Now release Alice's slow delta response and wait for it to finish.
	close(releaseAliceDelta)
	select {
	case <-aliceDeltaDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Alice delta refresh did not complete")
	}

	st := eng.Snapshot()
	if st.Username != "bob" {
		t.Fatalf("active username = %q, want bob", st.Username)
	}
	for _, msg := range st.Messages {
		if strings.HasPrefix(msg.EventID, "alice-") {
			t.Fatalf("Alice message %q leaked into Bob session state: %+v", msg.EventID, st.Messages)
		}
	}
	if len(st.Messages) != 1 || st.Messages[0].EventID != "bob-msg" {
		t.Fatalf("expected only Bob's message, got %+v", st.Messages)
	}
}

func TestGuiWindowsParityV2RemoteESIMCrossEIDIsolationErrorsStaleLockAndReplayValidation(t *testing.T) {
	const (
		eidA   = "89049032001008882600011111111111"
		eidB   = "89049032001008882600022222222222"
		iccidA = "8944501234567890111"
		iccidB = "8944501234567890222"
		shaA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		shaB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)

	var mu sync.Mutex
	delayArchiveA := true
	archiveAEntered := make(chan struct{})
	releaseArchiveA := make(chan struct{})
	var archiveAOnce sync.Once
	failArchiveB := false
	failRefreshB := false
	var replayHTTPCount atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-esim", "csrf": "csrf-esim"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/euiccs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"euiccs": []coreEUICCInventoryEntry{
					{
						AgentID: "agent-a", ReaderName: "Reader A",
						EUICC: agentlink.EUICCFact{
							EID: eidA, ProfileDownload: true,
							Profiles: []agentlink.EUICCProfileFact{{ICCID: iccidA, Nickname: "Profile A", State: agentlink.EUICCProfileEnabled}},
						},
					},
					{
						AgentID: "agent-b", ReaderName: "Reader B",
						EUICC: agentlink.EUICCFact{
							EID: eidB, ProfileDownload: true,
							Profiles: []agentlink.EUICCProfileFact{{ICCID: iccidB, Nickname: "Profile B", State: agentlink.EUICCProfileEnabled}},
						},
					},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/euiccs/"+eidB+"/refresh":
			mu.Lock()
			fail := failRefreshB
			mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusBadGateway)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "card reader timeout"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"outcome": "refreshed",
				"inventory": agentlink.EUICCFact{
					EID: eidB, ProfileDownload: true,
					Profiles: []agentlink.EUICCProfileFact{{ICCID: iccidB, Nickname: "Profile B", State: agentlink.EUICCProfileEnabled}},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/euiccs/"+eidA+"/notification-archives":
			mu.Lock()
			delay := delayArchiveA
			mu.Unlock()
			if delay {
				archiveAOnce.Do(func() { close(archiveAEntered) })
				<-releaseArchiveA
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"archives": []coreEUICCNotificationArchive{{
					EID:    eidA,
					SHA256: shaA,
					Entry:  agentlink.EUICCNotificationEntry{SequenceNumber: 11, Event: "delete", ICCID: iccidA, Address: "smdp-a.example.com"},
				}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/euiccs/"+eidB+"/notification-archives":
			mu.Lock()
			fail := failArchiveB
			mu.Unlock()
			if fail {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "archive store unavailable"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"archives": []coreEUICCNotificationArchive{{
					EID:    eidB,
					SHA256: shaB,
					Entry:  agentlink.EUICCNotificationEntry{SequenceNumber: 22, Event: "delete", ICCID: iccidB, Address: "smdp-b.example.com"},
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/replay"):
			replayHTTPCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"operation_id": "rep-ok", "state": "acknowledged"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	if err := ws.comms.Login(t.Context(), "admin", "secret", false); err != nil {
		t.Fatal(err)
	}

	// 1. Local ESIM_FINAL replay input validation must reject malformed/incomplete inputs before any HTTP dispatch.
	validArchB := coreEUICCNotificationArchive{
		EID:    eidB,
		SHA256: shaB,
		Entry:  agentlink.EUICCNotificationEntry{SequenceNumber: 22, Event: "delete", ICCID: iccidB, Address: "smdp-b.example.com"},
	}
	if _, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), nil, eidB, 22, "op-1", shaB, iccidB); err == nil {
		t.Fatal("expected error when archive record is nil")
	}
	if _, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), &validArchB, eidB, 22, "op-2", "", iccidB); err == nil {
		t.Fatal("expected error when archive_sha256 is empty")
	}
	if _, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), &validArchB, eidB, 22, "op-3", "not-64-hex", iccidB); err == nil {
		t.Fatal("expected error when archive_sha256 is not 64 hex chars")
	}
	if _, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), &validArchB, eidB, 22, "op-4", shaB, "0222"); err == nil {
		t.Fatal("expected error when confirm_iccid is only last-4 suffix")
	}
	if _, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), &validArchB, eidA, 22, "op-5", shaB, iccidB); err == nil {
		t.Fatal("expected error when archive EID differs from target EID")
	}
	missingEIDArch := validArchB
	missingEIDArch.EID = ""
	if _, err := ws.comms.ReplayCoreEUICCNotificationArchive(t.Context(), &missingEIDArch, eidB, 22, "op-6", shaB, iccidB); err == nil {
		t.Fatal("expected error when archive EID is empty")
	}
	if replayHTTPCount.Load() != 0 {
		t.Fatalf("malformed replay requests hit server (%d times)", replayHTTPCount.Load())
	}

	// 2. Delayed eUICC A refresh completing after operator selects eUICC B MUST NOT render A's archive under B.
	ws.mu.Lock()
	ws.esimSourceMode = "remote"
	ws.selectedRemoteESIMEID = eidA
	ws.mu.Unlock()
	ws.refreshRemoteESIMAsync(false)

	select {
	case <-archiveAEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("eUICC A refresh did not reach archive fetch")
	}

	// Switch selection to eUICC B while A's fetch is blocked.
	ws.mu.Lock()
	ws.selectedRemoteESIMEID = eidB
	ws.mu.Unlock()

	close(releaseArchiveA)

	// Wait until remoteESIM list and eUICC B details are both populated.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		ws.mu.Lock()
		rem := ws.remoteESIM
		var detB *remoteEUICCDetailState
		if rem != nil && rem.DetailsByEID != nil {
			detB = rem.DetailsByEID[remoteEIDKey(eidB)]
		}
		ws.mu.Unlock()
		if detB != nil && detB.ArchivesOK {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	doFyneUIAndWait(func() { ws.renderRemoteESIMTab() })

	var collectLabels func(objs []fyne.CanvasObject) []string
	collectLabels = func(objs []fyne.CanvasObject) []string {
		var out []string
		for _, o := range objs {
			if l, ok := o.(*widget.Label); ok {
				out = append(out, l.Text)
			} else if c, ok := o.(*fyne.Container); ok {
				out = append(out, collectLabels(c.Objects)...)
			}
		}
		return out
	}
	var collectButtons func(objs []fyne.CanvasObject) []*widget.Button
	collectButtons = func(objs []fyne.CanvasObject) []*widget.Button {
		var out []*widget.Button
		for _, o := range objs {
			if b, ok := o.(*widget.Button); ok {
				out = append(out, b)
			} else if c, ok := o.(*fyne.Container); ok {
				out = append(out, collectButtons(c.Objects)...)
			}
		}
		return out
	}

	notifTexts := strings.Join(collectLabels(ws.esimNotifsBox.Objects), "\n")
	if strings.Contains(notifTexts, "smdp-a.example.com") || strings.Contains(notifTexts, "#11") {
		t.Fatalf("eUICC A archive leaked into eUICC B view:\n%s", notifTexts)
	}
	if !strings.Contains(notifTexts, "smdp-b.example.com") || !strings.Contains(notifTexts, "#22") {
		t.Fatalf("expected eUICC B archive #22 in view, got:\n%s", notifTexts)
	}

	// 3. Archive list failure must preserve previous cached archive, render error banner, and disable replay button.
	mu.Lock()
	failArchiveB = true
	mu.Unlock()
	ws.refreshRemoteESIMDetailsAsync(eidB)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ws.mu.Lock()
		detB := ws.remoteESIM.DetailsByEID[remoteEIDKey(eidB)]
		hasErr := detB != nil && detB.ArchivesErr != ""
		ws.mu.Unlock()
		if hasErr {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	doFyneUIAndWait(func() { ws.renderRemoteESIMTab() })
	notifTexts = strings.Join(collectLabels(ws.esimNotifsBox.Objects), "\n")
	if !strings.Contains(notifTexts, "归档拉取失败") || !strings.Contains(notifTexts, "#22") {
		t.Fatalf("archive error must keep cached #22 and show error banner, got:\n%s", notifTexts)
	}
	foundDisabledReplay := false
	for _, btn := range collectButtons(ws.esimNotifsBox.Objects) {
		if strings.Contains(btn.Text, "手动重放归档通知") {
			if !btn.Disabled() {
				t.Fatal("replay button must be disabled when archive refresh failed")
			}
			foundDisabledReplay = true
		}
	}
	if !foundDisabledReplay {
		t.Fatal("expected cached archive row with disabled replay button")
	}

	// 4. Failed forced card refresh must mark eUICC stale and disable download + destructive profile actions.
	mu.Lock()
	failRefreshB = true
	mu.Unlock()
	ws.refreshRemoteESIMAsync(true)
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ws.mu.Lock()
		detB := ws.remoteESIM.DetailsByEID[remoteEIDKey(eidB)]
		isStale := detB != nil && detB.InventoryStaleErr != ""
		ws.mu.Unlock()
		if isStale {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	doFyneUIAndWait(func() { ws.renderRemoteESIMTab() })
	if !ws.esimDownloadBtn.Disabled() {
		t.Fatal("esimDownloadBtn must be disabled after failed forced card refresh")
	}
	profTexts := strings.Join(collectLabels(ws.esimProfilesBox.Objects), "\n")
	if !strings.Contains(profTexts, "物理读卡刷新失败") {
		t.Fatalf("expected stale inventory warning banner, got:\n%s", profTexts)
	}
	foundDisabledDelete := false
	for _, btn := range collectButtons(ws.esimProfilesBox.Objects) {
		if btn.Text == "物理删除" || btn.Text == "停用" || btn.Text == "改昵称" {
			if !btn.Disabled() {
				t.Fatalf("profile mutation button %q must be disabled when forced card refresh failed", btn.Text)
			}
			if btn.Text == "物理删除" {
				foundDisabledDelete = true
			}
		}
	}
	if !foundDisabledDelete {
		t.Fatal("expected disabled physical delete button in stale eUICC view")
	}
}

func TestGuiWindowsParityV2DPAPIPersistenceFailurePropagationAndRetry(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-dpapi", "csrf": "csrf-dpapi"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	pin := serverCertPin(srv)
	var failProtect atomic.Bool
	failProtect.Store(true)
	dpapi := &dpapiSessionStore{
		path: filepath.Join(t.TempDir(), "session.dpapi"),
		protect: func(b []byte) ([]byte, error) {
			if failProtect.Load() {
				return nil, errors.New("simulated DPAPI CryptProtectData failure")
			}
			return append([]byte(nil), b...), nil
		},
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	}

	eng := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, dpapi, nil)
	defer eng.Close()

	// 1. Trust pin save must propagate DPAPI failure instead of silently reporting success.
	if err := eng.SetTrustedPinForOrigin(srv.URL, pin); err == nil {
		t.Fatal("SetTrustedPinForOrigin must return error when DPAPI protect fails")
	}
	if got := eng.TrustedPinForOrigin(srv.URL); got != "" {
		t.Fatalf("failed SetTrustedPinForOrigin must not claim pin enrolled, got %q", got)
	}
	// Explicit session-only fallback records pin in memory and surfaces PersistWarning.
	if err := eng.SetSessionOnlyTrustedPinForOrigin(srv.URL, pin); err != nil {
		t.Fatalf("SetSessionOnlyTrustedPinForOrigin failed: %v", err)
	}
	if warn := eng.LastPersistWarning(); !strings.Contains(warn, "仅本次会话") {
		t.Fatalf("expected session-only trust warning, got %q", warn)
	}

	// 2. Login with remember=true while DPAPI fails must mark RememberSession=false and expose PersistWarning.
	if err := eng.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatal(err)
	}
	if err := eng.Login(t.Context(), "admin", "secret", true); err != nil {
		t.Fatalf("Login should succeed in session-only mode when DPAPI fails: %v", err)
	}
	st := eng.Snapshot()
	if !st.Authenticated || st.RememberSession || st.PersistWarning == "" {
		t.Fatalf("expected session-only state with PersistWarning, got auth=%t remember=%t warn=%q",
			st.Authenticated, st.RememberSession, st.PersistWarning)
	}

	// 3. Once DPAPI recovers, RetryPersistSession persists both session & trust and clears PersistWarning.
	failProtect.Store(false)
	if err := eng.RetryPersistSession(); err != nil {
		t.Fatalf("RetryPersistSession failed after DPAPI recovered: %v", err)
	}
	st2 := eng.Snapshot()
	if !st2.RememberSession || st2.PersistWarning != "" {
		t.Fatalf("expected clean persisted state after retry, got remember=%t warn=%q", st2.RememberSession, st2.PersistWarning)
	}
	if rec, err := dpapi.Load(); err != nil || rec.SessionToken != "tok-dpapi" {
		t.Fatalf("persisted session missing after retry: rec=%+v err=%v", rec, err)
	}

	// 4. Nil DPAPI store (e.g., os.UserConfigDir unavailable) must fail closed for trust pin & remember=true.
	engNil := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, nil, nil)
	defer engNil.Close()
	engNil.mu.Lock()
	engNil.dpapi = nil
	engNil.mu.Unlock()
	if err := engNil.SetTrustedPinForOrigin(srv.URL, pin); err == nil {
		t.Fatal("SetTrustedPinForOrigin must fail closed when DPAPI store is nil")
	}
	if err := engNil.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatal(err)
	}
	if err := engNil.Login(t.Context(), "admin", "secret", true); err != nil {
		t.Fatalf("Login with nil DPAPI should fall back to session-only: %v", err)
	}
	if stNil := engNil.Snapshot(); !stNil.Authenticated || stNil.RememberSession || stNil.PersistWarning == "" {
		t.Fatalf("nil DPAPI must report RememberSession=false + PersistWarning, got %+v", stNil)
	}
}

func TestGuiWindowsParityV2StaleTeardownConcurrentLogoutAndHTTPClientIdentity(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-race", "csrf": "csrf-race"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	pin := serverCertPin(srv)
	protectEntered := make(chan struct{})
	releaseProtect := make(chan struct{})
	var blockProtect atomic.Bool
	blockProtect.Store(true)
	var protectOnce sync.Once

	dpapi := &dpapiSessionStore{
		path: filepath.Join(t.TempDir(), "race-session.dpapi"),
		protect: func(b []byte) ([]byte, error) {
			if blockProtect.Load() {
				protectOnce.Do(func() { close(protectEntered) })
				<-releaseProtect
			}
			return append([]byte(nil), b...), nil
		},
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	}

	eng := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, dpapi, nil)
	defer eng.Close()
	if err := eng.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent Logout during Login's DPAPI write must NOT leave a resurrected session on disk.
	loginDone := make(chan error, 1)
	go func() {
		loginDone <- eng.Login(t.Context(), "alice", "pw", true)
	}()
	select {
	case <-protectEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("Login did not reach DPAPI protect")
	}

	logoutDone := make(chan error, 1)
	go func() {
		logoutDone <- eng.Logout(t.Context())
	}()
	// Give Logout a brief moment to increment authOpGen before releasing Login's DPAPI write.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		eng.mu.Lock()
		opGen := eng.authOpGen
		eng.mu.Unlock()
		if opGen >= 3 { // ConfigureOperatorEndpoint(1) -> Login(2) -> Logout(3)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(releaseProtect)

	if err := <-logoutDone; err != nil {
		t.Fatalf("Logout error: %v", err)
	}
	if err := <-loginDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected superseded Login to return context.Canceled, got %v", err)
	}
	if _, err := dpapi.Load(); !os.IsNotExist(err) {
		t.Fatalf("concurrent Login resurrected DPAPI session after Logout: load err=%v", err)
	}

	// 2. Stale activateSessionWithPauseGuarded & stale handleAuthExpiredForGen must NOT touch active Bob session.
	blockProtect.Store(false)
	if err := eng.Login(t.Context(), "bob", "pw", true); err != nil {
		t.Fatalf("Login(bob) failed: %v", err)
	}
	eng.mu.Lock()
	bobOpGen := eng.authOpGen
	bobSessGen := eng.authSessionGen
	bobIdent := eng.currentSessionIdentityLocked()
	bobWSCTX := eng.sessionCtx
	eng.mu.Unlock()

	staleOpGen := bobOpGen - 1
	if ok := eng.activateSessionWithPauseGuarded("alice", "tok-stale", "csrf-stale", false, &staleOpGen); ok {
		t.Fatal("stale activateSessionWithPauseGuarded returned true")
	}
	if bobWSCTX.Err() != nil {
		t.Fatal("stale activateSessionWithPauseGuarded canceled active Bob session workers")
	}
	eng.handleAuthExpiredForGen(bobSessGen - 1)
	if st := eng.Snapshot(); !st.Authenticated || st.Username != "bob" {
		t.Fatalf("stale handleAuthExpiredForGen cleared active Bob session: %+v", st)
	}
	if rec, err := dpapi.Load(); err != nil || rec.Username != "bob" {
		t.Fatalf("stale handleAuthExpiredForGen deleted Bob DPAPI session: rec=%+v err=%v", rec, err)
	}

	// 3. Replacing httpClient while an old worker holds prior ident must fail matchesSessionLocked.
	eng.mu.Lock()
	origClient := eng.httpClient
	eng.httpClient = &http.Client{}
	matchedAfterReplace := eng.matchesSessionLocked(bobIdent)
	eng.httpClient = origClient
	eng.mu.Unlock()
	if matchedAfterReplace {
		t.Fatal("matchesSessionLocked must reject stale worker when httpClient was replaced")
	}

	// 4. Slow Logout racing with a newer Login must NOT clear the newer Login's session, workers, or DPAPI.
	logoutEntered := make(chan struct{})
	releaseLogout := make(chan struct{})
	var logoutOnce sync.Once
	srvRace := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			var body struct {
				Username string `json:"username"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            true,
				"authenticated": true,
				"token":         "tok-" + body.Username,
				"csrf":          "csrf-" + body.Username,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout":
			logoutOnce.Do(func() { close(logoutEntered) })
			<-releaseLogout
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srvRace.Close()

	pinRace := serverCertPin(srvRace)
	var failSave atomic.Bool
	dpapiRace := &dpapiSessionStore{
		path: filepath.Join(t.TempDir(), "logout-race.dpapi"),
		protect: func(b []byte) ([]byte, error) {
			if failSave.Load() {
				return nil, errors.New("simulated protect error")
			}
			return append([]byte(nil), b...), nil
		},
		unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
	}
	engRace := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, dpapiRace, nil)
	defer engRace.Close()
	if err := engRace.ConfigureOperatorEndpoint(srvRace.URL, "pin", pinRace, true); err != nil {
		t.Fatal(err)
	}
	if err := engRace.Login(t.Context(), "alice", "pw", true); err != nil {
		t.Fatal(err)
	}

	slowLogoutDone := make(chan error, 1)
	go func() {
		slowLogoutDone <- engRace.Logout(t.Context())
	}()
	select {
	case <-logoutEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("Logout did not reach /api/auth/logout")
	}

	// While Alice's logout HTTP request is still pending, operator logs in as Bob.
	if err := engRace.Login(t.Context(), "bob", "pw", true); err != nil {
		t.Fatalf("Login(bob) during slow Logout failed: %v", err)
	}
	engRace.mu.Lock()
	bobCtxAfterLogin := engRace.sessionCtx
	engRace.mu.Unlock()

	close(releaseLogout)
	if err := <-slowLogoutDone; err != nil {
		t.Fatalf("slow Logout returned error: %v", err)
	}
	if st := engRace.Snapshot(); !st.Authenticated || st.Username != "bob" {
		t.Fatalf("stale Logout cleared newer Bob login: %+v", st)
	}
	if bobCtxAfterLogin.Err() != nil {
		t.Fatal("stale Logout canceled Bob's session workers")
	}
	if rec, err := dpapiRace.Load(); err != nil || rec.Username != "bob" {
		t.Fatalf("stale Logout deleted Bob's DPAPI session: rec=%+v err=%v", rec, err)
	}

	// 5. Two-login persistence ownership: a stale rollback with an older persistWriteSeq must NOT delete Bob's persisted session.
	engRace.dpapiMu.Lock()
	bobWriteSeq := engRace.persistWriteSeq
	engRace.dpapiMu.Unlock()
	engRace.rollbackOwnedSessionWrite(dpapiRace, bobWriteSeq-1)
	if rec, err := dpapiRace.Load(); err != nil || rec.Username != "bob" {
		t.Fatalf("stale rollbackOwnedSessionWrite deleted Bob's session: rec=%+v err=%v", rec, err)
	}

	// 6. Failed DPAPI save on a new Login(remember=true) must remove the older persisted session so restart cannot resurrect Bob.
	failSave.Store(true)
	if err := engRace.Login(t.Context(), "charlie", "pw", true); err != nil {
		t.Fatalf("Login(charlie) session-only fallback failed: %v", err)
	}
	if st := engRace.Snapshot(); !st.Authenticated || st.Username != "charlie" || st.RememberSession || st.PersistWarning == "" {
		t.Fatalf("expected charlie in session-only mode with PersistWarning, got %+v", st)
	}
	if _, err := dpapiRace.Load(); !os.IsNotExist(err) {
		t.Fatalf("failed DPAPI save for charlie left previous bob session on disk: load err=%v", err)
	}
}

func TestGuiWindowsParityV2DPAPIDeletionFailureRevocationAndFailClosed(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			var body struct {
				Username string `json:"username"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            true,
				"authenticated": true,
				"token":         "tok-" + body.Username,
				"csrf":          "csrf-" + body.Username,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/logout":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodGet && r.URL.Path == "/api/auth/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authenticated": true,
				"username":      "alice",
				"token":         "tok-alice",
				"csrf":          "csrf-alice",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	pin := serverCertPin(srv)
	var failProtect, failRemove, failWrite atomic.Bool
	storePath := filepath.Join(t.TempDir(), "lock-session.dpapi")
	makeStore := func() *dpapiSessionStore {
		return &dpapiSessionStore{
			path: storePath,
			protect: func(b []byte) ([]byte, error) {
				if failProtect.Load() {
					return nil, errors.New("simulated DPAPI protect failure")
				}
				return append([]byte(nil), b...), nil
			},
			unprotect: func(b []byte) ([]byte, error) { return append([]byte(nil), b...), nil },
			remove: func(p string) error {
				if failRemove.Load() {
					return errors.New("simulated Windows file lock")
				}
				return os.Remove(p)
			},
			writeFile: func(p string, data []byte, perm os.FileMode) error {
				if failWrite.Load() {
					return errors.New("simulated read-only filesystem")
				}
				return os.WriteFile(p, data, perm)
			},
		}
	}

	// 1. Logout with failing os.Remove must return error, record .revoked marker, and prevent restart restore.
	eng1 := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, makeStore(), nil)
	defer eng1.Close()
	if err := eng1.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatal(err)
	}
	if err := eng1.Login(t.Context(), "alice", "pw", true); err != nil {
		t.Fatal(err)
	}
	failRemove.Store(true)
	if err := eng1.Logout(t.Context()); err == nil {
		t.Fatal("Logout must return non-nil error when DPAPI session file removal fails")
	}
	if _, statErr := os.Stat(storePath + ".revoked"); statErr != nil {
		t.Fatalf("expected .revoked marker after locked deletion, stat err=%v", statErr)
	}

	// Simulate app restart while file lock persists: RestoreSavedSession MUST refuse to restore Alice.
	eng2 := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, makeStore(), nil)
	defer eng2.Close()
	if err := eng2.RestoreSavedSession(t.Context()); !errors.Is(err, errDPAPISessionRevoked) {
		t.Fatalf("RestoreSavedSession should fail with errDPAPISessionRevoked, got %v", err)
	}
	if st := eng2.Snapshot(); st.Authenticated {
		t.Fatalf("revoked DPAPI session was restored across restart: %+v", st)
	}

	// 2. Once lock clears, deferred cleanup removes both session file and .revoked marker.
	failRemove.Store(false)
	eng3 := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, makeStore(), nil)
	defer eng3.Close()
	_ = eng3.RestoreSavedSession(t.Context())
	if _, err := os.Stat(storePath); !os.IsNotExist(err) {
		t.Fatalf("expected deferred cleanup to delete %s, err=%v", storePath, err)
	}
	if _, err := os.Stat(storePath + ".revoked"); !os.IsNotExist(err) {
		t.Fatalf("expected deferred cleanup to delete .revoked marker, err=%v", err)
	}

	// 3. Failed Login(remember=true) with protect+remove failure writes .revoked so restart cannot restore Alice.
	if err := eng3.ConfigureOperatorEndpoint(srv.URL, "pin", pin, true); err != nil {
		t.Fatal(err)
	}
	if err := eng3.Login(t.Context(), "alice", "pw", true); err != nil {
		t.Fatal(err)
	}
	failProtect.Store(true)
	failRemove.Store(true)
	if err := eng3.Login(t.Context(), "bob", "pw", true); err != nil {
		t.Fatalf("expected session-only login when .revoked marker succeeds, got %v", err)
	}
	eng4 := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, makeStore(), nil)
	defer eng4.Close()
	if err := eng4.RestoreSavedSession(t.Context()); !errors.Is(err, errDPAPISessionRevoked) {
		t.Fatalf("expected .revoked to block restoring Alice after Bob's failed save, got %v", err)
	}

	// 4. When protect, remove, AND writeFile all fail while an unrevoked session file exists, Login MUST fail closed.
	failProtect.Store(false)
	failRemove.Store(false)
	failWrite.Store(false)
	if err := eng3.Login(t.Context(), "alice", "pw", true); err != nil {
		t.Fatal(err)
	}
	failProtect.Store(true)
	failRemove.Store(true)
	failWrite.Store(true)
	if err := eng3.Login(t.Context(), "charlie", "pw", true); !errors.Is(err, errDPAPIUnrevokedResidue) {
		t.Fatalf("expected fail-closed errDPAPIUnrevokedResidue when old session cannot be deleted or revoked, got %v", err)
	}

	// 5. ForgetSavedLogin must return non-nil error when remove fails on session or trust file.
	failProtect.Store(false)
	failWrite.Store(false)
	if err := eng3.ForgetSavedLogin(t.Context()); err == nil {
		t.Fatal("ForgetSavedLogin must return error when DPAPI file removal fails")
	}

	// 6. Revocation marker stat failures (access denied & generic I/O error) must fail closed on both Load and LoadTrust.
	failRemove.Store(false)
	cleanStore := makeStore()
	if err := cleanStore.Save(dpapiSessionRecord{BaseURL: srv.URL, Username: "alice", SessionToken: "tok-alice", CSRFToken: "csrf-alice", Remember: true}); err != nil {
		t.Fatal(err)
	}
	if err := cleanStore.SaveTrust(dpapiTrustRecord{BaseURL: srv.URL, TLSPin: pin, TrustedPins: map[string]string{strings.ToLower(srv.URL): pin}}); err != nil {
		t.Fatal(err)
	}
	for _, statErr := range []error{os.ErrPermission, errors.New("simulated filesystem I/O error")} {
		badStatStore := makeStore()
		injectedErr := statErr
		badStatStore.statFile = func(p string) (os.FileInfo, error) {
			if strings.HasSuffix(p, ".revoked") {
				return nil, injectedErr
			}
			return os.Stat(p)
		}
		if _, err := badStatStore.Load(); !errors.Is(err, errDPAPISessionRevoked) {
			t.Fatalf("Load() must fail closed on marker stat error %v, got %v", injectedErr, err)
		}
		if _, err := badStatStore.LoadTrust(); !errors.Is(err, errDPAPISessionRevoked) {
			t.Fatalf("LoadTrust() must fail closed on trust marker stat error %v, got %v", injectedErr, err)
		}
		engStat := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, badStatStore, nil)
		if err := engStat.RestoreSavedSession(t.Context()); !errors.Is(err, errDPAPISessionRevoked) {
			engStat.Close()
			t.Fatalf("RestoreSavedSession() must fail closed on marker stat error %v, got %v", injectedErr, err)
		}
		if engStat.Snapshot().Authenticated {
			engStat.Close()
			t.Fatalf("RestoreSavedSession() authenticated despite marker stat error %v", injectedErr)
		}
		engStat.Close()
	}
}

func TestGuiWindowsParityV2RenderDevicesViewsNilTopologyHostAndFleetCountDigest(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-fleet", "csrf": "csrf-fleet"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	var collectLabels func(objs []fyne.CanvasObject) []string
	collectLabels = func(objs []fyne.CanvasObject) []string {
		var out []string
		for _, obj := range objs {
			switch v := obj.(type) {
			case *widget.Label:
				out = append(out, v.Text)
			case *fyne.Container:
				out = append(out, collectLabels(v.Objects)...)
			}
		}
		return out
	}

	now := time.Now().UTC()
	st := desktopCommsState{
		Authenticated: true,
		Agents: []agentlink.ConnectionStatus{
			{
				AgentID:           "agent-nil-host",
				ProcessGeneration: "gen-nil-1",
				LastSeen:          now,
				Topology: &agentlink.TopologySnapshot{
					Host:    nil,
					Readers: []agentlink.ReaderFact{{ReaderName: "Reader 0"}},
				},
			},
			{
				AgentID:           "agent-with-host",
				ProcessGeneration: "gen-host-1",
				LastSeen:          now,
				Topology: &agentlink.TopologySnapshot{
					Host: &agentlink.AgentHostFact{
						Hostname:     "host-b",
						Platform:     "linux",
						Architecture: "arm64",
						BuildVersion: "2.3.0",
					},
					Readers: []agentlink.ReaderFact{{ReaderName: "Reader B"}},
					Modems:  []agentlink.ModemFact{{EquipmentID: "modem-b"}},
				},
			},
			{
				AgentID:  "agent-offline-nil-topo",
				Topology: nil,
			},
		},
	}

	var labels1 []string
	doFyneUIAndWait(func() {
		ws.renderDevicesViews(st, nil, "")
		labels1 = collectLabels(ws.remoteFleetBox.Objects)
	})
	joined1 := strings.Join(labels1, "\n")
	if !strings.Contains(joined1, "agent-nil-host") || !strings.Contains(joined1, "读卡器:1") {
		t.Fatalf("expected nil-Host agent with 1 reader to render without panic, got:\n%s", joined1)
	}
	if !strings.Contains(joined1, "agent-with-host (host-b)") || !strings.Contains(joined1, "linux/arm64") {
		t.Fatalf("expected full-Host agent to render cleanly, got:\n%s", joined1)
	}
	if !strings.Contains(joined1, "agent-offline-nil-topo") {
		t.Fatalf("expected nil-Topology offline agent to render cleanly, got:\n%s", joined1)
	}

	// Mutating only Topology.Readers count on the nil-Host agent MUST invalidate the digest and re-render.
	st2 := st
	st2.Agents = append([]agentlink.ConnectionStatus(nil), st.Agents...)
	st2.Agents[0].Topology = &agentlink.TopologySnapshot{
		Host: nil,
		Readers: []agentlink.ReaderFact{
			{ReaderName: "Reader 0"},
			{ReaderName: "Reader 1"},
		},
		Modems: []agentlink.ModemFact{{EquipmentID: "modem-nil-1"}},
	}

	var labels2 []string
	doFyneUIAndWait(func() {
		ws.renderDevicesViews(st2, nil, "")
		labels2 = collectLabels(ws.remoteFleetBox.Objects)
	})
	joined2 := strings.Join(labels2, "\n")
	if !strings.Contains(joined2, "读卡器:2 · Modem:1") {
		t.Fatalf("expected digest invalidation when Topology reader/modem counts change on nil-Host agent, got:\n%s", joined2)
	}
}

func TestGuiWindowsParityV2InitialDeltaBackfillDoesNotInflateUnreadSMSAndWindowMinWidthBounded(t *testing.T) {
	baseAt := time.Now().UTC().Truncate(time.Second)

	var mu sync.Mutex
	msgCalls := 0
	failFirstDelta := true
	includeOutageLiveMsg := false
	includePostSeedLiveMsg := false
	firstDeltaFailedCh := make(chan struct{})
	var firstDeltaFailOnce sync.Once

	histMsgs := []providermessages.Record{
		{
			Event: providermessages.Event{
				EventID:    "msg-ws-1",
				LineID:     "line-1",
				Kind:       providermessages.KindReceived,
				Sender:     "+447700900101",
				Body:       "Recent WS message in initial snapshot",
				ObservedAt: baseAt.Add(-2 * time.Minute),
			},
			Transport:  "vowifi",
			ReceivedAt: baseAt.Add(-2 * time.Minute),
		},
		{
			Event: providermessages.Event{
				EventID:    "msg-hist-2",
				LineID:     "line-1",
				Kind:       providermessages.KindReceived,
				Sender:     "#HSBCsecureVerificationSenderLongName",
				Body:       "Your very long historical verification message body that should never force window min width past 768px in Fyne desktop layout 123456",
				ObservedAt: baseAt.Add(-10 * time.Minute),
			},
			Transport:  "vowifi",
			ReceivedAt: baseAt.Add(-10 * time.Minute),
		},
		{
			Event: providermessages.Event{
				EventID:    "msg-hist-3",
				LineID:     "line-1",
				Kind:       providermessages.KindReceived,
				Sender:     "+8613800138000",
				Body:       "Second historical message returned only by /v1/messages?limit=100",
				ObservedAt: baseAt.Add(-20 * time.Minute),
			},
			Transport:  "vowifi",
			ReceivedAt: baseAt.Add(-20 * time.Minute),
		},
	}
	longCallEnd := baseAt.Add(-5 * time.Minute)
	longCalls := []callhistory.Record{
		{
			ID:        "call-hist-1",
			CallID:    "sip-call-1",
			LineID:    "line-1",
			Direction: "in",
			Peer:      "sip:07578849127@uk.pri.o2.com;user=phone",
			Status:    "missed",
			StartedAt: longCallEnd.Add(-17 * time.Second),
			EndedAt:   &longCallEnd,
		},
	}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-seed", "csrf": "csrf-seed"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			// Initial WS snapshot embeds only the 1 newest message (matching production Core).
			snap := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            baseAt,
				Catalog: linecatalog.Snapshot{
					Lines: []linecatalog.Line{{ID: "line-1", Name: "Gg8154", CardID: "8944110000000008908", Enabled: true}},
				},
				Messages: []providermessages.Record{histMsgs[0]},
			}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages":
			mu.Lock()
			msgCalls++
			shouldFail := failFirstDelta && msgCalls == 1
			addOutage := includeOutageLiveMsg
			addPost := includePostSeedLiveMsg
			mu.Unlock()
			if shouldFail {
				firstDeltaFailOnce.Do(func() { close(firstDeltaFailedCh) })
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "transient outage"})
				return
			}
			msgs := append([]providermessages.Record(nil), histMsgs...)
			if addOutage {
				msgs = append([]providermessages.Record{{
					Event: providermessages.Event{
						EventID:    "msg-live-during-outage",
						LineID:     "line-1",
						Kind:       providermessages.KindReceived,
						Sender:     "+447700900888",
						Body:       "New SMS arrived while first HTTP delta failed",
						ObservedAt: baseAt.Add(2 * time.Second),
					},
					Transport:  "vowifi",
					ReceivedAt: baseAt.Add(2 * time.Second),
				}}, msgs...)
			}
			if addPost {
				msgs = append([]providermessages.Record{{
					Event: providermessages.Event{
						EventID:    "msg-live-after-seed",
						LineID:     "line-1",
						Kind:       providermessages.KindReceived,
						Sender:     "+447700900999",
						Body:       "Genuinely new SMS after baseline backfill",
						ObservedAt: baseAt.Add(5 * time.Second),
					},
					Transport:  "vowifi",
					ReceivedAt: baseAt.Add(5 * time.Second),
				}}, msgs...)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": msgs})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/calls":
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": longCalls})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	if err := ws.comms.Login(t.Context(), "fanli", "secret", false); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	// Wait for WS snapshot to seed baseline AND for the initial background delta GET /v1/messages to fail with 503.
	select {
	case <-firstDeltaFailedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("initial delta GET /v1/messages did not run")
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := ws.comms.Snapshot(); st.WSState == "connected" && st.LastRefreshErr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Now a genuinely new SMS arrives AFTER baseAt while the initial delta still hasn't succeeded.
	// The next successful GET /v1/messages returns BOTH historical records (<= baseAt) AND the live record (> baseAt).
	mu.Lock()
	includeOutageLiveMsg = true
	mu.Unlock()
	if err := ws.comms.RefreshNow(t.Context()); err != nil {
		t.Fatalf("second RefreshNow failed: %v", err)
	}

	// Historical messages (msg-hist-2, msg-hist-3) MUST NOT inflate unread counts,
	// while msg-live-during-outage (> baseAt) MUST still increment UnreadSMSCount to 1 and record in attentionStore!
	st1 := ws.comms.Snapshot()
	if len(st1.Messages) != 4 {
		t.Fatalf("expected 4 messages after recovery delta backfill, got %d", len(st1.Messages))
	}
	if st1.UnreadSMSCount != 1 {
		t.Fatalf("expected UnreadSMSCount=1 (only post-baseline live SMS, zero historical inflation), got %d", st1.UnreadSMSCount)
	}
	attSMS, _, _ := ws.getAttentionStore().Counts()
	if attSMS != 1 {
		t.Fatalf("expected attentionStore unread SMS=1 (only post-baseline live SMS), got %d", attSMS)
	}

	// A subsequent live incoming SMS after seededDeltaMessages=true MUST increment UnreadSMSCount to 2.
	mu.Lock()
	includePostSeedLiveMsg = true
	mu.Unlock()
	if err := ws.comms.RefreshNow(t.Context()); err != nil {
		t.Fatalf("post-seed RefreshNow failed: %v", err)
	}
	if got := ws.comms.Snapshot().UnreadSMSCount; got != 2 {
		t.Fatalf("new incoming SMS after baseline backfill: UnreadSMSCount = %d, want 2", got)
	}

	// Render full workspace with long SIP URIs & long SMS previews and verify window MinSize.Width stays <= 768px and backspace glyph is fixed.
	var minW float32
	var foundBackspace, foundBrokenGlyph bool
	var walkBtns func(obj fyne.CanvasObject)
	walkBtns = func(obj fyne.CanvasObject) {
		if obj == nil {
			return
		}
		switch v := obj.(type) {
		case *widget.Button:
			if v.Text == "退格" {
				foundBackspace = true
			}
			if strings.Contains(v.Text, "⌫") {
				foundBrokenGlyph = true
			}
		case *fyne.Container:
			for _, child := range v.Objects {
				walkBtns(child)
			}
		}
	}
	doFyneUIAndWait(func() {
		ws.renderNow()
		minW = window.Content().MinSize().Width
		walkBtns(ws.commsTab.Content)
		if split, ok := ws.commsTab.Content.(*container.Split); ok {
			if sc, ok := split.Leading.(*container.Scroll); ok {
				walkBtns(sc.Content)
			}
			if sc, ok := split.Trailing.(*container.Scroll); ok {
				walkBtns(sc.Content)
			}
		}
	})
	if minW > 768 {
		t.Fatalf("workspace MinSize().Width = %.1f > 768px (would explode window width after login)", minW)
	}
	if !foundBackspace || foundBrokenGlyph {
		t.Fatalf("dialpad backspace check failed: foundBackspace=%t foundBrokenGlyph=%t", foundBackspace, foundBrokenGlyph)
	}
	if got := compactPeerForDisplay("sip:07578849127@uk.pri.o2.com;user=phone"); got != "07578849127" {
		t.Fatalf("compactPeerForDisplay(sip) = %q, want 07578849127", got)
	}

	// Verify M1: initial WS snapshot omitting `messages` (omitempty empty inbox) still establishes
	// messageBaselineAt from snap.At so an initial 503 followed by recovery delta classifies
	// historical records (<= baseAt) as backfill and post-snapshot live records (> baseAt) as unread.
	var omitMu sync.Mutex
	omitMsgCalls := 0
	omitFirstFailed := make(chan struct{})
	var omitFailOnce sync.Once
	omitSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-omit", "csrf": "csrf-omit"})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			// Explicitly omit Messages (`Messages: nil` -> omitted in JSON due to omitempty).
			snap := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            baseAt,
			}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages":
			omitMu.Lock()
			omitMsgCalls++
			callNum := omitMsgCalls
			omitMu.Unlock()
			if callNum == 1 {
				omitFailOnce.Do(func() { close(omitFirstFailed) })
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "transient outage"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"messages": []providermessages.Record{
					{
						Event: providermessages.Event{
							EventID:    "omit-live-1",
							LineID:     "line-1",
							Kind:       providermessages.KindReceived,
							Sender:     "+447700900777",
							Body:       "Arrived after empty-snapshot baseline",
							ObservedAt: baseAt.Add(3 * time.Second),
						},
						Transport:  "vowifi",
						ReceivedAt: baseAt.Add(3 * time.Second),
					},
					{
						Event: providermessages.Event{
							EventID:    "omit-hist-1",
							LineID:     "line-1",
							Kind:       providermessages.KindReceived,
							Sender:     "+447700900666",
							Body:       "Older historical SMS before snapshot",
							ObservedAt: baseAt.Add(-3 * time.Minute),
						},
						Transport:  "vowifi",
						ReceivedAt: baseAt.Add(-3 * time.Minute),
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer omitSrv.Close()

	omitDPAPI := &dpapiSessionStore{
		path:      filepath.Join(t.TempDir(), "omit-session.dpapi"),
		protect:   protectUserDPAPI,
		unprotect: unprotectUserDPAPI,
	}
	omitEng := newDesktopCommsEngine(t.Context(), config{}, nil, &testHeadlessAudioFactory{}, omitDPAPI, nil)
	defer omitEng.Close()
	if err := omitEng.ConfigureOperatorEndpoint(omitSrv.URL, "pin", serverCertPin(omitSrv), true); err != nil {
		t.Fatal(err)
	}
	if err := omitEng.Login(t.Context(), "fanli", "secret", false); err != nil {
		t.Fatal(err)
	}
	select {
	case <-omitFirstFailed:
	case <-time.After(3 * time.Second):
		t.Fatal("omit-messages initial delta GET /v1/messages did not run")
	}
	waitUntil := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitUntil) {
		if st := omitEng.Snapshot(); st.WSState == "connected" && st.LastRefreshErr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := omitEng.RefreshNow(t.Context()); err != nil {
		t.Fatalf("omit-messages recovery RefreshNow failed: %v", err)
	}
	omitSt := omitEng.Snapshot()
	if len(omitSt.Messages) != 2 {
		t.Fatalf("omit-messages expected 2 merged messages, got %d", len(omitSt.Messages))
	}
	if omitSt.UnreadSMSCount != 1 {
		t.Fatalf("omit-messages expected UnreadSMSCount=1 (post-snapshot live SMS only), got %d", omitSt.UnreadSMSCount)
	}
}
