package netguard

import (
	"context"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIsPublicIPRejectsSpecialUseAndIPv4Mapped(t *testing.T) {
	cases := []struct {
		ip     string
		public bool
	}{
		{"", false},
		{"0.0.0.0", false},
		{"10.0.0.1", false},
		{"100.64.0.1", false},
		{"127.0.0.1", false},
		{"169.254.169.254", false},
		{"172.16.0.1", false},
		{"192.0.0.1", false},
		{"192.0.2.1", false},
		{"192.88.99.1", false},
		{"192.168.1.1", false},
		{"198.18.0.1", false},
		{"198.51.100.1", false},
		{"203.0.113.1", false},
		{"224.0.0.1", false},
		{"240.0.0.1", false},
		{"::", false},
		{"::1", false},
		{"::ffff:127.0.0.1", false},
		{"::ffff:169.254.169.254", false},
		{"::ffff:10.0.0.1", false},
		{"fc00::1", false},
		{"fe80::1", false},
		{"ff02::1", false},
		{"64:ff9b::10.0.0.1", false},
		{"64:ff9b:1::1", false},
		{"100::1", false},
		{"2001::1", false},
		{"2001:db8::1", false},
		{"2002::1", false},
		{"8.8.8.8", true},
		{"1.1.1.1", true},
		{"2606:4700:4700::1111", true},
		{"::ffff:8.8.8.8", true},
	}
	for _, tc := range cases {
		var ip net.IP
		if tc.ip != "" {
			ip = net.ParseIP(tc.ip)
		}
		if got := IsPublicIP(ip); got != tc.public {
			t.Fatalf("IsPublicIP(%q) = %t, want %t", tc.ip, got, tc.public)
		}
	}
}

func TestValidatePublicURL(t *testing.T) {
	valid := []string{
		"https://notify.example.com",
		"https://notify.example.com:8443/path",
		"https://8.8.8.8/callback",
		"https://[2606:4700:4700::1111]:8443",
	}
	for _, raw := range valid {
		if _, err := ValidatePublicURL(raw); err != nil {
			t.Fatalf("ValidatePublicURL(%q) unexpected err: %v", raw, err)
		}
	}

	invalid := []string{
		"",
		"http://notify.example.com",
		"https://user@example.com",
		"https://user:pass@notify.example.com",
		"https://localhost",
		"https://localhost.",
		"https://LOCALHOST.",
		"https://sub.localhost",
		"https://foo.localhost.",
		"https://127.0.0.1",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1",
		"https://[::1]",
		"https://[::ffff:127.0.0.1]",
		"https://[::ffff:7f00:1]",
		"https://[::ffff:169.254.169.254]",
		"https://[fe80::1%25eth0]",
		"https://notify.example.com:99999",
	}
	for _, raw := range invalid {
		if _, err := ValidatePublicURL(raw); err == nil {
			t.Fatalf("ValidatePublicURL(%q) unexpectedly succeeded", raw)
		}
	}
}

func TestPublicDialerRejectsDNSRebindingAndPrivateIPs(t *testing.T) {
	// Spin up an in-process UDP DNS stub returning configurable A records.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()

	var mu sync.Mutex
	answers := map[string][][4]byte{
		"rebind.example.com": {{127, 0, 0, 1}},
		"mixed.example.com":  {{8, 8, 8, 8}, {10, 0, 0, 1}},
		"meta.example.com":   {{169, 254, 169, 254}},
	}
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, readErr := pc.ReadFrom(buf)
			if readErr != nil {
				return
			}
			if n < 12 {
				continue
			}
			qname, qend := parseDNSName(buf[:n], 12)
			if qend+4 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(buf[qend : qend+2])
			mu.Lock()
			ips := answers[strings.TrimSuffix(strings.ToLower(qname), ".")]
			mu.Unlock()

			resp := make([]byte, 0, 128)
			resp = append(resp, buf[0], buf[1], 0x81, 0x80)
			resp = append(resp, buf[4], buf[5]) // qdcount
			if qtype == 1 && len(ips) > 0 {
				var an [2]byte
				binary.BigEndian.PutUint16(an[:], uint16(len(ips)))
				resp = append(resp, an[0], an[1], 0, 0, 0, 0)
			} else {
				resp = append(resp, 0, 0, 0, 0, 0, 0)
			}
			resp = append(resp, buf[12:qend+4]...)
			if qtype == 1 {
				for _, ip := range ips {
					resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 10, 0, 4)
					resp = append(resp, ip[:]...)
				}
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "udp", pc.LocalAddr().String())
		},
	}
	dial := PublicDialer(2*time.Second, resolver)

	for _, target := range []string{
		"127.0.0.1:443",
		"169.254.169.254:443",
		"10.0.0.1:443",
		"[::1]:443",
		"[::ffff:127.0.0.1]:443",
		"[fe80::1%eth0]:443",
		"[2606:4700:4700::1111%eth0]:443",
		"localhost:443",
		"sub.localhost:443",
		"rebind.example.com:443",
		"mixed.example.com:443",
		"meta.example.com:443",
	} {
		if _, err := dial(context.Background(), "tcp", target); err == nil {
			t.Fatalf("PublicDialer(%q) unexpectedly succeeded", target)
		}
	}
	if _, err := dial(context.Background(), "udp", "8.8.8.8:53"); err == nil {
		t.Fatal("PublicDialer accepted non-tcp network")
	}
}

func parseDNSName(msg []byte, offset int) (string, int) {
	var labels []string
	for offset < len(msg) {
		l := int(msg[offset])
		offset++
		if l == 0 {
			break
		}
		if offset+l > len(msg) {
			return "", len(msg)
		}
		labels = append(labels, string(msg[offset:offset+l]))
		offset += l
	}
	return strings.Join(labels, "."), offset
}
