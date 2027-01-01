package turnrelay

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
	"github.com/pion/turn/v5"
	"golang.org/x/time/rate"
)

const (
	DefaultMaxAllocsPerEndpoint = 8
	DefaultMaxAllocsPerCall     = 16
	DefaultMaxAllocsPerAccount  = 32

	// Generous for 8 kHz G.711 (~10 KiB/s per direction) while capping abuse.
	DefaultBandwidthBytesPerSecEndpoint = 32 << 10  // 32 KiB/s
	DefaultBandwidthBytesPerSecCall     = 64 << 10  // 64 KiB/s
	DefaultBandwidthBytesPerSecAccount  = 256 << 10 // 256 KiB/s
	defaultBandwidthBurstBytes          = 16 << 10  // 16 KiB
)

// ServerConfig configures MDD's supervised embedded pion/turn/v5 relay server.
type ServerConfig struct {
	Minter           *CredentialMinter
	RelayAddress     net.IP // Public/advertised relay IP for XOR-RELAYED-ADDRESS
	ListenAddress    string // Local bind address for relay sockets (e.g. "0.0.0.0" or "127.0.0.1")
	UDPListenAddr    string // Optional UDP TURN listener (e.g. ":3478" or "127.0.0.1:0")
	TCPListenAddr    string // Optional TCP TURN listener (e.g. ":3478" or "127.0.0.1:0")
	TLSListenAddr    string // Optional TLS TURNS listener (e.g. ":5349")
	TLSConfig        *tls.Config
	MinPort          uint16
	MaxPort          uint16
	Permission       PermissionConfig
	MaxAllocsPerEP   int
	MaxAllocsPerCall int
	MaxAllocsPerAcct int
	BpsPerEndpoint   int
	BpsPerCall       int
	BpsPerAccount    int
	LoggerSink       func(scope, level, message string)
}

// Server supervises a pion/turn/v5 Server with allocation-level revocation,
// server-enforced hard lifetimes, per-endpoint/call/account quotas, and
// PermissionHandler installed across EVERY UDP, TCP, and TLS listener.
type Server struct {
	cfg         ServerConfig
	turnSrv     *turn.Server
	gen         *guardedRelayGenerator
	permHandler turn.PermissionHandler
	udpAddr     string
	tcpAddr     string
	tlsAddr     string
	closers     []io.Closer
	closeMu     sync.Mutex
	closed      bool
}

// PermissionHandler returns the effective TURN PermissionHandler installed on
// every listener (including auto-denied self/relay/host interface IPs).
func (s *Server) PermissionHandler() turn.PermissionHandler {
	if s == nil {
		return nil
	}
	return s.permHandler
}

func augmentSelfDeniedIPs(cfg ServerConfig) PermissionConfig {
	perm := cfg.Permission
	denied := make([]net.IP, 0, len(cfg.Permission.DeniedIPs)+16)
	denied = append(denied, cfg.Permission.DeniedIPs...)
	addIP := func(ip net.IP) {
		if ip == nil || ip.IsUnspecified() {
			return
		}
		if perm.AllowLoopbackForTest && ip.IsLoopback() {
			return
		}
		denied = append(denied, ip)
	}
	addHostPort := func(addr string) {
		addr = strings.TrimSpace(addr)
		if addr == "" {
			return
		}
		host := addr
		if h, _, err := net.SplitHostPort(addr); err == nil {
			host = h
		}
		if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
			addIP(ip)
		}
	}
	// Always deny Core's own TURN RelayAddress, listen addresses, and every
	// local host interface IP to prevent TURN-to-Core SSRF / relay-to-relay loops.
	addIP(cfg.RelayAddress)
	addHostPort(cfg.ListenAddress)
	addHostPort(cfg.UDPListenAddr)
	addHostPort(cfg.TCPListenAddr)
	addHostPort(cfg.TLSListenAddr)
	if ifAddrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range ifAddrs {
			switch v := a.(type) {
			case *net.IPNet:
				addIP(v.IP)
			case *net.IPAddr:
				addIP(v.IP)
			}
		}
	}
	perm.DeniedIPs = denied
	return perm
}

