package webrtcendpoint

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
)

var (
	// ErrNetworkIsolated indicates all candidate interfaces or target routes
	// were rejected by the fail-closed 4G isolation policy.
	ErrNetworkIsolated = errors.New("webrtc network blocked by isolation policy")
)

// NetworkPolicy defines fail-closed 4G isolation, OS socket binding, and
// custom DNS resolution callbacks injected into Pion via a restricted
// transport/v5.Net + SettingEngine filters.
type NetworkPolicy struct {
	// InterfaceFilter returns true ONLY for approved non-isolated network
	// interfaces (e.g. excluding isolated Windows WWAN, Linux 0x4d4444/cellular,
	// or macOS cellular PPP interfaces). Nil accepts all non-loopback interfaces
	// (plus loopback when AllowLoopback is true).
	InterfaceFilter func(name string) bool

	// LocalIPFilter returns true ONLY for approved local IP addresses.
	LocalIPFilter func(ip net.IP) bool

	// RemoteIPFilter returns true ONLY for approved remote peer/TURN IPs.
	RemoteIPFilter func(ip net.IP) bool

	// BindSocketControl is installed on EVERY net.Dialer.Control and
	// net.ListenConfig.Control BEFORE connect/bind/send so TURN UDP/TCP/TLS
	// sockets also bind to the approved non-4G OS interface or Android Network
	// (Windows IP_UNICAST_IF, Linux SO_BINDTODEVICE, macOS IP_BOUND_IF,
	// Android Network.bindSocket).
	BindSocketControl func(network, address string, c syscall.RawConn) error

	// LookupIP replaces default OS DNS resolution (e.g. Android per-runtime
	// Network.getAllByName DnsBridge) with ZERO fallback to net.DefaultResolver.
	LookupIP func(ctx context.Context, network, host string) ([]net.IP, error)

	// AllowLoopback permits loopback (127.0.0.1 / ::1) candidates and dials.
	// MUST remain false in production; set true only in local loopback tests.
	AllowLoopback bool

	// RequireApprovedInterface fails closed when InterfaceFilter is installed
	// and zero non-loopback interfaces pass the filter (preventing packets
	// from leaking onto an isolated 4G default route when Wi-Fi drops).
	RequireApprovedInterface bool
}

// RestrictedNet implements pion/transport/v5.Net with fail-closed interface
// filtering, remote/local IP filtering, OS socket binding on all dials/listens
// (including TURN UDP/TCP/TLS), and non-fallback DNS resolution.
type RestrictedNet struct {
	base   transport.Net
	policy NetworkPolicy
}

// NewRestrictedNet wraps stdnet.NewNet() with policy enforcement.
func NewRestrictedNet(policy NetworkPolicy) (*RestrictedNet, error) {
	base, err := stdnet.NewNet()
	if err != nil {
		return nil, fmt.Errorf("init stdnet: %w", err)
	}
	return &RestrictedNet{base: base, policy: policy}, nil
}

// NewRestrictedNetWithBase wraps a custom transport.Net (useful in unit tests).
func NewRestrictedNetWithBase(base transport.Net, policy NetworkPolicy) (*RestrictedNet, error) {
	if base == nil {
		return NewRestrictedNet(policy)
	}
	return &RestrictedNet{base: base, policy: policy}, nil
}

func (n *RestrictedNet) interfaceAllowed(iface *transport.Interface) bool {
	if iface == nil {
		return false
	}
	isLoopback := iface.Flags&net.FlagLoopback != 0
	if isLoopback && !n.policy.AllowLoopback {
		return false
	}
	if n.policy.InterfaceFilter != nil && !n.policy.InterfaceFilter(iface.Name) {
		return false
	}
	return true
}

func (n *RestrictedNet) localIPAllowed(ip net.IP) bool {
	if ip == nil || ip.IsUnspecified() {
		return true
	}
	// RFC 8445 §5.1.1.1: exclude link-local (fe80::/10, 169.254.0.0/16) and
	// multicast addresses from ICE gathering/binding so zoneless SDP link-local
	// pairs cannot wedge ICE nomination on multi-interface hosts.
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.IsLoopback() && !n.policy.AllowLoopback {
		return false
	}
	if n.policy.LocalIPFilter != nil && !n.policy.LocalIPFilter(ip) {
		return false
	}
	return true
}

