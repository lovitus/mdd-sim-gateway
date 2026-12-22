package clientproxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

type ProbeOptions struct {
	HostResolver HostResolveFunc
	Timeout      time.Duration
	DNSServers   []string // optional override for unit tests; defaults to 1.1.1.1:53, 8.8.8.8:53
	CheckExit    bool
	TraceAddr    string // optional override for unit tests; defaults to 1.1.1.1:443
	TraceSNI     string // optional override; defaults to cloudflare-dns.com
}

type TestResult struct {
	OK          bool   `json:"ok"`
	TCPOK       bool   `json:"tcp_ok"`
	UDPOK       bool   `json:"udp_ok"`
	LatencyMS   int64  `json:"latency_ms"`
	Target      string `json:"target,omitempty"`
	ExitIP      string `json:"exit_ip,omitempty"`
	ExitCountry string `json:"exit_country,omitempty"`
	Error       string `json:"error,omitempty"`
}

var defaultProbeDNS = []string{"1.1.1.1:53", "8.8.8.8:53"}

// TestProfile validates a proxy profile end-to-end over the exact loopback
// SOCKS5 TCP + UDP Associate bridge used by local VoWiFi, ensuring both TCP and
// UDP datagram forwarding work before saving or registering.
func TestProfile(ctx context.Context, profile Profile, opts ProbeOptions) TestResult {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	started := time.Now()
	bridge, err := StartBridge(probeCtx, profile, BridgeOptions{
		HostResolver:   opts.HostResolver,
		ConnectTimeout: minDuration(timeout, 8*time.Second),
	})
	if err != nil {
		return TestResult{OK: false, Error: scrubError(err, profile)}
	}
	defer bridge.Close()

	servers := opts.DNSServers
	if len(servers) == 0 {
		servers = defaultProbeDNS
	}

	var tcpTarget string
	var lastErr error
	for _, srv := range servers {
		if err := socks5TCPDNSProbe(probeCtx, bridge.ProxyURL(), srv, "example.com"); err == nil {
			tcpTarget = srv
			break
		} else {
			lastErr = err
		}
	}
	if tcpTarget == "" {
		return TestResult{
			OK:    false,
			Error: "TCP proxy probe failed: " + scrubError(lastErr, profile),
		}
	}

	var udpTarget string
	for _, srv := range servers {
		if err := socks5UDPDNSProbe(probeCtx, bridge.ProxyURL(), srv, "example.com"); err == nil {
			udpTarget = srv
			break
		} else {
			lastErr = err
		}
	}
	if udpTarget == "" {
		return TestResult{
			OK:    false,
			TCPOK: true,
			Error: "UDP proxy probe failed (VoWiFi IKEv2/ESP requires UDP): " + scrubError(lastErr, profile),
		}
	}

	res := TestResult{
		OK:        true,
		TCPOK:     true,
		UDPOK:     true,
		LatencyMS: max(1, time.Since(started).Milliseconds()),
		Target:    udpTarget,
	}

	if opts.CheckExit {
		traceAddr := firstNonEmptyStr(opts.TraceAddr, "1.1.1.1:443")
		traceSNI := firstNonEmptyStr(opts.TraceSNI, "cloudflare-dns.com")
		exitCtx, exitCancel := context.WithTimeout(probeCtx, 5*time.Second)
		ip, loc, _ := fetchCloudflareTraceOverSOCKS5(exitCtx, bridge.ProxyURL(), traceAddr, traceSNI)
		exitCancel()
		res.ExitIP = ip
		res.ExitCountry = loc
	}
	return res
}

