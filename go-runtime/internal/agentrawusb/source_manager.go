package agentrawusb

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawusb"
)

// SourceHost supplies platform-specific adapted-owner verification and AT release
// for SourceManager. Callers holding an outer lock (e.g. Prober.mu) acquire it
// BEFORE calling SourceManager methods; SourceManager never holds its own mutex
// while invoking SourceHost.
type SourceHost interface {
	VerifyAdaptedIdle(ctx context.Context, target SourceTarget) error
	ReleaseAT(equipmentID string) (physicalID string, err error)
}

type sourceClaim struct {
	target         SourceTarget
	claim          SourceClaim
	exporter       Exporter
	transportOwned bool
}

type inFlightAcquire struct {
	target   SourceTarget
	released bool
}

// SourceManager owns the platform-agnostic raw-USB capture/handoff claim state
// machine shared by linuxmodem and windowsmbn.
type SourceManager struct {
	mu            sync.Mutex
	sourceAgentID string
	recovery      *RecoveryStore
	host          SourceHost
	claims        map[string]sourceClaim
	inFlight      map[string]*inFlightAcquire
}

// NewSourceManager constructs a SourceManager for one local Agent host.
func NewSourceManager(sourceAgentID string, recovery *RecoveryStore, host SourceHost) *SourceManager {
	return &SourceManager{
		sourceAgentID: sourceAgentID,
		recovery:      recovery,
		host:          host,
		claims:        make(map[string]sourceClaim),
		inFlight:      make(map[string]*inFlightAcquire),
	}
}

func (m *SourceManager) acquireCancelledLocked(equipmentID string, flight *inFlightAcquire) bool {
	return flight.released || m.inFlight[equipmentID] != flight
}

func (m *SourceManager) Acquire(ctx context.Context, target SourceTarget) (SourceClaim, error) {
	if m == nil {
		return SourceClaim{}, errors.New("raw USB source manager is unavailable")
	}
	m.mu.Lock()
	if current, exists := m.claims[target.EquipmentID]; exists {
		if SameSourceTarget(current.target, target) {
			m.mu.Unlock()
			return current.claim, nil
		}
		if target.Recovering && SameRawCapture(current.target, target) && !current.transportOwned {
			current.target = target
			current.transportOwned = true
			m.claims[target.EquipmentID] = current
			m.mu.Unlock()
			return current.claim, nil
		}
		m.mu.Unlock()
		return SourceClaim{}, errors.New("another raw USB session owns this modem")
	}
	if m.recovery == nil || target.SourceAgentID != m.sourceAgentID || (!target.Recovering && m.host == nil) {
		m.mu.Unlock()
		return SourceClaim{}, errors.New("raw USB handoff recovery is unavailable")
	}
	if m.inFlight[target.EquipmentID] != nil {
		m.mu.Unlock()
		return SourceClaim{}, errors.New("another raw USB session owns this modem")
	}
	flight := &inFlightAcquire{target: target}
	m.inFlight[target.EquipmentID] = flight
	recovery := m.recovery
	host := m.host
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if m.inFlight[target.EquipmentID] == flight {
			delete(m.inFlight, target.EquipmentID)
		}
		m.mu.Unlock()
	}()

	if target.Recovering {
		record, err := recovery.RecoveryForTarget(target)
		if err != nil {
			return SourceClaim{}, err
		}
		if record.USB == nil || record.ReleaseRequested {
			return SourceClaim{}, errors.New("raw USB recovery capture is not resumable")
		}
		device := rawusb.Device{
			StableID: record.USB.StableID, BusID: record.USB.BusID,
			VendorID: record.USB.VendorID, ProductID: record.USB.ProductID, Serial: record.USB.Serial,
		}
		claim := SourceClaim{Device: &device}
		m.mu.Lock()
		if _, exists := m.claims[target.EquipmentID]; exists || m.acquireCancelledLocked(target.EquipmentID, flight) {
			m.mu.Unlock()
			return SourceClaim{}, errors.New("raw USB capture was released during acquire")
		}
		m.claims[target.EquipmentID] = sourceClaim{target: target, claim: claim, transportOwned: true}
		m.mu.Unlock()
		return claim, nil
	}

	records, err := recovery.Records()
	if err != nil {
		return SourceClaim{}, err
	}
	for _, record := range records {
		if record.EquipmentID == target.EquipmentID {
			return SourceClaim{}, errors.New("raw USB recovery debt blocks a new handoff")
		}
	}

	if err := host.VerifyAdaptedIdle(ctx, target); err != nil {
		return SourceClaim{}, err
	}
	m.mu.Lock()
	cancelled := m.acquireCancelledLocked(target.EquipmentID, flight)
	m.mu.Unlock()
	if cancelled {
		return SourceClaim{}, errors.New("raw USB capture was released during acquire")
	}

	armed, _, err := recovery.Arm(RecoveryRecordForTarget(target, time.Now().UTC()))
	if err != nil {
		return SourceClaim{}, err
	}
	m.mu.Lock()
	cancelled = m.acquireCancelledLocked(target.EquipmentID, flight)
	m.mu.Unlock()
	if cancelled {
		_ = recovery.ClearExpected(armed)
		return SourceClaim{}, errors.New("raw USB capture was released during acquire")
	}

	physicalID, err := host.ReleaseAT(target.EquipmentID)
	if err != nil {
		return SourceClaim{}, err
	}
	if record, recErr := recovery.RecoveryForTarget(target); recErr != nil || record.ReleaseRequested {
		return SourceClaim{}, errors.New("raw USB capture was released during acquire")
	}
	claim := SourceClaim{PhysicalID: physicalID}
	m.mu.Lock()
	if _, exists := m.claims[target.EquipmentID]; exists || m.acquireCancelledLocked(target.EquipmentID, flight) {
		m.mu.Unlock()
		_, _ = recovery.RequestRelease(target)
		return SourceClaim{}, errors.New("raw USB capture was released during acquire")
	}
	m.claims[target.EquipmentID] = sourceClaim{target: target, claim: claim, transportOwned: true}
	m.mu.Unlock()
	return claim, nil
}

