package clientproxy

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	boxadapter "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-shadowsocks/shadowaead"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/uot"
)

func TestValidateAndGenerateIMEITable(t *testing.T) {
	cases := []struct {
		name    string
		imei    string
		wantErr bool
	}{
		{"empty_rejected", "", true},
		{"preset_default", PresetDefaultIMEI, false},
		{"valid_luhn_1", "358240051111110", false},
		{"valid_luhn_2", "490154203237518", false},
		{"bad_checksum", "358240051111111", true},
		{"too_short", "35824005111111", true},
		{"too_long", "3582400511111100", true},
		{"non_digit", "35824005111111a", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateIMEI(tc.imei)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateIMEI(%q) err=%v, wantErr=%v", tc.imei, err, tc.wantErr)
			}
		})
	}

	for i := 0; i < 16; i++ {
		gen, err := GenerateValidIMEI()
		if err != nil {
			t.Fatalf("GenerateValidIMEI: %v", err)
		}
		if len(gen) != 15 {
			t.Fatalf("expected 15 digits, got %q", gen)
		}
		if err := ValidateIMEI(gen); err != nil {
			t.Fatalf("generated invalid IMEI %q: %v", gen, err)
		}
	}
}

func TestPoolConfigResolveForCardAndFailClosedTable(t *testing.T) {
	ssNode := Profile{
		ID:    "uk-ss",
		Name:  "UK London SS",
		Type:  ProfileTypeNode,
		Value: "ss://Y2hhY2hhMjAtaWV0Zi1wb2x5MTMwNTpzZWNyZXQ=@203.0.113.10:8388#UK%20SS",
	}
	socksNode := Profile{
		ID:     "uk-socks",
		Name:   "UK SOCKS5",
		Type:   ProfileTypeSOCKS5,
		Server: "203.0.113.11",
		Port:   1080,
	}

	cfg := PoolConfig{
		Version:        1,
		DefaultIMEI:    "490154203237518",
		DefaultProxyID: "uk-ss",
		Profiles:       []Profile{ssNode, socksNode},
		CardBindings: map[string]CardBinding{
			"8944300000000000001": {
				CardID:  "8944300000000000001",
				IMEI:    "358240051111110",
				ProxyID: "uk-socks",
			},
			"8944300000000000002": {
				CardID:  "8944300000000000002",
				ProxyID: "deleted-profile",
			},
			"8944300000000000003": {
				CardID:  "8944300000000000003",
				IMEI:    "358240051111110",
				ProxyID: ModeDirect,
			},
		},
	}

	// 0. Fresh DefaultPoolConfig always resolves PresetDefaultIMEI + ModeDirect, and RemoveCardBinding("") restores it.
	fresh := DefaultPoolConfig()
	if defIMEI, defPID, defProf, err := fresh.ResolveForCard("8944000000000000000", ""); err != nil || defIMEI != PresetDefaultIMEI || defPID != ModeDirect || defProf != nil {
		t.Fatalf("fresh default resolution mismatch: imei=%q pid=%q prof=%v err=%v", defIMEI, defPID, defProf, err)
	}
	if err := fresh.SaveBinding("", "490154203237518", ModeDirect); err != nil {
		t.Fatalf("SaveBinding(custom default): %v", err)
	}
	if !fresh.RemoveCardBinding("") {
		t.Fatal("expected RemoveCardBinding(\"\") to report change when resetting custom DefaultIMEI")
	}
	if defIMEI, defPID, _, err := fresh.ResolveForCard("8944000000000000000", ""); err != nil || defIMEI != PresetDefaultIMEI || defPID != ModeDirect {
		t.Fatalf("reset default resolution mismatch: imei=%q pid=%q err=%v", defIMEI, defPID, err)
	}

	// 1. Unknown card falls back to DefaultIMEI + DefaultProxyID ("uk-ss").
	imei, pid, prof, err := cfg.ResolveForCard("8901999999999999999", "")
	if err != nil || imei != "490154203237518" || pid != "uk-ss" || prof == nil || prof.ID != "uk-ss" {
		t.Fatalf("default fallback resolution mismatch: imei=%q pid=%q prof=%v err=%v", imei, pid, prof, err)
	}

	// 2. Card 1 resolves strictly by ICCID ("uk-socks") + its custom registration IMEI.
	imei, pid, prof, err = cfg.ResolveForCard("8944300000000000001", "")
	if err != nil || imei != "358240051111110" || pid != "uk-socks" || prof == nil || prof.ID != "uk-socks" {
		t.Fatalf("ICCID proxy binding resolution mismatch: imei=%q pid=%q prof=%v err=%v", imei, pid, prof, err)
	}

	// 3. Explicit per-ICCID Direct overrides non-direct DefaultProxyID even with shared IMEI.
	imei, pid, prof, err = cfg.ResolveForCard("8944300000000000003", "")
	if err != nil || imei != "358240051111110" || pid != ModeDirect || prof != nil {
		t.Fatalf("explicit per-ICCID Direct override mismatch: imei=%q pid=%q prof=%v err=%v", imei, pid, prof, err)
	}

	// 4. Deleted/missing bound profile fails closed instead of leaking direct.
	_, _, prof, err = cfg.ResolveForCard("8944300000000000002", "")
	if !errors.Is(err, ErrProfileNotFound) || prof != nil {
		t.Fatalf("expected fail-closed ErrProfileNotFound, got prof=%v err=%v", prof, err)
	}

	// 5. Invalid explicit IMEI rejected cleanly.
	if _, _, _, err := cfg.ResolveForCard("8944300000000000001", "12345"); !errors.Is(err, ErrInvalidIMEI) {
		t.Fatalf("expected ErrInvalidIMEI, got %v", err)
	}

	// 6. Legacy v1 JSON containing imei_bindings migrates one-way onto matching card_bindings/default_proxy_id and drops imei_bindings on marshal.
	legacyJSON := `{"version":1,"default_imei":"490154203237518","default_proxy_id":"direct","profiles":[{"id":"uk-socks","name":"UK SOCKS5","type":"socks5","server":"203.0.113.11","port":1080}],"imei_bindings":{"358240051111110":"uk-socks","490154203237518":"uk-socks"},"card_bindings":{"8944300000000000009":{"card_id":"8944300000000000009","imei":"358240051111110","proxy_id":"direct"}}}`
	var migrated PoolConfig
	if err := json.Unmarshal([]byte(legacyJSON), &migrated); err != nil {
		t.Fatalf("legacy Unmarshal: %v", err)
	}
	if _, gotPID, gotProf, err := migrated.ResolveForCard("8944300000000000009", ""); err != nil || gotPID != "uk-socks" || gotProf == nil {
		t.Fatalf("legacy card migration mismatch: pid=%q prof=%v err=%v", gotPID, gotProf, err)
	}
	if _, gotDefPID, gotDefProf, err := migrated.ResolveForCard("8999999999999999999", ""); err != nil || gotDefPID != "uk-socks" || gotDefProf == nil {
		t.Fatalf("legacy default migration mismatch: pid=%q prof=%v err=%v", gotDefPID, gotDefProf, err)
	}
	remarshaled, err := json.Marshal(migrated)
	if err != nil {
		t.Fatalf("Marshal migrated: %v", err)
	}
	if strings.Contains(string(remarshaled), "imei_bindings") {
		t.Fatalf("migrated PoolConfig must not re-serialize legacy imei_bindings: %s", string(remarshaled))
	}
}

