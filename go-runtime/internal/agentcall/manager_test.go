package agentcall

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
)

type operatorFunc func(context.Context, agentmodem.Operation) (agentmodem.OperationResult, error)

func (function operatorFunc) Operate(ctx context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
	return function(ctx, operation)
}

func TestManagerCommitsLeaseBeforeDialAndMakesRetryIdempotent(t *testing.T) {
	store := openTestStore(t)
	dials := 0
	operator := operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		if operation.Action == agentmodem.OperationCallStatus {
			state := "idle"
			if dials > 0 {
				state = "dialing"
			}
			return callResult(state, false), nil
		}
		dials++
		records, err := store.Records()
		if err != nil || len(records) != 1 || records[0].LeaseID != operation.LeaseID {
			t.Fatalf("lease was not durable before dial: records=%+v err=%v", records, err)
		}
		return callResult("dialing", false), nil
	})
	manager, _ := NewManager(store, operator)
	now := time.Unix(1700000000, 0)
	manager.now = func() time.Time { return now }
	operation := testOperation(agentmodem.OperationCallDial)
	operation.Number = "+15550100123"
	first, err := manager.Operate(context.Background(), operation)
	if err != nil || first.LeaseID != operation.LeaseID || dials != 1 {
		t.Fatalf("first=%+v dials=%d err=%v", first, dials, err)
	}
	if !first.LeaseUntil.Equal(now.Add(leaseDuration)) {
		t.Fatalf("successful dial lease was not reduced to the normal window: %s", first.LeaseUntil)
	}
	records, err := store.Records()
	if err != nil || len(records) != 1 || !records[0].ExpiresAt.Equal(first.LeaseUntil) {
		t.Fatalf("stored lease=%+v result=%+v err=%v", records, first, err)
	}
	second, err := manager.Operate(context.Background(), operation)
	if err != nil || second.Call.State != "dialing" || dials != 1 {
		t.Fatalf("retry=%+v dials=%d err=%v", second, dials, err)
	}
}

func TestAmbiguousDialSurvivesRestartAndExpiredLeasePhysicallyHangsUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "paid-calls.db")
	store, err := Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		if operation.Action == agentmodem.OperationCallStatus {
			return callResult("idle", false), nil
		}
		return agentmodem.OperationResult{}, errors.New("AT response was lost")
	}))
	now := time.Unix(1700000000, 0)
	manager.now = func() time.Time { return now }
	operation := testOperation(agentmodem.OperationCallDial)
	operation.Number = "+15550100123"
	if _, err := manager.Operate(context.Background(), operation); err == nil {
		t.Fatal("ambiguous dial unexpectedly succeeded")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	hangups := 0
	restarted, _ := NewManager(reopened, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		if operation.Action != agentmodem.OperationCallHangup {
			t.Fatalf("restart operation=%s", operation.Action)
		}
		hangups++
		return callResult("idle", true), nil
	}))
	restarted.now = func() time.Time { return now.Add(time.Minute) }
	if err := restarted.sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	records, err := reopened.Records()
	if err != nil || len(records) != 0 || hangups != 1 {
		t.Fatalf("records=%+v hangups=%d err=%v", records, hangups, err)
	}
}

func TestWatchdogKeepsBoundedRetryingUntilPhysicalHangupIsConfirmed(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0)
	if _, _, err := store.Begin(testRecord(now.Add(-time.Second))); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	manager, _ := NewManager(store, operatorFunc(func(context.Context, agentmodem.Operation) (agentmodem.OperationResult, error) {
		attempts++
		if attempts == 6 {
			return callResult("idle", true), nil
		}
		return agentmodem.OperationResult{}, errors.New("hangup not confirmed")
	}))
	manager.now = func() time.Time { return now }
	for index := 0; index < 6; index++ {
		if err := manager.sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(hangupRetryMaximum)
	}
	records, err := store.Records()
	if err != nil || attempts != 6 || len(records) != 0 {
		t.Fatalf("attempts=%d records=%+v err=%v", attempts, records, err)
	}
}

