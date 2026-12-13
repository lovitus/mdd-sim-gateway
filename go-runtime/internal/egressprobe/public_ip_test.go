package egressprobe

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLookupPublicIPRejectsNonLoopbackOrDirectProxies(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, badProxy := range []string{
		"",
		"http://127.0.0.1:1080",
		"socks5://192.0.2.10:1080",
		"socks5://example.com:1080",
		"socks5://user:pass@127.0.0.1:1080",
	} {
		if _, err := LookupPublicIP(ctx, badProxy); err == nil {
			t.Fatalf("expected error for %q", badProxy)
		}
	}
}

func TestLookupPublicIPRoutesStrictlyThroughLoopbackSOCKS5(t *testing.T) {
	targetServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ip":"198.51.100.42","country":"gb","region":"England","city":"London","org":"AS64500 Example"}`)
	}))
	defer targetServer.Close()

	targetURL, err := url.Parse(targetServer.URL)
	if err != nil {
		t.Fatal(err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	routedViaSOCKS5 := make(chan string, 1)
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		// Minimal RFC 1928 no-auth SOCKS5 handshake + domain/IPv4 CONNECT forwarder.
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(conn, hdr); err != nil || hdr[0] != 0x05 {
			return
		}
		methods := make([]byte, int(hdr[1]))
		if _, err := io.ReadFull(conn, methods); err != nil {
			return
		}
		_, _ = conn.Write([]byte{0x05, 0x00})

		req := make([]byte, 4)
		if _, err := io.ReadFull(conn, req); err != nil || req[0] != 0x05 || req[1] != 0x01 {
			return
		}
		var destHost string
		switch req[3] {
		case 0x01:
			ip := make([]byte, 4)
			if _, err := io.ReadFull(conn, ip); err != nil {
				return
			}
			destHost = net.IP(ip).String()
		case 0x03:
			ln := make([]byte, 1)
			if _, err := io.ReadFull(conn, ln); err != nil {
				return
			}
			dom := make([]byte, int(ln[0]))
			if _, err := io.ReadFull(conn, dom); err != nil {
				return
			}
			destHost = string(dom)
		default:
			return
		}
		portBuf := make([]byte, 2)
		if _, err := io.ReadFull(conn, portBuf); err != nil {
			return
		}
		destPort := binary.BigEndian.Uint16(portBuf)
		dest := net.JoinHostPort(destHost, strconv.Itoa(int(destPort)))
		routedViaSOCKS5 <- dest

		upstream, err := net.DialTimeout("tcp", targetURL.Host, time.Second)
		if err != nil {
			return
		}
		defer upstream.Close()
		_, _ = conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
		go io.Copy(upstream, conn)
		_, _ = io.Copy(conn, upstream)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	info, err := lookupPublicIP(ctx, "socks5://"+listener.Addr().String(), targetServer.URL+"/json", nil)
	if err != nil {
		t.Fatalf("lookupPublicIP failed: %v", err)
	}
	select {
	case dest := <-routedViaSOCKS5:
		if !strings.HasSuffix(dest, ":"+targetURL.Port()) {
			t.Fatalf("unexpected SOCKS5 CONNECT target %q", dest)
		}
	default:
		t.Fatal("request bypassed SOCKS5 relay")
	}
	if info.IP != "198.51.100.42" || info.CountryCode != "GB" || info.City != "London" {
		t.Fatalf("unexpected public IP info: %+v", info)
	}
}