func TestProfileParseFormatsAndSecurityBoundariesTable(t *testing.T) {
	vmessJSON := base64.StdEncoding.EncodeToString([]byte(`{"v":"2","ps":"UK VMess","add":"203.0.113.20","port":"443","id":"11111111-2222-3333-4444-555555555555","aid":"0","scy":"auto","net":"ws","host":"cdn.example.com","path":"/ws","tls":"tls","sni":"cdn.example.com"}`))
	legacySS := base64.StdEncoding.EncodeToString([]byte("aes-128-gcm:my-secret@203.0.113.30:8388"))

	cases := []struct {
		name    string
		profile Profile
		wantOK  bool
	}{
		{
			name:    "socks5_form",
			profile: Profile{Type: ProfileTypeSOCKS5, Server: "198.51.100.5", Port: 1080, Username: "u", Password: "p"},
			wantOK:  true,
		},
		{
			name:    "socks5_uri",
			profile: Profile{Type: ProfileTypeNode, Value: "socks5://alice:secret@198.51.100.6:1080#UK-Socks"},
			wantOK:  true,
		},
		{
			name:    "ss_sip002",
			profile: Profile{Type: ProfileTypeNode, Value: "ss://Y2hhY2hhMjAtaWV0Zi1wb2x5MTMwNTp0ZXN0cGFzcw@198.51.100.7:8388#UK-SS"},
			wantOK:  true,
		},
		{
			name:    "ss_legacy_base64_with_uot",
			profile: Profile{Type: ProfileTypeNode, Value: "ss://" + legacySS + "?uot=1#UK-SS-UoT"},
			wantOK:  true,
		},
		{
			name:    "trojan_ws_tls",
			profile: Profile{Type: ProfileTypeNode, Value: "trojan://pass123@uk.example.com:443?sni=uk.example.com&type=ws&path=%2Ftr&host=uk.example.com#UK-Trojan"},
			wantOK:  true,
		},
		{
			name:    "vless_ws_tls",
			profile: Profile{Type: ProfileTypeNode, Value: "vless://11111111-2222-3333-4444-555555555555@uk.example.com:443?security=tls&sni=uk.example.com&type=ws&path=%2Fvless#UK-VLESS"},
			wantOK:  true,
		},
		{
			name:    "vmess_base64",
			profile: Profile{Type: ProfileTypeNode, Value: "vmess://" + vmessJSON},
			wantOK:  true,
		},
		{
			name:    "singbox_outbound_json",
			profile: Profile{Type: ProfileTypeNode, Value: `{"type":"shadowsocks","server":"198.51.100.8","server_port":8388,"method":"aes-128-gcm","password":"secret"}`},
			wantOK:  true,
		},
		{
			name:    "two_hop_chain",
			profile: Profile{Type: ProfileTypeNode, Value: "socks5://198.51.100.5:1080\nss://Y2hhY2hhMjAtaWV0Zi1wb2x5MTMwNTp0ZXN0cGFzcw@uk.example.com:8388"},
			wantOK:  true,
		},
		{
			name:    "reject_sip003_plugin_exec",
			profile: Profile{Type: ProfileTypeNode, Value: "ss://" + legacySS + "?plugin=v2ray-plugin"},
			wantOK:  false,
		},
		{
			name:    "reject_direct_outbound_json",
			profile: Profile{Type: ProfileTypeNode, Value: `{"type":"direct","server":"198.51.100.1","server_port":443}`},
			wantOK:  false,
		},
		{
			name:    "reject_unspecified_server_ip",
			profile: Profile{Type: ProfileTypeSOCKS5, Server: "0.0.0.0", Port: 1080},
			wantOK:  false,
		},
		{
			name:    "reject_more_than_4_hops",
			profile: Profile{Type: ProfileTypeNode, Value: strings.Repeat("socks5://198.51.100.5:1080\n", 5)},
			wantOK:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.profile.Validate()
			if (err == nil) != tc.wantOK {
				t.Fatalf("Validate() err=%v, wantOK=%v", err, tc.wantOK)
			}
			if tc.wantOK {
				summary := tc.profile.RedactedSummary()
				for _, secret := range []string{"secret", "testpass", "pass123", "11111111-2222"} {
					if strings.Contains(summary, secret) {
						t.Fatalf("RedactedSummary leaked secret %q in %q", secret, summary)
					}
				}
			}
		})
	}
}