func TestLeaseRenewalRequiresExactAttachmentCardAndLease(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0)
	if _, _, err := store.Begin(testRecord(now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	statusCalls := 0
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		if operation.Action != agentmodem.OperationCallStatus {
			t.Fatalf("unexpected modem action during renewal: %s", operation.Action)
		}
		statusCalls++
		return callResult("active", false), nil
	}))
	manager.now = func() time.Time { return now }
	operation := testOperation(agentmodem.OperationCallRenew)
	result, err := manager.Operate(context.Background(), operation)
	if err != nil || !result.LeaseUntil.Equal(now.Add(leaseDuration)) ||
		!result.Call.Authoritative || result.Call.State != "active" || statusCalls != 1 {
		t.Fatalf("result=%+v statusCalls=%d err=%v", result, statusCalls, err)
	}
	operation.AttachmentID = "replacement"
	if _, err := manager.Operate(context.Background(), operation); !errors.Is(err, ErrLeaseMismatch) {
		t.Fatalf("replacement renewal error=%v", err)
	}
	if statusCalls != 1 {
		t.Fatalf("mismatched renewal touched the modem: statusCalls=%d", statusCalls)
	}
}

func TestLeaseRenewalDoubleConfirmsRemoteIdleAndClearsLease(t *testing.T) {
	for _, initialState := range []string{"ringing_out", "active"} {
		t.Run(initialState, func(t *testing.T) {
			store := openTestStore(t)
			now := time.Unix(1700000000, 0).UTC()
			if _, _, err := store.Begin(testRecord(now.Add(5 * time.Second))); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			states := []string{initialState, "idle", "idle"}
			var statusTimes []time.Time
			manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
				if operation.Action != agentmodem.OperationCallStatus {
					t.Fatalf("unexpected operation=%s", operation.Action)
				}
				mu.Lock()
				idx := len(statusTimes)
				statusTimes = append(statusTimes, time.Now())
				state := states[idx]
				mu.Unlock()
				return callResult(state, false), nil
			}))
			manager.now = func() time.Time { return now }

			operation := testOperation(agentmodem.OperationCallRenew)
			first, err := manager.Operate(context.Background(), operation)
			if err != nil || first.LeaseID != operation.LeaseID || !first.Call.Authoritative ||
				first.Call.State != initialState || first.Call.TerminalConfirmed {
				t.Fatalf("first renew=%+v err=%v", first, err)
			}
			records, err := store.Records()
			if err != nil || len(records) != 1 {
				t.Fatalf("expected active lease after %s: records=%+v err=%v", initialState, records, err)
			}

			second, err := manager.Operate(context.Background(), operation)
			if err != nil {
				t.Fatalf("remote idle renew err=%v", err)
			}
			if second.LeaseID != "" || !second.LeaseUntil.IsZero() {
				t.Fatalf("confirmed remote idle kept lease: %+v", second)
			}
			if !second.Call.Authoritative || second.Call.State != "idle" ||
				!second.Call.TerminalConfirmed || second.Call.Strategy != "remote_idle" ||
				second.Call.ObservedAt.IsZero() {
				t.Fatalf("unexpected remote idle result: %+v", second.Call)
			}
			records, err = store.Records()
			if err != nil || len(records) != 0 {
				t.Fatalf("durable lease was not cleared on confirmed remote idle: records=%+v err=%v", records, err)
			}
			if len(statusTimes) != 3 {
				t.Fatalf("statusCalls=%d want 3", len(statusTimes))
			}
			if gap := statusTimes[2].Sub(statusTimes[1]); gap < 300*time.Millisecond {
				t.Fatalf("double-confirm wait was too short: %s", gap)
			}
		})
	}
}

