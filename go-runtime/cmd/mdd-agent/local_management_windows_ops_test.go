package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentcontrol"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
)

type fakeOpsWorker struct {
	mu       sync.Mutex
	topology agentlink.TopologySnapshot
	raw      rawcapture.Snapshot
	rescans  atomic.Int32
}

func (w *fakeOpsWorker) Run(ctx context.Context, ready func()) error {
	ready()
	<-ctx.Done()
	return ctx.Err()
}

func (w *fakeOpsWorker) CoreConnection() agentcontrol.CoreConnection {
	return agentcontrol.CoreConnection{State: "connected", ChangedAt: time.Unix(1_800_000_000, 0).UTC()}
}

func (w *fakeOpsWorker) Topology() agentlink.TopologySnapshot {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.topology
}

func (w *fakeOpsWorker) RawModeSnapshot() (rawcapture.Snapshot, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.raw, nil
}

func (w *fakeOpsWorker) SetRawMode(pair rawcapture.Pair, raw bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if raw {
		w.raw.Desired = []rawcapture.Pair{pair}
		return nil
	}
	var next []rawcapture.Pair
	for _, p := range w.raw.Desired {
		if p != pair {
			next = append(next, p)
		}
	}
	w.raw.Desired = next
	var nextCaptures []rawcapture.Record
	for _, c := range w.raw.Captures {
		if c.Pair != pair {
			nextCaptures = append(nextCaptures, c)
		}
	}
	w.raw.Captures = nextCaptures
	return nil
}

func (w *fakeOpsWorker) RescanReaders(context.Context) error {
	w.rescans.Add(1)
	w.mu.Lock()
	w.topology.Readers = append(w.topology.Readers, agentlink.ReaderFact{
		ReaderName:        "ACS ACR122U 00 00",
		CardPresent:       true,
		SessionGeneration: "gen-rescan-1",
		CardID:            "8944100000000000009",
		ATRSHA256:         strings.Repeat("a", 64),
		IdentityState:     agentlink.CardIdentified,
	})
	w.mu.Unlock()
	return nil
}

type fakeDataGuardController struct {
	mu          sync.Mutex
	reconciles  atomic.Int32
	failNext    bool
	status      agentcontrol.DataGuardStatus
	lastAttachs []string
}

func (g *fakeDataGuardController) DataGuardStatus(_ context.Context, attachmentIDs []string) agentcontrol.DataGuardStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastAttachs = append([]string(nil), attachmentIDs...)
	return g.status
}

func (g *fakeDataGuardController) ReconcileDataGuard(_ context.Context, attachmentIDs []string) (agentcontrol.DataGuardStatus, error) {
	g.reconciles.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.lastAttachs = append([]string(nil), attachmentIDs...)
	if g.failNext {
		g.failNext = false
		return agentcontrol.DataGuardStatus{WFPEnforced: false, QuarantineActive: false, LastError: "wfp_session_failed"}, errors.New("wfp_session_failed")
	}
	g.status.WFPEnforced = true
	g.status.QuarantineActive = true
	g.status.LastError = ""
	return g.status, nil
}

func setupLocalOpsConfig(t *testing.T, controlListen string) config {
	t.Helper()
	settings := testConfig(t)
	settings.Control.Listen = controlListen
	settings.Agent.PINs = map[string]string{"8944100000000000001": "24681357"}
	settings.Agent.PINRevisions = map[string]string{"8944100000000000001": strings.Repeat("c", 32)}
	settings.configPath = filepath.Join(t.TempDir(), "agent.json")
	if err := saveConfig(settings.configPath, settings); err != nil {
		t.Fatal(err)
	}
	return settings
}

