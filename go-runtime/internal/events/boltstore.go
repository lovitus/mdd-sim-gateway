package events

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/state"
	bolt "go.etcd.io/bbolt"
)

const (
	BoltSchemaVersion uint64 = 1

	DefaultMaxRecordsPerLine     = 500
	DefaultMaxTotalRecords       = 10_000
	DefaultMaxRecordAge          = 30 * 24 * time.Hour
	DefaultCompactThresholdBytes = int64(32 << 20)

	defaultPruneEveryWrites = 256
	expiredStopStreak       = 64
)

var (
	ErrEventIDConflict = errors.New("event ID already belongs to a different event")
	ErrOlderCheckpoint = errors.New("producer checkpoint sequence is older than current")
	ErrStoreSchema     = errors.New("unsupported event store schema")
)

var (
	bucketMetadata    = []byte("metadata")
	bucketBindings    = []byte("producer_bindings")
	bucketStreams     = []byte("generation_streams")
	bucketRecords     = []byte("records")
	bucketEventIDs    = []byte("event_ids")
	bucketCheckpoints = []byte("producer_checkpoints")
	bucketPurgedLines = []byte("purged_lines_v1")
	keySchema         = []byte("schema_version")
)

type retentionPolicy struct {
	maxRecordsPerLine     int
	maxTotalRecords       int
	maxRecordAge          time.Duration
	compactThresholdBytes int64
	pruneEveryWrites      int
	pageSize              int
	now                   func() time.Time
}

func defaultRetentionPolicy() retentionPolicy {
	return retentionPolicy{
		maxRecordsPerLine:     DefaultMaxRecordsPerLine,
		maxTotalRecords:       DefaultMaxTotalRecords,
		maxRecordAge:          DefaultMaxRecordAge,
		compactThresholdBytes: DefaultCompactThresholdBytes,
		pruneEveryWrites:      defaultPruneEveryWrites,
		now:                   time.Now,
	}
}

func (p retentionPolicy) normalized() retentionPolicy {
	if p.maxRecordsPerLine <= 0 {
		p.maxRecordsPerLine = DefaultMaxRecordsPerLine
	}
	if p.maxTotalRecords <= 0 {
		p.maxTotalRecords = DefaultMaxTotalRecords
	}
	if p.maxRecordAge <= 0 {
		p.maxRecordAge = DefaultMaxRecordAge
	}
	if p.compactThresholdBytes <= 0 {
		p.compactThresholdBytes = DefaultCompactThresholdBytes
	}
	if p.pruneEveryWrites <= 0 {
		p.pruneEveryWrites = defaultPruneEveryWrites
	}
	if p.now == nil {
		p.now = time.Now
	}
	return p
}

// BoltStore durably binds producer generations and appends their accepted
// records. Activate is the trusted Core operation for replacing a binding and
// accepting its first event in one transaction. Producers use Accept after
// activation and cannot authorize themselves.
type BoltStore struct {
	path                  string
	lockTimeout           time.Duration
	availabilitySession   string
	mu                    sync.RWMutex
	db                    *bolt.DB
	closed                bool
	closeErr              error
	maxRecordBytes        int
	maxRecordsPerLine     int
	maxTotalRecords       int
	maxRecordAge          time.Duration
	compactThresholdBytes int64
	pruneEveryWrites      int
	pageSize              int
	now                   func() time.Time
	writesSincePrune      atomic.Int64
	lastCompactedBytes    atomic.Int64
	compactionCount       atomic.Int64
}

func OpenBoltStore(path string, lockTimeout time.Duration) (*BoltStore, error) {
	return openBoltStore(path, lockTimeout, defaultRetentionPolicy())
}

func openBoltStore(path string, lockTimeout time.Duration, policy retentionPolicy) (*BoltStore, error) {
	path = strings.TrimSpace(path)
	if path == "" || lockTimeout <= 0 {
		return nil, errors.New("invalid bbolt store configuration")
	}
	policy = policy.normalized()
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return nil, fmt.Errorf("stat bbolt store: %w", statErr)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: lockTimeout, PageSize: policy.pageSize})
	if err != nil {
		return nil, fmt.Errorf("open bbolt store: %w", err)
	}
	store := &BoltStore{
		path:                  path,
		lockTimeout:           lockTimeout,
		db:                    db,
		maxRecordBytes:        DefaultMaxRecordBytes,
		availabilitySession:   rand.Text(),
		maxRecordsPerLine:     policy.maxRecordsPerLine,
		maxTotalRecords:       policy.maxTotalRecords,
		maxRecordAge:          policy.maxRecordAge,
		compactThresholdBytes: policy.compactThresholdBytes,
		pruneEveryWrites:      policy.pruneEveryWrites,
		pageSize:              policy.pageSize,
		now:                   policy.now,
	}
	if err := store.initialize(); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	if !created {
		if err := store.CompactIfNeeded(store.now().UTC()); err != nil && !store.isUsable() {
			return nil, errors.Join(err, store.Close())
		}
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(fmt.Errorf("protect bbolt store: %w", err), store.Close())
	}
	if created {
		if err := syncParentDirectory(filepath.Dir(path)); err != nil {
			return nil, errors.Join(fmt.Errorf("sync bbolt parent directory: %w", err), store.Close())
		}
	}
	return store, nil
}

