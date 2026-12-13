//go:build darwin

package darwinmodem

import (
	"context"
	"errors"
	"testing"
	"time"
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
