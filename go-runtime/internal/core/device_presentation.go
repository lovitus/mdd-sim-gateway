package core

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/agentlink"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltsnapshot"
	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	bolt "go.etcd.io/bbolt"
)

var devicePresentationBucket = []byte("device-presentation-v1")
var ErrDevicePresentationChanged = errors.New("device presentation changed or device is online")

// DevicePresentation preserves the customized MDD device_state.py hide/unhide
// semantics. These records are observations only, never routing or desired state.
type DevicePresentation struct {
	db      *bolt.DB
	mu      sync.RWMutex
	records map[string]devicePresentationRecord
	rev     atomic.Uint64
}
type devicePresentationRecord struct {
	Device  DeviceProjection `json:"device"`
	Version string           `json:"version"`
	SeenAt  time.Time        `json:"seen_at"`
	Live    bool             `json:"live"`
	Hidden  bool             `json:"hidden"`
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
	if err = db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists(devicePresentationBucket)
		if err != nil {
			return err
		}
		return bucket.ForEach(func(key, value []byte) error {
			var record devicePresentationRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return err
			}
			if record.Device.ID != string(key) || record.Version == "" {
				return errors.New("invalid stored device presentation")
			}
			records[string(key)] = cloneDevicePresentationRecord(record)
			return nil
		})
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &DevicePresentation{db: db, records: records}, nil
}
func (store *DevicePresentation) Close() error            { return store.db.Close() }
func (store *DevicePresentation) Backup() ([]byte, error) { return boltsnapshot.Read(store.db) }
func (store *DevicePresentation) Revision() uint64        { return store.rev.Load() }

func (store *DevicePresentation) project(snapshot DeviceSnapshot) (DeviceSnapshot, error) {
	type liveEntry struct {
		device  DeviceProjection
		version string
	}
	live := make(map[string]liveEntry, len(snapshot.Devices))
	for _, device := range snapshot.Devices {
		if device.ID == "" || device.ObservedOnly {
			return DeviceSnapshot{}, errors.New("invalid live device presentation")
		}
		if _, dup := live[device.ID]; dup {
			return DeviceSnapshot{}, errors.New("invalid live device presentation")
		}
		payload, err := json.Marshal(device)
		if err != nil {
			return DeviceSnapshot{}, err
		}
		hash := sha256.Sum256(payload)
		live[device.ID] = liveEntry{
			device:  device,
			version: hex.EncodeToString(hash[:]),
		}
	}

	needsWrite := func(records map[string]devicePresentationRecord) bool {
		for id, entry := range live {
			rec, ok := records[id]
			if !ok || rec.Version != entry.version || !rec.Live || rec.Hidden {
				return true
			}
		}
		for id, rec := range records {
			if rec.Live {
				if _, ok := live[id]; !ok {
					return true
				}
			}
		}
		return false
	}

	store.mu.RLock()
	if !needsWrite(store.records) {
		result := buildDevicePresentationProjection(store.records, snapshot)
		store.mu.RUnlock()
		return result, nil
	}
	store.mu.RUnlock()

	store.mu.Lock()
	defer store.mu.Unlock()
	if !needsWrite(store.records) {
		return buildDevicePresentationProjection(store.records, snapshot), nil
	}

	nextRecords := make(map[string]devicePresentationRecord, len(store.records)+len(live))
	for id, record := range store.records {
		nextRecords[id] = cloneDevicePresentationRecord(record)
	}
	err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(devicePresentationBucket)
		for id, entry := range live {
			prior, ok := nextRecords[id]
			if ok && prior.Version == entry.version && prior.Live && !prior.Hidden {
				continue
			}
			seenAt := entry.device.LastObservedAt
			if seenAt.IsZero() {
				seenAt = snapshot.At
			}
			record := devicePresentationRecord{
				Device:  cloneDeviceProjection(entry.device),
				Version: entry.version,
				SeenAt:  seenAt,
				Live:    true,
			}
			encoded, err := json.Marshal(record)
			if err != nil {
				return err
			}
			if err := bucket.Put([]byte(id), encoded); err != nil {
				return err
			}
			nextRecords[id] = record
		}
		for id, record := range nextRecords {
			if _, isLive := live[id]; !isLive && record.Live {
				record.Live = false
				encoded, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if err := bucket.Put([]byte(id), encoded); err != nil {
					return err
				}
				nextRecords[id] = record
			}
		}
		return nil
	})
	if err != nil {
		return DeviceSnapshot{}, err
	}
	store.records = nextRecords
	store.rev.Add(1)
	return buildDevicePresentationProjection(store.records, snapshot), nil
}

func buildDevicePresentationProjection(records map[string]devicePresentationRecord, snapshot DeviceSnapshot) DeviceSnapshot {
	result := snapshot
	result.Devices = make([]DeviceProjection, 0, len(records))
	for _, record := range records {
		if record.Hidden {
			continue
		}
		device := cloneDeviceProjection(record.Device)
		device.ObservationVersion = record.Version
		device.LastObservedAt = record.SeenAt
		if !record.Live {
			device.ObservedOnly = true
			device.Condition = "offline"
			device.Code = "last_observed_device_offline"
			device.ProcessGeneration = ""
			for i := range device.Endpoints {
				device.Endpoints[i].OperationCandidate = false
			}
		}
		result.Devices = append(result.Devices, device)
	}
	sort.Slice(result.Devices, func(i, j int) bool { return result.Devices[i].ID < result.Devices[j].ID })
	return result
}

func (store *DevicePresentation) hide(id, version string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	var updatedRecord *devicePresentationRecord
	err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(devicePresentationBucket)
		payload := bucket.Get([]byte(id))
		if payload == nil {
			return ErrDevicePresentationChanged
		}
		var record devicePresentationRecord
		if err := json.Unmarshal(payload, &record); err != nil {
			return err
		}
		if record.Live || record.Version != version {
			return ErrDevicePresentationChanged
		}
		record.Hidden = true
		next, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if bytes.Equal(payload, next) {
			return nil
		}
		if err := bucket.Put([]byte(id), next); err != nil {
			return err
		}
		cloned := cloneDevicePresentationRecord(record)
		updatedRecord = &cloned
		return nil
	})
	if err != nil {
		return err
	}
	if updatedRecord != nil {
		store.records[id] = *updatedRecord
		store.rev.Add(1)
	}
	return nil
}

func cloneDevicePresentationRecord(record devicePresentationRecord) devicePresentationRecord {
	record.Device = cloneDeviceProjection(record.Device)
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
	decoder := json.NewDecoder(http.MaxBytesReader(response, request.Body, 1024))
	decoder.DisallowUnknownFields()
	if request.URL.RawQuery != "" || decoder.Decode(&input) != nil || decoder.Decode(&struct{}{}) != io.EOF || len(input.ExpectedObservation) != 64 {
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
