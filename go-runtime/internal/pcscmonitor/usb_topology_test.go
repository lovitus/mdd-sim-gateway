package pcscmonitor

import (
	"context"
	"testing"
	"time"

	"github.com/ebfe/scard"
)

func TestWindowsPnPReaderDisambiguationAndSerialParsing(t *testing.T) {
	candidates := []windowsPnPReaderCandidate{
		{
			InstanceID:    `USB\VID_2CE3&PID_9563\5&1A2B3C4D&0&1`,
			FriendlyName:  "Alcorlink USB Smart Card Reader",
			LocationPaths: []string{`PCIROOT(0)#PCI(1400)#USBROOT(0)#USB(3)#USB(1)#USBMI(0)`},
			LocationInfo:  "Port_#0001.Hub_#0002",
		},
		{
			InstanceID:    `USB\VID_2CE3&PID_9563\5&1A2B3C4D&0&4`,
			FriendlyName:  "Alcorlink USB Smart Card Reader",
			LocationPaths: []string{`PCIROOT(0)#PCI(1400)#USBROOT(0)#USB(3)#USB(4)#USBMI(0)`},
			LocationInfo:  "Port_#0004.Hub_#0002",
		},
		{
			InstanceID:   `USB\VID_072F&PID_90CC\ACR38U998877`,
			FriendlyName: "ACS CCID USB Reader",
			LocationInfo: "Port_#0002.Hub_#0001",
		},
	}

	r0 := matchWindowsPnPReader("Alcorlink USB Smart Card Reader 0", directPCSCAttrs{HasUnit: true, DeviceUnit: 0}, candidates)
	r1 := matchWindowsPnPReader("Alcorlink USB Smart Card Reader 1", directPCSCAttrs{HasUnit: true, DeviceUnit: 1}, candidates)
	r2 := matchWindowsPnPReader("ACS CCID USB Reader 0", directPCSCAttrs{}, candidates)

	if r0.PortPath != "usb:0-3.1" || r0.VendorProduct != "2ce3:9563" || r0.Serial != "" {
		t.Fatalf("win reader 0 mismatch: %+v", r0)
	}
	if r1.PortPath != "usb:0-3.4" || r1.VendorProduct != "2ce3:9563" || r1.Serial != "" {
		t.Fatalf("win reader 1 mismatch: %+v", r1)
	}
	if r2.PortPath != "usb:hub1-port2" || r2.VendorProduct != "072f:90cc" || r2.Serial != "ACR38U998877" {
		t.Fatalf("win reader 2 mismatch: %+v", r2)
	}
}

type stubPCSCForUSBMeta struct {
	readers []string
}

func (s *stubPCSCForUSBMeta) ListReaders() ([]string, error) {
	if len(s.readers) == 0 {
		return nil, scard.ErrNoReadersAvailable
	}
	return append([]string(nil), s.readers...), nil
}
func (s *stubPCSCForUSBMeta) GetStatusChange(states []scard.ReaderState, _ time.Duration) error {
	for i := range states {
		states[i].EventState = scard.StateEmpty
	}
	return nil
}
func (s *stubPCSCForUSBMeta) Cancel() error  { return nil }
func (s *stubPCSCForUSBMeta) Release() error { return nil }

func TestMonitorCachesUSBProbeOncePerAttachmentAndEvictsOnDetach(t *testing.T) {
	stub := &stubPCSCForUSBMeta{readers: []string{"Alcorlink USB Smart Card Reader 0"}}
	mon := newMonitor(stub, "mon-1")
	probes := 0
	mon.probeUSB = func(_ pcscContext, name string) readerUSBMeta {
		probes++
		return readerUSBMeta{PortPath: "usb:1-2.1", VendorProduct: "2ce3:9563"}
	}

	r1, err := mon.Scan(context.Background())
	if err != nil || len(r1) != 1 || r1[0].USBPortPath != "usb:1-2.1" || r1[0].USBVendorProduct != "2ce3:9563" {
		t.Fatalf("scan 1=%+v err=%v", r1, err)
	}
	// Steady-state re-scans must hit cache (0 additional probes).
	for i := 0; i < 3; i++ {
		if _, err := mon.Scan(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if probes != 1 {
		t.Fatalf("expected 1 cached probe across steady scans, got %d", probes)
	}

	// Detach evicts cache; subsequent re-attach re-probes cleanly.
	stub.readers = nil
	if _, err := mon.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	stub.readers = []string{"Alcorlink USB Smart Card Reader 0"}
	if _, err := mon.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probes != 2 {
		t.Fatalf("expected re-probe after detach/reattach, got %d", probes)
	}
}
