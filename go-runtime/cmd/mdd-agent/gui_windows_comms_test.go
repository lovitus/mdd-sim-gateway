//go:build gui && windows

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/callhistory"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/cellularmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/desktopmedia"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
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
	mu             sync.Mutex
	status         localStatusResponse
	rescanCount    atomic.Int32
	reconcileCount atomic.Int32
	releaseCalls   []string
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

	cleanup := func() {
		ws.onClosed()
		cancel()
		doFyneUIAndWait(func() {
			window.Close()
			application.Quit()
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

	// Verify exact 4-tab Windows layout.
	var tabs *container.AppTabs
	doFyneUIAndWait(func() {
		for _, obj := range test.LaidOutObjects(window.Content()) {
			if found, ok := obj.(*container.AppTabs); ok {
				tabs = found
				break
			}
		}
	})
	if tabs == nil || len(tabs.Items) != 4 {
		t.Fatalf("Windows tab count = %v, want 4", tabs)
	}
	gotTitles := []string{tabs.Items[0].Text, tabs.Items[1].Text, tabs.Items[2].Text, tabs.Items[3].Text}
	wantTitles := []string{"通信", "设备与4G", "连接与服务", "诊断"}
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
