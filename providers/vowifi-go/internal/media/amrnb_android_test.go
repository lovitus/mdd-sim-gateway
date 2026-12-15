// SPDX-License-Identifier: AGPL-3.0-only

//go:build cgo && android

package media

import (
	"testing"
	"time"
	"unsafe"
)

func TestAndroidAMRNBTranscodeWaitBudgetAndNullValidation(t *testing.T) {
	if mediaCodecTotalWaitBudget > 10*time.Millisecond {
		t.Fatalf("mediaCodecTotalWaitBudget=%v, want <= 10ms", mediaCodecTotalWaitBudget)
	}
	if mediaCodecColdWaitBudget < 50*time.Millisecond {
		t.Fatalf("mediaCodecColdWaitBudget=%v, want >= 50ms", mediaCodecColdWaitBudget)
	}
	var out [64]byte
	pcm := nonSilentPCM(1000)
	start := time.Now()
	if got := transcodeAMRNBBuffer(nil, pcm, 0, mediaCodecTotalWaitBudget, out[:]); got != -1 {
		t.Fatalf("transcodeAMRNBBuffer(nil) = %d, want -1", got)
	}
	dummy := byte(1)
	if got := transcodeAMRNBBuffer(unsafe.Pointer(&dummy), nil, 0, mediaCodecTotalWaitBudget, out[:]); got != -1 {
		t.Fatalf("transcodeAMRNBBuffer(nil in) = %d, want -1", got)
	}
	if got := transcodeAMRNBBuffer(unsafe.Pointer(&dummy), pcm, 0, mediaCodecTotalWaitBudget, nil); got != -1 {
		t.Fatalf("transcodeAMRNBBuffer(nil out) = %d, want -1", got)
	}
	if elapsed := time.Since(start); elapsed > time.Millisecond {
		t.Fatalf("null validation took %v, want < 1ms", elapsed)
	}
}