func TestBridgeAndProbeEndToEndShadowsocksNativeAndUoT(t *testing.T) {
	dnsAddr, closeDNS := startLocalMockDNSServer(t)
	defer closeDNS()

	for _, useUoT := range []bool{false, true} {
		name := "native_udp"
		if useUoT {
			name = "uot_v2"
		}
		t.Run(name, func(t *testing.T) {
			ssAddr, tcpHits, udpHits, closeSS := startInProcessShadowsocksServer(t, "chacha20-ietf-poly1305", "ss-test-secret-2026", useUoT)
			defer closeSS()

			host, portStr, _ := net.SplitHostPort(ssAddr)
			creds := base64.RawURLEncoding.EncodeToString([]byte("chacha20-ietf-poly1305:ss-test-secret-2026"))
			uri := fmt.Sprintf("ss://%s@proxy.uk.test:%s", creds, portStr)
			if useUoT {
				uri += "?uot=1"
			}
			uri += "#UK-Test"

			prof := Profile{
				ID:    "test-ss",
				Type:  ProfileTypeNode,
				Value: uri,
			}

			var hostResolveCalls atomic.Int32
			resolver := func(_ context.Context, _, qhost string) ([]netip.Addr, error) {
				if qhost != "proxy.uk.test" {
					return nil, fmt.Errorf("unexpected host DNS leak for %q", qhost)
				}
				hostResolveCalls.Add(1)
				return []netip.Addr{netip.MustParseAddr(host)}, nil
			}

			res := TestProfile(t.Context(), prof, ProbeOptions{
				HostResolver: resolver,
				Timeout:      5 * time.Second,
				DNSServers:   []string{dnsAddr},
			})
			if !res.OK || !res.TCPOK || !res.UDPOK {
				t.Fatalf("TestProfile failed: %+v", res)
			}
			if hostResolveCalls.Load() == 0 {
				t.Fatal("expected hop-0 proxy domain to resolve through HostResolver")
			}
			if tcpHits.Load() == 0 || udpHits.Load() == 0 {
				t.Fatalf("expected both TCP and UDP hits through SS server, got tcp=%d udp=%d", tcpHits.Load(), udpHits.Load())
			}

			// Verify loopback SOCKS5 bridge rejects unauthenticated or wrong-password local connections.
			bridge, err := StartBridge(t.Context(), prof, BridgeOptions{HostResolver: resolver})
			if err != nil {
				t.Fatalf("StartBridge: %v", err)
			}
			defer bridge.Close()

			u, _ := url.Parse(bridge.ProxyURL())
			badURL := fmt.Sprintf("socks5://wrong:creds@%s", u.Host)
			if _, err := negotiateLoopbackSOCKS5(t.Context(), badURL); err == nil {
				t.Fatal("expected loopback SOCKS5 bridge to reject invalid credentials")
			}
		})
	}
}