func (n *RestrictedNet) remoteIPAllowed(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.IsLoopback() && !n.policy.AllowLoopback {
		return false
	}
	if n.policy.RemoteIPFilter != nil && !n.policy.RemoteIPFilter(ip) {
		return false
	}
	return true
}

func (n *RestrictedNet) ensureApprovedRouteExists() error {
	if !n.policy.RequireApprovedInterface {
		return nil
	}
	ifaces, err := n.Interfaces()
	if err != nil {
		return fmt.Errorf("%w: %v", ErrNetworkIsolated, err)
	}
	if len(ifaces) == 0 {
		return fmt.Errorf("%w: no approved non-isolated network interface available", ErrNetworkIsolated)
	}
	return nil
}

func (n *RestrictedNet) Interfaces() ([]*transport.Interface, error) {
	all, err := n.base.Interfaces()
	if err != nil {
		return nil, err
	}
	filtered := make([]*transport.Interface, 0, len(all))
	for _, iface := range all {
		if !n.interfaceAllowed(iface) {
			continue
		}
		addrs, addrErr := iface.Addrs()
		if addrErr != nil {
			continue
		}
		clone := transport.NewInterface(iface.Interface)
		keptAddrs := 0
		for _, a := range addrs {
			ip := extractIPFromAddr(a)
			if ip != nil && !n.localIPAllowed(ip) {
				continue
			}
			clone.AddAddress(a)
			keptAddrs++
		}
		if keptAddrs > 0 {
			filtered = append(filtered, clone)
		}
	}
	return filtered, nil
}

func (n *RestrictedNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	ifaces, err := n.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, iface := range ifaces {
		if iface.Index == index {
			return iface, nil
		}
	}
	return nil, ErrNetworkIsolated
}

func (n *RestrictedNet) InterfaceByName(name string) (*transport.Interface, error) {
	ifaces, err := n.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, iface := range ifaces {
		if iface.Name == name {
			return iface, nil
		}
	}
	return nil, ErrNetworkIsolated
}

func (n *RestrictedNet) ListenPacket(network, address string) (net.PacketConn, error) {
	if err := n.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	if host, _, err := net.SplitHostPort(address); err == nil && host != "" {
		if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && !n.localIPAllowed(ip) {
			return nil, fmt.Errorf("%w: local listen ip denied", ErrNetworkIsolated)
		}
	}
	if n.policy.BindSocketControl != nil {
		lc := net.ListenConfig{Control: n.policy.BindSocketControl}
		return lc.ListenPacket(context.Background(), network, address)
	}
	return n.base.ListenPacket(network, address)
}

func (n *RestrictedNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	if err := n.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	if locAddr != nil && !n.localIPAllowed(locAddr.IP) {
		return nil, fmt.Errorf("%w: local udp ip denied", ErrNetworkIsolated)
	}
	if n.policy.BindSocketControl != nil {
		addrStr := ":0"
		if locAddr != nil {
			addrStr = locAddr.String()
		}
		lc := net.ListenConfig{Control: n.policy.BindSocketControl}
		pc, err := lc.ListenPacket(context.Background(), network, addrStr)
		if err != nil {
			return nil, err
		}
		uc, ok := pc.(*net.UDPConn)
		if !ok {
			_ = pc.Close()
			return nil, errors.New("expected *net.UDPConn from ListenPacket")
		}
		return uc, nil
	}
	return n.base.ListenUDP(network, locAddr)
}

func (n *RestrictedNet) ListenTCP(network string, laddr *net.TCPAddr) (transport.TCPListener, error) {
	if err := n.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	if laddr != nil && !n.localIPAllowed(laddr.IP) {
		return nil, fmt.Errorf("%w: local tcp ip denied", ErrNetworkIsolated)
	}
	if n.policy.BindSocketControl != nil {
		addrStr := ":0"
		if laddr != nil {
			addrStr = laddr.String()
		}
		lc := net.ListenConfig{Control: n.policy.BindSocketControl}
		ln, err := lc.Listen(context.Background(), network, addrStr)
		if err != nil {
			return nil, err
		}
		tl, ok := ln.(*net.TCPListener)
		if !ok {
			_ = ln.Close()
			return nil, errors.New("expected *net.TCPListener from Listen")
		}
		return &tcpListenerAdapter{TCPListener: tl}, nil
	}
	return n.base.ListenTCP(network, laddr)
}

