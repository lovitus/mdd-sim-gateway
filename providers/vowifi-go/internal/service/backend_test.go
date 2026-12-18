// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/browsermedia"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/media"
)

func TestBackendDurableDrainBlocksNewPaidOperationsUntilExactResume(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.db")
	store, err := OpenBoltOperationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	runtime := &fakeRuntime{}
	backend, err := NewBackendWithStore("line-1", "native", "process-1", &fakeFactory{run: runtime}, store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	drained, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "apply-lease-1"})
	if err != nil || !drained.Draining || !drained.Status.Maintenance.Draining {
		t.Fatalf("drained=%+v err=%v", drained, err)
	}
	if _, err := backend.Stop(t.Context(), vowifiipc.LifecycleRequest{
		OperationID: "recovery-stop-during-drain", RequireIdle: true,
	}); operationCode(err) != "apply_drain_active" || runtime.closes.Load() != 0 {
		t.Fatalf("require-idle stop during drain closes=%d err=%v", runtime.closes.Load(), err)
	}
	if _, err := backend.SendMessage(t.Context(), vowifiipc.SendMessageRequest{
		OperationID: "send-after-drain", MessageID: "message-1", Recipient: "+100", Body: "blocked",
	}); operationCode(err) != "apply_drain_active" || runtime.messages.Load() != 0 {
		t.Fatalf("send after drain count=%d err=%v", runtime.messages.Load(), err)
	}
	if _, err := backend.StartCall(t.Context(), vowifiipc.StartCallRequest{
		OperationID: "call-after-drain", CallID: "call-1", Callee: "+100", MediaBufferMS: 500,
	}); operationCode(err) != "apply_drain_active" || runtime.callStarts.Load() != 0 {
		t.Fatalf("call after drain starts=%d err=%v", runtime.callStarts.Load(), err)
	}
	if _, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "wrong-lease"}); operationCode(err) != "maintenance_lease_mismatch" {
		t.Fatalf("wrong resume err=%v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenBoltOperationStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	backend, err = NewBackendWithStore("line-1", "native", "process-2", &fakeFactory{run: &fakeRuntime{}}, store)
	if err != nil {
		t.Fatal(err)
	}
	status, err := backend.Status(t.Context())
	if err != nil || !status.Maintenance.Draining {
		t.Fatalf("reopened status=%+v err=%v", status, err)
	}
	resumed, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "apply-lease-1"})
	if err != nil || resumed.Draining || resumed.Status.Maintenance.Draining {
		t.Fatalf("resumed=%+v err=%v", resumed, err)
	}
	// A retried EndDrain after a lost successful reply must report the true
	// resumed state instead of a permanent lease mismatch.
	again, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "apply-lease-1"})
	if err != nil || again.Draining || again.Status.Maintenance.Draining {
		t.Fatalf("idempotent resume=%+v err=%v", again, err)
	}
}

func TestBackendStatusReportsEffectiveNetworkSelection(t *testing.T) {
	runtime := &fakeRuntime{pdnFamily: "dual", responderID: "ims.apn.epc.mnc015.mcc234.pub.3gppnetwork.org"}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	status, err := backend.Status(t.Context())
	if err != nil || status.Runtime.PDNFamily != runtime.pdnFamily || status.Runtime.ResponderID != runtime.responderID {
		t.Fatalf("status=%+v err=%v", status.Runtime, err)
	}
}

func TestBackendManualRegisterIsDurableAndIdempotent(t *testing.T) {
	runtime := &fakeRuntime{}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	request := vowifiipc.RegisterRequest{OperationID: "register-1"}
	first, err := backend.Register(t.Context(), request)
	if err != nil || first.Code != "ims_registered" {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	second, err := backend.Register(t.Context(), request)
	if err != nil || second.Code != first.Code || runtime.registers.Load() != 1 {
		t.Fatalf("second=%+v registers=%d err=%v", second, runtime.registers.Load(), err)
	}
	if _, err := backend.Register(t.Context(), vowifiipc.RegisterRequest{OperationID: "runtime-start"}); operationCode(err) != "operation_id_reused" {
		t.Fatalf("cross-kind reuse err=%v", err)
	}
}

func TestMaintenanceRejectsPendingIncomingWithoutPersistingLease(t *testing.T) {
	runtime := &fakeRuntime{}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-for-drain"}); err != nil {
		t.Fatal(err)
	}
	runtime.pending = &vowifiipc.PendingIncomingCall{CallID: "ringing", Caller: "fixture-peer", Callee: "fixture-line", ReceivedAt: time.Now()}
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "maintenance-one"}); operationCode(err) != "incoming_call_pending" {
		t.Fatal(err)
	}
	if backend.drainLease != "" || runtime.closes.Load() != 0 || runtime.pending == nil {
		t.Fatal("rejected drain altered runtime ownership")
	}
	runtime.pending = nil
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "maintenance-one"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "maintenance-one"}); err != nil {
		t.Fatal(err)
	}
}

func TestBackendManualRegisterGatesBusyAndFailureStates(t *testing.T) {
	for name, prepare := range map[string]func(*Backend, *fakeRuntime){
		"stopped": func(*Backend, *fakeRuntime) {},
		"draining": func(backend *Backend, _ *fakeRuntime) {
			_, _ = backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-draining"})
			_, _ = backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "drain-1"})
		},
		"active call": func(backend *Backend, _ *fakeRuntime) {
			_, _ = backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-call"})
			backend.activeCall = &activeVoiceCall{}
		},
		"pending call": func(backend *Backend, runtime *fakeRuntime) {
			_, _ = backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-pending"})
			runtime.pending = &vowifiipc.PendingIncomingCall{CallID: "incoming-1", Caller: "+100", Callee: "+101", ReceivedAt: time.Now()}
		},
		"message send": func(backend *Backend, _ *fakeRuntime) {
			_, _ = backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-message"})
			backend.messageSends = 1
		},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := &fakeRuntime{}
			backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
			if err != nil {
				t.Fatal(err)
			}
			prepare(backend, runtime)
			if _, err := backend.Register(t.Context(), vowifiipc.RegisterRequest{OperationID: "register-gated"}); err == nil || runtime.registers.Load() != 0 {
				t.Fatalf("registers=%d err=%v", runtime.registers.Load(), err)
			}
		})
	}
	runtime := &fakeRuntime{registerErr: errors.New("REGISTER timeout")}
	backend, _ := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	_, _ = backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-failure"})
	if _, err := backend.Register(t.Context(), vowifiipc.RegisterRequest{OperationID: "register-failure"}); operationCode(err) != "ims_register_failed" {
		t.Fatalf("failure err=%v", err)
	}
}

