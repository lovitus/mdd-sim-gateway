// SPDX-License-Identifier: AGPL-3.0-only
package service

import (
	"context"
	"errors"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/swuruntime"
)

func observedTime(at time.Time) *time.Time {
	return swuruntime.ObservedTime(at)
}

func (runtime *upstreamRuntime) StatusWithHealth() (Layers, *vowifiipc.RuntimeHealth) {
	registration, _ := runtime.registrationSnapshot()
	shared := swuruntime.ComputeRuntimeHealth(runtime.packetSession, registration, false)
	health := &vowifiipc.RuntimeHealth{
		LastInboundAt:      shared.LastInboundAt,
		LastDPDSuccessAt:   shared.LastDPDSuccessAt,
		DPDEnabled:         shared.DPDEnabled,
		DPDDead:            shared.DPDDead,
		MissedDPDProbes:    shared.MissedDPDProbes,
		IMSRegistered:      shared.IMSRegistered,
		IMSExpiresAt:       shared.IMSExpiresAt,
		IMSStatusCode:      shared.IMSStatusCode,
		IMSFailureCode:     shared.IMSFailureCode,
		IMSFailures:        shared.IMSFailures,
		IMSRecovering:      shared.IMSRecovering,
		IMSNextAttemptAt:   shared.IMSNextAttemptAt,
		IMSRetryAfterUntil: shared.IMSRetryAfterUntil,
	}
	return runtime.registrationLayers(registration), health
}

func registrationProgressCode(err error) string {
	if errors.Is(err, runtimehost.ErrIMSRegistrationInProgress) {
		return "ims_recovering"
	}
	if errors.Is(err, runtimehost.ErrIMSRegistrationRetryPending) {
		return "ims_retry_wait"
	}
	return ""
}

func (backend *Backend) registrationProgressLocked(operationID, code string) vowifiipc.OperationResult {
	return vowifiipc.OperationResult{OperationID: operationID, Accepted: true, Code: code, Status: backend.snapshotLocked()}
}

func (backend *Backend) idleRegistrationBarrierLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, ok := backend.runtime.(interface {
		StatusWithHealth() (Layers, *vowifiipc.RuntimeHealth)
	})
	if !ok {
		return nil
	}
	_, health := source.StatusWithHealth()
	snapshot := vowifiipc.Snapshot{Runtime: vowifiipc.RuntimeStatus{Health: health}}
	if snapshot.IdleRecoveryBlockedAt(time.Now()) {
		if snapshot.Runtime.Health.IMSRecovering {
			return conflict("operation_in_progress")
		}
		delay := time.Until(*snapshot.Runtime.Health.IMSRetryAfterUntil)
		if delay <= 0 {
			return nil
		}
		return &vowifiipc.OperationError{Kind: vowifiipc.ErrorNotReady, Code: "ims_retry_wait", Layer: "ims", RetryAfter: delay, RetryAfterMS: delay.Milliseconds()}
	}
	return nil
}
