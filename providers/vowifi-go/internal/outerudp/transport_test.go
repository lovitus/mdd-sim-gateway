// SPDX-License-Identifier: AGPL-3.0-only

package outerudp

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/engine/swu/ikev2"
	"github.com/txthinking/socks5"
	"golang.org/x/net/dns/dnsmessage"
)

func testIKEHeader(id uint32, response bool) ikev2.Header {
	h := ikev2.Header{InitiatorSPI: 0x1122334455667788, ResponderSPI: 0x8877665544332211,
		Version: 0x20, ExchangeType: ikev2.ExchangeIKE_AUTH, Flags: ikev2.FlagInitiator, MessageID: id}
	if id == 0 {
		h.ExchangeType = ikev2.ExchangeIKE_SA_INIT
		if !response {
			h.ResponderSPI = 0
		}
	}
	if response {
		h.Flags = ikev2.FlagResponse
	}
	return h
}

func testIKERequest(id uint32) []byte {
	packet, err := testIKEHeader(id, false).MarshalBinary()
	if err != nil {
		panic(err)
	}
	return packet
}

func testIKEResponse(id uint32) []byte {
	packet, err := testIKEHeader(id, true).MarshalBinary()
	if err != nil {
		panic(err)
	}
	return packet
}

func testIKEReject() []byte {
	packet, err := (ikev2.Message{Header: testIKEHeader(0, true), Payloads: []ikev2.Payload{
		ikev2.NotifyWithZeroSPI(ikev2.NotifyAuthenticationFailed, nil),
	}}).MarshalBinary()
	if err != nil {
		panic(err)
	}
	return packet
}

