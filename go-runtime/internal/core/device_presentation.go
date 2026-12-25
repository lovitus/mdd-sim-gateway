package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltsnapshot"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/events"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/linecatalog"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	bolt "go.etcd.io/bbolt"
)

var devicePresentationBucket = []byte("device-presentation-v1")
var ErrDevicePresentationChanged = errors.New("device presentation changed or device is online")

// DevicePresentation durably tracks standardized 4-state resource lifecycles
// (active / migrated / offline / confirmed_removed) for canonical Modems,
// Cards (ICCID), eUICC chips (EID), and Agents inside device-presentation.db.
// Ordinary USB readers without verified unique serials are ephemeral live slots
// and are never persisted offline. Records are observations and visibility
// state only, never routing or desired state.
type DevicePresentation struct {
	db           *bolt.DB
	mu           sync.RWMutex
	records      map[string]devicePresentationRecord // canonical modems only
	cards        map[string]CardLifecycleRecord
	euiccs       map[string]EUICCLifecycleRecord
	agents       map[string]AgentLifecycleRecord
	cardDigests  map[string]string
	euiccDigests map[string]string
	liveAgents   map[string]time.Time
	rev          atomic.Uint64
}

type devicePresentationRecord struct {
	Device             DeviceProjection `json:"device"`
	Version            string           `json:"version"`
	SeenAt             time.Time        `json:"seen_at"`
	Live               bool             `json:"live"`
	Hidden             bool             `json:"hidden"`
	PreviousAgentID    string           `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time       `json:"migrated_at,omitempty"`
	MigrationAcked     bool             `json:"migration_acked,omitempty"`
	ConfirmedRemoved   bool             `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time       `json:"confirmed_removed_at,omitempty"`
}

func OpenDevicePresentation(path string) (*DevicePresentation, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("device presentation path must be absolute")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(path, 0o600); err != nil {
		_ = db.Close()
		return nil, err
	}
	records := make(map[string]devicePresentationRecord)
	cards := make(map[string]CardLifecycleRecord)
	euiccs := make(map[string]EUICCLifecycleRecord)
	agents := make(map[string]AgentLifecycleRecord)

	if err = db.Update(func(tx *bolt.Tx) error {
		if err := migrateDevicePresentationV2Tx(tx); err != nil {
			return err
		}
		bucket, err := tx.CreateBucketIfNotExists(devicePresentationBucket)
		if err != nil {
			return err
		}
		if err := bucket.ForEach(func(key, value []byte) error {
			var record devicePresentationRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return err
			}
			if record.Device.ID != string(key) || record.Version == "" {
				return errors.New("invalid stored device presentation")
			}
			records[string(key)] = cloneDevicePresentationRecord(record)
			return nil
		}); err != nil {
			return err
		}
		cardBucket, err := tx.CreateBucketIfNotExists(cardLifecycleBucket)
		if err != nil {
			return err
		}
		if err := cardBucket.ForEach(func(key, value []byte) error {
			var record CardLifecycleRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return err
			}
			cards[string(key)] = cloneCardLifecycleRecord(record)
			return nil
		}); err != nil {
			return err
		}
		euiccBucket, err := tx.CreateBucketIfNotExists(euiccLifecycleBucket)
		if err != nil {
			return err
		}
		if err := euiccBucket.ForEach(func(key, value []byte) error {
			var record EUICCLifecycleRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return err
			}
			euiccs[string(key)] = cloneEUICCLifecycleRecord(record)
			return nil
		}); err != nil {
			return err
		}
		agentBucket, err := tx.CreateBucketIfNotExists(agentLifecycleBucket)
		if err != nil {
			return err
		}
		return agentBucket.ForEach(func(key, value []byte) error {
			var record AgentLifecycleRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return err
			}
			agents[string(key)] = cloneAgentLifecycleRecord(record)
			return nil
		})
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &DevicePresentation{
		db:           db,
		records:      records,
		cards:        cards,
		euiccs:       euiccs,
		agents:       agents,
		cardDigests:  make(map[string]string),
		euiccDigests: make(map[string]string),
		liveAgents:   make(map[string]time.Time),
	}, nil
}

func (store *DevicePresentation) Close() error            { return store.db.Close() }
func (store *DevicePresentation) Backup() ([]byte, error) { return boltsnapshot.Read(store.db) }
func (store *DevicePresentation) Revision() uint64        { return store.rev.Load() }

