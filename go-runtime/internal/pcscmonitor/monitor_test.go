package pcscmonitor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/ebfe/scard"
)

type fakePCSC struct {
	mu       sync.Mutex
	names    []string
	listErr  error
	states   map[string]scard.ReaderState
	waitErr  error
	canceled bool
	released bool
}

func (fake *fakePCSC) ListReaders() ([]string, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.listErr != nil {
		return nil, fake.listErr
	}
	return append([]string(nil), fake.names...), nil
}

func (fake *fakePCSC) GetStatusChange(states []scard.ReaderState, timeout time.Duration) error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if timeout > 0 && fake.waitErr != nil {
		return fake.waitErr
	}
	for index := range states {
		state, exists := fake.states[states[index].Reader]
		if !exists {
			return scard.ErrUnknownReader
		}
		states[index].EventState = state.EventState
		states[index].Atr = append([]byte(nil), state.Atr...)
	}
	return nil
}

func (fake *fakePCSC) Cancel() error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.canceled = true
	return nil
}

func (fake *fakePCSC) Release() error {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.released = true
	return nil
}

func TestScanPreservesSessionUntilCardGenerationChanges(t *testing.T) {
	fake := &fakePCSC{
		names: []string{"same-model 00 00", "same-model 00 01"},
		states: map[string]scard.ReaderState{
			"same-model 00 00": {EventState: scard.StatePresent | scard.StateFlag(1<<16), Atr: []byte{1, 2}},
			"same-model 00 01": {EventState: scard.StateEmpty | scard.StateFlag(1<<16)},
		},
	}
	monitor := newMonitor(fake, "monitor")
	first, err := monitor.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !first[0].CardPresent || first[0].SessionGeneration == "" || first[1].CardPresent {
		t.Fatalf("unexpected first snapshot: %+v", first)
	}
	second, err := monitor.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second[0].SessionGeneration != first[0].SessionGeneration {
		t.Fatalf("unchanged card generation changed: %q -> %q", first[0].SessionGeneration, second[0].SessionGeneration)
	}

	fake.mu.Lock()
	fake.states["same-model 00 00"] = scard.ReaderState{
		EventState: scard.StatePresent | scard.StateFlag(2<<16), Atr: []byte{1, 2},
	}
	fake.mu.Unlock()
	third, err := monitor.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if third[0].SessionGeneration == first[0].SessionGeneration {
		t.Fatal("PC/SC card event did not replace the transient session generation")
	}
}

func TestRemovalAndReinsertWithSameATRCreatesNewGeneration(t *testing.T) {
	fake := &fakePCSC{
		names: []string{"reader"},
		states: map[string]scard.ReaderState{
			"reader": {EventState: scard.StatePresent, Atr: []byte{9}},
		},
	}
	monitor := newMonitor(fake, "monitor")
	first, _ := monitor.Scan(context.Background())
	fake.states["reader"] = scard.ReaderState{EventState: scard.StateEmpty}
	removed, _ := monitor.Scan(context.Background())
	if removed[0].CardPresent || removed[0].SessionGeneration != "" {
		t.Fatalf("removed card remains active: %+v", removed[0])
	}
	fake.states["reader"] = scard.ReaderState{EventState: scard.StatePresent, Atr: []byte{9}}
	reinserted, _ := monitor.Scan(context.Background())
	if reinserted[0].SessionGeneration == first[0].SessionGeneration {
		t.Fatal("same-ATR reinsert reused a stopped session generation")
	}
}

func TestWaitTimeoutIsARescanNotFailure(t *testing.T) {
	fake := &fakePCSC{
		names: []string{"reader"}, states: map[string]scard.ReaderState{
			"reader": {EventState: scard.StateEmpty},
		}, waitErr: scard.ErrTimeout,
	}
	monitor := newMonitor(fake, "monitor")
	if _, err := monitor.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := monitor.Wait(context.Background(), nil, time.Millisecond); err != nil {
		t.Fatalf("timeout should trigger a normal rescan: %v", err)
	}
}

func TestEmptyReaderSetWaitHonorsCancellation(t *testing.T) {
	monitor := newMonitor(&fakePCSC{}, "monitor")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := monitor.Wait(ctx, nil, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait error = %v", err)
	}
}

func TestCloseCancelsAndReleasesOnce(t *testing.T) {
	fake := &fakePCSC{}
	monitor := newMonitor(fake, "monitor")
	if err := monitor.Close(); err != nil {
		t.Fatal(err)
	}
	if err := monitor.Close(); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !fake.canceled || !fake.released {
		t.Fatalf("cancel=%v release=%v", fake.canceled, fake.released)
	}
}

