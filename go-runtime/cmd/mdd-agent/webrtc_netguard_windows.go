//go:build windows

package main

import (
	"errors"
	"net"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const windowsSocketOptionUnicastIF = 31

// platformSnapshotWebRTCInterfaces queries Windows GetAdaptersAddresses (CGO=0)
// so every WWAN/cellular adapter (IF_TYPE_WWANPP=243 / IF_TYPE_WWANPP2=244 or
// Mobile Broadband description) and all of its unicast IPs are captured for
// fail-closed exclusion from webrtcendpoint.
func platformSnapshotWebRTCInterfaces() ([]webrtcNetInterfaceInfo, error) {
	flags := uint32(windows.GAA_FLAG_INCLUDE_PREFIX)
	size := uint32(16384)
	var buf []byte
	for attempt := 0; attempt < 4; attempt++ {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(
			windows.AF_UNSPEC,
			flags,
			0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])),
			&size,
		)
		if err == nil {
			break
		}
		if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			return nil, err
		}
	}

	var out []webrtcNetInterfaceInfo
	for cur := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); cur != nil; cur = cur.Next {
		name := strings.TrimSpace(windows.UTF16PtrToString(cur.FriendlyName))
		desc := strings.TrimSpace(windows.UTF16PtrToString(cur.Description))
		if name == "" {
			continue
		}
		info := webrtcNetInterfaceInfo{
			Name:          name,
			Index:         int(cur.IfIndex),
			IPv6Index:     int(cur.Ipv6IfIndex),
			Description:   desc,
			WindowsIfType: cur.IfType,
			IsUp:          cur.OperStatus == windows.IfOperStatusUp,
			IsLoopback:    cur.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK,
		}
		for ua := cur.FirstUnicastAddress; ua != nil; ua = ua.Next {
			if ip := sockaddrToIPWindows(ua.Address.Sockaddr); ip != nil {
				info.Addrs = append(info.Addrs, ip)
			}
		}
		out = append(out, info)
	}
	return out, nil
}

func sockaddrToIPWindows(raw *syscall.RawSockaddrAny) net.IP {
	if raw == nil {
		return nil
	}
	switch raw.Addr.Family {
	case syscall.AF_INET:
		sa := (*syscall.RawSockaddrInet4)(unsafe.Pointer(raw))
		return net.IPv4(sa.Addr[0], sa.Addr[1], sa.Addr[2], sa.Addr[3])
	case syscall.AF_INET6:
		sa := (*syscall.RawSockaddrInet6)(unsafe.Pointer(raw))
		ip := make(net.IP, net.IPv6len)
		copy(ip, sa.Addr[:])
		return ip
	default:
		return nil
	}
}

// platformBindWebRTCSocket applies Windows IP_UNICAST_IF (network byte order)
// / IPV6_UNICAST_IF (host byte order) before connect/bind so STUN, TURN, and
// ICE media sockets stay bound to the approved non-WWAN interface.
func platformBindWebRTCSocket(preferred webrtcNetInterfaceInfo, network, address string, c syscall.RawConn) error {
	isV4, isV6 := socketTargetFamily(network, address)
	idx4 := uint32(preferred.Index)
	idx6 := uint32(preferred.IPv6Index)
	if idx6 == 0 {
		idx6 = idx4
	}
	if !isV4 && !isV6 {
		if idx4 == 0 && idx6 == 0 {
			return nil
		}
		if idx4 > 0 {
			isV4 = true
		} else {
			isV6 = true
		}
	}
	var sockErr error
	ctrlErr := c.Control(func(fd uintptr) {
		if isV4 && idx4 > 0 {
			sockErr = windows.SetsockoptInt(
				windows.Handle(fd),
				windows.IPPROTO_IP,
				windowsSocketOptionUnicastIF,
				int(reverseBytes32WebRTC(idx4)),
			)
			return
		}
		if isV6 && idx6 > 0 {
			sockErr = windows.SetsockoptInt(
				windows.Handle(fd),
				windows.IPPROTO_IPV6,
				windowsSocketOptionUnicastIF,
				int(idx6),
			)
		}
	})
	return errors.Join(ctrlErr, sockErr)
}