// TestProfilesBatch probes multiple proxy profiles concurrently with a bounded
// worker pool (default concurrency 4, max 8) and returns results keyed by ID.
func TestProfilesBatch(ctx context.Context, profiles []Profile, opts ProbeOptions, concurrency int) map[string]TestResult {
	results := make(map[string]TestResult, len(profiles))
	if len(profiles) == 0 {
		return results
	}
	if concurrency <= 0 {
		concurrency = 4
	}
	if concurrency > 8 {
		concurrency = 8
	}
	if concurrency > len(profiles) {
		concurrency = len(profiles)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	jobs := make(chan Profile, len(profiles))
	for _, p := range profiles {
		jobs <- p
	}
	close(jobs)

	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for prof := range jobs {
				if ctx.Err() != nil {
					mu.Lock()
					results[prof.ID] = TestResult{OK: false, Error: "probe cancelled"}
					mu.Unlock()
					continue
				}
				res := TestProfile(ctx, prof, opts)
				mu.Lock()
				results[prof.ID] = res
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return results
}

func socks5TCPDNSProbe(ctx context.Context, proxyURL, dnsServer, qname string) error {
	conn, err := dialLoopbackSOCKS5Connect(ctx, proxyURL, dnsServer)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	txID, query, err := buildSimpleDNSAQuery(qname)
	if err != nil {
		return err
	}
	framed := make([]byte, 2+len(query))
	binary.BigEndian.PutUint16(framed[:2], uint16(len(query)))
	copy(framed[2:], query)
	if _, err := conn.Write(framed); err != nil {
		return err
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return err
	}
	respLen := int(binary.BigEndian.Uint16(lenBuf[:]))
	if respLen < 12 || respLen > 4096 {
		return errors.New("invalid DNS TCP response size")
	}
	resp := make([]byte, respLen)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return err
	}
	return verifySimpleDNSResponse(resp, txID)
}

func socks5UDPDNSProbe(ctx context.Context, proxyURL, dnsServer, qname string) error {
	ctrlConn, relayUDPAddr, err := dialLoopbackSOCKS5UDPAssociate(ctx, proxyURL)
	if err != nil {
		return err
	}
	defer ctrlConn.Close()

	udpConn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}, relayUDPAddr)
	if err != nil {
		return err
	}
	defer udpConn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = udpConn.SetDeadline(dl)
	}

	host, portStr, err := net.SplitHostPort(dnsServer)
	if err != nil {
		return err
	}
	addrPort, err := netip.ParseAddrPort(net.JoinHostPort(host, portStr))
	if err != nil {
		return err
	}
	txID, query, err := buildSimpleDNSAQuery(qname)
	if err != nil {
		return err
	}

	var pkt []byte
	if addrPort.Addr().Is4() {
		a4 := addrPort.Addr().As4()
		pkt = make([]byte, 10+len(query))
		pkt[3] = 0x01
		copy(pkt[4:8], a4[:])
		binary.BigEndian.PutUint16(pkt[8:10], addrPort.Port())
		copy(pkt[10:], query)
	} else {
		a16 := addrPort.Addr().As16()
		pkt = make([]byte, 22+len(query))
		pkt[3] = 0x04
		copy(pkt[4:20], a16[:])
		binary.BigEndian.PutUint16(pkt[20:22], addrPort.Port())
		copy(pkt[22:], query)
	}

	if _, err := udpConn.Write(pkt); err != nil {
		return err
	}
	respBuf := make([]byte, 4096)
	n, err := udpConn.Read(respBuf)
	if err != nil {
		return err
	}
	_, payload, err := decodeSOCKS5UDPFrame(respBuf[:n])
	if err != nil {
		return err
	}
	return verifySimpleDNSResponse(payload, txID)
}

func fetchCloudflareTraceOverSOCKS5(ctx context.Context, proxyURL, addr, sni string) (string, string, error) {
	conn, err := dialLoopbackSOCKS5Connect(ctx, proxyURL, addr)
	if err != nil {
		return "", "", err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	tlsConn := tls.Client(conn, &tls.Config{
		ServerName: sni,
		MinVersion: tls.VersionTLS12,
	})
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return "", "", err
	}
	defer tlsConn.Close()

	req := fmt.Sprintf("GET /cdn-cgi/trace HTTP/1.1\r\nHost: %s\r\nUser-Agent: mdd-clientproxy/1.0\r\nConnection: close\r\n\r\n", sni)
	if _, err := tlsConn.Write([]byte(req)); err != nil {
		return "", "", err
	}
	scanner := bufio.NewScanner(io.LimitReader(tlsConn, 8192))
	var ip, loc string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if after, ok := strings.CutPrefix(line, "ip="); ok {
			ip = strings.TrimSpace(after)
		} else if after, ok := strings.CutPrefix(line, "loc="); ok {
			loc = strings.ToUpper(strings.TrimSpace(after))
		}
	}
	return ip, loc, nil
}

