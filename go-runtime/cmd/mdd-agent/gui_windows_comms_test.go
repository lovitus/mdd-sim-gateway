//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
	"github.com/coder/websocket"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/mediaauth"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providercontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

type testHeadlessAudioDevice struct {
	mu           sync.Mutex
	onCapture    func([]byte)
	onPlayback   func([]byte) int
	stopPlayback chan struct{}
	stopped      bool
}

func newTestHeadlessAudioDevice() *testHeadlessAudioDevice {
	return &testHeadlessAudioDevice{stopPlayback: make(chan struct{})}
}

func (d *testHeadlessAudioDevice) Start(onCapture func([]byte), onPlayback func([]byte) int) error {
	d.mu.Lock()
	d.onCapture = onCapture
	d.onPlayback = onPlayback
	d.mu.Unlock()

	// Continuously feed non-320-byte WASAPI-style capture chunks (160B = 80 samples,
	// 640B = 320 samples) and pull playback frames so desktopmedia canary passes.
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		playBuf := make([]byte, desktopmedia.FrameBytes)
		chunk80 := bytes.Repeat([]byte{0x22, 0x08}, 80)   // 160 bytes
		chunk320 := bytes.Repeat([]byte{0x33, 0x09}, 320) // 640 bytes
		step := 0
		for {
			select {
			case <-d.stopPlayback:
				return
			case <-ticker.C:
				if onPlayback != nil {
					onPlayback(playBuf)
				}
				if onCapture != nil {
					if step%2 == 0 {
						onCapture(chunk80)
					} else {
						onCapture(chunk320)
					}
					step++
				}
			}
		}
	}()
	return nil
}

func (d *testHeadlessAudioDevice) Stop() error {
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.stopPlayback)
	}
	d.mu.Unlock()
	return nil
}

func (d *testHeadlessAudioDevice) Close() error {
	return d.Stop()
}

type testHeadlessAudioFactory struct {
	mu       sync.Mutex
	devices  []*testHeadlessAudioDevice
	playback []AudioEndpoint
	capture  []AudioEndpoint
}

func (f *testHeadlessAudioFactory) ListEndpoints() ([]AudioEndpoint, []AudioEndpoint, error) {
	return f.playback, f.capture, nil
}

func (f *testHeadlessAudioFactory) OpenDuplex(_, _ string) (desktopmedia.AudioDevice, error) {
	dev := newTestHeadlessAudioDevice()
	f.mu.Lock()
	f.devices = append(f.devices, dev)
	f.mu.Unlock()
	return dev, nil
}

type testLocalPipeStub struct {
	mu               sync.Mutex
	status           localStatusResponse
	rescanCount      atomic.Int32
	reconcileCount   atomic.Int32
	releaseCalls     []string
	modeSwitches     []readerModeSwitchRequest
	esimProfiles     []agentlink.EUICCProfileFact
	esimNotifs       []agentlink.EUICCNotificationEntry
	esimArchiveCalls int
	esimRemoveCalls  int
	esimDeleteCalls  int
	callLeases       map[string]localCallLease
}

func (p *testLocalPipeStub) LocalStatus(context.Context) (localStatusResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.status, nil
}

func (p *testLocalPipeStub) Diagnostics(context.Context) (localDiagnosticsResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return localDiagnosticsResponse{
		Version:      localManagementVersion,
		BuildVersion: p.status.BuildVersion,
		Platform:     "windows",
		Logs:         []string{"service ready iccid=****0001"},
	}, nil
}

func (p *testLocalPipeStub) RescanReaders(context.Context) ([]localReaderStatus, error) {
	p.rescanCount.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status.Readers = append(p.status.Readers, localReaderStatus{
		ReaderName:   "ACS ACR122U 00 00",
		ATRPresent:   true,
		CardPresent:  true,
		CardID:       "8944100000000000001",
		SharingState: "identified",
	})
	return append([]localReaderStatus(nil), p.status.Readers...), nil
}

func (p *testLocalPipeStub) ReconcileDataGuard(context.Context) (localDataGuardStatus, error) {
	p.reconcileCount.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status.DataGuard.WFPEnforced = true
	p.status.DataGuard.QuarantineActive = true
	p.status.DataGuard.LastError = ""
	return p.status.DataGuard, nil
}

func (p *testLocalPipeStub) ReleaseRawMode(_ context.Context, equipmentID, _ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.status.PipeCapabilities.HardwareControl {
		return errors.New("本地释放被拒绝（需要管理员权限或 -confirm-hardware-control 授权）")
	}
	p.releaseCalls = append(p.releaseCalls, equipmentID)
	return nil
}

func (p *testLocalPipeStub) SetReaderMode(_ context.Context, req readerModeSwitchRequest) (readerModeSwitchResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.modeSwitches = append(p.modeSwitches, req)
	for i := range p.status.Readers {
		if p.status.Readers[i].ReaderName == req.ReaderName {
			p.status.Readers[i].SharingMode = req.Mode
			p.status.Readers[i].OwnershipGeneration++
			if req.Mode == readerModeLocal {
				p.status.Readers[i].SharingState = "local_owned"
			} else {
				p.status.Readers[i].SharingState = "identified"
			}
			return readerModeSwitchResponse{
				OK:                  true,
				ReaderName:          req.ReaderName,
				SharingMode:         req.Mode,
				OwnershipGeneration: p.status.Readers[i].OwnershipGeneration,
				SessionGeneration:   p.status.Readers[i].SessionGeneration,
				Readers:             append([]localReaderStatus(nil), p.status.Readers...),
			}, nil
		}
	}
	return readerModeSwitchResponse{OK: true, ReaderName: req.ReaderName, SharingMode: req.Mode, OwnershipGeneration: 2}, nil
}

func (p *testLocalPipeStub) ReadSIMIdentity(_ context.Context, req localSIMIdentityRequest) (agentsim.LocalSIMIdentity, error) {
	return agentsim.LocalSIMIdentity{
		ReaderName:        req.ReaderName,
		SessionGeneration: req.SessionGeneration,
		ICCID:             "8944100000000000001",
		IMSI:              "234300000000001",
		MCC:               "234",
		MNC:               "30",
	}, nil
}

func (p *testLocalPipeStub) RunSIMAKA(_ context.Context, _ localSIMAKARequest) (localSIMAKAResponse, error) {
	return localSIMAKAResponse{OK: true, SW1: 0x90, SW2: 0x00}, nil
}

func (p *testLocalPipeStub) VerifySIMPIN(_ context.Context, req localSIMPINVerifyRequest) (agentlink.SIMPINResponse, error) {
	return agentlink.SIMPINResponse{
		OperationID:          req.OperationID,
		ReaderName:           req.ReaderName,
		CardID:               req.CardID,
		SIMSessionGeneration: req.SessionGeneration,
		State:                "ready",
	}, nil
}

func (p *testLocalPipeStub) UpdateCallLease(_ context.Context, req localCallLeaseRequest) (localCallLease, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.callLeases == nil {
		p.callLeases = make(map[string]localCallLease)
	}
	switch req.Action {
	case "acquire":
		if existing, ok := p.callLeases[req.ReaderName]; ok && (existing.State == "active" || existing.State == "uncertain") {
			return existing, false, errLocalCallLeaseConflict
		}
		l := localCallLease{ReaderName: req.ReaderName, ICCID: req.ICCID, OperationID: req.OperationID, State: "active"}
		p.callLeases[req.ReaderName] = l
		return l, true, nil
	case "mark_uncertain":
		l, ok := p.callLeases[req.ReaderName]
		if !ok {
			return localCallLease{}, false, errLocalCallLeaseNotFound
		}
		l.State = "uncertain"
		p.callLeases[req.ReaderName] = l
		return l, true, nil
	case "confirm_ended":
		l, ok := p.callLeases[req.ReaderName]
		if !ok {
			return localCallLease{}, false, nil
		}
		if strings.TrimSpace(req.OperationID) == "" || l.OperationID != strings.TrimSpace(req.OperationID) {
			return localCallLease{}, false, errLocalCallLeaseConflict
		}
		delete(p.callLeases, req.ReaderName)
		return localCallLease{}, false, nil
	case "release":
		l, ok := p.callLeases[req.ReaderName]
		if !ok {
			return localCallLease{}, false, nil
		}
		if l.State == "uncertain" {
			return localCallLease{}, false, errLocalCallLeaseConflict
		}
		delete(p.callLeases, req.ReaderName)
		return localCallLease{}, false, nil
	case "reconcile_clear":
		delete(p.callLeases, req.ReaderName)
		return localCallLease{}, false, nil
	default:
		l, ok := p.callLeases[req.ReaderName]
		return l, ok, nil
	}
}

func (p *testLocalPipeStub) ESIMInventory(_ context.Context, req localESIMInventoryRequest) (localESIMInventoryResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return localESIMInventoryResponse{
		OK:                  true,
		ReaderName:          req.ReaderName,
		SessionGeneration:   firstNonEmpty(req.SessionGeneration, "gen-1-o2"),
		OwnershipGeneration: req.OwnershipGeneration,
		EUICC: &agentlink.EUICCFact{
			EID:      firstNonEmpty(req.EID, "89049032005008882600000000000001"),
			Profiles: append([]agentlink.EUICCProfileFact(nil), p.esimProfiles...),
		},
	}, nil
}

func (p *testLocalPipeStub) ESIMProfileMutate(_ context.Context, req localESIMProfileMutateRequest) (agentlink.EUICCProfileResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.Action == agentlink.EUICCProfileDelete {
		return agentlink.EUICCProfileResponse{}, &coreAPIError{Status: 400, Code: "profile_delete_requires_retention_workflow"}
	}
	return agentlink.EUICCProfileResponse{
		OperationID: req.OperationID,
		EID:         req.EID,
		ICCID:       req.ICCID,
		Action:      req.Action,
		Outcome:     agentlink.EUICCProfileRefreshPending,
		Changed:     true,
		Inventory: &agentlink.EUICCFact{
			EID:      req.EID,
			Profiles: append([]agentlink.EUICCProfileFact(nil), p.esimProfiles...),
		},
	}, nil
}

func (p *testLocalPipeStub) DeleteESIMProfile(_ context.Context, req localESIMDeleteRequest) (localESIMDeleteResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.esimDeleteCalls++
	p.esimArchiveCalls++
	var kept []agentlink.EUICCProfileFact
	for _, prof := range p.esimProfiles {
		if prof.ICCID != req.ICCID {
			kept = append(kept, prof)
		}
	}
	p.esimProfiles = kept
	entry := agentlink.EUICCNotificationEntry{
		SequenceNumber: 42,
		Event:          "delete",
		Address:        "smdp.example.invalid",
		ICCID:          req.ICCID,
	}
	p.esimNotifs = append(p.esimNotifs, entry)
	payload := []byte("signed-delete-notification-42")
	sum := sha256.Sum256(payload)
	arch := localESIMNotificationArchive{
		EID:               req.EID,
		Entry:             entry,
		PayloadB64:        base64.StdEncoding.EncodeToString(payload),
		SHA256:            hex.EncodeToString(sum[:]),
		RetainPermanently: true,
		RetainedOnCard:    true,
		CreatedAt:         time.Now().UTC(),
	}
	return localESIMDeleteResponse{
		OK: true,
		Operation: localESIMDeletionRecord{
			OperationID:   req.OperationID,
			ReaderName:    req.ReaderName,
			EID:           req.EID,
			ICCID:         req.ICCID,
			State:         "deleted",
			Code:          "card_delete_and_archived",
			Notifications: []int64{42},
		},
		Archives: []localESIMNotificationArchive{arch},
	}, nil
}

func (p *testLocalPipeStub) ListESIMDeletions(_ context.Context) (localESIMDeletionsResponse, error) {
	return localESIMDeletionsResponse{OK: true}, nil
}

func (p *testLocalPipeStub) ESIMNotifications(_ context.Context, req localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch req.Action {
	case agentlink.EUICCNotificationArchive:
		p.esimArchiveCalls++
	case agentlink.EUICCNotificationRemove:
		p.esimRemoveCalls++
	}
	return agentlink.EUICCNotificationResponse{
		OperationID:  req.OperationID,
		EID:          req.EID,
		Acknowledged: req.Action == agentlink.EUICCNotificationReplay,
		Payload:      []byte("signed-delete-notification-42"),
		Entries:      append([]agentlink.EUICCNotificationEntry(nil), p.esimNotifs...),
	}, nil
}

func (p *testLocalPipeStub) ESIMDownload(_ context.Context, req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
	return agentlink.EUICCDownloadResponse{
		OperationID: req.OperationID,
		EID:         req.EID,
		Action:      req.Action,
		Job:         &agentlink.EUICCDownloadJob{State: agentlink.EUICCDownloadCompleted},
	}, nil
}