// startLocalMockDNSServer answers any A query with 93.184.216.34 over both TCP and UDP.
func startLocalMockDNSServer(t *testing.T) (string, func()) {
	t.Helper()
	tcpLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := tcpLn.Addr().(*net.TCPAddr)
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: addr.Port})
	if err != nil {
		_ = tcpLn.Close()
		t.Fatal(err)
	}

	buildReply := func(query []byte) []byte {
		if len(query) < 12 {
			return nil
		}
		resp := make([]byte, 0, len(query)+16)
		resp = append(resp, query[0], query[1]) // ID
		resp = append(resp, 0x81, 0x80)         // QR=1, RD=1, RA=1, RCODE=0
		resp = append(resp, query[4], query[5]) // QDCOUNT
		resp = append(resp, 0x00, 0x01)         // ANCOUNT=1
		resp = append(resp, 0x00, 0x00, 0x00, 0x00)
		// Copy question section up to end of QTYPE+QCLASS.
		off := 12
		for off < len(query) && query[off] != 0 {
			off += 1 + int(query[off])
		}
		if off+5 > len(query) {
			return nil
		}
		resp = append(resp, query[12:off+5]...)
		// Answer: pointer to 0x0c, TYPE A, CLASS IN, TTL 60, RDLENGTH 4, 93.184.216.34.
		resp = append(resp, 0xC0, 0x0C, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3C, 0x00, 0x04, 93, 184, 216, 34)
		return resp
	}

	go func() {
		for {
			c, acceptErr := tcpLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				var lb [2]byte
				if _, err := io.ReadFull(conn, lb[:]); err != nil {
					return
				}
				q := make([]byte, int(binary.BigEndian.Uint16(lb[:])))
				if _, err := io.ReadFull(conn, q); err != nil {
					return
				}
				rep := buildReply(q)
				if rep == nil {
					return
				}
				out := make([]byte, 2+len(rep))
				binary.BigEndian.PutUint16(out[:2], uint16(len(rep)))
				copy(out[2:], rep)
				_, _ = conn.Write(out)
			}(c)
		}
	}()

	go func() {
		buf := make([]byte, 2048)
		for {
			n, src, rErr := udpConn.ReadFromUDP(buf)
			if rErr != nil {
				return
			}
			if rep := buildReply(buf[:n]); rep != nil {
				_, _ = udpConn.WriteToUDP(rep, src)
			}
		}
	}()

	return tcpLn.Addr().String(), func() {
		_ = tcpLn.Close()
		_ = udpConn.Close()
	}
}

