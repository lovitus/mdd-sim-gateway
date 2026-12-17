// Package boltstore provides shared safe initialization for Agent bbolt stores.
package boltstore

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Spec defines the path validation, buckets, and schema metadata for a bbolt store.
type Spec struct {
	Name          string
	SchemaVersion uint64
	MetaBucket    []byte
	SchemaKey     []byte
	Buckets       [][]byte
	RequireAbs    bool
}

// Open validates path/timeout, ensures 0700 parent directory permissions, opens
// the bbolt database at 0600, verifies or initializes buckets and big-endian
// uint64 schema version (using a read-only View first so existing DBs never take
// an idle write lock), enforces 0600 file permissions, and syncs the parent
// directory when creating a new database file.
func Open(path string, timeout time.Duration, spec Spec) (*bolt.DB, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = "bbolt"
	}
	path = strings.TrimSpace(path)
	if path == "" || timeout <= 0 || spec.SchemaVersion == 0 || len(spec.MetaBucket) == 0 || len(spec.SchemaKey) == 0 {
		return nil, fmt.Errorf("invalid %s store configuration", name)
	}
	path = filepath.Clean(path)
	if spec.RequireAbs && (!filepath.IsAbs(path) || path == string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid %s store configuration", name)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s directory: %w", name, err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, fmt.Errorf("protect %s directory: %w", name, err)
		}
	}
	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return nil, fmt.Errorf("stat %s store: %w", name, statErr)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: timeout})
	if err != nil {
		return nil, fmt.Errorf("open %s store: %w", name, err)
	}
	if err := ensureSchema(db, name, created, spec); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if created {
		if err := SyncDir(dir); err != nil {
			return nil, errors.Join(err, db.Close())
		}
	}
	return db, nil
}

// IsLockTimeout reports whether err represents a bbolt file-lock acquisition
// timeout (for example when a running service holds the writable lock).
func IsLockTimeout(err error) bool {
	return errors.Is(err, bolt.ErrTimeout)
}

// OpenReadOnly opens an existing bbolt store strictly read-only without
// creating directories, modifying permissions, initializing files, or running
// write transactions. It verifies that all required buckets and the exact
// schema version already exist via a read-only View.
func OpenReadOnly(path string, timeout time.Duration, spec Spec) (*bolt.DB, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		name = "bbolt"
	}
	path = strings.TrimSpace(path)
	if path == "" || timeout <= 0 || spec.SchemaVersion == 0 || len(spec.MetaBucket) == 0 || len(spec.SchemaKey) == 0 {
		return nil, fmt.Errorf("invalid %s store configuration", name)
	}
	path = filepath.Clean(path)
	if spec.RequireAbs && (!filepath.IsAbs(path) || path == string(filepath.Separator)) {
		return nil, fmt.Errorf("invalid %s store configuration", name)
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		return nil, fmt.Errorf("stat %s store: %w", name, statErr)
	}
	if info.IsDir() || info.Size() == 0 {
		return nil, fmt.Errorf("invalid %s store file", name)
	}
	db, err := bolt.Open(path, 0o400, &bolt.Options{ReadOnly: true, Timeout: timeout})
	if err != nil {
		return nil, fmt.Errorf("open %s store read-only: %w", name, err)
	}
	if err := verifySchemaReadOnly(db, name, spec); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

func verifySchemaReadOnly(db *bolt.DB, name string, spec Spec) error {
	return db.View(func(tx *bolt.Tx) error {
		meta := tx.Bucket(spec.MetaBucket)
		if meta == nil {
			return fmt.Errorf("missing %s store metadata", name)
		}
		for _, bucket := range spec.Buckets {
			if tx.Bucket(bucket) == nil {
				return fmt.Errorf("missing %s store bucket", name)
			}
		}
		stored := meta.Get(spec.SchemaKey)
		if len(stored) != 8 || binary.BigEndian.Uint64(stored) != spec.SchemaVersion {
			return fmt.Errorf("unsupported %s store schema", name)
		}
		return nil
	})
}

func ensureSchema(db *bolt.DB, name string, created bool, spec Spec) error {
	if !created {
		needsUpdate := false
		if err := db.View(func(tx *bolt.Tx) error {
			meta := tx.Bucket(spec.MetaBucket)
			if meta == nil {
				needsUpdate = true
				return nil
			}
			for _, bucket := range spec.Buckets {
				if tx.Bucket(bucket) == nil {
					needsUpdate = true
					return nil
				}
			}
			stored := meta.Get(spec.SchemaKey)
			if stored == nil {
				needsUpdate = true
				return nil
			}
			if len(stored) != 8 || binary.BigEndian.Uint64(stored) != spec.SchemaVersion {
				return fmt.Errorf("unsupported %s store schema", name)
			}
			return nil
		}); err != nil {
			return err
		}
		if !needsUpdate {
			return nil
		}
	}
	return db.Update(func(tx *bolt.Tx) error {
		meta, err := tx.CreateBucketIfNotExists(spec.MetaBucket)
		if err != nil {
			return err
		}
		for _, bucket := range spec.Buckets {
			if _, err := tx.CreateBucketIfNotExists(bucket); err != nil {
				return err
			}
		}
		stored := meta.Get(spec.SchemaKey)
		if stored == nil {
			var encoded [8]byte
			binary.BigEndian.PutUint64(encoded[:], spec.SchemaVersion)
			return meta.Put(spec.SchemaKey, encoded[:])
		}
		if len(stored) != 8 || binary.BigEndian.Uint64(stored) != spec.SchemaVersion {
			return fmt.Errorf("unsupported %s store schema", name)
		}
		return nil
	})
}
