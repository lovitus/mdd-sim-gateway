package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientcore/hosted"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/mobilevowifi"
)

type mockBridgeTransport struct {
	handler func(cmd []byte) ([]byte, error)
}

func (m *mockBridgeTransport) Transmit(cmd []byte) ([]byte, error) {
	return m.handler(cmd)
}

func TestLocalSIMAKASuccessAndSyncFailure(t *testing.T) {
	var selected bool
	var chained bool
	transport := &mockBridgeTransport{
		handler: func(cmd []byte) ([]byte, error) {
			if len(cmd) >= 2 && cmd[1] == 0xA4 {
				if cmd[2] == 0x04 {
					selected = true
					return []byte{0x90, 0x00}, nil
				}
				return []byte{0x6A, 0x82}, nil
			}
			if len(cmd) >= 2 && cmd[1] == 0x88 {
				// Return 61 xx (GET RESPONSE needed) on first call.
				chained = true
				return []byte{0x61, 0x2B}, nil
			}
			if len(cmd) >= 2 && cmd[1] == 0xC0 && chained {
				// DB <len=8 RES> <len=16 CK> <len=16 IK>
				res := []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08}
				ck := bytes.Repeat([]byte{0xAA}, 16)
				ik := bytes.Repeat([]byte{0xBB}, 16)
				body := []byte{0xDB, byte(len(res))}
				body = append(body, res...)
				body = append(body, byte(len(ck)))
				body = append(body, ck...)
				body = append(body, byte(len(ik)))
				body = append(body, ik...)
				return append(body, 0x90, 0x00), nil
			}
			return []byte{0x6D, 0x00}, nil
		},
	}

	aka := newLocalSIMAKA(transport)
	res, err := aka.AuthenticateAKA("usim", bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 16))
	if err != nil {
		t.Fatalf("AuthenticateAKA error: %v", err)
	}
	if !selected || len(res.RES) != 8 || len(res.CK) != 16 || len(res.IK) != 16 {
		t.Fatalf("unexpected AKA result: %+v", res)
	}

	// Test DC sync failure returning AUTS.
	transport.handler = func(cmd []byte) ([]byte, error) {
		if cmd[1] == 0xA4 && cmd[2] == 0x04 {
			return []byte{0x90, 0x00}, nil
		}
		if cmd[1] == 0xA4 {
			return []byte{0x6A, 0x82}, nil
		}
		if cmd[1] == 0x88 {
			auts := bytes.Repeat([]byte{0x55}, 14)
			out := append([]byte{0xDC, 14}, auts...)
			return append(out, 0x90, 0x00), nil
		}
		return []byte{0x6D, 0x00}, nil
	}
	res, err = aka.AuthenticateAKA("usim", bytes.Repeat([]byte{0x11}, 16), bytes.Repeat([]byte{0x22}, 16))
	if err == nil || len(res.AUTS) != 14 {
		t.Fatalf("expected sync failure with 14-byte AUTS, got res=%+v err=%v", res, err)
	}
}

func TestEUICCCardChannelLifecycle(t *testing.T) {
	var cmds []string
	ch := &euiccCardChannel{
		transport: &mockBridgeTransport{
			handler: func(cmd []byte) ([]byte, error) {
				cmds = append(cmds, strings.ToUpper(hex.EncodeToString(cmd)))
				switch {
				case len(cmd) >= 2 && cmd[0] == 0x80 && cmd[1] == 0xAA:
					return []byte{0x90, 0x00}, nil
				case len(cmd) >= 3 && cmd[1] == 0x70 && cmd[2] == 0x00:
					return []byte{0x02, 0x90, 0x00}, nil
				case len(cmd) >= 2 && cmd[1] == 0xA4:
					if cmd[0] != 0x02 {
						return []byte{0x6E, 0x00}, nil
					}
					return []byte{0x90, 0x00}, nil
				case len(cmd) >= 3 && cmd[1] == 0x70 && cmd[2] == 0x80:
					if cmd[3] != 0x02 {
						return []byte{0x6A, 0x81}, nil
					}
					return []byte{0x90, 0x00}, nil
				default:
					return []byte{0x90, 0x00}, nil
				}
			},
		},
	}

	if err := ch.Connect(); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	logical, err := ch.OpenLogicalChannel([]byte{0xA0, 0x00, 0x00, 0x05, 0x59})
	if err != nil || logical != 2 {
		t.Fatalf("OpenLogicalChannel = %d, %v", logical, err)
	}
	if err := ch.CloseLogicalChannel(logical); err != nil {
		t.Fatalf("CloseLogicalChannel: %v", err)
	}
	if err := ch.Disconnect(); err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if len(cmds) != 4 {
		t.Fatalf("expected 4 APDU commands, got %v", cmds)
	}
}

func TestDnsBridgeResolutionAndFallback(t *testing.T) {
	bridge := NewDnsBridge(func(host string) ([]string, error) {
		if host == "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org" {
			return []string{"203.0.113.10", "2001:db8::10"}, nil
		}
		return nil, errors.New("not found")
	}, []string{"9.9.9.9", "1.1.1.1:53"})

	addrs4, err := bridge.ResolveContext(context.Background(), "udp4", "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org")
	if err != nil || len(addrs4) != 1 || addrs4[0].String() != "203.0.113.10" {
		t.Fatalf("IPv4 resolve mismatch: %+v err=%v", addrs4, err)
	}
	addrs6, err := bridge.ResolveContext(context.Background(), "ip6", "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org")
	if err != nil || len(addrs6) != 1 || addrs6[0].String() != "2001:db8::10" {
		t.Fatalf("IPv6 resolve mismatch: %+v err=%v", addrs6, err)
	}
	lit, err := bridge.ResolveContext(context.Background(), "udp", "198.51.100.1")
	if err != nil || len(lit) != 1 || lit[0].String() != "198.51.100.1" {
		t.Fatalf("literal resolve mismatch: %+v err=%v", lit, err)
	}
	if servers := bridge.Servers(); len(servers) != 2 || servers[0] != "9.9.9.9:53" || servers[1] != "1.1.1.1:53" {
		t.Fatalf("fallback servers mismatch: %v", servers)
	}
	_ = net.IPv4zero
}