func (store *DevicePresentation) project(snapshot DeviceSnapshot) (DeviceSnapshot, error) {
	result, _, err := store.projectWithCatalog(snapshot, linecatalog.Snapshot{}, nil, nil, false)
	return result, err
}

type liveCardObservation struct {
	cardID      string
	agentID     string
	readerName  string
	usbPortPath string
	deviceKind  string
	equipmentID string
	eid         string
	sim         *agentlink.ReaderSIMFact
	seenAt      time.Time
	digest      string
}

type liveEUICCObservation struct {
	eid         string
	agentID     string
	readerName  string
	usbPortPath string
	slotID      string
	slotLabel   string
	cardID      string
	seenAt      time.Time
	euicc       agentlink.EUICCFact
	digest      string
}

func (store *DevicePresentation) projectWithCatalog(
	snapshot DeviceSnapshot,
	catalog linecatalog.Snapshot,
	lines []events.LineProjection,
	statuses []agentlink.ConnectionStatus,
	observeAgents bool,
) (DeviceSnapshot, uint64, error) {
	if observeAgents {
		store.ObserveAgents(snapshot.At, statuses)
	}

	type liveModemEntry struct {
		device  DeviceProjection
		version string
	}

	seenLiveIDs := make(map[string]struct{}, len(snapshot.Devices))
	liveModems := make(map[string]liveModemEntry)
	liveEphemeral := make([]DeviceProjection, 0, len(snapshot.Devices))
	liveCards := make(map[string]liveCardObservation)
	liveEUICCs := make(map[string]liveEUICCObservation)
	liveCardCounts := make(map[string]int)

	for _, device := range snapshot.Devices {
		if device.ID == "" || device.ObservedOnly {
			return DeviceSnapshot{}, 0, errors.New("invalid live device presentation")
		}
		if _, dup := seenLiveIDs[device.ID]; dup {
			return DeviceSnapshot{}, 0, errors.New("invalid live device presentation")
		}
		seenLiveIDs[device.ID] = struct{}{}

		seenAt := device.LastObservedAt
		if seenAt.IsZero() {
			seenAt = snapshot.At
		}

		if isCanonicalDurableModem(device) {
			payload, err := json.Marshal(device)
			if err != nil {
				return DeviceSnapshot{}, 0, err
			}
			hash := sha256.Sum256(payload)
			liveModems[device.ID] = liveModemEntry{
				device:  device,
				version: hex.EncodeToString(hash[:]),
			}
			if device.Modem != nil && device.Modem.SIM.ICCID != "" && device.Modem.SIM.State != "absent" {
				cid := device.Modem.SIM.ICCID
				liveCardCounts[cid]++
				equipID := canonicalModemEquipmentID(device)
				raw, _ := json.Marshal(struct {
					AgentID, Kind, EquipID string
				}{device.AgentID, "modem", equipID})
				sum := sha256.Sum256(raw)
				liveCards[cid] = liveCardObservation{
					cardID: cid, agentID: device.AgentID, deviceKind: "modem",
					equipmentID: equipID, seenAt: seenAt, digest: hex.EncodeToString(sum[:]),
				}
			}
		} else {
			liveEphemeral = append(liveEphemeral, cloneDeviceProjection(device))
			if device.Kind == "reader" && device.Reader != nil {
				r := device.Reader
				firstEID := ""
				for _, slot := range agentlink.ReaderEUICCs(*r) {
					if !isDigitsOnly(slot.EUICC.EID, 32, 32) {
						continue
					}
					if firstEID == "" {
						firstEID = slot.EUICC.EID
					}
					cloned := *cloneEUICCFact(&slot.EUICC)
					raw, _ := json.Marshal(struct {
						AgentID, ReaderName, USBPortPath, SlotID, SlotLabel, CardID string
						EUICC                                                       agentlink.EUICCFact
					}{device.AgentID, r.ReaderName, r.USBPortPath, slot.SlotID, slot.Label, r.CardID, cloned})
					sum := sha256.Sum256(raw)
					liveEUICCs[slot.EUICC.EID] = liveEUICCObservation{
						eid: slot.EUICC.EID, agentID: device.AgentID, readerName: r.ReaderName,
						usbPortPath: r.USBPortPath, slotID: slot.SlotID, slotLabel: slot.Label,
						cardID: r.CardID, seenAt: seenAt, euicc: cloned, digest: hex.EncodeToString(sum[:]),
					}
					for _, prof := range slot.EUICC.Profiles {
						if prof.State != agentlink.EUICCProfileEnabled || !isDigitsOnly(prof.ICCID, 1, 64) {
							continue
						}
						if r.CardPresent && prof.ICCID == r.CardID {
							continue
						}
						liveCardCounts[prof.ICCID]++
						rawProf, _ := json.Marshal(struct {
							AgentID, ReaderName, USBPortPath, EID string
						}{device.AgentID, r.ReaderName, r.USBPortPath, slot.EUICC.EID})
						sumProf := sha256.Sum256(rawProf)
						liveCards[prof.ICCID] = liveCardObservation{
							cardID: prof.ICCID, agentID: device.AgentID, readerName: r.ReaderName,
							usbPortPath: r.USBPortPath, deviceKind: "reader", eid: slot.EUICC.EID,
							seenAt: seenAt, digest: hex.EncodeToString(sumProf[:]),
						}
					}
				}
				if r.CardPresent && isDigitsOnly(r.CardID, 1, 64) {
					liveCardCounts[r.CardID]++
					simCopy := cloneReaderSIM(r.SIM)
					raw, _ := json.Marshal(struct {
						AgentID, ReaderName, USBPortPath, EID string
						SIM                                   *agentlink.ReaderSIMFact
					}{device.AgentID, r.ReaderName, r.USBPortPath, firstEID, simCopy})
					sum := sha256.Sum256(raw)
					liveCards[r.CardID] = liveCardObservation{
						cardID: r.CardID, agentID: device.AgentID, readerName: r.ReaderName,
						usbPortPath: r.USBPortPath, deviceKind: "reader", eid: firstEID,
						sim: simCopy, seenAt: seenAt, digest: hex.EncodeToString(sum[:]),
					}
				}
			}
		}
	}

	// Ambiguous duplicate live ICCIDs never overwrite durable card ownership until uniqueness returns.
	for cid, count := range liveCardCounts {
		if count > 1 {
			delete(liveCards, cid)
		}
	}

	needsWrite := func() bool {
		for id, entry := range liveModems {
			rec, ok := store.records[id]
			if !ok || rec.Version != entry.version || !rec.Live || rec.Hidden || rec.ConfirmedRemoved {
				return true
			}
		}
		for id, rec := range store.records {
			if rec.Live {
				if _, ok := liveModems[id]; !ok {
					return true
				}
			}
		}
		for cid, obs := range liveCards {
			rec, ok := store.cards[cid]
			if !ok || rec.ConfirmedRemoved || store.cardDigests[cid] != obs.digest {
				return true
			}
		}
		for eid, obs := range liveEUICCs {
			rec, ok := store.euiccs[eid]
			if !ok || rec.ConfirmedRemoved || store.euiccDigests[eid] != obs.digest {
				return true
			}
		}
		return false
	}

	store.mu.RLock()
	if !needsWrite() {
		result := buildStandardizedDeviceProjection(store.records, store.cards, store.euiccs, liveEphemeral, liveCardCounts, catalog, lines, snapshot)
		rev := store.rev.Load()
		store.mu.RUnlock()
		return result, rev, nil
	}
	store.mu.RUnlock()

	store.mu.Lock()
	defer store.mu.Unlock()
	if !needsWrite() {
		return buildStandardizedDeviceProjection(store.records, store.cards, store.euiccs, liveEphemeral, liveCardCounts, catalog, lines, snapshot), store.rev.Load(), nil
	}

	nextRecords := make(map[string]devicePresentationRecord, len(store.records)+len(liveModems))
	for id, rec := range store.records {
		nextRecords[id] = cloneDevicePresentationRecord(rec)
	}
	nextCards := make(map[string]CardLifecycleRecord, len(store.cards)+len(liveCards))
	for id, rec := range store.cards {
		nextCards[id] = cloneCardLifecycleRecord(rec)
	}
	nextEUICCs := make(map[string]EUICCLifecycleRecord, len(store.euiccs)+len(liveEUICCs))
	for id, rec := range store.euiccs {
		nextEUICCs[id] = cloneEUICCLifecycleRecord(rec)
	}

	err := store.db.Update(func(tx *bolt.Tx) error {
		devBucket := tx.Bucket(devicePresentationBucket)
		cardBucket := tx.Bucket(cardLifecycleBucket)
		euiccBucket := tx.Bucket(euiccLifecycleBucket)

		for id, entry := range liveModems {
			prior, ok := nextRecords[id]
			if ok && prior.Version == entry.version && prior.Live && !prior.Hidden && !prior.ConfirmedRemoved {
				continue
			}
			seenAt := entry.device.LastObservedAt
			if seenAt.IsZero() {
				seenAt = snapshot.At
			}
			prevAgent := ""
			var migratedAt *time.Time
			migrationAcked := false
			if ok {
				if prior.Device.AgentID != "" && entry.device.AgentID != "" && prior.Device.AgentID != entry.device.AgentID {
					prevAgent = prior.Device.AgentID
					t := seenAt
					migratedAt = &t
					migrationAcked = false
				} else {
					prevAgent = prior.PreviousAgentID
					migratedAt = cloneTimePtr(prior.MigratedAt)
					migrationAcked = prior.MigrationAcked
				}
			}
			record := devicePresentationRecord{
				Device:          cloneDeviceProjection(entry.device),
				Version:         entry.version,
				SeenAt:          seenAt,
				Live:            true,
				Hidden:          false,
				PreviousAgentID: prevAgent,
				MigratedAt:      migratedAt,
				MigrationAcked:  migrationAcked,
			}
			encoded, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if err := devBucket.Put([]byte(id), encoded); err != nil {
				return err
			}
			nextRecords[id] = record
		}
		for id, record := range nextRecords {
			if _, isLive := liveModems[id]; !isLive && record.Live {
				record.Live = false
				encoded, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if err := devBucket.Put([]byte(id), encoded); err != nil {
					return err
				}
				nextRecords[id] = record
			}
		}

		for cid, obs := range liveCards {
			rec, ok := nextCards[cid]
			if ok && !rec.ConfirmedRemoved && store.cardDigests[cid] == obs.digest {
				continue
			}
			if !ok {
				rec = CardLifecycleRecord{CardID: cid}
			}
			if rec.AgentID != "" && obs.agentID != "" && rec.AgentID != obs.agentID {
				rec.PreviousAgentID = rec.AgentID
				t := obs.seenAt
				rec.MigratedAt = &t
				rec.MigrationAcked = false
			}
			rec.AgentID = obs.agentID
			rec.LastSeenAt = obs.seenAt
			rec.LastReaderName = obs.readerName
			rec.LastUSBPortPath = obs.usbPortPath
			rec.LastDeviceKind = obs.deviceKind
			rec.LastEquipmentID = obs.equipmentID
			if obs.eid != "" {
				rec.LastEID = obs.eid
			}
			if obs.sim != nil {
				rec.LastSIM = cloneReaderSIM(obs.sim)
			}
			rec.ConfirmedRemoved = false
			rec.ConfirmedRemovedAt = nil
			encoded, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := cardBucket.Put([]byte(cid), encoded); err != nil {
				return err
			}
			nextCards[cid] = rec
		}

		for eid, obs := range liveEUICCs {
			rec, ok := nextEUICCs[eid]
			if ok && !rec.ConfirmedRemoved && store.euiccDigests[eid] == obs.digest {
				continue
			}
			if !ok {
				rec = EUICCLifecycleRecord{EID: eid}
			}
			if rec.AgentID != "" && obs.agentID != "" && rec.AgentID != obs.agentID {
				rec.PreviousAgentID = rec.AgentID
				t := obs.seenAt
				rec.MigratedAt = &t
				rec.MigrationAcked = false
			}
			rec.AgentID = obs.agentID
			rec.ReaderName = obs.readerName
			rec.USBPortPath = obs.usbPortPath
			rec.SlotID = obs.slotID
			rec.SlotLabel = obs.slotLabel
			rec.CardID = obs.cardID
			rec.LastSeenAt = obs.seenAt
			rec.ConfirmedRemoved = false
			rec.ConfirmedRemovedAt = nil
			rec.EUICC = *cloneEUICCFact(&obs.euicc)
			encoded, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := euiccBucket.Put([]byte(eid), encoded); err != nil {
				return err
			}
			nextEUICCs[eid] = rec
		}
		return nil
	})
	if err != nil {
		return DeviceSnapshot{}, 0, err
	}

	store.records = nextRecords
	store.cards = nextCards
	store.euiccs = nextEUICCs
	for cid, obs := range liveCards {
		store.cardDigests[cid] = obs.digest
	}
	for eid, obs := range liveEUICCs {
		store.euiccDigests[eid] = obs.digest
	}
	rev := store.rev.Add(1)
	return buildStandardizedDeviceProjection(store.records, store.cards, store.euiccs, liveEphemeral, liveCardCounts, catalog, lines, snapshot), rev, nil
}

