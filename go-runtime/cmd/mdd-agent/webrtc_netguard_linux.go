//go:build linux

package main

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// platformSnapshotWebRTCInterfaces enumerates Linux network interfaces together
// with /sys/class/net/<name>/netdev_group (detecting linuxdataguard's
// InterfaceGroup 0x4d4444) and cellular kernel drivers / vhci_hcd imports.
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
		if groupRaw, gErr := os.ReadFile(filepath.Join("/sys/class/net", iface.Name, "netdev_group")); gErr == nil {
			if parsed, pErr := strconv.ParseUint(strings.TrimSpace(string(groupRaw)), 10, 32); pErr == nil {
				info.LinuxNetdevGroup = uint32(parsed)
			}
		}
		if driverTarget, dErr := os.Readlink(filepath.Join("/sys/class/net", iface.Name, "device", "driver")); dErr == nil {
			info.Driver = filepath.Base(driverTarget)
		}
		if devTarget, rErr := filepath.EvalSymlinks(filepath.Join("/sys/class/net", iface.Name, "device")); rErr == nil {
			if strings.Contains(strings.ToLower(devTarget), "vhci_hcd") {
				info.ExplicitIsolated = true
			}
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

// platformBindWebRTCSocket binds sockets to the approved non-cellular Linux
// interface via SO_BINDTODEVICE so STUN/TURN/ICE packets never route over an
// isolated 0x4d4444 cellular interface.
func platformBindWebRTCSocket(preferred webrtcNetInterfaceInfo, _, _ string, c syscall.RawConn) error {
	if strings.TrimSpace(preferred.Name) == "" {
		return nil
	}
	var sockErr error
	ctrlErr := c.Control(func(fd uintptr) {
		sockErr = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, preferred.Name)
	})
	return errors.Join(ctrlErr, sockErr)
}