func TestNotificationReceiverSSRFGuard(t *testing.T) {
	for _, bad := range []string{
		"", "localhost", "sub.localhost", "127.0.0.1", "10.0.0.1",
		"100.64.0.1", "169.254.169.254", "192.168.1.5", "[::1]",
		"https://smdp.example.com", "smdp.example.com/path",
	} {
		if _, err := normalizeNotificationReceiverURL(bad); err == nil {
			t.Fatalf("expected SSRF/URL rejection for %q", bad)
		}
	}
	u, err := normalizeNotificationReceiverURL("rsp.truphone.com:8443")
	if err != nil || u.String() != "https://rsp.truphone.com:8443" {
		t.Fatalf("valid receiver URL rejected: %v %v", u, err)
	}

	// F7: Dial-time DNS rebinding protection must block private/CGNAT/loopback resolved IPs.
	for _, resolvedIP := range []string{"127.0.0.1", "10.0.0.5", "100.64.1.2", "169.254.169.254", "::1"} {
		dns := NewDnsBridge(func(host string) ([]string, error) {
			return []string{resolvedIP}, nil
		}, nil)
		client := newPublicOnlyHTTPSClient(dns, 2*time.Second)
		if _, err := client.Get("https://rebind.example.org/gsma/rsp2/es9plus/handleNotification"); err == nil {
			t.Fatalf("expected dial-time SSRF rejection for resolved IP %s", resolvedIP)
		}
	}

	// F7: Activation code SM-DP+ validation must reject schemes, paths, and non-public hosts.
	for _, badAC := range []string{
		"LPA:1$http://smdp.example.com$MATCH",
		"LPA:1$127.0.0.1$MATCH",
		"LPA:1$smdp.localhost$MATCH",
		"LPA:1$smdp.example.com/evil$MATCH",
		"LPA:1$100.64.0.5$MATCH",
	} {
		if err := validateActivationCodeSMDP(badAC); err == nil {
			t.Fatalf("expected activation code rejection for %q", badAC)
		}
	}
	if err := validateActivationCodeSMDP("LPA:1$smdp.example.com$MATCH-123"); err != nil {
		t.Fatalf("valid activation code rejected: %v", err)
	}
}

func TestExchangeAPDUCase1WrongLenAndLongChain(t *testing.T) {
	// F8: Case-1 (4-byte command) 6C xx retry appends Le=xx as 5th byte.
	var sawCommands [][]byte
	tr := &mockBridgeTransport{
		handler: func(cmd []byte) ([]byte, error) {
			sawCommands = append(sawCommands, append([]byte(nil), cmd...))
			if len(cmd) == 4 {
				return []byte{0x6C, 0x04}, nil
			}
			if len(cmd) == 5 && cmd[4] == 0x04 {
				return []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x90, 0x00}, nil
			}
			return []byte{0x6A, 0x82}, nil
		},
	}
	data, sw1, sw2, err := exchangeAPDU(tr, []byte{0x00, 0xB0, 0x00, 0x00})
	if err != nil || sw1 != 0x90 || sw2 != 0x00 || len(data) != 4 {
		t.Fatalf("Case-1 6C retry failed: data=%x sw=%02X%02X err=%v", data, sw1, sw2, err)
	}
	if len(sawCommands) != 2 || len(sawCommands[1]) != 5 || sawCommands[1][4] != 0x04 {
		t.Fatalf("unexpected retry commands: %+v", sawCommands)
	}

	// F8: >8 chunks of 61 xx chaining on extended logical channel (CLA=0x41) succeeds.
	chunks := 12
	idx := 0
	var getRespCLAs []byte
	trLong := &mockBridgeTransport{
		handler: func(cmd []byte) ([]byte, error) {
			if cmd[1] == 0xC0 {
				getRespCLAs = append(getRespCLAs, cmd[0])
			}
			idx++
			if idx <= chunks {
				return []byte{byte(idx), 0x61, 0x01}, nil
			}
			return []byte{0xFF, 0x90, 0x00}, nil
		},
	}
	data, sw1, sw2, err = exchangeAPDU(trLong, []byte{0x41, 0xA4, 0x04, 0x00, 0x01, 0x00})
	if err != nil || sw1 != 0x90 || sw2 != 0x00 || len(data) != chunks+1 {
		t.Fatalf("long 61 chain failed: len=%d sw=%02X%02X err=%v", len(data), sw1, sw2, err)
	}
	for _, cla := range getRespCLAs {
		if cla != 0x41 {
			t.Fatalf("expected extended logical channel CLA 0x41 on GET RESPONSE, got 0x%02X", cla)
		}
	}

	// F8: Exceeding 64 chunks returns an explicit error instead of truncating.
	trOverflow := &mockBridgeTransport{
		handler: func(cmd []byte) ([]byte, error) {
			return []byte{0xAA, 0x61, 0x01}, nil
		},
	}
	if _, _, _, err := exchangeAPDU(trOverflow, []byte{0x00, 0xB0, 0x00, 0x00, 0x00}); err == nil {
		t.Fatal("expected error when 61 chaining exceeds 64 chunks")
	}
}

func TestRuntimeHandleWaitGroupBlocksDestroyUntilInFlightDone(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x90, 0x00}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, nil)

	entry := &runtimeEntry{rt: rt}
	const testHandle int64 = 999001
	runtimeMu.Lock()
	runtimes[testHandle] = entry
	runtimeMu.Unlock()

	acq, gotRT, ok := acquireRuntime(testHandle)
	if !ok || gotRT != rt {
		t.Fatal("acquireRuntime failed")
	}

	inFlightDone := make(chan struct{})
	go func() {
		close(started)
		<-release
		releaseRuntime(acq)
		close(inFlightDone)
	}()
	<-started

	// Mark closing and verify new acquisitions are rejected immediately while wg.Wait waits.
	runtimeMu.Lock()
	entry.closing = true
	delete(runtimes, testHandle)
	runtimeMu.Unlock()
	if _, _, ok := acquireRuntime(testHandle); ok {
		t.Fatal("expected acquireRuntime to reject closing handle")
	}

	waitDone := make(chan struct{})
	go func() {
		rt.Close()
		entry.wg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		t.Fatal("destroy waited must not finish while in-flight CGO call is active")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	<-inFlightDone
	select {
	case <-waitDone:
	case <-time.After(time.Second):
		t.Fatal("destroy did not complete after in-flight CGO call released")
	}
	_ = sync.Mutex{}
}

type noopEventSink struct{}

func (noopEventSink) OnEvent(string) {}

type noopAudioSink struct{}

func (noopAudioSink) OnAudioFormat(int, int) {}
func (noopAudioSink) OnDownlinkPCM([]byte)   {}

