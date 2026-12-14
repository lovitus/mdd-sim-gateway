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
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/clientproxy"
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