func TestBackendDrainRefusesActiveCallWithoutEndingIt(t *testing.T) {
	call := newFakeVoiceCall()
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: &fakeRuntime{call: call}}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(t.Context(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+100", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "apply-lease-1"}); operationCode(err) != "active_call" || call.ends.Load() != 0 {
		t.Fatalf("drain active call ends=%d err=%v", call.ends.Load(), err)
	}
	if _, err := backend.EndCall(t.Context(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: "call-1", ReasonCode: "test_cleanup",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBackendDTMFUsesActiveCallAndReplaysWithoutDuplicateTone(t *testing.T) {
	call := newFakeVoiceCall()
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: &fakeRuntime{call: call}}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(t.Context(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+100", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	request := vowifiipc.SendDTMFRequest{OperationID: "dtmf-1", CallID: "call-1", Signal: "a"}
	result, err := backend.SendDTMF(t.Context(), request)
	if err != nil || result.Code != "dtmf_rtp" || call.dtmfs.Load() != 1 || call.lastSignal != "A" ||
		call.lastDuration != voicehost.DefaultDTMFDurationMS {
		t.Fatalf("result=%+v err=%v call=%+v", result, err, call)
	}
	if replay, err := backend.SendDTMF(t.Context(), request); err != nil || replay.Code != "dtmf_rtp" || call.dtmfs.Load() != 1 {
		t.Fatalf("replay=%+v err=%v tones=%d", replay, err, call.dtmfs.Load())
	}
	if _, err := backend.SendDTMF(t.Context(), vowifiipc.SendDTMFRequest{
		OperationID: "dtmf-wrong-call", CallID: "call-2", Signal: "5",
	}); operationCode(err) != "call_not_active" {
		t.Fatalf("wrong call err=%v", err)
	}
	if _, err := backend.EndCall(t.Context(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: "call-1", ReasonCode: "test_cleanup",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBackendDrainRefusesInFlightMessage(t *testing.T) {
	runtime := &fakeRuntime{messageStarted: make(chan struct{}, 1), messageRelease: make(chan struct{})}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := backend.SendMessage(t.Context(), vowifiipc.SendMessageRequest{
			OperationID: "message-send", MessageID: "message-1", Recipient: "+100", Body: "test",
		})
		done <- err
	}()
	select {
	case <-runtime.messageStarted:
	case <-time.After(time.Second):
		t.Fatal("message did not enter runtime")
	}
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "apply-lease-1"}); operationCode(err) != "operation_in_progress" {
		t.Fatalf("drain during message err=%v", err)
	}
	close(runtime.messageRelease)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: "apply-lease-1"}); err != nil {
		t.Fatal(err)
	}
}

func TestBackendRequireIdleStopIsAtomicWithPaidAndIncomingWork(t *testing.T) {
	t.Run("runtime_recovers_after_core_observation", func(t *testing.T) {
		runtime := &fakeRuntime{layers: fakeRecoveryLayers()}
		operations := NewMemoryOperationStore()
		backend, err := NewBackendWithStore("line-1", "native", "process-1", &fakeFactory{run: runtime}, operations)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
			t.Fatal(err)
		}
		observed, err := backend.Status(t.Context())
		if err != nil || observed.Tunnel.Condition != vowifiipc.LayerDegraded {
			t.Fatalf("initial recovery observation=%+v err=%v", observed.Tunnel, err)
		}
		runtime.layers = nil
		backend.mu.Lock()
		sequenceBefore := backend.sequence
		backend.mu.Unlock()
		_, stopErr := backend.Stop(t.Context(), vowifiipc.LifecycleRequest{
			OperationID: "stale-recovery-stop", RequireIdle: true,
		})
		backend.mu.Lock()
		sequenceAfter, conditionAfter := backend.sequence, backend.condition
		backend.mu.Unlock()
		_, reserved, lookupErr := operations.Lookup("process-1", "stale-recovery-stop")
		if operationCode(stopErr) != "recovery_not_needed" || runtime.closes.Load() != 0 ||
			conditionAfter != vowifiipc.RuntimeRunning || sequenceAfter != sequenceBefore || lookupErr != nil || reserved {
			t.Fatalf("healthy recovery stop condition=%s sequence=%d/%d closes=%d reserved=%v lookup=%v err=%v",
				conditionAfter, sequenceBefore, sequenceAfter, runtime.closes.Load(), reserved, lookupErr, stopErr)
		}
		status, statusErr := backend.Status(t.Context())
		if statusErr != nil || status.Runtime.Condition != vowifiipc.RuntimeRunning {
			t.Fatalf("healthy runtime status=%+v err=%v", status.Runtime, statusErr)
		}
	})

	t.Run("active_call", func(t *testing.T) {
		call := newFakeVoiceCall()
		runtime := &fakeRuntime{call: call, layers: fakeRecoveryLayers()}
		backend, err := NewBackendWithMediaStore(
			"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
			fakeMediaDirectory{session: newFakeMediaSession()}, time.Second,
		)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
			t.Fatal(err)
		}
		if _, err := backend.StartCall(t.Context(), vowifiipc.StartCallRequest{
			OperationID: "call-start", CallID: "call-1", Callee: "+100", MediaBufferMS: 500,
		}); err != nil {
			t.Fatal(err)
		}
		stop := vowifiipc.LifecycleRequest{OperationID: "runtime-stop", RequireIdle: true}
		if _, err := backend.Stop(t.Context(), stop); operationCode(err) != "active_call" ||
			call.ends.Load() != 0 || runtime.closes.Load() != 0 {
			t.Fatalf("require-idle active call ends=%d closes=%d err=%v", call.ends.Load(), runtime.closes.Load(), err)
		}
		stop.RequireIdle = false
		if _, err := backend.Stop(t.Context(), stop); err != nil || call.ends.Load() != 1 || runtime.closes.Load() != 1 {
			t.Fatalf("explicit stop ends=%d closes=%d err=%v", call.ends.Load(), runtime.closes.Load(), err)
		}
		stop.RequireIdle = true
		if _, err := backend.Stop(t.Context(), stop); operationCode(err) != "operation_id_reused" {
			t.Fatalf("stop replay fingerprint err=%v", err)
		}
	})

	t.Run("message_send", func(t *testing.T) {
		runtime := &fakeRuntime{
			layers: fakeRecoveryLayers(), messageStarted: make(chan struct{}, 1), messageRelease: make(chan struct{}),
		}
		backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := backend.SendMessage(t.Context(), vowifiipc.SendMessageRequest{
				OperationID: "message-send", MessageID: "message-1", Recipient: "+100", Body: "test",
			})
			done <- err
		}()
		select {
		case <-runtime.messageStarted:
		case <-time.After(time.Second):
			t.Fatal("message did not enter runtime")
		}
		stop := vowifiipc.LifecycleRequest{OperationID: "runtime-stop", RequireIdle: true}
		if _, err := backend.Stop(t.Context(), stop); operationCode(err) != "operation_in_progress" || runtime.closes.Load() != 0 {
			t.Fatalf("require-idle message closes=%d err=%v", runtime.closes.Load(), err)
		}
		close(runtime.messageRelease)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Stop(t.Context(), stop); err != nil || runtime.closes.Load() != 1 {
			t.Fatalf("idle retry closes=%d err=%v", runtime.closes.Load(), err)
		}
	})

	t.Run("pending_incoming_call", func(t *testing.T) {
		runtime := &fakeRuntime{layers: fakeRecoveryLayers(), pending: &vowifiipc.PendingIncomingCall{
			CallID: "incoming-1", Caller: "+100", Callee: "+200", ReceivedAt: time.Now().UTC(),
		}}
		backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
			t.Fatal(err)
		}
		stop := vowifiipc.LifecycleRequest{OperationID: "runtime-stop", RequireIdle: true}
		if _, err := backend.Stop(t.Context(), stop); operationCode(err) != "incoming_call_pending" || runtime.closes.Load() != 0 {
			t.Fatalf("require-idle incoming closes=%d err=%v", runtime.closes.Load(), err)
		}
		runtime.mu.Lock()
		runtime.pending = nil
		runtime.mu.Unlock()
		if _, err := backend.Stop(t.Context(), stop); err != nil || runtime.closes.Load() != 1 {
			t.Fatalf("incoming cleared closes=%d err=%v", runtime.closes.Load(), err)
		}
	})
}