func TestRuntimeInitialStatusAndCleanup(t *testing.T) {
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, []string{"8.8.8.8"})
	defer rt.Close()

	status := rt.VoWiFiStatus()
	if status.State != "stopped" {
		t.Fatalf("expected stopped initial status, got %+v", status)
	}
	if _, err := rt.VoWiFiDial(context.Canceled.Error(), "123"); err == nil {
		t.Fatal("expected dial when stopped to fail")
	}
	if err := rt.PushUplinkPCM(8000, make([]byte, 320)); err == nil {
		t.Fatal("expected PushUplinkPCM when stopped to fail")
	}
}

func TestRuntimeCloseClearsDnsBridgeWithoutMutatingDefaultResolver(t *testing.T) {
	origPreferGo := net.DefaultResolver.PreferGo
	origDialNil := net.DefaultResolver.Dial == nil

	var dnsCalled atomic.Int32
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		dnsCalled.Add(1)
		return []string{"203.0.113.1"}, nil
	}, []string{"127.0.0.1:1"})

	// NewRuntime MUST NOT mutate process-global net.DefaultResolver.
	if net.DefaultResolver.PreferGo != origPreferGo || (net.DefaultResolver.Dial == nil) != origDialNil {
		t.Fatalf("NewRuntime unexpectedly mutated net.DefaultResolver (preferGo=%v->%v, dialNil=%v->%v)",
			origPreferGo, net.DefaultResolver.PreferGo, origDialNil, net.DefaultResolver.Dial == nil)
	}

	addrs, err := rt.dns.ResolveContext(context.Background(), "ip4", "epdg.example.test")
	if err != nil || len(addrs) != 1 || addrs[0].String() != "203.0.113.1" {
		t.Fatalf("expected per-runtime DnsBridge resolution, got addrs=%+v err=%v", addrs, err)
	}

	rt.Close()
	rt.Close() // idempotent second close

	rt.dns.mu.RLock()
	fnAfter := rt.dns.resolveFn
	closedAfter := rt.dns.closed
	rt.dns.mu.RUnlock()
	if fnAfter != nil || !closedAfter {
		t.Fatalf("expected rt.dns closed & resolveFn cleared after Runtime.Close(), got fn=%v closed=%v", fnAfter != nil, closedAfter)
	}
	if net.DefaultResolver.PreferGo != origPreferGo || (net.DefaultResolver.Dial == nil) != origDialNil {
		t.Fatal("Runtime.Close unexpectedly mutated net.DefaultResolver")
	}
}

func TestConcurrentMultiRuntimeDnsBridgeIsolationAndProxyTestStaleHandleFailClosed(t *testing.T) {
	var rt1Calls, rt2Calls atomic.Int32
	rt1 := NewRuntime(&mockBridgeTransport{}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		rt1Calls.Add(1)
		return []string{"203.0.113.11"}, nil
	}, []string{"8.8.8.8"})
	rt2 := NewRuntime(&mockBridgeTransport{}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		rt2Calls.Add(1)
		return []string{"203.0.113.22"}, nil
	}, []string{"1.1.1.1"})
	defer rt2.Close()

	// Concurrent resolution across both runtimes must stay strictly isolated.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				addrs, err := rt1.dns.ResolveContext(context.Background(), "ip4", "ims-a.example.test")
				if err != nil || len(addrs) != 1 || addrs[0].String() != "203.0.113.11" {
					t.Errorf("rt1 resolved wrong addr: %+v err=%v", addrs, err)
				}
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				addrs, err := rt2.dns.ResolveContext(context.Background(), "ip4", "ims-b.example.test")
				if err != nil || len(addrs) != 1 || addrs[0].String() != "203.0.113.22" {
					t.Errorf("rt2 resolved wrong addr: %+v err=%v", addrs, err)
				}
			}
		}()
	}
	wg.Wait()

	// Closing rt1 MUST NOT affect rt2's DnsBridge or fallback servers.
	rt1.Close()
	addrs2, err := rt2.dns.ResolveContext(context.Background(), "ip4", "ims-b.example.test")
	if err != nil || len(addrs2) != 1 || addrs2[0].String() != "203.0.113.22" {
		t.Fatalf("expected rt2.dns to stay unaffected after rt1.Close(), got addrs=%+v err=%v", addrs2, err)
	}
	if servers := rt2.dns.Servers(); len(servers) != 1 || servers[0] != "1.1.1.1:53" {
		t.Fatalf("unexpected rt2 servers: %v", servers)
	}

	// proxyTestWithHandle: stale positive handle & negative handle MUST fail closed (never falling back to standalone).
	const staleHandle int64 = 888777666
	staleRes := proxyTestWithHandle(staleHandle, clientproxy.Profile{
		ID: "p-stale", Type: "socks5", Server: "127.0.0.1", Port: 1,
	}, false, nil)
	if staleRes.OK || !strings.Contains(staleRes.Error, "invalid or closing runtime handle") {
		t.Fatalf("expected stale positive handle to fail closed, got %+v", staleRes)
	}
	negRes := proxyTestWithHandle(-5, clientproxy.Profile{
		ID: "p-neg", Type: "socks5", Server: "127.0.0.1", Port: 1,
	}, false, nil)
	if negRes.OK || !strings.Contains(negRes.Error, "invalid runtime handle") {
		t.Fatalf("expected negative handle to fail closed, got %+v", negRes)
	}
	// Handle 0 uses standalone Go-only resolver and never invokes rt2's JNI callback.
	beforeStandalone := rt2Calls.Load()
	zeroRes := proxyTestWithHandle(0, clientproxy.Profile{
		ID: "p-zero", Type: "socks5", Server: "127.0.0.1", Port: 1,
	}, false, []string{"127.0.0.1:1"})
	if zeroRes.OK {
		t.Fatalf("expected dead loopback socks5 probe to fail cleanly, got %+v", zeroRes)
	}
	if rt2Calls.Load() != beforeStandalone {
		t.Fatalf("standalone handle 0 borrowed rt2 JNI DNS callback")
	}
}

type recordingEventSink struct {
	mu     sync.Mutex
	events []string
}

func (s *recordingEventSink) OnEvent(raw string) {
	s.mu.Lock()
	s.events = append(s.events, raw)
	s.mu.Unlock()
}

func (s *recordingEventSink) snapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.events...)
}

