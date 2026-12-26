package turnrelay

import (
	"context"
	"encoding/binary"
	"math"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/telephony"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/webrtc/v4"
)

func TestPermissionHandlerBlocksLANLoopbackMappedIPv6IANAAndCoreIP(t *testing.T) {
	cfg := PermissionConfig{
		DeniedIPs:      []net.IP{net.ParseIP("1.2.3.4"), net.ParseIP("2606:4700:4700::9999")},
		DeniedPrefixes: []netip.Prefix{netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("45.33.32.0/24")},
	}

	mustDeny := []string{
		"127.0.0.1",
		"::1",
		"::ffff:127.0.0.1",
		"10.0.0.1",
		"172.16.5.4",
		"192.168.1.1",
		"::ffff:192.168.1.1",
		"100.64.0.1",
		"169.254.169.254",
		"fe80::1",
		"fc00::1",
		"fd12:3456::1",
		"3fff::1",      // RFC 9637
		"2001:2::1",    // RFC 5180
		"100:0:0:1::1", // RFC 9780
		"1.2.3.4",      // explicit Core host public IP
		"2606:4700:4700::9999",
		"45.33.32.156", // explicit denied prefix
		"0.0.0.0",
		"224.0.0.1",
	}
	for _, raw := range mustDeny {
		ip := net.ParseIP(raw)
		if PermissionAllowed(cfg, ip) {
			t.Fatalf("PermissionAllowed(%q) = true, want false (blocked)", raw)
		}
	}

	mustAllow := []string{
		"8.8.8.8",
		"9.9.9.9",
		"2606:4700:4700::1111",
	}
	for _, raw := range mustAllow {
		ip := net.ParseIP(raw)
		if !PermissionAllowed(cfg, ip) {
			t.Fatalf("PermissionAllowed(%q) = false, want true (public unicast)", raw)
		}
	}

	// Test-only loopback opt-in permits 127.0.0.1 / ::1 ONLY, STILL denying ::ffff:127.0.0.1 and RFC1918!
	testCfg := cfg
	testCfg.AllowLoopbackForTest = true
	if !PermissionAllowed(testCfg, net.ParseIP("127.0.0.1")) {
		t.Fatal("testCfg denied 127.0.0.1")
	}
	if PermissionAllowed(testCfg, net.ParseIP("192.168.1.1")) || PermissionAllowed(testCfg, net.ParseIP("1.2.3.4")) {
		t.Fatal("testCfg leaked RFC1918 or denied Core IP")
	}
}

func TestCredentialMinterHMACAndMaxTTLClamping(t *testing.T) {
	base := time.Date(2026, 12, 26, 17, 0, 0, 0, time.UTC)
	minter, err := NewCredentialMinter(strings.Repeat("s", 32), "mdd-test", []string{"turn:127.0.0.1:3478?transport=udp"}, func() time.Time { return base })
	if err != nil {
		t.Fatal(err)
	}
	grant, desc, err := minter.MintEndpointCredential("call-1", "acct-1", "ms-1", "caller", 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// TTL MUST be clamped to <= 10 minutes!
	if grant.ExpiresAt.Sub(base) > MaxCredentialTTL {
		t.Fatalf("TTL not clamped: %v > %v", grant.ExpiresAt.Sub(base), MaxCredentialTTL)
	}
	// Username MUST contain zero PII/callID/accountID!
	if strings.Contains(desc.Username, "call-1") || strings.Contains(desc.Username, "acct-1") {
		t.Fatalf("TURN username leaked internal call/account ID: %q", desc.Username)
	}
	if desc.Credential == "" || len(desc.URLs) != 1 {
		t.Fatalf("unexpected desc: %+v", desc)
	}
}

type simpleTestAudio struct {
	uplink chan []byte
	down   atomic.Int64
}

func (a *simpleTestAudio) Format() telephony.AudioFormat { return telephony.PCM8kMono20ms() }
func (a *simpleTestAudio) ReadUplinkFrame(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case f := <-a.uplink:
		return f, nil
	}
}
func (a *simpleTestAudio) WriteDownlinkFrame([]byte) error {
	a.down.Add(1)
	return nil
}
func (a *simpleTestAudio) Close() error { return nil }

