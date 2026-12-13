package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestRuntimeCloseClearsDnsBridgeAndGlobalDnsBridge(t *testing.T) {
	// Ensure clean starting global state even if earlier tests left a bridge installed.
	globalDnsMu.Lock()
	globalDnsBridge = nil
	installedDnsBridges = nil
	globalDnsMu.Unlock()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.Close()
		}
	}()

	dnsCalled := 0
	rt := NewRuntime(&mockBridgeTransport{handler: func([]byte) ([]byte, error) {
		return []byte{0x6A, 0x82}, nil
	}}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		dnsCalled++
		return []string{"203.0.113.1"}, nil
	}, []string{"127.0.0.1:1"})

	globalDnsMu.RLock()
	activeBefore := globalDnsBridge
	globalDnsMu.RUnlock()
	if activeBefore != rt.dns {
		t.Fatalf("expected globalDnsBridge == rt.dns before Close, got %v", activeBefore)
	}

	rt.Close()
	rt.Close() // idempotent second close

	rt.dns.mu.RLock()
	fnAfter := rt.dns.resolveFn
	rt.dns.mu.RUnlock()
	if fnAfter != nil {
		t.Fatal("expected rt.dns.resolveFn to be cleared after Runtime.Close()")
	}

	globalDnsMu.RLock()
	activeAfter := globalDnsBridge
	globalDnsMu.RUnlock()
	if activeAfter != nil {
		t.Fatalf("expected globalDnsBridge == nil after last Runtime.Close(), got %v", activeAfter)
	}

	// Calling net.DefaultResolver.Dial when globalDnsBridge == nil must fall back cleanly
	// to dialer.DialContext(ctx, network, address) without invoking any DnsBridge callback.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := net.DefaultResolver.Dial(ctx, "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("expected DefaultResolver.Dial fallback to succeed, got %v", err)
	}
	_ = conn.Close()
	if dnsCalled != 0 {
		t.Fatalf("expected 0 DnsResolveFunc invocations after Close, got %d", dnsCalled)
	}
}

func TestOverlappingRuntimesPreserveRemainingGlobalDnsBridge(t *testing.T) {
	globalDnsMu.Lock()
	globalDnsBridge = nil
	installedDnsBridges = nil
	globalDnsMu.Unlock()

	rt1 := NewRuntime(&mockBridgeTransport{}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		return []string{"203.0.113.11"}, nil
	}, []string{"8.8.8.8"})
	rt2 := NewRuntime(&mockBridgeTransport{}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		return []string{"203.0.113.22"}, nil
	}, []string{"1.1.1.1"})

	globalDnsMu.RLock()
	got := globalDnsBridge
	globalDnsMu.RUnlock()
	if got != rt2.dns {
		t.Fatalf("expected globalDnsBridge == rt2.dns, got %v", got)
	}

	// Close rt1 first: rt1.dns.resolveFn must clear, while globalDnsBridge stays on rt2.dns.
	rt1.Close()

	rt1.dns.mu.RLock()
	rt1Fn := rt1.dns.resolveFn
	rt1.dns.mu.RUnlock()
	if rt1Fn != nil {
		t.Fatal("expected rt1.dns.resolveFn to be nil after rt1.Close()")
	}

	globalDnsMu.RLock()
	got = globalDnsBridge
	globalDnsMu.RUnlock()
	if got != rt2.dns {
		t.Fatalf("expected globalDnsBridge to remain rt2.dns after rt1.Close(), got %v", got)
	}

	addrs, err := rt2.dns.ResolveContext(context.Background(), "ip4", "ims.example.org")
	if err != nil || len(addrs) != 1 || addrs[0].String() != "203.0.113.22" {
		t.Fatalf("expected rt2.dns to continue resolving, got addrs=%+v err=%v", addrs, err)
	}

	// Close rt2: now globalDnsBridge becomes nil.
	rt2.Close()
	globalDnsMu.RLock()
	got = globalDnsBridge
	globalDnsMu.RUnlock()
	if got != nil {
		t.Fatalf("expected globalDnsBridge == nil after rt2.Close(), got %v", got)
	}

	// Reverse order: open rt3 then rt4, close rt4 first -> globalDnsBridge falls back to rt3.dns.
	rt3 := NewRuntime(&mockBridgeTransport{}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		return []string{"203.0.113.33"}, nil
	}, []string{"9.9.9.9"})
	rt4 := NewRuntime(&mockBridgeTransport{}, noopAudioSink{}, noopEventSink{}, func(host string) ([]string, error) {
		return []string{"203.0.113.44"}, nil
	}, []string{"8.8.4.4"})

	rt4.Close()
	globalDnsMu.RLock()
	got = globalDnsBridge
	globalDnsMu.RUnlock()
	if got != rt3.dns {
		t.Fatalf("expected globalDnsBridge to fall back to rt3.dns after rt4.Close(), got %v", got)
	}
	rt3.Close()
	globalDnsMu.RLock()
	got = globalDnsBridge
	globalDnsMu.RUnlock()
	if got != nil {
		t.Fatalf("expected globalDnsBridge == nil after rt3.Close(), got %v", got)
	}
}