// Start creates and starts the embedded TURN relay server.
func Start(cfg ServerConfig) (*Server, error) {
	if cfg.Minter == nil {
		return nil, errors.New("CredentialMinter is required")
	}
	if cfg.RelayAddress == nil {
		return nil, errors.New("RelayAddress is required")
	}
	if strings.TrimSpace(cfg.ListenAddress) == "" {
		cfg.ListenAddress = "0.0.0.0"
	}
	if cfg.UDPListenAddr == "" && cfg.TCPListenAddr == "" && cfg.TLSListenAddr == "" {
		return nil, errors.New("at least one TURN listener (UDP, TCP, or TLS) is required")
	}
	if cfg.TLSListenAddr != "" && cfg.TLSConfig == nil {
		return nil, errors.New("TLSConfig is required when TLSListenAddr is set")
	}
	if cfg.MaxAllocsPerEP <= 0 {
		cfg.MaxAllocsPerEP = DefaultMaxAllocsPerEndpoint
	}
	if cfg.MaxAllocsPerCall <= 0 {
		cfg.MaxAllocsPerCall = DefaultMaxAllocsPerCall
	}
	if cfg.MaxAllocsPerAcct <= 0 {
		cfg.MaxAllocsPerAcct = DefaultMaxAllocsPerAccount
	}
	if cfg.BpsPerEndpoint <= 0 {
		cfg.BpsPerEndpoint = DefaultBandwidthBytesPerSecEndpoint
	}
	if cfg.BpsPerCall <= 0 {
		cfg.BpsPerCall = DefaultBandwidthBytesPerSecCall
	}
	if cfg.BpsPerAccount <= 0 {
		cfg.BpsPerAccount = DefaultBandwidthBytesPerSecAccount
	}

	var baseGen turn.RelayAddressGenerator
	if cfg.MinPort > 0 && cfg.MaxPort >= cfg.MinPort {
		baseGen = &turn.RelayAddressGeneratorPortRange{
			RelayAddress: cfg.RelayAddress,
			Address:      cfg.ListenAddress,
			MinPort:      cfg.MinPort,
			MaxPort:      cfg.MaxPort,
		}
	} else {
		baseGen = &turn.RelayAddressGeneratorStatic{
			RelayAddress: cfg.RelayAddress,
			Address:      cfg.ListenAddress,
		}
	}

	effectivePerm := augmentSelfDeniedIPs(cfg)
	basePermHandler := NewPermissionHandler(effectivePerm)
	var hairpinRelayAddr netip.Addr
	if addr, ok := netip.AddrFromSlice(cfg.RelayAddress); ok {
		unmapped := addr.Unmap()
		if unmapped.IsValid() && (!unmapped.IsLoopback() || cfg.Permission.AllowLoopbackForTest) {
			hairpinRelayAddr = unmapped
		}
	}
	gen := newGuardedRelayGenerator(cfg, baseGen, basePermHandler, hairpinRelayAddr)
	permHandler := func(clientAddr net.Addr, peerIP net.IP) bool {
		if basePermHandler(clientAddr, peerIP) {
			return true
		}
		return gen.hasActiveSameCallPeerOnRelay(clientAddr, peerIP)
	}

	srv := &Server{cfg: cfg, gen: gen, permHandler: permHandler}
	var packetConns []turn.PacketConnConfig
	var listeners []turn.ListenerConfig
	var urls []string

	cleanupOnErr := func() {
		for _, c := range srv.closers {
			_ = c.Close()
		}
	}

	if cfg.UDPListenAddr != "" {
		pc, err := net.ListenPacket("udp", cfg.UDPListenAddr)
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("listen TURN UDP %s: %w", cfg.UDPListenAddr, err)
		}
		srv.closers = append(srv.closers, pc)
		srv.udpAddr = pc.LocalAddr().String()
		if _, port, err := net.SplitHostPort(srv.udpAddr); err == nil {
			urls = append(urls, fmt.Sprintf("turn:%s:%s?transport=udp", cfg.RelayAddress.String(), port))
		}
		packetConns = append(packetConns, turn.PacketConnConfig{
			PacketConn:            pc,
			RelayAddressGenerator: gen,
			PermissionHandler:     permHandler,
		})
	}

	if cfg.TCPListenAddr != "" {
		ln, err := net.Listen("tcp", cfg.TCPListenAddr)
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("listen TURN TCP %s: %w", cfg.TCPListenAddr, err)
		}
		srv.closers = append(srv.closers, ln)
		srv.tcpAddr = ln.Addr().String()
		if _, port, err := net.SplitHostPort(srv.tcpAddr); err == nil {
			urls = append(urls, fmt.Sprintf("turn:%s:%s?transport=tcp", cfg.RelayAddress.String(), port))
		}
		listeners = append(listeners, turn.ListenerConfig{
			Listener:              ln,
			RelayAddressGenerator: gen,
			PermissionHandler:     permHandler,
		})
	}

	if cfg.TLSListenAddr != "" {
		ln, err := tls.Listen("tcp", cfg.TLSListenAddr, cfg.TLSConfig)
		if err != nil {
			cleanupOnErr()
			return nil, fmt.Errorf("listen TURN TLS %s: %w", cfg.TLSListenAddr, err)
		}
		srv.closers = append(srv.closers, ln)
		srv.tlsAddr = ln.Addr().String()
		if _, port, err := net.SplitHostPort(srv.tlsAddr); err == nil {
			urls = append(urls, fmt.Sprintf("turns:%s:%s?transport=tcp", cfg.RelayAddress.String(), port))
		}
		listeners = append(listeners, turn.ListenerConfig{
			Listener:              ln,
			RelayAddressGenerator: gen,
			PermissionHandler:     permHandler,
		})
	}

	if len(cfg.Minter.URLs()) == 0 && len(urls) > 0 {
		cfg.Minter.SetURLs(urls)
	}

	turnSrv, err := turn.NewServer(turn.ServerConfig{
		Realm:              cfg.Minter.Realm(),
		AuthHandler:        cfg.Minter.AuthHandler(),
		QuotaHandler:       gen.QuotaHandler,
		PacketConnConfigs:  packetConns,
		ListenerConfigs:    listeners,
		AllocationLifetime: MaxCredentialTTL,
		ChannelBindTimeout: MaxCredentialTTL,
		PermissionTimeout:  MaxCredentialTTL,
		LoggerFactory:      webrtcendpoint.NewRedactingLoggerFactory(cfg.LoggerSink),
	})
	if err != nil {
		cleanupOnErr()
		return nil, fmt.Errorf("start pion turn server: %w", err)
	}
	srv.turnSrv = turnSrv
	return srv, nil
}

