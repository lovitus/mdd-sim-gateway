package providermessages

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// LineAccess defines per-line visibility for pre-LIMIT SMS filtering.
type LineAccess struct {
	ReadReceivedSMS bool
	ViewHistory     string // "own_only" | "line_all"
}

// AccessFilter filters SMS records INSIDE BoltDB scans BEFORE applying limit
// or computing conversations/digests, preventing inbox starvation on 51+
// unauthorized messages and eliminating OTP body/preview leaks when
// ReadReceivedSMS is false.
type AccessFilter struct {
	PrincipalID string
	Lines       map[string]LineAccess
}

// AccessResolver maps an authenticated HTTP request to an optional member
// AccessFilter (scoped=false for owner full visibility).
type AccessResolver func(*http.Request) (*AccessFilter, bool)

func (f *AccessFilter) allowsRecordTx(tx *bolt.Tx, record Record) bool {
	if f == nil {
		return true
	}
	la, ok := f.Lines[record.LineID]
	if !ok {
		return false
	}
	switch record.Kind {
	case KindReceived:
		return la.ReadReceivedSMS
	case KindSubmitted:
		if la.ViewHistory == "line_all" {
			return true
		}
		return f.PrincipalID != "" && record.PrincipalID == f.PrincipalID
	case KindDelivery:
		if la.ViewHistory == "line_all" {
			return true
		}
		if f.PrincipalID == "" {
			return false
		}
		if record.PrincipalID == f.PrincipalID {
			return true
		}
		if record.MessageID != "" {
			if idx := tx.Bucket(bucketIndexSubmittedOwner); idx != nil {
				if owner := idx.Get(encodeKey(record.LineID, record.Transport, record.MessageID)); len(owner) > 0 && string(owner) == f.PrincipalID {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

func scrubRecordForMember(record Record) Record {
	record.OriginProducerID = ""
	record.ProcessGeneration = ""
	return record
}

// ListFiltered lists newest-first SMS records with pre-LIMIT AccessFilter
// evaluation inside BoltDB so 51+ newer unauthorized messages never hide older
// authorized records.
func (store *Store) ListFiltered(lineID, transport string, limit int, filter *AccessFilter) ([]Record, error) {
	if filter == nil {
		return store.ListTransport(lineID, transport, limit)
	}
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
		cursor := tx.Bucket(bucketRecords).Cursor()
		for key, value := cursor.Last(); key != nil; key, value = cursor.Prev() {
			record, err := historyRecord(tx, value)
			if err != nil {
				return err
			}
			if lineID != "" && record.LineID != lineID {
				continue
			}
			if transport != "" && record.Transport != transport {
				continue
			}
			if !filter.allowsRecordTx(tx, record) {
				continue
			}
			result = append(result, scrubRecordForMember(record))
			if len(result) >= limit {
				break
			}
		}
		return nil
	})
	return result, err
}

// ConversationsFiltered groups ONLY records visible under filter (never leaking
// incoming OTP threads, previews, or counts when ReadReceivedSMS is false).
func (store *Store) ConversationsFiltered(lineID, transport string, filter *AccessFilter) ([]Conversation, error) {
	if filter == nil {
		if lineID == "" && transport == "" {
			return store.AllConversations()
		}
		return store.Conversations(lineID, transport)
	}
	if (lineID != "" || transport != "") && validateHistoryScope(lineID, transport) != nil {
		return nil, ErrHistoryQuery
	}
	var result []Conversation
	err := store.db.View(func(tx *bolt.Tx) error {
		recordsBucket := tx.Bucket(bucketRecords)
		idxLinePeer := tx.Bucket(bucketIndexLinePeer)
		cursor := idxLinePeer.Cursor()

		var prefix []byte
		var key []byte
		if lineID != "" && transport != "" {
			prefix = encodeKey(lineID, transport)
			key, _ = cursor.Seek(prefix)
		} else {
			key, _ = cursor.First()
		}

		type convKey struct{ line, transport, peer string }
		type convAcc struct {
			count int
			last  Record
		}
		acc := make(map[convKey]*convAcc)
		for ; key != nil; key, _ = cursor.Next() {
			if len(prefix) > 0 && !bytes.HasPrefix(key, prefix) {
				break
			}
			segments, rest, ok := decodeKey(key, 3)
			if !ok || len(rest) != 8 {
				continue
			}
			l, t, p := segments[0], segments[1], segments[2]
			if lineID != "" && l != lineID || transport != "" && t != transport || p == "" {
				continue
			}
			if _, ok := filter.Lines[l]; !ok {
				continue
			}
			value := recordsBucket.Get(rest)
			if value == nil {
				continue
			}
			record, err := historyRecord(tx, value)
			if err != nil {
				return err
			}
			if !filter.allowsRecordTx(tx, record) {
				continue
			}
			ck := convKey{line: l, transport: t, peer: p}
			entry := acc[ck]
			if entry == nil {
				entry = &convAcc{}
				acc[ck] = entry
			}
			entry.count++
			entry.last = scrubRecordForMember(record)
		}
		result = make([]Conversation, 0, len(acc))
		for ck, entry := range acc {
			result = append(result, Conversation{
				LineID:    ck.line,
				Transport: ck.transport,
				Peer:      ck.peer,
				Count:     entry.count,
				Last:      entry.last,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Last.ReceivedAt.Equal(result[j].Last.ReceivedAt) {
			return result[i].Peer < result[j].Peer
		}
		return result[i].Last.ReceivedAt.After(result[j].Last.ReceivedAt)
	})
	return result, nil
}

// MessagePageFiltered applies AccessFilter inside the reverse-cursor scan
// BEFORE hitting limit so cursor pagination (next_before) is never corrupted.
func (store *Store) MessagePageFiltered(lineID, transport, peer, before string, limit int, filter *AccessFilter) (HistoryPage, error) {
	if filter == nil {
		return store.MessagePage(lineID, transport, peer, before, limit)
	}
	if err := validateHistoryScope(lineID, transport); err != nil {
		return HistoryPage{}, err
	}
	if strings.TrimSpace(peer) != peer || len(peer) > 256 || limit < 1 || limit > 500 {
		return HistoryPage{}, ErrHistoryQuery
	}
	var boundary uint64
	if before != "" {
		var err error
		boundary, err = strconv.ParseUint(before, 10, 64)
		if err != nil || boundary == 0 {
			return HistoryPage{}, ErrHistoryQuery
		}
	}
	page := HistoryPage{Messages: make([]Record, 0, limit)}
	err := store.db.View(func(tx *bolt.Tx) error {
		recordsBucket := tx.Bucket(bucketRecords)
		var indexBucket *bolt.Bucket
		var prefix []byte
		if peer == "" {
			indexBucket = tx.Bucket(bucketIndexLine)
			prefix = encodeKey(lineID, transport)
		} else {
			indexBucket = tx.Bucket(bucketIndexLinePeer)
			prefix = encodeKey(lineID, transport, peer)
		}
		cursor := indexBucket.Cursor()
		var oldest uint64
		for key, _ := seekReversePrefix(cursor, prefix, boundary); key != nil && bytes.HasPrefix(key, prefix); key, _ = cursor.Prev() {
			seq := key[len(prefix):]
			if len(seq) != 8 {
				return errors.New("invalid message record sequence")
			}
			value := recordsBucket.Get(seq)
			if value == nil {
				continue
			}
			record, err := historyRecord(tx, value)
			if err != nil {
				return err
			}
			if !filter.allowsRecordTx(tx, record) {
				continue
			}
			if len(page.Messages) == limit {
				page.NextBefore = strconv.FormatUint(oldest, 10)
				break
			}
			oldest = binary.BigEndian.Uint64(seq)
			page.Messages = append(page.Messages, scrubRecordForMember(record))
		}
		return nil
	})
	for i, j := 0, len(page.Messages)-1; i < j; i, j = i+1, j-1 {
		page.Messages[i], page.Messages[j] = page.Messages[j], page.Messages[i]
	}
	return page, err
}
