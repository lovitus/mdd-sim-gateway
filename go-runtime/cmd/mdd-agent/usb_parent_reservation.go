package main

import (
	"errors"
	"runtime"
	"strings"
	"sync"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/rawcapture"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/windowspnp"
)

var (
	errCompositeUSBParentConflict = errors.New("composite USB parent is already owned by another hardware mode")
	errUSBLineageUnavailable      = errors.New("physical USB parent lineage could not be verified for composite exclusion")
)

// usbParentReservation coordinates atomic mutual exclusion between Whole-Modem
// raw USB/IP capture and local exclusive PC/SC reader ownership whenever both
// functions resolve to the same physical USB parent device.
type usbParentReservation struct {
	mu              sync.Mutex
	requireLineage  bool
	gen             uint64
	resolveKey      func(string) string
	resolveReaderFn func(readerName string) (parentKey string, composite bool, err error)
	resolveDeviceFn func(instanceID string) (parentKey string, err error)
	rawOwners       map[string]map[string]bool // parentKey -> set of equipmentIDs
	localOwners     map[string]map[string]bool // parentKey -> set of readerNames
	rawEquipment    map[string]string          // equipmentID -> parentKey
	rawEqGen        map[string]uint64          // equipmentID -> reservation generation (H11)
	rawPending      map[string]int             // equipmentID -> uncommitted in-flight raw capture count (H11)
	rawPreflight    map[string]bool            // equipmentID -> SetRawMode preflight reservation pending SetRaw commit (H11)
	rawCommitted    map[string]bool            // equipmentID -> durably persisted in rawcapture.Store (H11)
	localReaders    map[string]string          // readerName -> parentKey
}

func newUSBParentReservation(resolveKey func(string) string) *usbParentReservation {
	if resolveKey == nil {
		resolveKey = normalizeCompositeUSBParentKey
	}
	return &usbParentReservation{
		resolveKey:      resolveKey,
		resolveReaderFn: windowspnp.ReaderUSBParent,
		resolveDeviceFn: windowspnp.DeviceUSBParent,
		rawOwners:       make(map[string]map[string]bool),
		localOwners:     make(map[string]map[string]bool),
		rawEquipment:    make(map[string]string),
		rawEqGen:        make(map[string]uint64),
		rawPending:      make(map[string]int),
		rawPreflight:    make(map[string]bool),
		rawCommitted:    make(map[string]bool),
		localReaders:    make(map[string]string),
	}
}

func (r *usbParentReservation) CurrentGeneration() uint64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gen
}

func (r *usbParentReservation) SetRequireLineage(required bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.requireLineage = required
	r.mu.Unlock()
}

// normalizeCompositeUSBParentKey extracts a canonical physical USB parent key
// when a device identifier carries a Windows/Linux USB parent token (e.g.
// USB\VID_xxxx&PID_xxxx\<serial> or usb:<bus>-<port>), stripping interface
// suffixes (&MI_xx / :1.x).
func normalizeCompositeUSBParentKey(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	// Strip Windows composite interface suffix (&MI_00 .. &MI_FF).
	if idx := strings.Index(s, "&MI_"); idx > 0 {
		prefix := s[:idx]
		rest := s[idx+4:]
		if slash := strings.IndexByte(rest, '\\'); slash >= 0 {
			s = prefix + rest[slash:]
		} else {
			s = prefix
		}
	}
	if strings.HasPrefix(s, "USB\\") {
		return s
	}
	if strings.HasPrefix(s, "USB:") {
		if colon := strings.LastIndexByte(s, ':'); colon > 4 {
			return s[:colon]
		}
		return s
	}
	return ""
}

func (r *usbParentReservation) resolveRawParentLocked(equipmentID, attachmentHint string) (string, error) {
	key := r.resolveKey(attachmentHint)
	if key == "" && r.resolveDeviceFn != nil && strings.TrimSpace(attachmentHint) != "" {
		if pKey, err := r.resolveDeviceFn(attachmentHint); err == nil && pKey != "" {
			key = r.resolveKey(pKey)
			if key == "" {
				key = strings.ToUpper(strings.TrimSpace(pKey))
			}
		}
	}
	if key == "" {
		key = r.resolveKey(equipmentID)
	}
	if key == "" && r.requireLineage && runtime.GOOS == "windows" {
		return "", errUSBLineageUnavailable
	}
	return key, nil
}