// UDPAddr returns the bound local UDP address (empty if UDP disabled).
func (s *Server) UDPAddr() string { return s.udpAddr }

// TCPAddr returns the bound local TCP address (empty if TCP disabled).
func (s *Server) TCPAddr() string { return s.tcpAddr }

// TLSAddr returns the bound local TLS address (empty if TLS disabled).
func (s *Server) TLSAddr() string { return s.tlsAddr }

// RevokeEndpoint revokes the credential AND immediately closes all active
// relay sockets/ChannelData channels belonging to opaqueEndpointID.
func (s *Server) RevokeEndpoint(opaqueEndpointID string) int {
	s.cfg.Minter.RevokeEndpoint(opaqueEndpointID)
	return s.gen.revokeByEndpoint(opaqueEndpointID)
}

// RevokeCall revokes every credential for callID AND immediately closes all
// active TURN relay allocations / ChannelData channels for that call.
func (s *Server) RevokeCall(callID string) int {
	s.cfg.Minter.RevokeCall(callID)
	return s.gen.revokeByCall(callID)
}

// RevokeAccount revokes every credential for accountID AND immediately closes
// all active TURN allocations for that account.
func (s *Server) RevokeAccount(accountID string) int {
	s.cfg.Minter.RevokeAccount(accountID)
	return s.gen.revokeByAccount(accountID)
}

// ActiveAllocations returns the total count of currently open relay allocations.
func (s *Server) ActiveAllocations() int {
	return s.gen.activeCount()
}

// BlockedPeerPackets returns the count of relay packets dropped by port-level
// same-call peer isolation on self/denied relay host IPs.
func (s *Server) BlockedPeerPackets() uint64 {
	if s == nil || s.gen == nil {
		return 0
	}
	return s.gen.blockedPeerPackets.Load()
}

// RelayIPsForEndpoint returns the set of active relay IPs allocated to
// opaqueEndpointID (used by Core's relay_only SDP/ICE sanitizer).
func (s *Server) RelayIPsForEndpoint(opaqueEndpointID string) map[string]struct{} {
	return s.gen.relayIPsForEndpoint(opaqueEndpointID)
}

// Close shuts down the TURN server and closes all active relay allocations.
func (s *Server) Close() error {
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()

	s.gen.closeAll()
	var err error
	if s.turnSrv != nil {
		err = s.turnSrv.Close()
	}
	for _, c := range s.closers {
		_ = c.Close()
	}
	return err
}

// guardedRelayGenerator wraps a RelayAddressGenerator to enforce allocation
// quotas, per-endpoint/call/account bandwidth limits, hard grant expiry, and
// immediate allocation-level revocation across UDP/TCP/TLS listeners.
type guardedRelayGenerator struct {
	cfg              ServerConfig
	base             turn.RelayAddressGenerator
	basePerm         turn.PermissionHandler
	hairpinRelayAddr netip.Addr
	localHostAddrs   map[netip.Addr]struct{}

	mu              sync.Mutex
	nextID          uint64
	allocs          map[uint64]*trackedAllocation
	clientKeyOpaque map[string]string
	byRelayAddrPort map[netip.AddrPort]*trackedAllocation
	epCount         map[string]int
	callCount       map[string]int
	acctCount       map[string]int
	epLimiters      map[string]*rate.Limiter
	callLimiters    map[string]*rate.Limiter
	acctLimiters    map[string]*rate.Limiter

	blockedPeerPackets atomic.Uint64
}

type trackedAllocation struct {
	id               uint64
	opaqueID         string
	callID           string
	accountID        string
	relayIP          string
	relayAddr        netip.Addr
	relayPort        uint16
	localHairpinAddr *net.UDPAddr
	expiresAt        time.Time
	conn             *guardedPacketConn
	closer           io.Closer
	expiryStop       func()
}