func (n *RestrictedNet) Dial(network, address string) (net.Conn, error) {
	return n.dialContext(context.Background(), &net.Dialer{Timeout: 10 * time.Second}, network, address)
}

func (n *RestrictedNet) DialUDP(network string, laddr, raddr *net.UDPAddr) (transport.UDPConn, error) {
	if err := n.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	if laddr != nil && !n.localIPAllowed(laddr.IP) {
		return nil, fmt.Errorf("%w: local udp dial ip denied", ErrNetworkIsolated)
	}
	if raddr == nil || !n.remoteIPAllowed(raddr.IP) {
		return nil, fmt.Errorf("%w: remote udp ip denied", ErrNetworkIsolated)
	}
	if n.policy.BindSocketControl != nil {
		d := &net.Dialer{
			Timeout:   10 * time.Second,
			LocalAddr: laddr,
			Control:   n.policy.BindSocketControl,
		}
		c, err := d.DialContext(context.Background(), network, raddr.String())
		if err != nil {
			return nil, err
		}
		uc, ok := c.(*net.UDPConn)
		if !ok {
			_ = c.Close()
			return nil, errors.New("expected *net.UDPConn from DialContext")
		}
		return uc, nil
	}
	return n.base.DialUDP(network, laddr, raddr)
}

func (n *RestrictedNet) DialTCP(network string, laddr, raddr *net.TCPAddr) (transport.TCPConn, error) {
	if err := n.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	if laddr != nil && !n.localIPAllowed(laddr.IP) {
		return nil, fmt.Errorf("%w: local tcp dial ip denied", ErrNetworkIsolated)
	}
	if raddr == nil || !n.remoteIPAllowed(raddr.IP) {
		return nil, fmt.Errorf("%w: remote tcp ip denied", ErrNetworkIsolated)
	}
	if n.policy.BindSocketControl != nil {
		d := &net.Dialer{
			Timeout:   10 * time.Second,
			LocalAddr: laddr,
			Control:   n.policy.BindSocketControl,
		}
		c, err := d.DialContext(context.Background(), network, raddr.String())
		if err != nil {
			return nil, err
		}
		tc, ok := c.(*net.TCPConn)
		if !ok {
			_ = c.Close()
			return nil, errors.New("expected *net.TCPConn from DialContext")
		}
		return tc, nil
	}
	return n.base.DialTCP(network, laddr, raddr)
}

func (n *RestrictedNet) ResolveIPAddr(network, address string) (*net.IPAddr, error) {
	ip, err := n.resolveSingleIP(context.Background(), network, address)
	if err != nil {
		return nil, err
	}
	return &net.IPAddr{IP: ip}, nil
}

func (n *RestrictedNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("invalid udp port %q", portStr)
	}
	if host == "" {
		return &net.UDPAddr{Port: port}, nil
	}
	ip, err := n.resolveSingleIP(context.Background(), network, host)
	if err != nil {
		return nil, err
	}
	return &net.UDPAddr{IP: ip, Port: port}, nil
}

func (n *RestrictedNet) ResolveTCPAddr(network, address string) (*net.TCPAddr, error) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("invalid tcp port %q", portStr)
	}
	if host == "" {
		return &net.TCPAddr{Port: port}, nil
	}
	ip, err := n.resolveSingleIP(context.Background(), network, host)
	if err != nil {
		return nil, err
	}
	return &net.TCPAddr{IP: ip, Port: port}, nil
}

func (n *RestrictedNet) CreateDialer(dialer *net.Dialer) transport.Dialer {
	var baseDialer net.Dialer
	if dialer != nil {
		baseDialer = *dialer
	}
	return &restrictedDialer{net: n, dialer: baseDialer}
}

func (n *RestrictedNet) CreateListenConfig(listenerConfig *net.ListenConfig) transport.ListenConfig {
	var baseLC net.ListenConfig
	if listenerConfig != nil {
		baseLC = *listenerConfig
	}
	return &restrictedListenConfig{net: n, lc: baseLC}
}

