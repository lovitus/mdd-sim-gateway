package agentpin

import (
	"encoding/json"
	"errors"
	"time"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltstore"
	bolt "go.etcd.io/bbolt"
)

const schemaVersion uint64 = 1

var (
	bucketMetadata = []byte("metadata")
	bucketAttempts = []byte("attempts")
	keySchema      = []byte("schema_version")

	errNoPINStoreMutation = errors.New("no SIM PIN store mutation required")
)

type Record struct {
	SchemaVersion uint64    `json:"schema_version"`
	CardID        string    `json:"card_id"`
	PINRevision   string    `json:"pin_revision"`
	AttemptedAt   time.Time `json:"attempted_at"`
}

type Store struct{ db *bolt.DB }

func Open(path string, timeout time.Duration) (*Store, error) {
	db, err := boltstore.Open(path, timeout, boltstore.Spec{
		Name:          "SIM PIN attempt",
		SchemaVersion: schemaVersion,
		MetaBucket:    bucketMetadata,
		SchemaKey:     keySchema,
		Buckets:       [][]byte{bucketAttempts},
		RequireAbs:    true,
	})
	if err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

func (store *Store) Prepare(record Record) (bool, error) {
	record.SchemaVersion = schemaVersion
	record.AttemptedAt = record.AttemptedAt.UTC()
	if record.CardID == "" || record.PINRevision == "" || record.AttemptedAt.IsZero() {
		return false, errors.New("invalid SIM PIN attempt record")
	}
	alreadyRecorded := false
	if err := store.db.View(func(tx *bolt.Tx) error {
		if wire := tx.Bucket(bucketAttempts).Get([]byte(record.CardID)); wire != nil {
			var prior Record
			if json.Unmarshal(wire, &prior) != nil || prior.SchemaVersion != schemaVersion {
				return errors.New("invalid persisted SIM PIN attempt")
			}
			alreadyRecorded = prior.PINRevision == record.PINRevision
		}
		return nil
	}); err != nil || alreadyRecorded {
		return false, err
	}
	created := false
	err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketAttempts)
		if wire := bucket.Get([]byte(record.CardID)); wire != nil {
			var prior Record
			if json.Unmarshal(wire, &prior) != nil || prior.SchemaVersion != schemaVersion {
				return errors.New("invalid persisted SIM PIN attempt")
			}
			if prior.PINRevision == record.PINRevision {
				return errNoPINStoreMutation
			}
		}
		wire, err := json.Marshal(record)
		if err != nil {
			return err
		}
		if err := bucket.Put([]byte(record.CardID), wire); err != nil {
			return err
		}
		created = true
		return nil
	})
	if errors.Is(err, errNoPINStoreMutation) {
		err = nil
	}
	return created, err
}

func (store *Store) Clear(cardID, pinRevision string) error {
	present := false
	if err := store.db.View(func(tx *bolt.Tx) error {
		present = tx.Bucket(bucketAttempts).Get([]byte(cardID)) != nil
		return nil
	}); err != nil || !present {
		return err
	}
	err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(bucketAttempts)
		wire := bucket.Get([]byte(cardID))
		if wire == nil {
			return errNoPINStoreMutation
		}
		var prior Record
		if json.Unmarshal(wire, &prior) != nil || prior.SchemaVersion != schemaVersion {
			return errors.New("invalid persisted SIM PIN attempt")
		}
		if prior.PINRevision != pinRevision {
			return errors.New("SIM PIN attempt identity changed")
		}
		return bucket.Delete([]byte(cardID))
	})
	if errors.Is(err, errNoPINStoreMutation) {
		return nil
	}
	return err
}

func (store *Store) Close() error { return store.db.Close() }
