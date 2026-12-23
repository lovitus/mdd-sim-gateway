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
	onRegister     func(context.Context, func(mobilevowifi.Event)) error
}

func (f *fakeHelperClient) Register(ctx context.Context) error {
	if f.onRegister != nil {
		if err := f.onRegister(ctx, f.cfg.OnEvent); err != nil {
			return err
		}
	}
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

func TestHelperIPCResolveCarrierCompatRPC(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	srv := newHelperServer(inR, outW, nil)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Run()
		_ = outW.Close()
	}()

	// UK EE (234-30) should resolve GB carrier compat defaults and derived 3GPP ePDG FQDN.
	ukParams, _ := json.Marshal(registerParams{
		MCC:   "234",
		MNC:   "30",
		HPLMN: "23430",
		IMSI:  "234300000000001",
		EFSPN: "CTExcel",
	})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "compat-uk", Method: "resolve_carrier_compat", Params: ukParams})
	ukResp := mustReadControl(t, outR)
	if ukResp.Type != "rpc_result" || ukResp.ID != "compat-uk" || !ukResp.OK {
		t.Fatalf("resolve_carrier_compat UK failed: %+v", ukResp)
	}
	ukMap, ok := ukResp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected UK result type: %T", ukResp.Result)
	}
	if epdg, _ := ukMap["epdg_fqdn"].(string); epdg != "epdg.epc.mnc030.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("UK epdg_fqdn = %q, want epdg.epc.mnc030.mcc234.pub.3gppnetwork.org", epdg)
	}
	if pani, _ := ukMap["access_network_info"].(string); pani == "" {
		t.Fatalf("expected non-empty UK access_network_info in %+v", ukMap)
	}
	if prof, _ := ukMap["profile_name"].(string); prof == "" {
		t.Fatalf("expected non-empty UK profile_name in %+v", ukMap)
	}
	if uep, _ := ukMap["user_equals_phone"].(bool); !uep {
		t.Fatalf("expected UK user_equals_phone=true in %+v", ukMap)
	}

	// FR Free Mobile (208-15) should resolve FR carrier compat profile and ePDG FQDN.
	frParams, _ := json.Marshal(registerParams{
		MCC:   "208",
		MNC:   "15",
		HPLMN: "20815",
		IMSI:  "208150000000001",
		EFSPN: "Free",
	})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "compat-fr", Method: "resolve_carrier_compat", Params: frParams})
	frResp := mustReadControl(t, outR)
	if frResp.Type != "rpc_result" || frResp.ID != "compat-fr" || !frResp.OK {
		t.Fatalf("resolve_carrier_compat FR failed: %+v", frResp)
	}
	frMap, ok := frResp.Result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected FR result type: %T", frResp.Result)
	}
	if epdg, _ := frMap["epdg_fqdn"].(string); epdg != "epdg.epc.mnc015.mcc208.pub.3gppnetwork.org" {
		t.Fatalf("FR epdg_fqdn = %q, want epdg.epc.mnc015.mcc208.pub.3gppnetwork.org", epdg)
	}
	if pani, _ := frMap["access_network_info"].(string); pani == "" {
		t.Fatalf("expected non-empty FR access_network_info in %+v", frMap)
	}

	// Malformed HPLMN ("abcde") and malformed MCC ("23a") must return explicit RPC errors, never OK.
	badHPLMN, _ := json.Marshal(registerParams{HPLMN: "abcde"})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "compat-bad-hplmn", Method: "resolve_carrier_compat", Params: badHPLMN})
	badHPLMNResp := mustReadControl(t, outR)
	if badHPLMNResp.Type != "rpc_result" || badHPLMNResp.ID != "compat-bad-hplmn" || badHPLMNResp.OK || badHPLMNResp.Error == "" {
		t.Fatalf("expected error for malformed HPLMN abcde, got %+v", badHPLMNResp)
	}

	badMCC, _ := json.Marshal(registerParams{MCC: "23a", MNC: "30"})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "compat-bad-mcc", Method: "resolve_carrier_compat", Params: badMCC})
	badMCCResp := mustReadControl(t, outR)
	if badMCCResp.Type != "rpc_result" || badMCCResp.ID != "compat-bad-mcc" || badMCCResp.OK || badMCCResp.Error == "" {
		t.Fatalf("expected error for malformed MCC 23a, got %+v", badMCCResp)
	}

	_ = inW.Close()
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("server Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not exit after EOF")
	}
}

