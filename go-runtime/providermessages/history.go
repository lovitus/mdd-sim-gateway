package providermessages

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	bolt "go.etcd.io/bbolt"
)

type Conversation struct {
	LineID    string `json:"line_id"`
	Transport string `json:"transport"`
	Peer      string `json:"peer"`
	Count     int    `json:"count"`
	Last      Record `json:"last"`
}

var ErrHistoryQuery = errors.New("invalid message history query")

type HistoryPage struct {
	Messages   []Record `json:"messages"`
	NextBefore string   `json:"next_before,omitempty"`
}

func validateHistoryScope(lineID, transport string) error {
	if !identifier(lineID) || transport != "vowifi" && transport != "cellular" {
		return ErrHistoryQuery
	}
	return nil
}

func historyRecord(tx *bolt.Tx, value []byte) (Record, error) {
	var record Record
	if err := json.Unmarshal(value, &record); err != nil {
		return Record{}, err
	}
	if record.Transport == "" {
		record.Transport = inferTransport(record.Event)
	}
	if record.Kind == KindDelivery && strings.TrimSpace(record.MessageID) == "" {
		if id, part, ok := resolveDeliveryLink(tx.Bucket(bucketLinks), record.Event, record.Transport); ok {
			record.MessageID, record.Part = id, part
		}
	}
	return record, nil
}

func historyPeer(record Record) string {
	if peer := strings.TrimSpace(record.Sender); peer != "" {
		return peer
	}
	return strings.TrimSpace(record.Recipient)
}

// Resolve peer-less delivery reports against retained messages in the same
// line and transport. Conflicting identities remain unresolved, never guessed.
func historyPeers(tx *bolt.Tx, lineID, transport string) (map[string]string, error) {
	peers := make(map[string]string)
	err := tx.Bucket(bucketRecords).ForEach(func(_, value []byte) error {
		record, err := historyRecord(tx, value)
		if err != nil {
			return err
		}
		if lineID != "" && record.LineID != lineID || transport != "" && record.Transport != transport || record.MessageID == "" {
			return nil
		}
		peer := historyPeer(record)
		if peer == "" {
			return nil
		}
		key := record.LineID + "\x00" + record.Transport + "\x00" + record.MessageID
		if previous, found := peers[key]; found && previous != peer {
			peers[key] = ""
		} else if !found {
			peers[key] = peer
		}
		return nil
	})
	return peers, err
}

func resolvedHistoryPeer(record Record, peers map[string]string) string {
	if peer := historyPeer(record); peer != "" {
		return peer
	}
	return peers[record.LineID+"\x00"+record.Transport+"\x00"+record.MessageID]
}

// Conversations ports the retired store.py list_threads grouping over the
// complete retained line, not just the first page of message events.
func (store *Store) Conversations(lineID, transport string) ([]Conversation, error) {
	if err := validateHistoryScope(lineID, transport); err != nil {
		return nil, err
	}
	return store.conversations(lineID, transport)
}

func (store *Store) AllConversations() ([]Conversation, error) { return store.conversations("", "") }

func (store *Store) conversations(lineID, transport string) ([]Conversation, error) {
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

		var curLine, curTransport, curPeer string
		var curCount int
		var curLastSeq [8]byte

		flush := func() error {
			if curCount == 0 {
				return nil
			}
			value := recordsBucket.Get(curLastSeq[:])
			if value == nil {
				return nil
			}
			last, err := historyRecord(tx, value)
			if err != nil {
				return err
			}
			result = append(result, Conversation{
				LineID:    curLine,
				Transport: curTransport,
				Peer:      curPeer,
				Count:     curCount,
				Last:      last,
			})
			return nil
		}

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
			if curCount > 0 && (l != curLine || t != curTransport || p != curPeer) {
				if err := flush(); err != nil {
					return err
				}
				curCount = 0
			}
			curLine, curTransport, curPeer = l, t, p
			curCount++
			copy(curLastSeq[:], rest)
		}
		return flush()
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

// MessagePage uses the immutable bbolt record sequence as an exclusive cursor.
// New arrivals and deletions cannot shift an offset and skip older records.
func (store *Store) MessagePage(lineID, transport, peer, before string, limit int) (HistoryPage, error) {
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
			if len(page.Messages) == limit {
				page.NextBefore = strconv.FormatUint(oldest, 10)
				break
			}
			value := recordsBucket.Get(seq)
			if value == nil {
				continue
			}
			record, err := historyRecord(tx, value)
			if err != nil {
				return err
			}
			oldest = binary.BigEndian.Uint64(seq)
			page.Messages = append(page.Messages, record)
		}
		return nil
	})
	// Preserve the existing oldest-to-newest page presentation without using
	// producer wall-clock timestamps as pagination authority.
	for i, j := 0, len(page.Messages)-1; i < j; i, j = i+1, j-1 {
		page.Messages[i], page.Messages[j] = page.Messages[j], page.Messages[i]
	}
	return page, err
}