type fakeFactory struct {
	starts atomic.Int32
	run    *fakeRuntime
	err    error
}

func (factory *fakeFactory) Start(context.Context) (Runtime, error) {
	factory.starts.Add(1)
	if factory.err != nil {
		if factory.run == nil {
			return nil, factory.err
		}
		return factory.run, factory.err
	}
	if factory.run == nil {
		return nil, nil
	}
	return factory.run, factory.err
}

type fakeRuntime struct {
	mu              sync.Mutex
	closes          atomic.Int32
	callStarts      atomic.Int32
	incomingAnswers atomic.Int32
	incomingRejects atomic.Int32
	messages        atomic.Int32
	call            *fakeVoiceCall
	pending         *vowifiipc.PendingIncomingCall
	callErr         error
	callStarted     chan struct{}
	callRelease     chan struct{}
	callCancelErr   error
	messageErr      error
	messageStarted  chan struct{}
	messageRelease  chan struct{}
	closeErr        error
	incomingReady   func() bool
	layers          *Layers
	pdnFamily       string
	responderID     string
	registers       atomic.Int32
	registerErr     error
	registerStarted chan struct{}
	registerRelease chan struct{}
}

func (runtime *fakeRuntime) NetworkSelection() (string, string) {
	return runtime.pdnFamily, runtime.responderID
}

