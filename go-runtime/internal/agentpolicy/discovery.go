package agentpolicy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/agentmodem"

	bolt "go.etcd.io/bbolt"
)

var discoveryBucket = []byte("equipment-discovery-v1")
var discoveryBaselineKey = []byte("equipment-discovery-baseline-v1")
var errNoPolicyStoreMutation = errors.New("no modem policy store mutation required")

// InitialDefaults is a received Core intent, not inferred from a timestamp.
// Borrowing permission and per-SIM APN selection are never implicit defaults.
type InitialDefaults = agentlink.DeviceDefaults

// BindInitialDefaults receives an authenticated session's current template.
// nil disables capture of new intent (for example after that session closes).
// It changes no existing discovery record or per-device policy.
func (manager *Manager) BindInitialDefaults(defaults *InitialDefaults) error {
	var copy *InitialDefaults
	if defaults != nil {
		if err := defaults.Validate(); err != nil {
			return err
		}
		value := *defaults
		copy = &value
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if copy != nil && manager.initialDefaults != nil && copy.Authority == manager.initialDefaults.Authority {
		if copy.Revision < manager.initialDefaults.Revision || (copy.Revision == manager.initialDefaults.Revision && *copy != *manager.initialDefaults) {
			return errors.New("initial device default revision is stale or conflicting")
		}
	}
	manager.initialDefaults = copy
	manager.defaultsReceived = true
	manager.obsValid = false
	return nil
}

func (manager *Manager) ClearInitialDefaults() {
	manager.mu.Lock()
	manager.initialDefaults = nil
	manager.defaultsReceived = false
	manager.obsValid = false
	manager.mu.Unlock()
}

func (store *Store) discoveryBaselineEstablished() (bool, error) {
	store.mu.RLock()
	if store.baselineKnown {
		ready := store.baselineReady
		store.mu.RUnlock()
		return ready, nil
	}
	store.mu.RUnlock()

	store.mu.Lock()
	defer store.mu.Unlock()
	if store.baselineKnown {
		return store.baselineReady, nil
	}
	found := false
	err := store.db.View(func(tx *bolt.Tx) error {
		marker := tx.Bucket(bucketMeta).Get(discoveryBaselineKey)
		if marker == nil {
			return nil
		}
		if !bytes.Equal(marker, []byte{1}) {
			return errors.New("stored discovery baseline is invalid")
		}
		found = true
		return nil
	})
	if err == nil {
		store.baselineKnown = true
		store.baselineReady = found
	}
	return found, err
}

func observationDigest(mutationRev uint64, initialDefaults bool, defaults *InitialDefaults, equipment, protected []string) [32]byte {
	hasher := sha256.New()
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], mutationRev)
	hasher.Write(buf[:])
	if initialDefaults {
		hasher.Write([]byte{1})
	} else {
		hasher.Write([]byte{0})
	}
	if defaults == nil {
		hasher.Write([]byte{0})
	} else {
		hasher.Write([]byte{1})
		binary.BigEndian.PutUint64(buf[:], uint64(len(defaults.Authority)))
		hasher.Write(buf[:])
		hasher.Write([]byte(defaults.Authority))
		binary.BigEndian.PutUint64(buf[:], defaults.Revision)
		hasher.Write(buf[:])
		var flags byte
		if defaults.ConnectionEnabled {
			flags |= 1 << 0
		}
		if defaults.FlightMode {
			flags |= 1 << 1
		}
		if defaults.RoamingEnabled {
			flags |= 1 << 2
		}
		if defaults.VoWiFiEnabled {
			flags |= 1 << 3
		}
		hasher.Write([]byte{flags})
	}
	writeSortedUnique := func(tag byte, values []string) {
		hasher.Write([]byte{tag})
		sorted := append([]string(nil), values...)
		sort.Strings(sorted)
		prev := ""
		for i, value := range sorted {
			if i > 0 && value == prev {
				continue
			}
			prev = value
			binary.BigEndian.PutUint64(buf[:], uint64(len(value)))
			hasher.Write(buf[:])
			hasher.Write([]byte(value))
		}
	}
	writeSortedUnique('e', equipment)
	writeSortedUnique('p', protected)
	var sum [32]byte
	copy(sum[:], hasher.Sum(nil))
	return sum
}