// startInProcessShadowsocksServer starts a real AEAD Shadowsocks TCP + UDP (and UoT v2) server.
func startInProcessShadowsocksServer(t *testing.T, methodName, password string, enableUoT bool) (string, *atomic.Int32, *atomic.Int32, func()) {
	t.Helper()
	var tcpHits, udpHits atomic.Int32
	handler := &ssServiceHandler{tcpHits: &tcpHits, udpHits: &udpHits, enableUoT: enableUoT}
	svc, err := shadowaead.NewService(methodName, nil, password, 30, handler)
	if err != nil {
		t.Fatal(err)
	}
	tcpLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr := tcpLn.Addr().(*net.TCPAddr)
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: tcpAddr.Port})
	if err != nil {
		_ = tcpLn.Close()
		t.Fatal(err)
	}

	go func() {
		for {
			c, acceptErr := tcpLn.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = svc.NewConnection(context.Background(), conn, M.Metadata{})
			}(c)
		}
	}()

	pktConn := bufio.NewPacketConn(udpConn)
	go func() {
		for {
			buffer := buf.NewPacket()
			src, rErr := pktConn.ReadPacket(buffer)
			if rErr != nil {
				buffer.Release()
				return
			}
			_ = svc.NewPacket(context.Background(), pktConn, buffer, M.Metadata{Source: src})
		}
	}()

	return tcpLn.Addr().String(), &tcpHits, &udpHits, func() {
		_ = tcpLn.Close()
		_ = udpConn.Close()
	}
}

type ssServiceHandler struct {
	tcpHits   *atomic.Int32
	udpHits   *atomic.Int32
	enableUoT bool
}

func (h *ssServiceHandler) NewConnection(ctx context.Context, conn net.Conn, metadata M.Metadata) error {
	if h.enableUoT && (metadata.Destination.Fqdn == uot.MagicAddress || metadata.Destination.Fqdn == uot.LegacyMagicAddress) {
		var uotConn N.PacketConn
		if metadata.Destination.Fqdn == uot.MagicAddress {
			req, err := uot.ReadRequest(conn)
			if err != nil {
				return err
			}
			metadata.Destination = req.Destination
			uotConn = uot.NewConn(conn, *req)
		} else {
			uotConn = uot.NewLazyConn(conn, uot.Request{})
		}
		return h.NewPacketConnection(ctx, uotConn, metadata)
	}
	h.tcpHits.Add(1)
	dst, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", metadata.Destination.String())
	if err != nil {
		return err
	}
	defer dst.Close()
	return bufio.CopyConn(ctx, conn, dst)
}

