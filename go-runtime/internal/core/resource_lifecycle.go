package core

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/euiccprofiles"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/httpx"
	bolt "go.etcd.io/bbolt"
)

const (
	PresenceActive           = "active"
	PresenceMigrated         = "migrated"
	PresenceOffline          = "offline"
	PresenceConfirmedRemoved = "confirmed_removed"

	presentationSchemaVersionV2 = "2"
	deviceTopologyFutureSkew    = 5 * time.Second
)

func isTopologyFresh(status agentlink.ConnectionStatus, now time.Time) bool {
	if status.Topology == nil || status.LastReport.IsZero() {
		return false
	}
	age := now.Sub(status.LastReport)
	return age >= -deviceTopologyFutureSkew && age <= deviceTopologyTTL
}

func isAgentConnectionFresh(status agentlink.ConnectionStatus, now time.Time) bool {
	if isTopologyFresh(status, now) {
		return true
	}
	if status.LastSeen.IsZero() {
		return false
	}
	age := now.Sub(status.LastSeen)
	return age >= -deviceTopologyFutureSkew && age <= deviceTopologyTTL
}

// applyFleetUSBSerialVerification derives USBSerialVerified across the entire
// fleet on fresh topologies so /v1/agents, /v1/agents/{id}, /v1/devices, and
// BrowserSnapshot never expose conflicting verification claims.
func applyFleetUSBSerialVerification(now time.Time, statuses []agentlink.ConnectionStatus) []agentlink.ConnectionStatus {
	if len(statuses) == 0 {
		return statuses
	}
	counts := make(map[string]int)
	for _, st := range statuses {
		if !isTopologyFresh(st, now) {
			continue
		}
		for _, r := range st.Topology.Readers {
			if r.USBSerial != "" && agentlink.IsPlausibleHardwareUSBSerial(r.USBSerial) {
				key := strings.ToLower(r.USBVendorProduct) + "\x00" + r.USBSerial
				counts[key]++
			}
		}
	}
	out := make([]agentlink.ConnectionStatus, len(statuses))
	for i, st := range statuses {
		if st.Topology != nil && len(st.Topology.Readers) > 0 {
			topoCopy := *st.Topology
			readersCopy := make([]agentlink.ReaderFact, len(st.Topology.Readers))
			fresh := isTopologyFresh(st, now)
			for j, r := range st.Topology.Readers {
				if fresh && r.USBSerial != "" && agentlink.IsPlausibleHardwareUSBSerial(r.USBSerial) {
					key := strings.ToLower(r.USBVendorProduct) + "\x00" + r.USBSerial
					r.USBSerialVerified = counts[key] == 1
				} else {
					r.USBSerialVerified = false
				}
				readersCopy[j] = r
			}
			topoCopy.Readers = readersCopy
			st.Topology = &topoCopy
		}
		out[i] = st
	}
	return out
}

var (
	presentationMetaBucket = []byte("presentation-meta-v1")
	cardLifecycleBucket    = []byte("card-lifecycle-v1")
	euiccLifecycleBucket   = []byte("euicc-lifecycle-v1")
	agentLifecycleBucket   = []byte("agent-lifecycle-v1")

	ErrResourceOnline              = errors.New("resource is currently online")
	ErrResourceBusy                = errors.New("resource has an active operation")
	ErrResourceNotFound            = errors.New("resource lifecycle record not found")
	ErrInvalidLifecycleInput       = errors.New("invalid resource lifecycle request")
	ErrCatalogUnavailable          = errors.New("line catalog unavailable")
	ErrDeviceProjectionUnavailable = errors.New("device projection unavailable")
)

type CardLifecycleRecord struct {
	CardID             string                   `json:"card_id"`
	AgentID            string                   `json:"agent_id,omitempty"`
	PreviousAgentID    string                   `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time               `json:"migrated_at,omitempty"`
	MigrationAcked     bool                     `json:"migration_acked,omitempty"`
	LastSeenAt         time.Time                `json:"last_seen_at,omitempty"`
	LastReaderName     string                   `json:"last_reader_name,omitempty"`
	LastUSBPortPath    string                   `json:"last_usb_port_path,omitempty"`
	LastDeviceKind     string                   `json:"last_device_kind,omitempty"`
	LastEquipmentID    string                   `json:"last_equipment_id,omitempty"`
	LastEID            string                   `json:"last_eid,omitempty"`
	LastSIM            *agentlink.ReaderSIMFact `json:"last_sim,omitempty"`
	ConfirmedRemoved   bool                     `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time               `json:"confirmed_removed_at,omitempty"`
}

type EUICCLifecycleRecord struct {
	EID                string              `json:"eid"`
	Label              string              `json:"label,omitempty"`
	AgentID            string              `json:"agent_id,omitempty"`
	PreviousAgentID    string              `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time          `json:"migrated_at,omitempty"`
	MigrationAcked     bool                `json:"migration_acked,omitempty"`
	ReaderName         string              `json:"reader_name,omitempty"`
	USBPortPath        string              `json:"usb_port_path,omitempty"`
	SlotID             string              `json:"slot_id,omitempty"`
	SlotLabel          string              `json:"slot_label,omitempty"`
	CardID             string              `json:"card_id,omitempty"`
	LastSeenAt         time.Time           `json:"last_seen_at,omitempty"`
	ConfirmedRemoved   bool                `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time          `json:"confirmed_removed_at,omitempty"`
	EUICC              agentlink.EUICCFact `json:"euicc"`
}

type AgentLifecycleRecord struct {
	AgentID               string                   `json:"agent_id"`
	LastSeenAt            time.Time                `json:"last_seen_at,omitempty"`
	LastProcessGeneration string                   `json:"last_process_generation,omitempty"`
	LastHost              *agentlink.AgentHostFact `json:"last_host,omitempty"`
	ConfirmedRemoved      bool                     `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt    *time.Time               `json:"confirmed_removed_at,omitempty"`
}

type HistoricalAgentView struct {
	AgentID            string                   `json:"agent_id"`
	Label              string                   `json:"label,omitempty"`
	Region             string                   `json:"region,omitempty"`
	Notes              string                   `json:"notes,omitempty"`
	PresenceState      string                   `json:"presence_state"`
	LastSeenAt         time.Time                `json:"last_seen_at,omitempty"`
	Meta               *agentlink.AgentHostFact `json:"meta,omitempty"`
	ConfirmedRemoved   bool                     `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time               `json:"confirmed_removed_at,omitempty"`
}

type ResourceLifecycleCardView struct {
	CardID             string     `json:"card_id"`
	LineID             string     `json:"line_id,omitempty"`
	LineName           string     `json:"line_name,omitempty"`
	MSISDN             string     `json:"msisdn,omitempty"`
	PresenceState      string     `json:"presence_state"`
	AgentID            string     `json:"agent_id,omitempty"`
	PreviousAgentID    string     `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time `json:"migrated_at,omitempty"`
	LastSeenAt         time.Time  `json:"last_seen_at,omitempty"`
	LastReaderName     string     `json:"last_reader_name,omitempty"`
	LastUSBPortPath    string     `json:"last_usb_port_path,omitempty"`
	LastDeviceKind     string     `json:"last_device_kind,omitempty"`
	LastEquipmentID    string     `json:"last_equipment_id,omitempty"`
	ConfirmedRemoved   bool       `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time `json:"confirmed_removed_at,omitempty"`
}

type ResourceLifecycleEUICCView struct {
	EID                string     `json:"eid"`
	Label              string     `json:"label,omitempty"`
	PresenceState      string     `json:"presence_state"`
	AgentID            string     `json:"agent_id,omitempty"`
	PreviousAgentID    string     `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time `json:"migrated_at,omitempty"`
	LastSeenAt         time.Time  `json:"last_seen_at,omitempty"`
	ReaderName         string     `json:"reader_name,omitempty"`
	USBPortPath        string     `json:"usb_port_path,omitempty"`
	CardID             string     `json:"card_id,omitempty"`
	ProfileCount       int        `json:"profile_count"`
	ConfirmedRemoved   bool       `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time `json:"confirmed_removed_at,omitempty"`
}