func TestWaitUsesPnPNotificationAndHonorsCancel(t *testing.T) {
	fake := &fakePCSC{
		states: map[string]scard.ReaderState{
			`\\?PnP?\Notification`: {EventState: scard.StateChanged},
		},
	}
	monitor := newMonitor(fake, "monitor")
	start := time.Now()
	if err := monitor.Wait(context.Background(), nil, 5*time.Second); err != nil {
		t.Fatalf("pnp wait failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("pnp wait did not wake on PnP notification: elapsed=%v", elapsed)
	}

	// Verify unsupported PnP error falls back cleanly without failing Wait.
	fallbackMonitor := newMonitor(&fakePCSC{waitErr: scard.ErrUnsupportedFeature}, "monitor")
	if err := fallbackMonitor.Wait(context.Background(), nil, 10*time.Millisecond); err != nil {
		t.Fatalf("unsupported pnp fallback failed: %v", err)
	}
}

func TestScanFiltersVirtualPCDReaders(t *testing.T) {
	fake := &fakePCSC{
		names: []string{"Virtual PCD 00 00", "Virtual PCD", "ACS ACR122U 00 00"},
		states: map[string]scard.ReaderState{
			"Virtual PCD 00 00": {EventState: scard.StateEmpty},
			"Virtual PCD":       {EventState: scard.StateEmpty},
			"ACS ACR122U 00 00": {EventState: scard.StatePresent, Atr: []byte{1, 2}},
		},
	}
	monitor := newMonitor(fake, "monitor")
	readers, err := monitor.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(readers) != 1 || readers[0].Name != "ACS ACR122U 00 00" {
		t.Fatalf("virtual PCD readers were not filtered: %+v", readers)
	}
}

type blockingPnPPCSC struct {
	mu       sync.Mutex
	started  chan struct{}
	unblock  chan struct{}
	canceled bool
}

func (b *blockingPnPPCSC) ListReaders() ([]string, error) { return nil, scard.ErrNoReadersAvailable }
func (b *blockingPnPPCSC) GetStatusChange(states []scard.ReaderState, _ time.Duration) error {
	if len(states) == 1 && states[0].Reader == pnpNotificationReader {
		close(b.started)
		<-b.unblock
		return scard.ErrCancelled
	}
	return nil
}
func (b *blockingPnPPCSC) Cancel() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.canceled {
		b.canceled = true
		close(b.unblock)
	}
	return nil
}
func (b *blockingPnPPCSC) Release() error { return nil }

func TestPnPWaitCancelsViaSCardCancelOnContextCancel(t *testing.T) {
	fake := &blockingPnPPCSC{started: make(chan struct{}), unblock: make(chan struct{})}
	monitor := newMonitor(fake, "monitor")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- monitor.Wait(ctx, nil, 5*time.Second)
	}()
	<-fake.started
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait did not unblock after Cancel")
	}
	fake.mu.Lock()
	canceled := fake.canceled
	fake.mu.Unlock()
	if !canceled {
		t.Fatal("SCardCancel was not called on context cancel")
	}
}

func TestDiagnosticReportsMissingCCIDDriverAndClearsOnReaderArrival(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux sysfs USB interface paths contain ':' which is unsupported on Windows NTFS")
	}
	sysRoot := t.TempDir()
	ifaceDir := filepath.Join(sysRoot, "bus", "usb", "devices", "1-2:1.0")
	if err := os.MkdirAll(ifaceDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ifaceDir, "bInterfaceClass"), []byte("0b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := &fakePCSC{
		names: []string{"Virtual PCD 00 00"},
		states: map[string]scard.ReaderState{
			"ACS ACR122U 00 00": {EventState: scard.StateEmpty},
		},
	}
	monitor := newMonitor(fake, "monitor")
	monitor.hasUSBCCID = func() bool { return hasPhysicalUSBCCID(sysRoot) }

	readers, err := monitor.Scan(context.Background())
	if err != nil || len(readers) != 0 {
		t.Fatalf("readers=%+v err=%v", readers, err)
	}
	if got := monitor.Diagnostic(); got != ReaderDiagnosticPCSCDriverMissing {
		t.Fatalf("Diagnostic() = %q, want %q", got, ReaderDiagnosticPCSCDriverMissing)
	}

	fake.mu.Lock()
	fake.names = []string{"ACS ACR122U 00 00"}
	fake.mu.Unlock()
	readers, err = monitor.Scan(context.Background())
	if err != nil || len(readers) != 1 {
		t.Fatalf("readers=%+v err=%v", readers, err)
	}
	if got := monitor.Diagnostic(); got != "" {
		t.Fatalf("Diagnostic() did not clear after reader arrival: %q", got)
	}
}

func TestIdleStoppedServiceNeverReportsPCSCDriverMissing(t *testing.T) {
	monitor := newMonitorWithHooks(
		nil,
		"monitor",
		func() (pcscContext, error) { return nil, scard.ErrServiceStopped },
		func(err error) bool { return errors.Is(err, scard.ErrServiceStopped) },
	)
	monitor.hasUSBCCID = func() bool { return true }
	readers, err := monitor.Scan(context.Background())
	if err != nil || len(readers) != 0 {
		t.Fatalf("readers=%+v err=%v", readers, err)
	}
	if got := monitor.Diagnostic(); got != "" {
		t.Fatalf("stopped service idle reported diagnostic %q", got)
	}
}

func TestDiagnosticWithZeroReadersWithoutCCIDStaysEmpty(t *testing.T) {
	fake := &fakePCSC{listErr: scard.ErrNoReadersAvailable}
	monitor := newMonitor(fake, "monitor")
	monitor.hasUSBCCID = defaultHasUSBCCID
	if runtime.GOOS == "linux" {
		monitor.hasUSBCCID = func() bool { return false }
	}
	readers, err := monitor.Scan(context.Background())
	if err != nil || len(readers) != 0 {
		t.Fatalf("readers=%+v err=%v", readers, err)
	}
	if got := monitor.Diagnostic(); got != "" {
		t.Fatalf("expected empty diagnostic without physical CCID, got %q", got)
	}
}