func normalizeAddrIPPort(addr net.Addr) (netip.Addr, uint16, bool) {
	if addr == nil {
		return netip.Addr{}, 0, false
	}
	switch v := addr.(type) {
	case *net.UDPAddr:
		if v == nil || v.IP == nil || v.Port < 0 || v.Port > 65535 {
			return netip.Addr{}, 0, false
		}
		a, ok := netip.AddrFromSlice(v.IP)
		if !ok {
			return netip.Addr{}, 0, false
		}
		u := a.Unmap()
		if !u.IsValid() {
			return netip.Addr{}, 0, false
		}
		return u, uint16(v.Port), true
	case *net.TCPAddr:
		if v == nil || v.IP == nil || v.Port < 0 || v.Port > 65535 {
			return netip.Addr{}, 0, false
		}
		a, ok := netip.AddrFromSlice(v.IP)
		if !ok {
			return netip.Addr{}, 0, false
		}
		u := a.Unmap()
		if !u.IsValid() {
			return netip.Addr{}, 0, false
		}
		return u, uint16(v.Port), true
	default:
		host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr.String()))
		if err != nil {
			return netip.Addr{}, 0, false
		}
		a, err := netip.ParseAddr(strings.Trim(host, "[]"))
		if err != nil {
			return netip.Addr{}, 0, false
		}
		u := a.Unmap()
		if !u.IsValid() {
			return netip.Addr{}, 0, false
		}
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 0 || p > 65535 {
			return netip.Addr{}, 0, false
		}
		return u, uint16(p), true
	}
}

func normalizeClientKey(addr net.Addr) string {
	ip, port, ok := normalizeAddrIPPort(addr)
	if !ok || port == 0 {
		return ""
	}
	netName := strings.ToLower(strings.TrimSpace(addr.Network()))
	switch netName {
	case "udp", "udp4", "udp6":
		netName = "udp"
	case "tcp", "tcp4", "tcp6":
		netName = "tcp"
	}
	return netName + "|" + ip.String() + ":" + strconv.Itoa(int(port))
}

func collectLocalHostAddrs(cfg ServerConfig, hairpinRelayAddr netip.Addr) map[netip.Addr]struct{} {
	addrs := map[netip.Addr]struct{}{
		netip.MustParseAddr("127.0.0.1"): {},
		netip.MustParseAddr("::1"):       {},
	}
	addIP := func(ip net.IP) {
		if ip == nil {
			return
		}
		if a, ok := netip.AddrFromSlice(ip); ok {
			u := a.Unmap()
			if u.IsValid() && !u.IsUnspecified() {
				addrs[u] = struct{}{}
			}
		}
	}
	if hairpinRelayAddr.IsValid() {
		addrs[hairpinRelayAddr] = struct{}{}
	}
	if host := strings.TrimSpace(cfg.ListenAddress); host != "" {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		addIP(net.ParseIP(strings.Trim(host, "[]")))
	}
	if ifAddrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range ifAddrs {
			switch v := a.(type) {
			case *net.IPNet:
				addIP(v.IP)
			case *net.IPAddr:
				addIP(v.IP)
			}
		}
	}
	return addrs
}

func newGuardedRelayGenerator(cfg ServerConfig, base turn.RelayAddressGenerator, basePerm turn.PermissionHandler, hairpinRelayAddr netip.Addr) *guardedRelayGenerator {
	return &guardedRelayGenerator{
		cfg:              cfg,
		base:             base,
		basePerm:         basePerm,
		hairpinRelayAddr: hairpinRelayAddr,
		localHostAddrs:   collectLocalHostAddrs(cfg, hairpinRelayAddr),
		allocs:           make(map[uint64]*trackedAllocation),
		clientKeyOpaque:  make(map[string]string),
		byRelayAddrPort:  make(map[netip.AddrPort]*trackedAllocation),
		epCount:          make(map[string]int),
		callCount:        make(map[string]int),
		acctCount:        make(map[string]int),
		epLimiters:       make(map[string]*rate.Limiter),
		callLimiters:     make(map[string]*rate.Limiter),
		acctLimiters:     make(map[string]*rate.Limiter),
	}
}

func (g *guardedRelayGenerator) isLocalHostAddr(a netip.Addr) bool {
	u := a.Unmap()
	if !u.IsValid() {
		return false
	}
	if u.IsLoopback() {
		return true
	}
	_, ok := g.localHostAddrs[u]
	return ok
}

func (g *guardedRelayGenerator) Validate() error {
	return g.base.Validate()
}

