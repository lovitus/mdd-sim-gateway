//go:build !windows

package pcscmonitor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLookupLinuxSysfsUSBMatchesChannelIDAndDistinguishesIdenticalReaders(t *testing.T) {
	sysRoot := t.TempDir()
	mkDev := func(port, busnum, devnum, vid, pid, serial string) {
		dir := filepath.Join(sysRoot, "bus", "usb", "devices", port)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for k, v := range map[string]string{
			"busnum":    busnum,
			"devnum":    devnum,
			"idVendor":  vid,
			"idProduct": pid,
			"serial":    serial,
		} {
			if err := os.WriteFile(filepath.Join(dir, k), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		ifaceDir := filepath.Join(sysRoot, "bus", "usb", "devices", port+":1.0")
		if err := os.MkdirAll(ifaceDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ifaceDir, "bInterfaceClass"), []byte("0b\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Two identical Alcor Micro readers with zero/empty serial on different hub ports.
	mkDev("1-2.1", "1", "5", "058f", "9540", "")
	mkDev("1-2.4", "1", "8", "058f", "9540", "")

	ch1 := uint32(0x0020<<16 | 1<<8 | 5)
	ch2 := uint32(0x0020<<16 | 1<<8 | 8)
	m1 := lookupLinuxSysfsUSB(sysRoot, directPCSCAttrs{HasChannelID: true, ChannelID: ch1})
	m2 := lookupLinuxSysfsUSB(sysRoot, directPCSCAttrs{HasChannelID: true, ChannelID: ch2})

	if m1.PortPath != "usb:1-2.1" || m1.VendorProduct != "058f:9540" || m1.Serial != "" {
		t.Fatalf("reader 1 mismatch: %+v", m1)
	}
	if m2.PortPath != "usb:1-2.4" || m2.VendorProduct != "058f:9540" || m2.Serial != "" {
		t.Fatalf("reader 2 mismatch: %+v", m2)
	}
	if m1.PortPath == m2.PortPath {
		t.Fatalf("identical readers on distinct hub ports must have distinct port paths")
	}
}
