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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fyne.io/fyne/v2/test"
	"fyne.io/fyne/v2/widget"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientnotify"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentsim"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/providermessages"
	"golang.org/x/sys/windows"
)

type parityFakeExclusiveCard struct {
	cardID      string
	mu          sync.Mutex
	verifyAPDUs [][]byte
}

func encodeParityICCID(cardID string) []byte {
	s := strings.TrimSpace(cardID)
	if len(s)%2 != 0 {
		s += "F"
	}
	out := make([]byte, len(s)/2)
	for i := range out {
		lo := byte(0x0F)
		if s[i*2] >= '0' && s[i*2] <= '9' {
			lo = s[i*2] - '0'
		}
		hi := byte(0x0F)
		if s[i*2+1] >= '0' && s[i*2+1] <= '9' {
			hi = s[i*2+1] - '0'
		}
		out[i] = lo | (hi << 4)
	}
	return out
}

func (c *parityFakeExclusiveCard) BeginTransaction() error { return nil }
func (c *parityFakeExclusiveCard) EndTransaction() error   { return nil }
func (c *parityFakeExclusiveCard) Transmit(cmd []byte) ([]byte, error) {
	if c == nil || c.cardID == "" {
		if len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x3F && cmd[6] == 0x00 {
			return []byte{0x90, 0x00}, nil
		}
		return []byte{0x6A, 0x82}, nil
	}
	aid, _ := hex.DecodeString("A0000000871002FFFFFFFF")
	isdrPrefix := []byte{0xA0, 0x00, 0x00, 0x05, 0x59}
	switch {
	case len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x3F && cmd[6] == 0x00:
		return []byte{0x90, 0x00}, nil
	case len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x2F && cmd[6] == 0xE2:
		return []byte{0x90, 0x00}, nil
	case len(cmd) == 5 && cmd[1] == 0xB0:
		return append(encodeParityICCID(c.cardID), 0x90, 0x00), nil
	case len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x2F && cmd[6] == 0x00:
		return []byte{0x90, 0x00}, nil
	case len(cmd) == 5 && cmd[1] == 0xB2 && cmd[2] == 1 && cmd[4] == 0:
		return []byte{0x6C, byte(len(aid) + 4)}, nil
	case len(cmd) == 5 && cmd[1] == 0xB2 && cmd[2] == 1:
		rec := append([]byte{0x61, byte(len(aid) + 2), 0x4F, byte(len(aid))}, aid...)
		return append(rec, 0x90, 0x00), nil
	case len(cmd) == 5 && cmd[1] == 0xB2 && cmd[2] >= 2:
		return []byte{0x6A, 0x83}, nil
	case len(cmd) >= 5 && cmd[1] == 0xA4 && cmd[2] == 0x04:
		if len(cmd) >= 5+len(isdrPrefix) && bytes.Equal(cmd[5:5+len(isdrPrefix)], isdrPrefix) {
			return []byte{0x6A, 0x82}, nil
		}
		return []byte{0x90, 0x00}, nil
	case len(cmd) == 5 && cmd[1] == 0x20:
		return []byte{0x63, 0xC3}, nil
	case len(cmd) == 13 && cmd[1] == 0x20:
		c.mu.Lock()
		c.verifyAPDUs = append(c.verifyAPDUs, append([]byte(nil), cmd...))
		c.mu.Unlock()
		return []byte{0x90, 0x00}, nil
	default:
		return []byte{0x6A, 0x82}, nil
	}
}
func (c *parityFakeExclusiveCard) Close() error { return nil }

func (c *parityFakeExclusiveCard) recordedVerifyAPDUs() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([][]byte, len(c.verifyAPDUs))
	for i, cmd := range c.verifyAPDUs {
		out[i] = append([]byte(nil), cmd...)
	}
	return out
}

type parityFakeExclusiveConnector struct {
	card           *parityFakeExclusiveCard
	sharedCalls    atomic.Int32
	exclusiveCalls atomic.Int32
}

func (c *parityFakeExclusiveConnector) cardFor() agentsim.Card {
	if c.card != nil {
		return c.card
	}
	return &parityFakeExclusiveCard{}
}

func (c *parityFakeExclusiveConnector) Connect(_ string) (agentsim.Card, error) {
	c.sharedCalls.Add(1)
	return c.cardFor(), nil
}

func (c *parityFakeExclusiveConnector) ConnectExclusive(_ string) (agentsim.Card, error) {
	c.exclusiveCalls.Add(1)
	return c.cardFor(), nil
}

func TestWindowsParityServiceModeHandoffTupleAuthzAndESIMFinal(t *testing.T) {
	stateDir := t.TempDir()
	coord := newLocalReaderCoordinator(stateDir, true, "win-agent-parity", nil)
	conn := &parityFakeExclusiveConnector{}
	mgr, err := agentsim.NewManager(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(name string) bool { return !coord.AllowCoreShare(name) })
	coord.handoffMu.Lock()
	coord.standalone = mgr
	coord.handoffMu.Unlock()

	detacher := &fakeSharedReaderDetacher{
		connected: true,
		resp: agentlink.ReaderDetachResponse{
			Accepted: false,
			Failure:  &agentlink.RemoteError{Kind: "conflict", Code: "core_reader_busy"},
		},
	}
	coord.detacher = detacher

	var settings config
	settings.Agent.ID = "win-agent-parity"
	grantRev := "rev-1"
	h := &localManagementHandler{
		settings:       settings,
		session:        "svc-sess-1",
		slots:          make(chan struct{}, 4),
		enableLocalOps: true,
		authorize:      func() error { return nil },
		ops: localManagementOps{
			coordinator: coord,
		},
	}

	postLocal := func(path string, body any, caller localManagementCaller) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req = req.WithContext(withLocalManagementCaller(req.Context(), caller))
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr
	}
	validCaller := localManagementCaller{
		UserSID:         "S-1-5-21-5555",
		HardwareControl: true,
		GrantRevision:   grantRev,
		ServiceSession:  "svc-sess-1",
	}

	// 1. Busy Core rejects Shared -> Local handoff.
	rr := postLocal("/v1/local/readers/mode", readerModeSwitchRequest{
		ReaderName: "Reader A",
		Mode:       readerModeLocal,
	}, validCaller)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "core_reader_busy") {
		t.Fatalf("busy Core detach = (%d, %s), want 409 core_reader_busy", rr.Code, rr.Body.String())
	}

	// 2. Approved Core detach transitions Reader A and Reader B into local mode with exclusive WinSCard.
	detacher.resp = agentlink.ReaderDetachResponse{Accepted: true, ReleaseToken: "tok-A"}
	rr = postLocal("/v1/local/readers/mode", readerModeSwitchRequest{
		ReaderName: "Reader A",
		Mode:       readerModeLocal,
	}, validCaller)
	if rr.Code != http.StatusOK {
		t.Fatalf("approved Shared->Local Reader A = (%d, %s)", rr.Code, rr.Body.String())
	}
	detacher.resp = agentlink.ReaderDetachResponse{Accepted: true, ReleaseToken: "tok-B"}
	rr = postLocal("/v1/local/readers/mode", readerModeSwitchRequest{
		ReaderName: "Reader B",
		Mode:       readerModeLocal,
	}, validCaller)
	if rr.Code != http.StatusOK {
		t.Fatalf("approved Shared->Local Reader B = (%d, %s)", rr.Code, rr.Body.String())
	}

	// Start real agentsim sessions for Reader A & Reader B under exclusive policy.
	simCtx, simCancel := context.WithCancel(context.Background())
	defer simCancel()
	go func() {
		_ = mgr.Run(simCtx, agentreader.Reader{Name: "Reader A", CardPresent: true, SessionGeneration: "gen-A-o2"})
	}()
	go func() {
		_ = mgr.Run(simCtx, agentreader.Reader{Name: "Reader B", CardPresent: true, SessionGeneration: "gen-B-o2"})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a, okA := mgr.FindSessionByReader("Reader A")
		b, okB := mgr.FindSessionByReader("Reader B")
		if okA && okB && a.Exclusive && b.Exclusive {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if conn.exclusiveCalls.Load() < 2 || conn.sharedCalls.Load() != 0 {
		t.Fatalf("expected exclusive-only connects (>=2) and 0 shared connects, got excl=%d shared=%d",
			conn.exclusiveCalls.Load(), conn.sharedCalls.Load())
	}

	// 3. Cross-reader tuple attack: Reader A authorized, but supplying Reader B's SessionGeneration MUST fail closed.
	crossRR := postLocal("/v1/local/sim/aka", localSIMAKARequest{
		OperationID:         "aka-cross",
		ReaderName:          "Reader A",
		SessionGeneration:   "gen-B-o2",
		OwnershipGeneration: 2,
		CardID:              "8944000000000000001",
		Application:         "usim",
		RANDB64:             base64.StdEncoding.EncodeToString(make([]byte, 16)),
		AUTNB64:             base64.StdEncoding.EncodeToString(make([]byte, 16)),
	}, validCaller)
	if crossRR.Code != http.StatusConflict {
		t.Fatalf("cross-reader AKA tuple attack = (%d, %s), want 409", crossRR.Code, crossRR.Body.String())
	}

	// 4. Stale OwnershipGeneration rejected.
	staleRR := postLocal("/v1/local/sim/identity", localSIMIdentityRequest{
		ReaderName:          "Reader A",
		SessionGeneration:   "gen-A-o2",
		OwnershipGeneration: 1,
	}, validCaller)
	if staleRR.Code != http.StatusConflict {
		t.Fatalf("stale ownership generation = (%d, %s), want 409", staleRR.Code, staleRR.Body.String())
	}

	// 5. Mismatched ServiceSession rejected.
	badSessCaller := validCaller
	badSessCaller.ServiceSession = "svc-sess-OLD"
	sessRR := postLocal("/v1/local/sim/identity", localSIMIdentityRequest{
		ReaderName:          "Reader A",
		SessionGeneration:   "gen-A-o2",
		OwnershipGeneration: 2,
	}, badSessCaller)
	if sessRR.Code != http.StatusForbidden {
		t.Fatalf("stale service session = (%d, %s), want 403", sessRR.Code, sessRR.Body.String())
	}

	// 6. ESIM_FINAL enforcement: direct delete on /v1/local/esim/profile rejected (400),
	// unconfirmed /v1/local/esim/delete rejected (400), and replay hash mismatch rejected (409).
	bypassRR := postLocal("/v1/local/esim/profile", localESIMProfileMutateRequest{
		OperationID:         "bypass-del",
		ReaderName:          "Reader A",
		SessionGeneration:   "gen-A-o2",
		OwnershipGeneration: 2,
		EID:                 "89049032005008882600000000000001",
		ICCID:               "8944000000000000001",
		Action:              agentlink.EUICCProfileDelete,
	}, validCaller)
	if bypassRR.Code != http.StatusBadRequest || !strings.Contains(bypassRR.Body.String(), "profile_delete_requires_retention_workflow") {
		t.Fatalf("direct delete bypass = (%d, %s), want 400", bypassRR.Code, bypassRR.Body.String())
	}

	unconfDelRR := postLocal("/v1/local/esim/delete", localESIMDeleteRequest{
		OperationID:            "del-no-confirm",
		ReaderName:             "Reader A",
		SessionGeneration:      "gen-A-o2",
		OwnershipGeneration:    2,
		EID:                    "89049032005008882600000000000001",
		ICCID:                  "8944000000000000001",
		ConfirmICCID:           "8944000000000000001",
		ConfirmLast4:           "WRONG",
		ConfirmPermanentDelete: true,
	}, validCaller)
	if unconfDelRR.Code != http.StatusBadRequest || !strings.Contains(unconfDelRR.Body.String(), "permanent_deletion_confirmation_required") {
		t.Fatalf("unconfirmed delete = (%d, %s), want 400", unconfDelRR.Code, unconfDelRR.Body.String())
	}

	// Verify signed notification archive SHA-256 + replay receipt persistence.
	eid := "89049032005008882600000000000001"
	payload := []byte("signed-es10b-delete-notification-payload")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])
	arch, saveErr := coord.esimDeletions.SaveArchive(eid, agentlink.EUICCNotificationEntry{
		SequenceNumber: 77,
		Event:          "delete",
		Address:        "smdp.example.invalid",
		ICCID:          "8944000000000000001",
	}, payload, "UK", "TestTel")
	if saveErr != nil || arch.SHA256 != wantSHA || !arch.RetainPermanently || !arch.RetainedOnCard {
		t.Fatalf("SaveArchive = (%+v, %v), want SHA=%s retained=true", arch, saveErr, wantSHA)
	}
	rec, recErr := coord.esimDeletions.AppendReplayReceipt(eid, 77, localESIMReplayReceipt{
		OperationID: "replay-op-1",
		Outcome:     "acknowledged",
	})
	if recErr != nil || len(rec.ReplayReceipts) != 1 || rec.ReplayReceipts[0].SequenceNumber != 77 || rec.ReplayReceipts[0].PayloadSHA256 != wantSHA {
		t.Fatalf("AppendReplayReceipt missing seq/hash proof: %+v err=%v", rec, recErr)
	}
}

func readTestHelperFrame(r io.Reader) (byte, []byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[0:4])
	buf := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, buf); err != nil {
			return 0, nil, err
		}
	}
	return hdr[4], buf, nil
}

