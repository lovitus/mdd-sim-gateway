// Package agentcontrol owns the one Agent runtime shared by service, CLI, and
// GUI frontends. A runtime exit is reported; it is never auto-restarted here.
package agentcontrol

import (
	"context"
	"errors"
	"sync"
	"time"
)

type State string

const (
	StateStopped  State = "stopped"
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopping State = "stopping"
	StateFailed   State = "failed"
)

var (
	ErrConflict          = errors.New("agent runtime transition conflicts with current state")
	ErrStartFailed       = errors.New("agent runtime exited before becoming ready")
	ErrRescanUnavailable = errors.New("PC/SC reader rescan is unavailable")
	ErrGuardUnavailable  = errors.New("Windows data guard is unavailable")
)

type ReaderRescanner interface {
	RescanReaders(context.Context) error
}

type ReaderRescannerFunc func(context.Context) error

func (fn ReaderRescannerFunc) RescanReaders(ctx context.Context) error { return fn(ctx) }

type DataGuardStatus struct {
	WFPEnforced      bool   `json:"wfp_enforced"`
	QuarantineActive bool   `json:"quarantine_active"`
	InterfaceLUID    string `json:"interface_luid,omitempty"`
	BorrowActive     bool   `json:"borrow_active"`
	LastError        string `json:"last_error,omitempty"`
}

type DataGuardController interface {
	DataGuardStatus(context.Context, []string) DataGuardStatus
	ReconcileDataGuard(context.Context, []string) (DataGuardStatus, error)
}

type Worker interface {
	// Run blocks until the runtime stops. It must call ready exactly when local
	// device ownership and required background loops are established.
	Run(ctx context.Context, ready func()) error
}

type Snapshot struct {
	RuntimeConfig  *RuntimeConfig  `json:"runtime_config,omitempty"`
	CoreConnection *CoreConnection `json:"core_connection,omitempty"`
	State          State           `json:"state"`
	Generation     uint64          `json:"generation"`
	ChangedAt      time.Time       `json:"changed_at"`
	Code           string          `json:"code,omitempty"`
	Detail         string          `json:"detail,omitempty"`
}