func (runtime *fakeRuntime) RecoverRegistration(ctx context.Context) error {
	runtime.registers.Add(1)
	if runtime.registerStarted != nil {
		runtime.registerStarted <- struct{}{}
	}
	if runtime.registerRelease != nil {
		select {
		case <-runtime.registerRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return runtime.registerErr
}

func (runtime *fakeRuntime) SendMessage(ctx context.Context, _ vowifiipc.SendMessageRequest) error {
	runtime.messages.Add(1)
	if runtime.messageStarted != nil {
		runtime.messageStarted <- struct{}{}
	}
	if runtime.messageRelease != nil {
		select {
		case <-runtime.messageRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return runtime.messageErr
}

func (runtime *fakeRuntime) Layers() Layers {
	if runtime.layers != nil {
		return *runtime.layers
	}
	ready := vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true, Code: "ready"}
	return Layers{Tunnel: ready, IMS: ready, Voice: ready, Messaging: ready}
}

func fakeRecoveryLayers() *Layers {
	ready := vowifiipc.LayerStatus{Condition: vowifiipc.LayerReady, Available: true, Code: "ready"}
	degraded := vowifiipc.LayerStatus{Condition: vowifiipc.LayerDegraded, Code: "transport_failed"}
	return &Layers{Tunnel: degraded, IMS: ready, Voice: ready, Messaging: ready}
}
func (runtime *fakeRuntime) Close(context.Context) error {
	runtime.closes.Add(1)
	return runtime.closeErr
}
func (runtime *fakeRuntime) StartMediaCall(ctx context.Context, _ vowifiipc.StartCallRequest) (VoiceCall, error) {
	runtime.callStarts.Add(1)
	if runtime.callStarted != nil {
		runtime.callStarted <- struct{}{}
	}
	if runtime.callRelease != nil {
		select {
		case <-runtime.callRelease:
		case <-ctx.Done():
			if runtime.callCancelErr != nil {
				return nil, errors.Join(ctx.Err(), runtime.callCancelErr)
			}
			return nil, errors.Join(ctx.Err(), voicehost.ErrIMSVoiceCancellationConfirmed)
		}
	}
	if runtime.callErr != nil {
		return nil, runtime.callErr
	}
	if runtime.call == nil {
		runtime.call = newFakeVoiceCall()
	}
	return runtime.call, nil
}

func TestBackendHangupCancelsPendingCallStart(t *testing.T) {
	runtime := &fakeRuntime{callStarted: make(chan struct{}, 1), callRelease: make(chan struct{})}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() {
		_, startErr := backend.StartCall(t.Context(), vowifiipc.StartCallRequest{
			OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
		})
		startDone <- startErr
	}()
	select {
	case <-runtime.callStarted:
	case <-time.After(time.Second):
		t.Fatal("call start did not reach voice runtime")
	}
	ended, err := backend.EndCall(t.Context(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: "call-1", ReasonCode: "user_hangup",
	})
	if err != nil || ended.Code != "ended" || ended.Status.ActiveCall != nil || !session.ended.Load() {
		t.Fatalf("ended=%+v sessionEnded=%v err=%v", ended, session.ended.Load(), err)
	}
	select {
	case startErr := <-startDone:
		if operationCode(startErr) != "call_start_failed" {
			t.Fatalf("start error=%v", startErr)
		}
	case <-time.After(time.Second):
		t.Fatal("call start did not stop after hangup")
	}
	replayed, err := backend.EndCall(t.Context(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: "call-1", ReasonCode: "user_hangup",
	})
	if err != nil || replayed.Code != "ended" {
		t.Fatalf("replayed end=%+v err=%v", replayed, err)
	}
}

func TestBackendDoesNotClaimPendingCallEndedWhenCancelIsUnconfirmed(t *testing.T) {
	runtime := &fakeRuntime{
		callStarted: make(chan struct{}, 1), callRelease: make(chan struct{}),
		callCancelErr: voicehost.ErrIMSVoiceCancellationUnconfirmed,
	}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	startDone := make(chan error, 1)
	go func() {
		_, startErr := backend.StartCall(t.Context(), vowifiipc.StartCallRequest{
			OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
		})
		startDone <- startErr
	}()
	<-runtime.callStarted
	_, err = backend.EndCall(t.Context(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: "call-1", ReasonCode: "user_hangup",
	})
	if operationCode(err) != "call_cancel_unconfirmed" {
		t.Fatalf("end error=%v", err)
	}
	select {
	case <-startDone:
	case <-time.After(time.Second):
		t.Fatal("call start did not finish after unconfirmed cancellation")
	}
}

func (runtime *fakeRuntime) PendingIncomingCall() (vowifiipc.PendingIncomingCall, bool) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.pending == nil {
		return vowifiipc.PendingIncomingCall{}, false
	}
	return *runtime.pending, true
}

func (runtime *fakeRuntime) AnswerIncomingCall(_ context.Context, callID string, _ int) (VoiceCall, error) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.pending == nil || runtime.pending.CallID != callID {
		return nil, errors.New("incoming call not found")
	}
	runtime.pending = nil
	runtime.incomingAnswers.Add(1)
	if runtime.call == nil {
		runtime.call = newFakeVoiceCall()
	}
	return runtime.call, nil
}

func (runtime *fakeRuntime) RejectIncomingCall(callID string) error {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.pending == nil || runtime.pending.CallID != callID {
		return errors.New("incoming call not found")
	}
	runtime.pending = nil
	runtime.incomingRejects.Add(1)
	return nil
}

func (runtime *fakeRuntime) SetIncomingCallAvailability(available func() bool) {
	runtime.mu.Lock()
	runtime.incomingReady = available
	runtime.mu.Unlock()
}

func (runtime *fakeRuntime) incomingCallAvailable() bool {
	runtime.mu.Lock()
	available := runtime.incomingReady
	runtime.mu.Unlock()
	return available != nil && available()
}

func TestBackendLifecycleAndIdempotency(t *testing.T) {
	runtime := &fakeRuntime{}
	factory := &fakeFactory{run: runtime}
	backend, err := NewBackend("line-1", "native", "process-1", factory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{
		OperationID: "invalid-start", RequireIdle: true,
	}); operationCode(err) != "invalid_request" || factory.starts.Load() != 0 {
		t.Fatalf("require-idle start starts=%d err=%v", factory.starts.Load(), err)
	}
	started, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"})
	if err != nil || started.Status.Runtime.Condition != vowifiipc.RuntimeRunning || !started.Status.Voice.Available {
		t.Fatalf("start=%+v err=%v", started, err)
	}
	replayed, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"})
	if err != nil || replayed.Code != "started" || factory.starts.Load() != 1 {
		t.Fatalf("replay=%+v starts=%d err=%v", replayed, factory.starts.Load(), err)
	}
	_, err = backend.Stop(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"})
	var operationErr *vowifiipc.OperationError
	if !errors.As(err, &operationErr) || operationErr.Code != "operation_id_reused" {
		t.Fatalf("reuse err=%v", err)
	}
	stopped, err := backend.Stop(context.Background(), vowifiipc.LifecycleRequest{OperationID: "stop-1"})
	if err != nil || stopped.Status.Runtime.Condition != vowifiipc.RuntimeStopped || runtime.closes.Load() != 1 {
		t.Fatalf("stop=%+v closes=%d err=%v", stopped, runtime.closes.Load(), err)
	}
}

func TestBackendFailedStartIsRetryableByNewOperation(t *testing.T) {
	evidence := &vowifiipc.IKEExchangeEvidence{RequestsSent: 4, ResponseDatagrams: 4}
	factory := &fakeFactory{err: &StageError{Layer: "ims", Code: "ims_register_failed", Err: errors.New("rejected"), IKE: evidence}}
	backend, err := NewBackend("line-1", "native", "process-1", factory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"}); err == nil {
		t.Fatal("first start err=nil")
	} else {
		var operationErr *vowifiipc.OperationError
		if !errors.As(err, &operationErr) || operationErr.Layer != "ims" || operationErr.Code != "ims_register_failed" || operationErr.Detail != "rejected" {
			t.Fatalf("first start err=%#v", err)
		}
	}
	status, err := backend.Status(context.Background())
	if err != nil || status.Runtime.Condition != vowifiipc.RuntimeFailed || status.Runtime.Code != "ims_register_failed" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if status.IMS.Code != "ims_register_failed" || status.IMS.Condition != vowifiipc.LayerBlocked ||
		status.Tunnel.Condition != vowifiipc.LayerUnknown || status.Tunnel.Available {
		t.Fatalf("IMS failure was misattributed to a known tunnel failure: %+v", status)
	}
	firstFailure := status.Runtime.FailureID
	if status.Runtime.IKE == nil || *status.Runtime.IKE != *evidence {
		t.Fatal("failed start lost its IKE evidence")
	}
	status.Runtime.IKE.RequestsSent = 99
	if len(firstFailure) != 64 {
		t.Fatal("failure identity missing")
	}
	repeated, _ := backend.Status(context.Background())
	if repeated.Sequence == status.Sequence || repeated.Runtime.FailureID != firstFailure {
		t.Fatal("reading status changed failure identity")
	}
	if repeated.Runtime.IKE.RequestsSent != 4 {
		t.Fatal("caller mutated retained IKE evidence")
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-failure-2"}); err == nil {
		t.Fatal("second failure unexpectedly succeeded")
	}
	next, _ := backend.Status(context.Background())
	if next.Runtime.FailureID == firstFailure {
		t.Fatal("different failed operations share identity")
	}
	factory.err = nil
	factory.run = &fakeRuntime{}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-2"}); err != nil {
		t.Fatalf("retry start: %v", err)
	}
	if backend.failedLayer != "" || backend.failureID != "" || backend.failedIKE != nil {
		t.Fatal("successful restart retained an old failure layer")
	}
}

func TestBackendReportsCloseFailureOnlyWhenFailedStartCleanupFails(t *testing.T) {
	runtime := &fakeRuntime{closeErr: errors.New("cleanup stuck")}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{
		run: runtime,
		err: &StageError{Layer: "tunnel", Code: "swu_open_failed", Err: errors.New("IKE timeout")},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-1"})
	var operationErr *vowifiipc.OperationError
	if !errors.As(err, &operationErr) || operationErr.Layer != "runtime" || operationErr.Code != "close_failed" || runtime.closes.Load() != 1 {
		t.Fatalf("start err=%#v closes=%d", err, runtime.closes.Load())
	}
	if backend.runtime != runtime {
		t.Fatal("failed startup cleanup lost runtime ownership")
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "replace-owned-runtime"}); operationCode(err) != "runtime_busy" {
		t.Fatalf("failed startup was overwritten: %v", err)
	}
}

func TestBackendDoesNotReportReadyLayersAfterStopFailure(t *testing.T) {
	runtime := &fakeRuntime{closeErr: errors.New("deregister rejected")}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-1"}); err != nil {
		t.Fatal(err)
	}
	_, err = backend.Stop(t.Context(), vowifiipc.LifecycleRequest{OperationID: "stop-1"})
	var operationErr *vowifiipc.OperationError
	if !errors.As(err, &operationErr) || operationErr.Code != "close_failed" || runtime.closes.Load() != 1 {
		t.Fatalf("stop err=%#v closes=%d", err, runtime.closes.Load())
	}
	status, err := backend.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if status.Runtime.Condition != vowifiipc.RuntimeFailed || status.Runtime.Code != "close_failed" ||
		status.Tunnel.Condition != vowifiipc.LayerBlocked || status.Tunnel.Code != "close_failed" ||
		status.IMS.Condition != vowifiipc.LayerStopped || status.Voice.Condition != vowifiipc.LayerStopped ||
		status.Messaging.Condition != vowifiipc.LayerStopped || status.ActiveCall != nil {
		t.Fatalf("status after failed stop=%+v", status)
	}
}