func TestWindowsParityHelperHandshakeNonBlockingIPCAndCallUncertainty(t *testing.T) {
	// 1. Handshake validation + prioritized control over PCM flood.
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()

	var peerWG sync.WaitGroup
	var dropDialResponse atomic.Bool
	peerWG.Add(1)
	go func() {
		defer peerWG.Done()
		defer s2cW.Close()
		for {
			ft, payload, err := readTestHelperFrame(c2sR)
			if err != nil {
				return
			}
			if ft != helperFrameControl {
				continue
			}
			var env helperIPCEnvelope
			if err := json.Unmarshal(payload, &env); err != nil {
				continue
			}
			switch env.Method {
			case "hello":
				resBytes, _ := json.Marshal(helperHelloResult{
					ProtocolVersion: 1,
					BuildVersion:    "test-build-sha",
					SupportedCodecs: []string{"AMR-WB", "AMR", "PCMU", "PCMA"},
				})
				respBytes, _ := json.Marshal(helperIPCEnvelope{Type: "rpc_result", ID: env.ID, OK: true, Result: resBytes})
				_ = writeHelperFrame(s2cW, helperFrameControl, respBytes)
			case "status":
				respBytes, _ := json.Marshal(helperIPCEnvelope{Type: "rpc_result", ID: env.ID, OK: true})
				_ = writeHelperFrame(s2cW, helperFrameControl, respBytes)
			case "dial":
				if dropDialResponse.Load() {
					// Simulate helper crash / lost response AFTER INVITE dispatch.
					return
				}
				resBytes, _ := json.Marshal(helperDialResult{CallID: "c1", Outcome: "accepted"})
				respBytes, _ := json.Marshal(helperIPCEnvelope{Type: "rpc_result", ID: env.ID, OK: true, Result: resBytes})
				_ = writeHelperFrame(s2cW, helperFrameControl, respBytes)
			case "shutdown":
				ackBytes, _ := json.Marshal(helperIPCEnvelope{Type: "shutdown_ack", ID: env.ID, OK: true})
				_ = writeHelperFrame(s2cW, helperFrameControl, ackBytes)
				return
			}
		}
	}()

	hp := newPipeHelperProcess(nil, 0, c2sW, s2cR, nil, nil, nil)
	// Mismatched build version must fail handshake.
	if _, err := hp.handshake(context.Background(), "other-build-sha", true); err == nil {
		t.Fatal("handshake accepted mismatched build_version")
	}
	// Matching build version passes handshake.
	if _, err := hp.handshake(context.Background(), "test-build-sha", true); err != nil {
		t.Fatalf("valid handshake failed: %v", err)
	}
	// Flood uplink PCM frames; control RPC must still complete immediately without head-of-line blocking.
	for i := 0; i < 64; i++ {
		_ = hp.sendPCM(make([]byte, 320))
	}
	statusCtx, statusCancel := context.WithTimeout(context.Background(), 2*time.Second)
	if resp, err := hp.callRPC(statusCtx, "status", nil); err != nil || !resp.OK {
		statusCancel()
		t.Fatalf("control RPC blocked or failed under PCM flood: resp=%+v err=%v", resp, err)
	}
	statusCancel()

	// 2. Paid dial with lost stdio response retains service lease as uncertain + persists intent in DPAPI journal.
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	pipe := &testLocalPipeStub{callLeases: map[string]localCallLease{}}
	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, pipe)
	defer cleanup()

	jPath := filepath.Join(t.TempDir(), "local-comms-journal.dpapi")
	ws.mu.Lock()
	ws.localJournals = newDPAPILocalJournalsStore(jPath, protectUserDPAPI, unprotectUserDPAPI)
	ws.mu.Unlock()

	var rtACloseOnce sync.Once
	rtADone := make(chan struct{})
	rt := &localVoWiFiRuntime{
		readerName:     "Reader A",
		lineID:         localVoWiFiLineID("Reader A"),
		cancel:         func() { rtACloseOnce.Do(func() { close(rtADone) }) },
		done:           rtADone,
		restartCh:      make(chan localRestartSignal, 1),
		helper:         hp,
		helperInstance: hp.instanceID,
		state: localVoWiFiSessionState{
			LineID:            localVoWiFiLineID("Reader A"),
			ReaderName:        "Reader A",
			ICCID:             "8944300000000000001",
			SessionGeneration: "gen-A-o2",
			OwnershipGen:      2,
			State:             "registered",
		},
	}
	ws.localVoWiFi.mu.Lock()
	ws.localVoWiFi.sessions["Reader A"] = rt
	ws.localVoWiFi.mu.Unlock()

	dropDialResponse.Store(true)
	if err := ws.localVoWiFi.Dial(context.Background(), rt.lineID, "+448000480408"); err == nil {
		t.Fatal("expected error when helper drops dial response")
	}
	peerWG.Wait()
	hp.GracefulShutdown()

	// Service lease MUST remain uncertain (never released!) and second Dial MUST be blocked.
	pipe.mu.Lock()
	lease, hasLease := pipe.callLeases["Reader A"]
	pipe.mu.Unlock()
	if !hasLease || lease.State != "uncertain" {
		t.Fatalf("lost dial response must retain uncertain service lease, got has=%t lease=%+v", hasLease, lease)
	}
	if !ws.localVoWiFi.HasActiveOrUncertainCall("Reader A") {
		t.Fatal("runtime must retain active/uncertain call lock after lost dial response")
	}
	// Reload DPAPI journal from disk to confirm start_unknown/dialing_intent persisted.
	reloadedJournal := newDPAPILocalJournalsStore(jPath, protectUserDPAPI, unprotectUserDPAPI)
	_, calls, err := reloadedJournal.Snapshot()
	if err != nil || len(calls) != 1 || calls[0].Status != "start_unknown" {
		t.Fatalf("reloaded DPAPI journal calls = %+v (err=%v), want 1 start_unknown record", calls, err)
	}

	// 3. EventCallEndingUnknown retains active call & uncertain state; confirmed EventCallEnded clears it.
	// The service lease is now owned by the in-progress call-unk-1 (the lost
	// dial above was reconciled by the operator), so confirm_ended can succeed.
	pipe.mu.Lock()
	pipe.callLeases["Reader A"] = localCallLease{ReaderName: "Reader A", ICCID: "8944300000000000001", OperationID: "call-unk-1", State: "active"}
	pipe.mu.Unlock()
	rt.mu.Lock()
	rt.state.ActiveCall = &activeCallSession{Source: "local", LineID: rt.lineID, CallID: "call-unk-1", Phase: "active", StartedAt: time.Now()}
	rt.state.EndingUnknown = false
	rt.state.UncertainCallID = ""
	rt.mu.Unlock()

	ws.localVoWiFi.handleHelperEvent(rt, hp.instanceID, "gen-A-o2", helperVoWiFiEvent{
		Kind:   "call_ending_unknown",
		CallID: "call-unk-1",
		State:  "ending_unknown",
		Code:   "ending_unknown",
	})
	rt.mu.Lock()
	if !rt.state.EndingUnknown || rt.state.UncertainCallID != "call-unk-1" || rt.state.ActiveCall == nil {
		rt.mu.Unlock()
		t.Fatalf("call_ending_unknown cleared active call prematurely: %+v", rt.state)
	}
	rt.mu.Unlock()

	ws.localVoWiFi.handleHelperEvent(rt, hp.instanceID, "gen-A-o2", helperVoWiFiEvent{
		Kind:   "call_ended",
		CallID: "call-unk-1",
		Code:   "ended",
	})
	rt.mu.Lock()
	if rt.state.EndingUnknown || rt.state.UncertainCallID != "" || rt.state.ActiveCall != nil {
		rt.mu.Unlock()
		t.Fatalf("confirmed call_ended did not clear active call: %+v", rt.state)
	}
	rt.mu.Unlock()

	// 4. Stalled stdin pipe never deadlocks GracefulShutdown.
	stallInR, stallInW := io.Pipe()
	stallOutR, stallOutW := io.Pipe()
	defer stallInR.Close()
	defer stallOutW.Close()
	stalledHP := newPipeHelperProcess(nil, 0, stallInW, stallOutR, nil, nil, nil)
	// Fill control queue to prove shutdown timeout triggers cleanly without hanging.
	for i := 0; i < helperCtrlQueueCap+4; i++ {
		_ = stalledHP.sendControlTimeout(context.Background(), helperIPCEnvelope{Type: "rpc", Method: "status"}, 2*time.Millisecond)
	}
	shutDone := make(chan struct{})
	go func() {
		stalledHP.GracefulShutdown()
		close(shutDone)
	}()
	select {
	case <-shutDone:
	case <-time.After(5 * time.Second):
		t.Fatal("GracefulShutdown deadlocked on stalled stdin pipe")
	}
}

