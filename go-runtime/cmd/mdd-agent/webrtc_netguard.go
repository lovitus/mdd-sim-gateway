package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/webrtcendpoint"
)

const (
	// Windows NDIS cellular packet data interface types matching
	// internal/windowsdataguard (IF_TYPE_WWANPP / IF_TYPE_WWANPP2).
	windowsIfTypeWWANPP  uint32 = 243
	windowsIfTypeWWANPP2 uint32 = 244

	// Linux netdev group assigned by internal/linuxdataguard to quarantined
	// MDD cellular interfaces (0x4d4444 = "MDD").
	linuxMDDInterfaceGroup uint32 = 0x4d4444

	defaultWebRTCNetGuardCacheTTL = 500 * time.Millisecond
)

var linuxCellularDriverNames = map[string]struct{}{
	"bam-dmux":  {},
	"cdc_mbim":  {},
	"ipa":       {},
	"mhi_net":   {},
	"option":    {},
	"qmi_wwan":  {},
	"rmnet":     {},
	"rmnet_ipa": {},
	"vhci_hcd":  {},
	"wwan":      {},
}

var isolatedCellularNamePrefixes = []string{
	"wwan",
	"wwp",
	"rmnet",
	"ccmni",
	"qmi",
	"mbim",
	"pdp_ip",
	"ppp",
	"cdc-wdm",
	"cellular",
	"mobile broadband",
}

var isolatedCellularDescKeywords = []string{
	"mobile broadband",
	"wwan",
	"cellular",
	"4g modem",
	"5g modem",
	"lte modem",
	"mbim",
	"qmi",
}

// webrtcNetInterfaceInfo is a platform-neutral network adapter snapshot used
// by webrtcNetGuard to exclude isolated 4G/WWAN interfaces fail-closed across
// Windows, Linux, and macOS (and deterministic cross-platform unit tests).
type webrtcNetInterfaceInfo struct {
	Name             string
	Index            int
	IPv6Index        int
	Description      string
	Driver           string
	WindowsIfType    uint32
	LinuxNetdevGroup uint32
	IsUp             bool
	IsLoopback       bool
	ExplicitIsolated bool
	Addrs            []net.IP
}

type webrtcNetGuardOptions struct {
	AllowLoopback      bool
	PreferredInterface string
	ExtraIsolatedNames []string
	ExtraIsolatedIPs   []net.IP
	DisableSocketBind  bool
}

type webrtcNetGuardSnapshot struct {
	capturedAt      time.Time
	isolatedNames   map[string]string // lower(name) -> reason
	isolatedIPs     map[string]struct{}
	approvedByName  map[string]webrtcNetInterfaceInfo
	approvedOrdered []webrtcNetInterfaceInfo
}

// webrtcNetGuard enforces fail-closed 4G isolation for go-runtime/webrtcendpoint
// so STUN, TURN, DNS, and ICE media never leak onto quarantined cellular NICs.
type webrtcNetGuard struct {
	snapshotFn   func() ([]webrtcNetInterfaceInfo, error)
	bindSocketFn func(preferred webrtcNetInterfaceInfo, network, address string, c syscall.RawConn) error
	cacheTTL     time.Duration
	nowFn        func() time.Time

	mu      sync.Mutex
	cached  *webrtcNetGuardSnapshot
	lastErr error
}

func newPlatformWebRTCNetGuard() *webrtcNetGuard {
	return &webrtcNetGuard{
		snapshotFn:   platformSnapshotWebRTCInterfaces,
		bindSocketFn: platformBindWebRTCSocket,
		cacheTTL:     defaultWebRTCNetGuardCacheTTL,
		nowFn:        time.Now,
	}
}

func newWebRTCNetGuardWithHooks(
	snapshotFn func() ([]webrtcNetInterfaceInfo, error),
	bindSocketFn func(preferred webrtcNetInterfaceInfo, network, address string, c syscall.RawConn) error,
) *webrtcNetGuard {
	return &webrtcNetGuard{
		snapshotFn:   snapshotFn,
		bindSocketFn: bindSocketFn,
		cacheTTL:     0, // tests inspect fresh snapshots immediately
		nowFn:        time.Now,
	}
}