func TestVoWiFiRegisterFailureStatusAndAttemptTagging(t *testing.T) {
	sink := &recordingEventSink{}
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, sink, nil, nil)
	defer rt.Close()

	// Invalid IMSI triggers failStartWithMeta("sim", "identity_invalid", permanent=true) inside mobilevowifi.
	st, err := rt.VoWiFiRegister(VoWiFiRegisterConfig{
		IMSI: "not-an-imsi",
		MCC:  "234",
		MNC:  "30",
	})
	if err == nil {
		t.Fatal("expected VoWiFiRegister to fail on invalid IMSI")
	}
	if st.FailedLayer != "sim" || st.Code != "identity_invalid" || !st.PermanentFailure {
		t.Fatalf("expected structured failure status, got %+v", st)
	}
	events := sink.snapshot()
	if len(events) == 0 {
		t.Fatal("expected at least one registration_state event")
	}
	sawAttemptTag := false
	for _, raw := range events {
		var m map[string]any
		if uErr := json.Unmarshal([]byte(raw), &m); uErr != nil {
			t.Fatalf("invalid event JSON %q: %v", raw, uErr)
		}
		if aid, ok := m["attempt_id"].(float64); ok && aid > 0 {
			sawAttemptTag = true
		}
	}
	if !sawAttemptTag {
		t.Fatalf("expected emitted events to carry positive attempt_id, got %v", events)
	}

	// Verify VoWiFiRegisterResponse preserves structured status & attempt_id even when ok==false.
	resp := rt.VoWiFiRegisterResponse(VoWiFiRegisterConfig{
		AttemptID: 42,
		IMSI:      "not-an-imsi",
		MCC:       "234",
		MNC:       "30",
	})
	if ok, _ := resp["ok"].(bool); ok {
		t.Fatalf("expected ok=false response, got %+v", resp)
	}
	if aid, _ := resp["attempt_id"].(int64); aid != 42 {
		t.Fatalf("expected attempt_id=42 in response, got %+v", resp)
	}
	rawResp, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var decoded struct {
		OK        bool   `json:"ok"`
		Error     string `json:"error"`
		AttemptID int64  `json:"attempt_id"`
		Status    struct {
			FailedLayer      string `json:"failed_layer"`
			Code             string `json:"code"`
			PermanentFailure bool   `json:"permanent_failure"`
		} `json:"status"`
	}
	if err := json.Unmarshal(rawResp, &decoded); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if decoded.OK || decoded.AttemptID != 42 || decoded.Status.FailedLayer != "sim" || decoded.Status.Code != "identity_invalid" || !decoded.Status.PermanentFailure {
		t.Fatalf("structured failure status lost across response envelope: %+v", decoded)
	}
}