func (h *ssServiceHandler) NewPacketConnection(ctx context.Context, conn N.PacketConn, metadata M.Metadata) error {
	h.udpHits.Add(1)
	udpLocal, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return err
	}
	defer udpLocal.Close()
	_ = udpLocal.SetDeadline(time.Now().Add(4 * time.Second))

	bufBytes := make([]byte, 4096)
	for {
		pkt := buf.NewPacket()
		dest, rErr := conn.ReadPacket(pkt)
		if rErr != nil {
			pkt.Release()
			return nil
		}
		if !dest.IsValid() || dest.Port == 0 {
			dest = metadata.Destination
		}
		h.udpHits.Add(1)
		targetUDP, err := net.ResolveUDPAddr("udp", dest.String())
		if err != nil {
			pkt.Release()
			return err
		}
		_, err = udpLocal.WriteToUDP(pkt.Bytes(), targetUDP)
		pkt.Release()
		if err != nil {
			return err
		}
		n, srcUDP, err := udpLocal.ReadFromUDP(bufBytes)
		if err != nil {
			return err
		}
		replyBuf := buf.NewPacket()
		replyBuf.Resize(64, 0)
		_, _ = replyBuf.Write(bufBytes[:n])
		if wErr := conn.WritePacket(replyBuf, M.SocksaddrFromNet(srcUDP)); wErr != nil {
			return wErr
		}
	}
}

func (h *ssServiceHandler) NewError(context.Context, error) {}

func TestPoolConfigMutationsInUseGuardAndRemoveBinding(t *testing.T) {
	cfg := DefaultPoolConfig()
	imei, err := GenerateValidIMEI()
	if err != nil {
		t.Fatal(err)
	}
	ukProf, err := cfg.UpsertProfile(Profile{
		Name:  "UK Node",
		Type:  ProfileTypeNode,
		Value: "socks5://127.0.0.1:1080#UK",
	})
	if err != nil {
		t.Fatalf("UpsertProfile uk: %v", err)
	}
	if ukProf.ID == "" {
		t.Fatal("expected generated profile ID")
	}
	deProf, err := cfg.UpsertProfile(Profile{
		ID:     "de-1",
		Name:   "DE SOCKS5",
		Type:   ProfileTypeSOCKS5,
		Server: "127.0.0.1",
		Port:   1081,
	})
	if err != nil {
		t.Fatalf("UpsertProfile de: %v", err)
	}

	const cardID = "8944110000000002420"
	if err := cfg.SaveBinding(cardID, imei, ukProf.ID); err != nil {
		t.Fatalf("SaveBinding: %v", err)
	}
	if !cfg.IsProfileBound(ukProf.ID) {
		t.Fatal("expected ukProf to be bound")
	}
	if err := cfg.DeleteProfile(ukProf.ID); !errors.Is(err, ErrProfileInUse) {
		t.Fatalf("expected ErrProfileInUse deleting bound profile, got %v", err)
	}
	if err := cfg.DeleteProfile(deProf.ID); err != nil {
		t.Fatalf("DeleteProfile unbound deProf: %v", err)
	}

	if !cfg.RemoveCardBinding(cardID) {
		t.Fatal("expected RemoveCardBinding to report change")
	}
	_, resolvedID, resolvedProf, err := cfg.ResolveForCard(cardID, "")
	if err != nil || resolvedID != ModeDirect || resolvedProf != nil {
		t.Fatalf("expected card binding reset to direct after RemoveCardBinding, got id=%q prof=%v err=%v", resolvedID, resolvedProf, err)
	}
	if err := cfg.DeleteProfile(ukProf.ID); err != nil {
		t.Fatalf("expected DeleteProfile ukProf to succeed after unbind, got %v", err)
	}
}

type brokenThenRealOutbound struct {
	listenCalls atomic.Int32
	brokenClose atomic.Int32
}