func buildStandardizedDeviceProjection(
	records map[string]devicePresentationRecord,
	cards map[string]CardLifecycleRecord,
	euiccs map[string]EUICCLifecycleRecord,
	liveEphemeral []DeviceProjection,
	liveCardCounts map[string]int,
	catalog linecatalog.Snapshot,
	lines []events.LineProjection,
	snapshot DeviceSnapshot,
) DeviceSnapshot {
	result := snapshot
	result.Devices = make([]DeviceProjection, 0, len(records)+len(liveEphemeral)+len(catalog.Lines))
	representedOfflineCards := make(map[string]struct{})
	hiddenModemCards := make(map[string]struct{})

	// 1. Canonical modems (live active/migrated + non-removed offline).
	for _, record := range records {
		if record.Hidden || record.ConfirmedRemoved {
			// If a hidden/confirmed-removed offline modem still owns its last-seen SIM
			// (the SIM was not relocated elsewhere), suppress synthesizing a separate
			// detached-card entry for that SIM until the SIM is observed elsewhere.
			if !record.Live && record.Device.Modem != nil && record.Device.Modem.SIM.ICCID != "" {
				cid := record.Device.Modem.SIM.ICCID
				equipID := canonicalModemEquipmentID(record.Device)
				if cardRec, ok := cards[cid]; !ok || (cardRec.LastDeviceKind == "modem" &&
					(cardRec.LastEquipmentID == "" || cardRec.LastEquipmentID == equipID) &&
					!cardRec.LastSeenAt.After(record.SeenAt)) {
					representedOfflineCards[cid] = struct{}{}
					hiddenModemCards[cid] = struct{}{}
				}
			}
			continue
		}
		device := cloneDeviceProjection(record.Device)
		device.ObservationVersion = record.Version
		device.LastObservedAt = record.SeenAt
		device.PreviousAgentID = record.PreviousAgentID
		device.MigratedAt = cloneTimePtr(record.MigratedAt)
		if record.Live {
			device.PresenceState = presenceStateForLive(record.PreviousAgentID, record.MigrationAcked)
		} else {
			device.ObservedOnly = true
			device.PresenceState = PresenceOffline
			device.Condition = "offline"
			device.Code = "last_observed_device_offline"
			device.ProcessGeneration = ""
			for i := range device.Endpoints {
				device.Endpoints[i].OperationCandidate = false
			}
			// Cross-resource SIM relocation guard: if this offline modem's last SIM
			// is currently live elsewhere or was observed more recently on another
			// device, strip the stale SIM association so the ICCID never ghosts twice.
			if device.Modem != nil && device.Modem.SIM.ICCID != "" {
				cid := device.Modem.SIM.ICCID
				relocated := liveCardCounts[cid] > 0
				if !relocated {
					if cardRec, ok := cards[cid]; ok {
						if cardRec.LastDeviceKind != "modem" ||
							(cardRec.LastEquipmentID != "" && cardRec.LastEquipmentID != canonicalModemEquipmentID(device)) ||
							cardRec.LastSeenAt.After(record.SeenAt) {
							relocated = true
						}
					}
				}
				if relocated {
					device.Modem.SIM = agentlink.ModemSIMFact{State: "unknown"}
					device.Endpoints = []EndpointProjection{}
					device.Code = "modem_offline_card_relocated"
				} else {
					representedOfflineCards[cid] = struct{}{}
				}
			}
		}
		result.Devices = append(result.Devices, device)
	}

	// 2. Live ephemeral reader slots & live conflict/diagnostic projections.
	for _, dev := range liveEphemeral {
		device := cloneDeviceProjection(dev)
		device.ObservationVersion = offlineDeviceHash(device)
		if device.LastObservedAt.IsZero() {
			device.LastObservedAt = snapshot.At
		}
		device.PresenceState = PresenceActive
		if device.Kind == "reader" && device.Reader != nil {
			r := device.Reader
			if r.CardPresent && r.CardID != "" {
				if cardRec, ok := cards[r.CardID]; ok && cardRec.PreviousAgentID != "" && !cardRec.MigrationAcked {
					device.PresenceState = PresenceMigrated
					device.PreviousAgentID = cardRec.PreviousAgentID
					device.MigratedAt = cloneTimePtr(cardRec.MigratedAt)
				}
			}
			if device.PresenceState != PresenceMigrated {
				for _, slot := range agentlink.ReaderEUICCs(*r) {
					if eRec, ok := euiccs[slot.EUICC.EID]; ok && eRec.PreviousAgentID != "" && !eRec.MigrationAcked {
						device.PresenceState = PresenceMigrated
						device.PreviousAgentID = eRec.PreviousAgentID
						device.MigratedAt = cloneTimePtr(eRec.MigratedAt)
						break
					}
				}
			}
		}
		result.Devices = append(result.Devices, device)
	}

	// 3. Disjoint 1-per-ICCID offline projections for configured lines that are
	//    neither live on any Agent nor held by a visible offline modem, and not
	//    marked confirmed_removed. This guarantees 0 empty offline reader shells
	//    and 0 duplicate offline cards across hosts while retaining offline
	//    Stop VoWiFi intent control and Confirm Removal actions.
	projectionByLine := make(map[string]events.LineProjection, len(lines))
	for _, line := range lines {
		projectionByLine[line.LineID] = line
	}
	emittedOfflineCard := make(map[string]struct{})
	for _, line := range catalog.Lines {
		if line.Deleted || !isDigitsOnly(line.CardID, 1, 64) {
			continue
		}
		cid := line.CardID
		if liveCardCounts[cid] > 0 {
			continue
		}
		if _, onOfflineModem := representedOfflineCards[cid]; onOfflineModem {
			continue
		}
		if _, dup := emittedOfflineCard[cid]; dup {
			continue
		}
		cardRec := cards[cid]
		if cardRec.ConfirmedRemoved {
			continue
		}
		emittedOfflineCard[cid] = struct{}{}

		devID := deviceID("card", "", cid)
		readerName := strings.TrimSpace(cardRec.LastReaderName)
		if readerName == "" {
			readerName = "Detached SIM"
		}
		offlineCard := DeviceProjection{
			ObservedOnly:    true,
			LastObservedAt:  cardRec.LastSeenAt,
			ID:              devID,
			Kind:            "reader",
			Mode:            "remote_card",
			AgentID:         cardRec.AgentID,
			PreviousAgentID: cardRec.PreviousAgentID,
			MigratedAt:      cloneTimePtr(cardRec.MigratedAt),
			PresenceState:   PresenceOffline,
			Condition:       "offline",
			Code:            "last_observed_device_offline",
			Reader: &agentlink.ReaderFact{
				ReaderName:    readerName,
				USBPortPath:   cardRec.LastUSBPortPath,
				CardPresent:   true,
				CardID:        cid,
				IdentityState: agentlink.CardIdentified,
				SIM:           cloneReaderSIM(cardRec.LastSIM),
			},
			Endpoints: []EndpointProjection{{
				ID:                 endpointID(devID, "direct", cid),
				Kind:               "direct",
				CardIDs:            []string{cid},
				Association:        "exact",
				Code:               "line_exact",
				OperationCandidate: false,
				Line:               projectDeviceLine(line, projectionByLine),
			}},
		}
		offlineCard.ObservationVersion = offlineDeviceHash(offlineCard)
		result.Devices = append(result.Devices, offlineCard)
	}

	removedSet := make(map[string]struct{})
	for cid, rec := range cards {
		if rec.ConfirmedRemoved && liveCardCounts[cid] == 0 {
			removedSet[cid] = struct{}{}
		}
	}
	for cid := range hiddenModemCards {
		if liveCardCounts[cid] == 0 {
			removedSet[cid] = struct{}{}
		}
	}
	removedCards := make([]string, 0, len(removedSet))
	for cid := range removedSet {
		removedCards = append(removedCards, cid)
	}
	sort.Strings(removedCards)
	result.ConfirmedRemovedCards = removedCards

	sort.Slice(result.Devices, func(i, j int) bool { return result.Devices[i].ID < result.Devices[j].ID })
	return result
}