func TestVoWiFiRegisterAttemptFencingOnUnregister(t *testing.T) {
	apduStarted := make(chan struct{}, 1)
	releaseAPDU := make(chan struct{})
	sink := &recordingEventSink{}
	rt := NewRuntime(&mockBridgeTransport{handler: func(cmd []byte) ([]byte, error) {
		select {
		case apduStarted <- struct{}{}:
		default:
		}
		<-releaseAPDU
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, sink, nil, nil)
	defer rt.Close()

	// Start registration attempt 10 with empty IMSI so it blocks in ReadSIMIdentity APDU.
	done := make(chan map[string]any, 1)
	go func() {
		done <- rt.VoWiFiRegisterResponse(VoWiFiRegisterConfig{AttemptID: 10})
	}()

	select {
	case <-apduStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for attempt 10 to enter APDU read")
	}

	// Unregister concurrently while attempt 10 is in flight.
	unregDone := make(chan error, 1)
	go func() {
		unregDone <- rt.VoWiFiUnregister()
	}()
	time.Sleep(25 * time.Millisecond)
	close(releaseAPDU)

	resp := <-done
	if uErr := <-unregDone; uErr != nil {
		t.Fatalf("VoWiFiUnregister error: %v", uErr)
	}
	if ok, _ := resp["ok"].(bool); ok {
		t.Fatalf("expected superseded attempt 10 to fail, got %+v", resp)
	}
	if st := rt.VoWiFiStatus(); st.State != "stopped" {
		t.Fatalf("expected stopped runtime after unregister fence, got %+v", st)
	}
}

func TestProxyPoolOpStandaloneBatchSubscriptionAndRedaction(t *testing.T) {
	// 1. parse_batch: multi-line share URIs + Clash YAML + Base64
	uriReq, _ := json.Marshal(map[string]any{
		"action":      "parse_batch",
		"payload":     "socks5://198.51.100.1:1080#UK-A\nss://YWVzLTI1Ni1nY206cGFzc3dvcmQ=@198.51.100.2:8388#UK-B\ninvalid://bad",
		"name_prefix": "Batch",
	})
	uriRes := ProxyPoolOpStandalone(uriReq)
	if ok, _ := uriRes["ok"].(bool); !ok {
		t.Fatalf("expected URI parse_batch ok, got %+v", uriRes)
	}
	if skipped, _ := uriRes["skipped"].(int); skipped != 1 {
		t.Fatalf("expected 1 skipped line, got %+v", uriRes)
	}

	clashYAML := "proxies:\n  - name: London-1\n    type: socks5\n    server: 198.51.100.3\n    port: 1080\n    udp: true\n"
	clashReq, _ := json.Marshal(map[string]any{
		"action":  "parse_batch",
		"payload": clashYAML,
		"sub_id":  "sub-test",
	})
	clashRes := ProxyPoolOpStandalone(clashReq)
	if ok, _ := clashRes["ok"].(bool); !ok {
		t.Fatalf("expected Clash YAML parse_batch ok, got %+v", clashRes)
	}

	// Base64-encoded subscription body
	b64Payload := "c29ja3M1Oi8vMTk4LjUxLjEwMC40OjEwODAjQmFzZTY0LVVL" // socks5://198.51.100.4:1080#Base64-UK
	b64Req, _ := json.Marshal(map[string]any{
		"action":  "parse_batch",
		"payload": b64Payload,
	})
	b64Res := ProxyPoolOpStandalone(b64Req)
	if ok, _ := b64Res["ok"].(bool); !ok {
		t.Fatalf("expected Base64 parse_batch ok, got %+v", b64Res)
	}

	// 2. fetch_subscription: success + URL secret redaction on error
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ok" {
			_, _ = w.Write([]byte("socks5://198.51.100.9:1080#Sub-London\n"))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	okFetchReq, _ := json.Marshal(map[string]any{
		"action": "fetch_subscription",
		"url":    srv.URL + "/ok?token=topsecret12345",
		"sub_id": "sub-1",
	})
	okFetchRes := ProxyPoolOpStandalone(okFetchReq)
	if ok, _ := okFetchRes["ok"].(bool); !ok {
		t.Fatalf("expected fetch_subscription ok, got %+v", okFetchRes)
	}

	// Trigger a dial error with userinfo + path bearer token + secret query token so net/http includes the URL in the error string.
	badURL := "http://user:supersecretpass@127.0.0.1:1/sub/pathbearertoken888/feed?token=mysecretvalue999"
	errFetchReq, _ := json.Marshal(map[string]any{
		"action": "fetch_subscription",
		"url":    badURL,
	})
	errFetchRes := ProxyPoolOpStandalone(errFetchReq)
	if ok, _ := errFetchRes["ok"].(bool); ok {
		t.Fatalf("expected fetch_subscription error, got %+v", errFetchRes)
	}
	errStr, _ := errFetchRes["error"].(string)
	if strings.Contains(errStr, "supersecretpass") || strings.Contains(errStr, "mysecretvalue999") || strings.Contains(errStr, "pathbearertoken888") {
		t.Fatalf("subscription fetch error leaked secrets: %q", errStr)
	}

	// Non-loopback cleartext HTTP with path/query token must be rejected before dialing.
	cleartextReq, _ := json.Marshal(map[string]any{
		"action": "fetch_subscription",
		"url":    "http://sub.example.test/api/v1/secretfeedtoken?token=abc123",
	})
	cleartextRes := ProxyPoolOpStandalone(cleartextReq)
	if ok, _ := cleartextRes["ok"].(bool); ok {
		t.Fatalf("expected cleartext non-loopback subscription to be rejected, got %+v", cleartextRes)
	}
	if errMsg, _ := cleartextRes["error"].(string); strings.Contains(errMsg, "secretfeedtoken") || strings.Contains(errMsg, "abc123") {
		t.Fatalf("cleartext rejection leaked secret: %q", errMsg)
	}

	// 3. batch_test: bounded concurrent probe returns map keyed by profile ID.
	batchTestReq, _ := json.Marshal(map[string]any{
		"action":     "batch_test",
		"check_exit": false,
		"profiles": []map[string]any{
			{"id": "p1", "name": "Dead-1", "type": "socks5", "server": "127.0.0.1", "port": 1},
			{"id": "p2", "name": "Dead-2", "type": "socks5", "server": "127.0.0.1", "port": 2},
		},
	})
	btRes := ProxyPoolOpStandalone(batchTestReq)
	if ok, _ := btRes["ok"].(bool); !ok {
		t.Fatalf("expected batch_test envelope ok, got %+v", btRes)
	}
	rawBT, _ := json.Marshal(btRes)
	var decodedBT struct {
		OK      bool                      `json:"ok"`
		Results map[string]map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rawBT, &decodedBT); err != nil {
		t.Fatalf("unmarshal batch_test: %v", err)
	}
	if len(decodedBT.Results) != 2 || decodedBT.Results["p1"] == nil || decodedBT.Results["p2"] == nil {
		t.Fatalf("expected results for p1 and p2, got %+v", decodedBT.Results)
	}
}

func TestDnsBridgeCloseDrainsInFlightLookupAndStandaloneNeverBorrowsRuntimeCallback(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var runtimeDnsCalls int32
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		if atomic.AddInt32(&runtimeDnsCalls, 1) == 1 {
			close(started)
			<-release
		}
		return []string{"203.0.113.55"}, nil
	}, []string{"127.0.0.1:1"})

	// 1. Standalone resolver must NEVER invoke the active runtime's JNI DNS callback.
	standalone := resolveStandaloneHostResolver([]string{"127.0.0.1:1"})
	sCtx, sCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	_, _ = standalone(sCtx, "ip4", "standalone-host.invalid")
	sCancel()
	if got := atomic.LoadInt32(&runtimeDnsCalls); got != 0 {
		t.Fatalf("standalone host resolver borrowed runtime DNS callback (%d calls)", got)
	}

	// 2. Runtime.Close() must block until an in-flight DnsBridge.ResolveContext callback completes.
	lookupDone := make(chan struct{})
	go func() {
		defer close(lookupDone)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = rt.dns.ResolveContext(ctx, "ip4", "inflight.example.test")
	}()
	<-started

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		rt.Close()
	}()

	select {
	case <-closeDone:
		t.Fatal("Runtime.Close returned while DnsBridge JNI resolve callback was still in flight")
	case <-time.After(35 * time.Millisecond):
	}
	close(release)
	<-lookupDone
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Runtime.Close did not finish after in-flight DNS callback returned")
	}
}

func TestVoWiFiRegisterPreservesEFProvidedIMSIdentityAndRejectsICCIDMismatch(t *testing.T) {
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, nil)
	defer rt.Close()

	// Seed cached EF identity with custom ISIM IMPI/IMPU/IMSDomain distinct from default derived values.
	rt.mu.Lock()
	rt.lastSimID = &SIMIdentity{
		ICCID:     "8944110000000002420",
		IMSI:      "234330000000001",
		MCC:       "234",
		MNC:       "33",
		IMPI:      "custom.impi@ims.mnc033.mcc234.3gppnetwork.org",
		IMPU:      []string{"sip:custom.impu@ims.mnc033.mcc234.3gppnetwork.org"},
		IMSDomain: "custom-ims.mnc033.mcc234.3gppnetwork.org",
	}
	rt.mu.Unlock()

	// Mismatched ICCID must abort explicitly rather than silently skipping EF merge.
	status, err := rt.VoWiFiRegister(VoWiFiRegisterConfig{
		ICCID: "8933100000000009999",
		IMSI:  "234330000000001",
		MCC:   "234",
		MNC:   "33",
		IMEI:  "358240056438096",
	})
	if err == nil || status.Code != "sim_identity_mismatch" {
		t.Fatalf("expected sim_identity_mismatch, got status=%+v err=%v", status, err)
	}

	// Custom IMPI/IMPU/IMSDomain forwarded via VoWiFiRegisterConfig must flow into mobilevowifi.Config unchanged.
	mcfg := toMobileConfigWithAttempt(VoWiFiRegisterConfig{
		ICCID:     "8944110000000002420",
		IMSI:      "234330000000001",
		MCC:       "234",
		MNC:       "33",
		IMEI:      "358240056438096",
		IMPI:      "custom.impi@ims.mnc033.mcc234.3gppnetwork.org",
		IMPU:      "sip:custom.impu@ims.mnc033.mcc234.3gppnetwork.org",
		IMSDomain: "custom-ims.mnc033.mcc234.3gppnetwork.org",
	}, rt, 7)
	if mcfg.IMPI != "custom.impi@ims.mnc033.mcc234.3gppnetwork.org" ||
		mcfg.IMPU != "sip:custom.impu@ims.mnc033.mcc234.3gppnetwork.org" ||
		mcfg.IMSDomain != "custom-ims.mnc033.mcc234.3gppnetwork.org" {
		t.Fatalf("expected EF IMS identity fields preserved in mobilevowifi.Config, got %+v", mcfg)
	}
}