func (n *RestrictedNet) resolveSingleIP(ctx context.Context, network, host string) (net.IP, error) {
	clean := strings.Trim(strings.TrimSpace(host), "[]")
	if ip := net.ParseIP(clean); ip != nil {
		if !n.remoteIPAllowed(ip) {
			return nil, fmt.Errorf("%w: resolved ip denied", ErrNetworkIsolated)
		}
		return ip, nil
	}
	ipNet := "ip"
	switch {
	case strings.HasSuffix(network, "4"):
		ipNet = "ip4"
	case strings.HasSuffix(network, "6"):
		ipNet = "ip6"
	}
	var ips []net.IP
	var err error
	if n.policy.LookupIP != nil {
		// Strict custom resolver (e.g. Android Network.getAllByName): NEVER fall back to default OS DNS!
		ips, err = n.policy.LookupIP(ctx, ipNet, clean)
	} else {
		ips, err = net.DefaultResolver.LookupIP(ctx, ipNet, clean)
	}
	if err != nil {
		return nil, err
	}
	for _, ip := range ips {
		if n.remoteIPAllowed(ip) {
			return ip, nil
		}
	}
	return nil, fmt.Errorf("%w: no approved ip resolved for host", ErrNetworkIsolated)
}

func (n *RestrictedNet) dialContext(ctx context.Context, base *net.Dialer, network, address string) (net.Conn, error) {
	if err := n.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ip, err := n.resolveSingleIP(ctx, network, host)
	if err != nil {
		return nil, err
	}
	d := *base
	if d.LocalAddr != nil {
		if localIP := extractIPFromAddr(d.LocalAddr); localIP != nil && !n.localIPAllowed(localIP) {
			return nil, fmt.Errorf("%w: dialer local address denied", ErrNetworkIsolated)
		}
	}
	if n.policy.BindSocketControl != nil {
		origControl := d.Control
		d.Control = func(nw, addr string, c syscall.RawConn) error {
			if err := n.policy.BindSocketControl(nw, addr, c); err != nil {
				return err
			}
			if origControl != nil {
				return origControl(nw, addr, c)
			}
			return nil
		}
	}
	return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
}

type restrictedDialer struct {
	net    *RestrictedNet
	dialer net.Dialer
}

func (d *restrictedDialer) Dial(network, address string) (net.Conn, error) {
	return d.net.dialContext(context.Background(), &d.dialer, network, address)
}

func (d *restrictedDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return d.net.dialContext(ctx, &d.dialer, network, address)
}

type restrictedListenConfig struct {
	net *RestrictedNet
	lc  net.ListenConfig
}

func (l *restrictedListenConfig) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	if err := l.net.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	lc := l.lc
	if l.net.policy.BindSocketControl != nil {
		orig := lc.Control
		lc.Control = func(nw, addr string, c syscall.RawConn) error {
			if err := l.net.policy.BindSocketControl(nw, addr, c); err != nil {
				return err
			}
			if orig != nil {
				return orig(nw, addr, c)
			}
			return nil
		}
	}
	return lc.Listen(ctx, network, address)
}

func (l *restrictedListenConfig) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	if err := l.net.ensureApprovedRouteExists(); err != nil {
		return nil, err
	}
	lc := l.lc
	if l.net.policy.BindSocketControl != nil {
		orig := lc.Control
		lc.Control = func(nw, addr string, c syscall.RawConn) error {
			if err := l.net.policy.BindSocketControl(nw, addr, c); err != nil {
				return err
			}
			if orig != nil {
				return orig(nw, addr, c)
			}
			return nil
		}
	}
	return lc.ListenPacket(ctx, network, address)
}

type tcpListenerAdapter struct {
	*net.TCPListener
}

func (a *tcpListenerAdapter) AcceptTCP() (transport.TCPConn, error) {
	return a.TCPListener.AcceptTCP()
}

func extractIPFromAddr(addr net.Addr) net.IP {
	switch v := addr.(type) {
	case *net.IPNet:
		return v.IP
	case *net.IPAddr:
		return v.IP
	case *net.UDPAddr:
		return v.IP
	case *net.TCPAddr:
		return v.IP
	default:
		return nil
	}
}