func synth8kFrame(freqHz float64) []byte {
	buf := make([]byte, 320)
	for i := 0; i < 160; i++ {
		v := int16(10000 * math.Sin(2*math.Pi*freqHz*float64(i)/8000.0))
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func TestRelayOnlyTURNUDPAndMidStreamAllocationRevocation(t *testing.T) {
	minter, err := NewCredentialMinter(strings.Repeat("t", 32), "mdd-relay-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ServerConfig{
		Minter:        minter,
		RelayAddress:  net.ParseIP("127.0.0.1"),
		ListenAddress: "127.0.0.1",
		UDPListenAddr: "127.0.0.1:0",
		TCPListenAddr: "127.0.0.1:0",
		Permission:    PermissionConfig{AllowLoopbackForTest: true},
	})
	if err != nil {
		t.Fatalf("turnrelay.Start() = %v", err)
	}
	defer srv.Close()

	_, hostDesc, err := minter.MintEndpointCredential("call-turn-1", "acct-1", "ms-1", "host", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, callerDesc, err := minter.MintEndpointCredential("call-turn-1", "acct-1", "ms-1", "caller", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	hostAudio := &simpleTestAudio{uplink: make(chan []byte, 64)}
	callerAudio := &simpleTestAudio{uplink: make(chan []byte, 64)}
	hostCands := make(chan webrtcendpoint.CandidateEnvelope, 64)
	callerCands := make(chan webrtcendpoint.CandidateEnvelope, 64)

	hostICE := []webrtc.ICEServer{{
		URLs:           hostDesc.URLs,
		Username:       hostDesc.Username,
		Credential:     hostDesc.Credential,
		CredentialType: webrtc.ICECredentialTypePassword,
	}}
	callerICE := []webrtc.ICEServer{{
		URLs:           callerDesc.URLs,
		Username:       callerDesc.Username,
		Credential:     callerDesc.Credential,
		CredentialType: webrtc.ICECredentialTypePassword,
	}}

	challenge := "turn-m55-challenge-001"
	netPol := webrtcendpoint.NetworkPolicy{AllowLoopback: true}

	host, err := webrtcendpoint.New(webrtcendpoint.Config{
		Role:               "host",
		MediaPrivacyPolicy: telephony.MediaPrivacyRelayOnly,
		ICEServers:         hostICE,
		NetworkPolicy:      netPol,
		Audio:              hostAudio,
		PreflightChallenge: challenge,
		OnLocalCandidate:   func(c webrtcendpoint.CandidateEnvelope) { hostCands <- c },
	})
	if err != nil {
		t.Fatalf("New(host) = %v", err)
	}
	defer host.Close()

	caller, err := webrtcendpoint.New(webrtcendpoint.Config{
		Role:               "caller",
		MediaPrivacyPolicy: telephony.MediaPrivacyRelayOnly,
		ICEServers:         callerICE,
		NetworkPolicy:      netPol,
		Audio:              callerAudio,
		PreflightChallenge: challenge,
		OnLocalCandidate:   func(c webrtcendpoint.CandidateEnvelope) { callerCands <- c },
	})
	if err != nil {
		t.Fatalf("New(caller) = %v", err)
	}
	defer caller.Close()

	offer, err := host.CreateOffer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := caller.AcceptOfferAndCreateAnswer(ctx, offer)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AcceptAnswer(answer); err != nil {
		t.Fatal(err)
	}

	pumpCtx, stopPump := context.WithCancel(ctx)
	defer stopPump()
	go func() {
		for {
			select {
			case <-pumpCtx.Done():
				return
			case c := <-hostCands:
				if !strings.Contains(c.Candidate, " typ relay ") {
					t.Errorf("host emitted non-relay candidate under relay_only: %s", c.Candidate)
				}
				_ = caller.AddRemoteCandidate(c)
			case c := <-callerCands:
				if !strings.Contains(c.Candidate, " typ relay ") {
					t.Errorf("caller emitted non-relay candidate under relay_only: %s", c.Candidate)
				}
				_ = host.AddRemoteCandidate(c)
			}
		}
	}()

	var wg sync.WaitGroup
	var hostEv, callerEv webrtcendpoint.PreflightEvidence
	var hostErr, callerErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		hostEv, hostErr = host.RunPreflight(ctx, challenge, 3)
	}()
	go func() {
		defer wg.Done()
		callerEv, callerErr = caller.RunPreflight(ctx, challenge, 3)
	}()
	wg.Wait()
	if hostErr != nil || callerErr != nil || !hostEv.Ready || !callerEv.Ready {
		t.Fatalf("TURN relay_only preflight failed: host=(%+v, %v) caller=(%+v, %v)", hostEv, hostErr, callerEv, callerErr)
	}
	if hostEv.SelectedLocalType != "relay" || hostEv.SelectedRemoteType != "relay" {
		t.Fatalf("host selected pair = %s/%s, want relay/relay", hostEv.SelectedLocalType, hostEv.SelectedRemoteType)
	}
	if srv.ActiveAllocations() == 0 {
		t.Fatal("expected active TURN allocations on server")
	}

	// Promote and confirm live relayed audio flows.
	host.PromoteToLiveCall()
	caller.PromoteToLiveCall()
	_ = host.StartUplinkPump(ctx)
	_ = caller.StartUplinkPump(ctx)
	tone := synth8kFrame(800)
	for i := 0; i < 6; i++ {
		hostAudio.uplink <- tone
		callerAudio.uplink <- tone
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if hostAudio.down.Load() == 0 || callerAudio.down.Load() == 0 {
		t.Fatalf("no live relayed audio before revocation: host=%d caller=%d", hostAudio.down.Load(), callerAudio.down.Load())
	}

	// MID-STREAM ALLOCATION-LEVEL REVOCATION: immediately closes active ChannelData relay sockets!
	closedCount := srv.RevokeCall("call-turn-1")
	if closedCount == 0 {
		t.Fatal("RevokeCall closed 0 allocations")
	}
	if srv.ActiveAllocations() != 0 {
		t.Fatalf("ActiveAllocations after RevokeCall = %d, want 0", srv.ActiveAllocations())
	}

	// Drain any already-in-flight socket packet, then verify ZERO new frames cross the revoked relay!
	time.Sleep(80 * time.Millisecond)
	beforeHost := hostAudio.down.Load()
	beforeCaller := callerAudio.down.Load()
	for i := 0; i < 8; i++ {
		hostAudio.uplink <- tone
		callerAudio.uplink <- tone
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if hostAudio.down.Load() != beforeHost || callerAudio.down.Load() != beforeCaller {
		t.Fatalf("TURN ChannelData kept flowing after RevokeCall! host:%d->%d caller:%d->%d",
			beforeHost, hostAudio.down.Load(), beforeCaller, callerAudio.down.Load())
	}
}

func TestTURNQuotaEnforcementAndTCPListenerRelay(t *testing.T) {
	minter, err := NewCredentialMinter(strings.Repeat("q", 32), "mdd-quota-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ServerConfig{
		Minter:         minter,
		RelayAddress:   net.ParseIP("127.0.0.1"),
		ListenAddress:  "127.0.0.1",
		TCPListenAddr:  "127.0.0.1:0", // TCP-only TURN listener (simulating UDP-blocked corporate network)
		Permission:     PermissionConfig{AllowLoopbackForTest: true},
		MaxAllocsPerEP: 1,
	})
	if err != nil {
		t.Fatalf("Start(TCP-only) = %v", err)
	}
	defer srv.Close()

	if srv.UDPAddr() != "" || srv.TCPAddr() == "" {
		t.Fatalf("unexpected listener addrs: udp=%q tcp=%q", srv.UDPAddr(), srv.TCPAddr())
	}
	grant, desc, err := minter.MintEndpointCredential("call-q-1", "acct-q", "ms-q", "caller", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(desc.URLs) != 1 || !strings.Contains(desc.URLs[0], "?transport=tcp") {
		t.Fatalf("expected TCP TURN URL, got %v", desc.URLs)
	}
	// Verify quota handler denies after reaching MaxAllocsPerEP=1.
	if !srv.gen.QuotaHandler(grant.OpaqueEndpointID, minter.Realm(), nil) {
		t.Fatal("QuotaHandler denied first allocation")
	}
	srv.gen.mu.Lock()
	srv.gen.epCount[grant.OpaqueEndpointID] = 1
	srv.gen.mu.Unlock()
	if srv.gen.QuotaHandler(grant.OpaqueEndpointID, minter.Realm(), nil) {
		t.Fatal("QuotaHandler allowed allocation exceeding MaxAllocsPerEP=1")
	}
}

func TestM2TURNStartAutoDeniesRelayAddressAndLocalHostIPs(t *testing.T) {
	minter, err := NewCredentialMinter(strings.Repeat("m", 32), "mdd-m2-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	publicRelayIP := net.ParseIP("8.8.4.4") // public IP that passes netguard.IsPublicIP!
	srv, err := Start(ServerConfig{
		Minter:        minter,
		RelayAddress:  publicRelayIP,
		ListenAddress: "127.0.0.1",
		UDPListenAddr: "127.0.0.1:0",
		Permission:    PermissionConfig{AllowLoopbackForTest: false},
	})
	if err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer srv.Close()

	perm := srv.PermissionHandler()
	if perm == nil {
		t.Fatal("PermissionHandler() is nil")
	}
	// M2: Even though RelayAddress is a public IP, Start MUST auto-deny it to prevent
	// TURN-to-Core SSRF and relay-to-relay amplification loops!
	if perm(&net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 50000}, publicRelayIP) {
		t.Fatalf("M2: TURN PermissionHandler allowed peer equal to own RelayAddress %s!", publicRelayIP)
	}
	// Unrelated public peer must still be allowed.
	if !perm(&net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 50000}, net.ParseIP("1.0.0.1")) {
		t.Fatal("M2: TURN PermissionHandler unexpectedly blocked unrelated public peer")
	}
	// Loopback must be denied when AllowLoopbackForTest is false.
	if perm(&net.UDPAddr{IP: net.ParseIP("1.1.1.1"), Port: 50000}, net.ParseIP("127.0.0.1")) {
		t.Fatal("M2: TURN PermissionHandler allowed 127.0.0.1 in production mode")
	}
}