func equalInitialDefaults(a, b *InitialDefaults) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (manager *Manager) observeDiscovery(facts []agentmodem.Fact) {
	var equipment, protected []string
	var err error
	if manager.config.ProtectedEquipment != nil {
		protected, err = manager.config.ProtectedEquipment()
	}
	for _, fact := range facts {
		if fact.EquipmentID != "" {
			equipment = append(equipment, fact.EquipmentID)
		}
	}
	var records []Discovery
	var observedRev uint64
	manager.mu.RLock()
	received := manager.defaultsReceived
	var defaults *InitialDefaults
	if manager.initialDefaults != nil {
		value := *manager.initialDefaults
		defaults = &value
	}
	manager.mu.RUnlock()
	if err == nil && manager.config.InitialInventoryDefaults && !received {
		ready, readErr := manager.config.Store.discoveryBaselineEstablished()
		if readErr != nil {
			err = readErr
		} else if !ready {
			err = errors.New("initial Agent enrollment awaits Core defaults")
		}
	}
	useDefaults := manager.config.InitialInventoryDefaults && received
	if err == nil {
		rev := manager.config.Store.currentMutationRev()
		digest := observationDigest(rev, useDefaults, defaults, equipment, protected)
		manager.mu.RLock()
		if manager.discoveryErr == nil && manager.obsValid && manager.obsDigest == digest {
			manager.mu.RUnlock()
			return
		}
		manager.mu.RUnlock()
		records, observedRev, err = manager.config.Store.observeEquipmentForEnrollmentWithRev(equipment, protected, manager.config.Now(), defaults, useDefaults)
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	manager.discoveryErr = err
	manager.discovery = nil
	manager.obsValid = false
	if err == nil {
		manager.discovery = make(map[string]Discovery, len(records))
		for _, record := range records {
			manager.discovery[record.EquipmentID] = record
		}
		if manager.defaultsReceived == received && equalInitialDefaults(manager.initialDefaults, defaults) {
			manager.obsDigest = observationDigest(observedRev, useDefaults, defaults, equipment, protected)
			manager.obsValid = true
		}
	}
}

// DiscoveryFor reports the last successful inventory observation, not a new
// hardware scan. Absent or failed observation cannot authorize defaulting.
func (manager *Manager) DiscoveryFor(equipmentID string) (Discovery, bool, error) {
	manager.mu.RLock()
	defer manager.mu.RUnlock()
	if manager.discoveryErr != nil {
		return Discovery{}, false, manager.discoveryErr
	}
	record, found := manager.discovery[equipmentID]
	if record.Defaults != nil {
		value := *record.Defaults
		record.Defaults = &value
	}
	return record, found, nil
}

// Discovery is equipment-scoped: replacing a SIM is not discovering hardware.
// The first complete inventory establishes a baseline without adopting policy.
// This record is evidence for enrollment, not permission to touch the device.
type Discovery struct {
	EquipmentID         string           `json:"equipment_id"`
	FirstSeen           time.Time        `json:"first_seen"`
	Baseline            bool             `json:"baseline"`
	Defaults            *InitialDefaults `json:"defaults,omitempty"`
	InitializedCard     string           `json:"initialized_card,omitempty"`
	ExplicitlyProtected bool             `json:"explicitly_protected,omitempty"`
}

// Initialization writes the policy and InitializedCard in one transaction.
// A later user save increments the revision, even when its values are unchanged.
func initializedPolicy(record Discovery, policy Policy) bool {
	if record.Defaults == nil || record.Defaults.Validate() != nil || record.InitializedCard != policy.CardID ||
		record.EquipmentID != policy.EquipmentID || policy.Revision != 1 {
		return false
	}
	wanted := Desired{ConnectionEnabled: record.Defaults.ConnectionEnabled,
		FlightMode: record.Defaults.FlightMode, RoamingEnabled: record.Defaults.RoamingEnabled}
	return policy.Desired == wanted
}

func (store *Store) initializeDiscoveredPolicy(equipmentID, cardID string, expected InitialDefaults) (Policy, bool, error) {
	if !validPair(equipmentID, cardID) || expected.Validate() != nil {
		return Policy{}, false, errors.New("invalid default initialization identity")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	var result Policy
	created := false
	canInitialize := false
	if err := store.db.View(func(tx *bolt.Tx) error {
		discoveries := tx.Bucket(discoveryBucket)
		if discoveries == nil {
			return nil
		}
		payload := discoveries.Get([]byte(equipmentID))
		if payload == nil {
			return nil
		}
		var record Discovery
		if json.Unmarshal(payload, &record) != nil || record.EquipmentID != equipmentID || record.FirstSeen.IsZero() {
			return errors.New("invalid stored discovery")
		}
		if record.Baseline || record.InitializedCard != "" || record.Defaults == nil || *record.Defaults != expected {
			return nil
		}
		canInitialize = true
		return nil
	}); err != nil || !canInitialize {
		return Policy{}, false, err
	}
	err := store.db.Update(func(tx *bolt.Tx) error {
		discoveries := tx.Bucket(discoveryBucket)
		if discoveries == nil {
			return errNoPolicyStoreMutation
		}
		var record Discovery
		payload := discoveries.Get([]byte(equipmentID))
		if payload == nil {
			return errNoPolicyStoreMutation
		}
		if json.Unmarshal(payload, &record) != nil || record.EquipmentID != equipmentID || record.FirstSeen.IsZero() {
			return errors.New("invalid stored discovery")
		}
		if record.Baseline || record.InitializedCard != "" || record.Defaults == nil || *record.Defaults != expected {
			return errNoPolicyStoreMutation
		}
		policies := tx.Bucket(bucketPolicies)
		// Any existing SIM policy on this equipment represents prior ownership.
		if err := policies.ForEach(func(_, payload []byte) error {
			var policy Policy
			if json.Unmarshal(payload, &policy) != nil || policy.normalizeAndValidate() != nil {
				return errors.New("stored modem policy is invalid")
			}
			if policy.EquipmentID == equipmentID {
				return ErrRevision
			}
			return nil
		}); err != nil {
			return err
		}
		result = Default(equipmentID, cardID)
		result.Desired.ConnectionEnabled = expected.ConnectionEnabled
		result.Desired.FlightMode = expected.FlightMode
		result.Desired.RoamingEnabled = expected.RoamingEnabled
		result.Revision = 1
		result.UpdatedAt = time.Now().UTC()
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if err := policies.Put(pairKey(equipmentID, cardID), payload); err != nil {
			return err
		}
		record.InitializedCard = cardID
		payload, err = json.Marshal(record)
		if err != nil {
			return err
		}
		if err := discoveries.Put([]byte(equipmentID), payload); err != nil {
			return err
		}
		created = true
		return nil
	})
	if errors.Is(err, errNoPolicyStoreMutation) {
		err = nil
	}
	cacheKey := string(pairKey(equipmentID, cardID))
	if store.policies == nil {
		store.policies = make(map[string]cachedPolicy)
	}
	if err == nil && created {
		store.policies[cacheKey] = cachedPolicy{found: true, policy: result}
		store.mutationRev++
	} else if err != nil {
		delete(store.policies, cacheKey)
		store.mutationRev++
	}
	return result, created, err
}

func (manager *Manager) initializeDiscoveryPolicy(ctx context.Context, fact agentmodem.Fact) (Policy, bool, error) {
	record, found, err := manager.DiscoveryFor(fact.EquipmentID)
	if err != nil || !found || record.Baseline || record.Defaults == nil || record.InitializedCard != "" {
		return Policy{}, false, err
	}
	var policy Policy
	created := false
	err = manager.coordinatorNow().DoAuxiliary(ctx, fact.EquipmentID, func(operationContext context.Context) error {
		if manager.config.ProtectedEquipment != nil {
			protected, err := manager.config.ProtectedEquipment()
			if err != nil {
				return err
			}
			for _, id := range protected {
				if id == fact.EquipmentID {
					return nil
				}
			}
		}
		target := Target{EquipmentID: fact.EquipmentID, CardID: fact.SIM.ICCID, AttachmentID: fact.AttachmentID, SIMSessionGeneration: fact.SIM.SessionGeneration}
		if err := manager.requireFresh(operationContext, target); err != nil {
			return err
		}
		manager.mu.RLock()
		defer manager.mu.RUnlock()
		if manager.initialDefaults == nil || manager.initialDefaults.Authority != record.Defaults.Authority || manager.initialDefaults.Revision < record.Defaults.Revision {
			return nil
		}
		var err error
		policy, created, err = manager.config.Store.initializeDiscoveredPolicy(fact.EquipmentID, fact.SIM.ICCID, *record.Defaults)
		return err
	})
	return policy, created, err
}

// ObserveEquipment requires a complete successful inventory. protected also
// includes equipment with local mode/capture choices, even when disconnected.
// Existing policy records are protected automatically in this transaction.
// A failed/partial probe must not call this method with an empty replacement.
func (store *Store) ObserveEquipment(equipment, protected []string, observedAt time.Time) ([]Discovery, error) {
	return store.observeEquipment(equipment, protected, observedAt, nil)
}

func (store *Store) observeEquipment(equipment, protected []string, observedAt time.Time, defaults *InitialDefaults) ([]Discovery, error) {
	return store.observeEquipmentForEnrollment(equipment, protected, observedAt, defaults, false)
}

func (store *Store) observeEquipmentForEnrollment(equipment, protected []string, observedAt time.Time, defaults *InitialDefaults, initialDefaults bool) ([]Discovery, error) {
	records, _, err := store.observeEquipmentForEnrollmentWithRev(equipment, protected, observedAt, defaults, initialDefaults)
	return records, err
}

func (store *Store) observeEquipmentForEnrollmentWithRev(equipment, protected []string, observedAt time.Time, defaults *InitialDefaults, initialDefaults bool) ([]Discovery, uint64, error) {
	if defaults != nil {
		if err := defaults.Validate(); err != nil {
			return nil, 0, err
		}
	}
	if observedAt.IsZero() {
		return nil, 0, errors.New("equipment observation time is required")
	}
	validID := func(id string) bool {
		return len(id) >= 14 && len(id) <= 16 && strings.IndexFunc(id, func(r rune) bool { return r < '0' || r > '9' }) < 0
	}
	current, protect := map[string]bool{}, map[string]bool{}
	for _, id := range equipment {
		if !validID(id) {
			return nil, 0, errors.New("invalid discovered equipment identity")
		}
		current[id] = true
	}
	for _, id := range protected {
		if !validID(id) {
			return nil, 0, errors.New("invalid protected equipment identity")
		}
		protect[id] = true
	}
	var result []Discovery
	var observedRev uint64
	needsUpdate := false
	store.mu.RLock()
	viewErr := store.db.View(func(tx *bolt.Tx) error {
		records, updates, createBucket, writeBaseline, err := planEquipmentDiscovery(
			tx, current, protect, observedAt, defaults, initialDefaults)
		if err != nil {
			return err
		}
		if createBucket || writeBaseline || len(updates) != 0 {
			needsUpdate = true
			return nil
		}
		result = records
		return nil
	})
	if viewErr == nil && !needsUpdate {
		observedRev = store.mutationRev
	}
	hook := store.afterObserve
	store.mu.RUnlock()
	if viewErr != nil {
		return nil, 0, viewErr
	}
	if needsUpdate {
		store.mu.Lock()
		mutated := false
		wroteBaseline := false
		err := store.db.Update(func(tx *bolt.Tx) error {
			records, updates, createBucket, writeBaseline, err := planEquipmentDiscovery(
				tx, current, protect, observedAt, defaults, initialDefaults)
			if err != nil {
				return err
			}
			result = records
			if !createBucket && !writeBaseline && len(updates) == 0 {
				return errNoPolicyStoreMutation
			}
			bucket, err := tx.CreateBucketIfNotExists(discoveryBucket)
			if err != nil {
				return err
			}
			keys := make([]string, 0, len(updates))
			for id := range updates {
				keys = append(keys, id)
			}
			sort.Strings(keys)
			for _, id := range keys {
				if err := bucket.Put([]byte(id), updates[id]); err != nil {
					return err
				}
			}
			if writeBaseline {
				if err := tx.Bucket(bucketMeta).Put(discoveryBaselineKey, []byte{1}); err != nil {
					return err
				}
				wroteBaseline = true
			}
			mutated = true
			return nil
		})
		if mutated {
			store.mutationRev++
		}
		if err == nil && wroteBaseline {
			store.baselineKnown = true
			store.baselineReady = true
		} else if err != nil && !errors.Is(err, errNoPolicyStoreMutation) {
			store.baselineKnown = false
			store.mu.Unlock()
			return nil, 0, err
		}
		observedRev = store.mutationRev
		hook = store.afterObserve
		store.mu.Unlock()
	}
	sort.Slice(result, func(i, j int) bool { return result[i].EquipmentID < result[j].EquipmentID })
	if hook != nil {
		hook()
	}
	return result, observedRev, nil
}

func planEquipmentDiscovery(tx *bolt.Tx, current, baseProtect map[string]bool, observedAt time.Time,
	defaults *InitialDefaults, initialDefaults bool) ([]Discovery, map[string][]byte, bool, bool, error) {
	bucket := tx.Bucket(discoveryBucket)
	createBucket := bucket == nil
	meta := tx.Bucket(bucketMeta)
	marker := meta.Get(discoveryBaselineKey)
	if marker != nil && !bytes.Equal(marker, []byte{1}) {
		return nil, nil, false, false, errors.New("stored equipment discovery baseline is invalid")
	}
	baseline := marker == nil
	protect := make(map[string]bool, len(baseProtect))
	for id, protected := range baseProtect {
		if protected {
			protect[id] = true
		}
	}
	if err := tx.Bucket(bucketPolicies).ForEach(func(_, value []byte) error {
		var policy Policy
		if json.Unmarshal(value, &policy) != nil || policy.normalizeAndValidate() != nil || policy.Revision == 0 {
			return errors.New("stored modem policy is invalid")
		}
		var discovery Discovery
		if bucket != nil {
			if payload := bucket.Get([]byte(policy.EquipmentID)); payload != nil {
				if json.Unmarshal(payload, &discovery) != nil || discovery.EquipmentID != policy.EquipmentID || discovery.FirstSeen.IsZero() {
					return errors.New("stored equipment discovery is invalid")
				}
			}
		}
		if !initializedPolicy(discovery, policy) {
			protect[policy.EquipmentID] = true
		}
		return nil
	}); err != nil {
		return nil, nil, false, false, err
	}
	all := make(map[string]bool, len(current)+len(protect))
	for id := range current {
		all[id] = true
	}
	for id := range protect {
		all[id] = true
	}
	var result []Discovery
	var updates map[string][]byte
	for id := range all {
		record := Discovery{
			EquipmentID:         id,
			FirstSeen:           observedAt.UTC(),
			Baseline:            (baseline && !initialDefaults) || protect[id],
			ExplicitlyProtected: protect[id],
		}
		if !record.Baseline && defaults != nil {
			value := *defaults
			record.Defaults = &value
		}
		var previous []byte
		if bucket != nil {
			previous = bucket.Get([]byte(id))
		}
		if previous != nil {
			record = Discovery{}
			if json.Unmarshal(previous, &record) != nil || record.EquipmentID != id || record.FirstSeen.IsZero() {
				return nil, nil, false, false, errors.New("stored equipment discovery is invalid")
			}
			if record.Defaults != nil && record.Defaults.Validate() != nil {
				return nil, nil, false, false, errors.New("stored initial device defaults are invalid")
			}
			// Explicit user policy always outranks potential enrollment.
			if protect[id] {
				record.Baseline = true
				record.ExplicitlyProtected = true
			}
		}
		payload, err := json.Marshal(record)
		if err != nil {
			return nil, nil, false, false, err
		}
		if !bytes.Equal(previous, payload) {
			if updates == nil {
				updates = make(map[string][]byte)
			}
			updates[id] = payload
		}
		if current[id] {
			result = append(result, record)
		}
	}
	return result, updates, createBucket, baseline, nil
}