func TestProxyPoolDirectFetchUsesStandaloneDNSAfterRuntimeTeardown(t *testing.T) {
	// Start a local HTTP subscription server on 127.0.0.1.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("socks5://198.51.100.77:1080#DirectDNSNode\n"))
	}))
	defer srv.Close()
	_, httpPort, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("split http addr: %v", err)
	}

	// Start a minimal UDP DNS server returning 127.0.0.1 for any A query.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp dns: %v", err)
	}
	defer pc.Close()
	var dnsQueries int32
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				return
			}
			if n < 12 {
				continue
			}
			atomic.AddInt32(&dnsQueries, 1)
			// Build minimal valid DNS A response echoing question + 127.0.0.1 answer.
			qEnd := 12
			for qEnd < n && buf[qEnd] != 0 {
				qEnd += int(buf[qEnd]) + 1
			}
			qEnd += 5 // null label + QTYPE(2) + QCLASS(2)
			if qEnd > n {
				continue
			}
			resp := make([]byte, 0, qEnd+16)
			resp = append(resp, buf[0], buf[1]) // ID
			resp = append(resp, 0x81, 0x80)     // QR=1, RD=1, RA=1, NOERROR
			resp = append(resp, 0x00, 0x01)     // QDCOUNT=1
			resp = append(resp, 0x00, 0x01)     // ANCOUNT=1
			resp = append(resp, 0x00, 0x00)     // NSCOUNT=0
			resp = append(resp, 0x00, 0x00)     // ARCOUNT=0
			resp = append(resp, buf[12:qEnd]...)
			// Pointer to name at offset 12, Type A, Class IN, TTL 30, RDLEN 4, 127.0.0.1
			resp = append(resp, 0xc0, 0x0c, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x1e, 0x00, 0x04, 127, 0, 0, 1)
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	// Create and completely tear down a runtime first so process-global DNS bridge is nil.
	var runtimeDnsCalls int32
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		atomic.AddInt32(&runtimeDnsCalls, 1)
		return []string{"203.0.113.1"}, nil
	}, []string{"127.0.0.1:1"})
	rt.Close()

	reqJSON, _ := json.Marshal(map[string]any{
		"action":      "fetch_subscription",
		"url":         "http://direct-after-close.example.invalid:" + httpPort + "/",
		"sub_id":      "sub-dns",
		"dns_servers": []string{pc.LocalAddr().String()},
	})
	res := ProxyPoolOpStandalone(reqJSON)
	if ok, _ := res["ok"].(bool); !ok {
		t.Fatalf("expected direct subscription fetch after runtime Close to succeed via standalone dns_servers, got %+v", res)
	}
	if atomic.LoadInt32(&dnsQueries) == 0 {
		t.Fatal("expected standalone UDP DNS server to be queried for direct subscription fetch")
	}
	if atomic.LoadInt32(&runtimeDnsCalls) != 0 {
		t.Fatalf("standalone direct fetch must not call torn-down runtime DNS callback (%d calls)", runtimeDnsCalls)
	}
}

