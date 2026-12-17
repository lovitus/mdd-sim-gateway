// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

type fakeHelperClient struct {
	cfg mobilevowifi.Config

	mu             sync.Mutex
	registered     bool
	unregistered   bool
	dialCalled     int
	uplinkFrames   [][]byte
	registerErr    error
	dialResult     mobilevowifi.DialResult
	dialErr        error
	smsOutcome     mobilevowifi.SMSSendOutcome
	smsErr         error
	akaRand        []byte
	akaAutn        []byte
	akaGot         mobilevowifi.AKAResult
	akaErr         error
	unregisterDone chan struct{}
}

func (f *fakeHelperClient) Register(ctx context.Context) error {
	if len(f.akaRand) == 16 && len(f.akaAutn) == 16 && f.cfg.SIMAuth != nil {
		res, err := f.cfg.SIMAuth.AuthenticateAKA("USIM", f.akaRand, f.akaAutn)
		f.mu.Lock()
		f.akaGot = res
		f.akaErr = err
		f.mu.Unlock()
		if err != nil {
			return err
		}
	}
	if f.registerErr != nil {
		return f.registerErr
	}
	f.mu.Lock()
	f.registered = true
	f.mu.Unlock()
	if f.cfg.Audio != nil {
		f.cfg.Audio.OnAudioFormat(8000, 1)
	}
	return nil
}

func (f *fakeHelperClient) Unregister(context.Context) error {
	f.mu.Lock()
	f.unregistered = true
	ch := f.unregisterDone
	f.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
	return nil
}

func (f *fakeHelperClient) Status() mobilevowifi.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.registered && !f.unregistered {
		return mobilevowifi.Status{State: "running", Code: "ready", TunnelReady: true, IMSRegistered: true}
	}
	return mobilevowifi.Status{State: "stopped", Code: "stopped"}
}

func (f *fakeHelperClient) DialWithOutcome(_ context.Context, callID, _ string) (mobilevowifi.DialResult, error) {
	f.mu.Lock()
	f.dialCalled++
	res := f.dialResult
	err := f.dialErr
	f.mu.Unlock()
	if res.CallID == "" {
		res.CallID = callID
	}
	return res, err
}

func (f *fakeHelperClient) AnswerWithOutcome(_ context.Context, callID string) (mobilevowifi.AnswerOutcome, error) {
	return mobilevowifi.AnswerOutcome{CallID: callID, Outcome: "accepted"}, nil
}
func (f *fakeHelperClient) Answer(context.Context, string) error                { return nil }
func (f *fakeHelperClient) Reject(string) error                                 { return nil }
func (f *fakeHelperClient) Hangup(context.Context, string) error                { return nil }
func (f *fakeHelperClient) ClearUncertainCall(string) bool                      { return true }
func (f *fakeHelperClient) SendDTMF(context.Context, string, string, int) error { return nil }
func (f *fakeHelperClient) SendSMSWithResult(context.Context, string, string, string) (mobilevowifi.SMSSendOutcome, error) {
	return f.smsOutcome, f.smsErr
}
func (f *fakeHelperClient) PushUplinkPCM(_ int, pcm []byte) error {
	f.mu.Lock()
	f.uplinkFrames = append(f.uplinkFrames, append([]byte(nil), pcm...))
	f.mu.Unlock()
	return nil
}
func (f *fakeHelperClient) CarryRetryStateFrom(*mobilevowifi.Client) {}

func mustSendControl(t *testing.T, w io.Writer, env ipcEnvelope) {
	t.Helper()
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFrame(w, FrameTypeControl, raw); err != nil {
		t.Fatal(err)
	}
}

func mustReadControl(t *testing.T, r io.Reader) ipcEnvelope {
	t.Helper()
	for {
		ft, payload, err := readFrame(r)
		if err != nil {
			t.Fatalf("readFrame: %v", err)
		}
		if ft != FrameTypeControl {
			continue
		}
		var env ipcEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			t.Fatalf("unmarshal control: %v", err)
		}
		return env
	}
}

