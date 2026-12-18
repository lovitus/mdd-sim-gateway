package agenthost

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentrawusb"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
)

// rawModeRaceReservation models the composite USB parent reservation: a raw
// preflight reserves the parent, commit marks it durable, and an unarmed
// release refuses while a preflight is still outstanding.
type rawModeRaceReservation struct {
	mu        sync.Mutex
	reserved  bool
	preflight bool
}

func (r *rawModeRaceReservation) ReserveRaw(string, string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reserved = true
	return nil
}

func (r *rawModeRaceReservation) ReleaseRaw(string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reserved, r.preflight = false, false
}

func (r *rawModeRaceReservation) ReleaseUnarmedRaw(string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.preflight {
		return
	}
	r.reserved = false
}

func (r *rawModeRaceReservation) state() (reserved, preflight bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reserved, r.preflight
}

type rawModeRacePolicy struct {
	res           *rawModeRaceReservation
	commitEntered chan struct{}
	commitRelease chan struct{}
}

func (p *rawModeRacePolicy) AllowCoreShare(string) bool { return true }
func (p *rawModeRacePolicy) DecorateSessionGeneration(_, physical string) string {
	return physical
}
func (p *rawModeRacePolicy) WillPublishSharedReader(agentlink.ReaderFact) error { return nil }
func (p *rawModeRacePolicy) AllowRawModeChange(_ rawcapture.Pair, raw bool) error {
	if raw {
		p.res.mu.Lock()
		p.res.reserved, p.res.preflight = true, true
		p.res.mu.Unlock()
	}
	return nil
}
func (p *rawModeRacePolicy) CommitRawModePreflight(rawcapture.Pair) {
	p.commitEntered <- struct{}{}
	<-p.commitRelease
	p.res.mu.Lock()
	p.res.preflight = false
	p.res.mu.Unlock()
}
func (p *rawModeRacePolicy) AbortRawModePreflight(rawcapture.Pair) {
	p.res.mu.Lock()
	p.res.reserved, p.res.preflight = false, false
	p.res.mu.Unlock()
}

type rawModeRaceBackend struct{}

func (rawModeRaceBackend) ProveRawCapture(context.Context, rawcapture.Pair) (rawcapture.Proof, error) {
	return rawcapture.Proof{}, errors.New("proof unavailable in race test")
}
func (rawModeRaceBackend) ReleaseATForRawCapture(context.Context, rawcapture.Proof) (string, error) {
	return "", errors.New("unused")
}
func (rawModeRaceBackend) VerifyAdapted(context.Context, rawcapture.Pair) error { return nil }

type rawModeRaceExporter struct{}

func (rawModeRaceExporter) Device() rawusb.Device                            { return rawusb.Device{} }
func (rawModeRaceExporter) ServeMultiplexed(context.Context, net.Conn) error { return nil }
func (rawModeRaceExporter) Close() error                                     { return nil }

func TestSetRawModeSerializesAdaptedSelectionWithRawPreflightCommit(t *testing.T) {
	store, err := rawcapture.Open(filepath.Join(t.TempDir(), "raw.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	res := &rawModeRaceReservation{}
	ctrl, err := rawcapture.New(rawcapture.Config{
		Store:       store,
		Backend:     rawModeRaceBackend{},
		ParentGuard: res,
		Capture: func(context.Context, string) (agentrawusb.Exporter, error) {
			return rawModeRaceExporter{}, nil
		},
		Adopt: func(context.Context, rawusb.Device) (agentrawusb.Exporter, error) {
			return rawModeRaceExporter{}, nil
		},
		Release: func(context.Context, rawusb.Device) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := &rawModeRacePolicy{res: res, commitEntered: make(chan struct{}, 1), commitRelease: make(chan struct{})}
	worker := &Worker{config: Config{RawCapture: ctrl, ReaderSharePolicy: policy}}
	pair := rawcapture.Pair{EquipmentID: "867530900000901", CardID: "8944100000000000901"}

	rawDone := make(chan error, 1)
	go func() { rawDone <- worker.SetRawMode(pair, true) }()
	select {
	case <-policy.commitEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("raw request did not reach preflight commit")
	}
	// The raw request has durably written desired intent and is paused before
	// committing its preflight. An adapted selection now arrives.
	adaptedDone := make(chan error, 1)
	go func() { adaptedDone <- worker.SetRawMode(pair, false) }()
	select {
	case err := <-adaptedDone:
		close(policy.commitRelease)
		<-rawDone
		t.Fatalf("H11 regression: adapted selection interleaved with an uncommitted raw preflight (err=%v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(policy.commitRelease)
	if err := <-rawDone; err != nil {
		t.Fatalf("raw SetRawMode: %v", err)
	}
	if err := <-adaptedDone; err != nil {
		t.Fatalf("adapted SetRawMode: %v", err)
	}
	if reserved, preflight := res.state(); reserved || preflight {
		t.Fatalf("H11 regression: adapted selection left an orphaned parent fence (reserved=%t preflight=%t)", reserved, preflight)
	}
	snap, err := ctrl.Snapshot()
	if err != nil || len(snap.Desired) != 0 || len(snap.Captures) != 0 {
		t.Fatalf("final raw snapshot = %+v err=%v, want adapted with no desired intent or capture", snap, err)
	}
}