func classifyIsolated4GInterface(info webrtcNetInterfaceInfo, extraIsolated map[string]struct{}) (bool, string) {
	lowerName := strings.ToLower(strings.TrimSpace(info.Name))
	if info.ExplicitIsolated {
		return true, "explicit_isolated"
	}
	if lowerName != "" {
		if _, ok := extraIsolated[lowerName]; ok {
			return true, "extra_isolated_name"
		}
	}
	if info.WindowsIfType == windowsIfTypeWWANPP || info.WindowsIfType == windowsIfTypeWWANPP2 {
		return true, fmt.Sprintf("windows_wwan_iftype_%d", info.WindowsIfType)
	}
	if info.LinuxNetdevGroup == linuxMDDInterfaceGroup {
		return true, "linux_mdd_devgroup_0x4d4444"
	}
	driver := strings.ToLower(strings.TrimSpace(info.Driver))
	if driver != "" {
		if _, ok := linuxCellularDriverNames[driver]; ok {
			return true, "linux_cellular_driver_" + driver
		}
	}
	for _, prefix := range isolatedCellularNamePrefixes {
		if strings.HasPrefix(lowerName, prefix) {
			return true, "cellular_name_prefix_" + prefix
		}
	}
	lowerDesc := strings.ToLower(strings.TrimSpace(info.Description))
	if lowerDesc != "" {
		for _, kw := range isolatedCellularDescKeywords {
			if strings.Contains(lowerDesc, kw) {
				return true, "cellular_description_" + kw
			}
		}
	}
	return false, ""
}

func canonicalNetGuardIP(ip net.IP) string {
	if ip == nil {
		return ""
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return ip.String()
	}
	return addr.Unmap().String()
}

func isUsableUnicastIP(ip net.IP, allowLoopback bool) bool {
	if ip == nil || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.IsLoopback() && !allowLoopback {
		return false
	}
	return true
}

func (g *webrtcNetGuard) evaluate(opts webrtcNetGuardOptions) (*webrtcNetGuardSnapshot, error) {
	if g == nil || g.snapshotFn == nil {
		return nil, fmt.Errorf("%w: interface snapshot provider unavailable", webrtcendpoint.ErrNetworkIsolated)
	}
	now := time.Now()
	if g.nowFn != nil {
		now = g.nowFn()
	}

	g.mu.Lock()
	if g.cacheTTL > 0 && g.cached != nil && len(opts.ExtraIsolatedNames) == 0 && len(opts.ExtraIsolatedIPs) == 0 && now.Sub(g.cached.capturedAt) < g.cacheTTL {
		snap := g.cached
		g.mu.Unlock()
		return snap, nil
	}
	g.mu.Unlock()

	ifaces, err := g.snapshotFn()
	if err != nil {
		g.mu.Lock()
		g.lastErr = err
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: enumerate network interfaces: %v", webrtcendpoint.ErrNetworkIsolated, err)
	}

	extraNames := make(map[string]struct{}, len(opts.ExtraIsolatedNames))
	for _, n := range opts.ExtraIsolatedNames {
		if clean := strings.ToLower(strings.TrimSpace(n)); clean != "" {
			extraNames[clean] = struct{}{}
		}
	}

	snap := &webrtcNetGuardSnapshot{
		capturedAt:     now,
		isolatedNames:  make(map[string]string),
		isolatedIPs:    make(map[string]struct{}),
		approvedByName: make(map[string]webrtcNetInterfaceInfo),
	}
	for _, ip := range opts.ExtraIsolatedIPs {
		if key := canonicalNetGuardIP(ip); key != "" {
			snap.isolatedIPs[key] = struct{}{}
		}
	}

	for _, info := range ifaces {
		lowerName := strings.ToLower(strings.TrimSpace(info.Name))
		if lowerName == "" {
			continue
		}
		if isolated, reason := classifyIsolated4GInterface(info, extraNames); isolated {
			snap.isolatedNames[lowerName] = reason
			for _, ip := range info.Addrs {
				if key := canonicalNetGuardIP(ip); key != "" {
					snap.isolatedIPs[key] = struct{}{}
				}
			}
			continue
		}
		if info.IsLoopback && !opts.AllowLoopback {
			continue
		}
		if !info.IsUp {
			continue
		}
		hasUsableAddr := false
		for _, ip := range info.Addrs {
			if !isUsableUnicastIP(ip, opts.AllowLoopback) {
				continue
			}
			if _, denied := snap.isolatedIPs[canonicalNetGuardIP(ip)]; denied {
				continue
			}
			hasUsableAddr = true
			break
		}
		if !hasUsableAddr && !info.IsLoopback {
			continue
		}
		snap.approvedByName[lowerName] = info
		snap.approvedOrdered = append(snap.approvedOrdered, info)
	}

	// Deterministic ordering: non-loopback interfaces with IPv4 preferred first,
	// then by interface index and name.
	sort.Slice(snap.approvedOrdered, func(i, j int) bool {
		a, b := snap.approvedOrdered[i], snap.approvedOrdered[j]
		if a.IsLoopback != b.IsLoopback {
			return !a.IsLoopback
		}
		aHasV4 := hasUsableIPv4(a.Addrs, opts.AllowLoopback)
		bHasV4 := hasUsableIPv4(b.Addrs, opts.AllowLoopback)
		if aHasV4 != bHasV4 {
			return aHasV4
		}
		if a.Index != b.Index {
			return a.Index < b.Index
		}
		return a.Name < b.Name
	})

	if g.cacheTTL > 0 && len(opts.ExtraIsolatedNames) == 0 && len(opts.ExtraIsolatedIPs) == 0 {
		g.mu.Lock()
		g.cached = snap
		g.lastErr = nil
		g.mu.Unlock()
	}
	return snap, nil
}