type ResourceLifecycleModemView struct {
	DeviceID           string     `json:"device_id"`
	EquipmentID        string     `json:"equipment_id"`
	Model              string     `json:"model,omitempty"`
	Manufacturer       string     `json:"manufacturer,omitempty"`
	Mode               string     `json:"mode,omitempty"`
	PresenceState      string     `json:"presence_state"`
	AgentID            string     `json:"agent_id,omitempty"`
	PreviousAgentID    string     `json:"previous_agent_id,omitempty"`
	MigratedAt         *time.Time `json:"migrated_at,omitempty"`
	LastSeenAt         time.Time  `json:"last_seen_at,omitempty"`
	ConfirmedRemoved   bool       `json:"confirmed_removed,omitempty"`
	ConfirmedRemovedAt *time.Time `json:"confirmed_removed_at,omitempty"`
}

type ResourceLifecycleSnapshot struct {
	At     time.Time                    `json:"at"`
	Cards  []ResourceLifecycleCardView  `json:"cards"`
	EUICCs []ResourceLifecycleEUICCView `json:"euiccs"`
	Modems []ResourceLifecycleModemView `json:"modems"`
	Agents []HistoricalAgentView        `json:"agents"`
}

func cloneTimePtr(src *time.Time) *time.Time {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func cloneReaderSIM(src *agentlink.ReaderSIMFact) *agentlink.ReaderSIMFact {
	if src == nil {
		return nil
	}
	v := *src
	return &v
}

func cloneAgentHostFact(src *agentlink.AgentHostFact) *agentlink.AgentHostFact {
	if src == nil {
		return nil
	}
	v := *src
	if src.Addresses != nil {
		v.Addresses = append([]string(nil), src.Addresses...)
	}
	return &v
}

func cloneCardLifecycleRecord(src CardLifecycleRecord) CardLifecycleRecord {
	src.MigratedAt = cloneTimePtr(src.MigratedAt)
	src.ConfirmedRemovedAt = cloneTimePtr(src.ConfirmedRemovedAt)
	src.LastSIM = cloneReaderSIM(src.LastSIM)
	return src
}

func cloneEUICCLifecycleRecord(src EUICCLifecycleRecord) EUICCLifecycleRecord {
	src.MigratedAt = cloneTimePtr(src.MigratedAt)
	src.ConfirmedRemovedAt = cloneTimePtr(src.ConfirmedRemovedAt)
	if cloned := cloneEUICCFact(&src.EUICC); cloned != nil {
		src.EUICC = *cloned
	}
	return src
}

func cloneAgentLifecycleRecord(src AgentLifecycleRecord) AgentLifecycleRecord {
	src.ConfirmedRemovedAt = cloneTimePtr(src.ConfirmedRemovedAt)
	src.LastHost = cloneAgentHostFact(src.LastHost)
	return src
}

func canonicalModemEquipmentID(device DeviceProjection) string {
	if device.Modem != nil && strings.TrimSpace(device.Modem.EquipmentID) != "" {
		return strings.TrimSpace(device.Modem.EquipmentID)
	}
	if device.Raw != nil {
		if device.Raw.Capture != nil && strings.TrimSpace(device.Raw.Capture.EquipmentID) != "" {
			return strings.TrimSpace(device.Raw.Capture.EquipmentID)
		}
		if device.Raw.ImportedModem != nil && strings.TrimSpace(device.Raw.ImportedModem.EquipmentID) != "" {
			return strings.TrimSpace(device.Raw.ImportedModem.EquipmentID)
		}
		if device.Raw.Binding != nil && strings.TrimSpace(device.Raw.Binding.EquipmentID) != "" {
			return strings.TrimSpace(device.Raw.Binding.EquipmentID)
		}
	}
	return ""
}

func isCanonicalDurableModem(device DeviceProjection) bool {
	if device.Kind != "modem" {
		return false
	}
	if strings.HasPrefix(device.ID, "modem-conflict-") ||
		strings.HasPrefix(device.ID, "raw-conflict-") ||
		strings.HasPrefix(device.ID, "raw-importer-") {
		return false
	}
	return canonicalModemEquipmentID(device) != ""
}

func sanitizeResourceLabel(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !utf8.ValidString(trimmed) {
		return "", ErrInvalidLifecycleInput
	}
	var b strings.Builder
	count := 0
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", ErrInvalidLifecycleInput
		}
		count++
		if count > 64 {
			return "", ErrInvalidLifecycleInput
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String()), nil
}

func presenceStateForLive(previousAgentID string, migrationAcked bool) string {
	if previousAgentID != "" && !migrationAcked {
		return PresenceMigrated
	}
	return PresenceActive
}