func TestVoWiFiRegisterRejectsStaleOrDuplicateAttemptID(t *testing.T) {
	bEntered := make(chan struct{}, 1)
	releaseB := make(chan struct{})

	rt := NewRuntime(&mockBridgeTransport{handler: func(cmd []byte) ([]byte, error) {
		select {
		case bEntered <- struct{}{}:
		default:
		}
		<-releaseB
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, nil)
	defer rt.Close()

	// Start attempt B with attempt_id=10; pause it inside APDU read so it holds regMu & activeAttemptID=10.
	type regRes struct {
		code string
		err  error
	}
	bDone := make(chan regRes, 1)
	go func() {
		st, err := rt.VoWiFiRegister(VoWiFiRegisterConfig{
			AttemptID: 10,
			LineID:    "local:usb-1",
		})
		bDone <- regRes{code: st.Code, err: err}
	}()

	select {
	case <-bEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("attempt B did not reach APDU transport")
	}

	rt.mu.Lock()
	origActive := rt.activeAttemptID
	origSeq := rt.attemptSeq
	origCancel := rt.activeRegCancel
	rt.mu.Unlock()
	if origActive != 10 || origSeq != 10 || origCancel == nil {
		t.Fatalf("expected attempt B active=10 seq=10 non-nil cancel, got active=%d seq=%d cancel=%v", origActive, origSeq, origCancel)
	}

	// Deliver stale attempt A (attempt_id=4 < 10) AND duplicate attempt (attempt_id=10 == 10):
	// both MUST be rejected immediately under r.mu WITHOUT canceling attempt B or changing ownership!
	for _, badID := range []int64{4, 10} {
		st, err := rt.VoWiFiRegister(VoWiFiRegisterConfig{
			AttemptID: badID,
			LineID:    "local:usb-1",
		})
		if err == nil {
			t.Fatalf("expected error for stale/duplicate attempt_id=%d, got nil", badID)
		}
		if st.Code != "superseded" {
			t.Fatalf("expected code=superseded for attempt_id=%d, got %q", badID, st.Code)
		}
	}

	// Verify attempt B still owns activeAttemptID=10 and its cancel func was NOT cleared or replaced.
	rt.mu.Lock()
	stillActive := rt.activeAttemptID
	stillSeq := rt.attemptSeq
	stillCancel := rt.activeRegCancel
	rt.mu.Unlock()
	if stillActive != 10 || stillSeq != 10 || stillCancel == nil {
		t.Fatalf("attempt B lost ownership after stale/duplicate attempt: active=%d seq=%d cancel=%v", stillActive, stillSeq, stillCancel)
	}

	close(releaseB)
	select {
	case res := <-bDone:
		if res.code == "superseded" {
			t.Fatalf("attempt B must retain ownership and not exit as superseded, got code=%q err=%v", res.code, res.err)
		}
		if errors.Is(res.err, context.Canceled) {
			t.Fatalf("attempt B context must not have been canceled by stale attempt, err=%v", res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("attempt B did not exit after release")
	}
}

func TestVoWiFiRegisterResponseOmittingAttemptIDAdmitsGeneratedID(t *testing.T) {
	var apduCalls int32
	rt := NewRuntime(&mockBridgeTransport{handler: func(cmd []byte) ([]byte, error) {
		atomic.AddInt32(&apduCalls, 1)
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, nil)
	defer rt.Close()

	// Call VoWiFiRegisterResponse with AttemptID omitted (0) twice:
	// both must allocate & admit monotonically increasing IDs and actually reach SIM I/O (never "superseded").
	for wantID := int64(1); wantID <= 2; wantID++ {
		before := atomic.LoadInt32(&apduCalls)
		resp := rt.VoWiFiRegisterResponse(VoWiFiRegisterConfig{
			LineID: "local:usb-1",
		})
		gotID, _ := resp["attempt_id"].(int64)
		if gotID != wantID {
			t.Fatalf("call %d: expected admitted attempt_id=%d, got %v (resp=%+v)", wantID, wantID, resp["attempt_id"], resp)
		}
		rawBytes, _ := json.Marshal(resp)
		var decoded struct {
			Status struct {
				Code string `json:"code"`
			} `json:"status"`
		}
		if err := json.Unmarshal(rawBytes, &decoded); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if decoded.Status.Code == "superseded" {
			t.Fatalf("call %d: omitted attempt_id must not be rejected as superseded (resp=%+v)", wantID, resp)
		}
		if atomic.LoadInt32(&apduCalls) <= before {
			t.Fatalf("call %d: omitted attempt_id did not proceed into SIM/network I/O", wantID)
		}
	}
}

func TestVoWiFiDialWithOutcomeAndSMSOperationCorrelationRace(t *testing.T) {
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, nil)
	defer rt.Close()

	// 1. Stopped runtime returns structured DialResult + backward-compatible {ok, call_id, error, outcome}.
	dialResp := rt.VoWiFiDialResponse("call-precheck-1", "+447700900123")
	rawDial, err := json.Marshal(dialResp)
	if err != nil {
		t.Fatalf("marshal dial response: %v", err)
	}
	var decodedDial struct {
		OK      bool                    `json:"ok"`
		CallID  string                  `json:"call_id"`
		Error   string                  `json:"error"`
		Outcome mobilevowifi.DialResult `json:"outcome"`
	}
	if err := json.Unmarshal(rawDial, &decodedDial); err != nil {
		t.Fatalf("unmarshal dial response: %v", err)
	}
	if decodedDial.OK || decodedDial.CallID != "call-precheck-1" || decodedDial.Error == "" {
		t.Fatalf("unexpected stopped dial response: %+v", decodedDial)
	}
	if decodedDial.Outcome.CallID != "call-precheck-1" || decodedDial.Outcome.Outcome != mobilevowifi.DialOutcomeLocalPrecheckFailed {
		t.Fatalf("expected DialOutcomeLocalPrecheckFailed outcome, got %+v", decodedDial.Outcome)
	}

	// 2. Real mobilevowifi.Client attached to Runtime exercises client.DialWithOutcome() + SendSMSWithResult().
	client, err := mobilevowifi.NewClient(mobilevowifi.Config{
		IMSI:    "001010123456789",
		MCC:     "001",
		MNC:     "01",
		SIMAuth: newLocalSIMAKA(rt.lockedApdu()),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	rt.mu.Lock()
	rt.vowifi = client
	rt.mu.Unlock()

	emptyCalleeResp := rt.VoWiFiDialResponse("call-empty-callee", "   ")
	rawEmpty, _ := json.Marshal(emptyCalleeResp)
	var decodedEmpty struct {
		OK      bool                    `json:"ok"`
		CallID  string                  `json:"call_id"`
		Error   string                  `json:"error"`
		Outcome mobilevowifi.DialResult `json:"outcome"`
	}
	if err := json.Unmarshal(rawEmpty, &decodedEmpty); err != nil {
		t.Fatalf("unmarshal empty callee dial response: %v", err)
	}
	if decodedEmpty.OK || decodedEmpty.Outcome.Outcome != mobilevowifi.DialOutcomeLocalPrecheckFailed ||
		!strings.Contains(decodedEmpty.Outcome.Reason, "callee is empty") {
		t.Fatalf("expected client.DialWithOutcome callee precheck reason, got %+v", decodedEmpty)
	}
	if id, err := rt.VoWiFiDial("call-compat", "+447700900123"); err == nil || id != "" {
		t.Fatalf("expected backward-compatible VoWiFiDial to return empty id + error when unregistered, got id=%q err=%v", id, err)
	}

	// 3. VoWiFiSendSMSResponse preserves nested SMSSendOutcome + operation_id correlation.
	smsResp := rt.VoWiFiSendSMSResponse("op-sms-corr-42", "+447700900123", "hello world")
	rawSMS, err := json.Marshal(smsResp)
	if err != nil {
		t.Fatalf("marshal sms response: %v", err)
	}
	var decodedSMS struct {
		OK          bool                        `json:"ok"`
		Error       string                      `json:"error"`
		MessageID   string                      `json:"message_id"`
		OperationID string                      `json:"operation_id"`
		Outcome     mobilevowifi.SMSSendOutcome `json:"outcome"`
	}
	if err := json.Unmarshal(rawSMS, &decodedSMS); err != nil {
		t.Fatalf("unmarshal sms response: %v", err)
	}
	if decodedSMS.OK || decodedSMS.Error == "" || decodedSMS.MessageID != "op-sms-corr-42" || decodedSMS.OperationID != "op-sms-corr-42" {
		t.Fatalf("expected correlated message_id/operation_id on sms response, got %+v", decodedSMS)
	}
	if decodedSMS.Outcome.State != "failed" || decodedSMS.Outcome.PartsSubmitted != 0 || decodedSMS.Outcome.PartialFailure || decodedSMS.Outcome.PossiblyDispatched {
		t.Fatalf("expected explicit clean precheck failure SMSSendOutcome, got %+v", decodedSMS.Outcome)
	}
	// Verify JSON contains explicit "parts_submitted":0 and "state":"failed" keys (never empty {}).
	var rawSMSMap map[string]any
	if err := json.Unmarshal(rawSMS, &rawSMSMap); err != nil {
		t.Fatalf("unmarshal raw sms map: %v", err)
	}
	outcomeMap, _ := rawSMSMap["outcome"].(map[string]any)
	if _, hasParts := outcomeMap["parts_submitted"]; !hasParts || outcomeMap["state"] != "failed" {
		t.Fatalf("expected explicit parts_submitted and state keys in outcome JSON, got %v", outcomeMap)
	}

	// 4. Nil runtime receiver fails closed cleanly without panicking.
	var nilRT *Runtime
	nilDial := nilRT.VoWiFiDialResponse("call-nil", "+447700900123")
	if ok, _ := nilDial["ok"].(bool); ok {
		t.Fatalf("expected nil runtime dial to fail, got %+v", nilDial)
	}
	nilSMS := nilRT.VoWiFiSendSMSResponse("op-nil", "+447700900123", "hi")
	if ok, _ := nilSMS["ok"].(bool); ok || nilSMS["operation_id"] != "op-nil" {
		t.Fatalf("expected nil runtime sms failure with operation_id, got %+v", nilSMS)
	}

	// 5. Concurrent race check across DialWithOutcome, SendSMSResponse, Status, and Close.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = rt.VoWiFiDialResponse("race-call", "+447700900123")
				_ = rt.VoWiFiSendSMSResponse("race-op", "+447700900123", "body")
				_ = rt.VoWiFiStatus()
			}
		}(i)
	}
	time.Sleep(5 * time.Millisecond)
	rt.Close()
	wg.Wait()
}

func TestHostedTelephonySharedContractCompatibility(t *testing.T) {
	const cardID = "8944110000000002420"
	if err := telephony.ValidateDecimalICCID(cardID); err != nil {
		t.Fatalf("ValidateDecimalICCID(%q) = %v", cardID, err)
	}
	lineID, err := hosted.CanonicalLineID(cardID)
	if err != nil || lineID != "hosted-"+cardID {
		t.Fatalf("CanonicalLineID(%q) = (%q, %v)", cardID, lineID, err)
	}
	if telephony.ProviderAndroidLocalVoWiFi.ExecutionKind() != telephony.ExecutionAgentHosted {
		t.Fatalf("ProviderAndroidLocalVoWiFi execution kind = %q", telephony.ProviderAndroidLocalVoWiFi.ExecutionKind())
	}

	// Verify exact JSON emitted by Android HostedTelephonyWire.buildSmsResult() decodes with
	// DisallowUnknownFields() and passes telephony.SMSResult.Validate().
	androidJSON := `{
		"operation_id":"op-send-1",
		"message_id":"msg-out-1",
		"parts_submitted":2,
		"parts_total":2,
		"possibly_dispatched":true,
		"delivery_state":"submitted",
		"parts":[
			{"part_index":0,"submitted":true,"delivery_state":"submitted","possibly_dispatched":true},
			{"part_index":1,"submitted":true,"delivery_state":"submitted","possibly_dispatched":true}
		]
	}`
	dec := json.NewDecoder(strings.NewReader(androidJSON))
	dec.DisallowUnknownFields()
	var parsed telephony.SMSResult
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("strict Decode(SMSResult) = %v", err)
	}
	if err := parsed.Validate(); err != nil {
		t.Fatalf("SMSResult.Validate() = %v", err)
	}
	if !parsed.ProhibitsAutomaticRetry() || parsed.PartsSubmitted != 2 || len(parsed.Parts) != 2 {
		t.Fatalf("unexpected decoded SMSResult: %+v", parsed)
	}
}

func TestVoWiFiAnswerWithOutcomeRequiresNonEmptyCallIDAndPreservesTypedOutcome(t *testing.T) {
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, nil, nil)
	defer rt.Close()

	// 1. Empty / whitespace callID MUST be rejected fail-closed (disabling PendingCall fallback).
	for _, badID := range []string{"", "   ", "\t\n"} {
		out, err := rt.VoWiFiAnswerWithOutcome(badID)
		if err == nil || out.Outcome != "pre_answer_failed" {
			t.Fatalf("VoWiFiAnswerWithOutcome(%q) = (%+v, %v), want pre_answer_failed error", badID, out, err)
		}
		if err := rt.VoWiFiReject(badID); err == nil {
			t.Fatalf("VoWiFiReject(%q) expected error for empty call_id", badID)
		}
	}

	// 2. Real mobilevowifi.Client attached to Runtime: non-empty callID preserves typed AnswerOutcome JSON.
	client, err := mobilevowifi.NewClient(mobilevowifi.Config{
		IMSI:    "001010123456789",
		MCC:     "001",
		MNC:     "01",
		SIMAuth: newLocalSIMAKA(rt.lockedApdu()),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	rt.mu.Lock()
	rt.vowifi = client
	rt.mu.Unlock()

	resp := rt.VoWiFiAnswerResponse("call-in-42")
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal answer response: %v", err)
	}
	var decoded struct {
		OK      bool                       `json:"ok"`
		CallID  string                     `json:"call_id"`
		Error   string                     `json:"error"`
		Outcome mobilevowifi.AnswerOutcome `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal answer response: %v", err)
	}
	if decoded.OK || decoded.CallID != "call-in-42" || decoded.Error == "" ||
		decoded.Outcome.CallID != "call-in-42" || decoded.Outcome.Outcome != "pre_answer_failed" {
		t.Fatalf("unexpected answer response envelope: %+v", decoded)
	}

	// 3. Empty callID on live client STILL fails closed even before touching client.AnswerWithOutcome.
	emptyResp := rt.VoWiFiAnswerResponse("  ")
	if ok, _ := emptyResp["ok"].(bool); ok {
		t.Fatalf("expected ok=false for whitespace callID, got %+v", emptyResp)
	}

	// 4. Nil runtime receiver fails closed cleanly without panicking.
	var nilRT *Runtime
	nilResp := nilRT.VoWiFiAnswerResponse("call-nil-1")
	if ok, _ := nilResp["ok"].(bool); ok {
		t.Fatalf("expected nil runtime answer to fail, got %+v", nilResp)
	}

	// 5. Concurrent -race stress test on VoWiFiAnswerResponse + Close.
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = rt.VoWiFiAnswerResponse("race-ans-1")
				_ = rt.VoWiFiAnswerResponse("")
			}
		}()
	}
	time.Sleep(5 * time.Millisecond)
	rt.Close()
	wg.Wait()
}