func (store *BoltStore) view(fn func(*bolt.Tx) error) error {
	if store == nil {
		return errors.New("event store is unavailable")
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.closed || store.db == nil {
		return errors.New("event store is closed")
	}
	return store.db.View(fn)
}

func (store *BoltStore) update(fn func(*bolt.Tx) error) error {
	if store == nil {
		return errors.New("event store is unavailable")
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.closed || store.db == nil {
		return errors.New("event store is closed")
	}
	return store.db.Update(fn)
}

func (store *BoltStore) initialize() error {
	return store.update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketMetadata, bucketBindings, bucketStreams, bucketRecords, bucketEventIDs, bucketCheckpoints, bucketPurgedLines, bucketAvailability} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return fmt.Errorf("create bucket %q: %w", name, err)
			}
		}
		metadata := tx.Bucket(bucketMetadata)
		stored := metadata.Get(keySchema)
		if stored == nil {
			return metadata.Put(keySchema, encodeUint64(BoltSchemaVersion))
		}
		if len(stored) != 8 || binary.BigEndian.Uint64(stored) != BoltSchemaVersion {
			return fmt.Errorf("%w: found %x, support %d", ErrStoreSchema, stored, BoltSchemaVersion)
		}
		return nil
	})
}

func (store *BoltStore) Close() error {
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.closed {
		return store.closeErr
	}
	store.closed = true
	if store.db != nil {
		store.closeErr = store.db.Close()
	}
	return store.closeErr
}

// Activate atomically replaces the role binding and persists its first event.
// Only the trusted Core coordinator may expose this operation.
func (store *BoltStore) Activate(event Event, receivedAt time.Time) (Record, error) {
	return store.append(event, receivedAt, true)
}

// Accept persists an event only when its exact producer and generation match
// the current durable binding.
func (store *BoltStore) Accept(event Event, receivedAt time.Time) (Record, error) {
	return store.append(event, receivedAt, false)
}