func TestLeaseRenewalSingleIdleGlitchRetainsLeaseAndReturnsFreshState(t *testing.T) {
	t.Run("second sample non-idle", func(t *testing.T) {
		store := openTestStore(t)
		now := time.Unix(1700000000, 0).UTC()
		if _, _, err := store.Begin(testRecord(now.Add(5 * time.Second))); err != nil {
			t.Fatal(err)
		}
		calls := 0
		manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
			if operation.Action != agentmodem.OperationCallStatus {
				t.Fatalf("unexpected operation=%s", operation.Action)
			}
			calls++
			if calls == 1 {
				return callResult("idle", false), nil
			}
			return callResult("active", false), nil
		}))
		manager.now = func() time.Time { return now }
		operation := testOperation(agentmodem.OperationCallRenew)
		result, err := manager.Operate(context.Background(), operation)
		if err != nil {
			t.Fatalf("single-glitch renew err=%v", err)
		}
		if calls != 2 || result.LeaseID != operation.LeaseID || !result.LeaseUntil.Equal(now.Add(leaseDuration)) {
			t.Fatalf("calls=%d result=%+v", calls, result)
		}
		if !result.Call.Authoritative || result.Call.State != "active" || result.Call.TerminalConfirmed {
			t.Fatalf("single-glitch returned stale/idle call state: %+v", result.Call)
		}
		records, err := store.Records()
		if err != nil || len(records) != 1 {
			t.Fatalf("single-glitch cleared lease: records=%+v err=%v", records, err)
		}
	})

	t.Run("second sample error", func(t *testing.T) {
		store := openTestStore(t)
		now := time.Unix(1700000000, 0).UTC()
		if _, _, err := store.Begin(testRecord(now.Add(5 * time.Second))); err != nil {
			t.Fatal(err)
		}
		calls := 0
		manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
			calls++
			if calls == 1 {
				return callResult("idle", false), nil
			}
			return agentmodem.OperationResult{}, errors.New("temporary AT glitch")
		}))
		manager.now = func() time.Time { return now }
		operation := testOperation(agentmodem.OperationCallRenew)
		result, err := manager.Operate(context.Background(), operation)
		if err != nil {
			t.Fatalf("renew err=%v", err)
		}
		if calls != 2 || result.LeaseID != operation.LeaseID || result.Call.Authoritative || result.Call.State != "" {
			t.Fatalf("unconfirmed idle leaked after second-sample error: calls=%d result=%+v", calls, result)
		}
		records, err := store.Records()
		if err != nil || len(records) != 1 {
			t.Fatalf("unconfirmed idle cleared lease: records=%+v err=%v", records, err)
		}
	})
}

func TestLeaseRenewalPreservesRenewWhenStatusQueryFails(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0).UTC()
	if _, _, err := store.Begin(testRecord(now.Add(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		return agentmodem.OperationResult{}, errors.New("AT busy")
	}))
	manager.now = func() time.Time { return now }
	operation := testOperation(agentmodem.OperationCallRenew)
	result, err := manager.Operate(context.Background(), operation)
	if err != nil {
		t.Fatalf("status failure broke renew: %v", err)
	}
	if result.LeaseID != operation.LeaseID || !result.LeaseUntil.Equal(now.Add(leaseDuration)) ||
		result.Call.Authoritative || result.Call.State != "" {
		t.Fatalf("unexpected result=%+v", result)
	}
}

func TestLeaseRenewalRespectsContextCancelDuringRemoteIdleConfirmation(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0).UTC()
	if _, _, err := store.Begin(testRecord(now.Add(5 * time.Second))); err != nil {
		t.Fatal(err)
	}
	calls := 0
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		calls++
		return callResult("idle", false), nil
	}))
	manager.now = func() time.Time { return now }
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := manager.Operate(ctx, testOperation(agentmodem.OperationCallRenew)); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("canceled wait still re-queried status: calls=%d", calls)
	}
	records, err := store.Records()
	if err != nil || len(records) != 1 {
		t.Fatalf("canceled wait cleared lease: records=%+v err=%v", records, err)
	}
}