func (r *usbParentReservation) resolveLocalParentLocked(readerName, parentHint string) (string, error) {
	key := r.resolveKey(parentHint)
	if key == "" {
		key = r.resolveKey(readerName)
	}
	if key == "" && r.resolveReaderFn != nil {
		if pKey, _, err := r.resolveReaderFn(readerName); err == nil && pKey != "" {
			key = r.resolveKey(pKey)
			if key == "" {
				key = strings.ToUpper(strings.TrimSpace(pKey))
			}
		} else if r.requireLineage && (runtime.GOOS == "windows" || len(r.rawOwners) > 0) {
			return "", errUSBLineageUnavailable
		}
	}
	if key == "" && r.requireLineage && len(r.rawOwners) > 0 {
		return "", errUSBLineageUnavailable
	}
	return key, nil
}

// ReserveRawPreflight reserves the composite USB parent before store.SetRaw
// persists desired intent and is explicitly committed via CommitRawPreflight or
// rolled back via AbortRawPreflight (H11).
func (r *usbParentReservation) ReserveRawPreflight(equipmentID, attachmentHint string) error {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.reserveRawLocked(equipmentID, attachmentHint, false, true); err != nil {
		return err
	}
	return nil
}

// CommitRawPreflight marks a SetRawMode preflight reservation as durably persisted
// in rawcapture.Store desired intent and advances its generation past earlier
// snapshots (H11).
func (r *usbParentReservation) CommitRawPreflight(equipmentID string) {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rawPreflight, equipmentID)
	if _, ok := r.rawEquipment[equipmentID]; ok {
		if r.rawCommitted == nil {
			r.rawCommitted = make(map[string]bool)
		}
		r.rawCommitted[equipmentID] = true
		r.gen++
		if r.rawEqGen == nil {
			r.rawEqGen = make(map[string]uint64)
		}
		r.rawEqGen[equipmentID] = r.gen
	}
}

// AbortRawPreflight rolls back a SetRawMode preflight reservation when store.SetRaw
// fails before writing desired intent (H11).
func (r *usbParentReservation) AbortRawPreflight(equipmentID string) {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rawPreflight, equipmentID)
	if r.rawPending[equipmentID] > 0 || r.rawCommitted[equipmentID] {
		return
	}
	if key, ok := r.rawEquipment[equipmentID]; ok {
		if set := r.rawOwners[key]; set != nil {
			delete(set, equipmentID)
			if len(set) == 0 {
				delete(r.rawOwners, key)
			}
		}
		delete(r.rawEquipment, equipmentID)
		delete(r.rawEqGen, equipmentID)
	}
}

// ReserveRaw reserves the composite USB parent for equipmentID and marks the
// reservation pending/unprunable until CommitRaw confirms the durable capture
// record exists or ReleaseRaw confirms release (H11).
func (r *usbParentReservation) ReserveRaw(equipmentID, attachmentHint string) error {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reserveRawLocked(equipmentID, attachmentHint, true, false)
}

func (r *usbParentReservation) reserveRawLocked(equipmentID, attachmentHint string, markPending, markPreflight bool) error {
	key, err := r.resolveRawParentLocked(equipmentID, attachmentHint)
	if err != nil {
		return err
	}
	if key == "" {
		return nil
	}
	if len(r.localOwners[key]) > 0 {
		return errCompositeUSBParentConflict
	}
	if prevKey, had := r.rawEquipment[equipmentID]; had && prevKey != key {
		if set := r.rawOwners[prevKey]; set != nil {
			delete(set, equipmentID)
			if len(set) == 0 {
				delete(r.rawOwners, prevKey)
			}
		}
	}
	if r.rawOwners[key] == nil {
		r.rawOwners[key] = make(map[string]bool)
	}
	r.gen++
	r.rawOwners[key][equipmentID] = true
	r.rawEquipment[equipmentID] = key
	if r.rawEqGen == nil {
		r.rawEqGen = make(map[string]uint64)
	}
	r.rawEqGen[equipmentID] = r.gen
	if markPending {
		if r.rawPending == nil {
			r.rawPending = make(map[string]int)
		}
		r.rawPending[equipmentID]++
	}
	if markPreflight {
		if r.rawPreflight == nil {
			r.rawPreflight = make(map[string]bool)
		}
		r.rawPreflight[equipmentID] = true
	}
	return nil
}