func isDigitsOnly(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func offlineDeviceHash(device DeviceProjection) string {
	raw, err := json.Marshal(device)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// migrateDevicePresentationV2Tx upgrades legacy v1 device-presentation.db files
// atomically:
//  1. Seeds newest CardID and EID last-seen metadata from legacy Kind=="reader"
//     records into card-lifecycle-v1 and euicc-lifecycle-v1, then deletes all
//     persisted Kind=="reader" records (eliminating offline reader ghosts).
//  2. Deduplicates legacy per-Agent Kind=="modem" records into canonical
//     1-per-EquipmentID keys, recording PreviousAgentID when moved across hosts.
//  3. Seeds AgentID last-seen timestamps into agent-lifecycle-v1.
func migrateDevicePresentationV2Tx(tx *bolt.Tx) error {
	metaBucket, err := tx.CreateBucketIfNotExists(presentationMetaBucket)
	if err != nil {
		return err
	}
	if string(metaBucket.Get([]byte("schema_version"))) == presentationSchemaVersionV2 {
		return nil
	}
	devBucket, err := tx.CreateBucketIfNotExists(devicePresentationBucket)
	if err != nil {
		return err
	}
	cardBucket, err := tx.CreateBucketIfNotExists(cardLifecycleBucket)
	if err != nil {
		return err
	}
	euiccBucket, err := tx.CreateBucketIfNotExists(euiccLifecycleBucket)
	if err != nil {
		return err
	}
	agentBucket, err := tx.CreateBucketIfNotExists(agentLifecycleBucket)
	if err != nil {
		return err
	}

	var legacy []struct {
		key string
		rec devicePresentationRecord
	}
	if err := devBucket.ForEach(func(k, v []byte) error {
		var rec devicePresentationRecord
		if err := json.Unmarshal(v, &rec); err != nil {
			return err
		}
		legacy = append(legacy, struct {
			key string
			rec devicePresentationRecord
		}{key: string(k), rec: rec})
		return nil
	}); err != nil {
		return err
	}

	// Process oldest-to-newest so newest observation wins and earlier distinct AgentIDs populate PreviousAgentID.
	sort.Slice(legacy, func(i, j int) bool {
		if !legacy[i].rec.SeenAt.Equal(legacy[j].rec.SeenAt) {
			return legacy[i].rec.SeenAt.Before(legacy[j].rec.SeenAt)
		}
		return legacy[i].key < legacy[j].key
	})

	cards := make(map[string]CardLifecycleRecord)
	euiccs := make(map[string]EUICCLifecycleRecord)
	agents := make(map[string]AgentLifecycleRecord)
	modems := make(map[string]devicePresentationRecord)
	var deleteKeys []string

	seedAgent := func(agentID string, seenAt time.Time) {
		agentID = strings.TrimSpace(agentID)
		if agentID == "" {
			return
		}
		cur := agents[agentID]
		cur.AgentID = agentID
		if seenAt.After(cur.LastSeenAt) {
			cur.LastSeenAt = seenAt
		}
		agents[agentID] = cur
	}

	seedCard := func(cardID, agentID, readerName, usbPortPath, deviceKind, equipID, eid string, sim *agentlink.ReaderSIMFact, seenAt time.Time) {
		cardID = strings.TrimSpace(cardID)
		if !isDigitsOnly(cardID, 1, 64) {
			return
		}
		cur, exists := cards[cardID]
		if !exists {
			cur = CardLifecycleRecord{CardID: cardID}
		}
		if cur.AgentID != "" && agentID != "" && cur.AgentID != agentID && !seenAt.Before(cur.LastSeenAt) {
			cur.PreviousAgentID = cur.AgentID
			t := seenAt
			cur.MigratedAt = &t
		}
		if !exists || !seenAt.Before(cur.LastSeenAt) {
			if agentID != "" {
				cur.AgentID = agentID
			}
			cur.LastSeenAt = seenAt
			if readerName != "" {
				cur.LastReaderName = readerName
			}
			if usbPortPath != "" {
				cur.LastUSBPortPath = usbPortPath
			}
			if deviceKind != "" {
				cur.LastDeviceKind = deviceKind
			}
			if equipID != "" {
				cur.LastEquipmentID = equipID
			}
			if eid != "" {
				cur.LastEID = eid
			}
			if sim != nil {
				cur.LastSIM = cloneReaderSIM(sim)
			}
		}
		cards[cardID] = cur
	}

	for _, item := range legacy {
		rec := item.rec
		seedAgent(rec.Device.AgentID, rec.SeenAt)

		if rec.Device.Kind == "reader" {
			deleteKeys = append(deleteKeys, item.key)
			if rec.Device.Reader != nil {
				r := rec.Device.Reader
				firstEID := ""
				for _, slot := range agentlink.ReaderEUICCs(*r) {
					if !isDigitsOnly(slot.EUICC.EID, 32, 32) {
						continue
					}
					if firstEID == "" {
						firstEID = slot.EUICC.EID
					}
					cur, exists := euiccs[slot.EUICC.EID]
					if !exists {
						cur = EUICCLifecycleRecord{EID: slot.EUICC.EID}
					}
					if cur.AgentID != "" && rec.Device.AgentID != "" && cur.AgentID != rec.Device.AgentID && !rec.SeenAt.Before(cur.LastSeenAt) {
						cur.PreviousAgentID = cur.AgentID
						t := rec.SeenAt
						cur.MigratedAt = &t
					}
					if !exists || !rec.SeenAt.Before(cur.LastSeenAt) {
						cur.AgentID = rec.Device.AgentID
						cur.ReaderName = r.ReaderName
						cur.USBPortPath = r.USBPortPath
						cur.SlotID = slot.SlotID
						cur.SlotLabel = slot.Label
						cur.CardID = r.CardID
						cur.LastSeenAt = rec.SeenAt
						cur.EUICC = *cloneEUICCFact(&slot.EUICC)
					}
					euiccs[slot.EUICC.EID] = cur
				}
				cardID := strings.TrimSpace(r.CardID)
				if cardID == "" {
					for _, ep := range rec.Device.Endpoints {
						if len(ep.CardIDs) == 1 {
							cardID = ep.CardIDs[0]
							break
						}
					}
				}
				seedCard(cardID, rec.Device.AgentID, r.ReaderName, r.USBPortPath, "reader", "", firstEID, r.SIM, rec.SeenAt)
			}
			continue
		}

		if rec.Device.Kind == "modem" {
			equipID := canonicalModemEquipmentID(rec.Device)
			if equipID == "" || strings.HasPrefix(item.key, "raw-importer-") {
				deleteKeys = append(deleteKeys, item.key)
				continue
			}
			canonicalPrefix := "modem"
			if rec.Device.Mode == "raw" {
				canonicalPrefix = "raw"
			}
			canonicalID := deviceID(canonicalPrefix, "", equipID)
			if item.key != canonicalID {
				deleteKeys = append(deleteKeys, item.key)
			}
			migrated := cloneDevicePresentationRecord(rec)
			migrated.Device.ID = canonicalID
			if prev, exists := modems[canonicalID]; exists {
				if prev.Device.AgentID != "" && migrated.Device.AgentID != "" && prev.Device.AgentID != migrated.Device.AgentID {
					migrated.PreviousAgentID = prev.Device.AgentID
					t := migrated.SeenAt
					migrated.MigratedAt = &t
				} else if prev.PreviousAgentID != "" && migrated.PreviousAgentID == "" {
					migrated.PreviousAgentID = prev.PreviousAgentID
					migrated.MigratedAt = cloneTimePtr(prev.MigratedAt)
				}
			}
			if migrated.Hidden {
				migrated.ConfirmedRemoved = true
			}
			if migrated.Device.Modem != nil && migrated.Device.Modem.SIM.ICCID != "" {
				seedCard(migrated.Device.Modem.SIM.ICCID, migrated.Device.AgentID, "", "", "modem", equipID, "", nil, migrated.SeenAt)
			}
			modems[canonicalID] = migrated
		}
	}

	for _, key := range deleteKeys {
		if err := devBucket.Delete([]byte(key)); err != nil {
			return err
		}
	}
	for id, rec := range modems {
		if rec.Version == "" {
			rec.Version = offlineDeviceHash(rec.Device)
		}
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := devBucket.Put([]byte(id), encoded); err != nil {
			return err
		}
	}
	for id, rec := range cards {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := cardBucket.Put([]byte(id), encoded); err != nil {
			return err
		}
	}
	for eid, rec := range euiccs {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := euiccBucket.Put([]byte(eid), encoded); err != nil {
			return err
		}
	}
	for id, rec := range agents {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		if err := agentBucket.Put([]byte(id), encoded); err != nil {
			return err
		}
	}
	return metaBucket.Put([]byte("schema_version"), []byte(presentationSchemaVersionV2))
}

// ObserveAgents tracks connected Agents and records durable LastSeenAt / LastHost
// transitions without issuing steady-state BoltDB writes on unchanged heartbeats.
func (store *DevicePresentation) ObserveAgents(at time.Time, statuses []agentlink.ConnectionStatus) {
	if store == nil {
		return
	}
	live := make(map[string]agentlink.ConnectionStatus, len(statuses))
	for _, st := range statuses {
		id := strings.TrimSpace(st.AgentID)
		if id != "" && isAgentConnectionFresh(st, at) {
			live[id] = st
		}
	}

	needsWrite := func() bool {
		for id, st := range live {
			rec, ok := store.agents[id]
			if !ok || rec.ConfirmedRemoved || rec.LastProcessGeneration != st.ProcessGeneration {
				return true
			}
			if st.Topology != nil && st.Topology.Host != nil && !agentHostEqual(rec.LastHost, st.Topology.Host) {
				return true
			}
		}
		for id := range store.liveAgents {
			if _, stillLive := live[id]; !stillLive {
				return true
			}
		}
		return false
	}

	store.mu.RLock()
	write := needsWrite()
	store.mu.RUnlock()
	if !write {
		store.mu.Lock()
		for id, st := range live {
			seenAt := st.LastSeen
			if seenAt.IsZero() {
				seenAt = at
			}
			store.liveAgents[id] = seenAt
		}
		store.mu.Unlock()
		return
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if !needsWrite() {
		return
	}

	nextAgents := make(map[string]AgentLifecycleRecord, len(store.agents)+len(live))
	for id, rec := range store.agents {
		nextAgents[id] = cloneAgentLifecycleRecord(rec)
	}
	dirty := make(map[string]AgentLifecycleRecord)

	for id, st := range live {
		rec, ok := nextAgents[id]
		if !ok {
			rec = AgentLifecycleRecord{AgentID: id}
		}
		seenAt := st.LastSeen
		if seenAt.IsZero() {
			seenAt = at
		}
		changed := !ok || rec.ConfirmedRemoved || rec.LastProcessGeneration != st.ProcessGeneration
		if st.Topology != nil && st.Topology.Host != nil && !agentHostEqual(rec.LastHost, st.Topology.Host) {
			rec.LastHost = cloneAgentHostFact(st.Topology.Host)
			changed = true
		}
		if changed {
			rec.LastSeenAt = seenAt
			rec.LastProcessGeneration = st.ProcessGeneration
			rec.ConfirmedRemoved = false
			rec.ConfirmedRemovedAt = nil
			nextAgents[id] = rec
			dirty[id] = rec
		}
		store.liveAgents[id] = seenAt
	}

	// Agents that transitioned live -> offline persist their final LastSeenAt once.
	for id, lastLiveSeen := range store.liveAgents {
		if _, stillLive := live[id]; stillLive {
			continue
		}
		rec := nextAgents[id]
		rec.AgentID = id
		if lastLiveSeen.After(rec.LastSeenAt) {
			rec.LastSeenAt = lastLiveSeen
		}
		nextAgents[id] = rec
		dirty[id] = rec
		delete(store.liveAgents, id)
	}

	if len(dirty) == 0 {
		return
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(agentLifecycleBucket)
		for id, rec := range dirty {
			encoded, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := bucket.Put([]byte(id), encoded); err != nil {
				return err
			}
		}
		return nil
	}); err == nil {
		store.agents = nextAgents
		store.rev.Add(1)
	}
}

func agentHostEqual(a, b *agentlink.AgentHostFact) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Platform == b.Platform &&
		a.Architecture == b.Architecture &&
		a.BuildVersion == b.BuildVersion &&
		a.Hostname == b.Hostname &&
		a.OSName == b.OSName &&
		a.OSVersion == b.OSVersion &&
		a.Manager == b.Manager &&
		a.HostMode == b.HostMode
}

// ObserveLiveEUICCs implements euiccprofiles.LifecycleSource so GET /v1/euiccs
// stays synchronized even if called before GET /v1/devices.
func (store *DevicePresentation) ObserveLiveEUICCs(at time.Time, statuses []agentlink.ConnectionStatus) {
	if store == nil {
		return
	}
	type liveSlot struct {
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
	live := make(map[string]liveSlot)
	for _, status := range statuses {
		if !isTopologyFresh(status, at) || status.Topology.ReaderCondition != agentlink.ReaderReady {
			continue
		}
		seenAt := status.LastReport
		if seenAt.IsZero() {
			seenAt = status.LastSeen
		}
		if seenAt.IsZero() {
			seenAt = at
		}
		for _, reader := range status.Topology.Readers {
			if reader.IdentityState != agentlink.CardIdentified {
				continue
			}
			for _, slot := range agentlink.ReaderEUICCs(reader) {
				if !isDigitsOnly(slot.EUICC.EID, 32, 32) {
					continue
				}
				cloned := *cloneEUICCFact(&slot.EUICC)
				raw, _ := json.Marshal(struct {
					AgentID     string
					ReaderName  string
					USBPortPath string
					SlotID      string
					SlotLabel   string
					CardID      string
					EUICC       agentlink.EUICCFact
				}{status.AgentID, reader.ReaderName, reader.USBPortPath, slot.SlotID, slot.Label, reader.CardID, cloned})
				sum := sha256.Sum256(raw)
				live[slot.EUICC.EID] = liveSlot{
					agentID: status.AgentID, readerName: reader.ReaderName, usbPortPath: reader.USBPortPath,
					slotID: slot.SlotID, slotLabel: slot.Label, cardID: reader.CardID,
					seenAt: seenAt, euicc: cloned, digest: hex.EncodeToString(sum[:]),
				}
			}
		}
	}
	if len(live) == 0 {
		return
	}

	needsWrite := func() bool {
		for eid, item := range live {
			rec, ok := store.euiccs[eid]
			if !ok || rec.ConfirmedRemoved || store.euiccDigests[eid] != item.digest {
				return true
			}
		}
		return false
	}

	store.mu.RLock()
	write := needsWrite()
	store.mu.RUnlock()
	if !write {
		return
	}

	store.mu.Lock()
	defer store.mu.Unlock()
	if !needsWrite() {
		return
	}
	next := make(map[string]EUICCLifecycleRecord, len(store.euiccs)+len(live))
	for k, v := range store.euiccs {
		next[k] = cloneEUICCLifecycleRecord(v)
	}
	dirty := make(map[string]EUICCLifecycleRecord)
	for eid, item := range live {
		rec, ok := next[eid]
		if !ok {
			rec = EUICCLifecycleRecord{EID: eid}
		}
		if !ok || rec.ConfirmedRemoved || store.euiccDigests[eid] != item.digest {
			if rec.AgentID != "" && item.agentID != "" && rec.AgentID != item.agentID {
				rec.PreviousAgentID = rec.AgentID
				t := item.seenAt
				rec.MigratedAt = &t
				rec.MigrationAcked = false
			}
			rec.AgentID = item.agentID
			rec.ReaderName = item.readerName
			rec.USBPortPath = item.usbPortPath
			rec.SlotID = item.slotID
			rec.SlotLabel = item.slotLabel
			rec.CardID = item.cardID
			rec.LastSeenAt = item.seenAt
			rec.ConfirmedRemoved = false
			rec.ConfirmedRemovedAt = nil
			rec.EUICC = item.euicc
			next[eid] = rec
			dirty[eid] = rec
		}
	}
	if len(dirty) == 0 {
		return
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(euiccLifecycleBucket)
		for eid, rec := range dirty {
			encoded, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			if err := bucket.Put([]byte(eid), encoded); err != nil {
				return err
			}
		}
		return nil
	}); err == nil {
		store.euiccs = next
		for eid, item := range live {
			store.euiccDigests[eid] = item.digest
		}
		store.rev.Add(1)
	}
}

// ListEUICCLifecycles implements euiccprofiles.LifecycleSource.
func (store *DevicePresentation) ListEUICCLifecycles() []euiccprofiles.EUICCLifecycleEntry {
	if store == nil {
		return nil
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	out := make([]euiccprofiles.EUICCLifecycleEntry, 0, len(store.euiccs))
	for _, rec := range store.euiccs {
		out = append(out, euiccprofiles.EUICCLifecycleEntry{
			EID:              rec.EID,
			Label:            rec.Label,
			AgentID:          rec.AgentID,
			PreviousAgentID:  rec.PreviousAgentID,
			MigratedAt:       cloneTimePtr(rec.MigratedAt),
			MigrationAcked:   rec.MigrationAcked,
			ReaderName:       rec.ReaderName,
			USBPortPath:      rec.USBPortPath,
			SlotID:           rec.SlotID,
			SlotLabel:        rec.SlotLabel,
			CardID:           rec.CardID,
			LastSeenAt:       rec.LastSeenAt,
			ConfirmedRemoved: rec.ConfirmedRemoved,
			EUICC:            *cloneEUICCFact(&rec.EUICC),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EID < out[j].EID })
	return out
}

func (store *DevicePresentation) CardLifecycle(cardID string) (CardLifecycleRecord, bool) {
	if store == nil {
		return CardLifecycleRecord{}, false
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	rec, ok := store.cards[strings.TrimSpace(cardID)]
	if !ok {
		return CardLifecycleRecord{}, false
	}
	return cloneCardLifecycleRecord(rec), true
}

// IsCardSuppressedOffline reports whether an offline SIM card should be hidden
// from active pickers because either the card itself was confirmed removed OR
// its last-seen offline host modem was hidden/confirmed removed and the card
// has not relocated elsewhere since.
func (store *DevicePresentation) IsCardSuppressedOffline(cardID string) bool {
	if store == nil {
		return false
	}
	cid := strings.TrimSpace(cardID)
	if cid == "" {
		return false
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	cardRec, hasCardRec := store.cards[cid]
	if hasCardRec && cardRec.ConfirmedRemoved {
		return true
	}
	for _, rec := range store.records {
		if rec.Live || !(rec.Hidden || rec.ConfirmedRemoved) {
			continue
		}
		if rec.Device.Modem == nil || rec.Device.Modem.SIM.ICCID != cid {
			continue
		}
		equipID := canonicalModemEquipmentID(rec.Device)
		if !hasCardRec || (cardRec.LastDeviceKind == "modem" &&
			(cardRec.LastEquipmentID == "" || cardRec.LastEquipmentID == equipID) &&
			!cardRec.LastSeenAt.After(rec.SeenAt)) {
			return true
		}
	}
	return false
}

func (store *DevicePresentation) HistoricalAgents(liveIDs map[string]struct{}, meta AgentMetadataSource) []HistoricalAgentView {
	if store == nil {
		return []HistoricalAgentView{}
	}
	store.mu.RLock()
	records := make([]AgentLifecycleRecord, 0, len(store.agents))
	for _, rec := range store.agents {
		if _, isLive := liveIDs[rec.AgentID]; isLive {
			continue
		}
		records = append(records, cloneAgentLifecycleRecord(rec))
	}
	store.mu.RUnlock()

	views := make([]HistoricalAgentView, 0, len(records))
	for _, rec := range records {
		state := PresenceOffline
		if rec.ConfirmedRemoved {
			state = PresenceConfirmedRemoved
		}
		view := HistoricalAgentView{
			AgentID:            rec.AgentID,
			PresenceState:      state,
			LastSeenAt:         rec.LastSeenAt,
			Meta:               rec.LastHost,
			ConfirmedRemoved:   rec.ConfirmedRemoved,
			ConfirmedRemovedAt: rec.ConfirmedRemovedAt,
		}
		if meta != nil {
			view.Label, view.Region, view.Notes = meta.AgentMetadataFor(rec.AgentID)
		}
		views = append(views, view)
	}
	sort.Slice(views, func(i, j int) bool { return views[i].AgentID < views[j].AgentID })
	return views
}

func (store *DevicePresentation) MutateCardLifecycle(cardID, action string, isLive, knownInCatalog bool, now time.Time) (CardLifecycleRecord, error) {
	return store.mutateCardLifecycle(cardID, action, isLive, knownInCatalog, now, nil)
}

func (store *DevicePresentation) mutateCardLifecycle(cardID, action string, isLive, knownInCatalog bool, now time.Time, verifyBeforeCommit func() error) (CardLifecycleRecord, error) {
	cardID = strings.TrimSpace(cardID)
	if !isDigitsOnly(cardID, 1, 64) {
		return CardLifecycleRecord{}, ErrInvalidLifecycleInput
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	rec, ok := store.cards[cardID]
	if !ok {
		if action != "confirm_remove" || !knownInCatalog {
			return CardLifecycleRecord{}, ErrResourceNotFound
		}
		rec = CardLifecycleRecord{CardID: cardID}
	} else {
		rec = cloneCardLifecycleRecord(rec)
	}
	switch action {
	case "confirm_remove":
		if isLive {
			return CardLifecycleRecord{}, ErrResourceOnline
		}
		if verifyBeforeCommit != nil {
			if err := verifyBeforeCommit(); err != nil {
				return CardLifecycleRecord{}, err
			}
		}
		t := now.UTC()
		rec.ConfirmedRemoved = true
		rec.ConfirmedRemovedAt = &t
	case "restore":
		rec.ConfirmedRemoved = false
		rec.ConfirmedRemovedAt = nil
	case "ack_migration":
		rec.MigrationAcked = true
	default:
		return CardLifecycleRecord{}, ErrInvalidLifecycleInput
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return tx.Bucket(cardLifecycleBucket).Put([]byte(cardID), encoded)
	}); err != nil {
		return CardLifecycleRecord{}, err
	}
	store.cards[cardID] = cloneCardLifecycleRecord(rec)
	store.rev.Add(1)
	return rec, nil
}

func (store *DevicePresentation) MutateEUICCLifecycle(eid, action, label string, isLive bool, now time.Time) (EUICCLifecycleRecord, error) {
	return store.mutateEUICCLifecycle(eid, action, label, isLive, now, nil)
}

func (store *DevicePresentation) mutateEUICCLifecycle(eid, action, label string, isLive bool, now time.Time, verifyBeforeCommit func() error) (EUICCLifecycleRecord, error) {
	eid = strings.TrimSpace(eid)
	if !isDigitsOnly(eid, 32, 32) {
		return EUICCLifecycleRecord{}, ErrInvalidLifecycleInput
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	rec, ok := store.euiccs[eid]
	if !ok {
		return EUICCLifecycleRecord{}, ErrResourceNotFound
	}
	rec = cloneEUICCLifecycleRecord(rec)
	switch action {
	case "confirm_remove":
		if isLive {
			return EUICCLifecycleRecord{}, ErrResourceOnline
		}
		if verifyBeforeCommit != nil {
			if err := verifyBeforeCommit(); err != nil {
				return EUICCLifecycleRecord{}, err
			}
		}
		t := now.UTC()
		rec.ConfirmedRemoved = true
		rec.ConfirmedRemovedAt = &t
	case "restore":
		rec.ConfirmedRemoved = false
		rec.ConfirmedRemovedAt = nil
	case "ack_migration":
		rec.MigrationAcked = true
	case "set_label":
		clean, err := sanitizeResourceLabel(label)
		if err != nil {
			return EUICCLifecycleRecord{}, err
		}
		rec.Label = clean
	default:
		return EUICCLifecycleRecord{}, ErrInvalidLifecycleInput
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return tx.Bucket(euiccLifecycleBucket).Put([]byte(eid), encoded)
	}); err != nil {
		return EUICCLifecycleRecord{}, err
	}
	store.euiccs[eid] = cloneEUICCLifecycleRecord(rec)
	store.rev.Add(1)
	return rec, nil
}

func (store *DevicePresentation) MutateModemLifecycle(resourceID, action string, isLive bool, now time.Time) (devicePresentationRecord, error) {
	return store.mutateModemLifecycle(resourceID, action, isLive, now, nil)
}

func (store *DevicePresentation) mutateModemLifecycle(resourceID, action string, isLive bool, now time.Time, verifyBeforeCommit func() error) (devicePresentationRecord, error) {
	resourceID = strings.TrimSpace(resourceID)
	if resourceID == "" {
		return devicePresentationRecord{}, ErrInvalidLifecycleInput
	}
	store.mu.Lock()
	defer store.mu.Unlock()

	targetKey := ""
	if _, ok := store.records[resourceID]; ok {
		targetKey = resourceID
	} else {
		for k, rec := range store.records {
			if canonicalModemEquipmentID(rec.Device) == resourceID {
				targetKey = k
				break
			}
		}
	}
	if targetKey == "" {
		return devicePresentationRecord{}, ErrResourceNotFound
	}
	rec := cloneDevicePresentationRecord(store.records[targetKey])
	switch action {
	case "confirm_remove":
		if isLive || rec.Live {
			return devicePresentationRecord{}, ErrResourceOnline
		}
		if verifyBeforeCommit != nil {
			if err := verifyBeforeCommit(); err != nil {
				return devicePresentationRecord{}, err
			}
		}
		t := now.UTC()
		rec.Hidden = true
		rec.ConfirmedRemoved = true
		rec.ConfirmedRemovedAt = &t
	case "restore":
		rec.Hidden = false
		rec.ConfirmedRemoved = false
		rec.ConfirmedRemovedAt = nil
	case "ack_migration":
		rec.MigrationAcked = true
	default:
		return devicePresentationRecord{}, ErrInvalidLifecycleInput
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return tx.Bucket(devicePresentationBucket).Put([]byte(targetKey), encoded)
	}); err != nil {
		return devicePresentationRecord{}, err
	}
	store.records[targetKey] = cloneDevicePresentationRecord(rec)
	store.rev.Add(1)
	return rec, nil
}

func (store *DevicePresentation) MutateAgentLifecycle(agentID, action string, isLive, knownInMetadata bool, now time.Time) (AgentLifecycleRecord, error) {
	return store.mutateAgentLifecycle(agentID, action, isLive, knownInMetadata, now, nil)
}

func (store *DevicePresentation) mutateAgentLifecycle(agentID, action string, isLive, knownInMetadata bool, now time.Time, verifyBeforeCommit func() error) (AgentLifecycleRecord, error) {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" || len(agentID) > 128 {
		return AgentLifecycleRecord{}, ErrInvalidLifecycleInput
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	rec, ok := store.agents[agentID]
	if !ok {
		if action != "confirm_remove" || !knownInMetadata {
			return AgentLifecycleRecord{}, ErrResourceNotFound
		}
		rec = AgentLifecycleRecord{AgentID: agentID}
	} else {
		rec = cloneAgentLifecycleRecord(rec)
	}
	switch action {
	case "confirm_remove":
		if isLive {
			return AgentLifecycleRecord{}, ErrResourceOnline
		}
		if verifyBeforeCommit != nil {
			if err := verifyBeforeCommit(); err != nil {
				return AgentLifecycleRecord{}, err
			}
		}
		t := now.UTC()
		rec.ConfirmedRemoved = true
		rec.ConfirmedRemovedAt = &t
	case "restore":
		rec.ConfirmedRemoved = false
		rec.ConfirmedRemovedAt = nil
	default:
		return AgentLifecycleRecord{}, ErrInvalidLifecycleInput
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		encoded, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		return tx.Bucket(agentLifecycleBucket).Put([]byte(agentID), encoded)
	}); err != nil {
		return AgentLifecycleRecord{}, err
	}
	store.agents[agentID] = cloneAgentLifecycleRecord(rec)
	store.rev.Add(1)
	return rec, nil
}

func (s *Server) liveResourceSets(now time.Time) (liveCards, liveEUICCs, liveEquipment, liveAgents map[string]struct{}) {
	liveCards = make(map[string]struct{})
	liveEUICCs = make(map[string]struct{})
	liveEquipment = make(map[string]struct{})
	liveAgents = make(map[string]struct{})
	if s.agents == nil {
		return
	}
	for _, st := range s.agents.Statuses() {
		if st.AgentID != "" && isAgentConnectionFresh(st, now) {
			liveAgents[st.AgentID] = struct{}{}
		}
		if !isTopologyFresh(st, now) {
			continue
		}
		for _, r := range st.Topology.Readers {
			if r.CardPresent && r.CardID != "" {
				liveCards[r.CardID] = struct{}{}
			}
			for _, slot := range agentlink.ReaderEUICCs(r) {
				if slot.EUICC.EID != "" {
					liveEUICCs[slot.EUICC.EID] = struct{}{}
				}
				for _, p := range slot.EUICC.Profiles {
					if p.State == agentlink.EUICCProfileEnabled && p.ICCID != "" {
						liveCards[p.ICCID] = struct{}{}
					}
				}
			}
		}
		for _, m := range st.Topology.Modems {
			if m.EquipmentID != "" {
				liveEquipment[m.EquipmentID] = struct{}{}
			}
			if m.SIM.ICCID != "" && m.SIM.State != "absent" {
				liveCards[m.SIM.ICCID] = struct{}{}
			}
		}
		for _, c := range st.Topology.RawUSBRecoveries {
			if c.State == "capture_reserved" {
				if c.EquipmentID != "" {
					liveEquipment[c.EquipmentID] = struct{}{}
				}
				if c.CardID != "" {
					liveCards[c.CardID] = struct{}{}
				}
			}
		}
	}
	return
}

func (s *Server) buildResourceLifecycleSnapshot() (ResourceLifecycleSnapshot, error) {
	if _, err := s.currentDevices(); err != nil {
		if errors.Is(err, ErrCatalogUnavailable) {
			return ResourceLifecycleSnapshot{}, err
		}
		return ResourceLifecycleSnapshot{}, errors.Join(ErrDeviceProjectionUnavailable, err)
	}
	at := s.now().UTC()
	liveCards, liveEUICCs, liveEquipment, liveAgents := s.liveResourceSets(at)

	lineByCard := make(map[string]struct {
		id, name, msisdn string
	})
	if s.catalog != nil {
		snap, err := s.catalog.Snapshot()
		if err != nil {
			return ResourceLifecycleSnapshot{}, errors.Join(ErrCatalogUnavailable, err)
		}
		for _, line := range snap.Lines {
			if line.Deleted || line.CardID == "" {
				continue
			}
			lineByCard[line.CardID] = struct{ id, name, msisdn string }{line.ID, line.Name, line.SIM.MSISDN}
		}
	}

	s.devicePresentation.mu.RLock()
	cardRecs := make([]CardLifecycleRecord, 0, len(s.devicePresentation.cards))
	for _, rec := range s.devicePresentation.cards {
		cardRecs = append(cardRecs, cloneCardLifecycleRecord(rec))
	}
	euiccRecs := make([]EUICCLifecycleRecord, 0, len(s.devicePresentation.euiccs))
	for _, rec := range s.devicePresentation.euiccs {
		euiccRecs = append(euiccRecs, cloneEUICCLifecycleRecord(rec))
	}
	modemRecs := make([]devicePresentationRecord, 0, len(s.devicePresentation.records))
	for _, rec := range s.devicePresentation.records {
		if rec.Device.Kind == "modem" {
			modemRecs = append(modemRecs, cloneDevicePresentationRecord(rec))
		}
	}
	s.devicePresentation.mu.RUnlock()

	cardSeen := make(map[string]struct{}, len(cardRecs))
	cards := make([]ResourceLifecycleCardView, 0, len(cardRecs)+len(lineByCard))
	for _, rec := range cardRecs {
		cardSeen[rec.CardID] = struct{}{}
		_, isLive := liveCards[rec.CardID]
		state := PresenceOffline
		if isLive {
			state = presenceStateForLive(rec.PreviousAgentID, rec.MigrationAcked)
		} else if rec.ConfirmedRemoved {
			state = PresenceConfirmedRemoved
		}
		meta := lineByCard[rec.CardID]
		cards = append(cards, ResourceLifecycleCardView{
			CardID: rec.CardID, LineID: meta.id, LineName: meta.name, MSISDN: meta.msisdn,
			PresenceState: state, AgentID: rec.AgentID, PreviousAgentID: rec.PreviousAgentID,
			MigratedAt: rec.MigratedAt, LastSeenAt: rec.LastSeenAt, LastReaderName: rec.LastReaderName,
			LastUSBPortPath: rec.LastUSBPortPath, LastDeviceKind: rec.LastDeviceKind,
			LastEquipmentID: rec.LastEquipmentID, ConfirmedRemoved: rec.ConfirmedRemoved,
			ConfirmedRemovedAt: rec.ConfirmedRemovedAt,
		})
	}
	for cardID, meta := range lineByCard {
		if _, exists := cardSeen[cardID]; exists {
			continue
		}
		_, isLive := liveCards[cardID]
		state := PresenceOffline
		if isLive {
			state = PresenceActive
		}
		cards = append(cards, ResourceLifecycleCardView{
			CardID: cardID, LineID: meta.id, LineName: meta.name, MSISDN: meta.msisdn, PresenceState: state,
		})
	}
	sort.Slice(cards, func(i, j int) bool { return cards[i].CardID < cards[j].CardID })

	euiccs := make([]ResourceLifecycleEUICCView, 0, len(euiccRecs))
	for _, rec := range euiccRecs {
		_, isLive := liveEUICCs[rec.EID]
		state := PresenceOffline
		if isLive {
			state = presenceStateForLive(rec.PreviousAgentID, rec.MigrationAcked)
		} else if rec.ConfirmedRemoved {
			state = PresenceConfirmedRemoved
		}
		euiccs = append(euiccs, ResourceLifecycleEUICCView{
			EID: rec.EID, Label: rec.Label, PresenceState: state, AgentID: rec.AgentID,
			PreviousAgentID: rec.PreviousAgentID, MigratedAt: rec.MigratedAt, LastSeenAt: rec.LastSeenAt,
			ReaderName: rec.ReaderName, USBPortPath: rec.USBPortPath, CardID: rec.CardID,
			ProfileCount: len(rec.EUICC.Profiles), ConfirmedRemoved: rec.ConfirmedRemoved,
			ConfirmedRemovedAt: rec.ConfirmedRemovedAt,
		})
	}
	sort.Slice(euiccs, func(i, j int) bool { return euiccs[i].EID < euiccs[j].EID })

	modems := make([]ResourceLifecycleModemView, 0, len(modemRecs))
	for _, rec := range modemRecs {
		equipID := canonicalModemEquipmentID(rec.Device)
		_, isLive := liveEquipment[equipID]
		state := PresenceOffline
		if isLive || rec.Live {
			state = presenceStateForLive(rec.PreviousAgentID, rec.MigrationAcked)
		} else if rec.ConfirmedRemoved || rec.Hidden {
			state = PresenceConfirmedRemoved
		}
		model, manufacturer := "", ""
		if rec.Device.Modem != nil {
			model, manufacturer = rec.Device.Modem.Model, rec.Device.Modem.Manufacturer
		}
		modems = append(modems, ResourceLifecycleModemView{
			DeviceID: rec.Device.ID, EquipmentID: equipID, Model: model, Manufacturer: manufacturer,
			Mode: rec.Device.Mode, PresenceState: state, AgentID: rec.Device.AgentID,
			PreviousAgentID: rec.PreviousAgentID, MigratedAt: rec.MigratedAt, LastSeenAt: rec.SeenAt,
			ConfirmedRemoved: rec.ConfirmedRemoved || rec.Hidden, ConfirmedRemovedAt: rec.ConfirmedRemovedAt,
		})
	}
	sort.Slice(modems, func(i, j int) bool { return modems[i].EquipmentID < modems[j].EquipmentID })

	agents := s.devicePresentation.HistoricalAgents(liveAgents, s.agentMetadata)
	return ResourceLifecycleSnapshot{
		At: at, Cards: cards, EUICCs: euiccs, Modems: modems, Agents: agents,
	}, nil
}

func writeLifecycleSyncError(response http.ResponseWriter, err error) {
	if errors.Is(err, ErrCatalogUnavailable) {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "catalog_unavailable"})
		return
	}
	writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_projection_unavailable"})
}

func (s *Server) resourceLifecycle(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.URL.RawQuery != "" {
		http.NotFound(response, request)
		return
	}
	if s.devicePresentation == nil {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_presentation_unavailable"})
		return
	}
	snap, err := s.buildResourceLifecycleSnapshot()
	if err != nil {
		writeLifecycleSyncError(response, err)
		return
	}
	writeJSON(response, http.StatusOK, snap)
}

func (s *Server) resourceLifecycleItem(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.URL.RawQuery != "" {
		http.NotFound(response, request)
		return
	}
	if s.devicePresentation == nil {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_presentation_unavailable"})
		return
	}
	kind := strings.TrimSpace(request.PathValue("kind"))
	resourceID := strings.TrimSpace(request.PathValue("resourceID"))
	if resourceID == "" {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_resource_lifecycle_request"})
		return
	}
	snap, err := s.buildResourceLifecycleSnapshot()
	if err != nil {
		writeLifecycleSyncError(response, err)
		return
	}
	switch kind {
	case "cards":
		for _, item := range snap.Cards {
			if item.CardID == resourceID {
				writeJSON(response, http.StatusOK, map[string]any{"at": snap.At, "kind": kind, "resource": item})
				return
			}
		}
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "resource_not_found"})
	case "euiccs":
		for _, item := range snap.EUICCs {
			if item.EID == resourceID {
				writeJSON(response, http.StatusOK, map[string]any{"at": snap.At, "kind": kind, "resource": item})
				return
			}
		}
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "resource_not_found"})
	case "modems":
		for _, item := range snap.Modems {
			if item.EquipmentID == resourceID || item.DeviceID == resourceID {
				writeJSON(response, http.StatusOK, map[string]any{"at": snap.At, "kind": kind, "resource": item})
				return
			}
		}
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "resource_not_found"})
	case "agents":
		for _, item := range snap.Agents {
			if item.AgentID == resourceID {
				writeJSON(response, http.StatusOK, map[string]any{"at": snap.At, "kind": kind, "resource": item})
				return
			}
		}
		if s.agents != nil {
			for _, st := range s.enrichedAgentStatuses() {
				if st.AgentID == resourceID && isAgentConnectionFresh(st, snap.At) {
					view := HistoricalAgentView{
						AgentID:       st.AgentID,
						Label:         st.Label,
						Region:        st.Region,
						Notes:         st.Notes,
						PresenceState: PresenceActive,
						LastSeenAt:    st.LastSeen,
					}
					if st.Topology != nil {
						view.Meta = cloneAgentHostFact(st.Topology.Host)
					}
					writeJSON(response, http.StatusOK, map[string]any{"at": snap.At, "kind": kind, "resource": view})
					return
				}
			}
		}
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "resource_not_found"})
	default:
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "unknown_resource_kind"})
	}
}