type releasedCloseFailure struct{ error }

func (releasedCloseFailure) LocalRuntimeReleased() bool { return true }

func TestBackendStopsWithWarningWhenOnlyRemoteDeregisterFails(t *testing.T) {
	runtime := &fakeRuntime{closeErr: releasedCloseFailure{errors.New("deregister 503")}}
	factory := &fakeFactory{run: runtime}
	backend, err := NewBackend("line-1", "native", "process-1", factory)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-1"}); err != nil {
		t.Fatal(err)
	}
	result, err := backend.Stop(t.Context(), vowifiipc.LifecycleRequest{OperationID: "stop-1"})
	if err != nil || result.Code != "stopped_with_warning" ||
		result.Status.Runtime.Condition != vowifiipc.RuntimeStopped || result.Status.Runtime.Code != "deregister_failed" ||
		result.Status.Tunnel.Condition != vowifiipc.LayerStopped || result.Status.IMS.Condition != vowifiipc.LayerStopped ||
		result.Status.Voice.Condition != vowifiipc.LayerStopped || result.Status.Messaging.Condition != vowifiipc.LayerStopped ||
		result.Status.ActiveCall != nil || runtime.closes.Load() != 1 {
		t.Fatalf("stop=%+v closes=%d err=%v", result, runtime.closes.Load(), err)
	}
	factory.run = &fakeRuntime{}
	if _, err := backend.Start(t.Context(), vowifiipc.LifecycleRequest{OperationID: "start-2"}); err != nil {
		t.Fatalf("restart after released shutdown: %v", err)
	}
}

func TestBackendDoesNotExposePaidActionsBeforeTransportExists(t *testing.T) {
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: &fakeRuntime{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"}); err != nil {
		t.Fatal(err)
	}
	_, err = backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start-1", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	})
	var operationErr *vowifiipc.OperationError
	if !errors.As(err, &operationErr) || operationErr.Code != "browser_media_transport_unavailable" {
		t.Fatalf("start call err=%v", err)
	}
}

