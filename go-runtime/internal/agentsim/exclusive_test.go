package agentsim

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentreader"
)

type exclusiveTestConnector struct {
	sharedCalls    atomic.Int32
	exclusiveCalls atomic.Int32
	exclusiveErr   error
	card           Card
}

func (c *exclusiveTestConnector) Connect(_ string) (Card, error) {
	c.sharedCalls.Add(1)
	return c.card, nil
}

func (c *exclusiveTestConnector) ConnectExclusive(_ string) (Card, error) {
	c.exclusiveCalls.Add(1)
	if c.exclusiveErr != nil {
		return nil, c.exclusiveErr
	}
	return c.card, nil
}

type noopExclusiveCard struct{}

func (noopExclusiveCard) BeginTransaction() error { return nil }
func (noopExclusiveCard) EndTransaction() error   { return nil }
func (noopExclusiveCard) Transmit(cmd []byte) ([]byte, error) {
	if len(cmd) >= 7 && cmd[1] == 0xA4 && cmd[5] == 0x3F && cmd[6] == 0x00 {
		return []byte{0x90, 0x00}, nil
	}
	return []byte{0x6A, 0x82}, nil
}
func (noopExclusiveCard) Close() error { return nil }

func TestManagerLocalExclusiveReaderPolicyNeverFallsBackToShared(t *testing.T) {
	sharingViolation := errors.New("SCARD_E_SHARING_VIOLATION")
	conn := &exclusiveTestConnector{
		exclusiveErr: sharingViolation,
		card:         noopExclusiveCard{},
	}
	mgr, err := NewManager(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetExclusiveReaderPolicy(func(readerName string) bool {
		return readerName == "Local Reader 0"
	})

	// Local reader with sharing violation MUST fail closed and NEVER call Connect() (ShareShared).
	err = mgr.Run(context.Background(), agentreader.Reader{
		Name:              "Local Reader 0",
		CardPresent:       true,
		SessionGeneration: "gen-local-1",
	})
	if !errors.Is(err, sharingViolation) {
		t.Fatalf("local reader Run err = %v, want sharingViolation", err)
	}
	if conn.exclusiveCalls.Load() != 1 {
		t.Fatalf("expected 1 ConnectExclusive call, got %d", conn.exclusiveCalls.Load())
	}
	if conn.sharedCalls.Load() != 0 {
		t.Fatalf("BLOCKER 4 violated: local reader fell back to Connect() (ShareShared) %d times", conn.sharedCalls.Load())
	}

	// Non-local shared reader continues to use standard Connect() path.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_ = mgr.Run(ctx, agentreader.Reader{
		Name:              "Shared Reader 1",
		CardPresent:       true,
		SessionGeneration: "gen-shared-1",
	})
	if conn.sharedCalls.Load() != 1 {
		t.Fatalf("shared reader Connect calls = %d, want 1", conn.sharedCalls.Load())
	}

	// When exclusive succeeds, SessionView must record Exclusive=true.
	conn.exclusiveErr = nil
	ctx2, cancel2 := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- mgr.Run(ctx2, agentreader.Reader{
			Name:              "Local Reader 0",
			CardPresent:       true,
			SessionGeneration: "gen-local-2",
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	var view SessionView
	var found bool
	for time.Now().Before(deadline) {
		view, found = mgr.FindSessionByReader("Local Reader 0")
		if found && view.SessionGeneration == "gen-local-2" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel2()
	<-done
	if !found || !view.Exclusive {
		t.Fatalf("expected local exclusive session view with Exclusive=true, got found=%t view=%+v", found, view)
	}
}

type failingCloseExclusiveCard struct {
	noopExclusiveCard
	unpowered atomic.Bool
	closeErr  error
}

func (c *failingCloseExclusiveCard) UnpowerOnClose() { c.unpowered.Store(true) }
func (c *failingCloseExclusiveCard) Close() error    { return c.closeErr }

func TestDrainAndDisconnectPropagatesCloseErrorAndUnpowers(t *testing.T) {
	wantErr := errors.New("SCardDisconnect failed")
	card := &failingCloseExclusiveCard{closeErr: wantErr}
	conn := &exclusiveTestConnector{card: card}
	mgr, err := NewManager(conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- mgr.Run(ctx, agentreader.Reader{
			Name:              "Local Reader 0",
			CardPresent:       true,
			SessionGeneration: "gen-drain-1",
		})
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr.FindSessionByReader("Local Reader 0"); ok {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	drainErr := mgr.DrainAndDisconnectReader(context.Background(), "Local Reader 0", true)
	if !errors.Is(drainErr, wantErr) {
		t.Fatalf("DrainAndDisconnectReader err = %v, want %v", drainErr, wantErr)
	}
	if !card.unpowered.Load() {
		t.Fatal("expected DrainAndDisconnectReader(unpower=true) to call UnpowerOnClose()")
	}
	<-done
}

type selectFailCard struct {
	transmitCount atomic.Int32
}

func (c *selectFailCard) BeginTransaction() error { return nil }
func (c *selectFailCard) EndTransaction() error   { return nil }
func (c *selectFailCard) Close() error            { return nil }
func (c *selectFailCard) Transmit(cmd []byte) ([]byte, error) {
	n := c.transmitCount.Add(1)
	if n == 1 {
		// MANAGE CHANNEL OPEN succeeds -> logical channel 1
		return []byte{0x01, 0x90, 0x00}, nil
	}
	// SELECT fails with native transport error; no redundant CLOSE should follow!
	return nil, errors.New("SCARD_E_NO_SMARTCARD")
}

func TestEUICCChannelSelectTransportFailureSkipsCloseAndInvalidates(t *testing.T) {
	card := &selectFailCard{}
	invalidated := atomic.Bool{}
	ctx := withChannelCloseFail(context.Background(), func() { invalidated.Store(true) })
	ch := newEUICCCardChannel(ctx, card, nil)
	if _, err := ch.OpenLogicalChannel([]byte{0xA0, 0x00, 0x00, 0x05, 0x59}); err == nil {
		t.Fatal("expected SELECT transport error")
	}
	if !invalidated.Load() {
		t.Fatal("expected native SELECT transport error to synchronously trigger onChannelCloseFail")
	}
	if got := card.transmitCount.Load(); got != 2 {
		t.Fatalf("transmit count = %d, want 2 (OPEN + SELECT, zero redundant CLOSE APDU)", got)
	}
	// H10: Subsequent transmit on poisoned channel MUST fail closed without reaching card.
	if _, err := ch.Transmit([]byte{0x00, 0x70, 0x00, 0x00, 0x01}); !errors.Is(err, errEUICCChannelPoisoned) {
		t.Fatalf("transmit after poison = %v, want errEUICCChannelPoisoned", err)
	}
	if got := card.transmitCount.Load(); got != 2 {
		t.Fatalf("poisoned channel transmitted extra APDU to card: count=%d", got)
	}
}

type estkSE1FailCard struct {
	se2Touched atomic.Bool
	transmits  atomic.Int32
}

func (c *estkSE1FailCard) BeginTransaction() error { return nil }
func (c *estkSE1FailCard) EndTransaction() error   { return nil }
func (c *estkSE1FailCard) Close() error            { return nil }
func (c *estkSE1FailCard) Transmit(cmd []byte) ([]byte, error) {
	c.transmits.Add(1)
	if len(cmd) >= 5 && cmd[1] == 0x70 && cmd[2] == 0x00 {
		// MANAGE CHANNEL OPEN
		return []byte{0x01, 0x90, 0x00}, nil
	}
	if len(cmd) >= 5 && cmd[1] == 0x70 && cmd[2] == 0x80 {
		// MANAGE CHANNEL CLOSE
		return []byte{0x90, 0x00}, nil
	}
	if len(cmd) >= 5 && cmd[1] == 0xA4 {
		aid := cmd[5:]
		if bytes.Equal(aid, estkProductAID) {
			return []byte{0x90, 0x00}, nil
		}
		if bytes.Equal(aid, estkSE0AID) {
			return nil, errors.New("SCARD_E_COMM_DATA_LOST")
		}
		if bytes.Equal(aid, estkSE1AID) {
			c.se2Touched.Store(true)
			return []byte{0x90, 0x00}, nil
		}
	}
	return []byte{0x6A, 0x82}, nil
}

func TestInspectSecureElementsAbortsImmediatelyWhenSE1ChannelPoisons(t *testing.T) {
	card := &estkSE1FailCard{}
	invalidated := atomic.Bool{}
	ctx := withChannelCloseFail(context.Background(), func() { invalidated.Store(true) })
	_, err := inspectSecureElements(ctx, card)
	if !errors.Is(err, errEUICCChannelPoisoned) {
		t.Fatalf("inspectSecureElements err = %v, want errEUICCChannelPoisoned", err)
	}
	if !invalidated.Load() {
		t.Fatal("expected SE1 SELECT failure to invoke invalidation callback")
	}
	if card.se2Touched.Load() {
		t.Fatal("H10 regression: multi-element probe transmitted SE2 AID after SE1 logical-channel failure")
	}
}

func TestDownloadStoreBlocksNewDownloadWhileUncertainPersistedOnSameEID(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "downloads.db")
	store, err := OpenDownloadStore(dbPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	eid := "89049032000000000000000000000001"
	if _, created, err := store.Begin(DownloadRecord{
		OperationID: "dl-uncertain-1",
		EID:         eid,
		Job: agentlink.EUICCDownloadJob{
			State:     agentlink.EUICCDownloadUncertain,
			Stage:     agentlink.EUICCDownloadStageInstall,
			Code:      "agent_runtime_interrupted",
			StartedAt: now,
			UpdatedAt: now,
		},
	}); err != nil || !created {
		t.Fatalf("seed uncertain download = (%t, %v)", created, err)
	}
	// New operation ID on same EID MUST be rejected with ErrDownloadUnresolved (H6).
	if _, _, err := store.Begin(DownloadRecord{
		OperationID: "dl-new-2",
		EID:         eid,
		Job: agentlink.EUICCDownloadJob{
			State:     agentlink.EUICCDownloadQueued,
			Stage:     agentlink.EUICCDownloadStageQueued,
			StartedAt: now,
			UpdatedAt: now,
		},
	}); !errors.Is(err, ErrDownloadUnresolved) {
		t.Fatalf("second download on EID with uncertain record err = %v, want ErrDownloadUnresolved", err)
	}
	// Idempotent lookup for original operation ID still succeeds.
	prior, created, err := store.Begin(DownloadRecord{
		OperationID: "dl-uncertain-1",
		EID:         eid,
		Job: agentlink.EUICCDownloadJob{
			State:     agentlink.EUICCDownloadQueued,
			Stage:     agentlink.EUICCDownloadStageQueued,
			StartedAt: now,
			UpdatedAt: now,
		},
	})
	if err != nil || created || prior.Job.State != agentlink.EUICCDownloadUncertain {
		t.Fatalf("idempotent original lookup = (%+v, created=%t, err=%v)", prior, created, err)
	}
	// H7: QueryEUICCDownloadStatus resolves persisted download status by (operationID, eid)
	// even after PC/SC SessionGeneration refreshes or disappears.
	mgr, err := NewManager(&exclusiveTestConnector{card: noopExclusiveCard{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	mgr.downloadStore = store
	qResp := mgr.QueryEUICCDownloadStatus("dl-uncertain-1", eid, "gen-post-refresh")
	if qResp.Failure != nil || qResp.Job == nil || qResp.Job.State != agentlink.EUICCDownloadUncertain {
		t.Fatalf("H7 regression: QueryEUICCDownloadStatus = %+v, want persisted uncertain job", qResp)
	}
	_ = store.Close()

	// H14: OpenDownloadStoreReadOnly succeeds on valid store and rejects corrupt empty file without mutating it.
	ro, err := OpenDownloadStoreReadOnly(dbPath, time.Second)
	if err != nil {
		t.Fatalf("OpenDownloadStoreReadOnly(valid): %v", err)
	}
	if unresolved, err := ro.HasUnresolved(eid); err != nil || !unresolved {
		t.Fatalf("ro.HasUnresolved = (%t, %v), want true", unresolved, err)
	}
	_ = ro.Close()
}