func TestDialContextUsesSOCKS5UDPAssociation(t *testing.T) {
	proxyAddress, observed, tcpClosed, shutdown := startSOCKS5UDPServer(t)
	defer shutdown()
	connection, err := dialContext(
		context.Background(), "socks5://"+proxyAddress, "192.0.2.10:4500", time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Write([]byte("proxy-request")); err != nil {
		t.Fatal(err)
	}
	if got := receiveSOCKSDatagram(t, observed); got.destination != "192.0.2.10:4500" || !bytes.Equal(got.payload, []byte("proxy-request")) {
		t.Fatalf("SOCKS relay destination=%q payload=%q", got.destination, got.payload)
	}
	buffer := make([]byte, 64)
	if err := connection.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	n, err := connection.Read(buffer)
	if err != nil || !bytes.Equal(buffer[:n], []byte("proxy-response")) {
		t.Fatalf("SOCKS relay response=%q err=%v", buffer[:n], err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-tcpClosed:
	case <-time.After(time.Second):
		t.Fatal("closing UDP association did not close SOCKS control connection")
	}
}

func TestProxyDNSConnectionFailuresKeepTypedEvidence(t *testing.T) {
	resolver := proxyResolveContext("socks5://127.0.0.1:1080", func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return nil, errors.New("Host unreachable")
	})
	_, err := resolver(context.Background(), "ip", "epdg.example.invalid")
	if !errors.Is(err, ErrProxyDNSUnavailable) {
		t.Fatalf("missing proxy failure evidence: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = resolver(ctx, "ip", "epdg.example.invalid")
	if errors.Is(err, ErrProxyDNSUnavailable) {
		t.Fatal("cancellation blamed proxy")
	}
}

func TestProxyDNSConnectedButFailedLookupIsNotDialFailure(t *testing.T) {
	resolver := proxyResolveContext("socks5://127.0.0.1:1080", func(context.Context, string, string, time.Duration) (net.Conn, error) {
		client, server := net.Pipe()
		_ = server.Close()
		return client, nil
	})
	_, err := resolver(context.Background(), "ip", "epdg.example.invalid")
	if err == nil || errors.Is(err, ErrProxyDNSUnavailable) {
		t.Fatalf("connected DNS failure misclassified: %v", err)
	}
}

func TestProxyDNSDeadlineDistinguishesUnconnectedAndConnectedPaths(t *testing.T) {
	for _, connected := range []bool{false, true} {
		t.Run(fmt.Sprintf("connected-%t", connected), func(t *testing.T) {
			t.Parallel()
			resolver := proxyResolveContext("socks5://127.0.0.1:1080", func(ctx context.Context, _, _ string, _ time.Duration) (net.Conn, error) {
				if !connected {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				client, server := net.Pipe()
				go func() { <-ctx.Done(); _ = server.Close() }()
				go func() { _, _ = io.Copy(io.Discard, server) }()
				return client, nil
			})
			_, err := resolver(context.Background(), "ip", "epdg.example.invalid")
			if err == nil || errors.Is(err, ErrProxyDNSUnavailable) == connected {
				t.Fatalf("deadline attribution connected=%t: %v", connected, err)
			}
		})
	}
}

func TestProxyDNSCallerDeadlineDoesNotBlameExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	resolver := proxyResolveContext("socks5://127.0.0.1:1080", func(ctx context.Context, _, _ string, _ time.Duration) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, err := resolver(ctx, "ip", "epdg.example.invalid")
	if err == nil || errors.Is(err, ErrProxyDNSUnavailable) {
		t.Fatalf("caller deadline attributed to exit: %v", err)
	}
}

func TestDialContextSendsHostnameToSOCKS5UDPRelay(t *testing.T) {
	proxyAddress, observed, _, shutdown := startSOCKS5UDPServer(t)
	defer shutdown()
	connection, err := dialContext(
		context.Background(), "socks5://"+proxyAddress, "epdg.example:4500", time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if _, err := connection.Write([]byte("domain-request")); err != nil {
		t.Fatal(err)
	}
	got := receiveSOCKSDatagram(t, observed)
	if got.destination != "epdg.example:4500" || !bytes.Equal(got.payload, []byte("domain-request")) {
		t.Fatalf("SOCKS relay destination=%q payload=%q", got.destination, got.payload)
	}
}

func TestTransportSharesOneAssociationForIKEAndESP(t *testing.T) {
	connection := newDatagramConn()
	var dials atomic.Int32
	transport, err := New(Config{DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
		dials.Add(1)
		return connection, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}

	response := make(chan []byte, 1)
	errResult := make(chan error, 1)
	go func() {
		value, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(0))
		response <- value
		errResult <- exchangeErr
	}()
	wantIKEWire := append([]byte{0, 0, 0, 0}, testIKERequest(0)...)
	if got := receiveDatagram(t, connection.outbound); !bytes.Equal(got, wantIKEWire) {
		t.Fatalf("IKE wire packet=%x, want %x", got, wantIKEWire)
	}
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if got := <-response; !bytes.Equal(got, testIKEResponse(0)) {
		t.Fatalf("IKE response=%x", got)
	}
	if err := <-errResult; err != nil {
		t.Fatal(err)
	}

	espPacket := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9}
	if err := transport.SendESPPacket(context.Background(), espPacket); err != nil {
		t.Fatal(err)
	}
	if got := receiveDatagram(t, connection.outbound); !bytes.Equal(got, espPacket) {
		t.Fatalf("ESP wire packet=%x, want %x", got, espPacket)
	}
	connection.inbound <- append([]byte(nil), espPacket...)
	gotESP, err := transport.ReadESPPacket(context.Background())
	if err != nil || !bytes.Equal(gotESP, espPacket) {
		t.Fatalf("ESP response=%x err=%v", gotESP, err)
	}

	if err := transport.SendNATTKeepalive(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := receiveDatagram(t, connection.outbound); !bytes.Equal(got, []byte{0xff}) {
		t.Fatalf("NAT-T keepalive=%x", got)
	}
	if dials.Load() != 1 {
		t.Fatalf("dial count=%d, want 1", dials.Load())
	}
	if got := transport.IKEStats(); got != (IKEExchangeStats{RequestsSent: 1, ResponseDatagrams: 1}) {
		t.Fatalf("ESP or keepalive counted as IKE: %+v", got)
	}
	if transport.LocalNetworkAddr() == nil {
		t.Fatal("local network address is nil after dial")
	}
	if err := transport.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if connection.closeCount.Load() != 1 {
		t.Fatalf("connection close count=%d, want 1", connection.closeCount.Load())
	}
}

func TestIKEEvidenceCountsResponseTimeoutButNotDialFailure(t *testing.T) {
	connection := newDatagramConn()
	transport, err := New(Config{DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return connection, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close(context.Background())
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	completed := make(chan error, 1)
	go func() {
		_, err := transport.ExchangeIKE(t.Context(), testIKERequest(0))
		completed <- err
	}()
	receiveDatagram(t, connection.outbound)
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if err := <-completed; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := transport.ExchangeIKE(ctx, testIKERequest(1)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout=%v", err)
	}
	if got := transport.IKEStats(); got != (IKEExchangeStats{RequestsSent: 2, ResponseDatagrams: 1, ResponseTimeouts: 1}) {
		t.Fatalf("exchange evidence=%+v", got)
	}
	unreachable, err := New(Config{DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return nil, errors.New("dial rejected")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer unreachable.Close(context.Background())
	if err := unreachable.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := unreachable.ExchangeIKE(t.Context(), testIKERequest(0)); err == nil {
		t.Fatal("dial unexpectedly succeeded")
	}
	if got := unreachable.IKEStats(); got != (IKEExchangeStats{}) {
		t.Fatalf("unsent request was counted: %+v", got)
	}
}

func TestTransportQueuesEarlyESPWhileWaitingForMarkedIKE(t *testing.T) {
	connection := newDatagramConn()
	transport, err := New(Config{DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return connection, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}

	firstResult := make(chan error, 1)
	go func() {
		_, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(0))
		firstResult <- exchangeErr
	}()
	_ = receiveDatagram(t, connection.outbound)
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if err := <-firstResult; err != nil {
		t.Fatal(err)
	}

	response := make(chan []byte, 1)
	responseErr := make(chan error, 1)
	go func() {
		value, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(1))
		response <- value
		responseErr <- exchangeErr
	}()
	_ = receiveDatagram(t, connection.outbound)
	earlyESP := bytes.Repeat([]byte{0x52}, 776)
	connection.inbound <- earlyESP
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(1)...)
	if got := <-response; !bytes.Equal(got, testIKEResponse(1)) {
		t.Fatalf("IKE response=%x", got)
	}
	if err := <-responseErr; err != nil {
		t.Fatal(err)
	}
	gotESP, err := transport.ReadESPPacket(context.Background())
	if err != nil || !bytes.Equal(gotESP, earlyESP) {
		t.Fatalf("early ESP=%x err=%v", gotESP, err)
	}
}

func TestTransportTriesResolvedCandidatesOnlyBeforeFirstIKEResponse(t *testing.T) {
	connection := newDatagramConn()
	var resolved atomic.Int32
	var dialMu sync.Mutex
	var dialed []string
	transport, err := New(Config{
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			resolved.Add(1)
			return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
		},
		DialContext: func(_ context.Context, _, remote string, _ time.Duration) (net.Conn, error) {
			dialMu.Lock()
			dialed = append(dialed, remote)
			dialMu.Unlock()
			if remote == "192.0.2.10:4500" {
				return nil, errors.New("candidate unreachable")
			}
			return connection, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}

	first := make(chan []byte, 1)
	firstErr := make(chan error, 1)
	go func() {
		response, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(0))
		first <- response
		firstErr <- exchangeErr
	}()
	if got := receiveDatagram(t, connection.outbound); !bytes.Equal(got, append([]byte{0, 0, 0, 0}, testIKERequest(0)...)) {
		t.Fatalf("first IKE wire packet=%x", got)
	}
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if got := <-first; !bytes.Equal(got, testIKEResponse(0)) {
		t.Fatalf("first response=%x", got)
	}
	if err := <-firstErr; err != nil {
		t.Fatal(err)
	}

	second := make(chan []byte, 1)
	secondErr := make(chan error, 1)
	go func() {
		response, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(1))
		second <- response
		secondErr <- exchangeErr
	}()
	_ = receiveDatagram(t, connection.outbound)
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(1)...)
	if got := <-second; !bytes.Equal(got, testIKEResponse(1)) {
		t.Fatalf("second response=%x", got)
	}
	if err := <-secondErr; err != nil {
		t.Fatal(err)
	}

	dialMu.Lock()
	gotDialed := append([]string(nil), dialed...)
	dialMu.Unlock()
	wantDialed := []string{"192.0.2.10:4500", "192.0.2.11:4500"}
	if len(gotDialed) != len(wantDialed) || gotDialed[0] != wantDialed[0] || gotDialed[1] != wantDialed[1] {
		t.Fatalf("dialed=%v, want %v", gotDialed, wantDialed)
	}
	if resolved.Load() != 1 {
		t.Fatalf("resolve count=%d, want 1", resolved.Load())
	}
	if selected := transport.SelectedRemote(); selected != "192.0.2.11:4500" {
		t.Fatalf("selected remote=%q, want second candidate", selected)
	}
}

func TestTransportDoesNotTryAnotherCandidateAfterAnyIKEResponse(t *testing.T) {
	connection := newDatagramConn()
	var dials atomic.Int32
	transport, err := New(Config{
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
		},
		DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
			dials.Add(1)
			return connection, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	result := make(chan []byte, 1)
	go func() {
		response, _ := transport.ExchangeIKE(context.Background(), testIKERequest(0))
		result <- response
	}()
	_ = receiveDatagram(t, connection.outbound)
	// The IKE parser may later reject this payload. Transport selection still
	// pins the responder and must not start another AKA-capable exchange.
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEReject()...)
	if got := <-result; !bytes.Equal(got, testIKEReject()) {
		t.Fatalf("response=%x", got)
	}
	if dials.Load() != 1 {
		t.Fatalf("dial count=%d, want 1", dials.Load())
	}
}

func TestTransportUsesInjectedResolverWithProxy(t *testing.T) {
	connection := newDatagramConn()
	var remote string
	var resolved atomic.Int32
	transport, err := New(Config{
		ProxyURL: "socks5://127.0.0.1:1080",
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			resolved.Add(1)
			return []netip.Addr{netip.MustParseAddr("192.0.2.44")}, nil
		},
		DialContext: func(_ context.Context, _, candidate string, _ time.Duration) (net.Conn, error) {
			remote = candidate
			return connection, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(0))
		result <- exchangeErr
	}()
	_ = receiveDatagram(t, connection.outbound)
	connection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if remote != "192.0.2.44:4500" {
		t.Fatalf("remote=%q, want resolved proxy endpoint", remote)
	}
	if resolved.Load() != 1 {
		t.Fatalf("resolver count=%d, want 1", resolved.Load())
	}
}

func TestTransportResolvesEPDGThroughEitherProxyDNSServer(t *testing.T) {
	ikeConnection := newDatagramConn()
	dnsAddress, stopDNS := startTCPDNSAnswerServer(t, netip.MustParseAddr("192.0.2.44"))
	defer stopDNS()
	var dnsDials atomic.Int32
	var ikeRemote string
	resolver := proxyResolveContext("socks5://127.0.0.1:1080", func(_ context.Context, proxy, remote string, _ time.Duration) (net.Conn, error) {
		if proxy != "socks5://127.0.0.1:1080" {
			return nil, errors.New("proxy was not preserved")
		}
		switch remote {
		case "1.1.1.1:53":
			dnsDials.Add(1)
			return nil, errors.New("first DNS server unavailable")
		case "8.8.8.8:53":
			dnsDials.Add(1)
			return (&net.Dialer{}).DialContext(context.Background(), "tcp", dnsAddress)
		default:
			return nil, fmt.Errorf("unexpected proxy DNS destination %q", remote)
		}
	})
	transport, err := New(Config{
		ProxyURL:       "socks5://127.0.0.1:1080",
		ResolveContext: resolver,
		DialContext: func(_ context.Context, proxy, remote string, _ time.Duration) (net.Conn, error) {
			if proxy != "socks5://127.0.0.1:1080" {
				return nil, errors.New("proxy was not preserved")
			}
			switch remote {
			case "192.0.2.44:4500":
				ikeRemote = remote
				return ikeConnection, nil
			default:
				return nil, fmt.Errorf("unexpected proxy IKE destination %q", remote)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, exchangeErr := transport.ExchangeIKE(context.Background(), testIKERequest(0))
		result <- exchangeErr
	}()
	select {
	case <-ikeConnection.outbound:
	case exchangeErr := <-result:
		t.Fatalf("exchange failed before IKE dial: %v", exchangeErr)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for resolved IKE datagram")
	}
	ikeConnection.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if dnsDials.Load() == 0 || ikeRemote != "192.0.2.44:4500" {
		t.Fatalf("DNS dials=%d IKE remote=%q", dnsDials.Load(), ikeRemote)
	}
}

func TestTransportReportsLocalResolutionFailureWithoutProxy(t *testing.T) {
	transport, err := New(Config{
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, errors.New("local DNS unavailable")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	_, err = transport.ExchangeIKE(context.Background(), testIKERequest(0))
	if err == nil || !strings.Contains(err.Error(), "resolve ePDG hostname") {
		t.Fatalf("exchange error=%v, want local resolution failure", err)
	}
}

func TestUsableAddressesRejectsPoisonedLoopbackAndDeduplicates(t *testing.T) {
	addresses := usableAddresses([]netip.Addr{
		netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback(),
		netip.MustParseAddr("192.0.2.44"), netip.MustParseAddr("::ffff:192.0.2.44"),
	})
	if len(addresses) != 1 || addresses[0] != netip.MustParseAddr("192.0.2.44") {
		t.Fatalf("usable addresses=%v", addresses)
	}
}

func TestTransportReportsAllUnreachableCandidates(t *testing.T) {
	transport, err := New(Config{
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
		},
		DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
			return nil, errors.New("unreachable")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	_, err = transport.ExchangeIKE(context.Background(), testIKERequest(0))
	if !errors.Is(err, ErrNoEndpoint) {
		t.Fatalf("exchange error=%v, want ErrNoEndpoint", err)
	}
}

func TestTransportRotatesCandidatesAcrossSeparateAttempts(t *testing.T) {
	var dialed []string
	transport, err := New(Config{
		CandidateOffset: 1,
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
		},
		DialContext: func(_ context.Context, _, remote string, _ time.Duration) (net.Conn, error) {
			dialed = append(dialed, remote)
			return nil, errors.New("unreachable")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("epdg.example:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	_, _ = transport.ExchangeIKE(context.Background(), testIKERequest(0))
	want := []string{"192.0.2.11:4500", "192.0.2.10:4500"}
	if len(dialed) != len(want) || dialed[0] != want[0] || dialed[1] != want[1] {
		t.Fatalf("dialed=%v, want rotated order %v", dialed, want)
	}
}

func TestTransportCloseUnblocksRead(t *testing.T) {
	connection := newDatagramConn()
	transport, err := New(Config{DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
		return connection, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, readErr := transport.ReadESPPacket(context.Background())
		result <- readErr
	}()
	if err := transport.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("read error=%v, want ErrClosed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("read did not unblock after close")
	}
}

func TestTransportQueueOverflowFailsClosed(t *testing.T) {
	connection := newDatagramConn()
	transport, err := New(Config{
		QueueCapacity: 1,
		DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
			return connection, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := transport.SendNATTKeepalive(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = receiveDatagram(t, connection.outbound)
	connection.inbound <- append([]byte{0, 0, 0, 0}, []byte("first-ike")...)
	connection.inbound <- append([]byte{0, 0, 0, 0}, []byte("second-ike")...)
	select {
	case <-transport.done:
		if !errors.Is(transport.err(), ErrQueueOverflow) {
			t.Fatalf("transport error=%v, want queue overflow", transport.err())
		}
	case <-time.After(time.Second):
		t.Fatal("queue overflow did not fail the transport")
	}
}

func TestTransportDropsESPOverflowWithoutClosing(t *testing.T) {
	connection := newDatagramConn()
	transport, err := New(Config{
		QueueCapacity: 1,
		DialContext: func(context.Context, string, string, time.Duration) (net.Conn, error) {
			return connection, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := transport.SendNATTKeepalive(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = receiveDatagram(t, connection.outbound)
	first := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	connection.inbound <- first
	connection.inbound <- []byte{9, 10, 11, 12, 13, 14, 15, 16}
	connection.inbound <- []byte{17, 18, 19, 20, 21, 22, 23, 24}
	deadline := time.Now().Add(time.Second)
	for connection.readCount.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if connection.readCount.Load() < 3 {
		t.Fatal("transport did not consume overflow packets")
	}
	got, err := transport.ReadESPPacket(context.Background())
	if err != nil || !bytes.Equal(got, first) {
		t.Fatalf("queued ESP=%x err=%v", got, err)
	}
	select {
	case <-transport.done:
		t.Fatalf("ESP overflow closed transport: %v", transport.err())
	default:
	}
	if err := transport.SendNATTKeepalive(context.Background()); err != nil {
		t.Fatalf("transport unusable after ESP overflow: %v", err)
	}
}

func TestTransportRejectsInvalidConfigurationAndBinding(t *testing.T) {
	for _, proxy := range []string{
		"http://127.0.0.1:1080", "socks5://127.0.0.1", "socks5://user@127.0.0.1:1080",
		"socks5://127.0.0.1:0", "socks5://127.0.0.1:1080/path",
	} {
		if _, err := New(Config{ProxyURL: proxy}); err == nil {
			t.Fatalf("invalid proxy %q was accepted", proxy)
		}
	}
	transport, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("missing-port", time.Second); err == nil {
		t.Fatal("remote without port was accepted")
	}
	if err := transport.Bind("192.0.2.10:4500", time.Second); err != nil {
		t.Fatal(err)
	}
	if err := transport.Bind("192.0.2.11:4500", time.Second); err == nil {
		t.Fatal("second remote endpoint was accepted")
	}
}

func receiveDatagram(t *testing.T, packets <-chan []byte) []byte {
	t.Helper()
	select {
	case packet := <-packets:
		return packet
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for datagram")
		return nil
	}
}

type datagramConn struct {
	inbound, outbound chan []byte
	closed            chan struct{}
	closeOnce         sync.Once
	closeCount        atomic.Int32
	readCount         atomic.Int32
}

func newDatagramConn() *datagramConn {
	return &datagramConn{
		inbound: make(chan []byte, 8), outbound: make(chan []byte, 8), closed: make(chan struct{}),
	}
}

func (connection *datagramConn) Read(buffer []byte) (int, error) {
	select {
	case packet := <-connection.inbound:
		connection.readCount.Add(1)
		return copy(buffer, packet), nil
	case <-connection.closed:
		return 0, net.ErrClosed
	}
}

func (connection *datagramConn) Write(packet []byte) (int, error) {
	copyPacket := append([]byte(nil), packet...)
	select {
	case connection.outbound <- copyPacket:
		return len(packet), nil
	case <-connection.closed:
		return 0, net.ErrClosed
	}
}

func (connection *datagramConn) Close() error {
	connection.closeOnce.Do(func() {
		connection.closeCount.Add(1)
		close(connection.closed)
	})
	return nil
}

func (connection *datagramConn) LocalAddr() net.Addr              { return staticAddr("local") }
func (connection *datagramConn) RemoteAddr() net.Addr             { return staticAddr("remote") }
func (connection *datagramConn) SetDeadline(time.Time) error      { return nil }
func (connection *datagramConn) SetReadDeadline(time.Time) error  { return nil }
func (connection *datagramConn) SetWriteDeadline(time.Time) error { return nil }

type staticAddr string

func (address staticAddr) Network() string { return "udp" }
func (address staticAddr) String() string  { return string(address) }

func startTCPDNSAnswerServer(t *testing.T, address netip.Addr) (string, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	serverErrors := make(chan error, 1)
	go func() {
		defer close(done)
		for {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go serveTCPDNSConnection(connection, address, serverErrors)
		}
	}()
	return listener.Addr().String(), func() {
		_ = listener.Close()
		<-done
		select {
		case serverErr := <-serverErrors:
			t.Errorf("DNS test server: %v", serverErr)
		default:
		}
	}
}

func serveTCPDNSConnection(connection net.Conn, address netip.Addr, serverErrors chan<- error) {
	defer connection.Close()
	for {
		var size [2]byte
		if _, err := io.ReadFull(connection, size[:]); err != nil {
			return
		}
		buffer := make([]byte, int(binary.BigEndian.Uint16(size[:])))
		if _, err := io.ReadFull(connection, buffer); err != nil {
			return
		}
		var parser dnsmessage.Parser
		header, parseErr := parser.Start(buffer)
		if parseErr != nil {
			serverErrors <- parseErr
			return
		}
		question, parseErr := parser.Question()
		if parseErr != nil {
			serverErrors <- parseErr
			return
		}
		builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
			ID: header.ID, Response: true, RecursionDesired: header.RecursionDesired, RecursionAvailable: true,
		})
		if buildErr := builder.StartQuestions(); buildErr != nil {
			serverErrors <- buildErr
			return
		}
		if buildErr := builder.Question(question); buildErr != nil {
			serverErrors <- buildErr
			return
		}
		if buildErr := builder.StartAnswers(); buildErr != nil {
			serverErrors <- buildErr
			return
		}
		if question.Type == dnsmessage.TypeA && address.Is4() {
			if buildErr := builder.AResource(dnsmessage.ResourceHeader{
				Name: question.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 30,
			}, dnsmessage.AResource{A: address.As4()}); buildErr != nil {
				serverErrors <- buildErr
				return
			}
		}
		response, buildErr := builder.Finish()
		if buildErr != nil {
			serverErrors <- buildErr
			return
		}
		if len(response) > 65535 {
			serverErrors <- errors.New("DNS test response is too large")
			return
		}
		binary.BigEndian.PutUint16(size[:], uint16(len(response)))
		if _, writeErr := connection.Write(append(size[:], response...)); writeErr != nil {
			serverErrors <- writeErr
			return
		}
	}
}

type observedSOCKSDatagram struct {
	destination string
	payload     []byte
}

func startSOCKS5UDPServer(t *testing.T) (string, <-chan observedSOCKSDatagram, <-chan struct{}, func()) {
	t.Helper()
	tcpListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	udpListener, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		_ = tcpListener.Close()
		t.Fatal(err)
	}
	observed := make(chan observedSOCKSDatagram, 1)
	tcpClosed := make(chan struct{})
	serverErrors := make(chan error, 2)
	go func() {
		connection, acceptErr := tcpListener.Accept()
		if acceptErr != nil {
			return
		}
		defer connection.Close()
		greeting := make([]byte, 3)
		if _, err := io.ReadFull(connection, greeting); err != nil {
			serverErrors <- err
			return
		}
		if !bytes.Equal(greeting, []byte{5, 1, 0}) {
			serverErrors <- errors.New("unexpected SOCKS greeting")
			return
		}
		if _, err := connection.Write([]byte{5, 0}); err != nil {
			serverErrors <- err
			return
		}
		request := make([]byte, 10)
		if _, err := io.ReadFull(connection, request); err != nil {
			serverErrors <- err
			return
		}
		if request[0] != 5 || request[1] != 3 || request[3] != 1 {
			serverErrors <- errors.New("unexpected SOCKS UDP ASSOCIATE request")
			return
		}
		relay := udpListener.LocalAddr().(*net.UDPAddr)
		reply := []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}
		binary.BigEndian.PutUint16(reply[8:], uint16(relay.Port))
		if _, err := connection.Write(reply); err != nil {
			serverErrors <- err
			return
		}
		var one [1]byte
		_, _ = connection.Read(one[:])
		close(tcpClosed)
	}()
	go func() {
		buffer := make([]byte, 2048)
		n, client, readErr := udpListener.ReadFromUDP(buffer)
		if readErr != nil {
			return
		}
		datagram, err := socks5.NewDatagramFromBytes(buffer[:n])
		if err != nil || datagram.Frag != 0 {
			serverErrors <- errors.New("unexpected SOCKS UDP datagram")
			return
		}
		observed <- observedSOCKSDatagram{
			destination: datagram.Address(), payload: append([]byte(nil), datagram.Data...),
		}
		response := socks5.NewDatagram(datagram.Atyp, datagram.DstAddr, datagram.DstPort, []byte("proxy-response")).Bytes()
		if _, err := udpListener.WriteToUDP(response, client); err != nil {
			serverErrors <- err
		}
	}()
	shutdown := func() {
		_ = tcpListener.Close()
		_ = udpListener.Close()
		select {
		case err := <-serverErrors:
			t.Errorf("SOCKS test server: %v", err)
		default:
		}
	}
	return tcpListener.Addr().String(), observed, tcpClosed, shutdown
}

func TestAlternate3GPPHostnameTwoDigitFallback(t *testing.T) {
	if got := alternate3GPPHostname("epdg.epc.mnc010.mcc234.pub.3gppnetwork.org"); got != "epdg.epc.mnc10.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("unexpected 2-digit MNC fallback: %q", got)
	}
	if got := alternate3GPPHostname("epdg.epc.mnc10.mcc234.pub.3gppnetwork.org"); got != "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("unexpected 3-digit MNC reverse fallback: %q", got)
	}
	var queried []string
	tr, err := New(Config{
		ResolveContext: func(_ context.Context, _, host string) ([]netip.Addr, error) {
			queried = append(queried, host)
			if host == "epdg.epc.mnc10.mcc234.pub.3gppnetwork.org" {
				return []netip.Addr{netip.MustParseAddr("193.113.200.10")}, nil
			}
			return nil, errors.New("nxdomain")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close(context.Background()) }()
	if err := tr.Bind("epdg.epc.mnc010.mcc234.pub.3gppnetwork.org:500", time.Second); err != nil {
		t.Fatal(err)
	}
	got, _, err := tr.candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "193.113.200.10:500" {
		t.Fatalf("candidates = %v, want [193.113.200.10:500]", got)
	}
	if len(queried) != 2 || queried[0] != "epdg.epc.mnc010.mcc234.pub.3gppnetwork.org" || queried[1] != "epdg.epc.mnc10.mcc234.pub.3gppnetwork.org" {
		t.Fatalf("unexpected lookup sequence: %v", queried)
	}
}

func TestProxyIsolatedEDNS0ECSGeoDNSFallback(t *testing.T) {
	ecsServerAddr, observedECS, shutdownDNS := startTCPDNSWithECSInspectionServer(t, netip.MustParseAddr("193.113.201.44"))
	defer shutdownDNS()

	var dialedProxy []string
	var dialedRemote []string
	tr, err := New(Config{
		ProxyURL: "socks5://127.0.0.1:1080",
		ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
			return nil, errors.New("standard DNS returned NXDOMAIN")
		},
		DialDNSContext: func(ctx context.Context, proxyURL, remote string, timeout time.Duration) (net.Conn, error) {
			dialedProxy = append(dialedProxy, proxyURL)
			dialedRemote = append(dialedRemote, remote)
			return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", ecsServerAddr)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close(context.Background()) }()
	if err := tr.Bind("epdg.epc.mnc015.mcc234.pub.3gppnetwork.org:4500", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	got, _, err := tr.candidates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "193.113.201.44:4500" {
		t.Fatalf("candidates = %v, want [193.113.201.44:4500]", got)
	}
	if len(dialedProxy) == 0 || dialedProxy[0] != "socks5://127.0.0.1:1080" {
		t.Fatalf("expected ECS DNS query routed through SOCKS5 proxy, got %v / %v", dialedProxy, dialedRemote)
	}
	select {
	case opt := <-observedECS:
		// GB MCC 234 -> 212.183.0.0/16 => family=1 (00 01), src=16 (10), scope=0 (00), addr=212,183 (d4 b7).
		wantOpt := []byte{0x00, 0x01, 16, 0, 212, 183}
		if !bytes.Equal(opt, wantOpt) {
			t.Fatalf("ECS option = %x, want %x", opt, wantOpt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ECS Option 8 payload")
	}
}

func startTCPDNSWithECSInspectionServer(t *testing.T, answerIP netip.Addr) (string, <-chan []byte, func()) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ecsCh := make(chan []byte, 4)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var lenBuf [2]byte
				if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
					return
				}
				wire := make([]byte, int(binary.BigEndian.Uint16(lenBuf[:])))
				if _, err := io.ReadFull(c, wire); err != nil {
					return
				}
				var parser dnsmessage.Parser
				hdr, err := parser.Start(wire)
				if err != nil {
					return
				}
				q, err := parser.Question()
				if err != nil {
					return
				}
				_ = parser.SkipAllQuestions()
				_ = parser.SkipAllAnswers()
				_ = parser.SkipAllAuthorities()
				for {
					ah, err := parser.AdditionalHeader()
					if errors.Is(err, dnsmessage.ErrSectionDone) || err != nil {
						break
					}
					if ah.Type == dnsmessage.TypeOPT {
						opt, err := parser.OPTResource()
						if err == nil {
							for _, o := range opt.Options {
								if o.Code == edns0OptionClientSubnet {
									select {
									case ecsCh <- append([]byte(nil), o.Data...):
									default:
									}
								}
							}
						}
					} else {
						_ = parser.SkipAdditional()
					}
				}
				builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
					ID: hdr.ID, Response: true, RecursionDesired: hdr.RecursionDesired, RecursionAvailable: true,
				})
				_ = builder.StartQuestions()
				_ = builder.Question(q)
				_ = builder.StartAnswers()
				if q.Type == dnsmessage.TypeA && answerIP.Is4() {
					_ = builder.AResource(dnsmessage.ResourceHeader{
						Name: q.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60,
					}, dnsmessage.AResource{A: answerIP.As4()})
				}
				resp, _ := builder.Finish()
				binary.BigEndian.PutUint16(lenBuf[:], uint16(len(resp)))
				_, _ = c.Write(append(lenBuf[:], resp...))
			}(conn)
		}
	}()
	return listener.Addr().String(), ecsCh, func() {
		_ = listener.Close()
		<-done
	}
}

func receiveSOCKSDatagram(t *testing.T, channel <-chan observedSOCKSDatagram) observedSOCKSDatagram {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SOCKS datagram")
		return observedSOCKSDatagram{}
	}
}

func testPreSAInitNotify(notifyType uint16) []byte {
	return testPreSAInitNotifyCustom(notifyType, 0, 0, false)
}

func testPreSAInitNotifyCustom(notifyType uint16, messageID uint32, responderSPI uint64, withSA bool) []byte {
	hdr := ikev2.Header{
		InitiatorSPI: 0x1122334455667788,
		ResponderSPI: responderSPI,
		Version:      0x20,
		ExchangeType: ikev2.ExchangeIKE_SA_INIT,
		Flags:        ikev2.FlagResponse,
		MessageID:    messageID,
	}
	payloads := make([]ikev2.Payload, 0, 2)
	if withSA {
		payloads = append(payloads, ikev2.Payload{Type: ikev2.PayloadSA, Body: []byte{0, 0, 0, 8, 1, 1, 0, 0}})
	}
	payloads = append(payloads, ikev2.NotifyWithZeroSPI(notifyType, nil))
	packet, err := (ikev2.Message{
		Header:   hdr,
		Payloads: payloads,
	}).MarshalBinary()
	if err != nil {
		panic(err)
	}
	return packet
}

func testIKEInitRequestWithMessageID(messageID uint32) []byte {
	packet, err := (ikev2.Header{
		InitiatorSPI: 0x1122334455667788,
		ResponderSPI: 0,
		Version:      0x20,
		ExchangeType: ikev2.ExchangeIKE_SA_INIT,
		Flags:        ikev2.FlagInitiator,
		MessageID:    messageID,
	}).MarshalBinary()
	if err != nil {
		panic(err)
	}
	return packet
}

func TestTransportFailsOverOnPreSAPrivateNotifyRejection(t *testing.T) {
	failoverCases := []struct {
		name       string
		notifyType uint16
	}{
		{name: "fails_over_from_private_notify_8195_to_healthy_candidate", notifyType: 8195},
		{name: "fails_over_from_no_additional_sas_35_to_healthy_candidate", notifyType: ikev2.NotifyNoAdditionalSAs},
		{name: "fails_over_from_internal_address_failure_36_to_healthy_candidate", notifyType: ikev2.NotifyInternalAddressFailure},
	}
	for _, tc := range failoverCases {
		t.Run(tc.name, func(t *testing.T) {
			conn1 := newDatagramConn()
			conn2 := newDatagramConn()
			var dialMu sync.Mutex
			var dialed []string
			transport, err := New(Config{
				ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
				},
				DialContext: func(_ context.Context, _, remote string, _ time.Duration) (net.Conn, error) {
					dialMu.Lock()
					dialed = append(dialed, remote)
					dialMu.Unlock()
					switch remote {
					case "192.0.2.10:4500":
						return conn1, nil
					case "192.0.2.11:4500":
						return conn2, nil
					default:
						return nil, fmt.Errorf("unexpected remote %s", remote)
					}
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = transport.Close(context.Background()) }()
			if err := transport.Bind("epdg.example:4500", 2*time.Second); err != nil {
				t.Fatal(err)
			}

			go func() {
				_ = receiveDatagram(t, conn1.outbound)
				conn1.inbound <- append([]byte{0, 0, 0, 0}, testPreSAInitNotify(tc.notifyType)...)
			}()
			go func() {
				_ = receiveDatagram(t, conn2.outbound)
				conn2.inbound <- append([]byte{0, 0, 0, 0}, testIKEResponse(0)...)
			}()

			resp, err := transport.ExchangeIKE(context.Background(), testIKERequest(0))
			if err != nil {
				t.Fatalf("ExchangeIKE() error = %v", err)
			}
			if !bytes.Equal(resp, testIKEResponse(0)) {
				t.Fatalf("response = %x, want healthy candidate IKE_SA_INIT response", resp)
			}
			if got := transport.SelectedRemote(); got != "192.0.2.11:4500" {
				t.Fatalf("SelectedRemote() = %q, want 192.0.2.11:4500", got)
			}
			if conn1.closeCount.Load() != 1 {
				t.Fatalf("rejected candidate conn closeCount = %d, want 1", conn1.closeCount.Load())
			}
			dialMu.Lock()
			gotDialed := append([]string(nil), dialed...)
			dialMu.Unlock()
			if len(gotDialed) != 2 || gotDialed[0] != "192.0.2.10:4500" || gotDialed[1] != "192.0.2.11:4500" {
				t.Fatalf("dialed = %v, want [192.0.2.10:4500 192.0.2.11:4500]", gotDialed)
			}
		})
	}

	t.Run("all_candidates_reject_preserves_typed_init_notify_error", func(t *testing.T) {
		conn1 := newDatagramConn()
		conn2 := newDatagramConn()
		transport, err := New(Config{
			ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
			},
			DialContext: func(_ context.Context, _, remote string, _ time.Duration) (net.Conn, error) {
				if remote == "192.0.2.10:4500" {
					return conn1, nil
				}
				return conn2, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = transport.Close(context.Background()) }()
		if err := transport.Bind("epdg.example:4500", 2*time.Second); err != nil {
			t.Fatal(err)
		}

		go func() {
			_ = receiveDatagram(t, conn1.outbound)
			conn1.inbound <- append([]byte{0, 0, 0, 0}, testPreSAInitNotify(8195)...)
		}()
		go func() {
			_ = receiveDatagram(t, conn2.outbound)
			conn2.inbound <- append([]byte{0, 0, 0, 0}, testPreSAInitNotify(8195)...)
		}()

		_, err = transport.ExchangeIKE(context.Background(), testIKERequest(0))
		if err == nil {
			t.Fatal("ExchangeIKE() unexpectedly succeeded when all candidates returned notify 8195")
		}
		if !errors.Is(err, ikev2.ErrInvalidInitResponse) || !errors.Is(err, ikev2.ErrIKEv2NotifyError) {
			t.Fatalf("ExchangeIKE() err = %v, want wrapped ErrInvalidInitResponse and ErrIKEv2NotifyError", err)
		}
		if !strings.Contains(err.Error(), "notify 8195") {
			t.Fatalf("ExchangeIKE() err = %q, want notify 8195 detail", err.Error())
		}
	})

	pinnedCases := []struct {
		name      string
		messageID uint32
		packet    []byte
	}{
		{
			name:      "cookie_stays_pinned",
			messageID: 0,
			packet:    testPreSAInitNotifyCustom(ikev2.NotifyCookie, 0, 0, false),
		},
		{
			name:      "no_proposal_chosen_stays_pinned_for_legacy_dh_fallback",
			messageID: 0,
			packet:    testPreSAInitNotifyCustom(ikev2.NotifyNoProposalChosen, 0, 0, false),
		},
		{
			name:      "invalid_ke_payload_stays_pinned",
			messageID: 0,
			packet:    testPreSAInitNotifyCustom(ikev2.NotifyInvalidKEPayload, 0, 0, false),
		},
		{
			name:      "authentication_failed_stays_pinned",
			messageID: 0,
			packet:    testPreSAInitNotifyCustom(ikev2.NotifyAuthenticationFailed, 0, 0, false),
		},
		{
			name:      "nonzero_message_id_never_fails_over",
			messageID: 1,
			packet:    testPreSAInitNotifyCustom(8195, 1, 0, false),
		},
		{
			name:      "nonzero_responder_spi_never_fails_over",
			messageID: 0,
			packet:    testPreSAInitNotifyCustom(8195, 0, 0x1122334455667788, false),
		},
		{
			name:      "sa_payload_present_never_fails_over",
			messageID: 0,
			packet:    testPreSAInitNotifyCustom(8195, 0, 0, true),
		},
	}
	for _, tc := range pinnedCases {
		t.Run(tc.name, func(t *testing.T) {
			conn1 := newDatagramConn()
			conn2 := newDatagramConn()
			var dials atomic.Int32
			transport, err := New(Config{
				ResolveContext: func(context.Context, string, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")}, nil
				},
				DialContext: func(_ context.Context, _, remote string, _ time.Duration) (net.Conn, error) {
					dials.Add(1)
					if remote == "192.0.2.10:4500" {
						return conn1, nil
					}
					return conn2, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = transport.Close(context.Background()) }()
			if err := transport.Bind("epdg.example:4500", 2*time.Second); err != nil {
				t.Fatal(err)
			}

			go func() {
				_ = receiveDatagram(t, conn1.outbound)
				conn1.inbound <- append([]byte{0, 0, 0, 0}, tc.packet...)
			}()

			resp, err := transport.ExchangeIKE(context.Background(), testIKEInitRequestWithMessageID(tc.messageID))
			if err != nil {
				t.Fatalf("ExchangeIKE() error = %v", err)
			}
			if !bytes.Equal(resp, tc.packet) {
				t.Fatalf("response = %x, want pinned response %x", resp, tc.packet)
			}
			if dials.Load() != 1 {
				t.Fatalf("dial count = %d, want 1 (must stay pinned to first candidate)", dials.Load())
			}
			if got := transport.SelectedRemote(); got != "192.0.2.10:4500" {
				t.Fatalf("SelectedRemote() = %q, want 192.0.2.10:4500", got)
			}
			select {
			case pkt := <-conn2.outbound:
				t.Fatalf("candidate 2 unexpectedly received packet: %x", pkt)
			default:
			}
		})
	}
}
