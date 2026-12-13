package agentrawusb

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
)

type fakeSourceHost struct {
	mu           sync.Mutex
	verifyErr    error
	releaseErr   error
	physicalID   string
	verifyHook   func()
	releaseCalls int
}

func (h *fakeSourceHost) VerifyAdaptedIdle(context.Context, SourceTarget) error {
	if h.verifyHook != nil {
		h.verifyHook()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.verifyErr
}

func (h *fakeSourceHost) ReleaseAT(string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releaseCalls++
	if h.releaseErr != nil {
		return "", h.releaseErr
	}
	return h.physicalID, nil
}

type fakeExporter struct {
	mu     sync.Mutex
	closed int
}

func (e *fakeExporter) Device() rawusb.Device { return rawusb.Device{} }

func (e *fakeExporter) ServeMultiplexed(context.Context, net.Conn) error { return nil }

func (e *fakeExporter) Close() error {
	e.mu.Lock()
	e.closed++
	e.mu.Unlock()
	return nil
}

func newTestSourceTarget() SourceTarget {
	return SourceTarget{
		SourceAgentID:           "agent-source",
		SourceProcessGeneration: "proc-1",
		AttachmentID:            "att-1",
		SessionGeneration:       "sim-1",
		EquipmentID:             "867530900000001",
		CardID:                  "8944100000000000001",
		USBSessionID:            "usb-1",
	}
}

func TestSourceManagerLifecyclePreserveTakeAndRecovery(t *testing.T) {
	store, err := OpenRecoveryStore(filepath.Join(t.TempDir(), "raw.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	target := newTestSourceTarget()
	var mgr *SourceManager
	host := &fakeSourceHost{
		physicalID: "phys-1",
		// Verify calling IsExported inside VerifyAdaptedIdle does not deadlock SourceManager.
		verifyHook: func() {
			if mgr.IsExported(target.EquipmentID) {
				t.Error("expected not exported during initial VerifyAdaptedIdle")
			}
		},
	}
	mgr = NewSourceManager(target.SourceAgentID, store, host)

	claim, err := mgr.Acquire(context.Background(), target)
	if err != nil || claim.PhysicalID != "phys-1" {
		t.Fatalf("Acquire claim=%+v err=%v", claim, err)
	}
	if !mgr.HasClaim(target.EquipmentID) || !mgr.IsExported(target.EquipmentID) || !mgr.IsTransportOwned(target.EquipmentID) {
		t.Fatal("expected active transport-owned claim")
	}

	// Idempotent re-acquire returns identical claim without calling ReleaseAT again.
	again, err := mgr.Acquire(context.Background(), target)
	if err != nil || again != claim || host.releaseCalls != 1 {
		t.Fatalf("idempotent Acquire=%+v err=%v releaseCalls=%d", again, err, host.releaseCalls)
	}

	// Different target is rejected.
	other := target
	other.USBSessionID = "usb-2"
	if _, err := mgr.Acquire(context.Background(), other); err == nil {
		t.Fatal("expected conflict for differing USBSessionID")
	}

	// Record USB identity and preserve exporter across transport drop.
	dev := rawusb.Device{StableID: "stable-1", BusID: "1-2", VendorID: 0x2c7c, ProductID: 0x0125}
	if err := mgr.RecordDevice(target, dev); err != nil {
		t.Fatal(err)
	}
	exp := &fakeExporter{}
	if err := mgr.Preserve(target, exp); err != nil {
		t.Fatal(err)
	}
	if mgr.IsTransportOwned(target.EquipmentID) {
		t.Fatal("expected transportOwned=false while preserved")
	}
	if facts := mgr.RecoveryFacts(); len(facts) != 1 || facts[0].Device.BusID != "1-2" {
		t.Fatalf("RecoveryFacts while preserved = %+v", facts)
	}

	// Recovering target resumes preserved claim even if process/usb session changed.
	resumedTarget := target
	resumedTarget.SourceProcessGeneration = "proc-2"
	resumedTarget.USBSessionID = "usb-2"
	resumedTarget.Recovering = true
	resumedClaim, err := mgr.Acquire(context.Background(), resumedTarget)
	if err != nil || resumedClaim != claim || !mgr.IsTransportOwned(target.EquipmentID) {
		t.Fatalf("resumed Acquire=%+v err=%v", resumedClaim, err)
	}
	taken, ok, err := mgr.Take(resumedTarget)
	if err != nil || !ok || taken != Exporter(exp) {
		t.Fatalf("Take=(%v, %t, %v)", taken, ok, err)
	}

	// Release with mismatched target fails.
	if err := mgr.Release(target, true); !errors.Is(err, agentmodem.ErrOperationTargetReplaced) {
		t.Fatalf("mismatched Release err=%v", err)
	}
	// Release with releaseCapture=false leaves claim intact.
	if err := mgr.Release(resumedTarget, false); err != nil || !mgr.IsExported(target.EquipmentID) {
		t.Fatalf("non-release Release err=%v", err)
	}
	// Preserve again, then releaseCapture=true closes exporter and sets ReleaseRequested.
	if err := mgr.Preserve(resumedTarget, exp); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Release(resumedTarget, true); err != nil {
		t.Fatal(err)
	}
	if exp.closed != 1 || mgr.IsExported(target.EquipmentID) || mgr.HasClaim(target.EquipmentID) {
		t.Fatalf("post-release closed=%d exported=%t", exp.closed, mgr.IsExported(target.EquipmentID))
	}
	recs, err := store.Records()
	if err != nil || len(recs) != 1 || !recs[0].ReleaseRequested {
		t.Fatalf("expected ReleaseRequested=true in store, got %+v err=%v", recs, err)
	}
	// Recovery debt blocks new non-recovering Acquire.
	if _, err := mgr.Acquire(context.Background(), target); err == nil {
		t.Fatal("expected recovery debt to block new Acquire")
	}
}

func TestSourceManagerConcurrentRace(t *testing.T) {
	store, err := OpenRecoveryStore(filepath.Join(t.TempDir(), "raw.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	target := newTestSourceTarget()
	host := &fakeSourceHost{physicalID: "phys-race"}
	mgr := NewSourceManager(target.SourceAgentID, store, host)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = mgr.Acquire(context.Background(), target)
			_ = mgr.IsExported(target.EquipmentID)
			_ = mgr.HasClaim(target.EquipmentID)
			_ = mgr.IsTransportOwned(target.EquipmentID)
			_ = mgr.RecoveryFacts()
		}()
	}
	wg.Wait()
	mgr.Reset()
	if mgr.Count() != 0 {
		t.Fatalf("Count after Reset = %d", mgr.Count())
	}
}