// checkConfirmRemoveSafeLocked atomically re-verifies fresh liveness, catalog
// availability, and all active-operation guards while s.devicePresentation.mu
// is held immediately prior to BoltDB commit (eliminating pre-commit races).
//
// Architectural boundary (consistent with POST /v1/devices/{id}/hide and
// DevicePresentation's visibility-only invariant): confirm_remove strictly
// toggles a reversible UI-visibility flag in device-presentation.db — it never
// mutates linecatalog, never disrupts calls/SMS/media/eSIM operations, and never
// revokes Agent credentials. Consequently it MUST NOT acquire cross-subsystem
// call/agent admission freezes during BoltDB fsync (which would degrade live
// voice call availability and deadlock against updateAdmission.HTTP). If a
// detached resource reconnects during the sub-millisecond BoltDB commit while
// store.mu is held, the immediately waiting projectWithCatalog/ObserveAgents/
// ObserveLiveEUICCs pass automatically self-heals ConfirmedRemoved=false upon
// acquiring store.mu, with zero interference to any newly started operation.
func (s *Server) checkConfirmRemoveSafeLocked(kind, resourceID string) error {
	now := s.now().UTC()
	liveCards, liveEUICCs, liveEquipment, liveAgents := s.liveResourceSets(now)
	switch kind {
	case "cards":
		if _, isLive := liveCards[resourceID]; isLive {
			return ErrResourceOnline
		}
	case "euiccs":
		if _, isLive := liveEUICCs[resourceID]; isLive {
			return ErrResourceOnline
		}
	case "modems":
		if _, isLive := liveEquipment[resourceID]; isLive {
			return ErrResourceOnline
		}
		if rec, ok := s.devicePresentation.records[resourceID]; ok {
			if _, eqLive := liveEquipment[canonicalModemEquipmentID(rec.Device)]; eqLive || rec.Live {
				return ErrResourceOnline
			}
		}
	case "agents":
		if _, isLive := liveAgents[resourceID]; isLive {
			return ErrResourceOnline
		}
	}

	var (
		lineBusy  func(string) (bool, error)
		euiccBusy func(string) error
		modemBusy func(string) error
		agentBusy func(string) error
	)
	if s.lifecycleGuard != nil {
		lineBusy = s.lifecycleGuard.LineBusy
		euiccBusy = s.lifecycleGuard.EUICCBusy
		modemBusy = s.lifecycleGuard.ModemBusy
		agentBusy = s.lifecycleGuard.AgentBusy
	}
	if lineBusy == nil {
		lineBusy = s.cardLifecycleBusy
	}
	if lineBusy == nil {
		lineBusy = s.agentRestartBusy
	}
	if euiccBusy == nil {
		if busy, ok := s.euiccProfiles.(interface{ UpdateBusy() error }); ok {
			euiccBusy = func(string) error { return busy.UpdateBusy() }
		}
	}
	if modemBusy == nil {
		var checks []func() error
		if busy, ok := s.cellularCalls.(interface{ UpdateBusy() error }); ok {
			checks = append(checks, busy.UpdateBusy)
		}
		if busy, ok := s.agents.(interface{ HostMaintenanceBusy() error }); ok {
			checks = append(checks, busy.HostMaintenanceBusy)
		}
		if len(checks) > 0 {
			modemBusy = func(string) error {
				for _, fn := range checks {
					if err := fn(); err != nil {
						return err
					}
				}
				return nil
			}
		}
	}
	if agentBusy == nil {
		var checks []func() error
		if busy, ok := s.agents.(interface{ HostMaintenanceBusy() error }); ok {
			checks = append(checks, busy.HostMaintenanceBusy)
		}
		if busy, ok := s.euiccProfiles.(interface{ UpdateBusy() error }); ok {
			checks = append(checks, busy.UpdateBusy)
		}
		if busy, ok := s.cellularCalls.(interface{ UpdateBusy() error }); ok {
			checks = append(checks, busy.UpdateBusy)
		}
		if len(checks) > 0 {
			agentBusy = func(string) error {
				for _, fn := range checks {
					if err := fn(); err != nil {
						return err
					}
				}
				return nil
			}
		}
	}

	// Preserve distinct catalog infrastructure errors (503 catalog_unavailable)
	// instead of collapsing them into 409 resource_active_operation.
	if s.catalog == nil {
		return ErrCatalogUnavailable
	}
	catalogSnap, err := s.catalog.Snapshot()
	if err != nil {
		return errors.Join(ErrCatalogUnavailable, err)
	}
	// Fail closed whenever authoritative line/resource busy guards are unavailable.
	if lineBusy == nil {
		return ErrResourceBusy
	}

	affectedLines := make(map[string]struct{})
	relatedAgentID := ""

	switch kind {
	case "cards":
		if euiccBusy == nil {
			return ErrResourceBusy
		}
		if err := euiccBusy(""); err != nil {
			return ErrResourceBusy
		}
		if rec, ok := s.devicePresentation.cards[resourceID]; ok {
			relatedAgentID = rec.AgentID
		}
		for _, line := range catalogSnap.Lines {
			if !line.Deleted && line.CardID == resourceID {
				affectedLines[line.ID] = struct{}{}
			}
		}
	case "euiccs":
		if euiccBusy == nil {
			return ErrResourceBusy
		}
		if err := euiccBusy(resourceID); err != nil {
			return ErrResourceBusy
		}
		cardSet := make(map[string]struct{})
		if rec, ok := s.devicePresentation.euiccs[resourceID]; ok {
			relatedAgentID = rec.AgentID
			if rec.CardID != "" {
				cardSet[rec.CardID] = struct{}{}
			}
			for _, p := range rec.EUICC.Profiles {
				if p.ICCID != "" {
					cardSet[p.ICCID] = struct{}{}
				}
			}
		}
		for _, line := range catalogSnap.Lines {
			if !line.Deleted {
				if _, match := cardSet[line.CardID]; match {
					affectedLines[line.ID] = struct{}{}
				}
			}
		}
	case "modems":
		if modemBusy == nil {
			return ErrResourceBusy
		}
		if err := modemBusy(resourceID); err != nil {
			return ErrResourceBusy
		}
		equipID := resourceID
		modemCardID := ""
		for k, rec := range s.devicePresentation.records {
			if k == resourceID || canonicalModemEquipmentID(rec.Device) == resourceID {
				equipID = canonicalModemEquipmentID(rec.Device)
				relatedAgentID = rec.Device.AgentID
				if rec.Device.Modem != nil {
					modemCardID = rec.Device.Modem.SIM.ICCID
				}
				break
			}
		}
		for _, line := range catalogSnap.Lines {
			if !line.Deleted && ((modemCardID != "" && line.CardID == modemCardID) || (equipID != "" && line.SIM.IMEI == equipID)) {
				affectedLines[line.ID] = struct{}{}
			}
		}
	case "agents":
		if agentBusy == nil {
			return ErrResourceBusy
		}
		if err := agentBusy(resourceID); err != nil {
			return ErrResourceBusy
		}
		relatedAgentID = resourceID
		cardSet := make(map[string]struct{})
		equipSet := make(map[string]struct{})
		for _, rec := range s.devicePresentation.cards {
			if rec.AgentID == resourceID {
				cardSet[rec.CardID] = struct{}{}
			}
		}
		for _, rec := range s.devicePresentation.records {
			if rec.Device.AgentID == resourceID {
				if eq := canonicalModemEquipmentID(rec.Device); eq != "" {
					equipSet[eq] = struct{}{}
				}
				if rec.Device.Modem != nil && rec.Device.Modem.SIM.ICCID != "" {
					cardSet[rec.Device.Modem.SIM.ICCID] = struct{}{}
				}
			}
		}
		for _, line := range catalogSnap.Lines {
			if line.Deleted {
				continue
			}
			if _, ok := cardSet[line.CardID]; ok {
				affectedLines[line.ID] = struct{}{}
			} else if _, ok := equipSet[line.SIM.IMEI]; ok {
				affectedLines[line.ID] = struct{}{}
			}
		}
	}

	if s.readerDetachJournal != nil && s.readerDetachJournal.hasPendingForAgentOrLines(relatedAgentID, affectedLines) {
		return ErrResourceBusy
	}
	for lineID := range affectedLines {
		busy, busyErr := lineBusy(lineID)
		if busyErr != nil || busy {
			return ErrResourceBusy
		}
	}
	return nil
}

