// SPDX-License-Identifier: AGPL-3.0-only

package service

import (
	"context"
	"errors"
	"strings"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/vowifiipc"
)

// ReaderDetachLeasePrefix marks Core's per-attempt reader-detach drain leases.
// They are terminal: once ended (or cancelled before acquisition) the same
// lease can never be acquired again, so a delayed BeginDrain that loses the
// race to EndDrain cannot resurrect it.
const ReaderDetachLeasePrefix = "reader-detach-v2-"

func terminalMaintenanceLease(leaseID string) bool {
	return strings.HasPrefix(leaseID, ReaderDetachLeasePrefix)
}

func (backend *Backend) BeginDrain(_ context.Context, request vowifiipc.MaintenanceRequest) (vowifiipc.MaintenanceResult, error) {
	if err := request.Validate(); err != nil {
		return vowifiipc.MaintenanceResult{}, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.drainLease != "" && backend.drainLease != request.LeaseID {
		return vowifiipc.MaintenanceResult{}, conflictLayer("maintenance_busy", "maintenance")
	}
	if backend.activeCall != nil {
		return vowifiipc.MaintenanceResult{}, conflictLayer("active_call", "maintenance")
	}
	if backend.pendingIncomingCallSnapshotLocked() != nil {
		return vowifiipc.MaintenanceResult{}, conflictLayer("incoming_call_pending", "maintenance")
	}
	if backend.registering || backend.messageSends != 0 || backend.condition == vowifiipc.RuntimeStarting || backend.condition == vowifiipc.RuntimeStopping {
		return vowifiipc.MaintenanceResult{}, conflictLayer("operation_in_progress", "maintenance")
	}
	if backend.drainLease == "" {
		if err := backend.operations.BeginMaintenance(request.LeaseID); err != nil {
			if errors.Is(err, errMaintenanceLeaseCancelled) {
				return vowifiipc.MaintenanceResult{}, conflictLayer("maintenance_lease_cancelled", "maintenance")
			}
			return vowifiipc.MaintenanceResult{}, err
		}
		backend.drainLease = request.LeaseID
		backend.sequence++
	}
	return vowifiipc.MaintenanceResult{
		LeaseID: request.LeaseID, Draining: true, Status: backend.snapshotLocked(),
	}, nil
}

func (backend *Backend) EndDrain(_ context.Context, request vowifiipc.MaintenanceRequest) (vowifiipc.MaintenanceResult, error) {
	if err := request.Validate(); err != nil {
		return vowifiipc.MaintenanceResult{}, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if terminalMaintenanceLease(request.LeaseID) {
		// Terminal cancellation: durably record the lease as ended (even when
		// it was never acquired) and release it if active, in one store write,
		// before reporting the resumed state.
		if backend.drainLease != "" && backend.drainLease != request.LeaseID {
			return vowifiipc.MaintenanceResult{}, conflictLayer("maintenance_lease_mismatch", "maintenance")
		}
		if err := backend.operations.CancelMaintenance(request.LeaseID); err != nil {
			return vowifiipc.MaintenanceResult{}, err
		}
		if backend.drainLease == request.LeaseID {
			backend.drainLease = ""
			backend.sequence++
		}
		return vowifiipc.MaintenanceResult{
			LeaseID: request.LeaseID, Draining: false, Status: backend.snapshotLocked(),
		}, nil
	}
	if backend.drainLease == "" {
		// Idempotent resume: no drain lease is held, so a retried EndDrain
		// whose earlier successful reply was lost reports the true resumed
		// state instead of a permanent lease mismatch.
		return vowifiipc.MaintenanceResult{
			LeaseID: request.LeaseID, Draining: false, Status: backend.snapshotLocked(),
		}, nil
	}
	if backend.drainLease != request.LeaseID {
		return vowifiipc.MaintenanceResult{}, conflictLayer("maintenance_lease_mismatch", "maintenance")
	}
	if err := backend.operations.EndMaintenance(request.LeaseID); err != nil {
		return vowifiipc.MaintenanceResult{}, err
	}
	backend.drainLease = ""
	backend.sequence++
	return vowifiipc.MaintenanceResult{
		LeaseID: request.LeaseID, Draining: false, Status: backend.snapshotLocked(),
	}, nil
}

var _ vowifiipc.MaintenanceBackend = (*Backend)(nil)