func TestBackendSendsMessageOnceAndPersistsExactIdempotencyFingerprint(t *testing.T) {
	runtime := &fakeRuntime{}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"}); err != nil {
		t.Fatal(err)
	}
	request := vowifiipc.SendMessageRequest{
		OperationID: "send-1", MessageID: "message-1", Recipient: "+1000000", Body: "hello",
	}
	result, err := backend.SendMessage(context.Background(), request)
	if err != nil || result.Code != "sent" || result.MessageID != request.MessageID || runtime.messages.Load() != 1 {
		t.Fatalf("result=%+v sends=%d err=%v", result, runtime.messages.Load(), err)
	}
	replayed, err := backend.SendMessage(context.Background(), request)
	if err != nil || replayed.Code != "sent" || runtime.messages.Load() != 1 {
		t.Fatalf("replay=%+v sends=%d err=%v", replayed, runtime.messages.Load(), err)
	}
	request.Body = "different"
	if _, err := backend.SendMessage(context.Background(), request); operationCode(err) != "operation_id_reused" {
		t.Fatalf("reused operation err=%v", err)
	}
}

func TestBackendPersistsMessageFailureWithoutBlindReplay(t *testing.T) {
	runtime := &fakeRuntime{messageErr: errors.New("SIP transport failed")}
	backend, _ := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	_, _ = backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "start-1"})
	request := vowifiipc.SendMessageRequest{
		OperationID: "send-1", MessageID: "message-1", Recipient: "+1000000", Body: "hello",
	}
	if _, err := backend.SendMessage(context.Background(), request); operationCode(err) != "message_send_failed" {
		t.Fatalf("first send err=%v", err)
	}
	if _, err := backend.SendMessage(context.Background(), request); operationCode(err) != "message_send_failed" {
		t.Fatalf("replayed failure err=%v", err)
	}
	if runtime.messages.Load() != 1 {
		t.Fatalf("failed message was sent %d times", runtime.messages.Load())
	}
}

func TestBackendBindsDurableCallToReadyMediaAndEndsIt(t *testing.T) {
	call := newFakeVoiceCall()
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	request := vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}
	started, err := backend.StartCall(context.Background(), request)
	if err != nil || started.Code != "active" || started.Status.ActiveCall == nil ||
		started.Status.ActiveCall.Condition != vowifiipc.CallActive {
		t.Fatalf("started=%+v err=%v", started, err)
	}
	if replay, err := backend.StartCall(context.Background(), request); err != nil || replay.Code != "active" || runtime.callStarts.Load() != 1 {
		t.Fatalf("replay=%+v starts=%d err=%v", replay, runtime.callStarts.Load(), err)
	}
	reused := request
	reused.Callee = "+2000000"
	if _, err := backend.StartCall(context.Background(), reused); operationCode(err) != "operation_id_reused" {
		t.Fatalf("reused operation err=%v", err)
	}
	ended, err := backend.EndCall(context.Background(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: request.CallID, ReasonCode: "user_hangup",
	})
	if err != nil || ended.Code != "ended" || ended.Status.ActiveCall != nil || call.ends.Load() != 1 || !session.ended.Load() {
		t.Fatalf("ended=%+v ends=%d sessionEnded=%v err=%v", ended, call.ends.Load(), session.ended.Load(), err)
	}
}

func TestBackendCallGuardEndsOnlyExactCallAfterHeartbeatTimeout(t *testing.T) {
	call := newFakeVoiceCall()
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, 20*time.Millisecond,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	session.setConnected(false, time.Now().Add(-time.Second))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && call.ends.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	if call.ends.Load() != 1 || !session.ended.Load() {
		t.Fatalf("guard ends=%d sessionEnded=%v", call.ends.Load(), session.ended.Load())
	}
}

func TestBackendFailedExplicitHangupRestoresExactCallGuard(t *testing.T) {
	call := newFakeVoiceCall()
	call.failEnds.Store(1)
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, 20*time.Millisecond,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.EndCall(context.Background(), vowifiipc.EndCallRequest{
		OperationID: "call-end-failed", CallID: "call-1", ReasonCode: "user_hangup",
	}); operationCode(err) != "call_end_failed" {
		t.Fatalf("first hangup err=%v", err)
	}
	session.setConnected(false, time.Now().Add(-time.Second))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && (call.ends.Load() < 2 || !session.ended.Load()) {
		time.Sleep(time.Millisecond)
	}
	snapshot, err := backend.Status(context.Background())
	if err != nil || call.ends.Load() != 2 || !session.ended.Load() || snapshot.ActiveCall != nil {
		t.Fatalf("snapshot=%+v ends=%d sessionEnded=%v err=%v", snapshot, call.ends.Load(), session.ended.Load(), err)
	}
}

func TestBackendClearsCallAfterBYE481Termination(t *testing.T) {
	call := newFakeVoiceCall()
	call.endStatus.Store(481)
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, 20*time.Millisecond,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	request := vowifiipc.EndCallRequest{OperationID: "call-end-481", CallID: "call-1", ReasonCode: "user_hangup"}
	ended, err := backend.EndCall(context.Background(), request)
	if err != nil || ended.Code != "ended" || ended.Status.ActiveCall != nil ||
		call.ends.Load() != 1 || !session.ended.Load() {
		t.Fatalf("ended=%+v err=%v attempts=%d sessionEnded=%v", ended, err, call.ends.Load(), session.ended.Load())
	}
	replayed, err := backend.EndCall(context.Background(), request)
	if err != nil || replayed.Code != "ended" || replayed.Status.ActiveCall != nil || call.ends.Load() != 1 {
		t.Fatalf("replayed=%+v err=%v attempts=%d", replayed, err, call.ends.Load())
	}
}

func TestBackendGuardUsesFreshIdempotencyIdentityAfterByeFailure(t *testing.T) {
	call := newFakeVoiceCall()
	call.failEnds.Store(1)
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, 20*time.Millisecond,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	session.setConnected(false, time.Now().Add(-time.Second))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && (call.ends.Load() < 2 || !session.ended.Load()) {
		time.Sleep(time.Millisecond)
	}
	snapshot, err := backend.Status(context.Background())
	if err != nil || call.ends.Load() != 2 || snapshot.ActiveCall != nil || !session.ended.Load() {
		t.Fatalf("snapshot=%+v ends=%d sessionEnded=%v err=%v", snapshot, call.ends.Load(), session.ended.Load(), err)
	}
}