func (g *guardedRelayGenerator) QuotaHandler(userIDOrUsername, _ string, srcAddr net.Addr) bool {
	opaqueID := userIDOrUsername
	if sep := strings.IndexByte(opaqueID, ':'); sep >= 0 {
		opaqueID = opaqueID[sep+1:]
	}
	if opaqueID == "" {
		return false
	}
	grant, ok := g.cfg.Minter.Lookup(opaqueID)
	if !ok || grant.Revoked || !g.cfg.Minter.now().UTC().Before(grant.ExpiresAt) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	allowed := g.epCount[grant.OpaqueEndpointID] < g.cfg.MaxAllocsPerEP &&
		g.callCount[grant.CallID] < g.cfg.MaxAllocsPerCall &&
		g.acctCount[grant.AccountID] < g.cfg.MaxAllocsPerAcct
	if allowed {
		if ck := normalizeClientKey(srcAddr); ck != "" {
			g.clientKeyOpaque[ck] = grant.OpaqueEndpointID
		}
	}
	return allowed
}

func (g *guardedRelayGenerator) AllocatePacketConn(cfg turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	grant, ok := g.cfg.Minter.Lookup(cfg.UserID)
	now := g.cfg.Minter.now().UTC()
	if !ok || grant.Revoked || !now.Before(grant.ExpiresAt) {
		return nil, nil, errors.New("TURN allocation denied: grant missing, expired, or revoked")
	}

	g.mu.Lock()
	if g.epCount[grant.OpaqueEndpointID] >= g.cfg.MaxAllocsPerEP ||
		g.callCount[grant.CallID] >= g.cfg.MaxAllocsPerCall ||
		g.acctCount[grant.AccountID] >= g.cfg.MaxAllocsPerAcct {
		g.mu.Unlock()
		return nil, nil, errors.New("TURN allocation quota exceeded")
	}
	epLim, callLim, acctLim := g.limitersLocked(grant)
	g.mu.Unlock()

	rawConn, relayAddr, err := g.base.AllocatePacketConn(cfg)
	if err != nil {
		return nil, nil, err
	}

	// Enforce server-side hard lifetime cap regardless of client Refresh requests.
	_ = rawConn.SetDeadline(grant.ExpiresAt)

	rAddr, rPort, rOK := normalizeAddrIPPort(relayAddr)
	relayIP := ""
	if rOK {
		relayIP = rAddr.String()
	} else if udpAddr, ok := relayAddr.(*net.UDPAddr); ok && udpAddr.IP != nil {
		relayIP = udpAddr.IP.String()
	}

	var localHairpinAddr *net.UDPAddr
	if rPort > 0 {
		// Derive local kernel delivery IP from cfg.ListenAddress rather than rawConn.LocalAddr(),
		// because pion/turn/v5's RelayAddressGeneratorStatic mutates conn.LocalAddr().(*net.UDPAddr).IP
		// in place to cfg.RelayAddress!
		listenHost := strings.TrimSpace(g.cfg.ListenAddress)
		if h, _, splitErr := net.SplitHostPort(listenHost); splitErr == nil {
			listenHost = h
		}
		listenIP := net.ParseIP(strings.Trim(listenHost, "[]"))
		if listenIP != nil && !listenIP.IsUnspecified() {
			localHairpinAddr = &net.UDPAddr{IP: listenIP, Port: int(rPort)}
		} else if rOK && rAddr.Is6() {
			localHairpinAddr = &net.UDPAddr{IP: net.IPv6loopback, Port: int(rPort)}
		} else {
			localHairpinAddr = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(rPort)}
		}
	}

	g.mu.Lock()
	g.nextID++
	allocID := g.nextID
	wrapped := &guardedPacketConn{
		PacketConn:     rawConn,
		gen:            g,
		allocID:        allocID,
		expiresAt:      grant.ExpiresAt,
		now:            g.cfg.Minter.now,
		epLim:          epLim,
		callLim:        callLim,
		acctLim:        acctLim,
		hairpinCredits: make(map[uint16]int),
	}
	ttl := time.Until(grant.ExpiresAt)
	if ttl < time.Millisecond {
		ttl = time.Millisecond
	}
	timer := time.AfterFunc(ttl, func() {
		_ = wrapped.Close()
	})
	rec := &trackedAllocation{
		id:               allocID,
		opaqueID:         grant.OpaqueEndpointID,
		callID:           grant.CallID,
		accountID:        grant.AccountID,
		relayIP:          relayIP,
		relayAddr:        rAddr,
		relayPort:        rPort,
		localHairpinAddr: localHairpinAddr,
		expiresAt:        grant.ExpiresAt,
		conn:             wrapped,
		closer:           wrapped,
		expiryStop:       func() { timer.Stop() },
	}
	g.allocs[allocID] = rec
	if rOK && rPort > 0 {
		g.byRelayAddrPort[netip.AddrPortFrom(rAddr, rPort)] = rec
	}
	g.epCount[grant.OpaqueEndpointID]++
	g.callCount[grant.CallID]++
	g.acctCount[grant.AccountID]++
	g.mu.Unlock()

	return wrapped, relayAddr, nil
}