func (store *BoltStore) append(event Event, receivedAt time.Time, activate bool) (Record, error) {
	if err := validateEvent(event); err != nil || receivedAt.IsZero() {
		if err != nil {
			return Record{}, err
		}
		return Record{}, ErrInvalidEvent
	}
	receivedAt = receivedAt.UTC()
	var accepted Record
	var triggerCompact, checkFileSize bool
	err := store.update(func(tx *bolt.Tx) error {
		var appended bool
		var err error
		accepted, appended, err = store.appendEventTx(tx, event, receivedAt, activate)
		if err != nil {
			return err
		}
		if appended {
			triggerCompact, checkFileSize, err = store.maybePruneInTx(tx, 1, receivedAt)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Record{}, err
	}
	if err := store.maybeCompactAfterWrite(receivedAt, triggerCompact, checkFileSize); err != nil {
		return Record{}, err
	}
	return accepted, nil
}

// AcceptSnapshot atomically persists changed layer events and overwrites one
// complete-snapshot checkpoint. The first snapshot of a generation activates
// its durable producer binding; later snapshots cannot revive an old one.
func (store *BoltStore) AcceptSnapshot(events []Event, checkpoint ProducerCheckpoint) ([]Record, ProducerCheckpoint, error) {
	if err := checkpoint.Validate(); err != nil {
		return nil, ProducerCheckpoint{}, err
	}
	checkpoint.LineID = strings.TrimSpace(checkpoint.LineID)
	checkpoint.ProducerID = strings.TrimSpace(checkpoint.ProducerID)
	checkpoint.Generation = strings.TrimSpace(checkpoint.Generation)
	checkpoint.ObservedAt = checkpoint.ObservedAt.UTC()
	checkpoint.ReceivedAt = checkpoint.ReceivedAt.UTC()
	seenLayers := make(map[string]struct{}, len(events))
	checkpointLayers := make(map[state.Layer]struct{}, len(checkpoint.Layers))
	for _, layer := range checkpoint.Layers {
		checkpointLayers[layer] = struct{}{}
	}
	for _, event := range events {
		if err := validateEvent(event); err != nil || event.LineID != checkpoint.LineID ||
			event.ProducerRole != checkpoint.ProducerRole || event.ProducerID != checkpoint.ProducerID ||
			event.Generation != checkpoint.Generation || event.Sequence != checkpoint.Sequence {
			return nil, ProducerCheckpoint{}, ErrInvalidEvent
		}
		if _, covered := checkpointLayers[event.Layer]; !covered {
			return nil, ProducerCheckpoint{}, ErrInvalidEvent
		}
		if _, duplicate := seenLayers[string(event.Layer)]; duplicate {
			return nil, ProducerCheckpoint{}, ErrInvalidEvent
		}
		seenLayers[string(event.Layer)] = struct{}{}
	}

	accepted := make([]Record, 0, len(events))
	storedCheckpoint := checkpoint
	var triggerCompact, checkFileSize bool
	err := store.update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketPurgedLines).Get([]byte(checkpoint.LineID)) != nil {
			return errors.New("event line was permanently deleted")
		}
		binding := []byte(bindingKey(checkpoint.LineID, checkpoint.ProducerRole))
		fingerprint := checkpointFingerprint(checkpoint)
		expected := tx.Bucket(bucketBindings).Get(binding)
		activate := !bytes.Equal(expected, []byte(fingerprint))
		if activate && len(events) != len(checkpoint.Layers) {
			return ErrUnauthorizedProducer
		}
		appendedCount := 0
		for index, event := range events {
			record, appended, err := store.appendEventTx(tx, event, checkpoint.ReceivedAt, activate && index == 0)
			if err != nil {
				return err
			}
			if appended {
				appendedCount++
			}
			accepted = append(accepted, record)
		}
		if !activate && !bytes.Equal(tx.Bucket(bucketBindings).Get(binding), []byte(fingerprint)) {
			return ErrUnauthorizedProducer
		}
		checkpoints := tx.Bucket(bucketCheckpoints)
		key := binding
		if encoded := checkpoints.Get(key); encoded != nil {
			current, err := decodeCheckpoint(encoded, store.maxRecordBytes)
			if err != nil {
				return err
			}
			if checkpointFingerprint(current) == fingerprint {
				if checkpoint.Sequence < current.Sequence {
					return ErrOlderCheckpoint
				}
				if checkpoint.Sequence == current.Sequence {
					if checkpoint.ObservedAt != current.ObservedAt || !reflect.DeepEqual(checkpoint.Layers, current.Layers) {
						return ErrEventIDConflict
					}
					storedCheckpoint = current
					return nil
				}
			}
		}
		encoded, err := json.Marshal(checkpoint)
		if err != nil {
			return err
		}
		if len(encoded) > store.maxRecordBytes {
			return ErrInvalidEvent
		}
		if err := store.recordAvailabilityTx(tx, events, checkpoint); err != nil {
			return err
		}
		if err := checkpoints.Put(key, encoded); err != nil {
			return err
		}
		if appendedCount > 0 {
			triggerCompact, checkFileSize, err = store.maybePruneInTx(tx, appendedCount, checkpoint.ReceivedAt)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, ProducerCheckpoint{}, err
	}
	if err := store.maybeCompactAfterWrite(checkpoint.ReceivedAt, triggerCompact, checkFileSize); err != nil {
		return nil, ProducerCheckpoint{}, err
	}
	return accepted, storedCheckpoint, nil
}

func (store *BoltStore) appendEventTx(tx *bolt.Tx, event Event, receivedAt time.Time, activate bool) (Record, bool, error) {
	if tx.Bucket(bucketPurgedLines).Get([]byte(strings.TrimSpace(event.LineID))) != nil {
		return Record{}, false, errors.New("event line was permanently deleted")
	}
	bindings := tx.Bucket(bucketBindings)
	records := tx.Bucket(bucketRecords)
	eventIDs := tx.Bucket(bucketEventIDs)
	streams := tx.Bucket(bucketStreams)
	binding := []byte(bindingKey(strings.TrimSpace(event.LineID), event.ProducerRole))
	fingerprint := producerFingerprint(event)
	expected := bindings.Get(binding)

	if recordKey := eventIDs.Get([]byte(strings.TrimSpace(event.EventID))); recordKey != nil {
		if !bytes.Equal(expected, []byte(fingerprint)) {
			return Record{}, false, ErrUnauthorizedProducer
		}
		stored, err := decodeRecord(records.Get(recordKey), store.maxRecordBytes)
		if err != nil {
			return Record{}, false, err
		}
		if !reflect.DeepEqual(stored.Event, event) {
			return Record{}, false, ErrEventIDConflict
		}
		return stored, false, nil
	}

	if activate {
		if err := bindings.Put(binding, []byte(fingerprint)); err != nil {
			return Record{}, false, fmt.Errorf("replace producer binding: %w", err)
		}
	} else if !bytes.Equal(expected, []byte(fingerprint)) {
		return Record{}, false, ErrUnauthorizedProducer
	}

	streamKey := []byte(strings.TrimSpace(event.LineID) + "\x00" + string(event.Layer))
	clock, err := decodeClock(streams.Get(streamKey))
	if err != nil {
		return Record{}, false, err
	}
	epoch, err := assignEpoch(&clock, fingerprint)
	if err != nil {
		return Record{}, false, err
	}
	clockBytes, err := json.Marshal(clock)
	if err != nil {
		return Record{}, false, fmt.Errorf("encode generation clock: %w", err)
	}
	if err := streams.Put(streamKey, clockBytes); err != nil {
		return Record{}, false, fmt.Errorf("persist generation clock: %w", err)
	}

	accepted := Record{ReceivedAt: receivedAt, Epoch: epoch, Event: event}
	encoded, err := json.Marshal(accepted)
	if err != nil {
		return Record{}, false, fmt.Errorf("encode event record: %w", err)
	}
	if len(encoded) > store.maxRecordBytes {
		return Record{}, false, fmt.Errorf("%w: record exceeds %d bytes", ErrInvalidEvent, store.maxRecordBytes)
	}
	sequence, err := records.NextSequence()
	if err != nil {
		return Record{}, false, fmt.Errorf("allocate event record sequence: %w", err)
	}
	recordKey := encodeUint64(sequence)
	if err := records.Put(recordKey, encoded); err != nil {
		return Record{}, false, fmt.Errorf("persist event record: %w", err)
	}
	if err := eventIDs.Put([]byte(strings.TrimSpace(event.EventID)), recordKey); err != nil {
		return Record{}, false, fmt.Errorf("persist event ID: %w", err)
	}
	return accepted, true, nil
}

type LinePurger struct {
	store  *BoltStore
	replay *Replay
}

func NewLinePurger(store *BoltStore, replay *Replay) (*LinePurger, error) {
	if store == nil || replay == nil {
		return nil, errors.New("invalid event line purger")
	}
	return &LinePurger{store: store, replay: replay}, nil
}

func (purger *LinePurger) PurgeLine(lineID string) error {
	lineID = strings.TrimSpace(lineID)
	if lineID == "" {
		return errors.New("invalid event purge line identity")
	}
	err := purger.store.update(func(tx *bolt.Tx) error {
		recovery, err := readExitRecovery(tx, lineID)
		if err != nil && !errors.Is(err, ErrExitRecoveryDeleted) {
			return err
		}
		if recovery.Ledger.Selection.Pending() {
			return ErrExitRecoveryPending
		}
		if err := purgeExitNotices(tx, lineID); err != nil {
			return err
		}
		if err := tx.Bucket(bucketPurgedLines).Put([]byte(lineID), []byte{1}); err != nil {
			return err
		}
		if err := tx.Bucket(bucketAvailability).Delete([]byte(lineID)); err != nil {
			return err
		}
		if err := tx.Bucket(bucketMetadata).Delete(exitRecoveryKey(lineID)); err != nil {
			return err
		}
		records, ids := tx.Bucket(bucketRecords), tx.Bucket(bucketEventIDs)
		var recordKeys, eventIDs [][]byte
		if err := records.ForEach(func(key, value []byte) error {
			record, err := decodeRecord(value, purger.store.maxRecordBytes)
			if err != nil {
				return err
			}
			if record.Event.LineID == lineID {
				recordKeys = append(recordKeys, append([]byte(nil), key...))
				eventIDs = append(eventIDs, []byte(record.Event.EventID))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, key := range recordKeys {
			if err := records.Delete(key); err != nil {
				return err
			}
		}
		for _, key := range eventIDs {
			if err := ids.Delete(key); err != nil {
				return err
			}
		}
		prefix := []byte(lineID + "\x00")
		for _, name := range [][]byte{bucketBindings, bucketStreams, bucketCheckpoints} {
			bucket := tx.Bucket(name)
			cursor := bucket.Cursor()
			var keys [][]byte
			for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
				keys = append(keys, append([]byte(nil), key...))
			}
			for _, key := range keys {
				if err := bucket.Delete(key); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	purger.replay.RemoveLine(lineID)
	return nil
}

func (store *BoltStore) ReplayInto(replay *Replay) error {
	if replay == nil {
		return ErrInvalidEvent
	}
	return store.view(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(bucketRecords).Cursor()
		index := 0
		for _, value := cursor.First(); value != nil; _, value = cursor.Next() {
			index++
			record, err := decodeRecord(value, store.maxRecordBytes)
			if err != nil {
				return fmt.Errorf("stored record %d: %w", index, err)
			}
			if _, err := replay.Apply(record); err != nil {
				return fmt.Errorf("apply stored record %d: %w", index, err)
			}
		}
		checkpoints := tx.Bucket(bucketCheckpoints).Cursor()
		index = 0
		for _, value := checkpoints.First(); value != nil; _, value = checkpoints.Next() {
			index++
			checkpoint, err := decodeCheckpoint(value, store.maxRecordBytes)
			if err != nil {
				return fmt.Errorf("stored checkpoint %d: %w", index, err)
			}
			if err := replay.Confirm(checkpoint); err != nil {
				return fmt.Errorf("apply stored checkpoint %d: %w", index, err)
			}
		}
		return nil
	})
}

func (store *BoltStore) ExportJSONLines(writer io.Writer) error {
	if writer == nil {
		return errors.New("event export writer is nil")
	}
	return store.view(func(tx *bolt.Tx) error {
		cursor := tx.Bucket(bucketRecords).Cursor()
		for _, value := cursor.First(); value != nil; _, value = cursor.Next() {
			if len(value) > store.maxRecordBytes {
				return fmt.Errorf("stored record exceeds %d bytes", store.maxRecordBytes)
			}
			line := append(append([]byte(nil), value...), '\n')
			written, err := writer.Write(line)
			if err != nil {
				return fmt.Errorf("export event record: %w", err)
			}
			if written != len(line) {
				return fmt.Errorf("export event record: %w", io.ErrShortWrite)
			}
		}
		return nil
	})
}

func (store *BoltStore) Count() (uint64, error) {
	var count uint64
	err := store.view(func(tx *bolt.Tx) error {
		count = uint64(tx.Bucket(bucketRecords).Stats().KeyN)
		return nil
	})
	return count, err
}

// CompactIfNeeded runs single-pass streaming compaction into a sibling file and
// atomically swaps it in when the store exceeds compactThresholdBytes or twice
// maxTotalRecords. All non-record buckets are preserved verbatim (with
// generation_streams Seen trimmed to maxTrackedGenerations).
func (store *BoltStore) CompactIfNeeded(now time.Time) error {
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.compactIfNeededLocked(now)
}

func (store *BoltStore) compactIfNeededLocked(now time.Time) error {
	if store.closed || store.db == nil {
		return nil
	}
	needsCompact, err := store.needsCompactionLocked()
	if err != nil || !needsCompact {
		return err
	}
	if now.IsZero() {
		now = store.now().UTC()
	} else {
		now = now.UTC()
	}
	return store.compactLocked(now)
}

func (store *BoltStore) isUsable() bool {
	if store == nil {
		return false
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	return !store.closed && store.db != nil
}

func (store *BoltStore) exceedsCompactSizeLocked(fileSize int64) bool {
	if fileSize <= store.compactThresholdBytes {
		return false
	}
	last := store.lastCompactedBytes.Load()
	if last <= 0 {
		return true
	}
	// Require substantial growth above the post-compaction baseline so bbolt's
	// CoW shadow pages, power-of-2 mmap jumps (e.g. 512 KiB -> 1 MiB -> 2 MiB on
	// 4 KiB Linux pages), 16 MiB AllocSize chunks, and in-tx freelist recycling
	// plateau in steady state without re-compacting every prune cycle.
	growthTarget := last * 4
	if minHeadroom := last + store.compactThresholdBytes*2; minHeadroom > growthTarget {
		growthTarget = minHeadroom
	}
	var freeBytes int64
	if store.db != nil {
		if info := store.db.Info(); info != nil && info.PageSize > 0 {
			stats := store.db.Stats()
			freeBytes = int64(stats.FreePageN+stats.PendingPageN) * int64(info.PageSize)
		}
	}
	if fileSize > growthTarget && freeBytes >= fileSize/2 {
		return true
	}
	// Reclaim disk space if the live working set shrank drastically (e.g. old
	// records aged out after 30 days) leaving >= 75% of the file and at least
	// compactThresholdBytes in free pages.
	if freeBytes >= (fileSize*3)/4 && freeBytes >= store.compactThresholdBytes {
		return true
	}
	return false
}

func (store *BoltStore) shouldCheckCompact() bool {
	if store == nil {
		return false
	}
	info, err := os.Stat(store.path)
	if err != nil {
		return false
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.closed || store.db == nil {
		return false
	}
	return store.exceedsCompactSizeLocked(info.Size())
}

func (store *BoltStore) needsCompactionLocked() (bool, error) {
	info, err := os.Stat(store.path)
	if err != nil {
		return false, fmt.Errorf("stat bbolt store: %w", err)
	}
	if store.exceedsCompactSizeLocked(info.Size()) {
		return true, nil
	}
	var keyN int
	if err := store.db.View(func(tx *bolt.Tx) error {
		if records := tx.Bucket(bucketRecords); records != nil {
			keyN = records.Stats().KeyN
		}
		return nil
	}); err != nil {
		return false, err
	}
	return keyN > store.maxTotalRecords*2, nil
}

func (store *BoltStore) maybePruneInTx(tx *bolt.Tx, appended int, receivedAt time.Time) (triggerCompact bool, checkFileSize bool, err error) {
	nextWrites := store.writesSincePrune.Load() + int64(appended)
	if store.pruneEveryWrites <= 0 || nextWrites < int64(store.pruneEveryWrites) {
		store.writesSincePrune.Store(nextWrites)
		return false, false, nil
	}
	keyN := tx.Bucket(bucketRecords).Stats().KeyN
	if keyN > store.maxTotalRecords*2 {
		store.writesSincePrune.Store(0)
		return true, false, nil
	}
	if err := store.pruneRecordsTx(tx, receivedAt); err != nil {
		return false, false, err
	}
	store.writesSincePrune.Store(0)
	return false, true, nil
}

func (store *BoltStore) maybeCompactAfterWrite(receivedAt time.Time, triggerCompact, checkFileSize bool) error {
	if !triggerCompact && !checkFileSize {
		return nil
	}
	if !triggerCompact && !store.shouldCheckCompact() {
		return nil
	}
	if err := store.CompactIfNeeded(receivedAt); err != nil && !store.isUsable() {
		return err
	}
	return nil
}

type recordRetentionMeta struct {
	ReceivedAt time.Time `json:"received_at"`
	Epoch      uint64    `json:"epoch"`
	Event      struct {
		EventID  string      `json:"event_id"`
		LineID   string      `json:"line_id"`
		Layer    state.Layer `json:"layer"`
		Sequence uint64      `json:"sequence"`
	} `json:"event"`
}

type retainedRecord struct {
	key     uint64
	eventID string
}

type pinnedRecord struct {
	index      int
	epoch      uint64
	sequence   uint64
	pinnedOnly bool
}

// selectRetainedRecords scans bucketRecords backwards from cursor.Last() and
// returns retained record keys in ascending sequence order. It always pins the
// winning record per (LineID, Layer) regardless of age/count budgets so
// ReplayInto produces bit-for-bit identical LineProjections, and stops scanning
// immediately once all known generation streams are pinned and either the
// global record cap or the age cutoff streak has been reached.
func (store *BoltStore) selectRetainedRecords(tx *bolt.Tx, now time.Time) ([]retainedRecord, error) {
	records := tx.Bucket(bucketRecords)
	if records == nil {
		return nil, nil
	}
	totalKeys := records.Stats().KeyN
	if totalKeys == 0 {
		return nil, nil
	}

	streamKeys := make(map[string]struct{})
	if streams := tx.Bucket(bucketStreams); streams != nil {
		if err := streams.ForEach(func(k, _ []byte) error {
			streamKeys[string(k)] = struct{}{}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	remainingStreams := len(streamKeys)

	maxPerLine := store.maxRecordsPerLine
	if maxPerLine <= 0 {
		maxPerLine = DefaultMaxRecordsPerLine
	}
	maxTotal := store.maxTotalRecords
	if maxTotal <= 0 {
		maxTotal = DefaultMaxTotalRecords
	}
	var cutoff time.Time
	if store.maxRecordAge > 0 {
		if now.IsZero() {
			now = store.now().UTC()
		}
		cutoff = now.UTC().Add(-store.maxRecordAge)
	}

	lineCounts := make(map[string]int)
	pinned := make(map[string]pinnedRecord, len(streamKeys))
	initialCap := totalKeys
	if initialCap > maxTotal+len(streamKeys) {
		initialCap = maxTotal + len(streamKeys)
	}
	retained := make([]retainedRecord, 0, initialCap)
	budgetKept := 0
	consecutiveExpired := 0

	cursor := records.Cursor()
	for k, v := cursor.Last(); k != nil; k, v = cursor.Prev() {
		if len(k) != 8 {
			return nil, fmt.Errorf("%w: invalid record key length %d", ErrInvalidEvent, len(k))
		}
		var meta recordRetentionMeta
		if err := json.Unmarshal(v, &meta); err != nil {
			return nil, fmt.Errorf("decode stored record metadata: %w", err)
		}
		lineID := strings.TrimSpace(meta.Event.LineID)
		eventID := strings.TrimSpace(meta.Event.EventID)
		streamKey := lineID + "\x00" + string(meta.Event.Layer)
		recKey := binary.BigEndian.Uint64(k)

		expired := !cutoff.IsZero() && meta.ReceivedAt.Before(cutoff)
		if expired {
			consecutiveExpired++
		} else {
			consecutiveExpired = 0
		}

		withinBudget := !expired && budgetKept < maxTotal && lineCounts[lineID] < maxPerLine

		prevPin, hasPin := pinned[streamKey]
		needsPin := !hasPin ||
			meta.Epoch > prevPin.epoch ||
			(meta.Epoch == prevPin.epoch && meta.Event.Sequence > prevPin.sequence)

		if withinBudget || needsPin {
			if !hasPin {
				if _, expected := streamKeys[streamKey]; expected {
					remainingStreams--
				}
			}
			if needsPin && hasPin && prevPin.pinnedOnly {
				retained[prevPin.index] = retainedRecord{key: recKey, eventID: eventID}
				pinned[streamKey] = pinnedRecord{
					index:      prevPin.index,
					epoch:      meta.Epoch,
					sequence:   meta.Event.Sequence,
					pinnedOnly: !withinBudget,
				}
				if withinBudget {
					lineCounts[lineID]++
					budgetKept++
				}
			} else {
				idx := len(retained)
				retained = append(retained, retainedRecord{key: recKey, eventID: eventID})
				if needsPin {
					pinned[streamKey] = pinnedRecord{
						index:      idx,
						epoch:      meta.Epoch,
						sequence:   meta.Event.Sequence,
						pinnedOnly: !withinBudget,
					}
				}
				if withinBudget {
					lineCounts[lineID]++
					budgetKept++
				}
			}
		}

		if remainingStreams == 0 && (budgetKept >= maxTotal || (!cutoff.IsZero() && consecutiveExpired >= expiredStopStreak)) {
			break
		}
	}

	sort.Slice(retained, func(i, j int) bool { return retained[i].key < retained[j].key })
	return retained, nil
}

func (store *BoltStore) pruneRecordsTx(tx *bolt.Tx, now time.Time) error {
	retained, err := store.selectRetainedRecords(tx, now)
	if err != nil {
		return err
	}
	records := tx.Bucket(bucketRecords)
	if records == nil || len(retained) >= records.Stats().KeyN {
		return nil
	}
	keep := make(map[uint64]struct{}, len(retained))
	for _, item := range retained {
		keep[item.key] = struct{}{}
	}
	eventIDs := tx.Bucket(bucketEventIDs)
	type toDelete struct {
		recordKey []byte
		eventID   []byte
	}
	var victims []toDelete
	if err := records.ForEach(func(k, v []byte) error {
		if len(k) != 8 {
			return nil
		}
		if _, ok := keep[binary.BigEndian.Uint64(k)]; ok {
			return nil
		}
		var meta recordRetentionMeta
		if err := json.Unmarshal(v, &meta); err != nil {
			return fmt.Errorf("decode pruned record metadata: %w", err)
		}
		victims = append(victims, toDelete{
			recordKey: append([]byte(nil), k...),
			eventID:   []byte(strings.TrimSpace(meta.Event.EventID)),
		})
		return nil
	}); err != nil {
		return err
	}
	for _, victim := range victims {
		if err := records.Delete(victim.recordKey); err != nil {
			return err
		}
		if len(victim.eventID) > 0 && bytes.Equal(eventIDs.Get(victim.eventID), victim.recordKey) {
			if err := eventIDs.Delete(victim.eventID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (store *BoltStore) compactLocked(now time.Time) error {
	if store.closed || store.db == nil {
		return nil
	}
	compactPath := store.path + ".compact"
	if err := os.Remove(compactPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale compact store: %w", err)
	}
	dstDB, err := bolt.Open(compactPath, 0o600, &bolt.Options{Timeout: store.lockTimeout, PageSize: store.pageSize, NoSync: true})
	if err != nil {
		return fmt.Errorf("open compact bbolt store: %w", err)
	}
	cleanupDst := func() {
		_ = dstDB.Close()
		_ = os.Remove(compactPath)
	}

	err = store.db.View(func(srcTx *bolt.Tx) error {
		retained, err := store.selectRetainedRecords(srcTx, now)
		if err != nil {
			return err
		}
		return dstDB.Update(func(dstTx *bolt.Tx) error {
			if err := srcTx.ForEach(func(name []byte, srcBucket *bolt.Bucket) error {
				if bytes.Equal(name, bucketRecords) || bytes.Equal(name, bucketEventIDs) {
					return nil
				}
				dstBucket, err := dstTx.CreateBucketIfNotExists(name)
				if err != nil {
					return fmt.Errorf("create compact bucket %q: %w", name, err)
				}
				if bytes.Equal(name, bucketStreams) {
					return copyStreamsBucketTrimmed(srcBucket, dstBucket)
				}
				return copyBucketVerbatim(srcBucket, dstBucket)
			}); err != nil {
				return err
			}

			dstRecords, err := dstTx.CreateBucketIfNotExists(bucketRecords)
			if err != nil {
				return fmt.Errorf("create compact records bucket: %w", err)
			}
			dstRecords.FillPercent = 0.9
			dstEventIDs, err := dstTx.CreateBucketIfNotExists(bucketEventIDs)
			if err != nil {
				return fmt.Errorf("create compact event_ids bucket: %w", err)
			}
			srcRecords := srcTx.Bucket(bucketRecords)
			var maxSeq uint64
			if srcRecords != nil {
				maxSeq = srcRecords.Sequence()
			}
			for _, item := range retained {
				keyBytes := encodeUint64(item.key)
				value := srcRecords.Get(keyBytes)
				if value == nil {
					continue
				}
				if err := dstRecords.Put(keyBytes, value); err != nil {
					return fmt.Errorf("write compact record: %w", err)
				}
				if item.eventID != "" {
					if err := dstEventIDs.Put([]byte(item.eventID), keyBytes); err != nil {
						return fmt.Errorf("write compact event ID: %w", err)
					}
				}
				if item.key > maxSeq {
					maxSeq = item.key
				}
			}
			if err := dstRecords.SetSequence(maxSeq); err != nil {
				return fmt.Errorf("set compact records sequence: %w", err)
			}
			if srcEventIDs := srcTx.Bucket(bucketEventIDs); srcEventIDs != nil {
				if err := dstEventIDs.SetSequence(srcEventIDs.Sequence()); err != nil {
					return fmt.Errorf("set compact event_ids sequence: %w", err)
				}
			}
			return nil
		})
	})
	if err != nil {
		cleanupDst()
		return err
	}
	if err := dstDB.Sync(); err != nil {
		cleanupDst()
		return fmt.Errorf("sync compact bbolt store: %w", err)
	}
	if err := dstDB.Close(); err != nil {
		_ = os.Remove(compactPath)
		return fmt.Errorf("close compact bbolt store: %w", err)
	}
	if err := os.Chmod(compactPath, 0o600); err != nil {
		_ = os.Remove(compactPath)
		return fmt.Errorf("protect compact bbolt store: %w", err)
	}

	oldDB := store.db
	store.db = nil
	if err := oldDB.Close(); err != nil {
		_ = os.Remove(compactPath)
		if reopened, reopenErr := bolt.Open(store.path, 0o600, &bolt.Options{Timeout: store.lockTimeout, PageSize: store.pageSize}); reopenErr == nil {
			store.db = reopened
		}
		return fmt.Errorf("close source bbolt store for compaction: %w", err)
	}
	if err := os.Rename(compactPath, store.path); err != nil {
		_ = os.Remove(compactPath)
		if reopened, reopenErr := bolt.Open(store.path, 0o600, &bolt.Options{Timeout: store.lockTimeout, PageSize: store.pageSize}); reopenErr == nil {
			store.db = reopened
		}
		return fmt.Errorf("replace compacted bbolt store: %w", err)
	}
	syncErr := syncParentDirectory(filepath.Dir(store.path))
	reopened, reopenErr := bolt.Open(store.path, 0o600, &bolt.Options{Timeout: store.lockTimeout, PageSize: store.pageSize})
	if reopenErr != nil {
		return errors.Join(syncErr, fmt.Errorf("reopen compacted bbolt store: %w", reopenErr))
	}
	store.db = reopened
	if chmodErr := os.Chmod(store.path, 0o600); chmodErr != nil {
		return errors.Join(syncErr, fmt.Errorf("protect compacted bbolt store: %w", chmodErr))
	}
	if info, statErr := os.Stat(store.path); statErr == nil {
		store.lastCompactedBytes.Store(info.Size())
	}
	store.compactionCount.Add(1)
	store.writesSincePrune.Store(0)
	return syncErr
}

func copyBucketVerbatim(src, dst *bolt.Bucket) error {
	if err := dst.SetSequence(src.Sequence()); err != nil {
		return err
	}
	return src.ForEach(func(k, v []byte) error {
		if v == nil {
			subSrc := src.Bucket(k)
			if subSrc == nil {
				return nil
			}
			subDst, err := dst.CreateBucketIfNotExists(k)
			if err != nil {
				return err
			}
			return copyBucketVerbatim(subSrc, subDst)
		}
		return dst.Put(k, v)
	})
}

func copyStreamsBucketTrimmed(src, dst *bolt.Bucket) error {
	if err := dst.SetSequence(src.Sequence()); err != nil {
		return err
	}
	return src.ForEach(func(k, v []byte) error {
		if v == nil {
			return nil
		}
		clock, err := decodeClock(v)
		if err != nil {
			return err
		}
		if pruneGenerationClock(&clock) {
			encoded, err := json.Marshal(clock)
			if err != nil {
				return fmt.Errorf("encode trimmed generation clock: %w", err)
			}
			return dst.Put(k, encoded)
		}
		return dst.Put(k, v)
	})
}

func producerFingerprint(event Event) string {
	return string(event.ProducerRole) + "\x00" + strings.TrimSpace(event.ProducerID) + "\x00" + strings.TrimSpace(event.Generation)
}

func checkpointFingerprint(checkpoint ProducerCheckpoint) string {
	return string(checkpoint.ProducerRole) + "\x00" + strings.TrimSpace(checkpoint.ProducerID) + "\x00" + strings.TrimSpace(checkpoint.Generation)
}

func decodeClock(value []byte) (generationClock, error) {
	if value == nil {
		return generationClock{}, nil
	}
	var clock generationClock
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&clock); err != nil {
		return generationClock{}, fmt.Errorf("decode generation clock: %w", err)
	}
	if err := requireJSONEnd(decoder); err != nil {
		return generationClock{}, fmt.Errorf("decode generation clock: %w", err)
	}
	return clock, nil
}

func decodeRecord(value []byte, maximum int) (Record, error) {
	if len(value) == 0 || len(value) > maximum {
		return Record{}, fmt.Errorf("%w: invalid stored record size", ErrInvalidEvent)
	}
	var record Record
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return Record{}, fmt.Errorf("decode stored record: %w", err)
	}
	if err := requireJSONEnd(decoder); err != nil {
		return Record{}, fmt.Errorf("decode stored record: %w", err)
	}
	if _, _, err := record.Observation(); err != nil {
		return Record{}, err
	}
	return record, nil
}

func decodeCheckpoint(value []byte, maximum int) (ProducerCheckpoint, error) {
	if len(value) == 0 || len(value) > maximum {
		return ProducerCheckpoint{}, ErrInvalidEvent
	}
	var checkpoint ProducerCheckpoint
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&checkpoint); err != nil {
		return ProducerCheckpoint{}, err
	}
	if err := requireJSONEnd(decoder); err != nil {
		return ProducerCheckpoint{}, err
	}
	if err := checkpoint.Validate(); err != nil {
		return ProducerCheckpoint{}, err
	}
	return checkpoint, nil
}

func encodeUint64(value uint64) []byte {
	encoded := make([]byte, 8)
	binary.BigEndian.PutUint64(encoded, value)
	return encoded
}

func requireJSONEnd(decoder *json.Decoder) error {
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}
