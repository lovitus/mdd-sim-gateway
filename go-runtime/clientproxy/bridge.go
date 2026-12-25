package clientproxy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	boxadapter "github.com/sagernet/sing-box/adapter"
	boxlog "github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	boxshadowsocks "github.com/sagernet/sing-box/protocol/shadowsocks"
	boxsocks "github.com/sagernet/sing-box/protocol/socks"
	boxtrojan "github.com/sagernet/sing-box/protocol/trojan"
	boxvless "github.com/sagernet/sing-box/protocol/vless"
	boxvmess "github.com/sagernet/sing-box/protocol/vmess"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/service"
)

const (
	defaultConnectTimeout = 10 * time.Second
	maxUDPDatagramBytes   = 65535
)

var (
	ErrBridgeClosed      = errors.New("client proxy bridge is closed")
	ErrProxyUnreachable  = errors.New("client proxy connection failed")
	ErrHostResolveFailed = errors.New("failed to resolve proxy server hostname")
)

// HostResolveFunc resolves the outer proxy server's own hostname on the host
// network (e.g., Android DnsBridge.ResolveContext when /etc/resolv.conf is absent).
// Inner VoWiFi targets (ePDG DNS and IKE/ESP UDP) never use this resolver.
type HostResolveFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

type BridgeOptions struct {
	HostResolver   HostResolveFunc
	ConnectTimeout time.Duration
}

// Bridge runs a session-scoped, RFC 1929-authenticated loopback SOCKS5 (TCP +
// UDP Associate) relay backed by one or more official sing-box outbounds.
// It owns zero host routes, TUN interfaces, or global DNS settings.
type Bridge struct {
	user     string
	pass     string
	listener net.Listener
	proxyURL string

	runtimeCtx context.Context
	cancel     context.CancelFunc
	outbounds  []boxadapter.Outbound
	final      boxadapter.Outbound

	closeOnce sync.Once
	mu        sync.Mutex
	closed    bool
	closers   map[io.Closer]struct{}
	wg        sync.WaitGroup
}

func StartBridge(ctx context.Context, profile Profile, opts BridgeOptions) (*Bridge, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	profile = profile.Normalized()
	hops, _, err := parseProfileHops(profile)
	if err != nil || len(hops) == 0 {
		return nil, ErrInvalidProfile
	}

	connectTimeout := opts.ConnectTimeout
	if connectTimeout <= 0 {
		connectTimeout = defaultConnectTimeout
	}
	resolver := opts.HostResolver
	if resolver == nil {
		resolver = net.DefaultResolver.LookupNetIP
	}

	// Pre-resolve hop 0's server hostname on the host network so sing-box's
	// default dialer dials a concrete IP literal without needing a Box DNSRouter
	// or /etc/resolv.conf on Android. Preserve TLS SNI for the original domain.
	if addr, parseErr := netip.ParseAddr(hops[0].Server); parseErr != nil {
		origHost := hops[0].Server
		resolvedAddrs, resErr := resolver(ctx, "ip", origHost)
		if resErr != nil {
			return nil, ErrHostResolveFailed
		}
		var chosen netip.Addr
		for _, candidate := range resolvedAddrs {
			c := candidate.Unmap()
			if c.IsValid() && !c.IsUnspecified() && !c.IsMulticast() {
				chosen = c
				break
			}
		}
		if !chosen.IsValid() {
			return nil, ErrHostResolveFailed
		}
		if hops[0].TLS != nil && hops[0].TLS.ServerName == "" {
			hops[0].TLS.ServerName = origHost
		}
		hops[0].Server = chosen.String()
	} else {
		hops[0].Server = addr.Unmap().String()
	}

	runtimeCtx, cancel := context.WithCancel(context.Background())
	mgr := &hopOutboundManager{byTag: make(map[string]boxadapter.Outbound, len(hops))}
	runtimeCtx = service.ContextWith[boxadapter.OutboundManager](runtimeCtx, mgr)

	outbounds := make([]boxadapter.Outbound, 0, len(hops))
	closeAllOutbounds := func() {
		cancel()
		for i := len(outbounds) - 1; i >= 0; i-- {
			closeOutboundSafe(outbounds[i])
		}
	}

	for i, hop := range hops {
		tag := fmt.Sprintf("clientproxy-hop-%d", i)
		detour := ""
		if i > 0 {
			detour = fmt.Sprintf("clientproxy-hop-%d", i-1)
		}
		ob, buildErr := buildHopOutbound(runtimeCtx, tag, detour, hop, connectTimeout)
		if buildErr != nil || ob == nil {
			closeAllOutbounds()
			return nil, ErrInvalidProfile
		}
		mgr.put(tag, ob)
		outbounds = append(outbounds, ob)
	}

	userHex, passHex, credErr := generateLoopbackCredentials()
	if credErr != nil {
		closeAllOutbounds()
		return nil, credErr
	}

	ln, listenErr := net.Listen("tcp4", "127.0.0.1:0")
	if listenErr != nil {
		closeAllOutbounds()
		return nil, listenErr
	}

	b := &Bridge{
		user:       userHex,
		pass:       passHex,
		listener:   ln,
		proxyURL:   fmt.Sprintf("socks5://%s:%s@%s", userHex, passHex, ln.Addr().String()),
		runtimeCtx: runtimeCtx,
		cancel:     cancel,
		outbounds:  outbounds,
		final:      outbounds[len(outbounds)-1],
		closers:    make(map[io.Closer]struct{}),
	}
	b.wg.Add(1)
	go b.acceptLoop()
	return b, nil
}