// reserveRawFromSnapshotAtLocked imports a snapshot entry under r.mu ONLY if no
// uncommitted preflight, in-flight capture, or newer reservation (gen > maxPruneGen)
// already owns equipmentID, preventing a stale snapshot from overwriting a newer
// parent mapping (H11).
func (r *usbParentReservation) reserveRawFromSnapshotAtLocked(equipmentID, attachmentHint string, maxPruneGen uint64) error {
	if strings.TrimSpace(equipmentID) == "" {
		return nil
	}
	if _, exists := r.rawEquipment[equipmentID]; exists {
		if r.rawPreflight[equipmentID] || r.rawPending[equipmentID] > 0 || r.rawEqGen[equipmentID] > maxPruneGen {
			return nil
		}
	}
	key, err := r.resolveRawParentLocked(equipmentID, attachmentHint)
	if err != nil {
		return err
	}
	if key == "" {
		return nil
	}
	if len(r.localOwners[key]) > 0 {
		return errCompositeUSBParentConflict
	}
	if prevKey, had := r.rawEquipment[equipmentID]; had && prevKey != key {
		if set := r.rawOwners[prevKey]; set != nil {
			delete(set, equipmentID)
			if len(set) == 0 {
				delete(r.rawOwners, prevKey)
			}
		}
	}
	if r.rawOwners[key] == nil {
		r.rawOwners[key] = make(map[string]bool)
	}
	r.rawOwners[key][equipmentID] = true
	r.rawEquipment[equipmentID] = key
	if r.rawCommitted == nil {
		r.rawCommitted = make(map[string]bool)
	}
	r.rawCommitted[equipmentID] = true
	if r.rawEqGen == nil {
		r.rawEqGen = make(map[string]uint64)
	}
	if r.rawEqGen[equipmentID] < maxPruneGen {
		r.rawEqGen[equipmentID] = maxPruneGen
	}
	return nil
}

// CommitRaw marks a pending raw capture reservation as durably persisted and
// advances its generation past any concurrent snapshot taken before ArmCapture
// committed (H11).
func (r *usbParentReservation) CommitRaw(equipmentID string) {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rawPending[equipmentID] > 1 {
		r.rawPending[equipmentID]--
	} else {
		delete(r.rawPending, equipmentID)
	}
	if _, ok := r.rawEquipment[equipmentID]; ok {
		if r.rawCommitted == nil {
			r.rawCommitted = make(map[string]bool)
		}
		r.rawCommitted[equipmentID] = true
		r.gen++
		if r.rawEqGen == nil {
			r.rawEqGen = make(map[string]uint64)
		}
		r.rawEqGen[equipmentID] = r.gen
	}
}

func (r *usbParentReservation) ReleaseRaw(equipmentID string) {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.rawPending, equipmentID)
	delete(r.rawPreflight, equipmentID)
	delete(r.rawCommitted, equipmentID)
	if key, ok := r.rawEquipment[equipmentID]; ok {
		if set := r.rawOwners[key]; set != nil {
			delete(set, equipmentID)
			if len(set) == 0 {
				delete(r.rawOwners, key)
			}
		}
		delete(r.rawEquipment, equipmentID)
		delete(r.rawEqGen, equipmentID)
	}
}