func (store *DevicePresentation) hide(id, version string) error {
	store.mu.Lock()
	defer store.mu.Unlock()

	// Canonical offline modem hide -> marks ConfirmedRemoved = true with CAS check.
	if rec, ok := store.records[id]; ok {
		if rec.Live || rec.Version != version {
			return ErrDevicePresentationChanged
		}
		now := time.Now().UTC()
		updated := cloneDevicePresentationRecord(rec)
		updated.Hidden = true
		updated.ConfirmedRemoved = true
		updated.ConfirmedRemovedAt = &now
		if err := store.db.Update(func(tx *bolt.Tx) error {
			bucket := tx.Bucket(devicePresentationBucket)
			payload := bucket.Get([]byte(id))
			if payload == nil {
				return ErrDevicePresentationChanged
			}
			var current devicePresentationRecord
			if err := json.Unmarshal(payload, &current); err != nil {
				return err
			}
			if current.Live || current.Version != version {
				return ErrDevicePresentationChanged
			}
			next, err := json.Marshal(updated)
			if err != nil {
				return err
			}
			if bytes.Equal(payload, next) {
				return nil
			}
			return bucket.Put([]byte(id), next)
		}); err != nil {
			return err
		}
		store.records[id] = updated
		store.rev.Add(1)
		return nil
	}

	// Offline deduplicated card projection ("card-<hash>") hide -> marks card ConfirmedRemoved.
	if strings.HasPrefix(id, "card-") {
		for cid, rec := range store.cards {
			if deviceID("card", "", cid) != id {
				continue
			}
			now := time.Now().UTC()
			updated := cloneCardLifecycleRecord(rec)
			updated.ConfirmedRemoved = true
			updated.ConfirmedRemovedAt = &now
			if err := store.db.Update(func(tx *bolt.Tx) error {
				encoded, err := json.Marshal(updated)
				if err != nil {
					return err
				}
				return tx.Bucket(cardLifecycleBucket).Put([]byte(cid), encoded)
			}); err != nil {
				return err
			}
			store.cards[cid] = updated
			store.rev.Add(1)
			return nil
		}
	}
	return ErrDevicePresentationChanged
}