func (s *Server) mutateResourceLifecycle(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Cache-Control", "no-store")
	if request.URL.RawQuery != "" {
		http.NotFound(response, request)
		return
	}
	if s.devicePresentation == nil {
		writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "device_presentation_unavailable"})
		return
	}
	var input struct {
		Action string `json:"action"`
		Label  string `json:"label,omitempty"`
	}
	if httpx.DecodeStrictJSON(response, request, 1024, &input) != nil {
		return
	}
	kind := strings.TrimSpace(request.PathValue("kind"))
	resourceID := strings.TrimSpace(request.PathValue("resourceID"))
	action := strings.TrimSpace(input.Action)
	if action == "" || resourceID == "" {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_resource_lifecycle_request"})
		return
	}
	if action != "set_label" && input.Label != "" {
		writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_resource_lifecycle_request"})
		return
	}
	switch kind {
	case "cards", "euiccs", "modems", "agents":
	default:
		writeJSON(response, http.StatusNotFound, map[string]string{"code": "unknown_resource_kind"})
		return
	}

	s.lifecycleMutateMu.Lock()
	defer s.lifecycleMutateMu.Unlock()

	// Sync latest live state before checking online/busy invariants; abort on sync failure.
	if _, err := s.currentDevices(); err != nil {
		writeLifecycleSyncError(response, err)
		return
	}
	now := s.now().UTC()
	liveCards, liveEUICCs, liveEquipment, liveAgents := s.liveResourceSets(now)

	var verifyBeforeCommit func() error
	if action == "confirm_remove" {
		verifyBeforeCommit = func() error {
			if err := s.checkConfirmRemoveSafeLocked(kind, resourceID); err != nil {
				return err
			}
			if s.lifecycleAfterVerifyHook != nil {
				s.lifecycleAfterVerifyHook()
			}
			return nil
		}
	}
	if s.lifecycleBeforeCommitHook != nil {
		s.lifecycleBeforeCommitHook()
	}

	var (
		result any
		err    error
	)
	switch kind {
	case "cards":
		_, isLive := liveCards[resourceID]
		knownInCatalog := false
		if s.catalog != nil {
			snap, snapErr := s.catalog.Snapshot()
			if snapErr != nil {
				writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "catalog_unavailable"})
				return
			}
			for _, line := range snap.Lines {
				if !line.Deleted && line.CardID == resourceID {
					knownInCatalog = true
					break
				}
			}
		}
		result, err = s.devicePresentation.mutateCardLifecycle(resourceID, action, isLive, knownInCatalog, now, verifyBeforeCommit)
	case "euiccs":
		_, isLive := liveEUICCs[resourceID]
		result, err = s.devicePresentation.mutateEUICCLifecycle(resourceID, action, input.Label, isLive, now, verifyBeforeCommit)
	case "modems":
		isLive := false
		if _, ok := liveEquipment[resourceID]; ok {
			isLive = true
		} else {
			s.devicePresentation.mu.RLock()
			if rec, ok := s.devicePresentation.records[resourceID]; ok {
				if _, eqLive := liveEquipment[canonicalModemEquipmentID(rec.Device)]; eqLive || rec.Live {
					isLive = true
				}
			}
			s.devicePresentation.mu.RUnlock()
		}
		result, err = s.devicePresentation.mutateModemLifecycle(resourceID, action, isLive, now, verifyBeforeCommit)
	case "agents":
		_, isLive := liveAgents[resourceID]
		knownInMetadata := false
		if s.agentMetadata != nil {
			lbl, reg, notes := s.agentMetadata.AgentMetadataFor(resourceID)
			knownInMetadata = lbl != "" || reg != "" || notes != ""
		}
		result, err = s.devicePresentation.mutateAgentLifecycle(resourceID, action, isLive, knownInMetadata, now, verifyBeforeCommit)
	}

	if err != nil {
		switch {
		case errors.Is(err, ErrInvalidLifecycleInput):
			writeJSON(response, http.StatusBadRequest, map[string]string{"code": "invalid_resource_lifecycle_request"})
		case errors.Is(err, ErrResourceNotFound):
			writeJSON(response, http.StatusNotFound, map[string]string{"code": "resource_not_found"})
		case errors.Is(err, ErrResourceOnline):
			writeJSON(response, http.StatusConflict, map[string]string{"code": "resource_online"})
		case errors.Is(err, ErrResourceBusy):
			writeJSON(response, http.StatusConflict, map[string]string{"code": "resource_active_operation"})
		case errors.Is(err, ErrCatalogUnavailable):
			writeJSON(response, http.StatusServiceUnavailable, map[string]string{"code": "catalog_unavailable"})
		default:
			writeJSON(response, http.StatusInternalServerError, map[string]string{"code": "resource_lifecycle_write_failed"})
		}
		return
	}
	writeJSON(response, http.StatusOK, map[string]any{
		"ok":             true,
		"kind":           kind,
		"resource_id":    resourceID,
		"action":         action,
		"data_preserved": true,
		"record":         result,
	})
}
