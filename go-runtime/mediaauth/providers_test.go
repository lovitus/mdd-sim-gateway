package mediaauth

import (
	"errors"
	"fmt"
	"testing"
)

func TestProviderDirectoryBoundedSeenRetentionAcrossOpaqueGenerations(t *testing.T) {
	directory := NewProviderDirectory()
	opaque := []string{"alpha", "beta", "gen-10", "gen-9", "omega"}
	for idx, gen := range opaque {
		err := directory.Replace(Provider{
			LineID:     "line-1",
			ProviderID: "vowifi-1",
			Generation: gen,
			BaseURL:    fmt.Sprintf("ws://127.0.0.1:%d", 9000+idx),
			Token:      "0123456789abcdef0123456789abcdef",
		})
		if err != nil {
			t.Fatalf("replace %s: %v", gen, err)
		}
	}
	for i := 0; i < 80; i++ {
		gen := fmt.Sprintf("rot-%d", i)
		err := directory.Replace(Provider{
			LineID:     "line-1",
			ProviderID: "vowifi-1",
			Generation: gen,
			BaseURL:    fmt.Sprintf("ws://127.0.0.1:%d", 9100+i),
			Token:      "0123456789abcdef0123456789abcdef",
		})
		if err != nil {
			t.Fatalf("replace %s: %v", gen, err)
		}
	}

	directory.mu.RLock()
	seenCount := len(directory.seen["line-1"])
	currentGen := directory.current["line-1"].Generation
	_, currentInSeen := directory.seen["line-1"][currentGen]
	directory.mu.RUnlock()

	if seenCount > 64 {
		t.Fatalf("seen map grew unbounded: got %d entries, want <= 64", seenCount)
	}
	if !currentInSeen || currentGen != "rot-79" {
		t.Fatalf("current generation %q pinned=%t", currentGen, currentInSeen)
	}
	// Recent generation within window must still be rejected as reused.
	if err := directory.Replace(Provider{
		LineID:     "line-1",
		ProviderID: "vowifi-1",
		Generation: "rot-78",
		BaseURL:    "ws://127.0.0.1:9999",
		Token:      "0123456789abcdef0123456789abcdef",
	}); !errors.Is(err, ErrProviderGenerationReused) {
		t.Fatalf("expected ErrProviderGenerationReused for recent generation, got %v", err)
	}

	// ForgetLine clears current, seen, seenOrder, and lineLocks, permitting clean re-creation.
	directory.ForgetLine("line-1")
	directory.mu.RLock()
	_, hasCurrent := directory.current["line-1"]
	_, hasSeen := directory.seen["line-1"]
	_, hasOrder := directory.seenOrder["line-1"]
	directory.mu.RUnlock()
	directory.operation.Lock()
	_, hasLock := directory.lineLocks["line-1"]
	directory.operation.Unlock()
	if hasCurrent || hasSeen || hasOrder || hasLock {
		t.Fatalf("ForgetLine left stale entries: current=%t seen=%t order=%t lock=%t", hasCurrent, hasSeen, hasOrder, hasLock)
	}
	if err := directory.Replace(Provider{
		LineID:     "line-1",
		ProviderID: "vowifi-1",
		Generation: "rot-78",
		BaseURL:    "ws://127.0.0.1:9999",
		Token:      "0123456789abcdef0123456789abcdef",
	}); err != nil {
		t.Fatalf("expected clean registration after ForgetLine, got %v", err)
	}
}
