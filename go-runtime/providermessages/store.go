package providermessages

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const storeSchemaVersion uint64 = 1

var (
	bucketMeta           = []byte("metadata")
	bucketRecords        = []byte("records")
	bucketIDs            = []byte("event_ids")
	bucketLinks          = []byte("delivery_links")
	bucketNotify         = []byte("notification_source_outbox")
	bucketCellularNotify = []byte("cellular_notification_source_outbox_v1")
	bucketPurgedLines    = []byte("purged_lines_v1")
	bucketOriginDedupe   = []byte("origin_event_dedupe_v1")
	bucketHostedOps      = []byte("hosted_sms_operations_v1")
	bucketIndexEvent          = []byte("index_event")
	bucketIndexLine           = []byte("index_line")
	bucketIndexLinePeer       = []byte("index_line_peer")
	bucketIndexMsgPeer        = []byte("index_msg_peer")
	bucketIndexSubmittedOwner = []byte("index_submitted_owner_v1")
	keySchema                 = []byte("schema_version")
	keyIndexesVersion         = []byte("indexes_version")
	keySubmittedOwnerVersion  = []byte("submitted_owner_idx_v1")
	indexesVersion            = []byte("1")
	ErrConflict          = errors.New("message event ID conflict")
	ErrWindowTooLarge    = errors.New("message receive window is too large")
)

type Store struct {
	db         *bolt.DB
	closeOnce  sync.Once
	closeErr   error
	onChangeMu sync.RWMutex
	onChange   func()
}

func (store *Store) SetOnChange(fn func()) {
	if store == nil {
		return
	}
	store.onChangeMu.Lock()
	store.onChange = fn
	store.onChangeMu.Unlock()
}

