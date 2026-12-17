// SPDX-License-Identifier: AGPL-3.0-only

package swuruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/boa-z/vowifi-go/runtimehost"
	"github.com/boa-z/vowifi-go/runtimehost/messaging"
	"github.com/boa-z/vowifi-go/runtimehost/voicehost"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/provider"
	"github.com/lovitus/mdd-sim-gateway/providers/vowifi-go/internal/usernet"
)

type ChildSARekeyStatus struct {
	Enabled       bool       `json:"enabled"`
	PeriodMinutes int        `json:"period_minutes"`
	Code          string     `json:"code"`
	RetryAt       *time.Time `json:"retry_at,omitempty"`
}

type RuntimeHealth struct {
	LastInboundAt      *time.Time `json:"last_inbound_at,omitempty"`
	LastDPDSuccessAt   *time.Time `json:"last_dpd_success_at,omitempty"`
	DPDEnabled         bool       `json:"dpd_enabled"`
	DPDDead            bool       `json:"dpd_dead"`
	MissedDPDProbes    int        `json:"missed_dpd_probes"`
	IMSRegistered      bool       `json:"ims_registered"`
	IMSExpiresAt       *time.Time `json:"ims_expires_at,omitempty"`
	IMSStatusCode      int        `json:"ims_status_code"`
	IMSFailureCode     string     `json:"ims_failure_code,omitempty"`
	IMSFailures        int        `json:"ims_failures"`
	IMSRecovering      bool       `json:"ims_recovering"`
	IMSNextAttemptAt   *time.Time `json:"ims_next_attempt_at,omitempty"`
	IMSRetryAfterUntil *time.Time `json:"ims_retry_after_until,omitempty"`
}

// Core owns thread-safe IMS registration snapshots, bounded call-time recovery,
// and userspace stack fault tracking shared by upstreamRuntime and mobileRuntime.
type Core struct {
	registrationMu       sync.RWMutex
	registration         runtimehost.IMSRegistrationResult
	registrationRevision uint64
	recoveryMu           sync.Mutex
	messaging            *messaging.Service
	faultMu              sync.Mutex
	fault                error
}

func (c *Core) SetRegistration(reg runtimehost.IMSRegistrationResult) {
	c.registrationMu.Lock()
	c.registration = reg
	c.registrationMu.Unlock()
}

func (c *Core) SetMessaging(svc *messaging.Service) {
	c.registrationMu.Lock()
	c.messaging = svc
	c.registrationMu.Unlock()
}

func (c *Core) RegistrationSnapshot() (runtimehost.IMSRegistrationResult, uint64) {
	c.registrationMu.RLock()
	registration := c.registration
	revision := c.registrationRevision
	c.registrationMu.RUnlock()
	if registration.Snapshot != nil {
		registration = registration.Snapshot()
	}
	return registration, revision
}

func (c *Core) RecoverRegistration(ctx context.Context) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !c.recoveryMu.TryLock() {
		return false, runtimehost.ErrIMSRegistrationInProgress
	}
	defer c.recoveryMu.Unlock()
	reg, rev := c.RegistrationSnapshot()
	if reg.Recover == nil {
		return false, nil
	}
	recovered, err := reg.Recover(ctx)
	if err != nil {
		return false, err
	}
	if !recovered.Registered {
		return false, fmt.Errorf("IMS recovery rejected: %d %s", recovered.StatusCode, strings.TrimSpace(recovered.Reason))
	}
	c.registrationMu.Lock()
	if c.registrationRevision == rev {
		c.registration = recovered
		c.registrationRevision++
	}
	msgSvc := c.messaging
	c.registrationMu.Unlock()
	if msgSvc != nil && recovered.SMSTransport != nil {
		msgSvc.SetSMSTransport(recovered.SMSTransport)
	}
	return true, nil
}

func (c *Core) RecoverCallRegistration(ctx context.Context, failedRevision uint64, retryAfter time.Duration) (runtimehost.IMSRegistrationResult, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return runtimehost.IMSRegistrationResult{}, false, err
	}
	if !c.recoveryMu.TryLock() {
		return runtimehost.IMSRegistrationResult{}, false, runtimehost.ErrIMSRegistrationInProgress
	}
	defer c.recoveryMu.Unlock()

	registration, revision := c.RegistrationSnapshot()
	if revision != failedRevision {
		return registration, true, nil
	}
	if registration.Recover == nil {
		return registration, false, nil
	}
	if retryAfter > 0 {
		timer := time.NewTimer(retryAfter)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return registration, false, ctx.Err()
		case <-timer.C:
		}
	}
	recovered, err := registration.Recover(ctx)
	if err != nil {
		return registration, false, err
	}
	if !recovered.Registered {
		return recovered, false, fmt.Errorf("registration did not recover: %d %s", recovered.StatusCode, strings.TrimSpace(recovered.Reason))
	}
	c.registrationMu.Lock()
	if c.registrationRevision == revision {
		c.registration = recovered
		c.registrationRevision++
	}
	msgSvc := c.messaging
	c.registrationMu.Unlock()
	if msgSvc != nil && recovered.SMSTransport != nil {
		msgSvc.SetSMSTransport(recovered.SMSTransport)
	}
	return recovered, true, nil
}

