package agentrawusb

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type blockingReleaseHost struct {
	physicalID  string
	onReleaseAT func()
}

func (h *blockingReleaseHost) VerifyAdaptedIdle(context.Context, SourceTarget) error { return nil }

func (h *blockingReleaseHost) ReleaseAT(string) (string, error) {
	if h.onReleaseAT != nil {
		h.onReleaseAT()
	}
	return h.physicalID, nil
}

func TestSourceManagerAcquireDoesNotReinstallClaimAfterConcurrentRelease(t *testing.T) {
	store, err := OpenRecoveryStore(filepath.Join(t.TempDir(), "raw.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	target := newTestSourceTarget()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	host := &blockingReleaseHost{
		physicalID: "phys-race",
		onReleaseAT: func() {
			close(entered)
			<-proceed
		},
	}
	mgr := NewSourceManager(target.SourceAgentID, store, host)

	var wg sync.WaitGroup
	wg.Add(1)
	var acquireErr error
	go func() {
		defer wg.Done()
		_, acquireErr = mgr.Acquire(context.Background(), target)
	}()

	<-entered
	releaseErr := mgr.Release(target, true)
	close(proceed)
	wg.Wait()

	records, err := store.Records()
	if err != nil {
		t.Fatal(err)
	}
	if acquireErr == nil && releaseErr == nil && mgr.IsExported(target.EquipmentID) &&
		len(records) == 1 && records[0].ReleaseRequested {
		t.Fatalf("SourceManager installed live claim after concurrent Release(true) succeeded and persisted ReleaseRequested=true")
	}
}