func TestBackendCallGuardKeepsCallAcrossBoundedReconnect(t *testing.T) {
	call := newFakeVoiceCall()
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, 40*time.Millisecond,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	session.setConnected(false, time.Now())
	time.Sleep(10 * time.Millisecond)
	for index := 0; index < 6; index++ {
		session.setConnected(true, time.Now())
		time.Sleep(10 * time.Millisecond)
	}
	if call.ends.Load() != 0 {
		t.Fatalf("bounded reconnect ended call %d times", call.ends.Load())
	}
	if _, err := backend.EndCall(context.Background(), vowifiipc.EndCallRequest{
		OperationID: "call-end", CallID: "call-1", ReasonCode: "test_cleanup",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestBackendStopEndsPaidCallBeforeClosingRuntime(t *testing.T) {
	call := newFakeVoiceCall()
	runtime := &fakeRuntime{call: call}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.StartCall(context.Background(), vowifiipc.StartCallRequest{
		OperationID: "call-start", CallID: "call-1", Callee: "+1000000", MediaBufferMS: 500,
	}); err != nil {
		t.Fatal(err)
	}
	stopped, err := backend.Stop(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-stop"})
	if err != nil || stopped.Status.Runtime.Condition != vowifiipc.RuntimeStopped ||
		call.ends.Load() != 1 || runtime.closes.Load() != 1 || !session.ended.Load() {
		t.Fatalf("stopped=%+v ends=%d closes=%d sessionEnded=%v err=%v",
			stopped, call.ends.Load(), runtime.closes.Load(), session.ended.Load(), err)
	}
}

func TestBackendIncomingCallFirstAnswerWinsAndRemoteByeClearsExactCall(t *testing.T) {
	call := newFakeVoiceCall()
	runtime := &fakeRuntime{call: call, pending: &vowifiipc.PendingIncomingCall{
		CallID: "call-1", Caller: "sip:+44123@ims.test", Callee: "sip:+44999@ims.test", ReceivedAt: time.Now().UTC(),
	}}
	session := newFakeMediaSession()
	backend, err := NewBackendWithMediaStore(
		"line-1", "native", "process-1", &fakeFactory{run: runtime}, NewMemoryOperationStore(),
		fakeMediaDirectory{session: session}, time.Second,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	if !runtime.incomingCallAvailable() {
		t.Fatal("incoming calls should be available while the line is idle")
	}
	status, err := backend.Status(context.Background())
	if err != nil || status.PendingIncomingCall == nil || status.PendingIncomingCall.CallID != "call-1" {
		t.Fatalf("pending status = %+v, %v", status.PendingIncomingCall, err)
	}

	type answerResult struct {
		result vowifiipc.CallResult
		err    error
	}
	answers := make(chan answerResult, 2)
	for index := range 2 {
		go func(index int) {
			result, answerErr := backend.AnswerIncomingCall(context.Background(), vowifiipc.AnswerIncomingCallRequest{
				OperationID: fmt.Sprintf("answer-%d", index), CallID: "call-1", MediaBufferMS: 500,
			})
			answers <- answerResult{result: result, err: answerErr}
		}(index)
	}
	successes, conflicts := 0, 0
	for range 2 {
		answer := <-answers
		if answer.err == nil {
			successes++
			if answer.result.Status.ActiveCall == nil || answer.result.Status.ActiveCall.CallID != "call-1" || answer.result.Status.PendingIncomingCall != nil {
				t.Fatalf("answer status = %+v", answer.result.Status)
			}
		} else if code := operationCode(answer.err); code == "call_busy" || code == "incoming_call_not_found" {
			conflicts++
		} else {
			t.Fatalf("unexpected answer error: %v", answer.err)
		}
	}
	if successes != 1 || conflicts != 1 || runtime.incomingAnswers.Load() != 1 {
		t.Fatalf("answer ownership: successes=%d conflicts=%d runtime=%d", successes, conflicts, runtime.incomingAnswers.Load())
	}
	if runtime.incomingCallAvailable() {
		t.Fatal("a second carrier INVITE must be rejected while the line is occupied")
	}
	close(call.remote)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		status, err = backend.Status(context.Background())
		if err == nil && status.ActiveCall == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err != nil || status.ActiveCall != nil || !session.ended.Load() || call.ends.Load() != 0 {
		t.Fatalf("remote end status=%+v sessionEnded=%v localBYE=%d err=%v", status.ActiveCall, session.ended.Load(), call.ends.Load(), err)
	}
	if !runtime.incomingCallAvailable() {
		t.Fatal("incoming calls should become available after the exact active call ends")
	}
}

func TestBackendRejectIncomingCallIsIdempotentAndDoesNotCreateMedia(t *testing.T) {
	runtime := &fakeRuntime{pending: &vowifiipc.PendingIncomingCall{
		CallID: "call-1", Caller: "sip:+44123@ims.test", Callee: "sip:+44999@ims.test", ReceivedAt: time.Now().UTC(),
	}}
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: runtime})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Start(context.Background(), vowifiipc.LifecycleRequest{OperationID: "runtime-start"}); err != nil {
		t.Fatal(err)
	}
	request := vowifiipc.RejectIncomingCallRequest{OperationID: "reject-1", CallID: "call-1", ReasonCode: "user_rejected"}
	result, err := backend.RejectIncomingCall(context.Background(), request)
	if err != nil || result.Code != "rejected" || result.Status.PendingIncomingCall != nil || runtime.incomingRejects.Load() != 1 {
		t.Fatalf("reject = %+v, %v; runtime=%d", result, err, runtime.incomingRejects.Load())
	}
	replay, err := backend.RejectIncomingCall(context.Background(), request)
	if err != nil || replay.Code != "rejected" || runtime.incomingRejects.Load() != 1 {
		t.Fatalf("reject replay = %+v, %v; runtime=%d", replay, err, runtime.incomingRejects.Load())
	}
}

type fakeVoiceCall struct {
	ends         atomic.Int32
	failEnds     atomic.Int32
	endStatus    atomic.Int32
	input        chan []byte
	output       chan media.PCMFrame
	errors       chan error
	remote       chan struct{}
	dtmfs        atomic.Int32
	lastSignal   string
	lastDuration int
}

func newFakeVoiceCall() *fakeVoiceCall {
	return &fakeVoiceCall{input: make(chan []byte, 1), output: make(chan media.PCMFrame, 1), errors: make(chan error), remote: make(chan struct{})}
}

func (call *fakeVoiceCall) End(context.Context) (voicehost.DialogInfoResult, error) {
	attempt := call.ends.Add(1)
	if attempt <= call.failEnds.Load() {
		return voicehost.DialogInfoResult{}, errors.New("temporary BYE failure")
	}
	status := int(call.endStatus.Load())
	if status == 0 {
		status = 200
	}
	return voicehost.DialogInfoResult{Accepted: true, StatusCode: status}, nil
}
func (call *fakeVoiceCall) SendDTMF(_ context.Context, signal string, duration int) (string, error) {
	call.dtmfs.Add(1)
	call.lastSignal, call.lastDuration = signal, duration
	return voicehost.DialogDTMFRouteRTP, nil
}
func (call *fakeVoiceCall) WritePCM(frame []byte, _ time.Time) (bool, error) {
	call.input <- append([]byte(nil), frame...)
	return true, nil
}
func (call *fakeVoiceCall) PCM() <-chan media.PCMFrame   { return call.output }
func (call *fakeVoiceCall) Errors() <-chan error         { return call.errors }
func (call *fakeVoiceCall) RemoteEnded() <-chan struct{} { return call.remote }

type fakeMediaDirectory struct{ session *fakeMediaSession }

func (directory fakeMediaDirectory) Lookup(id string) (BrowserMediaSession, bool) {
	return directory.session, id == "call-1"
}

type fakeMediaSession struct {
	mu        sync.Mutex
	ready     bool
	connected bool
	lastSeen  time.Time
	changes   chan struct{}
	attached  browsermedia.Stream
	ended     atomic.Bool
}

func newFakeMediaSession() *fakeMediaSession {
	return &fakeMediaSession{ready: true, connected: true, lastSeen: time.Now(), changes: make(chan struct{}, 1)}
}
func (session *fakeMediaSession) Ready() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.ready
}
func (session *fakeMediaSession) Connected() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.connected
}
func (session *fakeMediaSession) LastSeen() time.Time {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.lastSeen
}
func (session *fakeMediaSession) Changes() <-chan struct{} { return session.changes }
func (session *fakeMediaSession) AttachStream(stream browsermedia.Stream) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.ready || !session.connected || session.attached != nil {
		return errors.New("not attachable")
	}
	session.attached = stream
	return nil
}
func (session *fakeMediaSession) EndStream(string) { session.ended.Store(true) }
func (session *fakeMediaSession) setConnected(connected bool, seen time.Time) {
	session.mu.Lock()
	session.connected, session.lastSeen = connected, seen
	session.mu.Unlock()
	select {
	case session.changes <- struct{}{}:
	default:
	}
}