func (m *SourceManager) Release(target SourceTarget, releaseCapture bool) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	current, exists := m.claims[target.EquipmentID]
	recovery := m.recovery
	if !exists {
		if releaseCapture {
			if flight := m.inFlight[target.EquipmentID]; flight != nil && SameSourceTarget(flight.target, target) {
				flight.released = true
			}
		}
		m.mu.Unlock()
		if releaseCapture && recovery != nil {
			_, err := recovery.RequestRelease(target)
			return err
		}
		return nil
	}
	if !SameSourceTarget(current.target, target) {
		m.mu.Unlock()
		return agentmodem.ErrOperationTargetReplaced
	}
	if !releaseCapture {
		m.mu.Unlock()
		return nil
	}
	delete(m.claims, target.EquipmentID)
	m.mu.Unlock()

	var closeErr error
	if current.exporter != nil {
		closeErr = current.exporter.Close()
	}
	if recovery != nil {
		_, err := recovery.RequestRelease(target)
		return errors.Join(closeErr, err)
	}
	return closeErr
}

func (m *SourceManager) RecordDevice(target SourceTarget, device rawusb.Device) error {
	if m == nil {
		return agentmodem.ErrOperationTargetReplaced
	}
	m.mu.Lock()
	current, exists := m.claims[target.EquipmentID]
	recovery := m.recovery
	m.mu.Unlock()
	if !exists || !SameSourceTarget(current.target, target) || recovery == nil {
		return agentmodem.ErrOperationTargetReplaced
	}
	_, err := recovery.BindUSBIdentity(target, RecoveryUSBIdentity{
		StableID: device.StableID, BusID: device.BusID, VendorID: device.VendorID,
		ProductID: device.ProductID, Serial: device.Serial,
	})
	return err
}