func (b *Bridge) ProxyURL() string {
	if b == nil {
		return ""
	}
	return b.proxyURL
}

func (b *Bridge) Close() error {
	if b == nil {
		return nil
	}
	b.closeOnce.Do(func() {
		b.mu.Lock()
		b.closed = true
		closers := make([]io.Closer, 0, len(b.closers))
		for c := range b.closers {
			closers = append(closers, c)
		}
		b.closers = make(map[io.Closer]struct{})
		b.mu.Unlock()

		b.cancel()
		if b.listener != nil {
			_ = b.listener.Close()
		}
		for _, c := range closers {
			_ = c.Close()
		}
		b.wg.Wait()
		for i := len(b.outbounds) - 1; i >= 0; i-- {
			closeOutboundSafe(b.outbounds[i])
		}
	})
	return nil
}

func (b *Bridge) trackCloser(c io.Closer) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.closers[c] = struct{}{}
	return true
}

func (b *Bridge) untrackCloser(c io.Closer) {
	b.mu.Lock()
	delete(b.closers, c)
	b.mu.Unlock()
}

func (b *Bridge) acceptLoop() {
	defer b.wg.Done()
	for {
		conn, err := b.listener.Accept()
		if err != nil {
			return
		}
		if !b.trackCloser(conn) {
			_ = conn.Close()
			return
		}
		b.wg.Add(1)
		go func(c net.Conn) {
			defer b.wg.Done()
			defer b.untrackCloser(c)
			defer c.Close()
			b.serveSOCKS5Conn(c)
		}(conn)
	}
}