func dialLoopbackSOCKS5Connect(ctx context.Context, proxyURL, target string) (net.Conn, error) {
	conn, err := negotiateLoopbackSOCKS5(ctx, proxyURL)
	if err != nil {
		return nil, err
	}
	req, err := buildSOCKS5TargetReq(0x01, target)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err := readSOCKS5ReplyAddr(conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func dialLoopbackSOCKS5UDPAssociate(ctx context.Context, proxyURL string) (net.Conn, *net.UDPAddr, error) {
	conn, err := negotiateLoopbackSOCKS5(ctx, proxyURL)
	if err != nil {
		return nil, nil, err
	}
	if _, err := conn.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	relayAddr, err := readSOCKS5ReplyAddr(conn)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, relayAddr, nil
}

func negotiateLoopbackSOCKS5(ctx context.Context, proxyURL string) (net.Conn, error) {
	u, err := url.Parse(proxyURL)
	if err != nil || u.User == nil {
		return nil, ErrInvalidProfile
	}
	user := u.User.Username()
	pass, _ := u.User.Password()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp4", u.Host)
	if err != nil {
		return nil, err
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write([]byte{0x05, 0x01, 0x02}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var chosen [2]byte
	if _, err := io.ReadFull(conn, chosen[:]); err != nil || chosen[0] != 0x05 || chosen[1] != 0x02 {
		_ = conn.Close()
		return nil, errors.New("SOCKS5 auth negotiation rejected")
	}
	authPkt := make([]byte, 3+len(user)+len(pass))
	authPkt[0] = 0x01
	authPkt[1] = byte(len(user))
	copy(authPkt[2:], user)
	authPkt[2+len(user)] = byte(len(pass))
	copy(authPkt[3+len(user):], pass)
	if _, err := conn.Write(authPkt); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var authRep [2]byte
	if _, err := io.ReadFull(conn, authRep[:]); err != nil || authRep[1] != 0x00 {
		_ = conn.Close()
		return nil, errors.New("SOCKS5 authentication failed")
	}
	return conn, nil
}

func buildSOCKS5TargetReq(cmd byte, target string) ([]byte, error) {
	host, portStr, err := net.SplitHostPort(target)
	if err != nil {
		return nil, err
	}
	var portNum uint16
	if p, pErr := net.LookupPort("tcp", portStr); pErr == nil && p > 0 && p <= 65535 {
		portNum = uint16(p)
	} else {
		return nil, ErrInvalidProfile
	}
	if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
		ip = ip.Unmap()
		if ip.Is4() {
			a4 := ip.As4()
			out := []byte{0x05, cmd, 0x00, 0x01, a4[0], a4[1], a4[2], a4[3], 0, 0}
			binary.BigEndian.PutUint16(out[8:10], portNum)
			return out, nil
		}
		a16 := ip.As16()
		out := make([]byte, 22)
		out[0], out[1], out[3] = 0x05, cmd, 0x04
		copy(out[4:20], a16[:])
		binary.BigEndian.PutUint16(out[20:22], portNum)
		return out, nil
	}
	if len(host) == 0 || len(host) > 255 {
		return nil, ErrInvalidProfile
	}
	out := make([]byte, 7+len(host))
	out[0], out[1], out[3], out[4] = 0x05, cmd, 0x03, byte(len(host))
	copy(out[5:5+len(host)], host)
	binary.BigEndian.PutUint16(out[5+len(host):], portNum)
	return out, nil
}

func readSOCKS5ReplyAddr(r io.Reader) (*net.UDPAddr, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != 0x05 || hdr[1] != 0x00 {
		return nil, fmt.Errorf("SOCKS5 upstream error code 0x%02x", hdr[1])
	}
	sa, err := readSOCKS5Addr(r, hdr[3])
	if err != nil {
		return nil, err
	}
	return &net.UDPAddr{IP: net.ParseIP(sa.Addr.String()), Port: int(sa.Port)}, nil
}

func buildSimpleDNSAQuery(domain string) (uint16, []byte, error) {
	var idBuf [2]byte
	if _, err := rand.Read(idBuf[:]); err != nil {
		return 0, nil, err
	}
	txID := binary.BigEndian.Uint16(idBuf[:])
	labels := strings.Split(strings.TrimSuffix(domain, "."), ".")
	pkt := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(pkt[0:2], txID)
	binary.BigEndian.PutUint16(pkt[2:4], 0x0100) // RD=1
	binary.BigEndian.PutUint16(pkt[4:6], 1)      // QDCOUNT=1
	for _, lbl := range labels {
		if len(lbl) == 0 || len(lbl) > 63 {
			return 0, nil, ErrInvalidProfile
		}
		pkt = append(pkt, byte(len(lbl)))
		pkt = append(pkt, lbl...)
	}
	pkt = append(pkt, 0x00)       // root
	pkt = append(pkt, 0x00, 0x01) // QTYPE = A
	pkt = append(pkt, 0x00, 0x01) // QCLASS = IN
	return txID, pkt, nil
}

func verifySimpleDNSResponse(wire []byte, wantID uint16) error {
	if len(wire) < 12 {
		return errors.New("short DNS response")
	}
	gotID := binary.BigEndian.Uint16(wire[0:2])
	flags := binary.BigEndian.Uint16(wire[2:4])
	ancount := binary.BigEndian.Uint16(wire[6:8])
	if gotID != wantID {
		return errors.New("DNS transaction ID mismatch")
	}
	if flags&0x8000 == 0 {
		return errors.New("not a DNS response frame")
	}
	if rcode := flags & 0x000F; rcode != 0 {
		return fmt.Errorf("DNS rcode %d", rcode)
	}
	if ancount == 0 {
		return errors.New("DNS response contained zero answers")
	}
	return nil
}

func scrubError(err error, p Profile) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	secrets := []string{p.Password, p.Username, p.Value}
	if hops, _, hErr := parseProfileHops(p); hErr == nil {
		for _, h := range hops {
			secrets = append(secrets, h.Password, h.Username, h.UUID)
		}
	}
	for _, secret := range secrets {
		secret = strings.TrimSpace(secret)
		if len(secret) >= 3 {
			msg = strings.ReplaceAll(msg, secret, "[redacted]")
		}
	}
	return msg
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}