func TestLeaseRenewalCanceledContextDuringStatusProbeDoesNotRenewLease(t *testing.T) {
	t.Run("canceled during first status probe", func(t *testing.T) {
		store := openTestStore(t)
		now := time.Unix(1700000000, 0).UTC()
		initialExpiry := now.Add(5 * time.Second)
		if _, _, err := store.Begin(testRecord(initialExpiry)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		manager, _ := NewManager(store, operatorFunc(func(_ context.Context, _ agentmodem.Operation) (agentmodem.OperationResult, error) {
			cancel()
			return agentmodem.OperationResult{}, errors.New("status interrupted")
		}))
		manager.now = func() time.Time { return now }
		if _, err := manager.Operate(ctx, testOperation(agentmodem.OperationCallRenew)); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		records, err := store.Records()
		if err != nil || len(records) != 1 || !records[0].ExpiresAt.Equal(initialExpiry) {
			t.Fatalf("canceled first status probe extended lease: records=%+v want=%s err=%v", records, initialExpiry, err)
		}
	})

	t.Run("canceled during second status probe", func(t *testing.T) {
		store := openTestStore(t)
		now := time.Unix(1700000000, 0).UTC()
		initialExpiry := now.Add(5 * time.Second)
		if _, _, err := store.Begin(testRecord(initialExpiry)); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		manager, _ := NewManager(store, operatorFunc(func(_ context.Context, _ agentmodem.Operation) (agentmodem.OperationResult, error) {
			calls++
			if calls == 1 {
				return callResult("idle", false), nil
			}
			cancel()
			return agentmodem.OperationResult{}, errors.New("confirm interrupted")
		}))
		manager.now = func() time.Time { return now }
		if _, err := manager.Operate(ctx, testOperation(agentmodem.OperationCallRenew)); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		records, err := store.Records()
		if err != nil || len(records) != 1 || !records[0].ExpiresAt.Equal(initialExpiry) {
			t.Fatalf("canceled second status probe extended lease: records=%+v want=%s err=%v", records, initialExpiry, err)
		}
	})
}

func TestDTMFRequiresExactLeaseWithoutExtendingIt(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0)
	expiresAt := now.Add(7 * time.Second)
	if _, _, err := store.Begin(testRecord(expiresAt)); err != nil {
		t.Fatal(err)
	}
	operations := 0
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		operations++
		if operation.Action != agentmodem.OperationCallDTMF || operation.Signal != "5" {
			t.Fatalf("operation=%+v", operation)
		}
		return callResult("active", false), nil
	}))
	manager.now = func() time.Time { return now }
	operation := testOperation(agentmodem.OperationCallDTMF)
	operation.Signal = "5"
	if result, err := manager.Operate(context.Background(), operation); err != nil || result.Call.State != "active" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	records, err := store.Records()
	if err != nil || len(records) != 1 || !records[0].ExpiresAt.Equal(expiresAt) {
		t.Fatalf("DTMF extended lease: records=%+v err=%v", records, err)
	}
	operation.LeaseID = "different-lease"
	if _, err := manager.Operate(context.Background(), operation); !errors.Is(err, ErrLeaseMismatch) || operations != 1 {
		t.Fatalf("mismatched lease err=%v operations=%d", err, operations)
	}
}

