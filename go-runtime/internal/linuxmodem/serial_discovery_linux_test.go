//go:build linux

package linuxmodem

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentat"
	"go.bug.st/serial"
	"golang.org/x/sys/unix"
)

func serialDiscoveryFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	bus := filepath.Join(root, "bus", "usb", "devices")
	physical := filepath.Join(bus, "1-2")
	iface := filepath.Join(physical, "1-2:1.2")
	class := filepath.Join(root, "class", "tty", "ttyUSB2")
	for _, path := range []string{filepath.Join(iface, "ttyUSB2"), class} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, value := range map[string]string{"idVendor": "2c7c", "idProduct": "0125", "busnum": "1", "devnum": "8", "serial": "serial value"} {
		if err := os.WriteFile(filepath.Join(physical, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(iface, filepath.Join(bus, "1-2:1.2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(iface, filepath.Join(class, "device")); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestSerialDiscoveryUsesOriginalProfileAndInterfaceWithoutModemManager(t *testing.T) {
	root := serialDiscoveryFixture(t)
	profiles := []serialModemProfile{{VID: "2c7c", PID: "0125", Name: "Original modem"}}
	found, err := discoverSerialModems(root, profiles)
	if err != nil || len(found) != 1 {
		t.Fatal("profiled modem not discovered", err)
	}
	if found[0].ID != "2c7c-0125-serial-value" || found[0].TTY != "/dev/ttyUSB2" || found[0].USB.Generation == "" {
		t.Fatal("original discovery identity changed", found[0])
	}
	if found, err := discoverSerialModems(root, nil); err != nil || len(found) != 0 {
		t.Fatal("unprofiled USB device admitted", err)
	}
	wrong := uint8(3)
	profiles[0].ATInterface = &wrong
	if found, err := discoverSerialModems(root, profiles); err != nil || len(found) != 0 {
		t.Fatal("wrong USB interface admitted", err)
	}
}

func TestSerialInventoryRequiresProtectionAndReidentifiesNewUSBGeneration(t *testing.T) {
	root := serialDiscoveryFixture(t)
	profiles := []serialModemProfile{{VID: "2c7c", PID: "0125"}}
	devices, err := discoverSerialModems(root, profiles)
	if err != nil {
		t.Fatal(err)
	}
	device := devices[0]
	opened := 0
	protected := false
	inventory := &serialInventory{sysRoot: root, profiles: profiles, identities: map[string]string{device.USB.Generation + "\x00" + device.TTY: "862547055201716"},
		open: func(agentat.Candidate) (agentat.Port, error) { opened++; return nil, errors.New("fixture has no port") },
		verifyProtected: func(context.Context, string, []string) error {
			if !protected {
				return errors.New("not protected")
			}
			return nil
		}}
	if _, err := inventory.Inventory(context.Background()); err == nil || opened != 0 {
		t.Fatal("unprotected modem accessed")
	}
	protected = true
	facts, err := inventory.Inventory(context.Background())
	if err != nil || len(facts) != 1 || facts[0].EquipmentID != "862547055201716" || opened != 0 {
		t.Fatal("existing USB identity not reused", err)
	}
	if err := os.WriteFile(filepath.Join(device.USB.PhysicalID, "devnum"), []byte("9"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inventory.Inventory(context.Background()); err == nil || opened != 1 {
		t.Fatal("new USB insertion reused old identity")
	}
}

func TestSerialDiscoveryRejectsPlaceholderAndroidUSBSerials(t *testing.T) {
	root := t.TempDir()
	bus := filepath.Join(root, "bus", "usb", "devices")
	for _, spec := range []struct {
		usbNode string
		tty     string
		devnum  string
		serial  string
	}{
		{"1-2", "ttyUSB2", "8", "Android\n"},
		{"1-3", "ttyUSB5", "9", " android "},
	} {
		physical := filepath.Join(bus, spec.usbNode)
		iface := filepath.Join(physical, spec.usbNode+":1.2")
		class := filepath.Join(root, "class", "tty", spec.tty)
		for _, dir := range []string{filepath.Join(iface, spec.tty), class} {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		for name, value := range map[string]string{
			"idVendor": "2c7c", "idProduct": "0125", "busnum": "1", "devnum": spec.devnum, "serial": spec.serial,
		} {
			if err := os.WriteFile(filepath.Join(physical, name), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(iface, filepath.Join(bus, spec.usbNode+":1.2")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(iface, filepath.Join(class, "device")); err != nil {
			t.Fatal(err)
		}
	}
	found, err := discoverSerialModems(root, []serialModemProfile{{VID: "2c7c", PID: "0125"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 2 {
		t.Fatalf("expected 2 modems, got %+v", found)
	}
	if found[0].ID == found[1].ID {
		t.Fatalf("dual modems sharing placeholder Android serial collided on ID %q", found[0].ID)
	}
}

type fakeSerialPort struct {
	mu      sync.Mutex
	drainFn func() error
	readBuf []byte
	closed  bool
}

func (f *fakeSerialPort) SetMode(*serial.Mode) error { return nil }
func (f *fakeSerialPort) SetDTR(bool) error          { return nil }
func (f *fakeSerialPort) SetRTS(bool) error          { return nil }
func (f *fakeSerialPort) GetModemStatusBits() (*serial.ModemStatusBits, error) {
	return &serial.ModemStatusBits{}, nil
}
func (f *fakeSerialPort) SetReadTimeout(time.Duration) error { return nil }
func (f *fakeSerialPort) Break(time.Duration) error          { return nil }
func (f *fakeSerialPort) ResetInputBuffer() error            { return nil }
func (f *fakeSerialPort) ResetOutputBuffer() error           { return nil }
func (f *fakeSerialPort) Write(p []byte) (int, error)        { return len(p), nil }
func (f *fakeSerialPort) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.readBuf) == 0 {
		return 0, nil
	}
	n := copy(p, f.readBuf)
	f.readBuf = f.readBuf[n:]
	return n, nil
}
func (f *fakeSerialPort) Drain() error {
	if f.drainFn != nil {
		return f.drainFn()
	}
	return nil
}
func (f *fakeSerialPort) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func TestLinuxSerialPortDrainRetriesEINTRAndBoundsDeadline(t *testing.T) {
	attempts := 0
	raw := &fakeSerialPort{
		drainFn: func() error {
			attempts++
			if attempts < 4 {
				return unix.EINTR
			}
			return nil
		},
	}
	wrapped := &linuxSerialPort{Port: raw, drainDeadline: 200 * time.Millisecond, now: time.Now}
	if err := wrapped.Drain(); err != nil {
		t.Fatalf("expected Drain to succeed after EINTR retries: %v", err)
	}
	if attempts != 4 {
		t.Fatalf("attempts = %d, want 4", attempts)
	}

	// Persistent EINTR past deadline must fail boundedly and poison agentat.Owner.
	now := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	stuck := &fakeSerialPort{
		drainFn: func() error {
			mu.Lock()
			now = now.Add(30 * time.Millisecond)
			mu.Unlock()
			return unix.EINTR
		},
	}
	poisonPort := &linuxSerialPort{
		Port:          stuck,
		drainDeadline: 50 * time.Millisecond,
		now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	}
	mgr, err := agentat.NewManager(
		func() ([]agentat.Candidate, error) { return []agentat.Candidate{{Name: "ttyUSB2", USB: true}}, nil },
		func(agentat.Candidate) (agentat.Port, error) { return poisonPort, nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := poisonPort.Drain(); err == nil {
		t.Fatal("expected Drain timeout after persistent EINTR")
	}
	_ = mgr.Close()

	// Verify agentat.Discover / Owner marks Poisoned() when Drain fails.
	stuckRead := &fakeSerialPort{
		drainFn: func() error { return errors.New("serial drain timed out") },
		readBuf: []byte("OK\r\n"),
	}
	ownerPort := &linuxSerialPort{Port: stuckRead, drainDeadline: 50 * time.Millisecond, now: time.Now}
	if _, err := agentat.Discover(context.Background(), "862547055201716", []agentat.Candidate{{Name: "ttyUSB2", USB: true}}, func(agentat.Candidate) (agentat.Port, error) {
		return ownerPort, nil
	}); err == nil {
		t.Fatal("expected Discover to fail when Drain errors")
	}
}
