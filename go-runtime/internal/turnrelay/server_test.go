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
	"github.com/pion/logging"
	"github.com/pion/turn/v5"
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

func firstNonLoopbackIPv4() net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			var ip net.IP
			switch v := a.(type) {
			case *net.IPNet:
				ip = v.IP
			case *net.IPAddr:
				ip = v.IP
			}
			if ip4 := ip.To4(); ip4 != nil && !ip4.IsLoopback() && !ip4.IsLinkLocalUnicast() {
				return ip4
			}
		}
	}
	return nil
}

func TestSingleIPProductionRelayOnlyHairpinningAndPortSSRFBlock(t *testing.T) {
	relayIP := firstNonLoopbackIPv4()
	if relayIP == nil {
		t.Skip("no non-loopback IPv4 interface available on test host")
	}
	relayAddr, ok := netip.AddrFromSlice(relayIP)
	if !ok {
		t.Fatalf("invalid relay IP %v", relayIP)
	}
	relaySubnet := netip.PrefixFrom(relayAddr.Unmap(), 24).Masked()

	minter, err := NewCredentialMinter(strings.Repeat("h", 32), "mdd-hairpin-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ServerConfig{
		Minter:        minter,
		RelayAddress:  relayIP,
		ListenAddress: relayIP.String(),
		UDPListenAddr: net.JoinHostPort(relayIP.String(), "0"),
		Permission: PermissionConfig{
			// Mirror production core.json: explicit self IP + infra /24 in denylist, AllowLoopbackForTest=false!
			DeniedIPs:            []net.IP{relayIP},
			DeniedPrefixes:       []netip.Prefix{relaySubnet},
			AllowLoopbackForTest: false,
		},
	})
	if err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer srv.Close()

	// Decoy local UDP listener simulating Core HTTPS/internal service port on relayIP.
	decoyPC, err := net.ListenPacket("udp4", net.JoinHostPort(relayIP.String(), "0"))
	if err != nil {
		t.Fatalf("listen decoy UDP: %v", err)
	}
	defer decoyPC.Close()
	decoyAddr := decoyPC.LocalAddr().(*net.UDPAddr)

	dialTURN := func(desc ICEServerDescriptor) (*turn.Client, net.PacketConn, net.PacketConn) {
		t.Helper()
		pc, err := net.ListenPacket("udp4", net.JoinHostPort(relayIP.String(), "0"))
		if err != nil {
			t.Fatalf("listen client udp: %v", err)
		}
		c, err := turn.NewClient(&turn.ClientConfig{
			STUNServerAddr: srv.UDPAddr(),
			TURNServerAddr: srv.UDPAddr(),
			Conn:           pc,
			Username:       desc.Username,
			Password:       desc.Credential,
			Realm:          minter.Realm(),
			LoggerFactory:  logging.NewDefaultLoggerFactory(),
		})
		if err != nil {
			_ = pc.Close()
			t.Fatalf("turn.NewClient: %v", err)
		}
		if err := c.Listen(); err != nil {
			c.Close()
			_ = pc.Close()
			t.Fatalf("turn.Client.Listen: %v", err)
		}
		rel, err := c.Allocate()
		if err != nil {
			c.Close()
			_ = pc.Close()
			t.Fatalf("Allocate: %v", err)
		}
		return c, rel, pc
	}

	_, hostDesc, err := minter.MintEndpointCredential("call-hp-1", "acct-hp", "ms-hp", "host", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	hostClient, hostRelay, hostPC := dialTURN(hostDesc)
	defer func() { _ = hostRelay.Close(); hostClient.Close(); _ = hostPC.Close() }()

	// 1. Standalone single allocation MUST be denied CreatePermission(relayIP) (403 SSRF block).
	if err := hostClient.CreatePermission(decoyAddr); err == nil {
		t.Fatal("single allocation was unexpectedly granted CreatePermission(relayIP)")
	}

	// 2. Second allocation on a DIFFERENT callID MUST still be denied CreatePermission(relayIP).
	_, otherCallDesc, err := minter.MintEndpointCredential("call-hp-OTHER", "acct-hp", "ms-other", "caller", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	otherClient, otherRelay, otherPC := dialTURN(otherCallDesc)
	defer func() { _ = otherRelay.Close(); otherClient.Close(); _ = otherPC.Close() }()
	if err := hostClient.CreatePermission(otherRelay.LocalAddr()); err == nil {
		t.Fatal("cross-call allocation was unexpectedly granted CreatePermission(relayIP)")
	}

	// 3. Second allocation with SAME callID and SAME opaqueEndpointID MUST still be denied.
	sameEpClient, sameEpRelay, sameEpPC := dialTURN(hostDesc)
	defer func() { _ = sameEpRelay.Close(); sameEpClient.Close(); _ = sameEpPC.Close() }()
	if err := hostClient.CreatePermission(sameEpRelay.LocalAddr()); err == nil {
		t.Fatal("same-endpoint allocation was unexpectedly granted CreatePermission(relayIP)")
	}

	// 4. Opposite endpoint on SAME callID allocates -> CreatePermission(relayIP) succeeds AND
	//    port-level isolation delivers ONLY peer-relay traffic while dropping decoy & cross-call ports!
	_, callerDesc, err := minter.MintEndpointCredential("call-hp-1", "acct-hp", "ms-hp", "caller", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	callerClient, callerRelay, callerPC := dialTURN(callerDesc)
	defer func() { _ = callerRelay.Close(); callerClient.Close(); _ = callerPC.Close() }()

	if err := hostClient.CreatePermission(callerRelay.LocalAddr()); err != nil {
		t.Fatalf("same-call peer CreatePermission(relayIP) failed: %v", err)
	}
	if err := callerClient.CreatePermission(hostRelay.LocalAddr()); err != nil {
		t.Fatalf("same-call reverse CreatePermission(relayIP) failed: %v", err)
	}

	// Verify bidirectional same-call relay hairpinning delivers packets cleanly.
	ping := []byte("mdd-same-call-hairpin-ok")
	if _, err := hostRelay.WriteTo(ping, callerRelay.LocalAddr()); err != nil {
		t.Fatalf("hostRelay.WriteTo(callerRelay): %v", err)
	}
	buf := make([]byte, 128)
	_ = callerRelay.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, from, err := callerRelay.ReadFrom(buf)
	if err != nil || string(buf[:n]) != string(ping) {
		t.Fatalf("callerRelay.ReadFrom = (%q, %v, %v), want %q", string(buf[:n]), from, err, string(ping))
	}

	// Verify SSRF attempt toward decoy Core port on relayIP AND cross-call relay port deliver ZERO bytes!
	beforeBlocked := srv.BlockedPeerPackets()
	_, _ = hostRelay.WriteTo([]byte("ssrf-to-decoy-port"), decoyAddr)
	_, _ = hostRelay.WriteTo([]byte("cross-call-inject"), otherRelay.LocalAddr())
	_, _ = hostRelay.WriteTo([]byte("self-loop-inject"), hostRelay.LocalAddr())

	_ = decoyPC.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if n, _, err := decoyPC.ReadFrom(buf); err == nil {
		t.Fatalf("SSRF LEAK: decoy port on relayIP received %d bytes: %q", n, string(buf[:n]))
	}
	_ = otherRelay.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if n, _, err := otherRelay.ReadFrom(buf); err == nil {
		t.Fatalf("CROSS-CALL LEAK: unrelated call allocation received %d bytes: %q", n, string(buf[:n]))
	}
	if srv.BlockedPeerPackets() < beforeBlocked+3 {
		t.Fatalf("expected >=3 blocked self/cross-call packets, delta=%d", srv.BlockedPeerPackets()-beforeBlocked)
	}
}

func TestCloudNATSingleIPRelayOnlyHairpinningAndConcurrentQuotaIsolation(t *testing.T) {
	// Simulate a 1:1 Cloud NAT VM where ListenAddress="0.0.0.0" and RelayAddress is an external
	// IP (203.0.113.77, TEST-NET-3) NOT assigned to any local NIC, with AllowLoopbackForTest=false!
	cloudRelayIP := net.ParseIP("203.0.113.77")
	minter, err := NewCredentialMinter(strings.Repeat("n", 32), "mdd-nat-test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := Start(ServerConfig{
		Minter:        minter,
		RelayAddress:  cloudRelayIP,
		ListenAddress: "0.0.0.0",
		UDPListenAddr: "127.0.0.1:0",
		TCPListenAddr: "127.0.0.1:0",
		Permission: PermissionConfig{
			DeniedIPs:            []net.IP{cloudRelayIP},
			AllowLoopbackForTest: false,
		},
	})
	if err != nil {
		t.Fatalf("Start(cloud NAT) = %v", err)
	}
	defer srv.Close()

	// Decoy local UDP listener on loopback (simulating local host service).
	decoyPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer decoyPC.Close()
	decoyPort := decoyPC.LocalAddr().(*net.UDPAddr).Port

	dialUDP := func(desc ICEServerDescriptor) (*turn.Client, net.PacketConn, net.PacketConn) {
		t.Helper()
		pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		c, err := turn.NewClient(&turn.ClientConfig{
			STUNServerAddr: srv.UDPAddr(),
			TURNServerAddr: srv.UDPAddr(),
			Conn:           pc,
			Username:       desc.Username,
			Password:       desc.Credential,
			Realm:          minter.Realm(),
			LoggerFactory:  logging.NewDefaultLoggerFactory(),
		})
		if err != nil {
			_ = pc.Close()
			t.Fatal(err)
		}
		if err := c.Listen(); err != nil {
			c.Close()
			_ = pc.Close()
			t.Fatal(err)
		}
		rel, err := c.Allocate()
		if err != nil {
			c.Close()
			_ = pc.Close()
			t.Fatal(err)
		}
		return c, rel, pc
	}

	hostGrant, hostDesc, err := minter.MintEndpointCredential("call-nat-1", "acct-nat", "ms-nat", "host", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, callerDesc, err := minter.MintEndpointCredential("call-nat-1", "acct-nat", "ms-nat", "caller", 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate TURN-2: an earlier rejected ProtoTCP Allocate passing QuotaHandler for the same
	// opaqueID must NEVER poison the subsequent UDP clientKey mapping!
	if !srv.gen.QuotaHandler(hostGrant.OpaqueEndpointID, minter.Realm(), &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 59999}) {
		t.Fatal("QuotaHandler unexpectedly rejected first call")
	}

	hostClient, hostRelay, hostPC := dialUDP(hostDesc)
	defer func() { _ = hostRelay.Close(); hostClient.Close(); _ = hostPC.Close() }()
	callerClient, callerRelay, callerPC := dialUDP(callerDesc)
	defer func() { _ = callerRelay.Close(); callerClient.Close(); _ = callerPC.Close() }()

	if got := hostRelay.LocalAddr().(*net.UDPAddr).IP.String(); got != cloudRelayIP.String() {
		t.Fatalf("hostRelay IP = %s, want %s", got, cloudRelayIP)
	}
	if err := hostClient.CreatePermission(callerRelay.LocalAddr()); err != nil {
		t.Fatalf("cloud NAT host CreatePermission(callerRelay) failed: %v", err)
	}
	if err := callerClient.CreatePermission(hostRelay.LocalAddr()); err != nil {
		t.Fatalf("cloud NAT caller CreatePermission(hostRelay) failed: %v", err)
	}

	// Bidirectional traffic through 203.0.113.77 relay addresses must succeed over local loopback!
	msgA := []byte("cloud-nat-host-to-caller")
	if _, err := hostRelay.WriteTo(msgA, callerRelay.LocalAddr()); err != nil {
		t.Fatalf("hostRelay.WriteTo: %v", err)
	}
	buf := make([]byte, 128)
	_ = callerRelay.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, from, err := callerRelay.ReadFrom(buf)
	if err != nil || string(buf[:n]) != string(msgA) {
		t.Fatalf("callerRelay.ReadFrom = (%q, %v, %v), want %q", string(buf[:n]), from, err, string(msgA))
	}
	if fromUDP, ok := from.(*net.UDPAddr); !ok || fromUDP.IP.String() != cloudRelayIP.String() {
		t.Fatalf("synthesized hairpin source = %v, want IP %s", from, cloudRelayIP)
	}

	msgB := []byte("cloud-nat-caller-to-host")
	if _, err := callerRelay.WriteTo(msgB, hostRelay.LocalAddr()); err != nil {
		t.Fatalf("callerRelay.WriteTo: %v", err)
	}
	_ = hostRelay.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, from, err = hostRelay.ReadFrom(buf)
	if err != nil || string(buf[:n]) != string(msgB) {
		t.Fatalf("hostRelay.ReadFrom = (%q, %v, %v), want %q", string(buf[:n]), from, err, string(msgB))
	}

	// Port-SSRF toward cloudRelayIP:decoyPort must be blocked AND spoofed local UDP packet from
	// decoyPC to caller's local socket without hairpin credit must be dropped!
	beforeBlocked := srv.BlockedPeerPackets()
	_, _ = hostRelay.WriteTo([]byte("ssrf-decoy"), &net.UDPAddr{IP: cloudRelayIP, Port: decoyPort})
	_ = decoyPC.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _, err := decoyPC.ReadFrom(buf); err == nil {
		t.Fatalf("cloud NAT SSRF leak to decoy port: %q", string(buf[:n]))
	}
	// Send spoofed unsolicited loopback datagram directly to caller's relay port (0 credits).
	callerPort := callerRelay.LocalAddr().(*net.UDPAddr).Port
	_, _ = decoyPC.WriteTo([]byte("spoofed-local-packet"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerPort})
	_ = callerRelay.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _, err := callerRelay.ReadFrom(buf); err == nil {
		t.Fatalf("uncredited spoofed local packet leaked into callerRelay: %q", string(buf[:n]))
	}
	if srv.BlockedPeerPackets() < beforeBlocked+2 {
		t.Fatalf("expected >=2 blocked packets (SSRF + uncredited spoof), delta=%d", srv.BlockedPeerPackets()-beforeBlocked)
	}
}