func TestWindowsLocalOpsStatusReconcileRescanAndRedaction(t *testing.T) {
	worker := &fakeOpsWorker{
		topology: agentlink.TopologySnapshot{
			ReaderCondition: agentlink.ReaderReady,
			Readers: []agentlink.ReaderFact{{
				ReaderName:        "Reader-1",
				CardPresent:       true,
				SessionGeneration: "sim-gen-1",
				CardID:            "8944100000000000001",
				ATRSHA256:         strings.Repeat("b", 64),
				IdentityState:     agentlink.CardIdentified,
			}},
			ModemCondition: agentlink.ModemReady,
			Modems: []agentlink.ModemFact{{
				AttachmentID: "11111111-1111-1111-1111-111111111111",
				EquipmentID:  "867530900000001",
				Condition:    "ready",
				SIM:          agentlink.ModemSIMFact{State: "ready", ICCID: "8944100000000000001"},
				Network:      agentlink.ModemNetworkFact{Registration: "home", SoftwareRadio: "on", HardwareRadio: "on", Data: "disconnected", DataGuard: "protected"},
			}},
		},
		raw: rawcapture.Snapshot{
			Desired: []rawcapture.Pair{{EquipmentID: "867530900000002", CardID: "8944100000000000002"}},
			Captures: []rawcapture.Record{{
				Pair:         rawcapture.Pair{EquipmentID: "867530900000002", CardID: "8944100000000000002"},
				AttachmentID: "22222222-2222-2222-2222-222222222222",
				Stage:        rawcapture.StageReserved,
			}},
		},
	}
	if err := worker.Topology().Validate(); err != nil {
		t.Fatalf("fixture topology invalid: %v", err)
	}
	guard := &fakeDataGuardController{
		status: agentcontrol.DataGuardStatus{
			WFPEnforced:      true,
			QuarantineActive: true,
			InterfaceLUID:    "0x0001000000000001",
		},
	}
	controller, err := agentcontrol.New(worker, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	controller.SetDataGuard(guard)
	if _, err := controller.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer controller.Stop(context.Background())

	settings := setupLocalOpsConfig(t, "127.0.0.1:1")
	api, err := agentcontrol.NewAPI(controller, settings.Control.Token, 5*time.Second, worker)
	if err != nil {
		t.Fatal(err)
	}
	controlSrv := httptest.NewServer(api)
	defer controlSrv.Close()
	settings.Control.Listen = strings.TrimPrefix(controlSrv.URL, "http://")

	handler := &localManagementHandler{
		settings:       settings,
		session:        strings.Repeat("d", 32),
		slots:          make(chan struct{}, 4),
		authorize:      func() error { return nil },
		enableLocalOps: true,
	}

	connCaller := localManagementCaller{
		UserSID:             "S-1-5-21-100-200-300-1001",
		ConnectionAuthority: true,
		HardwareControl:     false,
	}

	// 1) GET /v1/local/status via loopback agentcontrol wiring + redaction check.
	req := httptest.NewRequest(http.MethodGet, "/v1/local/status", nil)
	req = req.WithContext(withLocalManagementCaller(req.Context(), connCaller))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/local/status status=%d body=%s", rec.Code, rec.Body.String())
	}
	bodyBytes := rec.Body.Bytes()
	for _, secret := range []string{settings.Agent.ServerToken, settings.Control.Token, "24681357", `"pins"`, "agent_token", "server_token"} {
		if secret != "" && bytes.Contains(bodyBytes, []byte(secret)) {
			t.Fatalf("GET /v1/local/status leaked forbidden secret %q in %s", secret, string(bodyBytes))
		}
	}
	var status localStatusResponse
	if err := json.Unmarshal(bodyBytes, &status); err != nil {
		t.Fatal(err)
	}
	if status.AgentState != "running" || status.ConnectionState != "connected" || status.ProcessGeneration == 0 {
		t.Fatalf("unexpected agent/connection state: %+v", status)
	}
	if len(status.Readers) != 1 || status.Readers[0].ReaderName != "Reader-1" || !status.Readers[0].ATRPresent || status.Readers[0].CardID != "8944100000000000001" {
		t.Fatalf("unexpected readers: %+v", status.Readers)
	}
	if len(status.Modems) != 2 || status.Modems[0].Mode != "adapted" || status.Modems[1].Mode != "raw" || !status.Modems[1].RawSourceActive {
		t.Fatalf("unexpected modems: %+v", status.Modems)
	}
	if !status.DataGuard.WFPEnforced || !status.DataGuard.QuarantineActive {
		t.Fatalf("unexpected data_guard: %+v", status.DataGuard)
	}
	if !status.PipeCapabilities.ConnectionAuthority || status.PipeCapabilities.HardwareControl {
		t.Fatalf("unexpected pipe_capabilities: %+v", status.PipeCapabilities)
	}

	// 2) POST /v1/local/data-guard/reconcile succeeds and returns data_guard; failure returns 503 fail-closed.
	recReq := httptest.NewRequest(http.MethodPost, "/v1/local/data-guard/reconcile", nil)
	recReq = recReq.WithContext(withLocalManagementCaller(recReq.Context(), connCaller))
	recRec := httptest.NewRecorder()
	handler.ServeHTTP(recRec, recReq)
	if recRec.Code != http.StatusOK || guard.reconciles.Load() != 1 {
		t.Fatalf("reconcile status=%d count=%d body=%s", recRec.Code, guard.reconciles.Load(), recRec.Body.String())
	}
	guard.mu.Lock()
	guard.failNext = true
	guard.mu.Unlock()
	failReq := httptest.NewRequest(http.MethodPost, "/v1/local/data-guard/reconcile", nil)
	failReq = failReq.WithContext(withLocalManagementCaller(failReq.Context(), connCaller))
	failRec := httptest.NewRecorder()
	handler.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed reconcile status=%d, want 503", failRec.Code)
	}

	// 3) Zero endpoint to weaken or disable WFP quarantine.
	for _, probe := range []struct{ method, path string }{
		{http.MethodDelete, "/v1/local/data-guard"},
		{http.MethodPost, "/v1/local/data-guard/disable"},
		{http.MethodPut, "/v1/local/data-guard"},
	} {
		probeReq := httptest.NewRequest(probe.method, probe.path, nil)
		probeReq = probeReq.WithContext(withLocalManagementCaller(probeReq.Context(), connCaller))
		probeRec := httptest.NewRecorder()
		handler.ServeHTTP(probeRec, probeReq)
		if probeRec.Code != http.StatusNotFound {
			t.Fatalf("%s %s returned %d, want 404", probe.method, probe.path, probeRec.Code)
		}
	}

	// 4) POST /v1/local/readers/rescan triggers PC/SC rescan and returns updated readers.
	rescanReq := httptest.NewRequest(http.MethodPost, "/v1/local/readers/rescan", nil)
	rescanReq = rescanReq.WithContext(withLocalManagementCaller(rescanReq.Context(), connCaller))
	rescanRec := httptest.NewRecorder()
	handler.ServeHTTP(rescanRec, rescanReq)
	if rescanRec.Code != http.StatusOK || worker.rescans.Load() != 1 {
		t.Fatalf("rescan status=%d count=%d body=%s", rescanRec.Code, worker.rescans.Load(), rescanRec.Body.String())
	}
	var rescanOut struct {
		OK      bool                `json:"ok"`
		Readers []localReaderStatus `json:"readers"`
	}
	if err := json.Unmarshal(rescanRec.Body.Bytes(), &rescanOut); err != nil || !rescanOut.OK || len(rescanOut.Readers) != 2 {
		t.Fatalf("unexpected rescan output: %+v err=%v", rescanOut, err)
	}

	// 5) Preserved GET /v1/connection contract still works.
	connReq := httptest.NewRequest(http.MethodGet, "/v1/connection", nil)
	connReq = connReq.WithContext(withLocalManagementCaller(connReq.Context(), connCaller))
	connRec := httptest.NewRecorder()
	handler.ServeHTTP(connRec, connReq)
	if connRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/connection status=%d body=%s", connRec.Code, connRec.Body.String())
	}
}