func TestHelperIPCStreamsIntermediateTunnelUpAndIMSRegisteringWhileRegisterBlocked(t *testing.T) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	releaseIMS := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseIMS) }) }
	t.Cleanup(func() {
		release()
		_ = inW.Close()
		_ = outR.Close()
	})

	srv := newHelperServer(inR, outW, func(cfg mobilevowifi.Config) (vowifiClient, error) {
		return &fakeHelperClient{
			cfg:            cfg,
			unregisterDone: make(chan struct{}),
			onRegister: func(ctx context.Context, emit func(mobilevowifi.Event)) error {
				if emit != nil {
					emit(mobilevowifi.Event{
						Kind:      mobilevowifi.EventRegistrationState,
						State:     "registering",
						Code:      "tunnel_up",
						Detail:    "SWu 隧道已建立",
						LocalIP:   "2001:db8::9",
						PDNFamily: "v6",
					})
					emit(mobilevowifi.Event{
						Kind:      mobilevowifi.EventRegistrationState,
						State:     "registering",
						Code:      "ims_registering",
						Detail:    "正在向运营商发起 IMS SIP REGISTER…",
						LocalIP:   "2001:db8::9",
						PDNFamily: "v6",
					})
				}
				select {
				case <-releaseIMS:
				case <-ctx.Done():
					return ctx.Err()
				}
				return nil
			},
		}, nil
	})
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.Run()
		_ = outW.Close()
	}()

	readBounded := func() ipcEnvelope {
		t.Helper()
		type res struct {
			env ipcEnvelope
			err error
		}
		ch := make(chan res, 1)
		go func() {
			for {
				ft, payload, err := readFrame(outR)
				if err != nil {
					ch <- res{err: err}
					return
				}
				if ft != FrameTypeControl {
					continue
				}
				var env ipcEnvelope
				if err := json.Unmarshal(payload, &env); err != nil {
					ch <- res{err: err}
					return
				}
				ch <- res{env: env}
				return
			}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatalf("readFrame failed: %v", r.err)
			}
			return r.env
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for helper IPC control frame")
			return ipcEnvelope{}
		}
	}

	paramsRaw, _ := json.Marshal(registerParams{IMSI: "234300000000001", IMEI: "353918051234567"})
	mustSendControl(t, inW, ipcEnvelope{Type: "rpc", ID: "reg-stage", Method: "register", Params: paramsRaw})

	// Both intermediate registration_state events MUST arrive BEFORE register RPC returns.
	ev1 := readBounded()
	if ev1.Type != "event" || ev1.Event == nil || ev1.Event.Kind != mobilevowifi.EventRegistrationState || ev1.Event.Code != "tunnel_up" || ev1.Event.LocalIP != "2001:db8::9" || ev1.Event.PDNFamily != "v6" {
		t.Fatalf("expected tunnel_up event while Register blocked, got %+v", ev1)
	}
	ev2 := readBounded()
	if ev2.Type != "event" || ev2.Event == nil || ev2.Event.Kind != mobilevowifi.EventRegistrationState || ev2.Event.Code != "ims_registering" {
		t.Fatalf("expected ims_registering event while Register blocked, got %+v", ev2)
	}

	release()
	gotReg := false
	for !gotReg {
		env := readBounded()
		if env.Type == "rpc_result" && env.ID == "reg-stage" {
			if !env.OK {
				t.Fatalf("register rpc failed: %+v", env)
			}
			gotReg = true
		}
	}

	_ = inW.Close()
	select {
	case err := <-srvDone:
		if err != nil {
			t.Fatalf("server Run() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not exit after EOF")
	}
}