func (g *guardedRelayGenerator) AllocateListener(cfg turn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	// Disable inbound TCP peer listeners (RFC 6062) on voice relay; voice uses UDP peer legs.
	return nil, nil, errors.New("TURN TCP peer listeners are disabled")
}

func (g *guardedRelayGenerator) AllocateConn(cfg turn.AllocateConnConfig) (net.Conn, error) {
	// Disable RFC 6062 outbound TCP Connect proxying to prevent TURN-based SSRF.
	return nil, errors.New("TURN RFC 6062 TCP connect is disabled")
}

func (g *guardedRelayGenerator) limitersLocked(grant CredentialGrant) (*rate.Limiter, *rate.Limiter, *rate.Limiter) {
	epLim := g.epLimiters[grant.OpaqueEndpointID]
	if epLim == nil {
		epLim = rate.NewLimiter(rate.Limit(g.cfg.BpsPerEndpoint), defaultBandwidthBurstBytes)
		g.epLimiters[grant.OpaqueEndpointID] = epLim
	}
	callLim := g.callLimiters[grant.CallID]
	if callLim == nil {
		callLim = rate.NewLimiter(rate.Limit(g.cfg.BpsPerCall), defaultBandwidthBurstBytes)
		g.callLimiters[grant.CallID] = callLim
	}
	acctLim := g.acctLimiters[grant.AccountID]
	if acctLim == nil {
		acctLim = rate.NewLimiter(rate.Limit(g.cfg.BpsPerAccount), defaultBandwidthBurstBytes)
		g.acctLimiters[grant.AccountID] = acctLim
	}
	return epLim, callLim, acctLim
}

func (g *guardedRelayGenerator) untrack(allocID uint64) {
	g.mu.Lock()
	rec, ok := g.allocs[allocID]
	if !ok {
		g.mu.Unlock()
		return
	}
	delete(g.allocs, allocID)
	if rec.relayAddr.IsValid() && rec.relayPort > 0 {
		ap := netip.AddrPortFrom(rec.relayAddr, rec.relayPort)
		if cur := g.byRelayAddrPort[ap]; cur != nil && cur.id == allocID {
			delete(g.byRelayAddrPort, ap)
		}
	}
	if g.epCount[rec.opaqueID]--; g.epCount[rec.opaqueID] <= 0 {
		delete(g.epCount, rec.opaqueID)
		delete(g.epLimiters, rec.opaqueID)
		for ck, oid := range g.clientKeyOpaque {
			if oid == rec.opaqueID {
				delete(g.clientKeyOpaque, ck)
			}
		}
	}
	if g.callCount[rec.callID]--; g.callCount[rec.callID] <= 0 {
		delete(g.callCount, rec.callID)
		delete(g.callLimiters, rec.callID)
	}
	if g.acctCount[rec.accountID]--; g.acctCount[rec.accountID] <= 0 {
		delete(g.acctCount, rec.accountID)
		delete(g.acctLimiters, rec.accountID)
	}
	g.mu.Unlock()
	if rec.expiryStop != nil {
		rec.expiryStop()
	}
}

func (g *guardedRelayGenerator) revokeMatching(match func(*trackedAllocation) bool) int {
	g.mu.Lock()
	var victims []*trackedAllocation
	for _, rec := range g.allocs {
		if match(rec) {
			victims = append(victims, rec)
		}
	}
	g.mu.Unlock()
	for _, v := range victims {
		_ = v.closer.Close()
	}
	return len(victims)
}

func (g *guardedRelayGenerator) revokeByEndpoint(opaqueID string) int {
	return g.revokeMatching(func(r *trackedAllocation) bool { return r.opaqueID == opaqueID })
}

func (g *guardedRelayGenerator) revokeByCall(callID string) int {
	return g.revokeMatching(func(r *trackedAllocation) bool { return r.callID == callID })
}

func (g *guardedRelayGenerator) revokeByAccount(accountID string) int {
	return g.revokeMatching(func(r *trackedAllocation) bool { return r.accountID == accountID })
}

func (g *guardedRelayGenerator) closeAll() {
	g.revokeMatching(func(*trackedAllocation) bool { return true })
}

func (g *guardedRelayGenerator) activeCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.allocs)
}

func (g *guardedRelayGenerator) relayIPsForEndpoint(opaqueID string) map[string]struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]struct{})
	for _, rec := range g.allocs {
		if rec.opaqueID == opaqueID && rec.relayIP != "" {
			out[rec.relayIP] = struct{}{}
		}
	}
	return out
}