func TestWindowsLocalOpsRawModeReleaseLeastPrivilege(t *testing.T) {
	worker := &fakeOpsWorker{
		topology: agentlink.TopologySnapshot{ReaderCondition: agentlink.ReaderReady, Readers: []agentlink.ReaderFact{}},
		raw: rawcapture.Snapshot{
			Desired: []rawcapture.Pair{{EquipmentID: "867530900000002", CardID: "8944100000000000002"}},
			Captures: []rawcapture.Record{{
				Pair:  rawcapture.Pair{EquipmentID: "867530900000002", CardID: "8944100000000000002"},
				Stage: rawcapture.StageReserved,
			}},
		},
	}
	controller, err := agentcontrol.New(worker, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controller.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer controller.Stop(context.Background())

	settings := setupLocalOpsConfig(t, "127.0.0.1:1")
	api, err := agentcontrol.NewAPI(controller, settings.Control.Token, 5*time.Second, worker)
	if err != nil {
		t.Fatal(err)
	}
	controlSrv := httptest.NewServer(api)
	defer controlSrv.Close()
	settings.Control.Listen = strings.TrimPrefix(controlSrv.URL, "http://")

	handler := &localManagementHandler{
		settings:       settings,
		session:        strings.Repeat("e", 32),
		slots:          make(chan struct{}, 4),
		authorize:      func() error { return nil },
		enableLocalOps: true,
	}

	// 1) -confirm-connection-authority-only caller MUST receive 403 Forbidden.
	connOnly := localManagementCaller{
		UserSID:             "S-1-5-21-100-200-300-1001",
		ConnectionAuthority: true,
		HardwareControl:     false,
	}
	forbiddenReq := httptest.NewRequest(http.MethodPost, "/v1/local/raw-modes/867530900000002/release", nil)
	forbiddenReq = forbiddenReq.WithContext(withLocalManagementCaller(forbiddenReq.Context(), connOnly))
	forbiddenRec := httptest.NewRecorder()
	handler.ServeHTTP(forbiddenRec, forbiddenReq)
	if forbiddenRec.Code != http.StatusForbidden {
		t.Fatalf("connection-authority-only release got %d, want 403", forbiddenRec.Code)
	}
	if snap, _ := worker.RawModeSnapshot(); len(snap.Desired) != 1 {
		t.Fatal("403-rejected release mutated raw mode")
	}

	// 2) Unattributed caller (missing pipe identity) MUST receive 403 Forbidden.
	unattrReq := httptest.NewRequest(http.MethodPost, "/v1/local/raw-modes/867530900000002/release", nil)
	unattrRec := httptest.NewRecorder()
	handler.ServeHTTP(unattrRec, unattrReq)
	if unattrRec.Code != http.StatusForbidden {
		t.Fatalf("unattributed release got %d, want 403", unattrRec.Code)
	}

	// 3) -confirm-hardware-control operator succeeds.
	hwOperator := localManagementCaller{
		UserSID:             "S-1-5-21-100-200-300-1001",
		ConnectionAuthority: true,
		HardwareControl:     true,
	}
	okReq := httptest.NewRequest(http.MethodPost, "/v1/local/raw-modes/867530900000002/release", nil)
	okReq = okReq.WithContext(withLocalManagementCaller(okReq.Context(), hwOperator))
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("hardware-control operator release got %d (%s), want 200", okRec.Code, okRec.Body.String())
	}
	if snap, _ := worker.RawModeSnapshot(); len(snap.Desired) != 0 || len(snap.Captures) != 0 {
		t.Fatalf("raw mode was not released: %+v", snap)
	}

	// 4) Elevated Administrator succeeds even when releasing another pair.
	_ = worker.SetRawMode(rawcapture.Pair{EquipmentID: "867530900000003", CardID: "8944100000000000003"}, true)
	adminCaller := localManagementCaller{
		UserSID:             "S-1-5-21-100-200-300-500",
		IsElevatedAdmin:     true,
		ConnectionAuthority: true,
		HardwareControl:     true,
	}
	adminReq := httptest.NewRequest(http.MethodPost, "/v1/local/raw-modes/867530900000003/release", strings.NewReader(`{"iccid":"8944100000000000003"}`))
	adminReq = adminReq.WithContext(withLocalManagementCaller(adminReq.Context(), adminCaller))
	adminRec := httptest.NewRecorder()
	handler.ServeHTTP(adminRec, adminReq)
	if adminRec.Code != http.StatusOK {
		t.Fatalf("admin release got %d (%s), want 200", adminRec.Code, adminRec.Body.String())
	}

	// 5) Non-Windows runtime keeps local management ops disabled by default (zero macOS exposure).
	if runtime.GOOS != "windows" {
		stubHandler := &localManagementHandler{
			settings:  settings,
			session:   strings.Repeat("f", 32),
			slots:     make(chan struct{}, 4),
			authorize: func() error { return nil },
		}
		nonWinReq := httptest.NewRequest(http.MethodGet, "/v1/local/status", nil)
		nonWinRec := httptest.NewRecorder()
		stubHandler.ServeHTTP(nonWinRec, nonWinReq)
		if nonWinRec.Code != http.StatusNotFound {
			t.Fatalf("non-Windows runtime unexpectedly served /v1/local/status: %d", nonWinRec.Code)
		}
	}
}