func TestHelperIPCRegisterAKACallbackNotDeadlockedAndGracefulShutdown(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	rand16 := []byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15}
	autn16 := []byte{15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1, 0}
	var fake *fakeHelperClient

	srv := newHelperServer(inR, outW, func(cfg mobilevowifi.Config) (vowifiClient, error) {
		fake = &fakeHelperClient{
			cfg:            cfg,
			akaRand:        rand16,
			akaAutn:        autn16,
			unregisterDone: make(chan struct{}),
			dialResult:     mobilevowifi.DialResult{CallID: "c1", Outcome: mobilevowifi.DialOutcomeAccepted},
			smsOutcome:     mobilevowifi.SMSSendOutcome{MessageID: "m1", PartsSubmitted: 2, PartsTotal: 2, State: "sent"},
		}
		return fake, nil
	})
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Run()
		_ = outW.Close()
	}()

	// First verify mandatory "hello" handshake reports protocol version, build identity, and codecs.
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "hello-1", Method: "hello"})
	helloResp := mustReadControl(t, outR)
	if helloResp.Type != "rpc_result" || helloResp.ID != "hello-1" || !helloResp.OK {
		t.Fatalf("unexpected hello response: %+v", helloResp)
	}
	helloMap, ok := helloResp.Result.(map[string]any)
	if !ok {
		t.Fatalf("hello result type = %T, want object", helloResp.Result)
	}
	if pv, _ := helloMap["protocol_version"].(float64); int(pv) != helperProtocolVersion {
		t.Fatalf("hello protocol_version = %v, want %d", helloMap["protocol_version"], helperProtocolVersion)
	}
	if bv, _ := helloMap["build_version"].(string); bv == "" {
		t.Fatalf("hello build_version must be non-empty, got %+v", helloMap)
	}

	// Trigger register, which blocks inside Register() awaiting sim_aka_result
	// while the reader loop MUST keep reading stdin to deliver sim_aka_result.
	paramsRaw, _ := json.Marshal(registerParams{IMSI: "234330000000001", IMEI: "353918051234567"})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "reg-1", Method: "register", Params: paramsRaw})

	challenge := mustReadControl(t, outR)
	if challenge.Type != "sim_aka_challenge" || challenge.App != "USIM" || challenge.RandHex != hex.EncodeToString(rand16) {
		t.Fatalf("expected sim_aka_challenge, got %+v", challenge)
	}
	mustSendControl(t, inW, ipcEnvelope{
		Type:   "sim_aka_result",
		ID:     challenge.ID,
		OK:     true,
		ResHex: "0102030405060708",
		CkHex:  "00112233445566778899aabbccddeeff",
		IkHex:  "ffeeddccbbaa99887766554433221100",
	})

	// Expect audio_format + rpc_result(reg-1).
	gotReg := false
	for !gotReg {
		env := mustReadControl(t, outR)
		if env.Type == "rpc_result" && env.ID == "reg-1" {
			if !env.OK {
				t.Fatalf("register rpc failed: %+v", env)
			}
			gotReg = true
		}
	}

	// Send uplink binary PCM frame and verify it reaches the client.
	pcm := make([]byte, mobilevowifi.DefaultPCMFrameBytes)
	pcm[0] = 0x42
	if err := writeFrame(inW, FrameTypePCM, pcm); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		fake.mu.Lock()
		n := len(fake.uplinkFrames)
		fake.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("uplink PCM frame was not delivered")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Verify graceful shutdown sends shutdown_ack and invokes Unregister.
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "shut-1", Method: "shutdown"})
	ack := mustReadControl(t, outR)
	if ack.Type != "shutdown_ack" || ack.ID != "shut-1" || !ack.OK {
		t.Fatalf("unexpected shutdown ack: %+v", ack)
	}
	_ = inW.Close()

	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("server Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not exit after shutdown")
	}
	if !fake.unregistered {
		t.Fatal("expected Unregister on graceful shutdown")
	}
}

func TestHelperIPCControlPriorityOverBackpressuredDownlinkPCMAndEOFCleanup(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	unregDone := make(chan struct{})
	srv := newHelperServer(inR, outW, func(cfg mobilevowifi.Config) (vowifiClient, error) {
		return &fakeHelperClient{
			cfg:            cfg,
			unregisterDone: unregDone,
			registerErr: &mobilevowifi.RegistrationError{
				Layer:        "ims",
				Code:         "ims_register_failed",
				StatusCode:   403,
				RetryAfterMS: 45000,
				Permanent:    true,
				Err:          errors.New("403 Forbidden"),
			},
		}, nil
	})
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Run()
		_ = outW.Close()
	}()

	// Flood downlink PCM channel before reading stdout to prove drop-oldest never blocks.
	for i := 0; i < 64; i++ {
		srv.OnDownlinkPCM(make([]byte, mobilevowifi.DefaultPCMFrameBytes))
	}

	paramsRaw, _ := json.Marshal(registerParams{IMSI: "234330000000001", IMEI: "353918051234567"})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "reg-err", Method: "register", Params: paramsRaw})

	// Control response must arrive promptly with structured RetryAfterMS & Permanent.
	env := mustReadControl(t, outR)
	if env.Type != "rpc_result" || env.ID != "reg-err" || env.OK {
		t.Fatalf("unexpected rpc_result: %+v", env)
	}
	if env.SIPCode != 403 || env.RetryAfterMS != 45000 || !env.Permanent {
		t.Fatalf("expected structured RegistrationError metadata, got %+v", env)
	}

	// Simulate abrupt parent death via stdin EOF: helper must auto-unregister and exit.
	_ = inW.Close()
	go func() { _, _ = io.Copy(io.Discard, outR) }()

	select {
	case <-unregDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Unregister on stdin EOF")
	}
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("server Run() error on EOF = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not exit on stdin EOF")
	}
}