func (o *brokenThenRealOutbound) Type() string           { return "test-udp" }
func (o *brokenThenRealOutbound) Tag() string            { return "test-udp" }
func (o *brokenThenRealOutbound) Network() []string      { return []string{N.NetworkUDP} }
func (o *brokenThenRealOutbound) Dependencies() []string { return nil }
func (o *brokenThenRealOutbound) DialContext(context.Context, string, M.Socksaddr) (net.Conn, error) {
	return nil, errors.New("tcp unsupported")
}
func (o *brokenThenRealOutbound) ListenPacket(context.Context, M.Socksaddr) (net.PacketConn, error) {
	if o.listenCalls.Add(1) == 1 {
		return &halfDeadPacketConn{closedCh: make(chan struct{}), onClose: &o.brokenClose}, nil
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		return nil, err
	}
	return &socksaddrUDPConn{UDPConn: conn}, nil
}

type socksaddrUDPConn struct {
	*net.UDPConn
}

func (c *socksaddrUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if sa, ok := addr.(M.Socksaddr); ok {
		addr = sa.UDPAddr()
	} else if _, ok := addr.(*net.UDPAddr); !ok && addr != nil {
		resolved, err := net.ResolveUDPAddr("udp", addr.String())
		if err != nil {
			return 0, err
		}
		addr = resolved
	}
	return c.UDPConn.WriteTo(p, addr)
}

var _ boxadapter.Outbound = (*brokenThenRealOutbound)(nil)

type halfDeadPacketConn struct {
	closedCh chan struct{}
	closed   atomic.Bool
	onClose  *atomic.Int32
}

func (c *halfDeadPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closedCh
	return 0, nil, net.ErrClosed
}
func (c *halfDeadPacketConn) WriteTo([]byte, net.Addr) (int, error) {
	return 0, errors.New("broken upstream udp association")
}
func (c *halfDeadPacketConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.onClose.Add(1)
		close(c.closedCh)
	}
	return nil
}
func (c *halfDeadPacketConn) LocalAddr() net.Addr                { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0} }
func (c *halfDeadPacketConn) SetDeadline(time.Time) error        { return nil }
func (c *halfDeadPacketConn) SetReadDeadline(time.Time) error    { return nil }
func (c *halfDeadPacketConn) SetWriteDeadline(time.Time) error   { return nil }

func TestBridgeUDPAssociateReopensUpstreamOnWriteFailure(t *testing.T) {
	dnsAddr, stopDNS := startLocalMockDNSServer(t)
	defer stopDNS()

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	runtimeCtx, cancel := context.WithCancel(context.Background())
	ob := &brokenThenRealOutbound{}
	b := &Bridge{
		user:       "testuser",
		pass:       "testpass",
		listener:   ln,
		proxyURL:   fmt.Sprintf("socks5://testuser:testpass@%s", ln.Addr().String()),
		runtimeCtx: runtimeCtx,
		cancel:     cancel,
		outbounds:  []boxadapter.Outbound{ob},
		final:      ob,
		closers:    make(map[io.Closer]struct{}),
	}
	b.wg.Add(1)
	go b.acceptLoop()
	defer b.Close()

	probeCtx, probeCancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer probeCancel()
	if err := socks5UDPDNSProbe(probeCtx, b.ProxyURL(), dnsAddr, "example.com"); err != nil {
		t.Fatalf("expected UDP associate to evict broken PacketConn and succeed on reopened upstream, got %v (listenCalls=%d brokenClosed=%d)",
			err, ob.listenCalls.Load(), ob.brokenClose.Load())
	}
	if ob.listenCalls.Load() < 2 {
		t.Fatalf("expected at least 2 ListenPacket calls after WriteTo failure, got %d", ob.listenCalls.Load())
	}
	if ob.brokenClose.Load() != 1 {
		t.Fatalf("expected broken upstream PacketConn to be closed once, got %d", ob.brokenClose.Load())
	}
}