type fakeWaitMonitor struct {
	mu       sync.Mutex
	scans    atomic.Int32
	waitSeen chan struct{}
}

func (m *fakeWaitMonitor) Open(context.Context) (agentreader.Monitor, error) {
	return m, nil
}

func (m *fakeWaitMonitor) Scan(context.Context) ([]agentreader.Reader, error) {
	m.scans.Add(1)
	return nil, nil
}

func (m *fakeWaitMonitor) Wait(ctx context.Context, _ []agentreader.Reader, maximum time.Duration) error {
	select {
	case m.waitSeen <- struct{}{}:
	default:
	}
	timer := time.NewTimer(maximum)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (m *fakeWaitMonitor) Close() error { return nil }

func TestWindowsLocalOpsRescanMonitorFactoryWakesImmediately(t *testing.T) {
	inner := &fakeWaitMonitor{waitSeen: make(chan struct{}, 4)}
	factory := newRescanMonitorFactory(inner)
	mon, err := factory.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer mon.Close()

	if _, err := mon.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}

	loopDone := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		if err := mon.Wait(ctx, nil, 30*time.Second); err != nil {
			loopDone <- err
			return
		}
		_, err := mon.Scan(ctx)
		loopDone <- err
	}()

	<-inner.waitSeen
	start := time.Now()
	if err := factory.RescanReaders(t.Context()); err != nil {
		t.Fatalf("RescanReaders failed: %v", err)
	}
	if err := <-loopDone; err != nil {
		t.Fatalf("monitor loop error after rescan: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("rescan took %v, expected immediate wake", elapsed)
	}
	if inner.scans.Load() != 2 {
		t.Fatalf("scan count = %d, want 2", inner.scans.Load())
	}
}

func TestWindowsLocalOpsRescanMonitorCloseWakesRescan(t *testing.T) {
	inner := &fakeWaitMonitor{waitSeen: make(chan struct{}, 4)}
	factory := newRescanMonitorFactory(inner)
	mon, err := factory.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mon.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	rescanErr := make(chan error, 1)
	go func() {
		rescanErr <- factory.RescanReaders(ctx)
	}()

	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	if err := mon.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-rescanErr:
		if !errors.Is(err, agentcontrol.ErrRescanUnavailable) {
			t.Fatalf("RescanReaders after Close returned %v, want ErrRescanUnavailable", err)
		}
		if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
			t.Fatalf("RescanReaders took %v to wake on Close", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("RescanReaders blocked after Close()")
	}
}