func TestWindowsParityAttentionErrorsProxyFailClosedAuthScopeAndDualCalls(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()

	_, ws, window, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	// 1. Corrupt DPAPI attention store surfaces DangerImportance error UI and blocks clearing.
	corruptPath := filepath.Join(t.TempDir(), "unread-attention.dpapi")
	if err := os.WriteFile(corruptPath, []byte("not-valid-dpapi-base64!!!"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws.mu.Lock()
	ws.attentionStore = newDPAPIAttentionStore(corruptPath, protectUserDPAPI, unprotectUserDPAPI)
	ws.mu.Unlock()
	if _, err := ws.getAttentionStore().TrackRingingAndDetectMissed("core", nil, nil); err == nil {
		t.Fatal("corrupt attention store TrackRingingAndDetectMissed must return error")
	}
	if _, err := ws.getAttentionStore().ClearAllSMS(); err == nil {
		t.Fatal("corrupt attention store ClearAllSMS must refuse clearing")
	}
	doFyneUIAndWait(func() {
		ws.renderNow()
		_ = test.LaidOutObjects(window.Content())
	})
	if ws.unreadSMSBtn.Importance != widget.DangerImportance || !strings.Contains(ws.unreadSMSBtn.Text, "!") || ws.commsTab.Text != "通信 (!)" {
		t.Fatalf("corrupt attention UI = (sms=%q imp=%v tab=%q), want DangerImportance error banner",
			ws.unreadSMSBtn.Text, ws.unreadSMSBtn.Importance, ws.commsTab.Text)
	}

	// 2. Notification engine fails closed on missing/unreadable proxy binding (ZERO direct fallback!).
	deliverCalls := 0
	notifyEng := newDesktopNotifyEngine(
		filepath.Join(t.TempDir(), "local-notify.dpapi"),
		protectUserDPAPI,
		unprotectUserDPAPI,
		func(_ context.Context, req clientnotify.DeliverRequest, _ clientnotify.DeliverOptions) clientnotify.DeliverResult {
			deliverCalls++
			return clientnotify.DeliverResult{OK: true, Channel: req.Channel, Code: "ok"}
		},
		func(proxyID string) (*clientproxy.Profile, error) {
			return nil, errors.New("proxy profile missing")
		},
	)
	cfg := defaultDesktopNotifyConfig()
	cfg.Enabled = true
	cfg.TelegramEnabled = true
	cfg.Telegram = clientnotify.TelegramConfig{BotToken: "123:abc", ChatID: "99"}
	cfg.TelegramProxyID = "deleted-proxy-1"
	if err := notifyEng.SaveConfig(cfg); err != nil {
		t.Fatal(err)
	}
	testRes := notifyEng.TestChannel(context.Background(), cfg, clientnotify.ChannelTelegram)
	if testRes.OK || testRes.Code != "proxy_binding_unavailable" || deliverCalls != 0 {
		t.Fatalf("missing proxy TestChannel = (%+v, deliverCalls=%d), want fail-closed proxy_binding_unavailable with 0 deliveries", testRes, deliverCalls)
	}
	dispRes := notifyEng.Dispatch(context.Background(), desktopNotifyEvent{
		DedupKey: "local:sms:failclosed",
		Source:   "local",
		Kind:     "incoming_sms",
		Title:    "SMS",
		Body:     "body",
	})
	if len(dispRes) != 1 || dispRes[0].OK || dispRes[0].Code != "proxy_binding_unavailable" || deliverCalls != 0 {
		t.Fatalf("missing proxy Dispatch = (%+v, deliverCalls=%d), want fail-closed with 0 deliveries", dispRes, deliverCalls)
	}

	// 3. Auth-scoped Core notification consent invalidates on operator/session change.
	cfg.TelegramProxyID = ""
	_ = notifyEng.SaveConfig(cfg)
	scopeAlice := coreNotifyScope{BaseURL: "https://core.invalid:8443", Operator: "alice", AuthSessionGen: 1}
	scopeBob := coreNotifyScope{BaseURL: "https://core.invalid:8443", Operator: "bob", AuthSessionGen: 2}
	notifyEng.SyncCoreScope(scopeAlice)
	if !notifyEng.SetForwardRemoteEvents(scopeAlice, true) {
		t.Fatal("failed to enable remote forwarding for Alice")
	}
	if res := notifyEng.Dispatch(context.Background(), desktopNotifyEvent{
		DedupKey: "sms-1", Source: "core", CoreScope: scopeAlice, Kind: "incoming_sms", Title: "Alice", Body: "hi",
	}); len(res) != 1 || !res[0].OK {
		t.Fatalf("Alice Core event not delivered: %+v", res)
	}
	// Switching to Bob revokes Alice's consent automatically!
	notifyEng.SyncCoreScope(scopeBob)
	if notifyEng.ForwardRemoteEnabledFor(scopeBob) {
		t.Fatal("Bob inherited Alice's remote notification consent")
	}
	if res := notifyEng.Dispatch(context.Background(), desktopNotifyEvent{
		DedupKey: "sms-1", Source: "core", CoreScope: scopeBob, Kind: "incoming_sms", Title: "Bob", Body: "hi",
	}); len(res) != 0 {
		t.Fatalf("Bob Core event forwarded without fresh consent: %+v", res)
	}

	// 4. Local eSIM proxy selection fails closed on unreadable store / missing bound proxy,
	// and omits silent direct option when card requires a bound proxy.
	corruptPoolPath := filepath.Join(t.TempDir(), "proxy-pool.dpapi")
	_ = os.WriteFile(corruptPoolPath, []byte("corrupt-dpapi"), 0o600)
	ws.setProxyPoolStore(newDPAPIProxyPoolStore(corruptPoolPath, protectUserDPAPI, unprotectUserDPAPI))
	if _, _, _, err := ws.proxyOptionsForESIMCard("8944000000000000001"); err == nil {
		t.Fatal("proxyOptionsForESIMCard must fail closed when proxy pool is unreadable")
	}
	validPool := newInMemoryProxyPoolStoreForTest()
	savedProf, err := validPool.UpsertProfile(clientproxy.Profile{
		Name: "UK SOCKS", Type: "socks5", Server: "127.0.0.1", Port: 1080,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validPool.SaveBinding("8944000000000000001", "353918051234561", savedProf.ID); err != nil {
		t.Fatal(err)
	}
	ws.setProxyPoolStore(validPool)
	opts, byLabel, defLbl, err := ws.proxyOptionsForESIMCard("8944000000000000001")
	if err != nil || byLabel[defLbl] == nil || byLabel[defLbl].ID != savedProf.ID {
		t.Fatalf("bound eSIM card proxy options = (opts=%v def=%q err=%v), want bound profile preselected", opts, defLbl, err)
	}
	if _, hasDirect := byLabel[desktopProxyDirectOption]; hasDirect {
		t.Fatal("bound eSIM card must not silently offer direct egress option")
	}

	// 5. Simultaneous Core active call + Local active call stay isolated with explicit target validation.
	ws.comms.mu.Lock()
	ws.comms.activeCall = &activeCallSession{
		Source: "core", Mode: "vowifi", LineID: "line-core-1", CallID: "call-core-1", Peer: "+4411111111", Phase: "active",
	}
	ws.comms.mu.Unlock()
	var dualCloseOnce sync.Once
	dualDone := make(chan struct{})
	ws.localVoWiFi.mu.Lock()
	ws.localVoWiFi.sessions["Reader A"] = &localVoWiFiRuntime{
		readerName: "Reader A",
		lineID:     localVoWiFiLineID("Reader A"),
		cancel:     func() { dualCloseOnce.Do(func() { close(dualDone) }) },
		done:       dualDone,
		state: localVoWiFiSessionState{
			LineID:     localVoWiFiLineID("Reader A"),
			ReaderName: "Reader A",
			State:      "registered",
			ActiveCall: &activeCallSession{
				Source: "local", Mode: "vowifi", LineID: localVoWiFiLineID("Reader A"), CallID: "call-local-1", Peer: "+4422222222", Phase: "active",
			},
		},
	}
	ws.localVoWiFi.mu.Unlock()

	ws.mu.Lock()
	ws.selectedLineSource = "local"
	ws.selectedLineID = localVoWiFiLineID("Reader A")
	ws.mu.Unlock()
	merged := ws.mergedCommsState(ws.comms.Snapshot())
	if merged.CoreActiveCall == nil || merged.CoreActiveCall.CallID != "call-core-1" {
		t.Fatalf("CoreActiveCall lost or corrupted: %+v", merged.CoreActiveCall)
	}
	if len(merged.LocalActiveCalls) != 1 || merged.LocalActiveCalls[0].CallID != "call-local-1" {
		t.Fatalf("LocalActiveCalls lost or corrupted: %+v", merged.LocalActiveCalls)
	}
	if merged.ActiveCall == nil || merged.ActiveCall.Source != "local" || merged.ActiveCall.CallID != "call-local-1" {
		t.Fatalf("selected local line projected wrong ActiveCall: %+v", merged.ActiveCall)
	}
	if err := ws.comms.SetCallMuted("line-core-1", "call-local-1", true); err == nil {
		t.Fatal("Core SetCallMuted accepted mismatched local CallID")
	}
	if err := ws.localVoWiFi.SetMuted(localVoWiFiLineID("Reader A"), "call-core-1", true); err == nil {
		t.Fatal("Local SetMuted accepted mismatched Core CallID")
	}
	if err := ws.localVoWiFi.SetMuted(localVoWiFiLineID("Reader A"), "call-local-1", true); err != nil {
		t.Fatalf("Local SetMuted with exact target failed: %v", err)
	}

	// 6. DPAPI local SMS journal recovery across restart.
	smsPath := filepath.Join(t.TempDir(), "local-sms-recovery.dpapi")
	j1 := newDPAPILocalJournalsStore(smsPath, protectUserDPAPI, unprotectUserDPAPI)
	if err := j1.UpsertMessage(providermessages.Record{
		Event: providermessages.Event{
			SchemaVersion: 1,
			EventID:       "local-sms-rec-1",
			LineID:        localVoWiFiLineID("Reader A"),
			Kind:          providermessages.KindReceived,
			Sender:        "+447700900111",
			Body:          "Recovery OTP 918273",
			ObservedAt:    time.Now().UTC(),
		},
		Transport:  "vowifi",
		ReceivedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	j2 := newDPAPILocalJournalsStore(smsPath, protectUserDPAPI, unprotectUserDPAPI)
	msgs, _, err := j2.Snapshot()
	if err != nil || len(msgs) != 1 || msgs[0].Body != "Recovery OTP 918273" {
		t.Fatalf("reloaded local SMS journal = (%+v, %v), want recovered message", msgs, err)
	}
}

type parityStaticMonitor struct {
	readers []agentreader.Reader
}

func (m *parityStaticMonitor) Scan(context.Context) ([]agentreader.Reader, error) {
	return append([]agentreader.Reader(nil), m.readers...), nil
}

func (m *parityStaticMonitor) Wait(ctx context.Context, _ []agentreader.Reader, _ time.Duration) error {
	<-ctx.Done()
	return ctx.Err()
}

func (m *parityStaticMonitor) Close() error { return nil }

type parityStaticMonitorFactory struct {
	readers []agentreader.Reader
}

func (f parityStaticMonitorFactory) Open(context.Context) (agentreader.Monitor, error) {
	return &parityStaticMonitor{readers: f.readers}, nil
}

type parityBlockingMonitor struct {
	blockCh <-chan struct{}
}

func (m *parityBlockingMonitor) Scan(context.Context) ([]agentreader.Reader, error) { return nil, nil }
func (m *parityBlockingMonitor) Wait(_ context.Context, _ []agentreader.Reader, _ time.Duration) error {
	<-m.blockCh
	return context.Canceled
}
func (m *parityBlockingMonitor) Close() error { return nil }

type parityBlockingMonitorFactory struct {
	blockCh <-chan struct{}
}

func (f parityBlockingMonitorFactory) Open(context.Context) (agentreader.Monitor, error) {
	return &parityBlockingMonitor{blockCh: f.blockCh}, nil
}

type parityRealHandlerLocalOps struct {
	*testLocalPipeStub
	handler          *localManagementHandler
	caller           localManagementCaller
	failConfirmEnded atomic.Bool
	dlStatusFailLeft atomic.Int32
	acquireHook      func(localCallLeaseRequest)
	invOverride      func(localESIMInventoryRequest) (localESIMInventoryResponse, error)
	notifErrOverride error
}

func (p *parityRealHandlerLocalOps) postJSON(path string, reqBody any, out any) (int, string, error) {
	raw, _ := json.Marshal(reqBody)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req = req.WithContext(withLocalManagementCaller(req.Context(), p.caller))
	rr := httptest.NewRecorder()
	p.handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		return rr.Code, rr.Body.String(), fmt.Errorf("status %d: %s", rr.Code, strings.TrimSpace(rr.Body.String()))
	}
	if out != nil {
		if err := json.Unmarshal(rr.Body.Bytes(), out); err != nil {
			return rr.Code, rr.Body.String(), err
		}
	}
	return rr.Code, rr.Body.String(), nil
}

func (p *parityRealHandlerLocalOps) LocalStatus(_ context.Context) (localStatusResponse, error) {
	readers := p.handler.enrichReaders([]localReaderStatus{{
		ReaderName:  "Reader B",
		ATRPresent:  true,
		CardPresent: true,
	}})
	return localStatusResponse{
		Version:          localManagementVersion,
		AgentState:       "running",
		ConnectionState:  "connected",
		Readers:          readers,
		PipeCapabilities: localPipeCapabilities{ConnectionAuthority: true, HardwareControl: true},
	}, nil
}

func (p *parityRealHandlerLocalOps) UpdateCallLease(_ context.Context, req localCallLeaseRequest) (localCallLease, bool, error) {
	if strings.EqualFold(strings.TrimSpace(req.Action), "acquire") && p.acquireHook != nil {
		p.acquireHook(req)
	}
	if strings.EqualFold(strings.TrimSpace(req.Action), "confirm_ended") && p.failConfirmEnded.Load() {
		return localCallLease{}, false, errors.New("injected_confirm_ended_pipe_error")
	}
	var resp struct {
		OK     bool           `json:"ok"`
		Exists bool           `json:"exists"`
		Lease  localCallLease `json:"lease"`
	}
	_, _, err := p.postJSON("/v1/local/call-leases", req, &resp)
	if err != nil {
		return localCallLease{}, false, err
	}
	return resp.Lease, resp.Exists, nil
}

func (p *parityRealHandlerLocalOps) ESIMInventory(_ context.Context, req localESIMInventoryRequest) (localESIMInventoryResponse, error) {
	if p.invOverride != nil {
		return p.invOverride(req)
	}
	var resp localESIMInventoryResponse
	_, _, err := p.postJSON("/v1/local/esim/inventory", req, &resp)
	return resp, err
}

func (p *parityRealHandlerLocalOps) ESIMNotifications(_ context.Context, req localESIMNotificationRequest) (agentlink.EUICCNotificationResponse, error) {
	if p.notifErrOverride != nil {
		return agentlink.EUICCNotificationResponse{}, p.notifErrOverride
	}
	var resp agentlink.EUICCNotificationResponse
	status, rawBody, err := p.postJSON("/v1/local/esim/notifications", req, &resp)
	if err != nil {
		var failure struct {
			Code                string `json:"code"`
			PreDispatchRejected bool   `json:"pre_dispatch_rejected"`
		}
		if json.Unmarshal([]byte(rawBody), &failure) == nil && failure.Code != "" {
			return resp, &coreAPIError{
				Status:              status,
				Code:                failure.Code,
				PreDispatchRejected: failure.PreDispatchRejected,
			}
		}
		return resp, err
	}
	return resp, nil
}

func (p *parityRealHandlerLocalOps) ESIMDownload(_ context.Context, req localESIMDownloadRequest) (agentlink.EUICCDownloadResponse, error) {
	if req.Action == agentlink.EUICCDownloadStatus {
		if p.dlStatusFailLeft.Add(-1) >= 0 {
			return agentlink.EUICCDownloadResponse{}, errors.New("injected_transient_download_poll_error")
		}
	}
	var resp agentlink.EUICCDownloadResponse
	_, _, err := p.postJSON("/v1/local/esim/download", req, &resp)
	return resp, err
}

func TestWindowsParityRound2ProductionBoundaries(t *testing.T) {
	// 1. B1 + H13: Standalone constructor executes initial PC/SC monitor scan
	// with non-nil readiness callback (zero panic!), waits synchronously for a
	// blocked PC/SC worker before releasing an actual nonzero ownership handle,
	// AND returns promptly without hanging on a persisted EUICCDownloadUncertain record!
	standaloneDir := t.TempDir()
	standalone, err := newStandaloneClientWithDeps(
		context.Background(),
		standaloneDir,
		parityStaticMonitorFactory{readers: nil}, // zero readers still invokes ready callback!
		&parityFakeExclusiveConnector{},
		func() (windows.Handle, error) { return 0, nil },
	)
	if err != nil {
		t.Fatalf("B1 regression: newStandaloneClientWithDeps failed: %v", err)
	}
	st, err := standalone.LocalStatus(context.Background())
	if err != nil || st.AgentState != "standalone_local" {
		t.Fatalf("standalone LocalStatus = (%+v, %v)", st, err)
	}
	standalone.Close()

	// H13: Nonzero ownership handle + blocked monitor worker + separately persisted
	// EUICCDownloadUncertain record in euicc-downloads.db!
	h13Dir := t.TempDir()
	const h13OpID = "dl-h13-uncertain-persisted"
	const h13EID = "89049032000000000000000000000130"
	seedDL, err := agentsim.OpenDownloadStore(filepath.Join(h13Dir, "euicc-downloads.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	nowH13 := time.Now().UTC()
	if _, _, err := seedDL.Begin(agentsim.DownloadRecord{
		OperationID: h13OpID,
		EID:         h13EID,
		Job: agentlink.EUICCDownloadJob{
			State:     agentlink.EUICCDownloadUncertain,
			Stage:     agentlink.EUICCDownloadStageInstall,
			Code:      "result_unknown_after_restart",
			StartedAt: nowH13,
			UpdatedAt: nowH13,
		},
	}); err != nil {
		seedDL.Close()
		t.Fatal(err)
	}
	if err := seedDL.Close(); err != nil {
		t.Fatal(err)
	}

	h13BlockCh := make(chan struct{})
	const fakeMutexHandle = windows.Handle(0x4D44)
	h13Standalone, err := newStandaloneClientWithDeps(
		context.Background(),
		h13Dir,
		parityBlockingMonitorFactory{blockCh: h13BlockCh},
		&parityFakeExclusiveConnector{},
		func() (windows.Handle, error) { return fakeMutexHandle, nil },
	)
	if err != nil {
		t.Fatalf("H13 newStandaloneClientWithDeps failed: %v", err)
	}
	var closeHandleCalls atomic.Int32
	var closedHandleVal atomic.Uintptr
	h13Standalone.mu.Lock()
	h13Standalone.closeHandleFn = func(h windows.Handle) error {
		closeHandleCalls.Add(1)
		closedHandleVal.Store(uintptr(h))
		return nil
	}
	h13Standalone.mu.Unlock()

	h13CloseDone := make(chan struct{})
	go func() {
		h13Standalone.Close()
		close(h13CloseDone)
	}()
	// While monitor worker is blocked, Close() MUST NOT release the ownership handle or return!
	time.Sleep(60 * time.Millisecond)
	if closeHandleCalls.Load() != 0 {
		close(h13BlockCh)
		t.Fatalf("H13 regression: ownership handle closed while monitor worker still blocked (calls=%d)", closeHandleCalls.Load())
	}
	close(h13BlockCh)
	select {
	case <-h13CloseDone:
	case <-time.After(3 * time.Second):
		t.Fatal("H13 regression: standalone Close() hung on persisted EUICCDownloadUncertain record")
	}
	if closeHandleCalls.Load() != 1 || windows.Handle(closedHandleVal.Load()) != fakeMutexHandle {
		t.Fatalf("H13 regression: closeHandleFn = (calls=%d handle=0x%X), want (1, 0x%X)",
			closeHandleCalls.Load(), closedHandleVal.Load(), fakeMutexHandle)
	}
	// Reopen Bolt to confirm the persisted uncertain download record survived clean shutdown!
	verifyDL, err := agentsim.OpenDownloadStore(filepath.Join(h13Dir, "euicc-downloads.db"), time.Second)
	if err != nil {
		t.Fatalf("H13 reopen euicc-downloads.db failed: %v", err)
	}
	if rec, found, getErr := verifyDL.Get(h13OpID); getErr != nil || !found || rec.Job.State != agentlink.EUICCDownloadUncertain {
		verifyDL.Close()
		t.Fatalf("H13 regression: persisted uncertain download lost across clean Close: found=%t rec=%+v err=%v", found, rec, getErr)
	}
	_ = verifyDL.Close()

	// 2. H1 + M7: GUI PIN verification populates OwnershipGeneration, rejects stale
	// generation, AND drives a real VERIFY PIN APDU (90 00) on valid generation!
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	_, ws, _, cleanup := newTestWindowsWorkspace(t, srv, &testHeadlessAudioFactory{}, &testLocalPipeStub{})
	defer cleanup()

	pinCard := &parityFakeExclusiveCard{cardID: "8944000000000000001"}
	pinStateDir := t.TempDir()
	pinStandalone, err := newStandaloneClientWithDeps(
		context.Background(),
		pinStateDir,
		parityStaticMonitorFactory{readers: []agentreader.Reader{{
			Name:              "Reader PIN",
			CardPresent:       true,
			SessionGeneration: "phys-pin-1",
		}}},
		&parityFakeExclusiveConnector{card: pinCard},
		func() (windows.Handle, error) { return 0, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	defer pinStandalone.Close()

	modeResp, err := pinStandalone.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader PIN",
		Mode:       readerModeLocal,
	})
	if err != nil || modeResp.OwnershipGeneration == 0 {
		t.Fatalf("pin standalone SetReaderMode = (%+v, %v)", modeResp, err)
	}
	// Wait until the scripted SIM session reads ICCID and exposes phys-pin-1.
	pinReadyDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(pinReadyDeadline) {
		ls, lsErr := pinStandalone.LocalStatus(context.Background())
		if lsErr == nil && len(ls.Readers) > 0 && ls.Readers[0].CardID == "8944000000000000001" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	ws.setLocalOps(pinStandalone)
	// Stale ownership generation MUST be rejected by production authorization handler.
	staleErr := ws.submitLocalSIMPINVerify(context.Background(), localReaderStatus{
		ReaderName:          "Reader PIN",
		SessionGeneration:   "phys-pin-1",
		OwnershipGeneration: modeResp.OwnershipGeneration + 99,
		CardID:              "8944000000000000001",
	}, "1234")
	if staleErr == nil || !strings.Contains(staleErr.Error(), "ownership_generation_mismatch") {
		t.Fatalf("stale PIN OwnershipGeneration err = %v, want ownership_generation_mismatch", staleErr)
	}
	// Valid OwnershipGeneration MUST succeed end-to-end and transmit the exact VERIFY PIN APDU.
	validGenErr := ws.submitLocalSIMPINVerify(context.Background(), localReaderStatus{
		ReaderName:          "Reader PIN",
		SessionGeneration:   "phys-pin-1",
		OwnershipGeneration: modeResp.OwnershipGeneration,
		CardID:              "8944000000000000001",
	}, "1234")
	if validGenErr != nil {
		t.Fatalf("H1/M7 regression: valid PIN verify failed: %v", validGenErr)
	}
	verifyAPDUs := pinCard.recordedVerifyAPDUs()
	if len(verifyAPDUs) != 1 || hex.EncodeToString(verifyAPDUs[0]) != "002000010831323334ffffffff" {
		t.Fatalf("H1/M7 regression: recorded VERIFY APDUs = %x, want [002000010831323334ffffffff]", verifyAPDUs)
	}

	// 3. B3 + B5 + B6 + H2 + H4 + H5 + H7 + M1 + M2 + M3 + M7: Real localManagementHandler +
	// real localCallLeaseStore + real agentsim.Manager + real pipe helperProcess!
	const dlEID = "89049032000000000000000000000099"
	realStateDir := t.TempDir()
	realCoord := newLocalReaderCoordinator(realStateDir, true, "win-agent-parity", nil)
	realCoord.detacher = &fakeSharedReaderDetacher{
		connected: true,
		resp:      agentlink.ReaderDetachResponse{Accepted: true, ReleaseToken: "tok-real-B"},
	}
	cardB := &testScriptedEUICCCard{eidHex: dlEID, cardID: "8944111111111111111"}
	realDLStore, err := agentsim.OpenDownloadStore(filepath.Join(realStateDir, "euicc-downloads.db"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer realDLStore.Close()
	realMgr, err := agentsim.NewManagerWithDownloadStore(&testScriptedEUICCConnector{card: cardB}, nil, realDLStore)
	if err != nil {
		t.Fatal(err)
	}
	realMgr.SetExclusiveReaderPolicy(func(name string) bool { return !realCoord.AllowCoreShare(name) })
	realCoord.handoffMu.Lock()
	realCoord.standalone = realMgr
	realCoord.handoffMu.Unlock()

	sessBCtx, sessBCancel := context.WithCancel(context.Background())
	sessBDone := make(chan error, 1)
	go func() {
		sessBDone <- realMgr.Run(sessBCtx, agentreader.Reader{
			Name:              "Reader B",
			CardPresent:       true,
			SessionGeneration: "gen-sim-A",
		})
	}()
	sessDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(sessDeadline) {
		if s, ok := realMgr.FindSessionByReader("Reader B"); ok && s.CardID == "8944111111111111111" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	realCaller := localManagementCaller{
		UserSID:         "S-1-5-21-7777",
		HardwareControl: true,
		GrantRevision:   "rev-real",
		ServiceSession:  "svc-real-1",
	}
	var realSettings config
	realSettings.Agent.ID = "win-agent-parity"
	realHandler := &localManagementHandler{
		settings:       realSettings,
		session:        "svc-real-1",
		slots:          make(chan struct{}, 4),
		enableLocalOps: true,
		authorize:      func() error { return nil },
		ops: localManagementOps{
			coordinator: realCoord,
		},
	}
	realOps := &parityRealHandlerLocalOps{
		testLocalPipeStub: &testLocalPipeStub{},
		handler:           realHandler,
		caller:            realCaller,
	}
	var modeRespB readerModeSwitchResponse
	if _, _, err := realOps.postJSON("/v1/local/readers/mode", readerModeSwitchRequest{
		ReaderName: "Reader B",
		Mode:       readerModeLocal,
	}, &modeRespB); err != nil || modeRespB.OwnershipGeneration == 0 {
		sessBCancel()
		<-sessBDone
		t.Fatalf("real handler SetReaderMode(Reader B) = (%+v, %v)", modeRespB, err)
	}
	// M7: Switching Shared->Local drains the initial gen-sim-A session; wait for it
	// to exit cleanly, then reconnect an exclusive local session (gen-sim-local-1)
	// just as the PC/SC reader worker does in production!
	select {
	case <-sessBDone:
	case <-time.After(3 * time.Second):
		sessBCancel()
		<-sessBDone
		t.Fatal("M7 regression: Shared->Local handoff did not drain initial gen-sim-A session")
	}
	sessBCancel()

	sessLocalCtx, sessLocalCancel := context.WithCancel(context.Background())
	sessLocalDone := make(chan error, 1)
	go func() {
		sessLocalDone <- realMgr.Run(sessLocalCtx, agentreader.Reader{
			Name:              "Reader B",
			CardPresent:       true,
			SessionGeneration: "gen-sim-local-1",
		})
	}()
	var sessLocalCleaned atomic.Bool
	cleanupLocalSess := func() {
		if sessLocalCleaned.CompareAndSwap(false, true) {
			sessLocalCancel()
			<-sessLocalDone
		}
	}
	defer cleanupLocalSess()
	localSessDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(localSessDeadline) {
		if s, ok := realMgr.FindSessionByReader("Reader B"); ok && s.Exclusive && s.SessionGeneration == "gen-sim-local-1" && s.CardID == "8944111111111111111" && s.EUICC != nil && s.EUICC.EID == dlEID {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if s, ok := realMgr.FindSessionByReader("Reader B"); !ok || !s.Exclusive || s.SessionGeneration != "gen-sim-local-1" || s.CardID != "8944111111111111111" {
		t.Fatalf("M7 regression: exclusive post-handoff session not live: ok=%t sess=%+v", ok, s)
	}

	ws.setLocalOps(realOps)
	journalPath := filepath.Join(t.TempDir(), "sms-b3.dpapi")
	ws.mu.Lock()
	ws.localJournals = newDPAPILocalJournalsStore(journalPath, protectUserDPAPI, unprotectUserDPAPI)
	ws.mu.Unlock()

	h2cR, h2cW := io.Pipe()
	c2hR, c2hW := io.Pipe()
	defer h2cR.Close()
	defer h2cW.Close()
	defer c2hR.Close()
	defer c2hW.Close()

	var rtBCloseOnce sync.Once
	rtBDone := make(chan struct{})
	rt := &localVoWiFiRuntime{
		readerName: "Reader B",
		lineID:     localVoWiFiLineID("Reader B"),
		cancel:     func() { rtBCloseOnce.Do(func() { close(rtBDone) }) },
		done:       rtBDone,
		state: localVoWiFiSessionState{
			LineID:            localVoWiFiLineID("Reader B"),
			ReaderName:        "Reader B",
			ICCID:             "8944111111111111111",
			SessionGeneration: "gen-sim-local-1",
			OwnershipGen:      modeRespB.OwnershipGeneration,
			State:             "registered",
		},
	}
	var smsDispatches atomic.Int32
	hangupAReceived := make(chan struct{}, 1)
	hangupARelease := make(chan struct{})
	go func() {
		for {
			var hdr [5]byte
			if _, err := io.ReadFull(c2hR, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(hdr[0:4])
			payload := make([]byte, n)
			if _, err := io.ReadFull(c2hR, payload); err != nil {
				return
			}
			if hdr[4] != helperFrameControl {
				continue
			}
			var req helperIPCEnvelope
			if json.Unmarshal(payload, &req) != nil || req.Type != "rpc" {
				continue
			}
			switch req.Method {
			case "answer":
				var params struct {
					CallID string `json:"call_id"`
				}
				_ = json.Unmarshal(req.Params, &params)
				if params.CallID == "call-A-late-hangup" || params.CallID == "call-B-active" {
					raw, _ := json.Marshal(helperIPCEnvelope{
						Type: "rpc_result",
						ID:   req.ID,
						OK:   true,
					})
					_ = writeHelperFrame(h2cW, helperFrameControl, raw)
					continue
				}
				if params.CallID == "inc-race-1" {
					// H2/M2 race: emit terminal call_ended BEFORE returning OK answer RPC!
					raceEnd, _ := json.Marshal(helperIPCEnvelope{
						Type:  "event",
						Event: &helperVoWiFiEvent{Kind: "call_ended", CallID: "inc-race-1", Code: "remote_bye"},
					})
					_ = writeHelperFrame(h2cW, helperFrameControl, raceEnd)
					time.Sleep(50 * time.Millisecond)
					raw, _ := json.Marshal(helperIPCEnvelope{
						Type: "rpc_result",
						ID:   req.ID,
						OK:   true,
					})
					_ = writeHelperFrame(h2cW, helperFrameControl, raw)
					continue
				}
				// B6: Return typed ending_unknown outcome on failed answer!
				resBytes, _ := json.Marshal(helperAnswerResult{
					CallID:        params.CallID,
					Outcome:       "ending_unknown",
					Reason:        "attach_failed_bye_timeout",
					EndingUnknown: true,
				})
				raw, _ := json.Marshal(helperIPCEnvelope{
					Type:   "rpc_result",
					ID:     req.ID,
					OK:     false,
					Error:  "attach_failed_bye_timeout",
					Result: resBytes,
				})
				_ = writeHelperFrame(h2cW, helperFrameControl, raw)
			case "hangup":
				var params struct {
					CallID string `json:"call_id"`
				}
				_ = json.Unmarshal(req.Params, &params)
				if params.CallID == "call-A-late-hangup" {
					reqID := req.ID
					go func() {
						select {
						case hangupAReceived <- struct{}{}:
						default:
						}
						<-hangupARelease
						raw, _ := json.Marshal(helperIPCEnvelope{
							Type: "rpc_result",
							ID:   reqID,
							OK:   true,
						})
						_ = writeHelperFrame(h2cW, helperFrameControl, raw)
					}()
					continue
				}
				raw, _ := json.Marshal(helperIPCEnvelope{
					Type: "rpc_result",
					ID:   req.ID,
					OK:   true,
				})
				_ = writeHelperFrame(h2cW, helperFrameControl, raw)
			case "send_sms":
				count := smsDispatches.Add(1)
				if count == 1 {
					// B3: Intact failure RPC with zero acknowledged parts but PossiblyDispatched=true
					// (carrier accepted segment 1 then EOF'd before response).
					resBytes, _ := json.Marshal(helperSMSResult{
						MessageID:          "unc-part1",
						PartsSubmitted:     0,
						PartsTotal:         2,
						PossiblyDispatched: true,
						State:              "failed",
					})
					raw, _ := json.Marshal(helperIPCEnvelope{
						Type:   "rpc_result",
						ID:     req.ID,
						OK:     false,
						Error:  "carrier_eof_after_write",
						Result: resBytes,
					})
					_ = writeHelperFrame(h2cW, helperFrameControl, raw)
					continue
				}
				resBytes, _ := json.Marshal(helperSMSResult{
					MessageID:      fmt.Sprintf("ok-%d", count),
					PartsSubmitted: 1,
					PartsTotal:     1,
					State:          "submitted",
				})
				raw, _ := json.Marshal(helperIPCEnvelope{
					Type:   "rpc_result",
					ID:     req.ID,
					OK:     true,
					Result: resBytes,
				})
				_ = writeHelperFrame(h2cW, helperFrameControl, raw)
			}
		}
	}()

	hp := newPipeHelperProcess(nil, 0, c2hW, h2cR, func(instID uint64, ev helperVoWiFiEvent) {
		ws.localVoWiFi.handleHelperEvent(rt, instID, "gen-sim-local-1", ev)
	}, nil, nil)
	rt.helper = hp
	rt.helperInstance = hp.instanceID
	ws.localVoWiFi.mu.Lock()
	ws.localVoWiFi.sessions["Reader B"] = rt
	ws.localVoWiFi.mu.Unlock()

	// B5 + B6: Answer acquires real lease with full tuple (ICCID + SessionGen + OwnershipGen)
	// and retains uncertain lease on ending_unknown!
	inc := incomingCallItem{
		Source: "local",
		LineID: localVoWiFiLineID("Reader B"),
		CallID: "inc-b6-1",
		Caller: "+447700900555",
	}
	if err := ws.localVoWiFi.Answer(context.Background(), inc); err == nil {
		t.Fatal("expected ending_unknown Answer to return error")
	}
	lease, exists, err := realCoord.leases.Get("Reader B")
	if err != nil || !exists || lease.State != "uncertain" {
		t.Fatalf("B6/M7 regression: real store ending_unknown lease = (%+v, exists=%t, err=%v), want uncertain retained", lease, exists, err)
	}

	// H4: StopReaderChecked MUST refuse teardown while call is uncertain.
	if err := ws.localVoWiFi.StopReaderChecked("Reader B"); !errors.Is(err, errLocalCallBlocksLifecycle) {
		t.Fatalf("H4 regression: StopReaderChecked during uncertain call = %v, want errLocalCallBlocksLifecycle", err)
	}

	// H2/M2: Transient confirm_ended failure MUST retain visible PendingLeaseConfirmCallID
	// and real lease until RetryConfirmCallLease succeeds!
	realOps.failConfirmEnded.Store(true)
	ev1, _ := json.Marshal(helperIPCEnvelope{
		Type:  "event",
		Event: &helperVoWiFiEvent{Kind: "call_ending_unknown", CallID: "inc-b6-1", Code: "bye_timeout"},
	})
	ev2, _ := json.Marshal(helperIPCEnvelope{
		Type:  "event",
		Event: &helperVoWiFiEvent{Kind: "call_ended", CallID: "inc-b6-1", Code: "remote_ended"},
	})
	_ = writeHelperFrame(h2cW, helperFrameControl, ev1)
	_ = writeHelperFrame(h2cW, helperFrameControl, ev2)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		pendingID := rt.state.PendingLeaseConfirmCallID
		pendingErr := rt.state.PendingLeaseConfirmErr
		rt.mu.Unlock()
		if pendingID == "inc-b6-1" && pendingErr != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	rt.mu.Lock()
	gotPendingID, gotPendingErr := rt.state.PendingLeaseConfirmCallID, rt.state.PendingLeaseConfirmErr
	rt.mu.Unlock()
	if gotPendingID != "inc-b6-1" || gotPendingErr == "" {
		t.Fatalf("H2/M2 regression: failed confirm_ended did not retain visible retry state: id=%q err=%q", gotPendingID, gotPendingErr)
	}
	if _, stillExists, _ := realCoord.leases.Get("Reader B"); !stillExists {
		t.Fatal("H2/M2 regression: real lease disappeared despite confirm_ended failure")
	}
	// Restore pipe and retry confirmation -> clears both real lease and local retry state!
	realOps.failConfirmEnded.Store(false)
	if err := ws.localVoWiFi.RetryConfirmCallLease(context.Background(), "Reader B", hp.instanceID, "inc-b6-1"); err != nil {
		t.Fatalf("RetryConfirmCallLease failed after pipe recovery: %v", err)
	}
	if l, stillExists, _ := realCoord.leases.Get("Reader B"); stillExists {
		t.Fatalf("H2/M2 regression: real lease was not cleared after RetryConfirmCallLease: %+v", l)
	}
	rt.mu.Lock()
	if rt.state.PendingLeaseConfirmCallID != "" || rt.state.PendingLeaseConfirmInstID != 0 || rt.state.EndingUnknown || rt.state.UncertainCallID != "" {
		stSnap := rt.state
		rt.mu.Unlock()
		t.Fatalf("H2/M2 regression: local retry state not cleared: %+v", stSnap)
	}
	rt.mu.Unlock()

	// H2/M2: Late call_ending_unknown after terminal call_ended for the same
	// (helperInstance, callID) MUST be ignored (terminal state is final!).
	ws.localVoWiFi.handleHelperEvent(rt, hp.instanceID, "gen-sim-local-1", helperVoWiFiEvent{
		Kind:   "call_ending_unknown",
		CallID: "inc-b6-1",
		Code:   "late_stale_uncertainty",
	})
	rt.mu.Lock()
	if rt.state.EndingUnknown || rt.state.UncertainCallID != "" || rt.state.ActiveCall != nil {
		rt.mu.Unlock()
		t.Fatalf("H2/M2 regression: late call_ending_unknown resurrected terminated call inc-b6-1: %+v", rt.state)
	}
	rt.mu.Unlock()

	// H2/M2: Stale queued RetryConfirmCallLease from an earlier call (inc-b6-1)
	// MUST NOT clear the real fence for a newer genuinely uncertain call (inc-b6-2)!
	incB62 := incomingCallItem{
		Source: "local",
		LineID: localVoWiFiLineID("Reader B"),
		CallID: "inc-b6-2",
		Caller: "+447700900557",
	}
	if err := ws.localVoWiFi.Answer(context.Background(), incB62); err == nil {
		t.Fatal("expected ending_unknown Answer for inc-b6-2 to return error")
	}
	if staleRetryErr := ws.localVoWiFi.RetryConfirmCallLease(context.Background(), "Reader B", hp.instanceID, "inc-b6-1"); staleRetryErr == nil {
		t.Fatal("H2/M2 regression: stale RetryConfirmCallLease(inc-b6-1) succeeded while inc-b6-2 was uncertain")
	}
	if l, stillExists, _ := realCoord.leases.Get("Reader B"); !stillExists || l.OperationID != "inc-b6-2" || l.State != "uncertain" {
		t.Fatalf("H2/M2 regression: stale retry cleared or altered inc-b6-2 lease: exists=%t lease=%+v", stillExists, l)
	}
	evB62End, _ := json.Marshal(helperIPCEnvelope{
		Type:  "event",
		Event: &helperVoWiFiEvent{Kind: "call_ended", CallID: "inc-b6-2", Code: "remote_ended"},
	})
	_ = writeHelperFrame(h2cW, helperFrameControl, evB62End)
	b62Wait := time.Now().Add(3 * time.Second)
	for time.Now().Before(b62Wait) {
		if _, exists, _ := realCoord.leases.Get("Reader B"); !exists {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if l, exists, _ := realCoord.leases.Get("Reader B"); exists {
		t.Fatalf("cleanup call_ended for inc-b6-2 left lease: %+v", l)
	}

	// H4: Mid-flight call admission (inFlightCallAdmissions > 0) MUST block
	// StopReaderChecked teardown until admission settles!
	h4Entered := make(chan struct{})
	h4Release := make(chan struct{})
	var h4Once sync.Once
	realOps.acquireHook = func(req localCallLeaseRequest) {
		if req.OperationID == "inc-h4-midflight" {
			h4Once.Do(func() {
				close(h4Entered)
				<-h4Release
			})
		}
	}
	h4AnsDone := make(chan error, 1)
	go func() {
		h4AnsDone <- ws.localVoWiFi.Answer(context.Background(), incomingCallItem{
			Source: "local",
			LineID: localVoWiFiLineID("Reader B"),
			CallID: "inc-h4-midflight",
			Caller: "+447700900558",
		})
	}()
	select {
	case <-h4Entered:
	case <-time.After(3 * time.Second):
		close(h4Release)
		t.Fatal("H4 regression: mid-flight Answer did not reach UpdateCallLease(acquire)")
	}
	if stopErr := ws.localVoWiFi.StopReaderChecked("Reader B"); !errors.Is(stopErr, errLocalCallBlocksLifecycle) {
		close(h4Release)
		<-h4AnsDone
		t.Fatalf("H4 regression: StopReaderChecked allowed teardown during mid-flight admission: %v", stopErr)
	}
	close(h4Release)
	<-h4AnsDone
	realOps.acquireHook = nil
	evH4End, _ := json.Marshal(helperIPCEnvelope{
		Type:  "event",
		Event: &helperVoWiFiEvent{Kind: "call_ended", CallID: "inc-h4-midflight", Code: "remote_ended"},
	})
	_ = writeHelperFrame(h2cW, helperFrameControl, evH4End)
	h4Wait := time.Now().Add(3 * time.Second)
	for time.Now().Before(h4Wait) {
		_, exists, _ := realCoord.leases.Get("Reader B")
		rt.mu.Lock()
		pending := rt.state.PendingLeaseConfirmCallID != "" || rt.state.ActiveCall != nil
		rt.mu.Unlock()
		if !exists && !pending {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// H2/M2 race: remote BYE (call_ended) arrives while answer RPC is returning OK;
	// terminal state is final so returning answer RPC MUST NOT reinstall ActiveCall!
	incRace := incomingCallItem{
		Source: "local",
		LineID: localVoWiFiLineID("Reader B"),
		CallID: "inc-race-1",
		Caller: "+447700900556",
	}
	if err := ws.localVoWiFi.Answer(context.Background(), incRace); err != nil {
		t.Fatalf("racing remote BYE Answer returned unexpected error: %v", err)
	}
	rt.mu.Lock()
	if rt.state.ActiveCall != nil || rt.state.EndingUnknown || rt.state.UncertainCallID != "" {
		stSnap := rt.state
		rt.mu.Unlock()
		t.Fatalf("H2/M2 regression: returning Answer RPC reinstalled call after terminal call_ended: %+v", stSnap)
	}
	rt.mu.Unlock()
	if l, stillExists, _ := realCoord.leases.Get("Reader B"); stillExists {
		t.Fatalf("H2/M2 regression: racing call_ended left lingering real lease: %+v", l)
	}
	raceWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(raceWait) {
		rt.mu.Lock()
		pending := rt.state.PendingLeaseConfirmCallID != ""
		rt.mu.Unlock()
		if !pending {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// H2/M2 late successful hangup for Call A MUST NOT tear down Call B's active
	// call state, audio device, journal, or service lease!
	if err := ws.localVoWiFi.Answer(context.Background(), incomingCallItem{
		Source: "local", LineID: localVoWiFiLineID("Reader B"), CallID: "call-A-late-hangup", Caller: "+447700900559",
	}); err != nil {
		t.Fatalf("H2/M2 setup: Answer(call-A-late-hangup) failed: %v", err)
	}
	hangupADone := make(chan error, 1)
	go func() {
		hangupADone <- ws.localVoWiFi.Hangup(context.Background(), localVoWiFiLineID("Reader B"), "call-A-late-hangup")
	}()
	select {
	case <-hangupAReceived:
	case <-time.After(3 * time.Second):
		close(hangupARelease)
		t.Fatal("H2/M2 setup: Hangup(call-A-late-hangup) did not reach helper")
	}
	// Deliver call_ended for A (clearing A's lease), then admit Call B!
	evAEnd, _ := json.Marshal(helperIPCEnvelope{
		Type:  "event",
		Event: &helperVoWiFiEvent{Kind: "call_ended", CallID: "call-A-late-hangup", Code: "remote_bye"},
	})
	_ = writeHelperFrame(h2cW, helperFrameControl, evAEnd)
	waitAClear := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitAClear) {
		_, exists, _ := realCoord.leases.Get("Reader B")
		rt.mu.Lock()
		pending := rt.state.PendingLeaseConfirmCallID != "" || rt.state.ActiveCall != nil
		rt.mu.Unlock()
		if !exists && !pending {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if err := ws.localVoWiFi.Answer(context.Background(), incomingCallItem{
		Source: "local", LineID: localVoWiFiLineID("Reader B"), CallID: "call-B-active", Caller: "+447700900560",
	}); err != nil {
		close(hangupARelease)
		t.Fatalf("H2/M2 setup: Answer(call-B-active) failed: %v", err)
	}
	rt.mu.Lock()
	callBDev, _ := rt.audioDev.(*testHeadlessAudioDevice)
	rt.mu.Unlock()
	if callBDev == nil {
		close(hangupARelease)
		t.Fatal("H2/M2 setup: expected testHeadlessAudioDevice attached for call-B-active")
	}
	// Release Call A's late OK hangup response -> Call B MUST remain intact!
	close(hangupARelease)
	if hErr := <-hangupADone; hErr != nil {
		t.Fatalf("H2/M2 regression: late Hangup(A) returned error: %v", hErr)
	}
	rt.mu.Lock()
	gotActiveB := rt.state.ActiveCall
	gotAudioB := rt.audioDev
	rt.mu.Unlock()
	callBDev.mu.Lock()
	callBDevStopped := callBDev.stopped
	callBDev.mu.Unlock()
	if gotActiveB == nil || gotActiveB.CallID != "call-B-active" || gotAudioB == nil || callBDevStopped {
		t.Fatalf("H2/M2 regression: late OK Hangup(A) tore down active Call B: active=%+v audioNil=%t audioStopped=%t",
			gotActiveB, gotAudioB == nil, callBDevStopped)
	}
	if leaseB, existsB, _ := realCoord.leases.Get("Reader B"); !existsB || leaseB.OperationID != "call-B-active" || leaseB.State != "active" {
		t.Fatalf("H2/M2 regression: late OK Hangup(A) corrupted Call B lease: exists=%t lease=%+v", existsB, leaseB)
	}
	if _, journalCalls, jErr := ws.getLocalJournalsStore().Snapshot(); jErr == nil {
		for _, jc := range journalCalls {
			if jc.CallID == "call-B-active" && jc.Status == "ended" {
				t.Fatalf("H2/M2 regression: late OK Hangup(A) journaled active Call B as ended: %+v", jc)
			}
		}
	}
	// Cleanly end Call B via call_ended before continuing.
	evBEnd, _ := json.Marshal(helperIPCEnvelope{
		Type:  "event",
		Event: &helperVoWiFiEvent{Kind: "call_ended", CallID: "call-B-active", Code: "normal_clear"},
	})
	_ = writeHelperFrame(h2cW, helperFrameControl, evBEnd)
	waitBClear := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitBClear) {
		if _, exists, _ := realCoord.leases.Get("Reader B"); !exists {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// B3: Intact failure RPC with PartsSubmitted==0 and PossiblyDispatched==true MUST
	// persist dispatched_uncertain across restart and block unconfirmed resend!
	smsErr := ws.localVoWiFi.SendSMSWithConfirmedPrior(context.Background(), localVoWiFiLineID("Reader B"), "8944111111111111111", "gen-sim-local-1", "+447700900888", "Paid SMS body", "compose-b3-1", "")
	if smsErr == nil {
		t.Fatal("expected PossiblyDispatched SMS failure to return error")
	}
	// Reload DPAPI journal from disk (simulating GUI restart) and verify duplicate suppression.
	reloadedJournal := newDPAPILocalJournalsStore(journalPath, protectUserDPAPI, unprotectUserDPAPI)
	ws.mu.Lock()
	ws.localJournals = reloadedJournal
	ws.mu.Unlock()
	dupErr := ws.localVoWiFi.SendSMSWithConfirmedPrior(context.Background(), localVoWiFiLineID("Reader B"), "8944111111111111111", "gen-sim-local-1", "+447700900888", "Paid SMS body", "compose-b3-2", "")
	if !errors.Is(dupErr, errLocalSMSDuplicateUncertain) {
		t.Fatalf("B3 regression: unconfirmed retry after PossiblyDispatched reload = %v, want errLocalSMSDuplicateUncertain", dupErr)
	}
	paidBodySum := sha256.Sum256([]byte("Paid SMS body"))
	uncertainPaidIntent, findPaidErr := reloadedJournal.FindUncertainSMSIntent(localVoWiFiLineID("Reader B"), "8944111111111111111", "+447700900888", hex.EncodeToString(paidBodySum[:]))
	if findPaidErr != nil || uncertainPaidIntent == nil || uncertainPaidIntent.OperationID == "" {
		t.Fatalf("B3 setup: missing persisted uncertain intent: it=%+v err=%v", uncertainPaidIntent, findPaidErr)
	}
	// Explicit confirmation matching the EXACT prior uncertain OperationID succeeds under a
	// single composeOpID; a rapid second click reusing the SAME composeOpID MUST be coalesced!
	beforeDouble := smsDispatches.Load()
	if err := ws.localVoWiFi.SendSMSWithConfirmedPrior(context.Background(), localVoWiFiLineID("Reader B"), "8944111111111111111", "gen-sim-local-1", "+447700900888", "Paid SMS body", "compose-dbl-1", uncertainPaidIntent.OperationID); err != nil {
		t.Fatalf("explicitly confirmed local SMS retry failed: %v", err)
	}
	if dupClickErr := ws.localVoWiFi.SendSMSWithConfirmedPrior(context.Background(), localVoWiFiLineID("Reader B"), "8944111111111111111", "gen-sim-local-1", "+447700900888", "Paid SMS body", "compose-dbl-1", uncertainPaidIntent.OperationID); !errors.Is(dupClickErr, errLocalSMSDuplicateCompose) {
		t.Fatalf("B3 regression: duplicate composeOpID click = %v, want errLocalSMSDuplicateCompose", dupClickErr)
	}
	if gotDelta := smsDispatches.Load() - beforeDouble; gotDelta != 1 {
		t.Fatalf("B3 regression: double-click dispatched %d times, want 1", gotDelta)
	}

	// B3 eviction + cross-reader ICCID + normalized-recipient survival:
	// Record an uncertain intent on Reader A with spaced recipient "+44 7700 900999",
	// push 420 terminal "submitted" intents (> maxLocalJournalMessages=400), reload
	// from disk, then retry with the same ICCID on Reader B -> MUST stay blocked!
	b3EvictPath := filepath.Join(t.TempDir(), "sms-b3-evict.dpapi")
	b3EvictStore := newDPAPILocalJournalsStore(b3EvictPath, protectUserDPAPI, unprotectUserDPAPI)
	surviveSum := sha256.Sum256([]byte("Survive 420 sends"))
	if err := b3EvictStore.UpsertSMSIntent(localSMSIntent{
		OperationID:       "op-unc-survive-420",
		Source:            "local",
		ReaderName:        "Reader A",
		LineID:            localVoWiFiLineID("Reader A"),
		ICCID:             "8944111111111111111",
		SessionGeneration: "gen-old-readerA",
		Recipient:         "+44 7700 900999",
		BodySHA256:        hex.EncodeToString(surviveSum[:]),
		State:             "dispatched_uncertain",
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < maxLocalJournalMessages+20; i++ {
		if err := b3EvictStore.UpsertSMSIntent(localSMSIntent{
			OperationID: fmt.Sprintf("op-term-%04d", i),
			Source:      "local",
			ReaderName:  "Reader B",
			LineID:      localVoWiFiLineID("Reader B"),
			ICCID:       "8944111111111111111",
			Recipient:   "+447700900111",
			BodySHA256:  fmt.Sprintf("hash-%04d", i),
			State:       "submitted",
		}); err != nil {
			t.Fatal(err)
		}
	}
	reloadedEvict := newDPAPILocalJournalsStore(b3EvictPath, protectUserDPAPI, unprotectUserDPAPI)
	ws.mu.Lock()
	ws.localJournals = reloadedEvict
	ws.mu.Unlock()
	if evictDupErr := ws.localVoWiFi.SendSMSWithConfirmedPrior(context.Background(), localVoWiFiLineID("Reader B"), "8944111111111111111", "gen-sim-local-1", "+447700900999", "Survive 420 sends", "compose-after-420", ""); !errors.Is(evictDupErr, errLocalSMSDuplicateUncertain) {
		t.Fatalf("B3 regression: unresolved intent lost after 420 sends or reader move: err=%v, want errLocalSMSDuplicateUncertain", evictDupErr)
	}
	// B3 source-scoped confirmation + exact priorOpID enforcement:
	// Seed an older uncertain Core SMS for the SAME ICCID and recipient with a
	// different body alongside the local uncertain intent "op-unc-survive-420".
	// 1. Passing the Core operation ID to SendSMSWithConfirmedPrior MUST fail under rt.smsMu!
	// 2. Driving ws.sendSMS() on local Reader B MUST prompt specifically for
	//    "op-unc-survive-420" (NEVER "core-unc-same-sim") and dispatch EXACTLY ONCE!
	ws.comms.mu.Lock()
	ws.comms.smsJournal["core-unc-key"] = &smsJournalEntry{
		Key:         "core-unc-key",
		LineID:      "core-line-1",
		Transport:   "vowifi",
		CardID:      "8944111111111111111",
		Recipient:   "+447700900999",
		Body:        "Different Core text",
		OperationID: "core-unc-same-sim",
		MessageID:   "core-msg-1",
		State:       "uncertain",
		Error:       "core timeout",
	}
	ws.comms.smsJournalOrder = append(ws.comms.smsJournalOrder, "core-unc-key")
	ws.comms.mu.Unlock()
	if wrongOpErr := ws.localVoWiFi.SendSMSWithConfirmedPrior(context.Background(), localVoWiFiLineID("Reader B"), "8944111111111111111", "gen-sim-local-1", "+447700900999", "Survive 420 sends", "compose-wrong-op", "core-unc-same-sim"); !errors.Is(wrongOpErr, errLocalSMSDuplicateUncertain) {
		t.Fatalf("B3 regression: mismatched Core opID authorized local uncertain resend: err=%v, want errLocalSMSDuplicateUncertain", wrongOpErr)
	}
	var confirmPrompt string
	var confirmCalled atomic.Int32
	ws.mu.Lock()
	ws.selectedLineID = localVoWiFiLineID("Reader B")
	ws.selectedLineSource = "local"
	ws.selectedLineICCID = "8944111111111111111"
	ws.selectedLineSessionGen = "gen-sim-local-1"
	ws.selectedLineMissing = false
	ws.smsComposeDraftSig = ""
	ws.smsComposeOpID = ""
	ws.confirmUncertainSMSFn = func(_ string, body string, onConfirm func(bool)) {
		confirmPrompt = body
		confirmCalled.Add(1)
		onConfirm(true)
	}
	ws.mu.Unlock()
	beforeGUIConfirm := smsDispatches.Load()
	doFyneUIAndWait(func() {
		ws.smsRecipientEntry.SetText("+447700900999")
		ws.smsBodyEntry.SetText("Survive 420 sends")
		ws.sendSMS()
	})
	guiDispatchWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(guiDispatchWait) {
		ws.mu.Lock()
		sending := ws.smsSending
		ws.mu.Unlock()
		if !sending && smsDispatches.Load() > beforeGUIConfirm {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	ws.mu.Lock()
	ws.confirmUncertainSMSFn = nil
	ws.mu.Unlock()
	if confirmCalled.Load() != 1 || !strings.Contains(confirmPrompt, "op-unc-survive-420") || strings.Contains(confirmPrompt, "core-unc-same-sim") {
		t.Fatalf("B3 GUI regression: reader-move confirmation = (calls=%d prompt=%q), want 1 call referencing op-unc-survive-420 and NOT core-unc-same-sim",
			confirmCalled.Load(), confirmPrompt)
	}
	if gotDelta := smsDispatches.Load() - beforeGUIConfirm; gotDelta != 1 {
		t.Fatalf("B3 GUI regression: confirmed reader-move retry dispatched %d times, want 1", gotDelta)
	}

	// H5: Stale ICCID/SessionGeneration rejected on dispatch, line selection invalidated on
	// SIM swap + empty snapshot, AND clicking EITHER a historical SIM A conversation OR a
	// legacy pre-upgrade local conversation (CardID=="") after SIM B registers in the same
	// reader MUST set selectedLineMissing=true instead of adopting SIM B!
	if err := ws.localVoWiFi.SendSMSWithOptions(context.Background(), localVoWiFiLineID("Reader B"), "8944999999999999999", "gen-sim-local-1", "+447700900888", "Swap test", ""); err == nil {
		t.Fatal("H5 regression: SendSMS accepted mismatched expected ICCID")
	}
	ws.mu.Lock()
	ws.selectedLineID = localVoWiFiLineID("Reader B")
	ws.selectedLineSource = "local"
	ws.selectedLineICCID = "8944111111111111111"
	ws.selectedLineSessionGen = "gen-sim-local-1"
	ws.userSelectedLine = true
	ws.mu.Unlock()
	doFyneUIAndWait(func() {
		ws.renderCommsViews(desktopCommsState{})
	})
	ws.mu.Lock()
	missingAfterEmpty := ws.selectedLineMissing
	ws.mu.Unlock()
	if !missingAfterEmpty {
		t.Fatal("H5 regression: empty line snapshot cleared missing-selection guard")
	}
	// Simulate SIM swap in Reader B on the live local VoWiFi runtime as well so
	// selectSMSConversation -> renderNow() -> mergedCommsState() sees SIM B live.
	rt.mu.Lock()
	rt.state.ICCID = "8944222222222222222"
	rt.state.SessionGeneration = "gen-sim-B"
	rt.mu.Unlock()
	doFyneUIAndWait(func() {
		ws.renderCommsViews(desktopCommsState{
			Lines: []desktopLineOption{{
				Source: "local", ReaderName: "Reader B", LineID: localVoWiFiLineID("Reader B"),
				CardID: "8944222222222222222", SessionGeneration: "gen-sim-B", Enabled: true, VoWiFiReady: true,
			}},
		})
	})
	ws.mu.Lock()
	missingAfterSwap := ws.selectedLineMissing
	ws.mu.Unlock()
	if !missingAfterSwap {
		t.Fatal("H5 regression: SIM swap in same reader silently retained line selection")
	}
	// Click historical SIM A thread -> MUST NOT adopt SIM B's ICCID/generation!
	histConvos := buildConversations([]providermessages.Record{{
		Event: providermessages.Event{
			SchemaVersion: 1,
			EventID:       "local-simA-1",
			LineID:        localVoWiFiLineID("Reader B"),
			Kind:          providermessages.KindReceived,
			Sender:        "+447700900777",
			Body:          "Hello SIM A",
			ObservedAt:    time.Now().UTC(),
		},
		Transport:         "vowifi",
		Source:            "local",
		CardID:            "8944111111111111111",
		SessionGeneration: "gen-sim-local-1",
	}})
	if len(histConvos) != 1 || histConvos[0].CardID != "8944111111111111111" {
		t.Fatalf("H5 regression: historical conversation did not preserve CardID: %+v", histConvos)
	}
	doFyneUIAndWait(func() {
		ws.selectSMSConversation(histConvos[0])
	})
	ws.mu.Lock()
	if !ws.selectedLineMissing || ws.selectedLineICCID == "8944222222222222222" || ws.selectedLineSessionGen == "gen-sim-B" {
		gotMissing, gotICCID, gotGen := ws.selectedLineMissing, ws.selectedLineICCID, ws.selectedLineSessionGen
		ws.mu.Unlock()
		t.Fatalf("H5 regression: clicking SIM A thread adopted SIM B identity: missing=%t iccid=%q gen=%q",
			gotMissing, gotICCID, gotGen)
	}
	ws.mu.Unlock()

	// Click legacy pre-upgrade local thread with EMPTY CardID -> MUST be treated as unbound!
	legacyConvos := buildConversations([]providermessages.Record{{
		Event: providermessages.Event{
			SchemaVersion: 1,
			EventID:       "local-legacy-no-cardid",
			LineID:        localVoWiFiLineID("Reader B"),
			Kind:          providermessages.KindReceived,
			Sender:        "+447700900778",
			Body:          "Legacy local SMS",
			ObservedAt:    time.Now().UTC(),
		},
		Transport: "vowifi",
		Source:    "local",
		CardID:    "",
	}})
	if len(legacyConvos) != 1 || legacyConvos[0].CardID != "" {
		t.Fatalf("H5 setup: expected legacy conversation with empty CardID, got %+v", legacyConvos)
	}
	doFyneUIAndWait(func() {
		ws.selectSMSConversation(legacyConvos[0])
	})
	ws.mu.Lock()
	if !ws.selectedLineMissing || ws.selectedLineICCID == "8944222222222222222" || ws.selectedLineSessionGen == "gen-sim-B" {
		ws.mu.Unlock()
		t.Fatalf("H5 regression: legacy empty-CardID local thread adopted SIM B: missing=%t iccid=%q gen=%q",
			ws.selectedLineMissing, ws.selectedLineICCID, ws.selectedLineSessionGen)
	}
	ws.mu.Unlock()

	// H7 + M7: LIVE queued -> running (StageInstall) -> completed eSIM download
	// through REAL localManagementHandler + owner-managed SOCKS5 proxy bridge,
	// surviving secondary GUI workspace quit, transient poll failures, and session
	// replacement, PLUS surfacing terminal DPAPI receipt write errors!
	proxyDummyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyDummyLn.Close()
	go func() {
		for {
			c, aErr := proxyDummyLn.Accept()
			if aErr != nil {
				return
			}
			_ = c.Close()
		}
	}()
	proxyAddr := proxyDummyLn.Addr().(*net.TCPAddr)
	h7ProxyProf := &clientproxy.Profile{
		ID:     "h7-proxy-1",
		Name:   "H7 Owner SOCKS5",
		Type:   "socks5",
		Server: "127.0.0.1",
		Port:   proxyAddr.Port,
	}

	dlExecStarted := make(chan string, 1)
	dlExecRelease := make(chan struct{})
	realMgr.SetDownloadExecutorForTest(func(_ context.Context, _ agentsim.Card, _ agentlink.EUICCDownloadRequest, _ []byte, proxy *agentsim.ProxySOCKS5, onStage func(agentlink.EUICCDownloadStage), onMeta func(*agentlink.EUICCDownloadMetadata)) error {
		onStage(agentlink.EUICCDownloadStageInstall)
		addr := ""
		if proxy != nil {
			addr = proxy.Address
		}
		dlExecStarted <- addr
		<-dlExecRelease
		onMeta(&agentlink.EUICCDownloadMetadata{ICCID: "8944333333333333333", ProfileName: "UK Live Profile"})
		return nil
	})

	// Secondary GUI workspace starts the proxied download, then QUITS while StageInstall runs!
	// Share ws's test Fyne app so closing ws2 never quits the global Fyne test driver used by ws.
	_, ws2, _, cleanup2 := newTestWindowsWorkspaceOnApp(t, ws.ctrl.app, false, srv, &testHeadlessAudioFactory{}, realOps)
	realOps.dlStatusFailLeft.Store(5)
	dlResp, dlStartErr := ws2.downloadLocalESIMProfile(
		context.Background(),
		localESIMState{
			ReaderName:          "Reader B",
			SessionGeneration:   "gen-sim-local-1",
			OwnershipGeneration: modeRespB.OwnershipGeneration,
			EID:                 dlEID,
		},
		"LPA:1$smdp.example.com$MATCHING-LIVE-H7",
		"",
		"",
		h7ProxyProf,
	)
	if dlStartErr == nil {
		// Expected poll-timeout/transient-transport return while job stays running on service!
		_ = dlResp
	}
	var ownerBridgeAddr string
	select {
	case ownerBridgeAddr = <-dlExecStarted:
	case <-time.After(3 * time.Second):
		close(dlExecRelease)
		cleanup2()
		t.Fatal("H7 regression: live download executor did not reach StageInstall")
	}
	if ownerBridgeAddr == "" {
		close(dlExecRelease)
		cleanup2()
		t.Fatal("H7 regression: hardware owner did not start SOCKS5 proxy bridge for ProxyProfile")
	}
	// Quit secondary GUI workspace while live download is mid-install!
	cleanup2()
	// Owner-managed proxy bridge MUST remain live and accepting TCP connections after GUI quit!
	if probeConn, dialErr := net.DialTimeout("tcp", ownerBridgeAddr, time.Second); dialErr != nil {
		close(dlExecRelease)
		t.Fatalf("H7 regression: quitting GUI severed hardware-owner proxy bridge %s: %v", ownerBridgeAddr, dialErr)
	} else {
		_ = probeConn.Close()
	}
	// Find persisted operation ID from ws2's store and copy running receipt into ws's store
	// (simulating GUI restart reopening the same DPAPI store).
	ws2Receipts, _ := ws2.getESIMStore().ListDownloadReceiptsByEID(dlEID)
	if len(ws2Receipts) == 0 {
		close(dlExecRelease)
		t.Fatal("H7 regression: download receipt not persisted before dispatch")
	}
	liveOpID := ws2Receipts[0].OperationID
	if err := ws.getESIMStore().UpsertDownloadReceipt(ws2Receipts[0]); err != nil {
		close(dlExecRelease)
		t.Fatal(err)
	}

	// Complete the live download (which invalidates gen-sim-local-1), drain it, and
	// bring up replacement post-install session gen-sim-local-2!
	close(dlExecRelease)
	cleanupLocalSess()
	sessLocal2Ctx, sessLocal2Cancel := context.WithCancel(context.Background())
	sessLocal2Done := make(chan error, 1)
	go func() {
		sessLocal2Done <- realMgr.Run(sessLocal2Ctx, agentreader.Reader{
			Name:              "Reader B",
			CardPresent:       true,
			SessionGeneration: "gen-sim-local-2",
		})
	}()
	defer func() {
		sessLocal2Cancel()
		<-sessLocal2Done
	}()
	local2Wait := time.Now().Add(3 * time.Second)
	for time.Now().Before(local2Wait) {
		if s, ok := realMgr.FindSessionByReader("Reader B"); ok && s.Exclusive && s.SessionGeneration == "gen-sim-local-2" && s.EUICC != nil && s.EUICC.EID == dlEID {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	realOps.dlStatusFailLeft.Store(0)
	esimLoaded, esimLoadErr := ws.loadLocalESIMStateWithEID(context.Background(), "Reader B", dlEID, false)
	if esimLoadErr != nil {
		t.Fatalf("H7/M7 regression: loadLocalESIMStateWithEID failed across session replacement: %v", esimLoadErr)
	}
	if len(esimLoaded.DownloadReceipts) != 1 || esimLoaded.DownloadReceipts[0].OperationID != liveOpID || esimLoaded.DownloadReceipts[0].State != string(agentlink.EUICCDownloadCompleted) || esimLoaded.DownloadReceipts[0].ICCID != "8944333333333333333" {
		t.Fatalf("H7/M7 regression: GUI did not reconcile live completed download after session replacement: %+v", esimLoaded.DownloadReceipts)
	}
	// Owner proxy bridge MUST be closed once terminal status is observed!
	bridgeCloseWait := time.Now().Add(2 * time.Second)
	for time.Now().Before(bridgeCloseWait) {
		if c, dErr := net.DialTimeout("tcp", ownerBridgeAddr, 100*time.Millisecond); dErr != nil {
			break
		} else {
			_ = c.Close()
		}
		time.Sleep(25 * time.Millisecond)
	}
	if c, dErr := net.DialTimeout("tcp", ownerBridgeAddr, 150*time.Millisecond); dErr == nil {
		_ = c.Close()
		t.Fatalf("H7 regression: owner proxy bridge %s stayed open after terminal download completion", ownerBridgeAddr)
	}

	// H7: Terminal receipt DPAPI write failure MUST surface visibly in LastError and
	// NOT falsely claim completion was persisted!
	failStorePath := filepath.Join(t.TempDir(), "fail-receipt-esim.dpapi")
	seedFailStore := newDPAPIESIMStore(failStorePath, protectUserDPAPI, unprotectUserDPAPI)
	if err := seedFailStore.UpsertDownloadReceipt(localESIMDownloadReceipt{
		OperationID: liveOpID,
		ReaderName:  "Reader B",
		EID:         dlEID,
		State:       string(agentlink.EUICCDownloadRunning),
		Stage:       string(agentlink.EUICCDownloadStageInstall),
		StartedAt:   time.Now().UTC(),
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	ws.mu.Lock()
	ws.esimStore = newDPAPIESIMStore(failStorePath, func([]byte) ([]byte, error) {
		return nil, errors.New("injected_esim_receipt_persist_fail")
	}, unprotectUserDPAPI)
	ws.mu.Unlock()
	failSt, failErr := ws.loadLocalESIMStateWithEID(context.Background(), "Reader B", dlEID, false)
	if failErr != nil {
		t.Fatalf("loadLocalESIMStateWithEID with failing receipt persist returned hard error: %v", failErr)
	}
	if !strings.Contains(failSt.LastError, "injected_esim_receipt_persist_fail") {
		t.Fatalf("H7 regression: terminal receipt write error not surfaced in LastError: %q", failSt.LastError)
	}
	if len(failSt.DownloadReceipts) == 1 && failSt.DownloadReceipts[0].State == string(agentlink.EUICCDownloadCompleted) {
		t.Fatalf("H7 regression: UI showed completed receipt despite DPAPI persistence failure: %+v", failSt.DownloadReceipts[0])
	}
	// Restore healthy eSIM store and verify H9 desktop-only replay intent
	// reconciliation (an uncertain intent present ONLY in desktop DPAPI is
	// surfaced in loadLocalESIMStateWithEID for force-retry recovery AND still
	// blocks ordinary replay!).
	ws.mu.Lock()
	ws.esimStore = newDPAPIESIMStore(filepath.Join(t.TempDir(), "healthy-esim.dpapi"), protectUserDPAPI, unprotectUserDPAPI)
	ws.mu.Unlock()
	deskPayload := []byte("desktop-only-replay-signed-payload")
	deskSum := sha256.Sum256(deskPayload)
	deskSHA := hex.EncodeToString(deskSum[:])
	deskNotif := localESIMArchivedNotification{
		EID:               dlEID,
		SeqNumber:         77,
		Operation:         "delete",
		Address:           "smdp.example.invalid",
		PayloadB64:        base64.StdEncoding.EncodeToString(deskPayload),
		PayloadSHA256:     deskSHA,
		RetainPermanently: true,
		RetainedOnCard:    true,
	}
	if err := ws.getESIMStore().UpsertNotification(deskNotif); err != nil {
		t.Fatal(err)
	}
	if err := ws.getESIMStore().UpsertReplayIntent(localESIMReplayIntent{
		OperationID:    "desk-only-replay-1",
		EID:            dlEID,
		SequenceNumber: 77,
		PayloadSHA256:  deskSHA,
		Receiver:       "smdp.example.invalid",
		State:          "unknown",
		Detail:         "pipe_eof_before_service_ack",
	}); err != nil {
		t.Fatal(err)
	}
	deskLoaded, deskLoadErr := ws.loadLocalESIMStateWithEID(context.Background(), "Reader B", dlEID, false)
	if deskLoadErr != nil {
		t.Fatalf("H9 desktop-only loadLocalESIMStateWithEID failed: %v", deskLoadErr)
	}
	foundDeskOnly := false
	for _, ri := range deskLoaded.ReplayIntents {
		if ri.OperationID == "desk-only-replay-1" && ri.State == "unknown" && ri.SequenceNumber == 77 {
			foundDeskOnly = true
			break
		}
	}
	if !foundDeskOnly {
		t.Fatalf("H9 regression: desktop-only unknown replay intent not surfaced in ReplayIntents for force-retry UI: %+v", deskLoaded.ReplayIntents)
	}
	if _, ordErr := ws.replayLocalESIMNotification(context.Background(), deskLoaded, deskNotif, nil); ordErr == nil || !strings.Contains(ordErr.Error(), "未确认重放") {
		t.Fatalf("H9 regression: ordinary replay did not fail closed for desktop-only unknown intent: %v", ordErr)
	}
	// H9: Explicit PreDispatchRejected outcome from the real local authorizer
	// MUST record rejected_pre_dispatch (never false unknown) for real stale-session
	// (card_session_replaced) and unavailable-session (card_session_unavailable)
	// responses, while a lost reply (io.ErrUnexpectedEOF) MUST remain unknown!
	staleNotif := localESIMArchivedNotification{
		EID:               dlEID,
		SeqNumber:         78,
		Operation:         "delete",
		Address:           "smdp.example.invalid",
		PayloadB64:        base64.StdEncoding.EncodeToString(deskPayload),
		PayloadSHA256:     deskSHA,
		RetainPermanently: true,
		RetainedOnCard:    true,
	}
	if err := ws.getESIMStore().UpsertNotification(staleNotif); err != nil {
		t.Fatal(err)
	}
	staleSessSt := deskLoaded
	staleSessSt.SessionGeneration = "gen-sim-STALE"
	if _, preRejErr := ws.replayLocalESIMNotification(context.Background(), staleSessSt, staleNotif, nil); preRejErr == nil || !strings.Contains(preRejErr.Error(), "card_session_replaced") {
		t.Fatalf("H9 regression: stale SessionGeneration replay err = %v, want card_session_replaced", preRejErr)
	}
	if ws.getESIMStore().HasUnresolvedReplayIntent(dlEID, 78, deskSHA, "smdp.example.invalid") {
		t.Fatal("H9 regression: card_session_replaced left phantom unresolved desktop replay intent!")
	}
	unavailNotif := staleNotif
	unavailNotif.SeqNumber = 79
	if err := ws.getESIMStore().UpsertNotification(unavailNotif); err != nil {
		t.Fatal(err)
	}
	// Put an offline reader in local mode (no active card session) so the real
	// authorizer returns card_session_unavailable with PreDispatchRejected=true!
	offlineModeResp, offlineSt, offlineCode := realCoord.SetReaderMode(context.Background(), readerModeSwitchRequest{
		ReaderName: "Reader Offline H9",
		Mode:       readerModeLocal,
	})
	if offlineSt != http.StatusOK || offlineCode != "" {
		t.Fatalf("H9 setup offline local reader = (%d, %q)", offlineSt, offlineCode)
	}
	unavailSt := deskLoaded
	unavailSt.ReaderName = "Reader Offline H9"
	unavailSt.OwnershipGeneration = offlineModeResp.OwnershipGeneration
	if _, unavailErr := ws.replayLocalESIMNotification(context.Background(), unavailSt, unavailNotif, nil); unavailErr == nil || !strings.Contains(unavailErr.Error(), "card_session_unavailable") {
		t.Fatalf("H9 regression: unavailable card session replay err = %v, want card_session_unavailable", unavailErr)
	}
	if ws.getESIMStore().HasUnresolvedReplayIntent(dlEID, 79, deskSHA, "smdp.example.invalid") {
		t.Fatal("H9 regression: card_session_unavailable left phantom unresolved desktop replay intent!")
	}
	// Lost reply (transport EOF without PreDispatchRejected) MUST persist unknown,
	// block ordinary replay, and surface in loadLocalESIMStateWithEID!
	lostNotif := staleNotif
	lostNotif.SeqNumber = 80
	if err := ws.getESIMStore().UpsertNotification(lostNotif); err != nil {
		t.Fatal(err)
	}
	realOps.notifErrOverride = io.ErrUnexpectedEOF
	_, lostErr := ws.replayLocalESIMNotification(context.Background(), deskLoaded, lostNotif, nil)
	realOps.notifErrOverride = nil
	if !errors.Is(lostErr, io.ErrUnexpectedEOF) {
		t.Fatalf("H9 regression: lost-reply replay err = %v, want io.ErrUnexpectedEOF", lostErr)
	}
	if !ws.getESIMStore().HasUnresolvedReplayIntent(dlEID, 80, deskSHA, "smdp.example.invalid") {
		t.Fatal("H9 regression: lost-reply replay did not retain unresolved unknown intent!")
	}
	if _, blockedLostErr := ws.replayLocalESIMNotification(context.Background(), deskLoaded, lostNotif, nil); blockedLostErr == nil || !strings.Contains(blockedLostErr.Error(), "未确认重放") {
		t.Fatalf("H9 regression: ordinary replay did not fail closed after lost reply: %v", blockedLostErr)
	}
	lostLoaded, lostLoadErr := ws.loadLocalESIMStateWithEID(context.Background(), "Reader B", dlEID, false)
	if lostLoadErr != nil {
		t.Fatalf("H9 lost-reply loadLocalESIMStateWithEID failed: %v", lostLoadErr)
	}
	foundLost := false
	for _, ri := range lostLoaded.ReplayIntents {
		if ri.SequenceNumber == 80 && ri.State == "unknown" {
			foundLost = true
			break
		}
	}
	if !foundLost {
		t.Fatalf("H9 regression: lost-reply unknown intent seq=80 not surfaced in ReplayIntents: %+v", lostLoaded.ReplayIntents)
	}
	// H9: Saturated management queue rejects before routing with
	// pre_dispatch_rejected=true -> no unknown intent, and an ordinary retry
	// still reaches the hardware owner once the queue drains.
	busyNotif := staleNotif
	busyNotif.SeqNumber = 81
	if err := ws.getESIMStore().UpsertNotification(busyNotif); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < cap(realHandler.slots); i++ {
		realHandler.slots <- struct{}{}
	}
	_, busyErr := ws.replayLocalESIMNotification(context.Background(), staleSessSt, busyNotif, nil)
	for i := 0; i < cap(realHandler.slots); i++ {
		<-realHandler.slots
	}
	if busyErr == nil || !strings.Contains(busyErr.Error(), "management_busy") {
		t.Fatalf("H9 saturation replay err = %v, want management_busy", busyErr)
	}
	if ws.getESIMStore().HasUnresolvedReplayIntent(dlEID, 81, deskSHA, "smdp.example.invalid") {
		t.Fatal("H9 regression: management_busy recorded a false unknown replay intent!")
	}
	if _, retryErr := ws.replayLocalESIMNotification(context.Background(), staleSessSt, busyNotif, nil); retryErr == nil ||
		strings.Contains(retryErr.Error(), "未确认重放") || !strings.Contains(retryErr.Error(), "card_session_replaced") {
		t.Fatalf("H9 regression: ordinary retry after queue saturation did not reach the owner: %v", retryErr)
	}

	// M3: Background refresh triggered for an unselected reader (Reader A) while
	// selected reader (Reader B) is loading MUST NOT increment esimReqSeq or leave
	// esimLoading stuck true!
	m3Entered := make(chan struct{})
	m3Release := make(chan struct{})
	var m3Once sync.Once
	realOps.invOverride = func(req localESIMInventoryRequest) (localESIMInventoryResponse, error) {
		if req.ReaderName == "Reader B" {
			m3Once.Do(func() {
				close(m3Entered)
				<-m3Release
			})
		}
		return localESIMInventoryResponse{
			OK:                  true,
			ReaderName:          req.ReaderName,
			SessionGeneration:   "gen-sim-local-2",
			OwnershipGeneration: modeRespB.OwnershipGeneration,
			CardID:              "8944111111111111111",
			EUICC:               &agentlink.EUICCFact{EID: dlEID},
		}, nil
	}
	ws.mu.Lock()
	ws.selectedESIMReader = "Reader B"
	ws.selectedESIMEID = dlEID
	ws.mu.Unlock()
	ws.refreshESIMInventoryAsync("Reader B", true)
	select {
	case <-m3Entered:
	case <-time.After(3 * time.Second):
		close(m3Release)
		t.Fatal("M3 setup: Reader B inventory refresh did not start")
	}
	ws.mu.Lock()
	seqBeforeUnselected := ws.esimReqSeq
	loadingBefore := ws.esimLoading
	ws.mu.Unlock()
	if !loadingBefore {
		close(m3Release)
		t.Fatal("M3 setup: expected esimLoading=true while Reader B is refreshing")
	}
	// Stale mutation on unselected Reader A tries to trigger a refresh -> MUST be ignored!
	ws.refreshESIMInventoryAsync("Reader A", true)
	ws.mu.Lock()
	seqAfterUnselected := ws.esimReqSeq
	ws.mu.Unlock()
	if seqAfterUnselected != seqBeforeUnselected {
		close(m3Release)
		t.Fatalf("M3 regression: unselected Reader A refresh mutated esimReqSeq (%d -> %d)", seqBeforeUnselected, seqAfterUnselected)
	}
	close(m3Release)
	m3DoneWait := time.Now().Add(3 * time.Second)
	for time.Now().Before(m3DoneWait) {
		ws.mu.Lock()
		stillLoading := ws.esimLoading
		curSt := ws.esimState
		ws.mu.Unlock()
		if !stillLoading && curSt != nil && curSt.ReaderName == "Reader B" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	ws.mu.Lock()
	m3LoadingFinal := ws.esimLoading
	m3StateFinal := ws.esimState
	ws.mu.Unlock()
	if m3LoadingFinal || m3StateFinal == nil || m3StateFinal.ReaderName != "Reader B" {
		t.Fatalf("M3 regression: Reader B refresh did not finish cleanly: loading=%t state=%+v", m3LoadingFinal, m3StateFinal)
	}
	realOps.invOverride = nil

	// M1: Carrier holdoff keyed by stable ICCID survives SIM reinsertion (new session generation).
	ws.localVoWiFi.recordHoldoff("8944111111111111111", "gen-1", 60000, false, "retry_after", "429")
	if h, ok := ws.localVoWiFi.getHoldoff("8944111111111111111", "gen-2-reinserted"); !ok || time.Until(h.Until) <= 0 {
		t.Fatalf("M1 regression: carrier holdoff did not survive SIM reinsertion: (%+v, %t)", h, ok)
	}

	// M4: Persisted DPAPI notification receipts survive restart, AND blocked-worker queue overflow
	// plus failing protected-store writes are visibly surfaced via HealthStatus()!
	notifyPath := filepath.Join(t.TempDir(), "notify-m4.dpapi")
	n1 := newDesktopNotifyEngine(notifyPath, protectUserDPAPI, unprotectUserDPAPI, func(context.Context, clientnotify.DeliverRequest, clientnotify.DeliverOptions) clientnotify.DeliverResult {
		return clientnotify.DeliverResult{Channel: clientnotify.ChannelTelegram, OK: true, Code: "ok", HTTPStatus: 200}
	}, nil)
	n1Cfg := defaultDesktopNotifyConfig()
	n1Cfg.Enabled = true
	n1Cfg.TelegramEnabled = true
	if err := n1.SaveConfig(n1Cfg); err != nil {
		t.Fatal(err)
	}
	n1.TestChannel(context.Background(), n1Cfg, clientnotify.ChannelTelegram)
	n1.Close()
	n2 := newDesktopNotifyEngine(notifyPath, protectUserDPAPI, unprotectUserDPAPI, nil, nil)
	if recs := n2.Receipts(); len(recs) != 1 || !recs[0].OK {
		t.Fatalf("M4 regression: notification receipts lost across restart: %+v", recs)
	}
	n2.Close()

	// Blocked-worker queue overflow test
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	nOverflow := newDesktopNotifyEngine(filepath.Join(t.TempDir(), "notify-overflow.dpapi"), protectUserDPAPI, unprotectUserDPAPI, func(ctx context.Context, req clientnotify.DeliverRequest, _ clientnotify.DeliverOptions) clientnotify.DeliverResult {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return clientnotify.DeliverResult{Channel: req.Channel, OK: true, Code: "ok"}
	}, nil)
	if err := nOverflow.SaveConfig(n1Cfg); err != nil {
		t.Fatal(err)
	}
	_ = nOverflow.Enqueue(desktopNotifyEvent{DedupKey: "local:ov:0", Source: "local", Kind: "incoming_sms", Title: "ov0", Body: "b"})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked notify worker did not start")
	}
	droppedFalse := 0
	for i := 1; i <= maxNotifyQueueSize+6; i++ {
		if !nOverflow.Enqueue(desktopNotifyEvent{DedupKey: fmt.Sprintf("local:ov:%d", i), Source: "local", Kind: "incoming_sms", Title: "ov", Body: "b"}) {
			droppedFalse++
		}
	}
	droppedCount, _ := nOverflow.HealthStatus()
	close(gate)
	nOverflow.Close()
	if droppedFalse == 0 || droppedCount == 0 {
		t.Fatalf("M4 regression: full queue overflow not surfaced (false=%d droppedCount=%d)", droppedFalse, droppedCount)
	}

	// Failing protected-store receipt write test
	failProtect := func([]byte) ([]byte, error) { return nil, errors.New("injected_dpapi_write_fail") }
	nFailWrite := newDesktopNotifyEngine(filepath.Join(t.TempDir(), "notify-fail.dpapi"), failProtect, unprotectUserDPAPI, func(context.Context, clientnotify.DeliverRequest, clientnotify.DeliverOptions) clientnotify.DeliverResult {
		return clientnotify.DeliverResult{Channel: clientnotify.ChannelTelegram, OK: true, Code: "ok"}
	}, nil)
	nFailWrite.TestChannel(context.Background(), n1Cfg, clientnotify.ChannelTelegram)
	if _, pErr := nFailWrite.HealthStatus(); pErr == nil || !strings.Contains(pErr.Error(), "injected_dpapi_write_fail") {
		t.Fatalf("M4 regression: receipt DPAPI write failure was not surfaced: %v", pErr)
	}
	nFailWrite.Close()

	// M5: Single combined oldest-first 200-item cap across BOTH SMS and missed calls,
	// consistent thread counts, and dedup preserved across reopen!
	attPath := filepath.Join(t.TempDir(), "att-m5.dpapi")
	a1 := newDPAPIAttentionStore(attPath, protectUserDPAPI, unprotectUserDPAPI)
	for i := 0; i < 150; i++ {
		if _, err := a1.RecordIncomingSMS("local", fmt.Sprintf("sms-%03d", i), "thread-1"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 150; i++ {
		if _, err := a1.RecordMissedCall("local", fmt.Sprintf("call-%03d", i)); err != nil {
			t.Fatal(err)
		}
	}
	a2 := newDPAPIAttentionStore(attPath, protectUserDPAPI, unprotectUserDPAPI)
	smsCount, missedCount, perThread := a2.Counts()
	if smsCount+missedCount != maxAttentionUnreadItems || smsCount != 50 || missedCount != 150 || perThread["thread-1"] != 50 {
		t.Fatalf("M5 regression: combined cap counts = (sms=%d missed=%d total=%d thread=%d), want (50, 150, 200, 50)",
			smsCount, missedCount, smsCount+missedCount, perThread["thread-1"])
	}
	if added, err := a2.RecordIncomingSMS("local", "sms-149", "thread-1"); err != nil || added {
		t.Fatalf("M5 regression: reopened dedup failed for surviving sms-149: added=%t err=%v", added, err)
	}
	if added, err := a2.RecordMissedCall("local", "call-149"); err != nil || added {
		t.Fatalf("M5 regression: reopened dedup failed for surviving call-149: added=%t err=%v", added, err)
	}

	// M5 legacy v1 migration (saved file WITHOUT UnreadCombinedOrder):
	// 150 older missed calls + 150 newer SMS ->
	// (a) with persisted event timestamps via SetTimestampResolver: ALL 150 newer SMS survive (150 SMS, 50 missed);
	// (b) without timestamps: explicit tail-rank rule preserves newest 100 SMS + newest 100 missed equally!
	legacyState := unreadAttentionState{
		SchemaVersion: 1,
		UnreadSMS:     make(map[string]string, 150),
		UnreadMissed:  make(map[string]struct{}, 150),
	}
	baseTS := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	tsMap := make(map[string]time.Time, 300)
	for i := 0; i < 150; i++ {
		callID := fmt.Sprintf("missed:local:legacy-call-%03d", i)
		legacyState.UnreadMissed[callID] = struct{}{}
		legacyState.UnreadMissedOrder = append(legacyState.UnreadMissedOrder, callID)
		legacyState.SeenMissed = append(legacyState.SeenMissed, callID)
		tsMap["missed:"+callID] = baseTS.Add(time.Duration(i) * time.Second)

		smsID := fmt.Sprintf("legacy-sms-%03d", i)
		legacyState.UnreadSMS[smsID] = "thread-legacy"
		legacyState.UnreadSMSOrder = append(legacyState.UnreadSMSOrder, smsID)
		legacyState.SeenSMS = append(legacyState.SeenSMS, smsID)
		tsMap["sms:"+smsID] = baseTS.Add(time.Duration(200+i) * time.Second)
	}
	legacyPlain, err := json.Marshal(legacyState)
	if err != nil {
		t.Fatal(err)
	}
	legacyCipher, err := protectUserDPAPI(legacyPlain)
	if err != nil {
		t.Fatal(err)
	}
	legacyEncoded := []byte(base64.StdEncoding.EncodeToString(legacyCipher))

	legacyWithTSPath := filepath.Join(t.TempDir(), "att-m5-legacy-ts.dpapi")
	if err := os.WriteFile(legacyWithTSPath, legacyEncoded, 0o600); err != nil {
		t.Fatal(err)
	}
	aLegacyTS := newDPAPIAttentionStore(legacyWithTSPath, protectUserDPAPI, unprotectUserDPAPI)
	aLegacyTS.SetTimestampResolver(func(entryKey string) (time.Time, bool) {
		ts, ok := tsMap[entryKey]
		return ts, ok
	})
	tsSMS, tsMissed, tsThreads := aLegacyTS.Counts()
	if tsSMS != 150 || tsMissed != 50 || tsThreads["thread-legacy"] != 150 {
		t.Fatalf("M5 regression (legacy with timestamps): counts=(sms=%d missed=%d thread=%d), want (150, 50, 150)",
			tsSMS, tsMissed, tsThreads["thread-legacy"])
	}

	legacyNoTSPath := filepath.Join(t.TempDir(), "att-m5-legacy-nots.dpapi")
	if err := os.WriteFile(legacyNoTSPath, legacyEncoded, 0o600); err != nil {
		t.Fatal(err)
	}
	aLegacyNoTS := newDPAPIAttentionStore(legacyNoTSPath, protectUserDPAPI, unprotectUserDPAPI)
	noTSSMS, noTSMissed, noTSThreads := aLegacyNoTS.Counts()
	if noTSSMS != 100 || noTSMissed != 100 || noTSThreads["thread-legacy"] != 100 {
		t.Fatalf("M5 regression (legacy tail-rank fallback): counts=(sms=%d missed=%d thread=%d), want (100, 100, 100)",
			noTSSMS, noTSMissed, noTSThreads["thread-legacy"])
	}
	aLegacyNoTS.mu.Lock()
	_, hasNewestSMS := aLegacyNoTS.state.UnreadSMS["legacy-sms-149"]
	_, hasOldestSMS := aLegacyNoTS.state.UnreadSMS["legacy-sms-000"]
	_, hasNewestMissed := aLegacyNoTS.state.UnreadMissed["missed:local:legacy-call-149"]
	_, hasOldestMissed := aLegacyNoTS.state.UnreadMissed["missed:local:legacy-call-000"]
	aLegacyNoTS.mu.Unlock()
	if !hasNewestSMS || hasOldestSMS || !hasNewestMissed || hasOldestMissed {
		t.Fatalf("M5 regression (legacy tail-rank survivors): newestSMS=%t oldestSMS=%t newestMissed=%t oldestMissed=%t",
			hasNewestSMS, hasOldestSMS, hasNewestMissed, hasOldestMissed)
	}
	hp.GracefulShutdown()
}
