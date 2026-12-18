// SPDX-License-Identifier: AGPL-3.0-only

package mobilevowifi

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

// TestLocalProxyPoolIsolatesFakeIPHostDNSAndRoutesIKEOverSingBox reproduces the
// real-device Android failure mode where a host Fake-IP VPN resolver returns
// 198.18.7.12 for the carrier ePDG FQDN. When a local proxy pool profile is
// bound, mobilevowifi must resolve only the outer proxy host via ResolveContext
// and route ePDG traffic exclusively through the embedded sing-box bridge
// (failing closed when the proxy is unreachable).
func TestLocalProxyPoolIsolatesFakeIPHostDNSAndRoutesIKEOverSingBox(t *testing.T) {
	// Mock UDP ePDG listener on 127.0.0.1:0 that rejects IKE_SA_INIT fast so
	// Register returns deterministically right after proving the UDP packet
	// traversed the embedded sing-box proxy bridge.
	epdgUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer epdgUDP.Close()

	var epdgIKEPackets atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			n, src, rErr := epdgUDP.ReadFromUDP(buf)
			if rErr != nil {
				return
			}
			if n >= 28 {
				epdgIKEPackets.Add(1)
				// Send a minimal valid IKEv2 NO_PROPOSAL_CHOSEN notify response
				// (with 4-byte non-ESP marker if request had one) so IKE_SA_INIT
				// terminates immediately without waiting 30s for timeout.
				req := buf[:n]
				nonESP := len(req) >= 32 && req[0] == 0 && req[1] == 0 && req[2] == 0 && req[3] == 0
				ikeHdr := req
				if nonESP {
					ikeHdr = req[4:]
				}
				if len(ikeHdr) >= 28 {
					notifyPayload := []byte{
						0x00, 0x00, 0x00, 0x08, // Next=0, len=8
						0x01, 0x00, 0x00, 0x0E, // Protocol=IKE(1), SPI=0, Type=NO_PROPOSAL_CHOSEN(14)
					}
					respIKE := make([]byte, 28+len(notifyPayload))
					copy(respIKE[0:8], ikeHdr[0:8]) // Initiator SPI
					binary.BigEndian.PutUint64(respIKE[8:16], 0x1122334455667788)
					respIKE[16] = 41   // NextPayload = Notify (41)
					respIKE[17] = 0x20 // Version 2.0
					respIKE[18] = 34   // IKE_SA_INIT
					respIKE[19] = 0x20 // FlagResponse
					copy(respIKE[20:24], ikeHdr[20:24])
					binary.BigEndian.PutUint32(respIKE[24:28], uint32(len(respIKE)))
					copy(respIKE[28:], notifyPayload)
					out := respIKE
					if nonESP {
						out = append([]byte{0, 0, 0, 0}, respIKE...)
					}
					_, _ = epdgUDP.WriteToUDP(out, src)
				}
			}
		}
	}()

	proxyHost, proxyPort, proxyUDPHits, closeProxy := startTestUpstreamSOCKS5(t)
	defer closeProxy()

	var hostFakeIPLeaks atomic.Int32
	var outerProxyHostLookups atomic.Int32
	poisonedHostResolver := func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if strings.EqualFold(host, "uk-node.local.test") {
			outerProxyHostLookups.Add(1)
			return []netip.Addr{netip.MustParseAddr(proxyHost)}, nil
		}
		// Reproduce Android Clash/Bettbox Fake-IP poisoning on host network!
		hostFakeIPLeaks.Add(1)
		return []netip.Addr{netip.MustParseAddr("198.18.7.12")}, nil
	}

	client, err := NewClient(Config{
		IMSI:        "234330000000001",
		MCC:         "234",
		MNC:         "33",
		IMEI:        "358240051111110",
		EPDGAddress: epdgUDP.LocalAddr().String(),
		IKETimeout:  1500 * time.Millisecond,
		ProxyProfile: &clientproxy.Profile{
			ID:     "uk-socks-node",
			Name:   "UK Test Proxy",
			Type:   clientproxy.ProfileTypeSOCKS5,
			Server: "uk-node.local.test",
			Port:   proxyPort,
		},
		ResolveContext: poisonedHostResolver,
		SIMAuth:        fakeSIMAuth{},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_ = client.Register(ctx)
	defer func() { _ = client.Unregister(context.Background()) }()

	if outerProxyHostLookups.Load() == 0 {
		t.Fatalf("expected outer proxy server hostname to resolve via host resolver, got 0 lookups")
	}
	if hostFakeIPLeaks.Load() != 0 {
		t.Fatalf("ePDG resolution leaked to poisoned host Fake-IP resolver (%d leaks)", hostFakeIPLeaks.Load())
	}
	if proxyUDPHits.Load() == 0 || epdgIKEPackets.Load() == 0 {
		t.Fatalf("expected IKE_SA_INIT UDP packets to traverse embedded sing-box proxy bridge, got proxyUDP=%d epdgIKE=%d",
			proxyUDPHits.Load(), epdgIKEPackets.Load())
	}

	// Fail-closed check: an unreachable bound proxy must fail registration and never fall back to direct UDP.
	epdgIKEPackets.Store(0)
	deadClient, err := NewClient(Config{
		IMSI:        "234330000000001",
		MCC:         "234",
		MNC:         "33",
		EPDGAddress: epdgUDP.LocalAddr().String(),
		IKETimeout:  800 * time.Millisecond,
		ProxyProfile: &clientproxy.Profile{
			ID:     "dead-proxy",
			Type:   clientproxy.ProfileTypeSOCKS5,
			Server: "127.0.0.1",
			Port:   1, // closed loopback port
		},
		SIMAuth: fakeSIMAuth{},
	})
	if err != nil {
		t.Fatalf("NewClient(dead-proxy): %v", err)
	}
	if regErr := deadClient.Register(ctx); regErr == nil {
		t.Fatal("expected dead proxy registration to fail closed")
	}
	if epdgIKEPackets.Load() != 0 {
		t.Fatalf("dead proxy leaked %d direct UDP packets to ePDG!", epdgIKEPackets.Load())
	}
}

func startTestUpstreamSOCKS5(t *testing.T) (string, int, *atomic.Int32, func()) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var udpHits atomic.Int32

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var g [2]byte
				if _, err := io.ReadFull(conn, g[:]); err != nil {
					return
				}
				m := make([]byte, int(g[1]))
				if _, err := io.ReadFull(conn, m); err != nil {
					return
				}
				_, _ = conn.Write([]byte{0x05, 0x00}) // No-auth upstream
				var h [4]byte
				if _, err := io.ReadFull(conn, h[:]); err != nil || h[0] != 0x05 {
					return
				}
				// Drain target address
				switch h[3] {
				case 0x01:
					var b [6]byte
					_, _ = io.ReadFull(conn, b[:])
				case 0x03:
					var l [1]byte
					_, _ = io.ReadFull(conn, l[:])
					b := make([]byte, int(l[0])+2)
					_, _ = io.ReadFull(conn, b)
				case 0x04:
					var b [18]byte
					_, _ = io.ReadFull(conn, b[:])
				}
				if h[1] != 0x03 { // Only UDP ASSOCIATE needed here
					_, _ = conn.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
					return
				}
				relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
				if err != nil {
					return
				}
				defer relay.Close()
				rPort := relay.LocalAddr().(*net.UDPAddr).Port
				_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, byte(rPort >> 8), byte(rPort)})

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
					udpHits.Add(1)
					_, _ = outUDP.WriteToUDP(buf[10:n], &net.UDPAddr{IP: dstIP, Port: dstPort})
				}
			}(c)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port, &udpHits, func() {
		_ = ln.Close()
		_ = errors.New("")
	}
}