// CoreConnection describes the control link, not SIM or call readiness. Raw
// transport errors remain in the local log rather than this display contract.
type CoreConnection struct {
	State     string    `json:"state"`
	ChangedAt time.Time `json:"changed_at"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
}

type Controller struct {
	runtimeConfig   *RuntimeConfig
	mu              sync.Mutex
	worker          Worker
	readerRescanner ReaderRescanner
	dataGuard       DataGuardController
	now             func() time.Time
	snapshot        Snapshot
	cancel          context.CancelFunc
	done            chan struct{}
}

func New(worker Worker, now func() time.Time, runtimeConfig ...RuntimeConfig) (*Controller, error) {
	if worker == nil {
		return nil, errors.New("agent worker is required")
	}
	if now == nil {
		now = time.Now
	}
	var identity *RuntimeConfig
	if len(runtimeConfig) > 0 {
		copy := runtimeConfig[0]
		identity = &copy
	}
	return &Controller{worker: worker, runtimeConfig: identity, now: now, snapshot: Snapshot{
		State: StateStopped, ChangedAt: now().UTC(),
	}}, nil
}

func (controller *Controller) Status() Snapshot {
	controller.mu.Lock()
	defer controller.mu.Unlock()
	snapshot := controller.snapshot
	if controller.runtimeConfig != nil {
		copy := *controller.runtimeConfig
		snapshot.RuntimeConfig = &copy
	}
	if provider, ok := controller.worker.(interface{ CoreConnection() CoreConnection }); ok {
		connection := provider.CoreConnection()
		// A retained link snapshot must not outlive its runtime owner.
		if snapshot.State != StateRunning && snapshot.State != StateStarting {
			connection = CoreConnection{State: "stopped", ChangedAt: snapshot.ChangedAt}
		}
		snapshot.CoreConnection = &connection
	}
	return snapshot
}

func (controller *Controller) SetReaderRescanner(rescanner ReaderRescanner) {
	controller.mu.Lock()
	controller.readerRescanner = rescanner
	controller.mu.Unlock()
}

func (controller *Controller) RescanReaders(ctx context.Context) error {
	controller.mu.Lock()
	rescanner := controller.readerRescanner
	state := controller.snapshot.State
	controller.mu.Unlock()
	if rescanner == nil {
		if workerRescan, ok := controller.worker.(ReaderRescanner); ok {
			rescanner = workerRescan
		}
	}
	if rescanner == nil || (state != StateRunning && state != StateStarting) {
		return ErrRescanUnavailable
	}
	return rescanner.RescanReaders(ctx)
}

func (controller *Controller) SetDataGuard(guard DataGuardController) {
	controller.mu.Lock()
	controller.dataGuard = guard
	controller.mu.Unlock()
}

func (controller *Controller) DataGuardStatus(ctx context.Context, attachmentIDs []string) (DataGuardStatus, error) {
	controller.mu.Lock()
	guard := controller.dataGuard
	controller.mu.Unlock()
	if guard == nil {
		if workerGuard, ok := controller.worker.(DataGuardController); ok {
			guard = workerGuard
		}
	}
	if guard == nil {
		return DataGuardStatus{LastError: ErrGuardUnavailable.Error()}, ErrGuardUnavailable
	}
	return guard.DataGuardStatus(ctx, attachmentIDs), nil
}

func (controller *Controller) ReconcileDataGuard(ctx context.Context, attachmentIDs []string) (DataGuardStatus, error) {
	controller.mu.Lock()
	guard := controller.dataGuard
	controller.mu.Unlock()
	if guard == nil {
		if workerGuard, ok := controller.worker.(DataGuardController); ok {
			guard = workerGuard
		}
	}
	if guard == nil {
		return DataGuardStatus{LastError: ErrGuardUnavailable.Error()}, ErrGuardUnavailable
	}
	return guard.ReconcileDataGuard(ctx, attachmentIDs)
}

func (controller *Controller) Start(ctx context.Context) (Snapshot, error) {
	controller.mu.Lock()
	if controller.snapshot.State == StateStarting || controller.snapshot.State == StateRunning ||
		controller.snapshot.State == StateStopping {
		snapshot := controller.snapshot
		controller.mu.Unlock()
		return snapshot, ErrConflict
	}
	runContext, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	var readyOnce sync.Once
	controller.cancel = cancel
	controller.done = done
	controller.snapshot = Snapshot{
		State: StateStarting, Generation: controller.snapshot.Generation + 1,
		ChangedAt: controller.now().UTC(), Code: "runtime_starting",
	}
	generation := controller.snapshot.Generation
	controller.mu.Unlock()

	go controller.run(runContext, generation, done, func() { readyOnce.Do(func() { close(ready) }) })
	select {
	case <-ready:
		controller.mu.Lock()
		if controller.snapshot.Generation == generation && controller.snapshot.State == StateStarting {
			controller.snapshot.State = StateRunning
			controller.snapshot.ChangedAt = controller.now().UTC()
			controller.snapshot.Code = "runtime_running"
		}
		snapshot := controller.snapshot
		controller.mu.Unlock()
		if snapshot.State != StateRunning {
			return snapshot, ErrStartFailed
		}
		return snapshot, nil
	case <-done:
		return controller.Status(), ErrStartFailed
	case <-ctx.Done():
		controller.mu.Lock()
		if controller.snapshot.Generation == generation && controller.snapshot.State == StateStarting {
			controller.snapshot.State = StateStopping
			controller.snapshot.ChangedAt = controller.now().UTC()
			controller.snapshot.Code = "start_cancelled_waiting_for_runtime"
		}
		controller.mu.Unlock()
		cancel()
		return controller.Status(), ctx.Err()
	}
}

func (controller *Controller) Stop(ctx context.Context) (Snapshot, error) {
	controller.mu.Lock()
	switch controller.snapshot.State {
	case StateStopped:
		snapshot := controller.snapshot
		controller.mu.Unlock()
		return snapshot, nil
	case StateFailed:
		controller.snapshot.State = StateStopped
		controller.snapshot.ChangedAt = controller.now().UTC()
		controller.snapshot.Code = "runtime_stopped"
		controller.snapshot.Detail = ""
		snapshot := controller.snapshot
		controller.mu.Unlock()
		return snapshot, nil
	case StateStopping:
		// Continue waiting for the one existing shutdown below.
	default:
		controller.snapshot.State = StateStopping
		controller.snapshot.ChangedAt = controller.now().UTC()
		controller.snapshot.Code = "runtime_stopping"
		controller.cancel()
	}
	done := controller.done
	controller.mu.Unlock()

	select {
	case <-done:
		return controller.Status(), nil
	case <-ctx.Done():
		return controller.Status(), ctx.Err()
	}
}

func (controller *Controller) run(ctx context.Context, generation uint64, done chan struct{}, ready func()) {
	err := controller.worker.Run(ctx, ready)
	controller.mu.Lock()
	if controller.snapshot.Generation == generation {
		if controller.snapshot.State == StateStopping {
			controller.snapshot = Snapshot{
				State: StateStopped, Generation: generation,
				ChangedAt: controller.now().UTC(), Code: "runtime_stopped",
			}
		} else {
			code := "runtime_exited"
			if err != nil {
				code = "runtime_failed"
			}
			controller.snapshot = Snapshot{
				State: StateFailed, Generation: generation,
				ChangedAt: controller.now().UTC(), Code: code,
			}
			if err != nil {
				controller.snapshot.Detail = err.Error()
			}
		}
		controller.cancel = nil
	}
	controller.mu.Unlock()
	close(done)
}
