package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var blockedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
	netip.MustParsePrefix("2002::/16"),
}

// ValidatePublicURL requires a non-empty HTTPS URL without userinfo,
// localhost/*.localhost hosts, or non-public literal IP addresses.
func ValidatePublicURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !parsed.IsAbs() || parsed.Hostname() == "" {
		return nil, errors.New("destination must be an absolute URL")
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return nil, errors.New("destination URL must use HTTPS")
	}
	if parsed.User != nil {
		return nil, errors.New("destination URL cannot contain user information")
	}
	if port := parsed.Port(); port != "" {
		value, parseErr := strconv.Atoi(port)
		if parseErr != nil || value < 1 || value > 65535 {
			return nil, errors.New("destination URL has an invalid port")
		}
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if isBlockedHostname(host) {
		return nil, errors.New("destination host is not publicly routable")
	}
	ip, isIP, ipErr := parseIPLiteral(host)
	if ipErr != nil {
		return nil, ipErr
	}
	if isIP && !IsPublicIP(ip) {
		return nil, errors.New("destination IP is private or special-use")
	}
	return parsed, nil
}

// IsPublicIP reports whether ip is a globally routable unicast address,
// normalizing IPv4-mapped IPv6 addresses before checking special-use ranges.
func IsPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsValid() || !addr.IsGlobalUnicast() {
		return false
	}
	for _, blocked := range blockedNetworks {
		if blocked.Contains(addr) {
			return false
		}
	}
	return true
}

// PublicDialer resolves the target host once, verifies every resolved IP is
// publicly routable before connecting, and dials the verified literal IP
// directly to prevent DNS rebinding.
func PublicDialer(timeout time.Duration, resolver *net.Resolver) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
			return nil, fmt.Errorf("unsupported outbound network %q", network)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("parse outbound address: %w", err)
		}
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			return nil, errors.New("invalid outbound port")
		}
		cleanHost := strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
		if isBlockedHostname(cleanHost) {
			return nil, errors.New("destination host is not publicly routable")
		}
		var verified []net.IP
		literal, isIP, ipErr := parseIPLiteral(strings.Trim(host, "[]"))
		if ipErr != nil {
			return nil, ipErr
		}
		if isIP {
			if !IsPublicIP(literal) {
				return nil, errors.New("destination resolves to a private or special-use address")
			}
			if ip4 := literal.To4(); ip4 != nil {
				literal = ip4
			}
			verified = []net.IP{literal}
		} else {
			addrs, lookupErr := resolver.LookupIPAddr(ctx, cleanHost)
			if lookupErr != nil {
				return nil, fmt.Errorf("resolve destination: %w", lookupErr)
			}
			if len(addrs) == 0 {
				return nil, errors.New("destination has no IP address")
			}
			verified = make([]net.IP, 0, len(addrs))
			for _, candidate := range addrs {
				if candidate.Zone != "" || !IsPublicIP(candidate.IP) {
					return nil, errors.New("destination resolves to a private or special-use address")
				}
				ip := candidate.IP
				if ip4 := ip.To4(); ip4 != nil {
					ip = ip4
				}
				verified = append(verified, ip)
			}
		}

		dialer := net.Dialer{Timeout: timeout}
		var lastErr error
		for _, ip := range verified {
			if network == "tcp4" && ip.To4() == nil {
				continue
			}
			if network == "tcp6" && ip.To4() != nil {
				continue
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		if lastErr == nil {
			lastErr = errors.New("no compatible public IP address")
		}
		return nil, fmt.Errorf("connect to public destination: %w", lastErr)
	}
}

func isBlockedHostname(host string) bool {
	return host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func parseIPLiteral(host string) (net.IP, bool, error) {
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Zone() != "" {
			return nil, true, errors.New("destination IP cannot contain a zone identifier")
		}
		return net.IP(addr.AsSlice()), true, nil
	}
	if strings.Contains(host, "%") {
		return nil, true, errors.New("destination host cannot contain an IPv6 zone identifier")
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip, true, nil
	}
	return nil, false, nil
}