func (store *Store) notifyChange() {
	if store == nil {
		return
	}
	store.onChangeMu.RLock()
	fn := store.onChange
	store.onChangeMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func OpenStore(path string, timeout time.Duration) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" || timeout <= 0 {
		return nil, errors.New("invalid message store configuration")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return nil, statErr
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: timeout})
	if err != nil {
		return nil, err
	}
	store := &Store{db: db}
	if err := store.initialize(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if created {
		if err := syncMessageParent(filepath.Dir(path)); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	return store, nil
}

func (store *Store) initialize() error {
	return store.db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketMeta, bucketRecords, bucketIDs, bucketLinks, bucketNotify, bucketCellularNotify, bucketPurgedLines, bucketOriginDedupe, bucketHostedOps} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		meta := tx.Bucket(bucketMeta)
		stored := meta.Get(keySchema)
		if stored == nil {
			var wire [8]byte
			binary.BigEndian.PutUint64(wire[:], storeSchemaVersion)
			if err := meta.Put(keySchema, wire[:]); err != nil {
				return err
			}
		} else if len(stored) != 8 || binary.BigEndian.Uint64(stored) != storeSchemaVersion {
			return errors.New("unsupported message store schema")
		}
		indexBuckets := [][]byte{bucketIndexEvent, bucketIndexLine, bucketIndexLinePeer, bucketIndexMsgPeer, bucketIndexSubmittedOwner}
		if !bytes.Equal(meta.Get(keyIndexesVersion), indexesVersion) {
			for _, name := range indexBuckets {
				if tx.Bucket(name) != nil {
					if err := tx.DeleteBucket(name); err != nil {
						return err
					}
				}
				if _, err := tx.CreateBucket(name); err != nil {
					return err
				}
			}
			if err := backfillIndexesTx(tx); err != nil {
				return err
			}
			if err := meta.Put(keySubmittedOwnerVersion, []byte{1}); err != nil {
				return err
			}
			return meta.Put(keyIndexesVersion, indexesVersion)
		}
		for _, name := range indexBuckets {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		if !bytes.Equal(meta.Get(keySubmittedOwnerVersion), []byte{1}) {
			if err := backfillSubmittedOwnersTx(tx); err != nil {
				return err
			}
			if err := meta.Put(keySubmittedOwnerVersion, []byte{1}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (store *Store) Accept(event Event, receivedAt time.Time) (Record, bool, error) {
	return store.accept(event, receivedAt, false, "", inferTransport(event))
}

// AcceptWithNotification is reserved for the real-time VoWiFi Provider
// ingress. Cellular list imports deliberately use Accept so an old SMS first
// discovered on a modem after an upgrade cannot be misreported as newly
// received.
func (store *Store) AcceptWithNotification(event Event, cardID string, receivedAt time.Time) (Record, bool, error) {
	return store.AcceptWithNotificationTransport(event, cardID, "vowifi", receivedAt)
}

func (store *Store) AcceptWithNotificationTransport(event Event, cardID, transport string, receivedAt time.Time) (Record, bool, error) {
	cardID = strings.TrimSpace(cardID)
	transport = strings.TrimSpace(transport)
	if !validCardID(cardID) || transport != "vowifi" && transport != "cellular" {
		return Record{}, false, errors.New("invalid message notification card identity")
	}
	return store.accept(event, receivedAt, true, cardID, transport)
}

func (store *Store) accept(event Event, receivedAt time.Time, enqueueNotification bool, notificationCardID, notificationTransport string) (Record, bool, error) {
	if err := event.Validate(); err != nil || receivedAt.IsZero() {
		if err != nil {
			return Record{}, false, err
		}
		return Record{}, false, errors.New("invalid message receive time")
	}
	event.ObservedAt = event.ObservedAt.UTC()
	receivedAt = receivedAt.UTC()
	fingerprintEvent := event
	// ProcessGeneration authorizes the submitting process but is not part of
	// the durable business identity. A new singleton provider process may adopt
	// an event left in its 0600 outbox after Core committed but before the old
	// process deleted it.
	fingerprintEvent.ProcessGeneration = ""
	rawFingerprint, err := json.Marshal(fingerprintEvent)
	if err != nil {
		return Record{}, false, err
	}
	var record Record
	stored := false
	mutated := false
	err = store.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bucketPurgedLines).Get([]byte(event.LineID)) != nil {
			return errors.New("message line was permanently deleted")
		}
		if event.Kind == KindDelivery && strings.TrimSpace(event.MessageID) == "" {
			if messageID, part, found := resolveDeliveryLink(tx.Bucket(bucketLinks), event, notificationTransport); found {
				event.MessageID, event.Part = messageID, part
			}
		}
		record = Record{Event: event, Transport: notificationTransport, ReceivedAt: receivedAt}
		wire, err := json.Marshal(record)
		if err != nil {
			return err
		}
		ids := tx.Bucket(bucketIDs)
		key := eventIdentity(event)
		if prior := ids.Get(key); prior != nil {
			if !bytes.Equal(prior, rawFingerprint) {
				return ErrConflict
			}
			if enqueueNotification && event.Kind == KindReceived && notificationTransport == "cellular" {
				var err error
				mutated, err = putNotificationSource(tx, event, notificationCardID, notificationTransport, receivedAt)
				return err
			}
			return nil
		}
		sequence, err := tx.Bucket(bucketRecords).NextSequence()
		if err != nil {
			return err
		}
		var recordKey [8]byte
		binary.BigEndian.PutUint64(recordKey[:], sequence)
		if err := tx.Bucket(bucketRecords).Put(recordKey[:], wire); err != nil {
			return err
		}
		if err := ids.Put(key, rawFingerprint); err != nil {
			return err
		}
		if enqueueNotification && event.Kind == KindReceived {
			if _, err := putNotificationSource(tx, event, notificationCardID, notificationTransport, receivedAt); err != nil {
				return err
			}
		}
		if event.Kind == KindSubmitted {
			if err := storeDeliveryLinks(tx.Bucket(bucketLinks), event, notificationTransport); err != nil {
				return err
			}
		}
		if err := indexRecordTx(tx, recordKey[:], record); err != nil {
			return err
		}
		stored = true
		mutated = true
		return nil
	})
	if err == nil && mutated {
		store.notifyChange()
	}
	return record, stored, err
}

func putNotificationSource(tx *bolt.Tx, event Event, cardID, transport string, receivedAt time.Time) (bool, error) {
	source := NotificationSource{
		SchemaVersion: NotificationSourceSchemaVersion,
		SourceID:      notificationSourceID(event, transport),
		LineID:        event.LineID,
		CardID:        cardID,
		Transport:     transport,
		Sender:        event.Sender,
		Body:          event.Body,
		ReceivedAt:    receivedAt,
	}
	if err := source.Validate(); err != nil {
		return false, err
	}
	encoded, err := json.Marshal(source)
	if err != nil {
		return false, err
	}
	bucket := tx.Bucket(bucketNotify)
	if transport == "cellular" {
		bucket = tx.Bucket(bucketCellularNotify)
	}
	if prior := bucket.Get([]byte(source.SourceID)); prior != nil {
		var existing NotificationSource
		if json.Unmarshal(prior, &existing) != nil || existing.Validate() != nil {
			return false, ErrConflict
		}
		if existing.Acked {
			return false, nil
		}
		if existing.SourceID != source.SourceID || existing.LineID != source.LineID || existing.CardID != source.CardID ||
			existing.Transport != source.Transport || existing.Sender != source.Sender || existing.Body != source.Body {
			return false, ErrConflict
		}
		return false, nil
	}
	if err := bucket.Put([]byte(source.SourceID), encoded); err != nil {
		return false, err
	}
	return true, nil
}

// PendingNotificationSources returns only new received-message facts written
// transactionally with their durable business record. Existing history is
// never scanned or retroactively enqueued during an upgrade.
func (store *Store) PendingNotificationSources(limit int) ([]NotificationSource, error) {
	if limit < 1 || limit > 500 {
		return nil, errors.New("notification source limit must be between 1 and 500")
	}
	result := make([]NotificationSource, 0, limit)
	var scanErr error
	err := store.db.View(func(tx *bolt.Tx) error {
		for _, bucketName := range [][]byte{bucketNotify, bucketCellularNotify} {
			if err := tx.Bucket(bucketName).ForEach(func(_, value []byte) error {
				var source NotificationSource
				if json.Unmarshal(value, &source) != nil || source.Validate() != nil {
					if scanErr == nil {
						scanErr = ErrInvalidNotificationSource
					}
					return nil
				}
				if !source.Acked && len(result) < limit {
					result = append(result, source)
				}
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	sort.SliceStable(result, func(left, right int) bool {
		if result[left].ReceivedAt.Equal(result[right].ReceivedAt) {
			return result[left].SourceID < result[right].SourceID
		}
		return result[left].ReceivedAt.Before(result[right].ReceivedAt)
	})
	if err != nil {
		return result, err
	}
	return result, scanErr
}

func (store *Store) AckNotificationSource(sourceID string) error {
	sourceID = strings.TrimSpace(sourceID)
	if !identifier(sourceID) {
		return errors.New("invalid notification source identity")
	}
	mutated := false
	err := store.db.Update(func(tx *bolt.Tx) error {
		switch {
		case strings.HasPrefix(sourceID, "cellular-sms-"):
			var err error
			mutated, err = ackNotificationSourceInBucket(tx.Bucket(bucketCellularNotify), sourceID)
			return err
		case strings.HasPrefix(sourceID, "vowifi-sms-"):
			if tx.Bucket(bucketNotify).Get([]byte(sourceID)) != nil {
				var err error
				mutated, err = ackNotificationSourceInBucket(tx.Bucket(bucketNotify), sourceID)
				return err
			}
			if tx.Bucket(bucketCellularNotify).Get([]byte(sourceID)) != nil {
				mutated = true
			}
			return tx.Bucket(bucketCellularNotify).Delete([]byte(sourceID))
		default:
			if tx.Bucket(bucketNotify).Get([]byte(sourceID)) != nil {
				mutated = true
			}
			if err := tx.Bucket(bucketNotify).Delete([]byte(sourceID)); err != nil {
				return err
			}
			if tx.Bucket(bucketCellularNotify).Get([]byte(sourceID)) != nil {
				mutated = true
			}
			return tx.Bucket(bucketCellularNotify).Delete([]byte(sourceID))
		}
	})
	if err == nil && mutated {
		store.notifyChange()
	}
	return err
}

func ackNotificationSourceInBucket(bucket *bolt.Bucket, sourceID string) (bool, error) {
	wire := bucket.Get([]byte(sourceID))
	if wire == nil {
		return false, nil
	}
	var source NotificationSource
	if json.Unmarshal(wire, &source) != nil || source.Validate() != nil {
		return false, ErrInvalidNotificationSource
	}
	if source.Acked {
		return false, nil
	}
	source.Acked, source.CardID, source.Sender, source.Body = true, "", "", ""
	encoded, err := json.Marshal(source)
	if err != nil {
		return false, err
	}
	if err := bucket.Put([]byte(sourceID), encoded); err != nil {
		return false, err
	}
	return true, nil
}

type deliveryLink struct {
	MessageID string `json:"message_id"`
	Part      int    `json:"part"`
}

func storeDeliveryLinks(bucket *bolt.Bucket, event Event, transport string) error {
	wire, err := json.Marshal(deliveryLink{MessageID: event.MessageID, Part: event.Part})
	if err != nil {
		return err
	}
	for _, key := range deliveryKeys(event, transport) {
		if err := bucket.Put(key, wire); err != nil {
			return err
		}
	}
	return nil
}

func resolveDeliveryLink(bucket *bolt.Bucket, event Event, transport string) (string, int, bool) {
	for _, key := range deliveryKeys(event, transport) {
		value := bucket.Get(key)
		if value == nil {
			continue
		}
		var link deliveryLink
		if json.Unmarshal(value, &link) == nil && identifier(link.MessageID) && link.Part > 0 {
			return link.MessageID, link.Part, true
		}
	}
	// Pre-transport stores used unscoped links. Fall back only while neither
	// transport has a scoped link for the same correlation key; otherwise the
	// old value is ambiguous and must not cross-associate a delivery.
	legacy := legacyDeliveryKeys(event)
	for index, key := range legacy {
		if bucket.Get(deliveryKeys(event, "vowifi")[index]) != nil || bucket.Get(deliveryKeys(event, "cellular")[index]) != nil {
			continue
		}
		value := bucket.Get(key)
		if value == nil {
			continue
		}
		var link deliveryLink
		if json.Unmarshal(value, &link) == nil && identifier(link.MessageID) && link.Part > 0 {
			return link.MessageID, link.Part, true
		}
	}
	return "", 0, false
}

func deliveryKeys(event Event, transport string) [][]byte {
	prefix := event.LineID + "\x00" + transport + "\x00"
	return correlationKeys(prefix, event)
}

func legacyDeliveryKeys(event Event) [][]byte {
	return correlationKeys(event.LineID+"\x00", event)
}

func correlationKeys(prefix string, event Event) [][]byte {
	keys := make([][]byte, 0, 3)
	for _, value := range []string{event.InReplyTo, event.CallID} {
		if value = strings.TrimSpace(value); value != "" {
			keys = append(keys, []byte(prefix+"call:"+value))
		}
	}
	if event.RPMR > 0 {
		keys = append(keys, []byte(fmt.Sprintf("%smr:%d", prefix, event.RPMR)))
	}
	return keys
}

func (store *Store) List(lineID string, limit int) ([]Record, error) {
	return store.ListTransport(lineID, "", limit)
}

func (store *Store) ListTransport(lineID, transport string, limit int) ([]Record, error) {
	lineID = strings.TrimSpace(lineID)
	transport = strings.TrimSpace(transport)
	if transport != "" && transport != "vowifi" && transport != "cellular" {
		return nil, errors.New("message transport is invalid")
	}
	if limit <= 0 || limit > 500 {
		return nil, errors.New("message list limit must be between 1 and 500")
	}
	result := make([]Record, 0, limit)
	err := store.db.View(func(tx *bolt.Tx) error {
		recordsBucket := tx.Bucket(bucketRecords)
		decodeAndAppend := func(value []byte) error {
			var record Record
			if err := json.Unmarshal(value, &record); err != nil {
				return fmt.Errorf("decode message record: %w", err)
			}
			if record.Transport == "" {
				record.Transport = inferTransport(record.Event)
			}
			if record.Kind == KindDelivery && strings.TrimSpace(record.MessageID) == "" {
				if messageID, part, found := resolveDeliveryLink(tx.Bucket(bucketLinks), record.Event, record.Transport); found {
					record.MessageID, record.Part = messageID, part
				}
			}
			if (lineID == "" || record.LineID == lineID) && (transport == "" || record.Transport == transport) {
				result = append(result, record)
			}
			return nil
		}
		if lineID != "" {
			var seqs [][]byte
			if transport != "" {
				seqs = collectReversePrefixSeqs(tx.Bucket(bucketIndexLine), encodeKey(lineID, transport), 0, limit)
			} else {
				vowifiSeqs := collectReversePrefixSeqs(tx.Bucket(bucketIndexLine), encodeKey(lineID, "vowifi"), 0, limit)
				cellSeqs := collectReversePrefixSeqs(tx.Bucket(bucketIndexLine), encodeKey(lineID, "cellular"), 0, limit)
				seqs = mergeDescSeqs(vowifiSeqs, cellSeqs, limit)
			}
			for _, seq := range seqs {
				value := recordsBucket.Get(seq)
				if value == nil {
					continue
				}
				if err := decodeAndAppend(value); err != nil {
					return err
				}
			}
			return nil
		}
		cursor := recordsBucket.Cursor()
		for key, value := cursor.Last(); key != nil && len(result) < limit; key, value = cursor.Prev() {
			if len(key) != 8 {
				continue
			}
			if err := decodeAndAppend(value); err != nil {
				return err
			}
		}
		return nil
	})
	sort.SliceStable(result, func(left, right int) bool { return result[left].ReceivedAt.Before(result[right].ReceivedAt) })
	return result, err
}

// DeleteHistory removes presentation records only. Event-ID receipts,
// notification outbox entries and delivery correlation remain intact so a
// late producer replay cannot recreate a deleted message or trigger I/O.
func (store *Store) DeleteHistory(lineID, transport, peer string, eventIDs []string, all bool) (int, error) {
	lineID, transport, peer = strings.TrimSpace(lineID), strings.TrimSpace(transport), strings.TrimSpace(peer)
	if !identifier(lineID) || (transport != "" && transport != "vowifi" && transport != "cellular") ||
		(all && (peer != "" || len(eventIDs) != 0)) || (!all && peer == "" && len(eventIDs) == 0) || len(eventIDs) > 500 {
		return 0, errors.New("invalid message history deletion")
	}
	wanted := make(map[string]struct{}, len(eventIDs))
	for _, id := range eventIDs {
		if !identifier(id) {
			return 0, errors.New("invalid message event identity")
		}
		wanted[id] = struct{}{}
	}
	deleted := 0
	err := store.db.Update(func(tx *bolt.Tx) error {
		scopes := []string{"vowifi", "cellular"}
		if transport != "" {
			scopes = []string{transport}
		}
		matched := make(map[string]struct{})
		recordsBucket := tx.Bucket(bucketRecords)
		idxLine := tx.Bucket(bucketIndexLine)
		idxLinePeer := tx.Bucket(bucketIndexLinePeer)
		idxEvent := tx.Bucket(bucketIndexEvent)

		if all {
			for _, scope := range scopes {
				prefix := encodeKey(lineID, scope)
				cursor := idxLine.Cursor()
				for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
					seq := key[len(prefix):]
					if len(seq) == 8 {
						matched[string(seq)] = struct{}{}
					}
				}
			}
		} else {
			if peer != "" {
				for _, scope := range scopes {
					prefix := encodeKey(lineID, scope, peer)
					cursor := idxLinePeer.Cursor()
					for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
						seq := key[len(prefix):]
						if len(seq) == 8 {
							matched[string(seq)] = struct{}{}
						}
					}
				}
			}
			for id := range wanted {
				prefix := encodeKey(id)
				cursor := idxEvent.Cursor()
				for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
					seq := key[len(prefix):]
					if len(seq) != 8 {
						continue
					}
					value := recordsBucket.Get(seq)
					if value == nil {
						continue
					}
					var record Record
					if json.Unmarshal(value, &record) != nil || record.Event.Validate() != nil {
						return errors.New("stored message record is invalid")
					}
					if record.Transport == "" {
						record.Transport = inferTransport(record.Event)
					}
					if record.LineID == lineID && (transport == "" || record.Transport == transport) {
						matched[string(seq)] = struct{}{}
					}
				}
			}
		}

		if len(matched) == 0 {
			return nil
		}
		seqs := make([][]byte, 0, len(matched))
		for raw := range matched {
			seqs = append(seqs, []byte(raw))
		}
		sort.Slice(seqs, func(i, j int) bool { return bytes.Compare(seqs[i], seqs[j]) < 0 })

		type msgPeerScope struct {
			lineID, transport, messageID string
		}
		peerDeltas := make(map[msgPeerScope]map[string]int)

		for _, seq := range seqs {
			value := recordsBucket.Get(seq)
			if value == nil {
				continue
			}
			record, err := historyRecord(tx, value)
			if err != nil || record.Event.Validate() != nil {
				return errors.New("stored message record is invalid")
			}
			directPeer := historyPeer(record)
			indexedPeer := directPeer
			if indexedPeer == "" && strings.TrimSpace(record.MessageID) != "" {
				resolved, err := uniqueMsgPeerTx(tx, record.LineID, record.Transport, record.MessageID)
				if err != nil {
					return err
				}
				indexedPeer = resolved
			}
			if directPeer != "" && strings.TrimSpace(record.MessageID) != "" {
				scope := msgPeerScope{record.LineID, record.Transport, record.MessageID}
				if peerDeltas[scope] == nil {
					peerDeltas[scope] = make(map[string]int)
				}
				peerDeltas[scope][directPeer]++
			}
			if err := recordsBucket.Delete(seq); err != nil {
				return err
			}
			if err := idxEvent.Delete(append(encodeKey(record.EventID), seq...)); err != nil {
				return err
			}
			if err := idxLine.Delete(append(encodeKey(record.LineID, record.Transport), seq...)); err != nil {
				return err
			}
			if err := idxLinePeer.Delete(append(encodeKey(record.LineID, record.Transport, indexedPeer), seq...)); err != nil {
				return err
			}
			deleted++
		}

		for scope, counts := range peerDeltas {
			oldUnique, err := uniqueMsgPeerTx(tx, scope.lineID, scope.transport, scope.messageID)
			if err != nil {
				return err
			}
			for p, dec := range counts {
				if _, _, err := adjustMsgPeerTx(tx, scope.lineID, scope.transport, scope.messageID, p, -dec); err != nil {
					return err
				}
			}
			newUnique, err := uniqueMsgPeerTx(tx, scope.lineID, scope.transport, scope.messageID)
			if err != nil {
				return err
			}
			if oldUnique != newUnique {
				if err := reindexPeerlessDeliveriesTx(tx, scope.lineID, scope.transport, scope.messageID, oldUnique, newUnique); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil && deleted > 0 {
		store.notifyChange()
	}
	return deleted, err
}

// PurgeLine removes all user-visible and queued payload for a permanently
// deleted line. The line tombstone rejects old Provider retries without
// retaining the full-event values used by the normal deduplication index.
func (store *Store) PurgeLine(lineID string) error {
	lineID = strings.TrimSpace(lineID)
	if !identifier(lineID) {
		return errors.New("invalid message purge line identity")
	}
	mutated := false
	err := store.db.Update(func(tx *bolt.Tx) error {
		purgedBucket := tx.Bucket(bucketPurgedLines)
		if purgedBucket.Get([]byte(lineID)) == nil {
			if err := purgedBucket.Put([]byte(lineID), []byte{1}); err != nil {
				return err
			}
			mutated = true
		}
		var identityKeys [][]byte
		recordsBucket := tx.Bucket(bucketRecords)
		idxEvent := tx.Bucket(bucketIndexEvent)
		idxLine := tx.Bucket(bucketIndexLine)
		for _, scope := range []string{"vowifi", "cellular"} {
			linePrefix := encodeKey(lineID, scope)
			cursor := idxLine.Cursor()
			var idxKeys [][]byte
			for key, _ := cursor.Seek(linePrefix); key != nil && bytes.HasPrefix(key, linePrefix); key, _ = cursor.Next() {
				idxKeys = append(idxKeys, append([]byte(nil), key...))
			}
			for _, idxKey := range idxKeys {
				seq := idxKey[len(linePrefix):]
				if len(seq) == 8 {
					if value := recordsBucket.Get(seq); value != nil {
						var record Record
						if json.Unmarshal(value, &record) != nil || record.Event.Validate() != nil {
							return errors.New("stored message record is invalid")
						}
						identityKeys = append(identityKeys, append([]byte(nil), eventIdentity(record.Event)...))
						if err := recordsBucket.Delete(seq); err != nil {
							return err
						}
						if err := idxEvent.Delete(append(encodeKey(record.EventID), seq...)); err != nil {
							return err
						}
						mutated = true
					}
				}
				if err := idxLine.Delete(idxKey); err != nil {
					return err
				}
				mutated = true
			}
		}
		lineSegPrefix := encodeKey(lineID)
		for _, bucketName := range [][]byte{bucketIndexLinePeer, bucketIndexMsgPeer, bucketIndexSubmittedOwner} {
			b := tx.Bucket(bucketName)
			c := b.Cursor()
			var keys [][]byte
			for key, _ := c.Seek(lineSegPrefix); key != nil && bytes.HasPrefix(key, lineSegPrefix); key, _ = c.Next() {
				keys = append(keys, append([]byte(nil), key...))
			}
			for _, key := range keys {
				if err := b.Delete(key); err != nil {
					return err
				}
				mutated = true
			}
		}
		for _, bucketName := range [][]byte{bucketNotify, bucketCellularNotify} {
			bucket := tx.Bucket(bucketName)
			var keys [][]byte
			if err := bucket.ForEach(func(key, value []byte) error {
				var source NotificationSource
				if json.Unmarshal(value, &source) != nil || source.Validate() != nil {
					return errors.New("stored notification source is invalid")
				}
				if source.LineID == lineID {
					keys = append(keys, append([]byte(nil), key...))
				}
				return nil
			}); err != nil {
				return err
			}
			for _, key := range keys {
				if err := bucket.Delete(key); err != nil {
					return err
				}
				mutated = true
			}
		}
		for _, key := range identityKeys {
			if tx.Bucket(bucketIDs).Get(key) != nil {
				if err := tx.Bucket(bucketIDs).Delete(key); err != nil {
					return err
				}
				mutated = true
			}
		}
		links := tx.Bucket(bucketLinks)
		prefix := []byte(lineID + "\x00")
		cursor := links.Cursor()
		var linkKeys [][]byte
		for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
			linkKeys = append(linkKeys, append([]byte(nil), key...))
		}
		for _, key := range linkKeys {
			if err := links.Delete(key); err != nil {
				return err
			}
			mutated = true
		}
		return nil
	})
	if err == nil && mutated {
		store.notifyChange()
	}
	return err
}

// RetainLine freezes existing user-visible history while removing queued
// notification payload. The tombstone prevents a late Provider retry from
// appending to the retired business identity.
func (store *Store) RetainLine(lineID string) error {
	lineID = strings.TrimSpace(lineID)
	if !identifier(lineID) {
		return errors.New("invalid message retention line identity")
	}
	mutated := false
	err := store.db.Update(func(tx *bolt.Tx) error {
		purgedBucket := tx.Bucket(bucketPurgedLines)
		if purgedBucket.Get([]byte(lineID)) == nil {
			if err := purgedBucket.Put([]byte(lineID), []byte{1}); err != nil {
				return err
			}
			mutated = true
		}
		for _, bucketName := range [][]byte{bucketNotify, bucketCellularNotify} {
			bucket := tx.Bucket(bucketName)
			var keys [][]byte
			if err := bucket.ForEach(func(key, value []byte) error {
				var source NotificationSource
				if json.Unmarshal(value, &source) != nil || source.Validate() != nil {
					return errors.New("stored notification source is invalid")
				}
				if source.LineID == lineID {
					keys = append(keys, append([]byte(nil), key...))
				}
				return nil
			}); err != nil {
				return err
			}
			for _, key := range keys {
				if err := bucket.Delete(key); err != nil {
					return err
				}
				mutated = true
			}
		}
		return nil
	})
	if err == nil && mutated {
		store.notifyChange()
	}
	return err
}

func inferTransport(event Event) string {
	if event.ProviderID == "cellular" || strings.HasPrefix(event.EventID, "cellular-") {
		return "cellular"
	}
	return "vowifi"
}

// Window returns an exact bounded slice selected by Core receive time. It
// scans the durable store rather than trusting producer/device timestamps or
// silently truncating the newest N records.
func (store *Store) Window(lineID string, start, end time.Time, limit int) ([]Record, error) {
	lineID = strings.TrimSpace(lineID)
	start, end = start.UTC(), end.UTC()
	if !identifier(lineID) || start.IsZero() || end.Before(start) || limit <= 0 || limit > 2000 {
		return nil, errors.New("invalid message receive window")
	}
	result := make([]Record, 0)
	err := store.db.View(func(tx *bolt.Tx) error {
		recordsBucket := tx.Bucket(bucketRecords)
		idxLine := tx.Bucket(bucketIndexLine)
		for _, scope := range []string{"vowifi", "cellular"} {
			prefix := encodeKey(lineID, scope)
			cursor := idxLine.Cursor()
			for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
				seq := key[len(prefix):]
				if len(seq) != 8 {
					continue
				}
				value := recordsBucket.Get(seq)
				if value == nil {
					continue
				}
				var record Record
				if err := json.Unmarshal(value, &record); err != nil {
					return fmt.Errorf("decode message record: %w", err)
				}
				if record.LineID != lineID || record.ReceivedAt.Before(start) || record.ReceivedAt.After(end) {
					continue
				}
				result = append(result, record)
				if len(result) > limit {
					return ErrWindowTooLarge
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(result, func(left, right int) bool {
		if result[left].ReceivedAt.Equal(result[right].ReceivedAt) {
			return result[left].EventID < result[right].EventID
		}
		return result[left].ReceivedAt.Before(result[right].ReceivedAt)
	})
	return result, nil
}

// Find returns one durable event by its exact business identity. It is used
// to make a very old cellular submission replay idempotent without relying on
// the bounded recent-message projection.
func (store *Store) Find(lineID, providerID, eventID string) (Record, bool, error) {
	if !identifier(lineID) || !identifier(providerID) || !identifier(eventID) {
		return Record{}, false, errors.New("invalid message event identity")
	}
	var result Record
	found := false
	err := store.db.View(func(tx *bolt.Tx) error {
		recordsBucket := tx.Bucket(bucketRecords)
		idxEvent := tx.Bucket(bucketIndexEvent)
		prefix := encodeKey(eventID)
		for _, seq := range collectReversePrefixSeqs(idxEvent, prefix, 0, 0) {
			value := recordsBucket.Get(seq)
			if value == nil {
				continue
			}
			var record Record
			if err := json.Unmarshal(value, &record); err != nil {
				return fmt.Errorf("decode message record: %w", err)
			}
			if record.LineID == lineID && record.ProviderID == providerID && record.EventID == eventID {
				result, found = record, true
				return nil
			}
		}
		return nil
	})
	return result, found, err
}

// FindEvent provides migration-safe lookup for cellular facts that older
// releases keyed by the source Agent ID. New cellular facts use the stable
// provider identity "cellular" so moving a SIM between Agents cannot duplicate
// the same PDU fingerprint.
func (store *Store) FindEvent(lineID, eventID string) (Record, bool, error) {
	if lineID != "" && !identifier(lineID) || !identifier(eventID) {
		return Record{}, false, errors.New("invalid message event identity")
	}
	var result Record
	found := false
	err := store.db.View(func(tx *bolt.Tx) error {
		recordsBucket := tx.Bucket(bucketRecords)
		idxEvent := tx.Bucket(bucketIndexEvent)
		prefix := encodeKey(eventID)
		cursor := idxEvent.Cursor()
		for key, _ := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Next() {
			seq := key[len(prefix):]
			if len(seq) != 8 {
				continue
			}
			value := recordsBucket.Get(seq)
			if value == nil {
				continue
			}
			var record Record
			if json.Unmarshal(value, &record) != nil || record.Event.Validate() != nil {
				return errors.New("stored message record is invalid")
			}
			if lineID != "" && record.LineID != lineID || record.EventID != eventID {
				continue
			}
			if found {
				left, right := result.Event, record.Event
				left.ProcessGeneration, right.ProcessGeneration = "", ""
				if strings.HasPrefix(eventID, "cellular-") {
					left.ProviderID, right.ProviderID = "", ""
				}
				if left != right {
					return ErrConflict
				}
			}
			result, found = record, true
		}
		return nil
	})
	return result, found, err
}

func (store *Store) Close() error {
	if store == nil || store.db == nil {
		return nil
	}
	store.closeOnce.Do(func() { store.closeErr = store.db.Close() })
	return store.closeErr
}

func eventIdentity(event Event) []byte {
	return []byte(event.LineID + "\x00" + event.ProviderID + "\x00" + event.EventID)
}

func notificationSourceID(event Event, transport string) string {
	digest := sha256.Sum256(eventIdentity(event))
	return transport + "-sms-" + fmt.Sprintf("%x", digest[:16])
}

func encodeKey(segments ...string) []byte {
	total := 0
	for _, s := range segments {
		total += 4 + len(s) + 1
	}
	buf := make([]byte, 0, total)
	var lenBuf [4]byte
	for _, s := range segments {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		buf = append(buf, lenBuf[:]...)
		buf = append(buf, s...)
		buf = append(buf, 0)
	}
	return buf
}

func decodeKey(key []byte, numSegments int) ([]string, []byte, bool) {
	segments := make([]string, 0, numSegments)
	pos := 0
	for i := 0; i < numSegments; i++ {
		if pos+4 > len(key) {
			return nil, nil, false
		}
		n := int(binary.BigEndian.Uint32(key[pos : pos+4]))
		pos += 4
		if n < 0 || pos+n+1 > len(key) || key[pos+n] != 0 {
			return nil, nil, false
		}
		segments = append(segments, string(key[pos:pos+n]))
		pos += n + 1
	}
	return segments, key[pos:], true
}

func prefixUpperBound(prefix []byte) ([]byte, bool) {
	upper := append([]byte(nil), prefix...)
	for i := len(upper) - 1; i >= 0; i-- {
		if upper[i] < 0xff {
			upper[i]++
			return upper[:i+1], true
		}
	}
	return nil, false
}

func seekReversePrefix(cursor *bolt.Cursor, prefix []byte, boundary uint64) ([]byte, []byte) {
	if boundary > 0 {
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], boundary)
		seekKey := append(append([]byte(nil), prefix...), encoded[:]...)
		key, val := cursor.Seek(seekKey)
		if key == nil {
			key, val = cursor.Last()
		} else {
			key, val = cursor.Prev()
		}
		if key != nil && bytes.HasPrefix(key, prefix) {
			return key, val
		}
		return nil, nil
	}
	upper, ok := prefixUpperBound(prefix)
	var key, val []byte
	if ok {
		key, val = cursor.Seek(upper)
		if key == nil {
			key, val = cursor.Last()
		} else {
			key, val = cursor.Prev()
		}
	} else {
		key, val = cursor.Last()
	}
	if key != nil && bytes.HasPrefix(key, prefix) {
		return key, val
	}
	return nil, nil
}

func collectReversePrefixSeqs(bucket *bolt.Bucket, prefix []byte, boundary uint64, limit int) [][]byte {
	cursor := bucket.Cursor()
	var seqs [][]byte
	for key, _ := seekReversePrefix(cursor, prefix, boundary); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Prev() {
		seq := key[len(prefix):]
		if len(seq) != 8 {
			continue
		}
		seqs = append(seqs, append([]byte(nil), seq...))
		if limit > 0 && len(seqs) >= limit {
			break
		}
	}
	return seqs
}

func mergeDescSeqs(a, b [][]byte, limit int) [][]byte {
	result := make([][]byte, 0, min(len(a)+len(b), limit))
	i, j := 0, 0
	for len(result) < limit && (i < len(a) || j < len(b)) {
		if j >= len(b) || (i < len(a) && bytes.Compare(a[i], b[j]) >= 0) {
			result = append(result, a[i])
			i++
		} else {
			result = append(result, b[j])
			j++
		}
	}
	return result
}

func backfillIndexesTx(tx *bolt.Tx) error {
	cursor := tx.Bucket(bucketRecords).Cursor()
	for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
		if len(key) != 8 {
			continue
		}
		var record Record
		if json.Unmarshal(value, &record) != nil || record.Event.Validate() != nil {
			continue
		}
		if record.Transport == "" {
			record.Transport = inferTransport(record.Event)
		}
		if record.Kind == KindDelivery && strings.TrimSpace(record.MessageID) == "" {
			if id, part, ok := resolveDeliveryLink(tx.Bucket(bucketLinks), record.Event, record.Transport); ok {
				record.MessageID, record.Part = id, part
			}
		}
		if err := indexRecordTx(tx, key, record); err != nil {
			return err
		}
	}
	return nil
}

func backfillSubmittedOwnersTx(tx *bolt.Tx) error {
	idx := tx.Bucket(bucketIndexSubmittedOwner)
	if idx == nil {
		return nil
	}
	cursor := tx.Bucket(bucketRecords).Cursor()
	for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
		if len(key) != 8 {
			continue
		}
		var record Record
		if json.Unmarshal(value, &record) != nil || record.Event.Validate() != nil {
			continue
		}
		if record.Transport == "" {
			record.Transport = inferTransport(record.Event)
		}
		if record.Kind == KindSubmitted && strings.TrimSpace(record.MessageID) != "" && strings.TrimSpace(record.PrincipalID) != "" {
			if err := idx.Put(encodeKey(record.LineID, record.Transport, record.MessageID), []byte(record.PrincipalID)); err != nil {
				return err
			}
		}
	}
	return nil
}

func indexRecordTx(tx *bolt.Tx, seq []byte, record Record) error {
	if record.Transport == "" {
		record.Transport = inferTransport(record.Event)
	}
	if record.Kind == KindSubmitted && strings.TrimSpace(record.MessageID) != "" && strings.TrimSpace(record.PrincipalID) != "" {
		if idx := tx.Bucket(bucketIndexSubmittedOwner); idx != nil {
			if err := idx.Put(encodeKey(record.LineID, record.Transport, record.MessageID), []byte(record.PrincipalID)); err != nil {
				return err
			}
		}
	}
	if err := tx.Bucket(bucketIndexEvent).Put(append(encodeKey(record.EventID), seq...), []byte{}); err != nil {
		return err
	}
	if err := tx.Bucket(bucketIndexLine).Put(append(encodeKey(record.LineID, record.Transport), seq...), []byte{}); err != nil {
		return err
	}
	directPeer := historyPeer(record)
	resolvedPeer := directPeer
	if resolvedPeer == "" && strings.TrimSpace(record.MessageID) != "" {
		var err error
		resolvedPeer, err = uniqueMsgPeerTx(tx, record.LineID, record.Transport, record.MessageID)
		if err != nil {
			return err
		}
	}
	if err := tx.Bucket(bucketIndexLinePeer).Put(append(encodeKey(record.LineID, record.Transport, resolvedPeer), seq...), []byte{}); err != nil {
		return err
	}
	if directPeer != "" && strings.TrimSpace(record.MessageID) != "" {
		oldUnique, newUnique, err := adjustMsgPeerTx(tx, record.LineID, record.Transport, record.MessageID, directPeer, 1)
		if err != nil {
			return err
		}
		if oldUnique != newUnique {
			return reindexPeerlessDeliveriesTx(tx, record.LineID, record.Transport, record.MessageID, oldUnique, newUnique)
		}
	}
	return nil
}

func adjustMsgPeerTx(tx *bolt.Tx, lineID, transport, messageID, peer string, delta int) (string, string, error) {
	bucket := tx.Bucket(bucketIndexMsgPeer)
	key := encodeKey(lineID, transport, messageID)
	counts := make(map[string]uint32)
	if raw := bucket.Get(key); raw != nil {
		if err := json.Unmarshal(raw, &counts); err != nil {
			return "", "", err
		}
	}
	oldUnique := uniquePeerFromMap(counts)
	if delta > 0 {
		counts[peer] += uint32(delta)
	} else if delta < 0 {
		dec := uint32(-delta)
		if counts[peer] <= dec {
			delete(counts, peer)
		} else {
			counts[peer] -= dec
		}
	}
	newUnique := uniquePeerFromMap(counts)
	if len(counts) == 0 {
		if bucket.Get(key) != nil {
			if err := bucket.Delete(key); err != nil {
				return "", "", err
			}
		}
		return oldUnique, newUnique, nil
	}
	encoded, err := json.Marshal(counts)
	if err != nil {
		return "", "", err
	}
	if err := bucket.Put(key, encoded); err != nil {
		return "", "", err
	}
	return oldUnique, newUnique, nil
}

func uniquePeerFromMap(counts map[string]uint32) string {
	if len(counts) != 1 {
		return ""
	}
	for peer, count := range counts {
		if count > 0 {
			return peer
		}
	}
	return ""
}

func uniqueMsgPeerTx(tx *bolt.Tx, lineID, transport, messageID string) (string, error) {
	raw := tx.Bucket(bucketIndexMsgPeer).Get(encodeKey(lineID, transport, messageID))
	if raw == nil {
		return "", nil
	}
	var counts map[string]uint32
	if err := json.Unmarshal(raw, &counts); err != nil {
		return "", err
	}
	return uniquePeerFromMap(counts), nil
}

func reindexPeerlessDeliveriesTx(tx *bolt.Tx, lineID, transport, messageID, fromPeer, toPeer string) error {
	idxLinePeer := tx.Bucket(bucketIndexLinePeer)
	recordsBucket := tx.Bucket(bucketRecords)
	fromPrefix := encodeKey(lineID, transport, fromPeer)
	toPrefix := encodeKey(lineID, transport, toPeer)
	var toMove [][]byte
	cursor := idxLinePeer.Cursor()
	for key, _ := cursor.Seek(fromPrefix); key != nil && bytes.HasPrefix(key, fromPrefix); key, _ = cursor.Next() {
		seq := key[len(fromPrefix):]
		if len(seq) != 8 {
			continue
		}
		val := recordsBucket.Get(seq)
		if val == nil {
			continue
		}
		rec, err := historyRecord(tx, val)
		if err != nil {
			return err
		}
		if historyPeer(rec) == "" && rec.MessageID == messageID {
			toMove = append(toMove, append([]byte(nil), seq...))
		}
	}
	for _, seq := range toMove {
		if err := idxLinePeer.Delete(append(append([]byte(nil), fromPrefix...), seq...)); err != nil {
			return err
		}
		if err := idxLinePeer.Put(append(append([]byte(nil), toPrefix...), seq...), []byte{}); err != nil {
			return err
		}
	}
	return nil
}