func TestHangupCannotClearLeaseBetweenDurableArmAndDial(t *testing.T) {
	store := openTestStore(t)
	dialEntered := make(chan struct{})
	releaseDial := make(chan struct{})
	hangupEntered := make(chan struct{})
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		switch operation.Action {
		case agentmodem.OperationCallStatus:
			return callResult("idle", false), nil
		case agentmodem.OperationCallDial:
			close(dialEntered)
			<-releaseDial
			return callResult("dialing", false), nil
		case agentmodem.OperationCallHangup:
			close(hangupEntered)
			return callResult("idle", true), nil
		default:
			return agentmodem.OperationResult{}, errors.New("unexpected operation")
		}
	}))
	dialOperation := testOperation(agentmodem.OperationCallDial)
	dialOperation.Number = "+15550100123"
	dialDone := make(chan error, 1)
	go func() { _, err := manager.Operate(context.Background(), dialOperation); dialDone <- err }()
	<-dialEntered
	hangupDone := make(chan error, 1)
	hangupStarted := make(chan struct{})
	go func() {
		close(hangupStarted)
		hangup := testOperation(agentmodem.OperationCallHangup)
		hangup.LeaseID = ""
		_, err := manager.Operate(context.Background(), hangup)
		hangupDone <- err
	}()
	<-hangupStarted
	select {
	case <-hangupEntered:
		t.Fatal("hangup crossed the durable-arm/dial critical section")
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseDial)
	if err := <-dialDone; err != nil {
		t.Fatal(err)
	}
	if err := <-hangupDone; err != nil {
		t.Fatal(err)
	}
	records, err := store.Records()
	if err != nil || len(records) != 0 {
		t.Fatalf("records=%+v err=%v", records, err)
	}
}