func operationCode(err error) string {
	var failure *vowifiipc.OperationError
	if errors.As(err, &failure) {
		return failure.Code
	}
	return ""
}

func TestStatusHeartbeatAdvancesSequence(t *testing.T) {
	backend, err := NewBackend("line-1", "native", "process-1", &fakeFactory{run: &fakeRuntime{}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := backend.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	second, err := backend.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second.Sequence != first.Sequence+1 || second.ObservedAt.Before(first.ObservedAt) {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
}

func TestBackendReaderDetachLeaseCancellationIsTerminalAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "operations.db")
	open := func(generation string) (*Backend, func()) {
		t.Helper()
		store, err := OpenBoltOperationStore(path)
		if err != nil {
			t.Fatal(err)
		}
		backend, err := NewBackendWithStore("line-1", "native", generation, &fakeFactory{run: &fakeRuntime{}}, store)
		if err != nil {
			_ = store.Close()
			t.Fatal(err)
		}
		return backend, func() { _ = store.Close() }
	}
	const l1, l2 = ReaderDetachLeasePrefix + "attempt-1", ReaderDetachLeasePrefix + "attempt-2"
	backend, closeStore := open("process-1")
	// 1-2. EndDrain(L1) is delivered BEFORE the delayed BeginDrain(L1).
	ended, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l1})
	if err != nil || ended.Draining || ended.Status.Maintenance.Draining {
		t.Fatalf("early EndDrain(L1) = %+v err=%v, want idle success", ended, err)
	}
	closeStore()
	// 3-4. Restart, then the delayed BeginDrain(L1) arrives: permanently refused.
	backend, closeStore = open("process-2")
	defer func() { closeStore() }()
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l1}); operationCode(err) != "maintenance_lease_cancelled" {
		t.Fatalf("delayed BeginDrain(L1) after cancellation err=%v, want maintenance_lease_cancelled", err)
	}
	if status, err := backend.Status(t.Context()); err != nil || status.Maintenance.Draining {
		t.Fatalf("provider must stay idle after refused stale Begin: %+v err=%v", status, err)
	}
	// 5. A fresh attempt L2 for the same logical operation acquires normally.
	if drained, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l2}); err != nil || !drained.Draining {
		t.Fatalf("BeginDrain(L2) = %+v err=%v", drained, err)
	}
	// 6. Stale Begin and End for L1 never affect the active L2.
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l1}); err == nil {
		t.Fatal("stale BeginDrain(L1) succeeded while L2 is active")
	}
	if _, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l1}); operationCode(err) != "maintenance_lease_mismatch" {
		t.Fatalf("stale EndDrain(L1) err=%v, want maintenance_lease_mismatch", err)
	}
	if status, err := backend.Status(t.Context()); err != nil || !status.Maintenance.Draining || status.Maintenance.LeaseID != l2 {
		t.Fatalf("L2 must remain active after stale L1 requests: %+v err=%v", status.Maintenance, err)
	}
	// 7. Release L2; repeated release succeeds and L2 can never be re-acquired.
	for i := 0; i < 2; i++ {
		if resumed, err := backend.EndDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l2}); err != nil || resumed.Draining {
			t.Fatalf("EndDrain(L2) #%d = %+v err=%v", i+1, resumed, err)
		}
	}
	if _, err := backend.BeginDrain(t.Context(), vowifiipc.MaintenanceRequest{LeaseID: l2}); operationCode(err) != "maintenance_lease_cancelled" {
		t.Fatalf("BeginDrain(L2) after release err=%v, want maintenance_lease_cancelled", err)
	}
}