func (b *Bridge) serveSOCKS5Conn(conn net.Conn) {
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	var greet [2]byte
	if _, err := io.ReadFull(conn, greet[:]); err != nil || greet[0] != 0x05 || greet[1] == 0 {
		return
	}
	methods := make([]byte, int(greet[1]))
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	hasUserPass := false
	for _, m := range methods {
		if m == 0x02 {
			hasUserPass = true
			break
		}
	}
	if !hasUserPass {
		_, _ = conn.Write([]byte{0x05, 0xFF})
		return
	}
	if _, err := conn.Write([]byte{0x05, 0x02}); err != nil {
		return
	}

	// RFC 1929 Username/Password subnegotiation.
	var authHdr [2]byte
	if _, err := io.ReadFull(conn, authHdr[:]); err != nil || authHdr[0] != 0x01 {
		return
	}
	uBuf := make([]byte, int(authHdr[1]))
	if _, err := io.ReadFull(conn, uBuf); err != nil {
		return
	}
	var pLen [1]byte
	if _, err := io.ReadFull(conn, pLen[:]); err != nil {
		return
	}
	pBuf := make([]byte, int(pLen[0]))
	if _, err := io.ReadFull(conn, pBuf); err != nil {
		return
	}
	uOK := subtle.ConstantTimeCompare(uBuf, []byte(b.user)) == 1
	pOK := subtle.ConstantTimeCompare(pBuf, []byte(b.pass)) == 1
	if !uOK || !pOK {
		_, _ = conn.Write([]byte{0x01, 0x01})
		return
	}
	if _, err := conn.Write([]byte{0x01, 0x00}); err != nil {
		return
	}

	// RFC 1928 request: VER | CMD | RSV | ATYP | DST.ADDR | DST.PORT.
	var reqHdr [4]byte
	if _, err := io.ReadFull(conn, reqHdr[:]); err != nil || reqHdr[0] != 0x05 {
		return
	}
	target, err := readSOCKS5Addr(conn, reqHdr[3])
	if err != nil {
		_, _ = conn.Write([]byte{0x05, 0x08, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	_ = conn.SetDeadline(time.Time{})

	switch reqHdr[1] {
	case 0x01: // CONNECT
		b.handleConnect(conn, target)
	case 0x03: // UDP ASSOCIATE
		b.handleUDPAssociate(conn)
	default:
		_, _ = conn.Write([]byte{0x05, 0x07, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
	}
}

func (b *Bridge) handleConnect(clientConn net.Conn, target M.Socksaddr) {
	if !target.IsValid() || target.Port == 0 {
		_, _ = clientConn.Write([]byte{0x05, 0x04, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	dialCtx, cancel := context.WithTimeout(b.runtimeCtx, 15*time.Second)
	remoteConn, err := dialOutboundTCP(dialCtx, b.final, target)
	cancel()
	if err != nil || remoteConn == nil {
		_, _ = clientConn.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	if !b.trackCloser(remoteConn) {
		_ = remoteConn.Close()
		return
	}
	defer b.untrackCloser(remoteConn)
	defer remoteConn.Close()

	if _, err := clientConn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0}); err != nil {
		return
	}

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remoteConn, clientConn)
		_ = remoteConn.SetReadDeadline(time.Now())
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(clientConn, remoteConn)
		_ = clientConn.SetReadDeadline(time.Now())
		done <- struct{}{}
	}()
	<-done
	_ = clientConn.Close()
	_ = remoteConn.Close()
	<-done
}

func (b *Bridge) handleUDPAssociate(controlConn net.Conn) {
	udpRelay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		_, _ = controlConn.Write([]byte{0x05, 0x01, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	if !b.trackCloser(udpRelay) {
		_ = udpRelay.Close()
		return
	}
	defer b.untrackCloser(udpRelay)
	defer udpRelay.Close()

	relayAddr := udpRelay.LocalAddr().(*net.UDPAddr)
	reply := []byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, byte(relayAddr.Port >> 8), byte(relayAddr.Port)}
	if _, err := controlConn.Write(reply); err != nil {
		return
	}

	assocCtx, assocCancel := context.WithCancel(b.runtimeCtx)
	defer assocCancel()

	var (
		assocMu       sync.Mutex
		clientUDPAddr *net.UDPAddr
		upstreams     = make(map[string]net.PacketConn)
	)
	defer func() {
		assocMu.Lock()
		list := make([]net.PacketConn, 0, len(upstreams))
		for _, pc := range upstreams {
			list = append(list, pc)
		}
		upstreams = make(map[string]net.PacketConn)
		assocMu.Unlock()
		for _, pc := range list {
			_ = pc.Close()
		}
	}()

	// RFC 1928 §7: UDP association terminates when the TCP control socket closes.
	go func() {
		var drain [16]byte
		for {
			if _, readErr := controlConn.Read(drain[:]); readErr != nil {
				assocCancel()
				_ = udpRelay.Close()
				return
			}
		}
	}()

	getOrOpenUpstream := func(target M.Socksaddr) (net.PacketConn, error) {
		key := target.String()
		assocMu.Lock()
		if existing, ok := upstreams[key]; ok {
			assocMu.Unlock()
			return existing, nil
		}
		assocMu.Unlock()

		openCtx, openCancel := context.WithTimeout(assocCtx, 12*time.Second)
		pc, openErr := listenOutboundPacket(openCtx, b.final, target)
		openCancel()
		if openErr != nil || pc == nil {
			return nil, ErrProxyUnreachable
		}

		assocMu.Lock()
		if assocCtx.Err() != nil {
			assocMu.Unlock()
			_ = pc.Close()
			return nil, ErrBridgeClosed
		}
		if existing, ok := upstreams[key]; ok {
			assocMu.Unlock()
			_ = pc.Close()
			return existing, nil
		}
		upstreams[key] = pc
		assocMu.Unlock()

		b.wg.Add(1)
		go func(pkt net.PacketConn, defaultSource M.Socksaddr, mapKey string) {
			defer b.wg.Done()
			defer func() {
				assocMu.Lock()
				if upstreams[mapKey] == pkt {
					delete(upstreams, mapKey)
				}
				assocMu.Unlock()
				_ = pkt.Close()
			}()
			readBuf := make([]byte, maxUDPDatagramBytes)
			for {
				n, rawSrc, rErr := pkt.ReadFrom(readBuf)
				if rErr != nil {
					return
				}
				assocMu.Lock()
				dstClient := clientUDPAddr
				assocMu.Unlock()
				if dstClient == nil {
					continue
				}
				srcAddr := defaultSource
				if rawSrc != nil {
					if parsed := M.SocksaddrFromNet(rawSrc).Unwrap(); parsed.IsValid() && parsed.Port != 0 {
						srcAddr = parsed
					}
				}
				framed := encodeSOCKS5UDPFrame(srcAddr, readBuf[:n])
				if len(framed) > 0 {
					_, _ = udpRelay.WriteToUDP(framed, dstClient)
				}
			}
		}(pc, target, key)

		return pc, nil
	}

	buf := make([]byte, maxUDPDatagramBytes)
	for {
		n, src, readErr := udpRelay.ReadFromUDP(buf)
		if readErr != nil {
			return
		}
		if src == nil || !src.IP.IsLoopback() {
			continue
		}
		assocMu.Lock()
		if clientUDPAddr == nil {
			clientUDPAddr = &net.UDPAddr{IP: append(net.IP(nil), src.IP...), Port: src.Port}
		} else if clientUDPAddr.Port != src.Port || !clientUDPAddr.IP.Equal(src.IP) {
			assocMu.Unlock()
			continue
		}
		assocMu.Unlock()

		target, payload, parseErr := decodeSOCKS5UDPFrame(buf[:n])
		if parseErr != nil || !target.IsValid() || target.Port == 0 {
			continue
		}
		upstream, upErr := getOrOpenUpstream(target)
		if upErr != nil {
			continue
		}
		if _, wErr := writeOutboundPacket(upstream, payload, target); wErr != nil && !isDatagramTooLarge(wErr) {
			key := target.String()
			assocMu.Lock()
			if upstreams[key] == upstream {
				delete(upstreams, key)
			}
			assocMu.Unlock()
			_ = upstream.Close()
			if fresh, retryErr := getOrOpenUpstream(target); retryErr == nil {
				_, _ = writeOutboundPacket(fresh, payload, target)
			}
		}
	}
}

func isDatagramTooLarge(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "message too long") || strings.Contains(msg, "emsgsize")
}

func readSOCKS5Addr(r io.Reader, atyp byte) (M.Socksaddr, error) {
	switch atyp {
	case 0x01: // IPv4
		var raw [6]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return M.Socksaddr{}, err
		}
		addr := netip.AddrFrom4([4]byte{raw[0], raw[1], raw[2], raw[3]})
		port := binary.BigEndian.Uint16(raw[4:6])
		return M.SocksaddrFrom(addr, port), nil
	case 0x03: // Domain
		var l [1]byte
		if _, err := io.ReadFull(r, l[:]); err != nil || l[0] == 0 {
			return M.Socksaddr{}, ErrInvalidProfile
		}
		raw := make([]byte, int(l[0])+2)
		if _, err := io.ReadFull(r, raw); err != nil {
			return M.Socksaddr{}, err
		}
		domain := strings.TrimSpace(string(raw[:int(l[0])]))
		port := binary.BigEndian.Uint16(raw[int(l[0]):])
		if ip, err := netip.ParseAddr(domain); err == nil {
			return M.SocksaddrFrom(ip.Unmap(), port), nil
		}
		return M.Socksaddr{Fqdn: domain, Port: port}, nil
	case 0x04: // IPv6
		var raw [18]byte
		if _, err := io.ReadFull(r, raw[:]); err != nil {
			return M.Socksaddr{}, err
		}
		var ip6 [16]byte
		copy(ip6[:], raw[:16])
		addr := netip.AddrFrom16(ip6)
		port := binary.BigEndian.Uint16(raw[16:18])
		return M.SocksaddrFrom(addr, port), nil
	default:
		return M.Socksaddr{}, ErrInvalidProfile
	}
}

func decodeSOCKS5UDPFrame(pkt []byte) (M.Socksaddr, []byte, error) {
	if len(pkt) < 10 {
		return M.Socksaddr{}, nil, ErrInvalidProfile
	}
	// RSV must be 0x0000 and FRAG must be 0x00 (unfragmented).
	if pkt[0] != 0 || pkt[1] != 0 || pkt[2] != 0 {
		return M.Socksaddr{}, nil, ErrInvalidProfile
	}
	atyp := pkt[3]
	switch atyp {
	case 0x01:
		if len(pkt) < 10 {
			return M.Socksaddr{}, nil, ErrInvalidProfile
		}
		addr := netip.AddrFrom4([4]byte{pkt[4], pkt[5], pkt[6], pkt[7]})
		port := binary.BigEndian.Uint16(pkt[8:10])
		return M.SocksaddrFrom(addr, port), pkt[10:], nil
	case 0x03:
		dLen := int(pkt[4])
		if dLen == 0 || len(pkt) < 5+dLen+2 {
			return M.Socksaddr{}, nil, ErrInvalidProfile
		}
		domain := string(pkt[5 : 5+dLen])
		port := binary.BigEndian.Uint16(pkt[5+dLen : 7+dLen])
		if ip, err := netip.ParseAddr(domain); err == nil {
			return M.SocksaddrFrom(ip.Unmap(), port), pkt[7+dLen:], nil
		}
		return M.Socksaddr{Fqdn: domain, Port: port}, pkt[7+dLen:], nil
	case 0x04:
		if len(pkt) < 22 {
			return M.Socksaddr{}, nil, ErrInvalidProfile
		}
		var ip6 [16]byte
		copy(ip6[:], pkt[4:20])
		port := binary.BigEndian.Uint16(pkt[20:22])
		return M.SocksaddrFrom(netip.AddrFrom16(ip6), port), pkt[22:], nil
	default:
		return M.Socksaddr{}, nil, ErrInvalidProfile
	}
}

func encodeSOCKS5UDPFrame(src M.Socksaddr, payload []byte) []byte {
	src = src.Unwrap()
	var hdr []byte
	switch {
	case src.Addr.Is4():
		a4 := src.Addr.As4()
		hdr = make([]byte, 10)
		hdr[3] = 0x01
		copy(hdr[4:8], a4[:])
		binary.BigEndian.PutUint16(hdr[8:10], src.Port)
	case src.Addr.Is6():
		a16 := src.Addr.As16()
		hdr = make([]byte, 22)
		hdr[3] = 0x04
		copy(hdr[4:20], a16[:])
		binary.BigEndian.PutUint16(hdr[20:22], src.Port)
	case src.Fqdn != "" && len(src.Fqdn) <= 255:
		dLen := len(src.Fqdn)
		hdr = make([]byte, 7+dLen)
		hdr[3] = 0x03
		hdr[4] = byte(dLen)
		copy(hdr[5:5+dLen], src.Fqdn)
		binary.BigEndian.PutUint16(hdr[5+dLen:7+dLen], src.Port)
	default:
		return nil
	}
	out := make([]byte, len(hdr)+len(payload))
	copy(out, hdr)
	copy(out[len(hdr):], payload)
	return out
}

func buildHopOutbound(
	ctx context.Context,
	tag string,
	detour string,
	hop parsedHop,
	connectTimeout time.Duration,
) (outbound boxadapter.Outbound, err error) {
	defer func() {
		if recover() != nil {
			outbound = nil
			err = ErrInvalidProfile
		}
	}()

	logger := boxlog.NewNOPFactory().NewLogger(tag)
	dialOpts := option.DialerOptions{
		Detour:         detour,
		ConnectTimeout: badoption.Duration(connectTimeout),
	}
	srvOpts := option.ServerOptions{
		Server:     hop.Server,
		ServerPort: hop.Port,
	}

	switch hop.Kind {
	case "socks":
		return boxsocks.NewOutbound(ctx, nil, logger, tag, option.SOCKSOutboundOptions{
			DialerOptions: dialOpts,
			ServerOptions: srvOpts,
			Version:       "5",
			Username:      hop.Username,
			Password:      hop.Password,
		})
	case "shadowsocks":
		var uot *option.UDPOverTCPOptions
		if hop.UDPOverTCP {
			uot = &option.UDPOverTCPOptions{Enabled: true, Version: 2}
		}
		return boxshadowsocks.NewOutbound(ctx, nil, logger, tag, option.ShadowsocksOutboundOptions{
			DialerOptions: dialOpts,
			ServerOptions: srvOpts,
			Method:        hop.Method,
			Password:      hop.Password,
			UDPOverTCP:    uot,
		})
	case "trojan":
		return boxtrojan.NewOutbound(ctx, nil, logger, tag, option.TrojanOutboundOptions{
			DialerOptions:               dialOpts,
			ServerOptions:               srvOpts,
			Password:                    hop.Password,
			OutboundTLSOptionsContainer: option.OutboundTLSOptionsContainer{TLS: toSingTLS(hop.TLS)},
			Transport:                   toSingWS(hop.WS),
		})
	case "vless":
		xudp := "xudp"
		return boxvless.NewOutbound(ctx, nil, logger, tag, option.VLESSOutboundOptions{
			DialerOptions:               dialOpts,
			ServerOptions:               srvOpts,
			UUID:                        hop.UUID,
			PacketEncoding:              &xudp,
			OutboundTLSOptionsContainer: option.OutboundTLSOptionsContainer{TLS: toSingTLS(hop.TLS)},
			Transport:                   toSingWS(hop.WS),
		})
	case "vmess":
		return boxvmess.NewOutbound(ctx, nil, logger, tag, option.VMessOutboundOptions{
			DialerOptions:               dialOpts,
			ServerOptions:               srvOpts,
			UUID:                        hop.UUID,
			Security:                    hop.Security,
			AlterId:                     hop.AlterID,
			PacketEncoding:              "xudp",
			OutboundTLSOptionsContainer: option.OutboundTLSOptionsContainer{TLS: toSingTLS(hop.TLS)},
			Transport:                   toSingWS(hop.WS),
		})
	default:
		return nil, ErrInvalidProfile
	}
}

func toSingTLS(t *parsedTLS) *option.OutboundTLSOptions {
	if t == nil || !t.Enabled {
		return nil
	}
	return &option.OutboundTLSOptions{
		Enabled:    true,
		ServerName: t.ServerName,
		Insecure:   t.Insecure,
		ALPN:       badoption.Listable[string](append([]string(nil), t.ALPN...)),
		MinVersion: "1.2",
	}
}

func toSingWS(w *parsedWS) *option.V2RayTransportOptions {
	if w == nil {
		return nil
	}
	headers := make(badoption.HTTPHeader)
	if w.Host != "" {
		headers[http.CanonicalHeaderKey("Host")] = badoption.Listable[string]{w.Host}
	}
	return &option.V2RayTransportOptions{
		Type: "ws",
		WebsocketOptions: option.V2RayWebsocketOptions{
			Path:    w.Path,
			Headers: headers,
		},
	}
}

func dialOutboundTCP(ctx context.Context, ob boxadapter.Outbound, dst M.Socksaddr) (conn net.Conn, err error) {
	defer func() {
		if recover() != nil {
			conn = nil
			err = ErrProxyUnreachable
		}
	}()
	return ob.DialContext(ctx, N.NetworkTCP, dst)
}

func listenOutboundPacket(ctx context.Context, ob boxadapter.Outbound, dst M.Socksaddr) (pc net.PacketConn, err error) {
	defer func() {
		if recover() != nil {
			pc = nil
			err = ErrProxyUnreachable
		}
	}()
	return ob.ListenPacket(ctx, dst)
}

func writeOutboundPacket(pc net.PacketConn, payload []byte, dst M.Socksaddr) (n int, err error) {
	defer func() {
		if recover() != nil {
			n = 0
			err = ErrProxyUnreachable
		}
	}()
	return pc.WriteTo(payload, dst)
}

func closeOutboundSafe(ob boxadapter.Outbound) {
	if ob == nil {
		return
	}
	defer func() { _ = recover() }()
	if c, ok := ob.(io.Closer); ok {
		_ = c.Close()
	}
}

func generateLoopbackCredentials() (string, string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	return hex.EncodeToString(raw[:16]), hex.EncodeToString(raw[16:]), nil
}

// hopOutboundManager satisfies boxadapter.OutboundManager solely for resolving
// multi-hop Detour references within one isolated Bridge instance.
type hopOutboundManager struct {
	mu    sync.RWMutex
	byTag map[string]boxadapter.Outbound
	order []boxadapter.Outbound
}

func (m *hopOutboundManager) put(tag string, ob boxadapter.Outbound) {
	m.mu.Lock()
	m.byTag[tag] = ob
	m.order = append(m.order, ob)
	m.mu.Unlock()
}

func (m *hopOutboundManager) Start(boxadapter.StartStage) error { return nil }
func (m *hopOutboundManager) Close() error                      { return nil }

func (m *hopOutboundManager) Outbounds() []boxadapter.Outbound {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]boxadapter.Outbound(nil), m.order...)
}

func (m *hopOutboundManager) Outbound(tag string) (boxadapter.Outbound, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ob, ok := m.byTag[tag]
	return ob, ok
}

func (m *hopOutboundManager) Default() boxadapter.Outbound { return nil }
func (m *hopOutboundManager) Remove(string) error          { return ErrInvalidProfile }
func (m *hopOutboundManager) Create(context.Context, boxadapter.Router, boxlog.ContextLogger, string, string, any) error {
	return ErrInvalidProfile
}