func (m *SourceManager) Preserve(target SourceTarget, exporter Exporter) error {
	if m == nil || exporter == nil {
		return agentmodem.ErrOperationTargetReplaced
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.claims[target.EquipmentID]
	if !exists || !SameSourceTarget(current.target, target) || current.exporter != nil {
		return agentmodem.ErrOperationTargetReplaced
	}
	current.exporter = exporter
	current.transportOwned = false
	m.claims[target.EquipmentID] = current
	return nil
}

func (m *SourceManager) Take(target SourceTarget) (Exporter, bool, error) {
	if m == nil {
		return nil, false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.claims[target.EquipmentID]
	if !exists || current.exporter == nil {
		return nil, false, nil
	}
	if !SameSourceTarget(current.target, target) {
		return nil, false, agentmodem.ErrOperationTargetReplaced
	}
	exporter := current.exporter
	current.exporter = nil
	current.transportOwned = true
	m.claims[target.EquipmentID] = current
	return exporter, true, nil
}

func (m *SourceManager) RecoveryFacts() []agentlink.RawUSBRecoveryFact {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	recovery := m.recovery
	owned := make(map[string]bool, len(m.claims))
	for eq, current := range m.claims {
		if current.transportOwned {
			owned[eq] = true
		}
	}
	m.mu.Unlock()
	if recovery == nil {
		return nil
	}
	records, err := recovery.Records()
	if err != nil {
		return nil
	}
	result := make([]agentlink.RawUSBRecoveryFact, 0, len(records))
	for _, record := range records {
		if record.ReleaseRequested || record.USB == nil || owned[record.EquipmentID] {
			continue
		}
		result = append(result, agentlink.RawUSBRecoveryFact{
			AttachmentID: record.AttachmentID, SessionGeneration: record.SessionGeneration,
			EquipmentID: record.EquipmentID, CardID: record.CardID, USBSessionID: record.USBSessionID,
			Device: agentlink.RawUSBDevice{
				BusID: record.USB.BusID, VendorID: record.USB.VendorID,
				ProductID: record.USB.ProductID, Serial: record.USB.Serial,
			},
			State: "capture_reserved",
		})
	}
	return result
}

// HasClaim reports whether equipmentID has a live claim with a non-empty PhysicalID or Device.
func (m *SourceManager) HasClaim(equipmentID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.claims[equipmentID]
	return exists && (current.claim.PhysicalID != "" || current.claim.Device != nil)
}

// IsExported reports whether equipmentID currently has an active source claim.
func (m *SourceManager) IsExported(equipmentID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	_, exists := m.claims[equipmentID]
	return exists
}

// IsTransportOwned reports whether equipmentID's claim is actively transport-owned.
func (m *SourceManager) IsTransportOwned(equipmentID string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.claims[equipmentID]
	return exists && current.transportOwned
}

// Claim returns the current SourceClaim for equipmentID if present.
func (m *SourceManager) Claim(equipmentID string) (SourceClaim, bool) {
	if m == nil {
		return SourceClaim{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	current, exists := m.claims[equipmentID]
	if !exists {
		return SourceClaim{}, false
	}
	return current.claim, true
}

// Count returns the number of active source claims.
func (m *SourceManager) Count() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.claims)
}

// Reset clears all in-memory source claims and cancels any in-flight acquires.
func (m *SourceManager) Reset() {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.claims = make(map[string]sourceClaim)
	for _, flight := range m.inFlight {
		flight.released = true
	}
	m.mu.Unlock()
}

// SeedClaim inserts a claim directly for deterministic unit tests.
func (m *SourceManager) SeedClaim(target SourceTarget, claim SourceClaim, transportOwned bool) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.claims[target.EquipmentID] = sourceClaim{target: target, claim: claim, transportOwned: transportOwned}
	m.mu.Unlock()
}

func RecoveryRecordForTarget(target SourceTarget, armedAt time.Time) RecoveryRecord {
	return RecoveryRecord{
		SourceAgentID: target.SourceAgentID, SourceProcessGeneration: target.SourceProcessGeneration,
		AttachmentID: target.AttachmentID, SessionGeneration: target.SessionGeneration,
		EquipmentID: target.EquipmentID, CardID: target.CardID,
		USBSessionID: target.USBSessionID, ArmedAt: armedAt,
	}
}

func SameSourceTarget(left, right SourceTarget) bool {
	return left.SourceAgentID == right.SourceAgentID &&
		left.SourceProcessGeneration == right.SourceProcessGeneration && left.AttachmentID == right.AttachmentID &&
		left.SessionGeneration == right.SessionGeneration && left.EquipmentID == right.EquipmentID &&
		left.CardID == right.CardID && left.USBSessionID == right.USBSessionID && left.Recovering == right.Recovering
}

func SameRawCapture(left, right SourceTarget) bool {
	return left.SourceAgentID == right.SourceAgentID && left.AttachmentID == right.AttachmentID &&
		left.SessionGeneration == right.SessionGeneration && left.EquipmentID == right.EquipmentID &&
		left.CardID == right.CardID
}