func serverCertPin(srv *httptest.Server) string {
	sum := sha256.Sum256(srv.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

func doFyneUIAndWait(fn func()) {
	fyne.DoAndWait(func() {
		fyneTestUIMu.Lock()
		defer fyneTestUIMu.Unlock()
		fn()
	})
}

func newTestWindowsWorkspace(t *testing.T, srv *httptest.Server, audio AudioDeviceFactory, pipe localOpsPipeClient) (*guiController, *windowsDesktopWorkspace, fyne.Window, func()) {
	t.Helper()
	application := test.NewApp()
	return newTestWindowsWorkspaceOnApp(t, application, true, srv, audio, pipe)
}

func newTestWindowsWorkspaceOnApp(t *testing.T, application fyne.App, ownsApp bool, srv *httptest.Server, audio AudioDeviceFactory, pipe localOpsPipeClient) (*guiController, *windowsDesktopWorkspace, fyne.Window, func()) {
	t.Helper()
	t.Setenv("APPDATA", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	window := application.NewWindow("MDD Agent")

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings.Agent.ServerURL = strings.Replace(srv.URL, "https://", "wss://", 1) + "/v1/agent/ws"
	settings.Agent.TLSMode = "pin"
	settings.Agent.TLSFingerprint = serverCertPin(srv)

	ctx, cancel := context.WithCancel(t.Context())
	ctrl := &guiController{
		app:      application,
		ctx:      ctx,
		window:   window,
		settings: settings,
		refresh:  make(chan struct{}, 1),
	}
	doFyneUIAndWait(func() {
		window.SetContent(ctrl.content())
	})

	ws, ok := ctrl.desktopHooks.(*windowsDesktopWorkspace)
	if !ok || ws == nil {
		t.Fatal("expected windowsDesktopWorkspace on Windows")
	}
	if audio != nil {
		ws.comms.mu.Lock()
		ws.comms.audioFactory = audio
		ws.comms.mu.Unlock()
	}
	if pipe != nil {
		ws.setLocalOps(pipe)
	}
	ws.comms.mu.Lock()
	ws.comms.dpapi = &dpapiSessionStore{
		path:      filepath.Join(t.TempDir(), "desktop-session.dpapi"),
		protect:   protectUserDPAPI,
		unprotect: unprotectUserDPAPI,
	}
	ws.comms.reconnectDelays = []time.Duration{25 * time.Millisecond, 50 * time.Millisecond}
	ws.comms.mu.Unlock()
	ws.setProxyPoolStore(newDPAPIProxyPoolStore(
		filepath.Join(t.TempDir(), "local-proxy-pool.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	))
	ws.mu.Lock()
	ws.esimStore = newDPAPIESIMStore(
		filepath.Join(t.TempDir(), "local-esim-store.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
	ws.localJournals = newDPAPILocalJournalsStore(
		filepath.Join(t.TempDir(), "local-comms-journal.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
	ws.attentionStore = newDPAPIAttentionStore(
		filepath.Join(t.TempDir(), "unread-attention.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
	)
	ws.notifyEngine = newDesktopNotifyEngine(
		filepath.Join(t.TempDir(), "local-notify.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
		func(_ context.Context, req clientnotify.DeliverRequest, _ clientnotify.DeliverOptions) clientnotify.DeliverResult {
			return clientnotify.DeliverResult{OK: true, Channel: req.Channel, Code: "ok"}
		},
		nil,
	)
	ws.mu.Unlock()
	doFyneUIAndWait(ws.renderNow)

	cleanup := func() {
		ws.onClosed()
		cancel()
		doFyneUIAndWait(func() {
			window.Close()
			if ownsApp {
				application.Quit()
			}
		})
	}
	return ctrl, ws, window, cleanup
}

func TestGuiWindowsCommsLayoutIncomingSMSDPAPIAnd4401(t *testing.T) {
	var wsLock sync.Mutex
	var wsConn *websocket.Conn
	var wsCtx context.Context
	var sawOrigin atomic.Bool
	var sawCookie atomic.Bool
	var wsConnects atomic.Int32

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "mdd_session", Value: "sess-win-1", Path: "/"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":            true,
				"authenticated": true,
				"token":         "sess-win-1",
				"csrf":          "csrf-win-1",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/api/auth/status":
			c, _ := r.Cookie("mdd_session")
			if c == nil || c.Value != "sess-win-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authenticated": true,
				"username":      "admin",
				"token":         "sess-win-1",
				"csrf":          "csrf-win-1",
			})
		case r.URL.Path == "/v1/browser/ws":
			wsConnects.Add(1)
			if strings.HasPrefix(r.Header.Get("Origin"), "https://") {
				sawOrigin.Store(true)
			}
			if c, err := r.Cookie("mdd_session"); err == nil && c.Value == "sess-win-1" {
				sawCookie.Store(true)
			}
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			wsLock.Lock()
			wsConn = sock
			wsCtx = r.Context()
			wsLock.Unlock()

			// Push initial snapshot (seeded message must NOT raise unread count).
			snap1 := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            time.Now().UTC(),
				Catalog: linecatalog.Snapshot{
					Lines: []linecatalog.Line{{ID: "line-1", Name: "UK Line", CardID: "8944100000000000001", Enabled: true}},
				},
				Messages: []providermessages.Record{{
					Event: providermessages.Event{
						EventID:    "msg-old-1",
						LineID:     "line-1",
						Kind:       providermessages.KindReceived,
						Sender:     "+447700900111",
						Body:       "Historical SMS",
						ObservedAt: time.Now().Add(-time.Minute).UTC(),
					},
					Transport: "vowifi",
				}},
			}
			raw1, _ := json.Marshal(snap1)
			_ = sock.Write(r.Context(), websocket.MessageText, raw1)
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": []providermessages.Record{}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/calls":
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": []callhistory.Record{}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": []coreDeviceProjection{}})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/lines/line-1/vowifi/status":
			_ = json.NewEncoder(w).Encode(vowifiipc.Snapshot{LineID: "line-1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	// Verify exact 6-tab Windows Android-parity layout (expanded from pre-parity 5 tabs
	// to include the unified 概览 Home overview tab and dual-source Local + Remote Core eSIM tab).
	var tabs *container.AppTabs
	doFyneUIAndWait(func() {
		for _, obj := range test.LaidOutObjects(window.Content()) {
			if found, ok := obj.(*container.AppTabs); ok {
				tabs = found
				break
			}
		}
	})
	if tabs == nil || len(tabs.Items) != 6 {
		t.Fatalf("Windows tab count = %v, want 6", tabs)
	}
	gotTitles := []string{tabs.Items[0].Text, tabs.Items[1].Text, tabs.Items[2].Text, tabs.Items[3].Text, tabs.Items[4].Text, tabs.Items[5].Text}
	wantTitles := []string{"概览", "通信", "eSIM", "设备与4G", "连接与服务", "诊断"}
	if !slices.Equal(gotTitles, wantTitles) {
		t.Fatalf("Windows tabs = %v, want %v", gotTitles, wantTitles)
	}

	// Login with DPAPI persistence enabled.
	if err := ws.comms.Login(t.Context(), "admin", "password", true); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && ws.comms.Snapshot().WSState != "connected" {
		time.Sleep(20 * time.Millisecond)
	}
	if ws.comms.Snapshot().WSState != "connected" {
		t.Fatalf("WSState = %q, want connected", ws.comms.Snapshot().WSState)
	}
	if !sawOrigin.Load() || !sawCookie.Load() {
		t.Fatalf("WS headers missing origin=%t cookie=%t", sawOrigin.Load(), sawCookie.Load())
	}

	// Verify real Windows DPAPI round-trip persisted and restores cleanly.
	rec, err := ws.comms.getDPAPI().Load()
	if err != nil || rec.SessionToken != "sess-win-1" || rec.CSRFToken != "csrf-win-1" {
		t.Fatalf("DPAPI round-trip failed: rec=%+v err=%v", rec, err)
	}

	// Historical SMS must not trigger unread count.
	if got := ws.comms.Snapshot().UnreadSMSCount; got != 0 {
		t.Fatalf("seeded historical SMS incremented unread count to %d", got)
	}

	// Push new incoming SMS over /v1/browser/ws -> must update unread badge <500ms.
	wsLock.Lock()
	sock := wsConn
	sctx := wsCtx
	wsLock.Unlock()
	snap2 := browserSnapshot{
		Type:          "browser.snapshot",
		SchemaVersion: 1,
		Sequence:      2,
		At:            time.Now().UTC(),
		Catalog: linecatalog.Snapshot{
			Lines: []linecatalog.Line{{ID: "line-1", Name: "UK Line", CardID: "8944100000000000001", Enabled: true}},
		},
		Messages: []providermessages.Record{{
			Event: providermessages.Event{
				EventID:    "msg-new-2",
				LineID:     "line-1",
				Kind:       providermessages.KindReceived,
				Sender:     "+447700900222",
				Body:       "OTP 987654",
				ObservedAt: time.Now().UTC(),
			},
			Transport: "vowifi",
		}},
	}
	raw2, _ := json.Marshal(snap2)
	pushAt := time.Now()
	if err := sock.Write(sctx, websocket.MessageText, raw2); err != nil {
		t.Fatalf("write snap2: %v", err)
	}
	for time.Since(pushAt) < 500*time.Millisecond {
		if ws.comms.Snapshot().UnreadSMSCount == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := ws.comms.Snapshot().UnreadSMSCount; got != 1 {
		t.Fatalf("incoming SMS unread count = %d, want 1 within 500ms", got)
	}

	// Close WS with 4401 -> must stop reconnecting, clear DPAPI/tokens, and show expiry banner.
	_ = sock.Close(browserAuthCloseCode, "expired")
	expireDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(expireDeadline) && !ws.comms.Snapshot().SessionExpired {
		time.Sleep(20 * time.Millisecond)
	}
	st := ws.comms.Snapshot()
	if !st.SessionExpired || st.Authenticated || st.StatusBanner != "Session expired — sign in again" {
		t.Fatalf("4401 did not expire cleanly: %+v", st)
	}
	time.Sleep(150 * time.Millisecond)
	if wsConnects.Load() != 1 {
		t.Fatalf("4401 triggered reconnect attempts: count=%d, want 1", wsConnects.Load())
	}
	if _, err := ws.comms.getDPAPI().Load(); err == nil {
		t.Fatal("DPAPI session file was not cleared on 4401 expiry")
	}
}

func TestGuiWindowsCommsVoWiFiAndCellularIncomingAnswerStreamAndHangup(t *testing.T) {
	for _, mode := range []string{"vowifi", "cellular"} {
		t.Run(mode, func(t *testing.T) {
			var sawCSRF atomic.Bool
			var sawAnswer atomic.Bool
			var sawHangup atomic.Bool
			var sawDeleteLease atomic.Bool
			var sawBadFrame atomic.Bool
			var frameCount atomic.Int32

			var srv *httptest.Server
			srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"ok": true, "authenticated": true, "token": "tok-" + mode, "csrf": "csrf-" + mode,
					})
				case r.URL.Path == "/v1/browser/ws":
					sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
					if err != nil {
						return
					}
					defer sock.CloseNow()
					snap := browserSnapshot{
						Type:          "browser.snapshot",
						SchemaVersion: 1,
						Sequence:      1,
						At:            time.Now().UTC(),
						Catalog: linecatalog.Snapshot{
							Lines: []linecatalog.Line{{ID: "line-1", Name: "Line 1", CardID: "8944100000000000001", Enabled: true}},
						},
					}
					if mode == "vowifi" {
						snap.Lines = []browserLineProjection{{
							LineID: "line-1",
							Operations: map[string]state.Readiness{
								"vowifi_call": {Ready: true},
							},
							Incoming: &vowifiipc.PendingIncomingCall{
								CallID: "inc-vowifi-1",
								Caller: "+447700900333",
							},
						}}
					} else {
						snap.Lines = []browserLineProjection{{
							LineID: "line-1",
							Operations: map[string]state.Readiness{
								"cellular_call": {Ready: true},
							},
						}}
						snap.CellularCalls = []cellularmedia.IncomingCallView{{
							CellularCallSource: callhistory.CellularCallSource{
								IncomingEventID:      "inc-cell-1",
								LineID:               "line-1",
								CardID:               "8944100000000000001",
								SIMSessionGeneration: "sim-gen-1",
								NativeCallIndex:      1,
								Occurrence:           1,
								State:                "ringing_in",
								Number:               "+447700900444",
							},
							Actionable: true,
						}}
					}
					raw, _ := json.Marshal(snap)
					_ = sock.Write(r.Context(), websocket.MessageText, raw)
					<-r.Context().Done()
				case r.Method == http.MethodPost && r.URL.Path == "/v1/media/leases",
					r.Method == http.MethodPost && r.URL.Path == "/v1/cellular/media/leases":
					if r.Header.Get("X-MDD-CSRF-Token") == "csrf-"+mode {
						sawCSRF.Store(true)
					}
					wsPath := "/api/browser-media/sess-1/ws"
					if mode == "cellular" {
						wsPath = "/api/cellular-browser-media/sess-1/ws"
					}
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(mediaLeaseResponse{
						SessionID: "sess-1",
						WSPath:    wsPath,
					})
				case r.URL.Path == "/api/browser-media/sess-1/ws",
					r.URL.Path == "/api/cellular-browser-media/sess-1/ws":
					sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
					if err != nil {
						return
					}
					defer sock.CloseNow()
					_, _, _ = sock.Read(r.Context()) // hello
					claimed, _ := json.Marshal(map[string]any{
						"type": "browser.media.claimed", "version": 1,
						"challenge": "c1", "resume_ticket": "rt1", "connection_epoch": 1,
					})
					started, _ := json.Marshal(map[string]any{
						"type": "browser.media.started", "version": 1, "purpose": "canary",
					})
					_ = sock.Write(r.Context(), websocket.MessageText, claimed)
					_ = sock.Write(r.Context(), websocket.MessageText, started)
					down := bytes.Repeat([]byte{0x12, 0x05}, desktopmedia.FrameSamples)
					_ = sock.Write(r.Context(), websocket.MessageBinary, down)
					_ = sock.Write(r.Context(), websocket.MessageBinary, down)
					readySent := false
					for {
						kind, data, err := sock.Read(r.Context())
						if err != nil {
							return
						}
						if kind == websocket.MessageBinary {
							if len(data) != desktopmedia.FrameBytes {
								sawBadFrame.Store(true)
								return
							}
							frameCount.Add(1)
							continue
						}
						var ev map[string]any
						if json.Unmarshal(data, &ev) == nil && ev["type"] == "browser.media.evidence" && !readySent {
							readySent = true
							readyMsg, _ := json.Marshal(map[string]any{"type": "browser.media.ready", "version": 1})
							_ = sock.Write(r.Context(), websocket.MessageText, readyMsg)
						}
					}
				case r.Method == http.MethodPost && (r.URL.Path == "/v1/lines/line-1/vowifi/calls/incoming/answer" || r.URL.Path == "/v1/lines/line-1/cellular/calls/answer"):
					if r.Header.Get("X-MDD-CSRF-Token") == "csrf-"+mode {
						sawCSRF.Store(true)
					}
					sawAnswer.Store(true)
					_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "code": "active"})
				case r.Method == http.MethodPost && (r.URL.Path == "/v1/lines/line-1/vowifi/calls/end" || r.URL.Path == "/v1/lines/line-1/cellular/calls/hangup"):
					sawHangup.Store(true)
					_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "code": "ended", "terminal_confirmed": true})
				case r.Method == http.MethodDelete && (r.URL.Path == "/v1/media/leases" || r.URL.Path == "/v1/cellular/media/leases"):
					var body map[string]string
					if json.NewDecoder(r.Body).Decode(&body) == nil && body["session_id"] == "sess-1" {
						sawDeleteLease.Store(true)
					}
					w.WriteHeader(http.StatusNoContent)
				case r.URL.Path == "/v1/messages":
					_ = json.NewEncoder(w).Encode(map[string]any{"messages": []providermessages.Record{}})
				case r.URL.Path == "/v1/calls":
					_ = json.NewEncoder(w).Encode(map[string]any{"calls": []callhistory.Record{}})
				case r.URL.Path == "/v1/devices":
					_ = json.NewEncoder(w).Encode(map[string]any{"devices": []coreDeviceProjection{}})
				case r.URL.Path == "/v1/lines/line-1/vowifi/status":
					_ = json.NewEncoder(w).Encode(vowifiipc.Snapshot{LineID: "line-1"})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
			defer cleanup()

			if err := ws.comms.Login(t.Context(), "admin", "password", false); err != nil {
				t.Fatalf("Login failed: %v", err)
			}
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && len(ws.comms.Snapshot().IncomingCalls) == 0 {
				time.Sleep(20 * time.Millisecond)
			}
			incoming := ws.comms.Snapshot().IncomingCalls
			if len(incoming) != 1 || incoming[0].Mode != mode {
				t.Fatalf("incoming calls = %+v, want 1 %s incoming call", incoming, mode)
			}

			if err := ws.comms.AnswerIncoming(t.Context(), incoming[0]); err != nil {
				t.Fatalf("AnswerIncoming failed: %v", err)
			}
			time.Sleep(80 * time.Millisecond)
			if !sawAnswer.Load() || !sawCSRF.Load() {
				t.Fatalf("missing answer=%t or csrf=%t", sawAnswer.Load(), sawCSRF.Load())
			}
			if sawBadFrame.Load() || frameCount.Load() == 0 {
				t.Fatalf("PCM stream violation: badFrame=%t frames=%d", sawBadFrame.Load(), frameCount.Load())
			}

			if err := ws.comms.Hangup(t.Context()); err != nil {
				t.Fatalf("Hangup failed: %v", err)
			}
			if !sawHangup.Load() || !sawDeleteLease.Load() {
				t.Fatalf("missing hangup=%t or deleteLease=%t", sawHangup.Load(), sawDeleteLease.Load())
			}
		})
	}
}

func TestGuiWindowsCommsDialReconcileTargetAndIdempotentSMS(t *testing.T) {
	if got, err := normalizeDialTarget("00 44 (800) 123-4567"); err != nil || got != "+448001234567" {
		t.Fatalf("normalizeDialTarget E.164 = %q err=%v", got, err)
	}
	if got, err := normalizeDialTarget("1234"); err != nil || got != "1234" {
		t.Fatalf("normalizeDialTarget service = %q err=%v", got, err)
	}
	if _, err := normalizeDialTarget("12;ATH"); err == nil {
		t.Fatal("normalizeDialTarget accepted invalid AT injection")
	}

	var dialAttempts atomic.Int32
	var statusReconciled atomic.Bool
	var callsReconciled atomic.Bool
	var smsAttempts atomic.Int32
	var smsOpIDs []string
	var smsMu sync.Mutex

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-3", "csrf": "csrf-3",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			snap := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            time.Now().UTC(),
				Catalog: linecatalog.Snapshot{
					Lines: []linecatalog.Line{{ID: "line-1", Name: "Line 1", CardID: "8944100000000000001", Enabled: true}},
				},
				Lines: []browserLineProjection{{
					LineID: "line-1",
					Operations: map[string]state.Readiness{
						"vowifi_call": {Ready: true},
						"vowifi_sms":  {Ready: true},
					},
				}},
			}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/v1/media/leases":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(mediaLeaseResponse{
				SessionID: "sess-rec-1",
				WSPath:    "/api/browser-media/sess-rec-1/ws",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/media/leases":
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/api/browser-media/sess-rec-1/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			_, _, _ = sock.Read(r.Context())
			claimed, _ := json.Marshal(map[string]any{"type": "browser.media.claimed", "version": 1, "challenge": "c1", "resume_ticket": "rt1", "connection_epoch": 1})
			started, _ := json.Marshal(map[string]any{"type": "browser.media.started", "version": 1, "purpose": "canary"})
			_ = sock.Write(r.Context(), websocket.MessageText, claimed)
			_ = sock.Write(r.Context(), websocket.MessageText, started)
			for {
				kind, _, err := sock.Read(r.Context())
				if err != nil {
					return
				}
				if kind == websocket.MessageText {
					ready, _ := json.Marshal(map[string]any{"type": "browser.media.ready", "version": 1})
					_ = sock.Write(r.Context(), websocket.MessageText, ready)
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/calls/start":
			dialAttempts.Add(1)
			w.WriteHeader(http.StatusGatewayTimeout)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "operation_timeout"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/lines/line-1/vowifi/status":
			statusReconciled.Store(true)
			_ = json.NewEncoder(w).Encode(vowifiipc.Snapshot{LineID: "line-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/calls":
			callsReconciled.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": []callhistory.Record{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/calls/end":
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "code": "ended"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/messages/send":
			var body struct {
				OperationID string `json:"operation_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			smsMu.Lock()
			smsOpIDs = append(smsOpIDs, body.OperationID)
			smsMu.Unlock()
			n := smsAttempts.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusGatewayTimeout)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "operation_timeout"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "code": "sent", "operation_id": body.OperationID})
		case r.URL.Path == "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": []providermessages.Record{}})
		case r.URL.Path == "/v1/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": []coreDeviceProjection{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	if err := ws.comms.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(ws.comms.Snapshot().Lines) == 0 {
		time.Sleep(20 * time.Millisecond)
	}

	// Ambiguous dial timeout must NOT auto-retry paid call and MUST reconcile via status + /v1/calls.
	err := ws.comms.StartCall(t.Context(), "line-1", "vowifi", "+448001234567")
	if err == nil {
		t.Fatal("expected timeout error from ambiguous StartCall")
	}
	if dialAttempts.Load() != 1 || !statusReconciled.Load() || !callsReconciled.Load() {
		t.Fatalf("reconcile invariants failed: dials=%d status=%t calls=%t", dialAttempts.Load(), statusReconciled.Load(), callsReconciled.Load())
	}
	if st := ws.comms.Snapshot(); st.ActiveCall == nil || st.ActiveCall.Phase != "start_unknown" {
		t.Fatalf("expected start_unknown recovery state, got %+v", st.ActiveCall)
	}
	_ = ws.comms.Hangup(t.Context())

	// Idempotent SMS retry must reuse exact operation_id and surface uncertain state.
	if err := ws.comms.SendSMS(t.Context(), "line-1", "auto", "+447700900555", "Hello"); err == nil {
		t.Fatal("first SMS attempt should return timeout")
	}
	snapAfterTimeout := ws.comms.Snapshot()
	if len(snapAfterTimeout.PendingSMS) != 1 || snapAfterTimeout.PendingSMS[0].State != "uncertain" {
		t.Fatalf("expected 1 uncertain PendingSMS after timeout, got %+v", snapAfterTimeout.PendingSMS)
	}
	if err := ws.comms.SendSMS(t.Context(), "line-1", "auto", "+447700900555", "Hello"); err != nil {
		t.Fatalf("second SMS attempt failed: %v", err)
	}
	if gotPending := ws.comms.Snapshot().PendingSMS; len(gotPending) != 0 {
		t.Fatalf("expected PendingSMS to clear after retry succeeded, got %+v", gotPending)
	}
	smsMu.Lock()
	defer smsMu.Unlock()
	if len(smsOpIDs) != 2 || smsOpIDs[0] == "" || smsOpIDs[0] != smsOpIDs[1] {
		t.Fatalf("SMS operation_id was not idempotent across retry: %v", smsOpIDs)
	}
}

func TestGuiWindowsCommsDevices4GQuarantinePolicyAndUSBIPLocalPipe(t *testing.T) {
	var sawIfMatch atomic.Bool
	var sawTarget atomic.Bool
	var sawRawRelease atomic.Bool

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-4", "csrf": "csrf-4",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			snap := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            time.Now().UTC(),
			}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/v1/devices/dev-1/policy":
			w.Header().Set("ETag", `"7"`)
			_ = json.NewEncoder(w).Encode(coreDevicePolicyView{
				SchemaVersion:        1,
				DeviceID:             "dev-1",
				AgentID:              "agent-1",
				ProcessGeneration:    "proc-1",
				AttachmentID:         "att-1",
				EquipmentID:          "867530900000001",
				CardID:               "8944100000000000001",
				SIMSessionGeneration: "sim-1",
				Policy:               agentlink.ModemPolicyFact{Revision: 7},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/v1/devices/dev-1/policy":
			if r.Header.Get("If-Match") == `"7"` {
				sawIfMatch.Store(true)
			}
			var body struct {
				ExpectedTarget *agentlink.ModemControlIdentity `json:"expected_target"`
			}
			if json.NewDecoder(r.Body).Decode(&body) == nil && body.ExpectedTarget != nil &&
				body.ExpectedTarget.AgentID == "agent-1" && body.ExpectedTarget.EquipmentID == "867530900000001" {
				sawTarget.Store(true)
			}
			_ = json.NewEncoder(w).Encode(coreDevicePolicyView{DeviceID: "dev-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/lines/line-1/raw-modem":
			_ = json.NewEncoder(w).Encode(coreRawModemView{
				SchemaVersion: 1,
				Revision:      3,
				EquipmentID:   "867530900000002",
				CardID:        "8944100000000000002",
			})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/lines/line-1/raw-modem":
			var body struct {
				ExpectedRevision uint64 `json:"expected_revision"`
				Enabled          bool   `json:"enabled"`
			}
			if json.NewDecoder(r.Body).Decode(&body) == nil && body.ExpectedRevision == 3 && !body.Enabled {
				sawRawRelease.Store(true)
			}
			_ = json.NewEncoder(w).Encode(coreRawModemView{SchemaVersion: 1, Revision: 4})
		case r.URL.Path == "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": []providermessages.Record{}})
		case r.URL.Path == "/v1/calls":
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": []callhistory.Record{}})
		case r.URL.Path == "/v1/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": []coreDeviceProjection{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pipe := &testLocalPipeStub{
		status: localStatusResponse{
			Version:    1,
			AgentState: "running",
			DataGuard: localDataGuardStatus{
				WFPEnforced:      false,
				QuarantineActive: false,
				InterfaceLUID:    "0x0001000000000001",
			},
			PipeCapabilities: localPipeCapabilities{
				ConnectionAuthority: true,
				HardwareControl:     false,
			},
		},
	}

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, pipe)
	defer cleanup()

	if err := ws.comms.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatal(err)
	}

	// Plane A: /local/status, /readers/rescan, /data-guard/reconcile, and least-privilege /release.
	if _, err := ws.localOps.RescanReaders(t.Context()); err != nil || pipe.rescanCount.Load() != 1 {
		t.Fatalf("RescanReaders failed: err=%v count=%d", err, pipe.rescanCount.Load())
	}
	dg, err := ws.localOps.ReconcileDataGuard(t.Context())
	if err != nil || !dg.WFPEnforced || !dg.QuarantineActive || pipe.reconcileCount.Load() != 1 {
		t.Fatalf("ReconcileDataGuard failed: dg=%+v err=%v", dg, err)
	}
	if err := ws.localOps.ReleaseRawMode(t.Context(), "867530900000002", ""); err == nil {
		t.Fatal("connection-authority-only pipe caller unexpectedly allowed raw release")
	}

	// Plane B: PATCH /policy with If-Match + expected_target, and PUT /raw-modem release.
	enabled := true
	if _, err := ws.comms.PatchDevicePolicy(t.Context(), "dev-1", agentlink.ModemPolicyPatch{CellularEnabled: &enabled}); err != nil {
		t.Fatalf("PatchDevicePolicy failed: %v", err)
	}
	if !sawIfMatch.Load() || !sawTarget.Load() {
		t.Fatalf("PATCH /policy missing If-Match (%t) or expected_target (%t)", sawIfMatch.Load(), sawTarget.Load())
	}
	if err := ws.comms.ReleaseLineRawModem(t.Context(), "line-1", "867530900000002", "8944100000000000002"); err != nil {
		t.Fatalf("ReleaseLineRawModem failed: %v", err)
	}
	if !sawRawRelease.Load() {
		t.Fatal("PUT /v1/lines/line-1/raw-modem release was not dispatched")
	}
}

type testStaticServiceClient struct {
	state localManagementState
}

func (c *testStaticServiceClient) request(_ context.Context, _ *localManagementEdit) (localManagementState, error) {
	return c.state, nil
}

func findFirstEntry(obj fyne.CanvasObject) *widget.Entry {
	switch v := obj.(type) {
	case *widget.Entry:
		return v
	case *fyne.Container:
		for _, child := range v.Objects {
			if found := findFirstEntry(child); found != nil {
				return found
			}
		}
	}
	return nil
}

func TestGuiWindowsCommsExpiredContextReconcileAndLeaseCleanup(t *testing.T) {
	var statusReconciled atomic.Bool
	var callsReconciled atomic.Bool
	var leaseDeleted atomic.Bool
	dialStarted := make(chan struct{}, 1)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-exp", "csrf": "csrf-exp",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			snap := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            time.Now().UTC(),
				Catalog: linecatalog.Snapshot{
					Lines: []linecatalog.Line{{ID: "line-1", Name: "Line 1", CardID: "8944100000000000001", Enabled: true}},
				},
				Lines: []browserLineProjection{{
					LineID: "line-1",
					Operations: map[string]state.Readiness{
						"vowifi_call": {Ready: true},
					},
				}},
			}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/v1/media/leases":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(mediaLeaseResponse{
				SessionID: "sess-exp-1",
				WSPath:    "/api/browser-media/sess-exp-1/ws",
			})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/media/leases":
			leaseDeleted.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/api/browser-media/sess-exp-1/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			_, _, _ = sock.Read(r.Context())
			claimed, _ := json.Marshal(map[string]any{"type": "browser.media.claimed", "version": 1, "challenge": "c1", "resume_ticket": "rt1", "connection_epoch": 1})
			started, _ := json.Marshal(map[string]any{"type": "browser.media.started", "version": 1, "purpose": "canary"})
			_ = sock.Write(r.Context(), websocket.MessageText, claimed)
			_ = sock.Write(r.Context(), websocket.MessageText, started)
			for {
				kind, _, err := sock.Read(r.Context())
				if err != nil {
					return
				}
				if kind == websocket.MessageText {
					ready, _ := json.Marshal(map[string]any{"type": "browser.media.ready", "version": 1})
					_ = sock.Write(r.Context(), websocket.MessageText, ready)
				}
			}
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/calls/start":
			select {
			case dialStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-time.After(300 * time.Millisecond):
			}
		case r.Method == http.MethodGet && r.URL.Path == "/v1/lines/line-1/vowifi/status":
			statusReconciled.Store(true)
			_ = json.NewEncoder(w).Encode(vowifiipc.Snapshot{LineID: "line-1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/calls":
			callsReconciled.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": []callhistory.Record{}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/calls/end":
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "code": "ended"})
		case r.URL.Path == "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": []providermessages.Record{}})
		case r.URL.Path == "/v1/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": []coreDeviceProjection{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	if err := ws.comms.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(ws.comms.Snapshot().Lines) == 0 {
		time.Sleep(20 * time.Millisecond)
	}

	// Cancel operation ctx while POST /calls/start is in flight so caller ctx is expired when reconcile runs.
	dialCtx, cancelDial := context.WithCancel(t.Context())
	defer cancelDial()
	go func() {
		select {
		case <-dialStarted:
			time.Sleep(15 * time.Millisecond)
			cancelDial()
		case <-time.After(3 * time.Second):
		}
	}()

	err := ws.comms.StartCall(dialCtx, "line-1", "vowifi", "+448001234567")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from StartCall, got %v", err)
	}
	if !statusReconciled.Load() || !callsReconciled.Load() {
		t.Fatalf("reconcile failed under expired caller ctx: status=%t calls=%t", statusReconciled.Load(), callsReconciled.Load())
	}

	// Now call Hangup with an already-expired deadline ctx; DELETE /v1/media/leases must still reach Core.
	expiredCtx, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	_ = ws.comms.Hangup(expiredCtx)
	if !leaseDeleted.Load() {
		t.Fatal("DELETE /v1/media/leases did not reach Core when Hangup was given an expired ctx")
	}
}

func TestGuiWindowsCommsUnchangedSnapshotPreservesAPNEntry(t *testing.T) {
	pushSecond := make(chan struct{}, 1)

	devices := []coreDeviceProjection{{
		ID:                 "dev-1",
		Kind:               "modem",
		Mode:               "adapted",
		AgentID:            "agent-1",
		ProcessGeneration:  "proc-1",
		Condition:          "ready",
		ObservationVersion: "v1",
		LastObservedAt:     time.Now().UTC(),
		Modem: &agentlink.ModemFact{
			EquipmentID: "867530900000001",
			SIM: agentlink.ModemSIMFact{
				ICCID:    "8944100000000000001",
				PINState: "ready",
			},
			Network: agentlink.ModemNetworkFact{
				Registration: "home",
				OperatorName: "TestNet",
			},
			Policy: &agentlink.ModemPolicyFact{
				Revision: 7,
				Desired: agentlink.ModemPolicyDesired{
					CellularEnabled: true,
					SelectedProfile: "isp.apn",
				},
			},
		},
	}}

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-apn", "csrf": "csrf-apn",
			})
		case "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			snap := browserSnapshot{
				Type:          "browser.snapshot",
				SchemaVersion: 1,
				Sequence:      1,
				At:            time.Now().UTC(),
				Devices:       append([]coreDeviceProjection(nil), devices...),
			}
			raw, _ := json.Marshal(snap)
			_ = sock.Write(r.Context(), websocket.MessageText, raw)
			select {
			case <-pushSecond:
				devices2 := append([]coreDeviceProjection(nil), devices...)
				devices2[0].ObservationVersion = "v2"
				devices2[0].LastObservedAt = time.Now().UTC().Add(2 * time.Second)
				snap.Sequence = 2
				snap.At = time.Now().UTC()
				snap.Devices = devices2
				raw2, _ := json.Marshal(snap)
				_ = sock.Write(r.Context(), websocket.MessageText, raw2)
				<-r.Context().Done()
			case <-r.Context().Done():
			}
		case "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": []providermessages.Record{}})
		case "/v1/calls":
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": []callhistory.Record{}})
		case "/v1/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": devices})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctrl, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	// Exercise the 2s serviceClient loadSnapshot path as well.
	ctrl.serviceClient = &testStaticServiceClient{
		state: localManagementState{
			Version: 1,
			Loaded:  true,
		},
	}

	if err := ws.comms.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(ws.comms.Snapshot().Devices) == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	var initialEntry *widget.Entry
	doFyneUIAndWait(func() {
		ws.renderNow()
		initialEntry = findFirstEntry(ws.dataGuardBox)
	})
	if initialEntry == nil {
		t.Fatal("expected apnEntry inside dataGuardBox")
	}
	var initialText string
	doFyneUIAndWait(func() {
		initialText = initialEntry.Text
	})
	if initialText != "isp.apn" {
		t.Fatalf("unexpected initial APN text: %q", initialText)
	}

	// Simulate user typing into APN Entry and verify repeated 2s loadSnapshot & observation-only snapshot updates preserve widget + text.
	doFyneUIAndWait(func() {
		initialEntry.SetText("custom-user-apn")
	})
	ctrl.loadSnapshot()
	ctrl.loadSnapshot()
	pushSecond <- struct{}{}
	time.Sleep(60 * time.Millisecond)

	var afterEntry *widget.Entry
	var afterText string
	doFyneUIAndWait(func() {
		ws.renderNow()
		afterEntry = findFirstEntry(ws.dataGuardBox)
		if afterEntry != nil {
			afterText = afterEntry.Text
		}
	})
	if afterEntry != initialEntry {
		t.Fatal("renderDevicesViews rebuilt apnEntry widget despite unchanged rendered device state")
	}
	if afterText != "custom-user-apn" {
		t.Fatalf("apnEntry text wiped on unchanged refresh: got %q", afterText)
	}
}

func TestGuiWindowsBuildPlatformTabsInlineFyneDoNoPanic(t *testing.T) {
	application := test.NewApp()
	defer application.Quit()
	window := application.NewWindow("Init order")
	defer window.Close()

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings.Agent.ServerURL = "wss://127.0.0.1:8443/v1/agent/ws"
	settings.Agent.TLSMode = "pin"
	settings.Agent.TLSFingerprint = strings.Repeat("a", 64)

	// Reproduces TestManagementPersistedModesReadback: ctrl.app == nil and settings.Agent.ServerURL is set.
	ctrl := &guiController{
		ctx:      t.Context(),
		window:   window,
		settings: settings,
	}
	doFyneUIAndWait(func() {
		window.SetContent(ctrl.content())
	})
	ws, ok := ctrl.desktopHooks.(*windowsDesktopWorkspace)
	if !ok || ws == nil || ws.comms == nil {
		t.Fatal("expected initialized windowsDesktopWorkspace and comms engine")
	}
	// startBackground must be a safe no-op when ctrl.app == nil.
	ws.startBackground()
	// Repeated synchronous renderSnapshot calls (like TestGUIOverviewSeparatesRuntimeConnectionAndDevices)
	// must not spawn background refresh goroutines when ctrl.app == nil.
	for i := 0; i < 8; i++ {
		ctrl.renderSnapshot(map[string]any{"service": map[string]any{"state": "running"}})
	}
	// Also verify initWidgets + syncSelectedAudioEndpoints is safe when comms is nil.
	unwired := &windowsDesktopWorkspace{
		lineOptionByLabel: make(map[string]desktopLineOption),
		playbackIDByLabel: make(map[string]string),
		captureIDByLabel:  make(map[string]string),
	}
	doFyneUIAndWait(func() {
		unwired.initWidgets()
		unwired.syncSelectedAudioEndpoints()
		unwired.playbackSelect.OnChanged("默认扬声器")
		unwired.captureSelect.OnChanged("默认麦克风")
	})

	ws.onClosed()
}

func TestGuiWindowsCommsUpdateConnectionConfigReusesClientAndClosesIdle(t *testing.T) {
	var closedConns atomic.Int32
	srv1 := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	srv1.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closedConns.Add(1)
		}
	}
	srv1.StartTLS()
	defer srv1.Close()

	srv2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv2.Close()

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings.Agent.ServerURL = strings.Replace(srv1.URL, "https://", "wss://", 1) + "/v1/agent/ws"
	settings.Agent.TLSMode = "pin"
	settings.Agent.TLSFingerprint = serverCertPin(srv1)

	eng := newDesktopCommsEngine(t.Context(), settings, nil, &testHeadlessAudioFactory{}, &dpapiSessionStore{}, nil)
	defer eng.Close()

	eng.mu.Lock()
	c1 := eng.httpClient
	eng.mu.Unlock()
	if c1 == nil {
		t.Fatal("expected initial httpClient")
	}

	// Open an idle keepalive connection to srv1 via c1.
	resp, err := c1.Get(srv1.URL + "/ping")
	if err != nil {
		t.Fatalf("GET srv1: %v", err)
	}
	_ = resp.Body.Close()

	// Identical config MUST reuse the exact same *http.Client without rebuilding.
	eng.UpdateConnectionConfig(settings)
	eng.mu.Lock()
	c2 := eng.httpClient
	eng.mu.Unlock()
	if c2 != c1 {
		t.Fatal("UpdateConnectionConfig recreated httpClient for identical config")
	}

	// Changed config MUST swap client and call CloseIdleConnections on c1.
	settings2 := settings
	settings2.Agent.ServerURL = strings.Replace(srv2.URL, "https://", "wss://", 1) + "/v1/agent/ws"
	settings2.Agent.TLSFingerprint = serverCertPin(srv2)
	eng.UpdateConnectionConfig(settings2)

	eng.mu.Lock()
	c3 := eng.httpClient
	eng.mu.Unlock()
	if c3 == nil || c3 == c1 {
		t.Fatal("UpdateConnectionConfig did not install new httpClient on config change")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && closedConns.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if closedConns.Load() == 0 {
		t.Fatal("replaced httpClient idle connection was not closed")
	}
}

func findButtonByText(obj fyne.CanvasObject, label string) *widget.Button {
	for _, candidate := range test.LaidOutObjects(obj) {
		if b, ok := candidate.(*widget.Button); ok && b.Text == label {
			return b
		}
	}
	return nil
}

func TestGuiWindowsCommsModalDoubleSubmitGuardsLoginAndSIMPIN(t *testing.T) {
	var loginHits atomic.Int32
	loginGate := make(chan struct{})
	var closeLoginGate sync.Once
	var pinHits atomic.Int32
	pinGate := make(chan struct{})
	var closePinGate sync.Once

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/auth/login":
			n := loginHits.Add(1)
			if n == 1 {
				<-loginGate
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "invalid_credentials"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-modal", "csrf": "csrf-modal",
			})
		case "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case "/v1/sim-pin":
			if pinHits.Add(1) == 1 {
				<-pinGate
			}
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "pin_failed"})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()
	defer closeLoginGate.Do(func() { close(loginGate) })
	defer closePinGate.Do(func() { close(pinGate) })

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	// 1. Login modal double-submit guard.
	var loginBtn *widget.Button
	doFyneUIAndWait(func() {
		ws.showLoginModal()
		overlay := window.Canvas().Overlays().Top()
		for _, obj := range test.LaidOutObjects(overlay) {
			if e, ok := obj.(*widget.Entry); ok && e.Password {
				e.SetText("secret")
			}
		}
		loginBtn = findButtonByText(overlay, "登录")
	})
	if loginBtn == nil {
		t.Fatal("login submit button not found")
	}
	doFyneUIAndWait(func() {
		test.Tap(loginBtn)
		test.Tap(loginBtn)
	})
	time.Sleep(40 * time.Millisecond)
	if loginHits.Load() != 1 {
		t.Fatalf("loginHits=%d, want 1 during in-flight submit", loginHits.Load())
	}
	var disabledWhileInFlight bool
	doFyneUIAndWait(func() {
		disabledWhileInFlight = loginBtn.Disabled()
	})
	if !disabledWhileInFlight {
		t.Fatal("login submit button was not disabled while request in flight")
	}
	closeLoginGate.Do(func() { close(loginGate) })
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var enabled bool
		doFyneUIAndWait(func() {
			enabled = !loginBtn.Disabled()
		})
		if enabled {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var reEnabledAfterError bool
	doFyneUIAndWait(func() {
		reEnabledAfterError = !loginBtn.Disabled()
		window.Canvas().Overlays().Top().Hide()
	})
	if !reEnabledAfterError {
		t.Fatal("login submit button stayed disabled after error")
	}

	// Authenticate so SIM PIN modal request reaches server.
	if err := ws.comms.Login(t.Context(), "admin", "secret", false); err != nil {
		t.Fatal(err)
	}

	// 2. SIM PIN modal double-submit guard.
	var pinBtn *widget.Button
	doFyneUIAndWait(func() {
		ws.showSIMPINModal("8944100000000000001", "ACS ACR122U 00 00", "")
		overlay := window.Canvas().Overlays().Top()
		for _, obj := range test.LaidOutObjects(overlay) {
			if e, ok := obj.(*widget.Entry); ok && e.Password {
				e.SetText("1234")
			}
		}
		pinBtn = findButtonByText(overlay, "解锁 SIM PIN")
	})
	if pinBtn == nil {
		t.Fatal("SIM PIN submit button not found")
	}
	doFyneUIAndWait(func() {
		test.Tap(pinBtn)
		test.Tap(pinBtn)
	})
	time.Sleep(40 * time.Millisecond)
	if pinHits.Load() != 1 {
		t.Fatalf("pinHits=%d, want 1 during in-flight submit", pinHits.Load())
	}
	doFyneUIAndWait(func() {
		disabledWhileInFlight = pinBtn.Disabled()
	})
	if !disabledWhileInFlight {
		t.Fatal("SIM PIN submit button was not disabled while request in flight")
	}
	closePinGate.Do(func() { close(pinGate) })
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var enabled bool
		doFyneUIAndWait(func() {
			enabled = !pinBtn.Disabled()
		})
		if enabled {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	doFyneUIAndWait(func() {
		reEnabledAfterError = !pinBtn.Disabled()
		window.Canvas().Overlays().Top().Hide()
	})
	if !reEnabledAfterError {
		t.Fatal("SIM PIN submit button stayed disabled after error")
	}
}

func TestGuiWindowsCommsBoundedSeenMessageIDsAndSMSJournal(t *testing.T) {
	var failNextSMS atomic.Bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-bnd", "csrf": "csrf-bnd",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/messages/send":
			if failNextSMS.Load() {
				w.WriteHeader(http.StatusGatewayTimeout)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "operation_timeout"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings.Agent.ServerURL = strings.Replace(srv.URL, "https://", "wss://", 1) + "/v1/agent/ws"
	settings.Agent.TLSMode = "pin"
	settings.Agent.TLSFingerprint = serverCertPin(srv)

	eng := newDesktopCommsEngine(t.Context(), settings, nil, &testHeadlessAudioFactory{}, &dpapiSessionStore{}, nil)
	defer eng.Close()
	if err := eng.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatal(err)
	}

	// Seed 5 active messages, then feed 650 transient historical messages.
	active := make([]providermessages.Record, 5)
	for i := range active {
		active[i] = providermessages.Record{
			Event: providermessages.Event{
				EventID: fmt.Sprintf("active-msg-%d", i), LineID: "line-1",
				Kind: providermessages.KindReceived, Sender: "+447700900100", Body: "keep",
				ObservedAt: time.Now().UTC(),
			},
			Transport: "vowifi",
		}
	}
	eng.applyBrowserSnapshot(browserSnapshot{
		Catalog:  linecatalog.Snapshot{Lines: []linecatalog.Line{{ID: "line-1", Name: "L1", CardID: "8944100000000000001", Enabled: true}}},
		Messages: active,
	})
	for i := 0; i < 650; i++ {
		eng.mu.Lock()
		eng.messages = append([]providermessages.Record(nil), active...)
		_ = eng.mergeMessagesLocked([]providermessages.Record{{
			Event: providermessages.Event{
				EventID: fmt.Sprintf("hist-msg-%d", i), LineID: "line-1",
				Kind: providermessages.KindReceived, Sender: "+447700900101", Body: "transient",
				ObservedAt: time.Now().UTC(),
			},
			Transport: "vowifi",
		}})
		eng.mu.Unlock()
	}
	// Reset e.messages back to only the 5 active messages and trigger one more merge.
	eng.mu.Lock()
	eng.messages = append([]providermessages.Record(nil), active...)
	eng.mergeMessagesLocked(nil)
	seenLen := len(eng.seenMessageIDs)
	for _, m := range active {
		if _, ok := eng.seenMessageIDs[m.EventID]; !ok {
			eng.mu.Unlock()
			t.Fatalf("active message %q was evicted from seenMessageIDs", m.EventID)
		}
	}
	eng.mu.Unlock()
	if seenLen > len(active)+500 {
		t.Fatalf("seenMessageIDs grew to %d (want <= %d)", seenLen, len(active)+500)
	}

	// Submit 220 SMS (state="submitted"), 2 uncertain SMS, and 1 pending entry.
	for i := 0; i < 220; i++ {
		if err := eng.SendSMS(t.Context(), "line-1", "vowifi", "+447700900200", fmt.Sprintf("msg-%d", i)); err != nil {
			t.Fatalf("SendSMS %d failed: %v", i, err)
		}
	}
	failNextSMS.Store(true)
	for i := 0; i < 2; i++ {
		_ = eng.SendSMS(t.Context(), "line-1", "vowifi", "+447700900201", fmt.Sprintf("uncertain-%d", i))
	}
	eng.mu.Lock()
	eng.smsJournal["pending-key"] = &smsJournalEntry{Key: "pending-key", State: "pending"}
	submittedCount, uncertainCount, pendingCount := 0, 0, 0
	for _, entry := range eng.smsJournal {
		switch entry.State {
		case "submitted":
			submittedCount++
		case "uncertain":
			uncertainCount++
		case "pending":
			pendingCount++
		}
	}
	eng.mu.Unlock()
	if submittedCount > 200 {
		t.Fatalf("submitted smsJournal count = %d, want <= 200", submittedCount)
	}
	if uncertainCount != 2 || pendingCount != 1 {
		t.Fatalf("lost non-submitted journal entries: uncertain=%d pending=%d", uncertainCount, pendingCount)
	}

	// Reconciling a submitted entry via e.messages MUST prune it from smsJournal.
	eng.mu.Lock()
	var targetKey, targetMsgID string
	for k, entry := range eng.smsJournal {
		if entry != nil && entry.State == "submitted" {
			targetKey, targetMsgID = k, entry.MessageID
			break
		}
	}
	eng.mu.Unlock()
	if targetKey == "" || targetMsgID == "" {
		t.Fatal("expected at least one submitted smsJournal entry")
	}
	eng.applyBrowserSnapshot(browserSnapshot{
		Messages: []providermessages.Record{{
			Event: providermessages.Event{
				EventID: "reconciled-evt-1", LineID: "line-1", Kind: providermessages.KindSubmitted,
				MessageID: targetMsgID, Recipient: "+447700900200", Body: "reconciled",
				ObservedAt: time.Now().UTC(),
			},
			Transport: "vowifi",
		}},
	})
	eng.mu.Lock()
	_, stillPresent := eng.smsJournal[targetKey]
	eng.mu.Unlock()
	if stillPresent {
		t.Fatalf("reconciled submitted smsJournal entry %q was not pruned", targetKey)
	}
}

func TestGuiWindowsCommsRetireActiveCallTrackedInBGWG(t *testing.T) {
	leaseReleaseEntered := make(chan struct{}, 1)
	releaseLeaseGate := make(chan struct{})
	var closeGateOnce sync.Once

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-wg", "csrf": "csrf-wg",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer sock.CloseNow()
			<-r.Context().Done()
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/media/leases":
			select {
			case leaseReleaseEntered <- struct{}{}:
			default:
			}
			<-releaseLeaseGate
			w.WriteHeader(http.StatusNoContent)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()
	defer closeGateOnce.Do(func() { close(releaseLeaseGate) })

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings.Agent.ServerURL = strings.Replace(srv.URL, "https://", "wss://", 1) + "/v1/agent/ws"
	settings.Agent.TLSMode = "pin"
	settings.Agent.TLSFingerprint = serverCertPin(srv)

	eng := newDesktopCommsEngine(t.Context(), settings, nil, &testHeadlessAudioFactory{}, &dpapiSessionStore{}, nil)
	if err := eng.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatal(err)
	}

	session := &activeCallSession{Mode: "vowifi", LineID: "line-1", CallID: "call-wg-1", SessionID: "sess-wg-1"}
	eng.mu.Lock()
	eng.activeCall = session
	eng.mu.Unlock()

	eng.handleMediaEvent(session, desktopmedia.Event{Kind: desktopmedia.EventEnded})

	select {
	case <-leaseReleaseEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("retireActiveCall did not start lease release")
	}

	closeDone := make(chan struct{})
	go func() {
		eng.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		t.Fatal("eng.Close() returned before retireActiveCall finished (not tracked in bgWG)")
	case <-time.After(80 * time.Millisecond):
	}

	closeGateOnce.Do(func() { close(releaseLeaseGate) })
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("eng.Close() did not finish after retireActiveCall completed")
	}
}

func TestGuiWindowsCommsBrowserHeartbeatPreservesSlicesAndRefreshesLastSnapshotAt(t *testing.T) {
	initialAt := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	heartbeatAt := initialAt.Add(30 * time.Second)
	preSnapshotHeartbeatAt := initialAt.Add(-30 * time.Second)

	var wsLock sync.Mutex
	var wsConn *websocket.Conn
	var wsCtx context.Context

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "authenticated": true, "token": "tok-hb", "csrf": "csrf-hb",
			})
		case r.URL.Path == "/v1/browser/ws":
			sock, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			wsLock.Lock()
			wsConn = sock
			wsCtx = r.Context()
			wsLock.Unlock()

			// A heartbeat before any snapshot must NOT fabricate lastSnapshotAt.
			preHB, _ := json.Marshal(map[string]any{
				"type":           "browser.heartbeat",
				"schema_version": 1,
				"sequence":       1,
				"at":             preSnapshotHeartbeatAt,
			})
			_ = sock.Write(r.Context(), websocket.MessageText, preHB)
			<-r.Context().Done()
		case r.URL.Path == "/v1/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"messages": nil})
		case r.URL.Path == "/v1/calls":
			_ = json.NewEncoder(w).Encode(map[string]any{"calls": nil})
		case r.URL.Path == "/v1/devices":
			_ = json.NewEncoder(w).Encode(map[string]any{"devices": nil})
		case r.URL.Path == "/v1/lines/line-1/vowifi/status":
			_ = json.NewEncoder(w).Encode(vowifiipc.Snapshot{LineID: "line-1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	settings, err := newEditableConfig()
	if err != nil {
		t.Fatal(err)
	}
	settings.Agent.ServerURL = strings.Replace(srv.URL, "https://", "wss://", 1) + "/v1/agent/ws"
	settings.Agent.TLSMode = "pin"
	settings.Agent.TLSFingerprint = serverCertPin(srv)

	var changeCalls atomic.Int32
	eng := newDesktopCommsEngine(t.Context(), settings, nil, &testHeadlessAudioFactory{}, &dpapiSessionStore{}, func() {
		changeCalls.Add(1)
	})
	defer eng.Close()

	if err := eng.Login(t.Context(), "admin", "password", false); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		wsLock.Lock()
		ready := wsConn != nil
		wsLock.Unlock()
		if ready && eng.Snapshot().WSState == "connected" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if !eng.Snapshot().LastSnapshotAt.IsZero() {
		t.Fatalf("heartbeat before first snapshot populated LastSnapshotAt=%v", eng.Snapshot().LastSnapshotAt)
	}

	wsLock.Lock()
	sock := wsConn
	sctx := wsCtx
	wsLock.Unlock()
	if sock == nil {
		t.Fatal("browser WS connection not established")
	}

	snap := browserSnapshot{
		Type:          "browser.snapshot",
		SchemaVersion: 1,
		Sequence:      2,
		At:            initialAt,
		Catalog: linecatalog.Snapshot{
			Lines: []linecatalog.Line{{ID: "line-1", Name: "UK Line", CardID: "8944100000000000001", Enabled: true}},
		},
		Lines: []browserLineProjection{{LineID: "line-1"}},
		Devices: []coreDeviceProjection{{
			ID:        "dev-1",
			Kind:      "reader",
			Mode:      "remote_card",
			AgentID:   "agent-1",
			Condition: "ready",
		}},
		Messages: []providermessages.Record{{
			Event: providermessages.Event{
				EventID:    "msg-hb-1",
				LineID:     "line-1",
				Kind:       providermessages.KindReceived,
				Sender:     "+447700900111",
				Body:       "Retained SMS",
				ObservedAt: initialAt,
			},
			Transport: "vowifi",
		}},
		CellularCalls: []cellularmedia.IncomingCallView{{
			CellularCallSource: callhistory.CellularCallSource{
				IncomingEventID: "inc-hb-1",
				LineID:          "line-1",
				State:           "ringing_in",
			},
			Actionable: true,
		}},
	}
	rawSnap, _ := json.Marshal(snap)
	if err := sock.Write(sctx, websocket.MessageText, rawSnap); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !eng.Snapshot().LastSnapshotAt.Equal(initialAt) {
		time.Sleep(15 * time.Millisecond)
	}
	if !eng.Snapshot().LastSnapshotAt.Equal(initialAt) {
		t.Fatalf("LastSnapshotAt = %v, want %v", eng.Snapshot().LastSnapshotAt, initialAt)
	}

	beforeChanges := changeCalls.Load()
	hb, _ := json.Marshal(map[string]any{
		"type":           "browser.heartbeat",
		"schema_version": 1,
		"sequence":       3,
		"at":             heartbeatAt,
	})
	if err := sock.Write(sctx, websocket.MessageText, hb); err != nil {
		t.Fatalf("write heartbeat: %v", err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !eng.Snapshot().LastSnapshotAt.Equal(heartbeatAt) {
		time.Sleep(15 * time.Millisecond)
	}
	got := eng.Snapshot()
	if !got.LastSnapshotAt.Equal(heartbeatAt) {
		t.Fatalf("heartbeat LastSnapshotAt = %v, want %v", got.LastSnapshotAt, heartbeatAt)
	}
	if changeCalls.Load() <= beforeChanges {
		t.Fatal("expected emitChange after browser.heartbeat")
	}
	if len(got.Lines) != 1 || len(got.Devices) != 1 || len(got.Messages) != 1 || len(got.IncomingCalls) != 1 {
		t.Fatalf("heartbeat wiped cached slices: lines=%d devices=%d messages=%d incoming=%d",
			len(got.Lines), len(got.Devices), len(got.Messages), len(got.IncomingCalls))
	}
}

func TestGuiWindowsCommsReadinessGatingActiveTickerAndRecentCalls(t *testing.T) {
	var outboundCallRequests atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "authenticated": true, "token": "tok-ui", "csrf": "csrf-ui"})
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/calls/start"):
			outboundCallRequests.Add(1)
			http.Error(w, "unexpected auto-dial", http.StatusBadRequest)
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

	calls := make([]callhistory.Record, 18)
	baseTime := time.Now().Add(-time.Hour).UTC()
	for i := range calls {
		calls[i] = callhistory.Record{
			ID:        fmt.Sprintf("rec-%02d", i),
			CallID:    fmt.Sprintf("call-%02d", i),
			LineID:    "line-1",
			Transport: "vowifi",
			Direction: "out",
			Peer:      fmt.Sprintf("+4477009000%02d", i),
			Status:    "ended",
			StartedAt: baseTime.Add(time.Duration(i) * time.Minute),
		}
	}

	ws.comms.mu.Lock()
	ws.comms.authenticated = true
	ws.comms.catalog = linecatalog.Snapshot{
		Lines: []linecatalog.Line{{ID: "line-1", Name: "UK Line", CardID: "8944100000000000001", Enabled: true}},
	}
	ws.comms.lineProjections = []browserLineProjection{{
		LineID: "line-1",
		Operations: map[string]state.Readiness{
			"vowifi_call":   {Ready: false},
			"cellular_call": {Ready: true},
		},
	}}
	ws.comms.calls = calls
	ws.comms.mu.Unlock()

	doFyneUIAndWait(func() {
		ws.renderNow()
	})
	if !ws.callBtn.Disabled() {
		t.Fatal("callBtn should be disabled when selected VoWiFi line lacks VoWiFiReady")
	}
	if ws.dialReadinessHint.Hidden || !strings.Contains(ws.lineStatusBadge.Text, "VoWiFi 未就绪") {
		t.Fatalf("unexpected readiness UI: badge=%q hintHidden=%t hint=%q", ws.lineStatusBadge.Text, ws.dialReadinessHint.Hidden, ws.dialReadinessHint.Text)
	}

	// Switch to Cellular (4G) where CellularCall=true -> callBtn must enable.
	doFyneUIAndWait(func() {
		ws.callModeSelect.SetSelected("Cellular (4G)")
	})
	if ws.callBtn.Disabled() || !ws.dialReadinessHint.Hidden {
		t.Fatalf("callBtn should enable when CellularCall=true (disabled=%t hintHidden=%t)", ws.callBtn.Disabled(), ws.dialReadinessHint.Hidden)
	}

	// Recent calls must cap at 15 and clicking fills dialEntry ONLY without dialing.
	if len(ws.recentCallsBox.Objects) != 15 {
		t.Fatalf("recentCallsBox count = %d, want 15", len(ws.recentCallsBox.Objects))
	}
	firstCallBtn, ok := ws.recentCallsBox.Objects[0].(*widget.Button)
	if !ok {
		t.Fatalf("expected *widget.Button in recentCallsBox, got %T", ws.recentCallsBox.Objects[0])
	}
	doFyneUIAndWait(func() {
		test.Tap(firstCallBtn)
	})
	if ws.dialEntry.Text != "+447700900000" {
		t.Fatalf("dialEntry.Text = %q, want +447700900000", ws.dialEntry.Text)
	}
	if outboundCallRequests.Load() != 0 {
		t.Fatalf("clicking recent call triggered %d auto-dials", outboundCallRequests.Load())
	}

	// Active call duration ticker formatting + media counters.
	ws.comms.mu.Lock()
	ws.comms.activeCall = &activeCallSession{
		Mode:      "vowifi",
		LineID:    "line-1",
		Peer:      "+447700900999",
		Phase:     "active",
		StartedAt: time.Now().Add(-65 * time.Second),
		Message:   "通话中",
	}
	ws.comms.mu.Unlock()
	var activeCallText string
	doFyneUIAndWait(func() {
		ws.renderNow()
		activeCallText = ws.activeCallLabel.Text
	})
	if !strings.Contains(activeCallText, "01:05") && !strings.Contains(activeCallText, "01:06") {
		t.Fatalf("activeCallLabel missing MM:SS duration: %q", activeCallText)
	}
	if !strings.Contains(activeCallText, "TX 0 / RX 0 帧") {
		t.Fatalf("activeCallLabel missing audio frame counters: %q", activeCallText)
	}
	ws.comms.mu.Lock()
	ws.comms.activeCall = nil
	ws.comms.mu.Unlock()
	doFyneUIAndWait(func() {
		ws.renderNow()
	})
}

func TestGuiWindowsCommsAudioProbeAndDesktopPrefs(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	factory := &testHeadlessAudioFactory{
		playback: []AudioEndpoint{
			{Kind: "playback", ID: "spk-1", Name: "Speaker One", IsDefault: true},
			{Kind: "playback", ID: "spk-2", Name: "USB Headset"},
		},
		capture: []AudioEndpoint{
			{Kind: "capture", ID: "mic-1", Name: "Mic One", IsDefault: true},
			{Kind: "capture", ID: "mic-2", Name: "USB Mic"},
		},
	}

	res, err := ProbeAudioEndpoints(t.Context(), factory, "spk-1", "mic-1", 120*time.Millisecond)
	if err != nil {
		t.Fatalf("ProbeAudioEndpoints failed: %v", err)
	}
	if res.CaptureFrames == 0 || res.CapturePeak == 0 || res.Silent {
		t.Fatalf("unexpected probe result: %+v", res)
	}

	prefsPath := filepath.Join(t.TempDir(), "MDD", "desktop-prefs.json")
	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, factory, &testLocalPipeStub{})
	defer cleanup()
	ws.mu.Lock()
	ws.prefsPath = prefsPath
	ws.mu.Unlock()

	ws.refreshAudioEndpoints()
	doFyneUIAndWait(func() {})

	// Select non-default endpoints -> must persist to desktop-prefs.json.
	doFyneUIAndWait(func() {
		ws.playbackSelect.SetSelected("USB Headset")
		ws.captureSelect.SetSelected("USB Mic")
	})
	loaded, err := loadDesktopAudioPrefs(prefsPath)
	if err != nil {
		t.Fatalf("loadDesktopAudioPrefs failed: %v", err)
	}
	if loaded.PlaybackID != "spk-2" || loaded.CaptureID != "mic-2" {
		t.Fatalf("saved prefs mismatch: %+v", loaded)
	}
	if info, statErr := os.Stat(prefsPath); statErr != nil || !info.Mode().IsRegular() {
		t.Fatalf("desktop-prefs.json stat invalid: info=%v err=%v", info, statErr)
	}

	// Simulate restart with missing saved mic ("mic-2" unplugged) -> speaker restores, mic falls back to default.
	factory.capture = factory.capture[:1]
	ws.mu.Lock()
	ws.audioPrefsLoaded = false
	ws.lastAudioEnumAt = time.Time{}
	ws.mu.Unlock()
	ws.refreshAudioEndpoints()
	doFyneUIAndWait(func() {})

	if ws.playbackSelect.Selected != "USB Headset" || ws.captureSelect.Selected != "默认麦克风" {
		t.Fatalf("restored audio selection mismatch: playback=%q capture=%q", ws.playbackSelect.Selected, ws.captureSelect.Selected)
	}
}

func TestGuiWindowsCommsSMSNewComposeResetAndUncertainWarning(t *testing.T) {
	var smsAttempts atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/lines/line-1/vowifi/messages/send":
			smsAttempts.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	ws.comms.mu.Lock()
	ws.comms.authenticated = true
	ws.comms.catalog = linecatalog.Snapshot{
		Lines: []linecatalog.Line{{ID: "line-1", Name: "UK Line", CardID: "8944100000000000001", Enabled: true}},
	}
	ws.comms.messages = []providermessages.Record{{
		Event: providermessages.Event{
			EventID:    "m-1",
			LineID:     "line-1",
			Kind:       providermessages.KindSubmitted,
			Recipient:  "+447700900777",
			Body:       "First SMS",
			State:      "delivered",
			ObservedAt: time.Now().UTC(),
		},
		Transport: "vowifi",
	}}
	ws.comms.smsJournal["k-uncertain"] = &smsJournalEntry{
		Key:         "k-uncertain",
		LineID:      "line-1",
		Transport:   "vowifi",
		Recipient:   "+447700900777",
		Body:        "Retryable SMS",
		OperationID: "op-unc-1",
		MessageID:   "msg-unc-1",
		State:       "uncertain",
		Error:       "gateway timeout",
	}
	ws.comms.mu.Unlock()

	doFyneUIAndWait(func() {
		ws.renderNow()
		ws.smsRecipientEntry.SetText("+447700900777")
		ws.smsBodyEntry.SetText("Retryable SMS")
	})

	if ws.smsUncertainBanner.Hidden || !strings.Contains(ws.smsUncertainBanner.Text, "+447700900777") {
		t.Fatalf("smsUncertainBanner not shown for uncertain recipient: hidden=%t text=%q", ws.smsUncertainBanner.Hidden, ws.smsUncertainBanner.Text)
	}

	// Tapping sendSMS while an uncertain entry matches must open confirmation dialog instead of firing immediately.
	doFyneUIAndWait(func() {
		test.Tap(ws.smsSendBtn)
	})
	if smsAttempts.Load() != 0 {
		t.Fatalf("sendSMS bypassed uncertain confirmation guard: attempts=%d", smsAttempts.Load())
	}
	var overlayCount int
	doFyneUIAndWait(func() {
		overlayCount = len(window.Canvas().Overlays().List())
	})
	if overlayCount == 0 {
		t.Fatal("expected confirmation dialog overlay for uncertain SMS resend")
	}

	// Dismiss overlay and test + 新短信 reset.
	doFyneUIAndWait(func() {
		for _, ov := range window.Canvas().Overlays().List() {
			ov.Hide()
		}
		ws.resetSMSCompose()
	})
	if ws.smsRecipientEntry.Text != "" || ws.smsBodyEntry.Text != "" || !ws.smsUncertainBanner.Hidden {
		t.Fatalf("+ 新短信 did not reset compose state: to=%q body=%q bannerHidden=%t",
			ws.smsRecipientEntry.Text, ws.smsBodyEntry.Text, ws.smsUncertainBanner.Hidden)
	}
	ws.mu.Lock()
	composing := ws.composeNewSMS
	selectedKey := ws.selectedConvoKey
	ws.mu.Unlock()
	if !composing || selectedKey != "" {
		t.Fatalf("resetSMSCompose left selectedConvoKey=%q composing=%t", selectedKey, composing)
	}
}

func startLocalTestDNSServer(t *testing.T) (string, func()) {
	t.Helper()
	tcpLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr := tcpLn.Addr().(*net.TCPAddr)
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: tcpAddr.Port})
	if err != nil {
		_ = tcpLn.Close()
		t.Fatal(err)
	}
	replyDNS := func(q []byte) []byte {
		if len(q) < 17 {
			return nil
		}
		off := 12
		for off < len(q) && q[off] != 0 {
			off += 1 + int(q[off])
		}
		if off+5 > len(q) {
			return nil
		}
		resp := make([]byte, 0, off+5+16)
		resp = append(resp, q[0], q[1], 0x81, 0x80, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00)
		resp = append(resp, q[12:off+5]...)
		resp = append(resp, 0xC0, 0x0C, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3C, 0x00, 0x04, 93, 184, 216, 34)
		return resp
	}
	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var lb [2]byte
				if _, err := io.ReadFull(conn, lb[:]); err != nil {
					return
				}
				q := make([]byte, int(binary.BigEndian.Uint16(lb[:])))
				if _, err := io.ReadFull(conn, q); err != nil {
					return
				}
				rep := replyDNS(q)
				if rep == nil {
					return
				}
				out := make([]byte, 2+len(rep))
				binary.BigEndian.PutUint16(out[:2], uint16(len(rep)))
				copy(out[2:], rep)
				_, _ = conn.Write(out)
			}(c)
		}
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, src, err := udpConn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if rep := replyDNS(buf[:n]); rep != nil {
				_, _ = udpConn.WriteToUDP(rep, src)
			}
		}
	}()
	return tcpLn.Addr().String(), func() {
		_ = tcpLn.Close()
		_ = udpConn.Close()
	}
}

func startLocalTestSOCKS5UDPServer(t *testing.T) (int, func()) {
	t.Helper()
	tcpLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var greet [2]byte
				if _, err := io.ReadFull(conn, greet[:]); err != nil {
					return
				}
				methods := make([]byte, int(greet[1]))
				if _, err := io.ReadFull(conn, methods); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00})

				var reqHdr [4]byte
				if _, err := io.ReadFull(conn, reqHdr[:]); err != nil {
					return
				}
				var host string
				switch reqHdr[3] {
				case 0x01:
					var ipb [4]byte
					if _, err := io.ReadFull(conn, ipb[:]); err != nil {
						return
					}
					host = net.IP(ipb[:]).String()
				case 0x03:
					var dl [1]byte
					if _, err := io.ReadFull(conn, dl[:]); err != nil {
						return
					}
					dom := make([]byte, int(dl[0]))
					if _, err := io.ReadFull(conn, dom); err != nil {
						return
					}
					host = string(dom)
				case 0x04:
					var ip6 [16]byte
					if _, err := io.ReadFull(conn, ip6[:]); err != nil {
						return
					}
					host = net.IP(ip6[:]).String()
				default:
					return
				}
				var pb [2]byte
				if _, err := io.ReadFull(conn, pb[:]); err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(pb[:]))

				switch reqHdr[1] {
				case 0x01: // CONNECT
					dst, err := net.DialTimeout("tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)), 3*time.Second)
					if err != nil {
						_, _ = conn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
						return
					}
					defer dst.Close()
					_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
					done := make(chan struct{}, 2)
					go func() { _, _ = io.Copy(dst, conn); done <- struct{}{} }()
					go func() { _, _ = io.Copy(conn, dst); done <- struct{}{} }()
					<-done
				case 0x03: // UDP ASSOCIATE
					relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
					if err != nil {
						return
					}
					defer relay.Close()
					rPort := relay.LocalAddr().(*net.UDPAddr).Port
					rep := []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, byte(rPort >> 8), byte(rPort)}
					_, _ = conn.Write(rep)

					go func() {
						var d [8]byte
						for {
							if _, e := conn.Read(d[:]); e != nil {
								_ = relay.Close()
								return
							}
						}
					}()

					outUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
					if err != nil {
						return
					}
					defer outUDP.Close()

					var clientAddr atomic.Pointer[net.UDPAddr]
					go func() {
						rb := make([]byte, 4096)
						for {
							n, src, rErr := outUDP.ReadFromUDP(rb)
							if rErr != nil {
								return
							}
							ca := clientAddr.Load()
							if ca == nil {
								continue
							}
							ip4 := src.IP.To4()
							pkt := make([]byte, 10+n)
							pkt[3] = 0x01
							copy(pkt[4:8], ip4)
							binary.BigEndian.PutUint16(pkt[8:10], uint16(src.Port))
							copy(pkt[10:], rb[:n])
							_, _ = relay.WriteToUDP(pkt, ca)
						}
					}()

					buf := make([]byte, 4096)
					for {
						n, src, rErr := relay.ReadFromUDP(buf)
						if rErr != nil {
							return
						}
						if n < 10 || buf[3] != 0x01 {
							continue
						}
						cp := &net.UDPAddr{IP: append(net.IP(nil), src.IP...), Port: src.Port}
						clientAddr.Store(cp)
						dstIP := net.IPv4(buf[4], buf[5], buf[6], buf[7])
						dstPort := int(binary.BigEndian.Uint16(buf[8:10]))
						_, _ = outUDP.WriteToUDP(buf[10:n], &net.UDPAddr{IP: dstIP, Port: dstPort})
					}
				}
			}(c)
		}
	}()

	return tcpLn.Addr().(*net.TCPAddr).Port, func() {
		_ = tcpLn.Close()
	}
}

func TestGuiWindowsLocalProxyPoolDPAPIIMEIBindingAndUDPProbe(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	dnsAddr, closeDNS := startLocalTestDNSServer(t)
	defer closeDNS()
	socksPort, closeSOCKS := startLocalTestSOCKS5UDPServer(t)
	defer closeSOCKS()

	pipeStub := &testLocalPipeStub{}
	pipeStub.status.Readers = []localReaderStatus{{
		ReaderName:   "EMV Smartcard Reader 0",
		ATRPresent:   true,
		CardPresent:  true,
		CardID:       "8944110000000002420",
		SharingState: "local",
	}}

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, pipeStub)
	defer cleanup()

	dpapiPath := filepath.Join(t.TempDir(), "local-proxy-pool.dpapi")
	var protectCalls atomic.Int32
	store := newDPAPIProxyPoolStore(
		dpapiPath,
		func(plain []byte) ([]byte, error) {
			protectCalls.Add(1)
			return protectUserDPAPI(plain)
		},
		unprotectUserDPAPI,
	)
	store.probeOpts = &clientproxy.ProbeOptions{
		DNSServers: []string{dnsAddr},
		CheckExit:  false,
		Timeout:    5 * time.Second,
	}
	ws.setProxyPoolStore(store)

	// Zero idle writes on load & render before first mutation.
	ws.refreshLocalStatusNow(t.Context())
	doFyneUIAndWait(func() {
		ws.renderNow()
	})
	if _, err := os.Stat(dpapiPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected zero idle writes before mutation, stat err=%v", err)
	}
	if got := strings.TrimSpace(ws.proxyIMEIEntry.Text); got != clientproxy.PresetDefaultIMEI {
		t.Fatalf("expected initial proxyIMEIEntry to pre-fill PresetDefaultIMEI %q, got %q", clientproxy.PresetDefaultIMEI, got)
	}

	// Tap "+ 添加代理" to verify modal opens cleanly, then dismiss.
	doFyneUIAndWait(func() {
		test.Tap(ws.proxyAddBtn)
	})
	var modalCount int
	doFyneUIAndWait(func() {
		modalCount = len(window.Canvas().Overlays().List())
		for _, ov := range window.Canvas().Overlays().List() {
			ov.Hide()
		}
	})
	if modalCount == 0 {
		t.Fatal("expected Add Local Proxy modal overlay")
	}

	// Upsert two profiles (1 SOCKS5 with secret password, 1 sing-box node URI) and probe UDP.
	const secretPass = "dpapi-never-plaintext-secret-9921"
	ukProf, err := store.UpsertProfile(clientproxy.Profile{
		Name:  "UK Local Node",
		Type:  clientproxy.ProfileTypeNode,
		Value: fmt.Sprintf("socks5://127.0.0.1:%d#UK%%20Local", socksPort),
	})
	if err != nil {
		t.Fatalf("UpsertProfile ukProf: %v", err)
	}
	authProf, err := store.UpsertProfile(clientproxy.Profile{
		Name:     "Auth SOCKS5",
		Type:     clientproxy.ProfileTypeSOCKS5,
		Server:   "127.0.0.1",
		Port:     socksPort,
		Username: "operator",
		Password: secretPass,
	})
	if err != nil {
		t.Fatalf("UpsertProfile authProf: %v", err)
	}

	// Verify DPAPI ciphertext on disk contains zero plaintext credentials and zero idle writes on identical upsert.
	diskBytes, err := os.ReadFile(dpapiPath)
	if err != nil {
		t.Fatalf("ReadFile dpapiPath: %v", err)
	}
	if bytes.Contains(diskBytes, []byte(secretPass)) || bytes.Contains(diskBytes, []byte("UK Local Node")) {
		t.Fatal("DPAPI proxy pool file leaked plaintext proxy fields on disk")
	}
	writesBeforeNoop := protectCalls.Load()
	if _, err := store.UpsertProfile(authProf); err != nil {
		t.Fatalf("idempotent UpsertProfile: %v", err)
	}
	if protectCalls.Load() != writesBeforeNoop {
		t.Fatalf("unchanged UpsertProfile triggered unnecessary DPAPI disk write (%d -> %d)", writesBeforeNoop, protectCalls.Load())
	}

	// Probe UDP over embedded sing-box bridge against local test SOCKS5 + DNS server.
	probeRes := store.ProbeProfile(t.Context(), ukProf, false)
	if !probeRes.OK || !probeRes.TCPOK || !probeRes.UDPOK {
		t.Fatalf("ProbeProfile failed: %+v", probeRes)
	}

	// Exercise GUI controls: refresh options, auto-target single PC/SC SIM, generate IMEI, select UK proxy, save binding.
	doFyneUIAndWait(func() {
		ws.invalidateProxyPoolRender()
	})
	doFyneUIAndWait(func() {
		test.Tap(ws.proxyGenIMEIBtn)
	})
	genIMEI := strings.TrimSpace(ws.proxyIMEIEntry.Text)
	if len(genIMEI) != 15 || clientproxy.ValidateIMEI(genIMEI) != nil {
		t.Fatalf("proxyGenIMEIBtn produced invalid IMEI %q", genIMEI)
	}

	var ukOptionLabel string
	for _, opt := range ws.proxyEgressSelect.Options {
		if strings.Contains(opt, "UK Local Node") {
			ukOptionLabel = opt
			break
		}
	}
	if ukOptionLabel == "" {
		t.Fatalf("UK Local Node missing from proxyEgressSelect options: %v", ws.proxyEgressSelect.Options)
	}
	doFyneUIAndWait(func() {
		ws.proxyEgressSelect.SetSelected(ukOptionLabel)
		test.Tap(ws.proxySaveBindingBtn)
	})

	// Verify persisted round-trip in a brand-new dpapiProxyPoolStore reading the encrypted file.
	reloaded := newDPAPIProxyPoolStore(dpapiPath, protectUserDPAPI, unprotectUserDPAPI)
	gotIMEI, gotProxyID, gotProf, err := reloaded.ResolveForCard("8944110000000002420", "")
	if err != nil || gotIMEI != genIMEI || gotProxyID != ukProf.ID || gotProf == nil {
		t.Fatalf("reloaded ResolveForCard mismatch: imei=%q proxyID=%q prof=%v err=%v", gotIMEI, gotProxyID, gotProf, err)
	}

	// Bound profile deletion must be refused until unbound.
	if err := reloaded.DeleteProfile(ukProf.ID); !errors.Is(err, clientproxy.ErrProfileInUse) {
		t.Fatalf("expected ErrProfileInUse deleting bound profile, got %v", err)
	}
	if err := reloaded.RemoveCardBinding("8944110000000002420"); err != nil {
		t.Fatalf("RemoveCardBinding: %v", err)
	}
	if err := reloaded.DeleteProfile(ukProf.ID); err != nil {
		t.Fatalf("DeleteProfile after unbind: %v", err)
	}

	// Fail-closed: corrupting DPAPI ciphertext must refuse reads and refuse overwrites.
	if err := os.WriteFile(dpapiPath, []byte("not-valid-dpapi-base64!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	corruptStore := newDPAPIProxyPoolStore(dpapiPath, protectUserDPAPI, unprotectUserDPAPI)
	if _, err := corruptStore.Snapshot(); err == nil {
		t.Fatal("expected Snapshot error on corrupt DPAPI file")
	}
	if err := corruptStore.SaveBinding("", genIMEI, clientproxy.ModeDirect); err == nil {
		t.Fatal("expected SaveBinding to fail closed rather than overwrite corrupt DPAPI file")
	}
}

func TestGuiWindowsCommsLayoutNoOverlapLiveDiagnosticsAndReadyLineSelection(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	pipeStub := &testLocalPipeStub{}
	pipeStub.status.Readers = []localReaderStatus{{
		ReaderName:   "Test USB Smart Card Reader 0",
		ATRPresent:   true,
		CardPresent:  true,
		CardID:       "8944300000000009876",
		SharingState: "local",
	}}

	ctrl, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, pipeStub)
	defer cleanup()
	ws.setProxyPoolStore(newDPAPIProxyPoolStore(filepath.Join(t.TempDir(), "proxy-pool.dpapi"), protectUserDPAPI, unprotectUserDPAPI))
	ws.refreshLocalStatusNow(t.Context())

	// 1. Seed initial unauthenticated snapshot so ctrl.lastSnapshotValue is populated.
	doFyneUIAndWait(func() {
		window.Resize(fyne.NewSize(820, 640))
		ctrl.renderSnapshot(map[string]any{
			"service": map[string]any{"state": "running", "installed": true},
		})
	})
	if !strings.Contains(ctrl.diagnosticText, `"operator_authenticated": false`) {
		t.Fatalf("expected initial unauthenticated diagnostics, got: %s", ctrl.diagnosticText)
	}

	// 2. Authenticate and apply a WSS snapshot with an offline line sorted alphabetically
	// before a VoWiFi-ready line, WITHOUT calling ctrl.renderSnapshot again.
	ws.comms.mu.Lock()
	ws.comms.authenticated = true
	ws.comms.username = "operator1"
	ws.comms.wsState = "connected"
	ws.comms.mu.Unlock()
	ws.comms.applyBrowserSnapshot(browserSnapshot{
		Type: "browser.snapshot",
		At:   time.Now().UTC(),
		Catalog: linecatalog.Snapshot{
			Lines: []linecatalog.Line{
				{
					ID:      "line-alpha",
					Name:    "Alpha Offline",
					Enabled: true,
					CardID:  "8944110000000001111",
				},
				{
					ID:      "line-zulu",
					Name:    "Zulu Ready",
					Enabled: true,
					CardID:  "8944300000000009876",
					SIM:     linecatalog.SIMConfig{MSISDN: "+447700900123"},
				},
			},
		},
		Lines: []browserLineProjection{
			{
				LineID: "line-alpha",
				Operations: map[string]state.Readiness{
					"vowifi_call": {Ready: false},
					"vowifi_sms":  {Ready: false},
				},
			},
			{
				LineID: "line-zulu",
				Operations: map[string]state.Readiness{
					"vowifi_call": {Ready: true},
					"vowifi_sms":  {Ready: true},
				},
			},
		},
	})

	doFyneUIAndWait(func() {
		ws.renderNow()
		_ = test.LaidOutObjects(window.Content())
	})

	// 3. Verify live diagnostics refreshed without needing another loadSnapshot().
	if !strings.Contains(ctrl.diagnosticText, `"operator_authenticated": true`) ||
		!strings.Contains(ctrl.diagnosticText, `"line_count": 2`) {
		t.Errorf("LIVE_DIAGNOSTICS: diagnosticText remained stale after login/WSS snapshot:\n%s", ctrl.diagnosticText)
	}

	// 4. Verify ready-first line auto-selection and rich dropdown formatting.
	ws.mu.Lock()
	selectedID := ws.selectedLineID
	ws.mu.Unlock()
	if selectedID != "line-zulu" {
		t.Errorf("READY_LINE_SELECT: expected ready line 'line-zulu' auto-selected over offline 'line-alpha', got %q", selectedID)
	}
	for _, want := range []string{"Zulu Ready", "+447700900123", "894430…9876", "[VoWiFi 就绪]"} {
		if !strings.Contains(ws.lineSelect.Selected, want) {
			t.Errorf("READY_LINE_SELECT: lineSelect label %q missing %q", ws.lineSelect.Selected, want)
		}
	}
	if ws.callBtn.Disabled() {
		t.Error("READY_LINE_SELECT: call button stayed disabled despite auto-selecting a VoWiFi-ready line")
	}

	// 5. Verify header operator chip does not collapse or overlap unreadSMSBtn.
	var chipMinW, chipRight, smsLeft float32
	doFyneUIAndWait(func() {
		chipMinW = ws.operatorChip.MinSize().Width
		drv := fyne.CurrentApp().Driver()
		chipPos := drv.AbsolutePositionForObject(ws.operatorChip)
		smsPos := drv.AbsolutePositionForObject(ws.unreadSMSBtn)
		chipRight = chipPos.X + ws.operatorChip.Size().Width
		smsLeft = smsPos.X
	})
	if ws.operatorChip.Wrapping != fyne.TextWrapOff || chipMinW < 80 || chipRight > smsLeft+1 {
		t.Errorf("HEADER_OVERLAP: operatorChip collapsed or overlapped unreadSMSBtn (wrapping=%v minW=%.1f chipRight=%.1f smsLeft=%.1f)",
			ws.operatorChip.Wrapping, chipMinW, chipRight, smsLeft)
	}

	// 6. Verify '设备与4G' proxy pool form label does not overlap proxyCardSelect.
	var proxySelectX float32
	doFyneUIAndWait(func() {
		ws.tabsRef.Select(ws.devicesTab)
		window.Resize(fyne.NewSize(820, 640))
		_ = test.LaidOutObjects(window.Content())
		proxySelectX = fyne.CurrentApp().Driver().AbsolutePositionForObject(ws.proxyCardSelect).X
	})
	if proxySelectX < 80 {
		t.Errorf("PROXY_FORM_OVERLAP: proxyCardSelect started at X=%.1f, overlapping left label", proxySelectX)
	}

	// 7. Verify '连接与服务' tab does not nest VScroll inside VScroll and savedInfo is not collapsed.
	var scrollCount int
	var countScrolls func(fyne.CanvasObject)
	countScrolls = func(obj fyne.CanvasObject) {
		if obj == nil {
			return
		}
		switch typed := obj.(type) {
		case *container.Scroll:
			scrollCount++
			countScrolls(typed.Content)
		case *fyne.Container:
			for _, child := range typed.Objects {
				countScrolls(child)
			}
		}
	}
	var savedInfoH float32
	doFyneUIAndWait(func() {
		ws.tabsRef.Select(ws.connectionTab)
		window.Resize(fyne.NewSize(820, 640))
		_ = test.LaidOutObjects(window.Content())
		countScrolls(ws.connectionTab.Content)
		savedInfoH = ctrl.savedInfo.Size().Height
	})
	if scrollCount != 1 {
		t.Errorf("NESTED_VSCROLL: expected exactly 1 Scroll container in connectionTab, got %d", scrollCount)
	}
	if savedInfoH < 40 {
		t.Errorf("NESTED_VSCROLL: ctrl.savedInfo collapsed to height %.1f", savedInfoH)
	}
}

func TestGuiWindowsCommsLocalVoWiFiOfflineAndExplicitReselection(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	// Populate two offline local VoWiFi sessions without any Core login.
	ws.localVoWiFi.mu.Lock()
	ws.localVoWiFi.sessions["Reader A"] = &localVoWiFiRuntime{
		readerName: "Reader A",
		lineID:     localVoWiFiLineID("Reader A"),
		done:       make(chan struct{}),
		state: localVoWiFiSessionState{
			LineID:     localVoWiFiLineID("Reader A"),
			ReaderName: "Reader A",
			ICCID:      "8944300000000000001",
			MSISDN:     "+447700900001",
			State:      "registered",
		},
	}
	ws.localVoWiFi.sessions["Reader B"] = &localVoWiFiRuntime{
		readerName: "Reader B",
		lineID:     localVoWiFiLineID("Reader B"),
		done:       make(chan struct{}),
		state: localVoWiFiSessionState{
			LineID:     localVoWiFiLineID("Reader B"),
			ReaderName: "Reader B",
			ICCID:      "8944300000000000002",
			MSISDN:     "+447700900002",
			State:      "registered",
		},
	}
	ws.localVoWiFi.mu.Unlock()

	ws.mu.Lock()
	ws.selectedLineID = localVoWiFiLineID("Reader A")
	ws.selectedLineSource = "local"
	ws.userSelectedLine = true
	ws.mu.Unlock()

	doFyneUIAndWait(func() {
		ws.renderNow()
		_ = test.LaidOutObjects(window.Content())
	})
	if ws.callBtn.Disabled() {
		t.Fatal("offline local VoWiFi registered line must enable dial button without Core login")
	}
	if !strings.Contains(ws.lineSelect.Selected, "[本机 VoWiFi]") {
		t.Fatalf("selected local line label %q missing [本机 VoWiFi] badge", ws.lineSelect.Selected)
	}

	// Remove Reader A -> H12 must require explicit reselection and NEVER silently switch to Reader B.
	ws.localVoWiFi.mu.Lock()
	delete(ws.localVoWiFi.sessions, "Reader A")
	ws.localVoWiFi.mu.Unlock()

	doFyneUIAndWait(func() {
		ws.renderNow()
	})
	ws.mu.Lock()
	missing := ws.selectedLineMissing
	stillID := ws.selectedLineID
	ws.mu.Unlock()
	if !missing || stillID != localVoWiFiLineID("Reader A") {
		t.Fatalf("H12 violated: disappearing selected line must stay flagged missing instead of silently switching (missing=%t selected=%q)", missing, stillID)
	}
	if !ws.callBtn.Disabled() || !ws.smsSendBtn.Disabled() {
		t.Fatal("H12 violated: call and SMS buttons must remain disabled while selected line is missing")
	}
}

func TestGuiWindowsCommsAttentionBadgesMissedCallAndOTPButton(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	attn := ws.getAttentionStore()
	// Seed baseline: historical message must NOT increment unread counts.
	if err := attn.SeedSourceSMS("local", []string{"sms-old"}); err != nil {
		t.Fatalf("SeedSourceSMS: %v", err)
	}
	if smsCount, missedCount, _ := attn.Counts(); smsCount != 0 || missedCount != 0 {
		t.Fatalf("baseline seed produced phantom unread counts: sms=%d missed=%d", smsCount, missedCount)
	}

	// Record new incoming OTP SMS in local journal + attention store.
	rec := providermessages.Record{
		Event: providermessages.Event{
			SchemaVersion: 1,
			EventID:       "sms-otp-1",
			LineID:        localVoWiFiLineID("Reader A"),
			Kind:          providermessages.KindReceived,
			Sender:        "+447700900777",
			Body:          "Your verification code is 482910. Valid for 5 minutes.",
			ObservedAt:    time.Now().UTC(),
		},
		Transport:  "vowifi",
		ReceivedAt: time.Now().UTC(),
	}
	if err := ws.getLocalJournalsStore().UpsertMessage(rec); err != nil {
		t.Fatalf("UpsertMessage: %v", err)
	}
	threadKey := conversationThreadKey("local", localVoWiFiLineID("Reader A"), "", "vowifi", "+447700900777")
	if added, err := attn.RecordIncomingSMS("local", rec.Event.EventID, threadKey); err != nil || !added {
		t.Fatalf("RecordIncomingSMS: added=%t err=%v", added, err)
	}

	// Simulate ringing -> missed transition.
	ringItem := incomingCallItem{
		EventKey: "local:Reader A|call-ring-1",
		Source:   "local",
		LineID:   localVoWiFiLineID("Reader A"),
		CallID:   "call-ring-1",
		Caller:   "+447700900888",
	}
	if _, err := attn.TrackRingingAndDetectMissed("local", []incomingCallItem{ringItem}, nil); err != nil {
		t.Fatalf("TrackRingingAndDetectMissed(ring): %v", err)
	}
	missed, err := attn.TrackRingingAndDetectMissed("local", nil, nil)
	if err != nil || len(missed) != 1 {
		t.Fatalf("expected 1 missed call transition, got %d (err=%v)", len(missed), err)
	}

	ws.mu.Lock()
	ws.selectedConvoKey = threadKey
	ws.mu.Unlock()

	doFyneUIAndWait(func() {
		ws.renderNow()
		_ = test.LaidOutObjects(window.Content())
	})
	if !strings.Contains(ws.commsTab.Text, "(2)") {
		t.Fatalf("dynamic commsTab badge = %q, want (2)", ws.commsTab.Text)
	}
	if ws.unreadSMSBtn.Text != "未读短信: 1" || ws.missedCallsBtn.Text != "未接来电: 1" {
		t.Fatalf("header attention buttons = (%q, %q), want (未读短信: 1, 未接来电: 1)", ws.unreadSMSBtn.Text, ws.missedCallsBtn.Text)
	}

	// Verify 1-click OTP copy button rendered in threadBox.
	foundOTPBtn := false
	doFyneUIAndWait(func() {
		for _, obj := range test.LaidOutObjects(ws.threadBox) {
			if btn, ok := obj.(*widget.Button); ok && strings.Contains(btn.Text, "复制验证码: 482910") {
				foundOTPBtn = true
			}
		}
	})
	if !foundOTPBtn {
		t.Fatal("expected [复制验证码: 482910] button in SMS thread view")
	}

	// Per-thread SMS clear must drop unread SMS count to 0 while keeping missed call at 1.
	if cleared, err := attn.ClearThreadSMS(threadKey); err != nil || !cleared {
		t.Fatalf("ClearThreadSMS: cleared=%t err=%v", cleared, err)
	}
	doFyneUIAndWait(func() {
		ws.renderNow()
	})
	if !strings.Contains(ws.commsTab.Text, "(1)") || ws.unreadSMSBtn.Text != "未读短信: 0" || ws.missedCallsBtn.Text != "未接来电: 1" {
		t.Fatalf("after per-thread clear: tab=%q sms=%q missed=%q", ws.commsTab.Text, ws.unreadSMSBtn.Text, ws.missedCallsBtn.Text)
	}

	// M4: Mixed owned Core (including legacy 3-part empty-CardID thread) + local unread state while unauthenticated:
	// Fyne header clear buttons MUST clear ONLY local items and preserve owned hidden Core records for subsequent authenticated readback.
	fyneOwnerKey := desktopCoreOwnerKey("https://core.invalid:8443", "acct-1", "usr-owner", "owner", "owner")
	fyneScope := coreNotifyScope{
		BaseURL:        "https://core.invalid:8443",
		Operator:       "owner",
		AccountID:      "acct-1",
		PrincipalID:    "usr-owner",
		Role:           "owner",
		OwnerKey:       fyneOwnerKey,
		AuthSessionGen: 1,
	}
	if err := attn.ApplyCoreAuthTransition(fyneScope); err != nil {
		t.Fatalf("ApplyCoreAuthTransition(login): %v", err)
	}
	coreLegacyThread := conversationThreadKey("core", "hosted-fyne", "", "vowifi", "+447700900555")
	if _, err := attn.RecordIncomingSMSForSession("core", fyneScope, "core-fyne-sms-1", coreLegacyThread); err != nil {
		t.Fatalf("RecordIncomingSMSForSession(core): %v", err)
	}
	if _, err := attn.RecordMissedCallForSession("core", fyneScope, "core-fyne-missed-1", time.Now().UTC()); err != nil {
		t.Fatalf("RecordMissedCallForSession(core): %v", err)
	}
	// Transition to session-expired / logged-out (preserves owned Core records on disk while hiding them in UI).
	if err := attn.ApplyCoreAuthTransition(coreNotifyScope{AuthSessionGen: 2}); err != nil {
		t.Fatalf("ApplyCoreAuthTransition(expired): %v", err)
	}
	if _, err := attn.RecordIncomingSMS("local", "local-fyne-sms-2", threadKey); err != nil {
		t.Fatalf("RecordIncomingSMS(local 2): %v", err)
	}
	doFyneUIAndWait(func() {
		ws.renderNow()
	})
	if ws.unreadSMSBtn.Text != "未读短信: 1" || ws.missedCallsBtn.Text != "未接来电: 1" {
		t.Fatalf("unauthenticated Fyne badges leaked Core records: sms=%q missed=%q", ws.unreadSMSBtn.Text, ws.missedCallsBtn.Text)
	}
	doFyneUIAndWait(func() {
		test.Tap(ws.unreadSMSBtn)
		test.Tap(ws.missedCallsBtn)
	})
	if ws.unreadSMSBtn.Text != "未读短信: 0" || ws.missedCallsBtn.Text != "未接来电: 0" {
		t.Fatalf("after unauthenticated Fyne clear: sms=%q missed=%q, want (0, 0)", ws.unreadSMSBtn.Text, ws.missedCallsBtn.Text)
	}
	// Re-authenticate same owner and confirm hidden Core items survived unauthenticated Fyne clear.
	fyneScopeReauth := fyneScope
	fyneScopeReauth.AuthSessionGen = 3
	if err := attn.ApplyCoreAuthTransition(fyneScopeReauth); err != nil {
		t.Fatalf("ApplyCoreAuthTransition(reauth): %v", err)
	}
	if smsAuth, missedAuth, _ := attn.CountsForAuth(true); smsAuth != 1 || missedAuth != 1 {
		t.Fatalf("unauthenticated Fyne clear wiped hidden Core items: auth counts=(sms=%d missed=%d), want (1, 1)", smsAuth, missedAuth)
	}
}

func TestGuiWindowsCommsNotifyDedupCooldownAndSessionRemoteOptIn(t *testing.T) {
	var deliveries []clientnotify.DeliverRequest
	var mu sync.Mutex
	path := filepath.Join(t.TempDir(), "local-notify.dpapi")
	deliverFn := func(_ context.Context, req clientnotify.DeliverRequest, _ clientnotify.DeliverOptions) clientnotify.DeliverResult {
		mu.Lock()
		deliveries = append(deliveries, req)
		mu.Unlock()
		return clientnotify.DeliverResult{OK: true, Channel: req.Channel, Code: "ok", HTTPStatus: 200}
	}

	eng := newDesktopNotifyEngine(path, protectUserDPAPI, unprotectUserDPAPI, deliverFn, nil)
	cfg := defaultDesktopNotifyConfig()
	cfg.Enabled = true
	cfg.TelegramEnabled = true
	cfg.Telegram = clientnotify.TelegramConfig{BotToken: "123456:SECRET_TOKEN", ChatID: "99999"}
	cfg.EmailEnabled = true
	cfg.Email = clientnotify.EmailConfig{Host: "smtp.example.invalid", Port: 587, From: "a@example.invalid", To: "b@example.invalid"}
	if err := eng.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Local SMS fans out to both Telegram and Email once; duplicate event key is deduplicated before fan-out.
	ev := desktopNotifyEvent{DedupKey: "sms:1", Source: "local", Kind: "incoming_sms", Title: "SMS", Body: "code 123456"}
	if res := eng.Dispatch(t.Context(), ev); len(res) != 2 {
		t.Fatalf("first dispatch delivered %d channels, want 2", len(res))
	}
	if res := eng.Dispatch(t.Context(), ev); len(res) != 0 {
		t.Fatalf("duplicate event delivered %d channels, want 0", len(res))
	}

	// Core remote event blocked by default (session-only opt-in scoped to auth session).
	scopeA := coreNotifyScope{BaseURL: "https://core.invalid:8443", Operator: "alice", AuthSessionGen: 1}
	eng.SyncCoreScope(scopeA)
	coreEv := desktopNotifyEvent{DedupKey: "core:sms:1", Source: "core", CoreScope: scopeA, Kind: "incoming_sms", Title: "Core SMS", Body: "hi"}
	if res := eng.Dispatch(t.Context(), coreEv); len(res) != 0 {
		t.Fatalf("core event forwarded while forwardRemoteEvents=false: got %d", len(res))
	}
	eng.SetForwardRemoteEvents(scopeA, true)
	if res := eng.Dispatch(t.Context(), coreEv); len(res) != 2 {
		t.Fatalf("core event after session opt-in delivered %d, want 2", len(res))
	}
	// Reloading engine must reset forwardRemoteEvents to false (never persisted).
	reloaded := newDesktopNotifyEngine(path, protectUserDPAPI, unprotectUserDPAPI, deliverFn, nil)
	if reloaded.ForwardRemoteEnabledFor(scopeA) {
		t.Fatal("forwardRemoteEvents must remain session-scoped and default to false after restart")
	}

	// Fault alert cooldown (60s) suppresses immediate repeat.
	fault := desktopNotifyEvent{DedupKey: "fault:reader0", Source: "local", Kind: "fault_alert", Title: "Fault", Body: "dropped"}
	if res := eng.Dispatch(t.Context(), fault); len(res) != 2 {
		t.Fatalf("initial fault alert delivered %d, want 2", len(res))
	}
	if res := eng.Dispatch(t.Context(), fault); len(res) != 0 {
		t.Fatalf("immediate repeat fault alert ignored cooldown: delivered %d", len(res))
	}

	// Verify receipts never leak BotToken or raw SMS body.
	rawReceipts, _ := json.Marshal(eng.Receipts())
	if strings.Contains(string(rawReceipts), "SECRET_TOKEN") || strings.Contains(string(rawReceipts), "code 123456") {
		t.Fatalf("allowlisted delivery receipts leaked secret or SMS body: %s", string(rawReceipts))
	}
}

func TestGuiWindowsCommsESIMDeleteRetainsNotificationArchive(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()

	pipe := &testLocalPipeStub{
		esimProfiles: []agentlink.EUICCProfileFact{
			{ICCID: "8944300000000000099", Nickname: "Disposable Test", ServiceProviderName: "TestTel", State: agentlink.EUICCProfileDisabled},
		},
	}
	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, pipe)
	defer cleanup()

	st := localESIMState{
		ReaderName:          "Alcorlink USB Smart Card Reader 0",
		SessionGeneration:   "gen-1-o2",
		OwnershipGeneration: 2,
		EID:                 "89049032005008882600000000000001",
	}
	if _, err := ws.deleteLocalESIMProfile(t.Context(), st, pipe.esimProfiles[0], "0099"); err != nil {
		t.Fatalf("deleteLocalESIMProfile: %v", err)
	}
	if pipe.esimDeleteCalls != 1 {
		t.Fatalf("expected 1 physical ES10c delete call, got %d", pipe.esimDeleteCalls)
	}
	if pipe.esimRemoveCalls != 0 {
		t.Fatalf("ESIM_FINAL violated: delete flow called EUICCNotificationRemove %d times", pipe.esimRemoveCalls)
	}
	if pipe.esimArchiveCalls < 1 {
		t.Fatalf("expected post-delete EUICCNotificationArchive call, got %d", pipe.esimArchiveCalls)
	}
	archived, err := ws.getESIMStore().ListByEID(st.EID)
	if err != nil || len(archived) != 1 {
		t.Fatalf("archived delete notifications = %+v (err=%v), want 1", archived, err)
	}
	if !archived[0].RetainPermanently || !archived[0].RetainedOnCard || archived[0].Operation != "delete" || archived[0].PayloadSHA256 == "" || archived[0].PayloadB64 == "" {
		t.Fatalf("archived delete notification missing ESIM_FINAL retention or payload/hash: %+v", archived[0])
	}
}

func TestGuiWindowsFormatMediaStartErrorPreservesNonTimeoutHandshakeFailure(t *testing.T) {
	// 1. Pre-ready WebSocket/handshake failure with zero audio callbacks MUST NOT
	//    be misclassified as a local audio device callback or silent microphone failure.
	handshakeErr := errors.New("media WSS rejected handshake: HTTP 403")
	gotHandshake := formatMediaStartError(handshakeErr, desktopmedia.AudioStats{})
	if strings.Contains(gotHandshake.Error(), "未产生采集/播放回调") || strings.Contains(gotHandshake.Error(), "未检测到麦克风有效输入信号") {
		t.Fatalf("handshake failure misclassified as audio timeout: %v", gotHandshake)
	}
	if !errors.Is(gotHandshake, handshakeErr) {
		t.Fatalf("handshake failure did not preserve wrapped cause: %v", gotHandshake)
	}

	// 2. Context cancellation with callbacks started but zero uplink signal MUST NOT
	//    be misclassified as a silent microphone.
	gotCancel := formatMediaStartError(context.Canceled, desktopmedia.AudioStats{
		CaptureCallbacks:  4,
		PlaybackCallbacks: 4,
	})
	if strings.Contains(gotCancel.Error(), "未检测到麦克风有效输入信号") || !errors.Is(gotCancel, context.Canceled) {
		t.Fatalf("context cancellation misclassified: %v", gotCancel)
	}

	// 3. ReadyTimeout with zero callbacks reports missing audio callbacks.
	timeoutNoCB := formatMediaStartError(fmt.Errorf("%w (capture=0 playback=0)", desktopmedia.ErrReadyTimeout), desktopmedia.AudioStats{})
	if !strings.Contains(timeoutNoCB.Error(), "未产生采集/播放回调") || !errors.Is(timeoutNoCB, desktopmedia.ErrReadyTimeout) {
		t.Fatalf("zero-callback timeout not classified: %v", timeoutNoCB)
	}

	// 4. ReadyTimeout with callbacks present but zero uplink signal reports silent mic & peak.
	timeoutSilent := formatMediaStartError(fmt.Errorf("%w (capture=20 playback=20 uplink_signal=0 input_peak=3)", desktopmedia.ErrReadyTimeout), desktopmedia.AudioStats{
		CaptureCallbacks:  20,
		PlaybackCallbacks: 20,
		InputPeak:         3,
	})
	if !strings.Contains(timeoutSilent.Error(), "未检测到麦克风有效输入信号，峰值 3") || !errors.Is(timeoutSilent, desktopmedia.ErrReadyTimeout) {
		t.Fatalf("silent-mic timeout not classified: %v", timeoutSilent)
	}
}

func TestGuiWindowsCommsHostedAndCellularSMSStrictCoreContract(t *testing.T) {
	catalog, err := linecatalog.Open(filepath.Join(t.TempDir(), "catalog.db"), time.Second)
	if err != nil {
		t.Fatalf("linecatalog.Open() = %v", err)
	}
	defer catalog.Close()

	hostedCard := "89860123801493160866"
	hostedLine, _, err := catalog.UpsertHostedLineFromReport(linecatalog.HostedLineUpsert{
		CardID:       hostedCard,
		ProviderKind: string(telephony.ProviderPhoneLinkInternalSIM),
		HostAgentID:  "android-25b581a7-28b4-4704-9a4d-d5d6121abbcb",
		DisplayName:  "小米移动",
	})
	if err != nil {
		t.Fatalf("UpsertHostedLineFromReport() = %v", err)
	}

	dispatcher := &stubCoreHostedSMSDispatcher{}
	pcHandler, err := providercontrol.NewHandler(
		mediaauth.NewProviderDirectory(),
		catalog,
		nil,
		providercontrol.WithHostedSMSDispatcher(dispatcher),
	)
	if err != nil {
		t.Fatalf("providercontrol.NewHandler() = %v", err)
	}

	var cellularCalls atomic.Int32
	mux := http.NewServeMux()
	mux.Handle("POST /v1/lines/{lineID}/vowifi/{operation...}", pcHandler)
	mux.HandleFunc("POST /v1/lines/{lineID}/cellular/messages", func(w http.ResponseWriter, r *http.Request) {
		var req cellularmessages.SendRequest
		if err := httpx.DecodeStrictJSONContentType(w, r, 20<<10, &req); err != nil {
			httpx.WriteErrorCode(w, http.StatusBadRequest, "invalid_cellular_sms_submit")
			return
		}
		cellularCalls.Add(1)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"code": "cellular_sms_submitted", "message_id": req.MessageID})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{})
	})

	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	smsReady := true
	ws.comms.mu.Lock()
	ws.comms.authenticated = true
	ws.comms.authSessionGen = 1
	ws.comms.baseURL = srv.URL
	ws.comms.origin = srv.URL
	ws.comms.httpClient = srv.Client()
	ws.comms.sessionToken = "test-session-token"
	ws.comms.csrfToken = "test-csrf-token"
	ws.comms.catalog = linecatalog.Snapshot{
		Lines: []linecatalog.Line{
			{ID: hostedLine.ID, Name: "小米移动", CardID: hostedCard, Enabled: true},
			{ID: "line-cell-1", Name: "HK 4G", CardID: "8985230000000003089", Enabled: true},
		},
	}
	ws.comms.hostedLineMeta = map[string]hostedLineMetadata{
		hostedLine.ID: {
			LineID:            hostedLine.ID,
			CardID:            hostedCard,
			ExecutionMode:     "agent_hosted",
			Management:        "host_only",
			HostAgentID:       "android-25b581a7-28b4-4704-9a4d-d5d6121abbcb",
			ProviderKind:      string(telephony.ProviderPhoneLinkInternalSIM),
			ExecutionRevision: 3,
			PresenceState:     "ready",
			SMSReady:          &smsReady,
		},
		"line-cell-1": {
			LineID:            "line-cell-1",
			CardID:            "8985230000000003089",
			ExecutionMode:     "core_managed",
			ExecutionRevision: 4,
		},
	}
	ws.comms.mu.Unlock()

	// 1. Mismatched local expected_host_agent_id must fail closed locally without hitting Core.
	if err := ws.comms.SendSMSWithFence(context.Background(), hostedLine.ID, "vowifi", "+8615970220828", "blocked", desktopCoreSMSSendFence{
		ExpectedCardID:            hostedCard,
		ExpectedExecutionMode:     "agent_hosted",
		ExpectedExecutionRevision: 3,
		ExpectedHostAgentID:       "android-wrong-host",
	}); !errors.Is(err, errHostedSMSHostMismatch) {
		t.Fatalf("expected local errHostedSMSHostMismatch, got %v", err)
	}
	if called, _ := dispatcher.snapshot(); called != 0 {
		t.Fatalf("expected 0 Core calls on local host mismatch, got %d", called)
	}

	// 2. Valid agent_hosted PhoneLink SMS must succeed against real providercontrol.Handler
	//    without triggering HTTP 400 invalid_request, and immediately project into
	//    Snapshot().Conversations at ResolveCoreSMSThreadKey before /v1/messages delta runs.
	if err := ws.comms.SendSMSWithFence(context.Background(), hostedLine.ID, "auto", "+8615970220828", "8939 2 0828", desktopCoreSMSSendFence{
		ExpectedCardID:            hostedCard,
		ExpectedExecutionMode:     "agent_hosted",
		ExpectedExecutionRevision: 3,
		ExpectedHostAgentID:       "android-25b581a7-28b4-4704-9a4d-d5d6121abbcb",
	}); err != nil {
		t.Fatalf("hosted SendSMSWithFence failed against real strict Core handler: %v", err)
	}
	if called, last := dispatcher.snapshot(); called != 1 || last.ExpectedExecutionRevision != 3 || last.Recipient != "+8615970220828" {
		t.Fatalf("unexpected hosted SMS dispatch: called=%d last=%+v", called, last)
	}
	hostedThreadKey := ws.comms.ResolveCoreSMSThreadKey(hostedLine.ID, "auto", "+8615970220828", hostedCard)
	snapAfterSend := ws.comms.Snapshot()
	var foundHostedConv *smsConversation
	for i := range snapAfterSend.Conversations {
		if snapAfterSend.Conversations[i].Key == hostedThreadKey {
			foundHostedConv = &snapAfterSend.Conversations[i]
			break
		}
	}
	if foundHostedConv == nil || len(foundHostedConv.Messages) != 1 || foundHostedConv.Messages[0].State != "submitted" || foundHostedConv.Messages[0].Body != "8939 2 0828" {
		t.Fatalf("expected immediate projected hosted thread %q with submitted bubble, got %+v", hostedThreadKey, foundHostedConv)
	}

	// 2b. When Core /v1/messages later arrives with submitted (empty State + DeliveryState=submitted)
	//     and a KindDelivery delivered receipt, Snapshot().Conversations must reconcile without
	//     duplicating the bubble and show State="delivered".
	nowRec := time.Now().UTC()
	ws.comms.mu.Lock()
	ws.comms.messages = []providermessages.Record{
		{
			Event: providermessages.Event{
				EventID:       "core-sub-1",
				LineID:        hostedLine.ID,
				Kind:          providermessages.KindSubmitted,
				MessageID:     "core-hosted-msg-1",
				Part:          1,
				Recipient:     "+8615970220828",
				Body:          "8939 2 0828",
				DeliveryState: "submitted",
				ObservedAt:    nowRec,
			},
			Transport:  "vowifi",
			ReceivedAt: nowRec,
			CardID:     hostedCard,
		},
		{
			Event: providermessages.Event{
				EventID:       "core-del-1",
				LineID:        hostedLine.ID,
				Kind:          providermessages.KindDelivery,
				MessageID:     "core-hosted-msg-1",
				Part:          1,
				State:         "delivered",
				DeliveryState: "delivered",
				ObservedAt:    nowRec.Add(5 * time.Second),
			},
			Transport:  "vowifi",
			ReceivedAt: nowRec.Add(5 * time.Second),
			CardID:     hostedCard,
		},
	}
	ws.comms.pruneSMSJournalLocked()
	ws.comms.mu.Unlock()
	snapDelivered := ws.comms.Snapshot()
	foundHostedConv = nil
	for i := range snapDelivered.Conversations {
		if snapDelivered.Conversations[i].Key == hostedThreadKey {
			foundHostedConv = &snapDelivered.Conversations[i]
			break
		}
	}
	if foundHostedConv == nil || len(foundHostedConv.Messages) != 1 || foundHostedConv.Messages[0].State != "delivered" {
		t.Fatalf("expected reconciled delivered bubble on %q, got %+v", hostedThreadKey, foundHostedConv)
	}

	// 3. Cellular SMS must succeed against strict cellularmessages.SendRequest decoding
	//    even when metadata carries a non-zero ExecutionRevision, and project on the
	//    Core-managed thread key matching /v1/messages (no CardID split).
	if err := ws.comms.SendSMSWithFence(context.Background(), "line-cell-1", "cellular", "+8615970220828", "hello 4g", desktopCoreSMSSendFence{
		ExpectedCardID:        "8985230000000003089",
		ExpectedExecutionMode: "core_managed",
	}); err != nil {
		t.Fatalf("cellular SendSMSWithFence failed against strict cellularmessages decoder: %v", err)
	}
	if cellularCalls.Load() != 1 {
		t.Fatalf("expected 1 cellular SMS call, got %d", cellularCalls.Load())
	}
	cellThreadKey := ws.comms.ResolveCoreSMSThreadKey("line-cell-1", "cellular", "+8615970220828", "8985230000000003089")
	if want := conversationThreadKey("core", "line-cell-1", "", "cellular", "+8615970220828"); cellThreadKey != want {
		t.Fatalf("cellular thread key = %q, want %q", cellThreadKey, want)
	}

	// 4. Definite Core rejection (e.g. HTTP 400) projects a visible failed bubble into
	//    Snapshot().Conversations, and a subsequent retry mints a fresh OperationID.
	ws.comms.mu.Lock()
	ws.comms.hostedLineMeta["line-fail-1"] = hostedLineMetadata{
		LineID:        "line-fail-1",
		CardID:        "8985230000000009999",
		ExecutionMode: "core_managed",
	}
	ws.comms.catalog.Lines = append(ws.comms.catalog.Lines, linecatalog.Line{
		ID: "line-fail-1", Name: "Fail Line", CardID: "8985230000000009999", Enabled: true,
	})
	ws.comms.mu.Unlock()
	if err := ws.comms.SendSMSWithFence(context.Background(), "line-fail-1", "vowifi", "+8615970220828", "will fail", desktopCoreSMSSendFence{
		ExpectedCardID:        "8985230000000009999",
		ExpectedExecutionMode: "core_managed",
	}); err == nil {
		t.Fatal("expected unregistered line-fail-1 to fail against Core handler")
	}
	failThreadKey := ws.comms.ResolveCoreSMSThreadKey("line-fail-1", "vowifi", "+8615970220828", "8985230000000009999")
	snapFailed := ws.comms.Snapshot()
	var foundFailConv *smsConversation
	for i := range snapFailed.Conversations {
		if snapFailed.Conversations[i].Key == failThreadKey {
			foundFailConv = &snapFailed.Conversations[i]
			break
		}
	}
	if foundFailConv == nil || len(foundFailConv.Messages) != 1 || foundFailConv.Messages[0].State != "failed" || strings.TrimSpace(foundFailConv.Messages[0].Error) == "" {
		t.Fatalf("expected failed projected bubble with error on %q, got %+v", failThreadKey, foundFailConv)
	}
	firstFailOpID := foundFailConv.Messages[0].OperationID
	_ = ws.comms.SendSMSWithFence(context.Background(), "line-fail-1", "vowifi", "+8615970220828", "will fail", desktopCoreSMSSendFence{
		ExpectedCardID:        "8985230000000009999",
		ExpectedExecutionMode: "core_managed",
	})
	snapRetry := ws.comms.Snapshot()
	for i := range snapRetry.Conversations {
		if snapRetry.Conversations[i].Key == failThreadKey && len(snapRetry.Conversations[i].Messages) > 0 {
			if snapRetry.Conversations[i].Messages[0].OperationID == firstFailOpID {
				t.Fatalf("retry after definite failure reused stale OperationID %q", firstFailOpID)
			}
		}
	}
}