func cloneDevicePresentationRecord(record devicePresentationRecord) devicePresentationRecord {
	record.Device = cloneDeviceProjection(record.Device)
	record.MigratedAt = cloneTimePtr(record.MigratedAt)
	record.ConfirmedRemovedAt = cloneTimePtr(record.ConfirmedRemovedAt)
	return record
}

func cloneDeviceProjections(devices []DeviceProjection) []DeviceProjection {
	if devices == nil {
		return nil
	}
	cloned := make([]DeviceProjection, len(devices))
	for i := range devices {
		cloned[i] = cloneDeviceProjection(devices[i])
	}
	return cloned
}

func cloneDeviceProjection(device DeviceProjection) DeviceProjection {
	device.MigratedAt = cloneTimePtr(device.MigratedAt)
	if device.Reader != nil {
		readerCopy := *device.Reader
		if readerCopy.SIM != nil {
			simCopy := *readerCopy.SIM
			readerCopy.SIM = &simCopy
		}
		if readerCopy.EUICC != nil {
			readerCopy.EUICC = cloneEUICCFact(readerCopy.EUICC)
		}
		if readerCopy.SecureElements != nil {
			slots := make([]agentlink.EUICCSlotFact, len(readerCopy.SecureElements))
			for i := range readerCopy.SecureElements {
				slots[i] = readerCopy.SecureElements[i]
				if euicc := cloneEUICCFact(&slots[i].EUICC); euicc != nil {
					slots[i].EUICC = *euicc
				}
			}
			readerCopy.SecureElements = slots
		}
		device.Reader = &readerCopy
	}
	if device.Modem != nil {
		device.Modem = cloneModemFact(device.Modem)
	}
	if device.Raw != nil {
		rawCopy := *device.Raw
		if rawCopy.Binding != nil {
			bindingCopy := *rawCopy.Binding
			rawCopy.Binding = &bindingCopy
		}
		if rawCopy.Capture != nil {
			captureCopy := *rawCopy.Capture
			rawCopy.Capture = &captureCopy
		}
		if rawCopy.SourceSessions != nil {
			rawCopy.SourceSessions = append([]agentlink.RawUSBSessionFact(nil), rawCopy.SourceSessions...)
		}
		if rawCopy.ImporterSessions != nil {
			rawCopy.ImporterSessions = append([]agentlink.RawUSBSessionFact(nil), rawCopy.ImporterSessions...)
		}
		if rawCopy.ImportedModem != nil {
			rawCopy.ImportedModem = cloneModemFact(rawCopy.ImportedModem)
		}
		device.Raw = &rawCopy
	}
	if device.Endpoints != nil {
		endpoints := make([]EndpointProjection, len(device.Endpoints))
		for i := range device.Endpoints {
			ep := device.Endpoints[i]
			if ep.CardIDs != nil {
				ep.CardIDs = append([]string(nil), ep.CardIDs...)
			}
			if ep.Line != nil {
				lineCopy := *ep.Line
				if lineCopy.Operations != nil {
					ops := make(map[string]OperationAvailability, len(lineCopy.Operations))
					for k, op := range lineCopy.Operations {
						if op.Blocked != nil {
							op.Blocked = append([]state.Layer(nil), op.Blocked...)
						}
						ops[k] = op
					}
					lineCopy.Operations = ops
				}
				ep.Line = &lineCopy
			}
			endpoints[i] = ep
		}
		device.Endpoints = endpoints
	}
	return device
}