// ReleaseUnarmedRaw clears an unarmed raw parent fence after SetAdapted proves
// no desired intent or capture record exists, while refusing to erase a newer
// concurrent preflight or in-flight capture reservation (H11).
func (r *usbParentReservation) ReleaseUnarmedRaw(equipmentID string) {
	if r == nil || strings.TrimSpace(equipmentID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rawPreflight[equipmentID] || r.rawPending[equipmentID] > 0 {
		return
	}
	delete(r.rawCommitted, equipmentID)
	if key, ok := r.rawEquipment[equipmentID]; ok {
		if set := r.rawOwners[key]; set != nil {
			delete(set, equipmentID)
			if len(set) == 0 {
				delete(r.rawOwners, key)
			}
		}
		delete(r.rawEquipment, equipmentID)
		delete(r.rawEqGen, equipmentID)
	}
}

func (r *usbParentReservation) ReserveLocal(readerName, parentHint string) error {
	if r == nil || strings.TrimSpace(readerName) == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	key, err := r.resolveLocalParentLocked(readerName, parentHint)
	if err != nil {
		return err
	}
	if key == "" {
		return nil
	}
	if len(r.rawOwners[key]) > 0 {
		return errCompositeUSBParentConflict
	}
	if prevKey, had := r.localReaders[readerName]; had && prevKey != key {
		if set := r.localOwners[prevKey]; set != nil {
			delete(set, readerName)
			if len(set) == 0 {
				delete(r.localOwners, prevKey)
			}
		}
	}
	if r.localOwners[key] == nil {
		r.localOwners[key] = make(map[string]bool)
	}
	r.localOwners[key][readerName] = true
	r.localReaders[readerName] = key
	return nil
}

func (r *usbParentReservation) ReleaseLocal(readerName string) {
	if r == nil || strings.TrimSpace(readerName) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if key, ok := r.localReaders[readerName]; ok {
		if set := r.localOwners[key]; set != nil {
			delete(set, readerName)
			if len(set) == 0 {
				delete(r.localOwners, key)
			}
		}
		delete(r.localReaders, readerName)
	}
}

// ReconcileRawSnapshot registers all persisted desired/active raw captures in
// the shared reservation table on startup or topology refresh.
func (r *usbParentReservation) ReconcileRawSnapshot(snap rawcapture.Snapshot, attachmentByEq map[string]string) error {
	return r.ReconcileRawSnapshotAt(snap, attachmentByEq, r.CurrentGeneration())
}

// ReconcileRawSnapshotAt reconciles raw reservations against a snapshot taken
// at or after maxPruneGen: any newer raw reservation admitted after maxPruneGen
// (rawEqGen[eq] > maxPruneGen) is NEVER pruned by a stale snapshot (H11).
func (r *usbParentReservation) ReconcileRawSnapshotAt(snap rawcapture.Snapshot, attachmentByEq map[string]string, maxPruneGen uint64) error {
	if r == nil {
		return nil
	}
	activeEqs := map[string]string{}
	for _, p := range snap.Desired {
		if p.EquipmentID != "" {
			activeEqs[p.EquipmentID] = attachmentByEq[p.EquipmentID]
		}
	}
	for _, c := range snap.Captures {
		if c.Pair.EquipmentID != "" {
			att := c.PhysicalID
			if att == "" {
				att = c.AttachmentID
			}
			if att == "" {
				att = attachmentByEq[c.Pair.EquipmentID]
			}
			activeEqs[c.Pair.EquipmentID] = att
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for eq, att := range activeEqs {
		if err := r.reserveRawFromSnapshotAtLocked(eq, att, maxPruneGen); err != nil {
			return err
		}
	}
	for eq := range r.rawEquipment {
		if _, stillActive := activeEqs[eq]; !stillActive {
			// H11: NEVER prune an uncommitted preflight reservation, an in-flight
			// capture reservation, or one admitted/committed after maxPruneGen!
			if r.rawPreflight[eq] || r.rawPending[eq] > 0 || r.rawEqGen[eq] > maxPruneGen {
				continue
			}
			if key := r.rawEquipment[eq]; len(r.rawOwners[key]) > 0 {
				delete(r.rawOwners[key], eq)
				if len(r.rawOwners[key]) == 0 {
					delete(r.rawOwners, key)
				}
			}
			delete(r.rawEquipment, eq)
			delete(r.rawEqGen, eq)
			delete(r.rawCommitted, eq)
		}
	}
	return nil
}