func TestSMSUsesPaidCallCoordinatorAndCannotDelayLeaseHangup(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0)
	if _, _, err := store.Begin(testRecord(now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	modemOperations := 0
	manager, _ := NewManager(store, operatorFunc(func(context.Context, agentmodem.Operation) (agentmodem.OperationResult, error) {
		modemOperations++
		return agentmodem.OperationResult{}, nil
	}))
	operation := testOperation(agentmodem.OperationSMSSend)
	operation.LeaseID, operation.Number, operation.Body = "", "+15550100124", "test"
	if _, err := manager.Operate(context.Background(), operation); !errors.Is(err, ErrAuxiliaryDuringCall) {
		t.Fatalf("SMS during paid-call lease error=%v", err)
	}
	if modemOperations != 0 {
		t.Fatalf("blocked SMS reached modem %d times", modemOperations)
	}
}

func TestSMSPassesThroughCoordinatorWithoutPaidCallLease(t *testing.T) {
	store := openTestStore(t)
	manager, _ := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		if operation.Action != agentmodem.OperationSMSList {
			t.Fatalf("operation=%s", operation.Action)
		}
		return agentmodem.OperationResult{SMS: agentmodem.SMSResult{State: "listed", Messages: []agentmodem.SMSMessage{}}}, nil
	}))
	operation := testOperation(agentmodem.OperationSMSList)
	operation.LeaseID = ""
	result, err := manager.Operate(context.Background(), operation)
	if err != nil || result.SMS.State != "listed" || result.SMS.Messages == nil {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestTypedSIMAuxiliaryUsesPaidCallFence(t *testing.T) {
	store := openTestStore(t)
	now := time.Unix(1700000000, 0)
	if _, _, err := store.Begin(testRecord(now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	manager, _ := NewManager(store, operatorFunc(func(context.Context, agentmodem.Operation) (agentmodem.OperationResult, error) {
		return agentmodem.OperationResult{}, nil
	}))
	called := false
	err := manager.DoAuxiliary(context.Background(), "862547055201716", func(context.Context) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrAuxiliaryDuringCall) || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
	if err := store.ClearTarget("attachment-1", "862547055201716", "8985200000000000001"); err != nil {
		t.Fatal(err)
	}
	if err := manager.DoAuxiliary(context.Background(), "862547055201716", func(context.Context) error {
		called = true
		return nil
	}); err != nil || !called {
		t.Fatalf("err=%v called=%v", err, called)
	}
}

func TestBackgroundScannerYieldsToAnyPaidCallLease(t *testing.T) {
	store := openTestStore(t)
	now := time.Now().UTC()
	if _, _, err := store.Begin(testRecord(now.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	manager, _ := NewManager(store, operatorFunc(func(context.Context, agentmodem.Operation) (agentmodem.OperationResult, error) {
		t.Fatal("background scanner reached modem while a paid lease existed")
		return agentmodem.OperationResult{}, nil
	}))
	called := false
	err := manager.DoBackgroundScan(context.Background(), func(context.Context) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrAuxiliaryDuringCall) || called {
		t.Fatalf("err=%v called=%t", err, called)
	}
}

func TestManagerRunIdleZeroReadsUntilWakeAndReturnsToZero(t *testing.T) {
	store := openTestStore(t)
	hangups := make(chan struct{}, 4)
	now := time.Unix(1700000000, 0)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	setNow := func(t time.Time) {
		nowMu.Lock()
		now = t
		nowMu.Unlock()
	}

	manager, err := NewManager(store, operatorFunc(func(_ context.Context, operation agentmodem.Operation) (agentmodem.OperationResult, error) {
		switch operation.Action {
		case agentmodem.OperationCallStatus:
			return callResult("idle", false), nil
		case agentmodem.OperationCallDial:
			return callResult("dialing", false), nil
		case agentmodem.OperationCallHangup:
			hangups <- struct{}{}
			return callResult("idle", true), nil
		default:
			return agentmodem.OperationResult{}, nil
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	manager.now = getNow

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runDone := make(chan error, 1)
	go func() {
		runDone <- manager.Run(ctx)
	}()

	// Allow startup sweep to finish, then confirm 0 bbolt read txns while idle across > watchdogEvery.
	time.Sleep(100 * time.Millisecond)
	idleStart := store.db.Stats().TxN
	time.Sleep(700 * time.Millisecond)
	idleEnd := store.db.Stats().TxN
	if idleEnd != idleStart {
		t.Fatalf("idle Run executed %d bbolt read txns (want 0)", idleEnd-idleStart)
	}

	// Begin a paid-call lease -> Run must wake and start ticking/sweeping.
	op := testOperation(agentmodem.OperationCallDial)
	op.Number = "+15550100123"
	if _, err := manager.Operate(context.Background(), op); err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	// Advance clock past lease expiry and ensure watchdog clears the lease.
	setNow(now.Add(leaseDuration + time.Second))
	select {
	case <-hangups:
	case <-time.After(2 * time.Second):
		t.Fatal("watchdog did not wake and hang up expired lease")
	}

	// Wait for sweep to finish clearing lease and observe 0 reads once idle again.
	time.Sleep(150 * time.Millisecond)
	postClearStart := store.db.Stats().TxN
	time.Sleep(700 * time.Millisecond)
	postClearEnd := store.db.Stats().TxN
	if postClearEnd != postClearStart {
		t.Fatalf("Run did not return to 0 reads after lease cleared: delta=%d", postClearEnd-postClearStart)
	}

	cancel()
	if err := <-runDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Run error=%v", err)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(filepath.Join(t.TempDir(), "state", "paid-calls.db"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func testOperation(action agentmodem.OperationAction) agentmodem.Operation {
	return agentmodem.Operation{
		OperationID: "operation-1", AttachmentID: "attachment-1", EquipmentID: "862547055201716",
		CardID: "8985200000000000001", Action: action, LeaseID: "lease-1",
	}
}

func testRecord(expiresAt time.Time) Record {
	operation := testOperation(agentmodem.OperationCallDial)
	return Record{
		SchemaVersion: schemaVersion, LeaseID: operation.LeaseID, OperationID: operation.OperationID,
		AttachmentID: operation.AttachmentID, EquipmentID: operation.EquipmentID, CardID: operation.CardID,
		Direction: "out", ExpiresAt: expiresAt,
	}
}

func callResult(state string, terminal bool) agentmodem.OperationResult {
	return agentmodem.OperationResult{Call: agentmodem.CallResult{
		State: state, ObservedAt: time.Now(), Authoritative: true, TerminalConfirmed: terminal,
		Strategy: func() string {
			if terminal {
				return "already_idle"
			}
			return ""
		}(),
	}}
}