func cloneEUICCFact(src *agentlink.EUICCFact) *agentlink.EUICCFact {
	if src == nil {
		return nil
	}
	dst := *src
	if src.Info != nil {
		infoCopy := *src.Info
		dst.Info = &infoCopy
	}
	if src.Download != nil {
		downloadCopy := *src.Download
		if downloadCopy.Job.Metadata != nil {
			metaCopy := *downloadCopy.Job.Metadata
			downloadCopy.Job.Metadata = &metaCopy
		}
		dst.Download = &downloadCopy
	}
	if src.Profiles != nil {
		dst.Profiles = append([]agentlink.EUICCProfileFact(nil), src.Profiles...)
	}
	return &dst
}

func cloneModemFact(src *agentlink.ModemFact) *agentlink.ModemFact {
	if src == nil {
		return nil
	}
	dst := *src
	if src.SIM.MSISDNs != nil {
		dst.SIM.MSISDNs = append([]string(nil), src.SIM.MSISDNs...)
	}
	if src.Network.SignalPercent != nil {
		sig := *src.Network.SignalPercent
		dst.Network.SignalPercent = &sig
	}
	if src.Policy != nil {
		policyCopy := *src.Policy
		if policyCopy.Enrollment != nil {
			enrollCopy := *policyCopy.Enrollment
			policyCopy.Enrollment = &enrollCopy
		}
		if policyCopy.DataLease != nil {
			leaseCopy := *policyCopy.DataLease
			policyCopy.DataLease = &leaseCopy
		}
		dst.Policy = &policyCopy
	}
	return &dst
}

func (s *Server) hideDevice(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if s.devicePresentation == nil {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_presentation_unavailable"})
		return
	}
	var input struct {
		ExpectedObservation string `json:"expected_observation"`
	}
	if request.URL.RawQuery != "" || httpx.DecodeStrictJSON(response, request, 1024, &input) != nil || len(input.ExpectedObservation) != 64 {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_device_hide_request"})
		return
	}
	if _, err := s.currentDevices(); err != nil {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_projection_unavailable"})
		return
	}
	if err := s.devicePresentation.hide(request.PathValue("deviceID"), input.ExpectedObservation); err != nil {
		code, status := "device_presentation_write_failed", http.StatusInternalServerError
		if errors.Is(err, ErrDevicePresentationChanged) {
			code, status = "device_not_offline_or_changed", http.StatusConflict
		}
		writeJSON(response, status, map[string]string{"code": code})
		return
	}
	writeJSON(response, http.StatusOK, map[string]any{"hidden": true, "data_preserved": true, "reappears_on_heartbeat": true})
}