type guardedPacketConn struct {
	net.PacketConn
	gen       *guardedRelayGenerator
	allocID   uint64
	expiresAt time.Time
	now       func() time.Time
	epLim     *rate.Limiter
	callLim   *rate.Limiter
	acctLim   *rate.Limiter
	closed    atomic.Bool

	hairpinMu      sync.Mutex
	hairpinCredits map[uint16]int
}

func (c *guardedPacketConn) addHairpinCredit(senderPort uint16) {
	if senderPort == 0 {
		return
	}
	c.hairpinMu.Lock()
	if cur := c.hairpinCredits[senderPort]; cur < 256 {
		c.hairpinCredits[senderPort] = cur + 1
	}
	c.hairpinMu.Unlock()
}

func (c *guardedPacketConn) rollbackHairpinCredit(senderPort uint16) {
	if senderPort == 0 {
		return
	}
	c.hairpinMu.Lock()
	if cur := c.hairpinCredits[senderPort]; cur > 1 {
		c.hairpinCredits[senderPort] = cur - 1
	} else {
		delete(c.hairpinCredits, senderPort)
	}
	c.hairpinMu.Unlock()
}

func (c *guardedPacketConn) consumeHairpinCredit(senderPort uint16) bool {
	if senderPort == 0 {
		return false
	}
	c.hairpinMu.Lock()
	defer c.hairpinMu.Unlock()
	cur := c.hairpinCredits[senderPort]
	if cur <= 0 {
		return false
	}
	if cur == 1 {
		delete(c.hairpinCredits, senderPort)
	} else {
		c.hairpinCredits[senderPort] = cur - 1
	}
	return true
}

func (c *guardedPacketConn) checkQuota(n int) bool {
	if c.closed.Load() || !c.now().UTC().Before(c.expiresAt) {
		_ = c.Close()
		return false
	}
	if n <= 0 {
		return true
	}
	if n > defaultBandwidthBurstBytes {
		n = defaultBandwidthBurstBytes
	}
	now := time.Now()
	return c.epLim.AllowN(now, n) && c.callLim.AllowN(now, n) && c.acctLim.AllowN(now, n)
}

func (g *guardedRelayGenerator) hasActiveSameCallPeerOnRelay(clientAddr net.Addr, peerIP net.IP) bool {
	if !g.hairpinRelayAddr.IsValid() || peerIP == nil {
		return false
	}
	pAddr, ok := netip.AddrFromSlice(peerIP)
	if !ok || pAddr.Unmap() != g.hairpinRelayAddr {
		return false
	}
	ck := normalizeClientKey(clientAddr)
	if ck == "" {
		return false
	}
	now := g.cfg.Minter.now().UTC()
	type pair struct {
		selfOpaque string
		peerOpaque string
	}
	var candidates []pair
	g.mu.Lock()
	selfOpaque := g.clientKeyOpaque[ck]
	if selfOpaque != "" {
		seenCall := make(map[string]struct{})
		for _, self := range g.allocs {
			if self.opaqueID != selfOpaque || !now.Before(self.expiresAt) {
				continue
			}
			if _, dup := seenCall[self.callID]; dup {
				continue
			}
			seenCall[self.callID] = struct{}{}
			for _, peer := range g.allocs {
				if peer.callID == self.callID &&
					peer.opaqueID != selfOpaque &&
					peer.relayAddr == g.hairpinRelayAddr &&
					peer.relayPort > 0 &&
					now.Before(peer.expiresAt) {
					candidates = append(candidates, pair{selfOpaque: selfOpaque, peerOpaque: peer.opaqueID})
				}
			}
		}
	}
	g.mu.Unlock()
	for _, c := range candidates {
		sg, sok := g.cfg.Minter.Lookup(c.selfOpaque)
		pg, pok := g.cfg.Minter.Lookup(c.peerOpaque)
		if sok && pok && !sg.Revoked && !pg.Revoked && now.Before(sg.ExpiresAt) && now.Before(pg.ExpiresAt) {
			return true
		}
	}
	return false
}

type peerPacketDecision uint8

const (
	peerPacketDenied peerPacketDecision = iota
	peerPacketExternal
	peerPacketHairpin
)

func (g *guardedRelayGenerator) isBasePermAllowed(peer net.Addr) bool {
	pAddr, pPort, ok := normalizeAddrIPPort(peer)
	if !ok || pPort == 0 {
		return false
	}
	return g.basePerm != nil && g.basePerm(nil, pAddr.AsSlice())
}

