//go:build windows && (amd64 || arm64)

package windowsmbn

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestSleepContextCancelsPromptlyAndCompletes(t *testing.T) {
	canceledCtx, cancelImmediate := context.WithCancel(context.Background())
	cancelImmediate()
	if err := sleepContext(canceledCtx, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled sleepContext err=%v, want context.Canceled", err)
	}

	if err := sleepContext(context.Background(), 0); err != nil {
		t.Fatalf("zero-duration sleepContext err=%v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	start := time.Now()
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	if err := sleepContext(ctx, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-sleep cancel err=%v, want context.Canceled", err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("sleepContext took %s to cancel", elapsed)
	}

	if err := sleepContext(context.Background(), 5*time.Millisecond); err != nil {
		t.Fatalf("normal completion err=%v", err)
	}
}

func TestCOMWorkerPinsSingleOSThreadReusesAndResetsManager(t *testing.T) {
	var inits, uninits, creates, releases atomic.Int32
	var initThread, uninitThread atomic.Uint32
	var nextID atomic.Int32

	worker := newCOMWorker(comOps{
		init: func() error {
			inits.Add(1)
			initThread.Store(windows.GetCurrentThreadId())
			return nil
		},
		uninit: func() {
			uninits.Add(1)
			uninitThread.Store(windows.GetCurrentThreadId())
		},
		create: func() (any, error) {
			creates.Add(1)
			return int(nextID.Add(1)), nil
		},
		release: func(any) {
			releases.Add(1)
		},
	})

	var observedThread uint32
	for i := 0; i < 4; i++ {
		err := worker.Do(context.Background(), func(manager any) (bool, error) {
			tid := windows.GetCurrentThreadId()
			if observedThread == 0 {
				observedThread = tid
			} else if tid != observedThread {
				t.Fatalf("worker hopped OS threads: got %d want %d", tid, observedThread)
			}
			if manager.(int) != 1 {
				t.Fatalf("expected reused manager 1, got %v", manager)
			}
			return false, nil
		})
		if err != nil {
			t.Fatalf("iter %d Do failed: %v", i, err)
		}
	}

	if inits.Load() != 1 || creates.Load() != 1 || uninits.Load() != 0 || releases.Load() != 0 {
		t.Fatalf("unexpected counts before reset: inits=%d creates=%d uninits=%d releases=%d",
			inits.Load(), creates.Load(), uninits.Load(), releases.Load())
	}

	// Trigger manager reset on COM error and verify next call recreates manager on same thread.
	sentinel := errors.New("rpc disconnected")
	err := worker.Do(context.Background(), func(manager any) (bool, error) {
		return true, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("reset call err=%v, want %v", err, sentinel)
	}
	if releases.Load() != 1 || creates.Load() != 1 {
		t.Fatalf("expected release on reset: releases=%d creates=%d", releases.Load(), creates.Load())
	}

	err = worker.Do(context.Background(), func(manager any) (bool, error) {
		if windows.GetCurrentThreadId() != observedThread {
			t.Fatalf("post-reset thread changed: got %d want %d", windows.GetCurrentThreadId(), observedThread)
		}
		if manager.(int) != 2 {
			t.Fatalf("expected recreated manager 2, got %v", manager)
		}
		return false, nil
	})
	if err != nil {
		t.Fatalf("post-reset Do failed: %v", err)
	}
	if creates.Load() != 2 || inits.Load() != 1 {
		t.Fatalf("expected 2 creates and 1 init: creates=%d inits=%d", creates.Load(), inits.Load())
	}

	if err := worker.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if releases.Load() != 2 || uninits.Load() != 1 {
		t.Fatalf("expected release+uninit on Close: releases=%d uninits=%d", releases.Load(), uninits.Load())
	}
	if initThread.Load() != observedThread || uninitThread.Load() != observedThread {
		t.Fatalf("init/uninit threads mismatch: init=%d uninit=%d worker=%d",
			initThread.Load(), uninitThread.Load(), observedThread)
	}
	if err := worker.Do(context.Background(), func(any) (bool, error) { return false, nil }); !errors.Is(err, errCOMWorkerClosed) {
		t.Fatalf("post-close Do err=%v, want errCOMWorkerClosed", err)
	}
}

func TestCOMWorkerRespectsContextCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	worker := newCOMWorker(comOps{
		init:    func() error { return nil },
		uninit:  func() {},
		create:  func() (any, error) { return struct{}{}, nil },
		release: func(any) {},
	})
	defer func() {
		close(release)
		_ = worker.Close()
	}()

	go func() {
		_ = worker.Do(context.Background(), func(any) (bool, error) {
			close(started)
			<-release
			return false, nil
		})
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := worker.Do(ctx, func(any) (bool, error) { return false, nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("blocked Do err=%v, want DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("cancelled Do took %s", elapsed)
	}
}
