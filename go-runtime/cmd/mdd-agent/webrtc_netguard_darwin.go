//go:build darwin

package main

import (
	"errors"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// platformSnapshotWebRTCInterfaces enumerates macOS BSD interfaces so
// darwinmodem / cellular interfaces (pdp_ip*, ppp*, wwan*, rmnet*, etc.) and
// their unicast IPs are excluded fail-closed from webrtcendpoint.
func platformSnapshotWebRTCInterfaces() ([]webrtcNetInterfaceInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]webrtcNetInterfaceInfo, 0, len(ifaces))
	for _, iface := range ifaces {
		info := webrtcNetInterfaceInfo{
			Name:       iface.Name,
			Index:      iface.Index,
			IPv6Index:  iface.Index,
			IsUp:       iface.Flags&net.FlagUp != 0,
			IsLoopback: iface.Flags&net.FlagLoopback != 0,
		}
		if addrs, aErr := iface.Addrs(); aErr == nil {
			for _, a := range addrs {
				switch v := a.(type) {
				case *net.IPNet:
					if v.IP != nil {
						info.Addrs = append(info.Addrs, v.IP)
					}
				case *net.IPAddr:
					if v.IP != nil {
						info.Addrs = append(info.Addrs, v.IP)
					}
				}
			}
		}
		out = append(out, info)
	}
	return out, nil
}

// platformBindWebRTCSocket applies macOS IP_BOUND_IF / IPV6_BOUND_IF so
// STUN/TURN/ICE sockets stay bound to the approved non-cellular interface.
func platformBindWebRTCSocket(preferred webrtcNetInterfaceInfo, network, address string, c syscall.RawConn) error {
	if preferred.Index <= 0 {
		return nil
	}
	isV4, isV6 := socketTargetFamily(network, address)
	if !isV4 && !isV6 {
		isV4 = true
	}
	var sockErr error
	ctrlErr := c.Control(func(fd uintptr) {
		if isV4 {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, preferred.Index)
			return
		}
		if isV6 {
			sockErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, preferred.Index)
		}
	})
	return errors.Join(ctrlErr, sockErr)
}