type pmtuCeilingEndpoint struct {
	maxBytes int
	tx       chan<- []byte
	rx       <-chan []byte
	closed   <-chan struct{}
	closeFn  func()
}

func newPMTUCeilingPipe(maxBytes int) (*pmtuCeilingEndpoint, *pmtuCeilingEndpoint) {
	aToB := make(chan []byte, 64)
	bToA := make(chan []byte, 64)
	closed := make(chan struct{})
	var once sync.Once
	closeFn := func() { once.Do(func() { close(closed) }) }
	return &pmtuCeilingEndpoint{maxBytes: maxBytes, tx: aToB, rx: bToA, closed: closed, closeFn: closeFn},
		&pmtuCeilingEndpoint{maxBytes: maxBytes, tx: bToA, rx: aToB, closed: closed, closeFn: closeFn}
}

func (p *pmtuCeilingEndpoint) Send(ctx context.Context, pkt []byte) error {
	select {
	case <-p.closed:
		return errors.New("pmtu pipe closed")
	default:
	}
	// Simulate outer tunnel PMTU blackhole (ESP + NAT-T UDP + Shadowsocks/WireGuard):
	// inner IPv6 packets larger than maxBytes are silently dropped on the path.
	if p.maxBytes > 0 && len(pkt) > p.maxBytes {
		return nil
	}
	cp := append([]byte(nil), pkt...)
	select {
	case p.tx <- cp:
		return nil
	case <-p.closed:
		return errors.New("pmtu pipe closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *pmtuCeilingEndpoint) Receive(ctx context.Context) ([]byte, error) {
	select {
	case pkt := <-p.rx:
		return pkt, nil
	case <-p.closed:
		return nil, errors.New("pmtu pipe closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *pmtuCeilingEndpoint) Close(context.Context) error {
	p.closeFn()
	return nil
}

// TestDefaultTunnelMTUPreventsProxiedIPv6TCPBlackholeAndEmitsFaultState reproduces:
//  1. Real-device "initial IMS REGISTER: EOF" where default 1400-byte inner IPv6 TCP
//     SIP REGISTER segments were blackholed over IPsec ESP + Shadowsocks + WireGuard
//     (<=1280 inner PMTU ceiling).
//  2. Tunnel fault propagation in observeStack emitting EventRegistrationState("failed")
//     so mobile supervisors transition out of REGISTERED and schedule backoff reconnect.
//  3. Retry state carryover rotating PDN family and GeoDNS ePDG candidate offset across
//     consecutive retry clients, plus table-driven Status.RequiresRecovery classification.
func TestDefaultTunnelMTUPreventsProxiedIPv6TCPBlackholeAndEmitsFaultState(t *testing.T) {
	var evMu sync.Mutex
	var events []Event
	client, err := NewClient(Config{
		IMSI:    "234330000000001",
		MCC:     "234",
		MNC:     "33",
		SIMAuth: fakeSIMAuth{},
		OnEvent: func(ev Event) {
			evMu.Lock()
			events = append(events, ev)
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if client.EffectiveMTU() != DefaultTunnelMTU {
		t.Fatalf("expected default EffectiveMTU=%d, got %d", DefaultTunnelMTU, client.EffectiveMTU())
	}

	if ikev2.DefaultIKEFragmentMTU > 1152 {
		t.Errorf("expected DefaultIKEFragmentMTU <= 1152 for proxied outer PMTU headroom, got %d", ikev2.DefaultIKEFragmentMTU)
	}

	// Real-device outer PMTU (e.g. 1352B over WireGuard/VPN) minus ~252B of
	// outer IP/UDP + sing-box AEAD + SWu ESP + IMS ipsec-3gpp ESP leaves ~1100B
	// for inner IPv6 packets even though RFC 8200 requires link MTU >= 1280.
	uePipe, pcscfPipe := newPMTUCeilingPipe(1100)
	ueStack, err := usernet.Open(context.Background(), uePipe, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("2001:db8::2")},
		MTU:       client.cfg.MTU,
	})
	if err != nil {
		t.Fatalf("open ueStack: %v", err)
	}
	defer func() { _ = ueStack.Close(context.Background()) }()

	pcscfStack, err := usernet.Open(context.Background(), pcscfPipe, usernet.Config{
		Addresses: []netip.Addr{netip.MustParseAddr("2001:db8::1")},
		MTU:       1500,
	})
	if err != nil {
		t.Fatalf("open pcscfStack: %v", err)
	}
	defer func() { _ = pcscfStack.Close(context.Background()) }()

	sipListener, err := pcscfStack.Listen(context.Background(), "tcp6", "[2001:db8::1]:5060")
	if err != nil {
		t.Fatalf("pcscf Listen: %v", err)
	}
	defer sipListener.Close()

	const largeSIPBytes = 2400
	largeReplyPayload := []byte("SIP/2.0 200 OK\r\nX-Service-Route: " + strings.Repeat("S", 1900) + "\r\nContent-Length: 0\r\n\r\n")
	serverDone := make(chan error, 1)
	go func() {
		srvConn, aErr := sipListener.Accept()
		if aErr != nil {
			serverDone <- aErr
			return
		}
		defer srvConn.Close()
		_ = srvConn.SetDeadline(time.Now().Add(2 * time.Second))
		got := make([]byte, largeSIPBytes)
		if _, rErr := io.ReadFull(srvConn, got); rErr != nil {
			serverDone <- rErr
			return
		}
		_, wErr := srvConn.Write(largeReplyPayload)
		serverDone <- wErr
	}()

	dialCtx, dialCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dialCancel()
	ueConn, err := ueStack.DialContext(dialCtx, "tcp6", "[2001:db8::1]:5060")
	if err != nil {
		t.Fatalf("ueStack DialContext: %v", err)
	}
	_ = ueConn.SetDeadline(time.Now().Add(2 * time.Second))
	largeRegister := []byte(strings.Repeat("R", largeSIPBytes))
	if _, err := ueConn.Write(largeRegister); err != nil {
		_ = ueConn.Close()
		t.Fatalf("write large SIP REGISTER over 1100-ceiling tunnel: %v", err)
	}
	reply := make([]byte, len(largeReplyPayload))
	if _, err := io.ReadFull(ueConn, reply); err != nil {
		_ = ueConn.Close()
		t.Fatalf("initial IMS REGISTER blackholed over 1100-ceiling tunnel (MTU=%d): %v", client.cfg.MTU, err)
	}
	_ = ueConn.Close()
	if srvErr := <-serverDone; srvErr != nil {
		t.Fatalf("P-CSCF server read failed: %v", srvErr)
	}
	if !strings.HasPrefix(string(reply), "SIP/2.0 200 OK") {
		t.Fatalf("unexpected SIP reply: %q", string(reply))
	}

	// Verify observeStack emits EventRegistrationState(State="failed") when tunnel faults.
	rt := &mobileRuntime{
		stack:        ueStack,
		localIP:      "2001:db8::2",
		pdnFamily:    "v6",
		epdgAddress:  "epdg.epc.mnc033.mcc234.pub.3gppnetwork.org",
		closeTimeout: time.Second,
	}
	rt.core.SetRegistration(runtimehost.IMSRegistrationResult{Registered: true})
	client.mu.Lock()
	client.runtime = rt
	client.state = "running"
	client.code = "ready"
	client.mu.Unlock()

	obsDone := make(chan struct{})
	go func() {
		client.observeStack(rt)
		close(obsDone)
	}()
	_ = uePipe.Close(context.Background())
	select {
	case <-obsDone:
	case <-time.After(3 * time.Second):
		t.Fatal("observeStack did not return after tunnel pipe fault")
	}

	evMu.Lock()
	sawRegFailed := false
	for _, ev := range events {
		if ev.Kind == EventRegistrationState && ev.State == "failed" {
			sawRegFailed = true
			break
		}
	}
	evMu.Unlock()
	if !sawRegFailed {
		t.Fatalf("expected EventRegistrationState(state=failed) on mid-session tunnel fault, got events=%+v", events)
	}

	// Verify CarryRetryStateFrom rotates PDN family & candidateOffset across retry clients:
	// 1) For explicit PDNFamily="auto" (3-family order: v6 -> dual -> v4), attempt=3 advances to (v6, candidateOffset=1).
	c1, err := NewClient(Config{IMSI: "234330000000001", MCC: "234", MNC: "33", PDNFamily: "auto", SIMAuth: fakeSIMAuth{}})
	if err != nil {
		t.Fatal(err)
	}
	c1.mu.Lock()
	c1.endpointAttempt = 3
	c1.observedPCSCF = []string{"[2001:db8::9]:5060"}
	c1.mu.Unlock()

	c2, err := NewClient(Config{IMSI: "234330000000001", MCC: "234", MNC: "33", PDNFamily: "auto", SIMAuth: fakeSIMAuth{}})
	if err != nil {
		t.Fatal(err)
	}
	c2.CarryRetryStateFrom(c1)
	fam, offset := c2.NextAttemptSelection()
	if fam != "v6" || offset != 1 {
		t.Fatalf("expected CarryRetryStateFrom(auto) to advance to (v6, candidateOffset=1), got (%q, %d)", fam, offset)
	}

	// 2) For carriercompat-pinned 234-33 (PDNFamily="v6"), every single retry rotates candidateOffset directly (attempt=1 -> offset=1).
	c3, err := NewClient(Config{IMSI: "234330000000001", MCC: "234", MNC: "33", SIMAuth: fakeSIMAuth{}})
	if err != nil {
		t.Fatal(err)
	}
	c3.mu.Lock()
	c3.endpointAttempt = 1
	c3.mu.Unlock()
	c4, err := NewClient(Config{IMSI: "234330000000001", MCC: "234", MNC: "33", SIMAuth: fakeSIMAuth{}})
	if err != nil {
		t.Fatal(err)
	}
	c4.CarryRetryStateFrom(c3)
	famPinned, offPinned := c4.NextAttemptSelection()
	if famPinned != "v6" || offPinned != 1 {
		t.Fatalf("expected CarryRetryStateFrom(234-33 v6) to rotate directly to (v6, candidateOffset=1), got (%q, %d)", famPinned, offPinned)
	}

	// Table-driven Status.RequiresRecovery verification.
	cases := []struct {
		name string
		st   Status
		want bool
		code string
	}{
		{name: "healthy_running", st: Status{State: "running", Code: "ready", TunnelReady: true, IMSRegistered: true, Health: &RuntimeHealth{IMSRegistered: true}}, want: false},
		{name: "stopped", st: Status{State: "stopped", Code: "stopped"}, want: false},
		{name: "ims_in_tunnel_recovering", st: Status{State: "running", TunnelReady: true, IMSRegistered: false, Health: &RuntimeHealth{IMSRecovering: true}}, want: false},
		{name: "runtime_failed", st: Status{State: "failed", Code: "tunnel_fault"}, want: true, code: "tunnel_fault"},
		{name: "dpd_dead", st: Status{State: "running", TunnelReady: true, IMSRegistered: true, Health: &RuntimeHealth{DPDDead: true}}, want: true, code: "dpd_dead"},
		{name: "pcscf_rebind", st: Status{State: "running", Code: "peer_pcscf_changed", TunnelReady: true, IMSRegistered: false}, want: true, code: "peer_pcscf_changed"},
		{name: "ims_expired_unregistered", st: Status{State: "running", Code: "ims_expired", TunnelReady: true, IMSRegistered: false, Health: &RuntimeHealth{IMSRegistered: false, IMSRecovering: false}}, want: true, code: "ims_expired"},
	}
	for _, tc := range cases {
		got, gotCode := tc.st.RequiresRecovery()
		if got != tc.want || (tc.want && gotCode != tc.code) {
			t.Fatalf("%s: RequiresRecovery()=(%v, %q), want (%v, %q)", tc.name, got, gotCode, tc.want, tc.code)
		}
	}
}