func (g *guardedRelayGenerator) resolveSameCallHairpin(allocID uint64, pAddr netip.Addr, pPort uint16) (*guardedPacketConn, uint16, *net.UDPAddr, bool) {
	if !g.hairpinRelayAddr.IsValid() || pAddr != g.hairpinRelayAddr || pPort == 0 {
		return nil, 0, nil, false
	}
	now := g.cfg.Minter.now().UTC()
	g.mu.Lock()
	self := g.allocs[allocID]
	target := g.byRelayAddrPort[netip.AddrPortFrom(pAddr, pPort)]
	var selfOpaque, selfCall, targetOpaque, targetCall string
	var selfExp, targetExp time.Time
	var selfPort uint16
	var targetConn *guardedPacketConn
	var targetLocal *net.UDPAddr
	matched := self != nil && target != nil &&
		target.callID == self.callID &&
		target.opaqueID != self.opaqueID &&
		now.Before(self.expiresAt) &&
		now.Before(target.expiresAt) &&
		target.conn != nil &&
		target.localHairpinAddr != nil
	if matched {
		selfOpaque, selfCall, selfExp, selfPort = self.opaqueID, self.callID, self.expiresAt, self.relayPort
		targetOpaque, targetCall, targetExp = target.opaqueID, target.callID, target.expiresAt
		targetConn, targetLocal = target.conn, target.localHairpinAddr
	}
	g.mu.Unlock()
	if !matched || selfCall == "" || targetCall != selfCall || !now.Before(selfExp) || !now.Before(targetExp) {
		return nil, 0, nil, false
	}
	sg, sok := g.cfg.Minter.Lookup(selfOpaque)
	pg, pok := g.cfg.Minter.Lookup(targetOpaque)
	if !sok || !pok || sg.Revoked || pg.Revoked || !now.Before(sg.ExpiresAt) || !now.Before(pg.ExpiresAt) {
		return nil, 0, nil, false
	}
	return targetConn, selfPort, targetLocal, true
}

func (g *guardedRelayGenerator) resolveOutboundPacketPeer(allocID uint64, peer net.Addr) (peerPacketDecision, *guardedPacketConn, uint16, *net.UDPAddr) {
	pAddr, pPort, ok := normalizeAddrIPPort(peer)
	if !ok || pPort == 0 {
		g.blockedPeerPackets.Add(1)
		return peerPacketDenied, nil, 0, nil
	}
	if g.basePerm != nil && g.basePerm(nil, pAddr.AsSlice()) {
		return peerPacketExternal, nil, 0, nil
	}
	if targetConn, selfPort, targetLocal, ok := g.resolveSameCallHairpin(allocID, pAddr, pPort); ok {
		return peerPacketHairpin, targetConn, selfPort, targetLocal
	}
	g.blockedPeerPackets.Add(1)
	return peerPacketDenied, nil, 0, nil
}

func (c *guardedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	decision, targetConn, selfPort, targetLocal := c.gen.resolveOutboundPacketPeer(c.allocID, addr)
	switch decision {
	case peerPacketDenied:
		// Drop prohibited self/non-peer packets without leaking socket state or crashing the relay loop.
		return len(p), nil
	case peerPacketHairpin:
		if !c.checkQuota(len(p)) {
			return len(p), nil
		}
		targetConn.addHairpinCredit(selfPort)
		n, err := c.PacketConn.WriteTo(p, targetLocal)
		if err != nil {
			targetConn.rollbackHairpinCredit(selfPort)
		}
		return n, err
	default:
		if !c.checkQuota(len(p)) {
			// Drop excess bandwidth packets cleanly without leaking allocation state.
			return len(p), nil
		}
		return c.PacketConn.WriteTo(p, addr)
	}
}

func (c *guardedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := c.PacketConn.ReadFrom(p)
		if err != nil {
			return n, addr, err
		}
		srcAddr, srcPort, ok := normalizeAddrIPPort(addr)
		if ok && srcPort > 0 && c.gen.hairpinRelayAddr.IsValid() && c.gen.isLocalHostAddr(srcAddr) && c.consumeHairpinCredit(srcPort) {
			if _, _, _, valid := c.gen.resolveSameCallHairpin(c.allocID, c.gen.hairpinRelayAddr, srcPort); valid {
				if !c.checkQuota(n) {
					if c.closed.Load() {
						return 0, nil, net.ErrClosed
					}
				}
				return n, &net.UDPAddr{IP: net.IP(c.gen.hairpinRelayAddr.AsSlice()), Port: int(srcPort)}, nil
			}
			c.gen.blockedPeerPackets.Add(1)
			if c.closed.Load() {
				return 0, nil, net.ErrClosed
			}
			continue
		}
		if !c.gen.isBasePermAllowed(addr) {
			c.gen.blockedPeerPackets.Add(1)
			if c.closed.Load() {
				return 0, nil, net.ErrClosed
			}
			continue
		}
		if !c.checkQuota(n) {
			// If closed/expired, fail read loop immediately so allocation tears down.
			if c.closed.Load() {
				return 0, nil, net.ErrClosed
			}
		}
		return n, addr, nil
	}
}

func (c *guardedPacketConn) Close() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	c.gen.untrack(c.allocID)
	return c.PacketConn.Close()
}