// StartCallWithRecovery attempts an outbound call using the current registration
// and performs at most one bounded registration recovery + retry if the
// transport failure indicates stale registration.
func StartCallWithRecovery[T any](
	core *Core,
	ctx context.Context,
	attempt func(runtimehost.IMSRegistrationResult) (T, bool, voicehost.OutboundCallResult, error),
) (T, voicehost.OutboundCallResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	registration, revision := core.RegistrationSnapshot()
	call, hasCall, result, err := attempt(registration)
	if hasCall || ctx.Err() != nil || !result.RegistrationRecoveryNeeded {
		return call, result, err
	}
	recovered, recoveryApplied, recoveryErr := core.RecoverCallRegistration(ctx, revision, result.RetryAfter)
	if recoveryErr != nil {
		return call, result, errors.Join(err, fmt.Errorf("IMS registration recovery: %w", recoveryErr))
	}
	// Match the upstream runtime boundary: a transport failure retries the same
	// Call-ID once after recovery. A carrier response is returned to the caller
	// unchanged, even if it also prompted a registration refresh.
	if err == nil || !recoveryApplied {
		return call, result, err
	}
	call, _, result, err = attempt(recovered)
	return call, result, err
}

// SingleAttemptDial executes at most one outbound INVITE attempt using the
// current IMS registration snapshot and NEVER performs automatic redials.
// Paid call attempts whose outcome is uncertain remain uncertain rather than
// triggering a hidden duplicate carrier INVITE.
func SingleAttemptDial[T any](
	core *Core,
	ctx context.Context,
	attempt func(runtimehost.IMSRegistrationResult) (T, bool, voicehost.OutboundCallResult, error),
) (T, voicehost.OutboundCallResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	registration, _ := core.RegistrationSnapshot()
	call, _, result, err := attempt(registration)
	return call, result, err
}

func (c *Core) SetFault(err error) {
	if c == nil {
		return
	}
	c.faultMu.Lock()
	c.fault = err
	c.faultMu.Unlock()
}

func (c *Core) Fault() error {
	if c == nil {
		return nil
	}
	c.faultMu.Lock()
	defer c.faultMu.Unlock()
	return c.fault
}

func (c *Core) ObserveStack(stack *usernet.Stack, onFault func(error)) {
	if c == nil || stack == nil {
		return
	}
	if err, ok := <-stack.Errors(); ok && err != nil {
		c.SetFault(err)
		if onFault != nil {
			onFault(err)
		}
	}
}

// TryLockRecoveryForTest exposes recovery mutex contention testing within internal packages.
func (c *Core) TryLockRecoveryForTest() bool { return c.recoveryMu.TryLock() }
func (c *Core) UnlockRecoveryForTest()       { c.recoveryMu.Unlock() }

func ObservedTime(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	value := at.UTC()
	return &value
}

func ComputeRekeyStatus(packetSession *provider.Session) *ChildSARekeyStatus {
	if packetSession == nil || !packetSession.SupportsRekey() {
		return nil
	}
	snapshot := packetSession.ChildSARekeySnapshot()
	status := &ChildSARekeyStatus{
		Enabled:       snapshot.Enabled,
		PeriodMinutes: int(snapshot.Lifetime / time.Minute),
		Code:          "disabled",
	}
	if snapshot.Enabled {
		status.Code = "scheduled"
	}
	if retryAt, err := packetSession.RekeyMaintenanceStatus(); err != nil && snapshot.Enabled {
		status.Code = "retry_wait"
		status.RetryAt = &retryAt
	}
	return status
}

func ComputeRuntimeHealth(packetSession *provider.Session, registration runtimehost.IMSRegistrationResult, rebindPending bool) *RuntimeHealth {
	health := &RuntimeHealth{
		IMSRegistered:      registration.Registered && !rebindPending,
		IMSExpiresAt:       ObservedTime(registration.ExpiresAt),
		IMSStatusCode:      registration.StatusCode,
		IMSFailures:        registration.RecoveryState.ConsecutiveFailures,
		IMSRecovering:      registration.RecoveryState.InProgress,
		IMSNextAttemptAt:   ObservedTime(registration.RecoveryState.NextAttemptAt),
		IMSRetryAfterUntil: ObservedTime(registration.RecoveryState.RetryAfterUntil),
	}
	if health.IMSFailures > 0 {
		health.IMSFailureCode = "ims_register_transport_failed"
		if health.IMSStatusCode >= 400 {
			health.IMSFailureCode = "ims_register_rejected"
		}
	}
	if packetSession != nil {
		if snapshot, ok := packetSession.LivenessSnapshot(); ok {
			health.LastInboundAt = ObservedTime(snapshot.LastInbound)
			health.LastDPDSuccessAt = ObservedTime(snapshot.LastDPDSuccess)
			health.DPDEnabled = snapshot.DPDEnabled
			health.DPDDead = snapshot.Dead
			health.MissedDPDProbes = snapshot.MissedDPDProbes
		}
	}
	return health
}