func hasUsableIPv4(addrs []net.IP, allowLoopback bool) bool {
	for _, ip := range addrs {
		if ip != nil && ip.To4() != nil && isUsableUnicastIP(ip, allowLoopback) {
			return true
		}
	}
	return false
}

func (s *webrtcNetGuardSnapshot) selectPreferred(opts webrtcNetGuardOptions) (webrtcNetInterfaceInfo, bool) {
	if s == nil {
		return webrtcNetInterfaceInfo{}, false
	}
	if pref := strings.ToLower(strings.TrimSpace(opts.PreferredInterface)); pref != "" {
		info, ok := s.approvedByName[pref]
		return info, ok
	}
	for _, info := range s.approvedOrdered {
		if !info.IsLoopback {
			return info, true
		}
	}
	if opts.AllowLoopback && len(s.approvedOrdered) > 0 {
		return s.approvedOrdered[0], true
	}
	return webrtcNetInterfaceInfo{}, false
}

// Policy builds a fail-closed webrtcendpoint.NetworkPolicy that excludes every
// isolated 4G/WWAN interface and its IPs from ICE gathering, STUN, TURN, and
// socket binding.
func (g *webrtcNetGuard) Policy(opts webrtcNetGuardOptions) webrtcendpoint.NetworkPolicy {
	policy := webrtcendpoint.NetworkPolicy{
		AllowLoopback:            opts.AllowLoopback,
		RequireApprovedInterface: !opts.AllowLoopback,
		InterfaceFilter: func(name string) bool {
			snap, err := g.evaluate(opts)
			if err != nil {
				return false // fail closed
			}
			lower := strings.ToLower(strings.TrimSpace(name))
			if lower == "" {
				return false
			}
			if _, isolated := snap.isolatedNames[lower]; isolated {
				return false
			}
			if _, approved := snap.approvedByName[lower]; approved {
				return true
			}
			return false
		},
		LocalIPFilter: func(ip net.IP) bool {
			if ip == nil || ip.IsUnspecified() {
				return true
			}
			if ip.IsLoopback() {
				return opts.AllowLoopback
			}
			snap, err := g.evaluate(opts)
			if err != nil {
				return false // fail closed
			}
			if _, denied := snap.isolatedIPs[canonicalNetGuardIP(ip)]; denied {
				return false
			}
			if len(snap.approvedOrdered) == 0 && !opts.AllowLoopback {
				return false
			}
			return true
		},
	}

	if !opts.DisableSocketBind && g.bindSocketFn != nil {
		policy.BindSocketControl = func(network, address string, c syscall.RawConn) error {
			// Never pin loopback-targeted test sockets to a physical interface.
			if opts.AllowLoopback && isLoopbackSocketTarget(address) {
				return nil
			}
			snap, err := g.evaluate(opts)
			if err != nil {
				return err
			}
			pref, ok := snap.selectPreferred(opts)
			if !ok {
				if opts.AllowLoopback {
					return nil
				}
				return fmt.Errorf("%w: no approved non-4G network interface for socket bind", webrtcendpoint.ErrNetworkIsolated)
			}
			if pref.IsLoopback {
				return nil
			}
			bindErr := g.bindSocketFn(pref, network, address, c)
			if bindErr != nil {
				// If an isolated 4G interface is present or an explicit preferred
				// interface was requested, socket binding MUST fail closed so traffic
				// can never spill onto the cellular route.
				if len(snap.isolatedNames) > 0 || strings.TrimSpace(opts.PreferredInterface) != "" {
					return fmt.Errorf("%w: bind socket to %s failed: %v", webrtcendpoint.ErrNetworkIsolated, pref.Name, bindErr)
				}
				if errors.Is(bindErr, syscall.EPERM) || errors.Is(bindErr, syscall.EACCES) {
					return nil
				}
				return bindErr
			}
			return nil
		}
	}

	return policy
}

func isLoopbackSocketTarget(address string) bool {
	trimmed := strings.TrimSpace(address)
	if trimmed == "" {
		return false
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		host = trimmed
	}
	host = strings.Trim(host, "[]")
	if host == "" {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func socketTargetFamily(network, address string) (isV4 bool, isV6 bool) {
	nw := strings.ToLower(strings.TrimSpace(network))
	switch {
	case strings.HasSuffix(nw, "4"):
		return true, false
	case strings.HasSuffix(nw, "6"):
		return false, true
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(address))
	if err != nil {
		host = strings.TrimSpace(address)
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		if ip.To4() != nil {
			return true, false
		}
		return false, true
	}
	return false, false
}

func reverseBytes32WebRTC(v uint32) uint32 {
	return v>>24 | (v>>8)&0x0000ff00 | (v<<8)&0x00ff0000 | v<<24
}
