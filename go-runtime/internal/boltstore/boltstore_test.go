package boltstore

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestOpenSchemaPermissionsAndZeroIdleWriteOnReopen(t *testing.T) {
	spec := Spec{
		Name:          "test",
		SchemaVersion: 2,
		MetaBucket:    []byte("metadata"),
		SchemaKey:     []byte("schema_version"),
		Buckets:       [][]byte{[]byte("items"), []byte("secondary")},
		RequireAbs:    true,
	}

	if _, err := Open("relative.db", time.Second, spec); err == nil {
		t.Fatal("expected relative path rejection when RequireAbs=true")
	}
	if _, err := Open(filepath.Join(t.TempDir(), "bad.db"), 0, spec); err == nil {
		t.Fatal("expected zero timeout rejection")
	}

	dir := filepath.Join(t.TempDir(), "nested")
	path := filepath.Join(dir, "store.db")
	db, err := Open(path, time.Second, spec)
	if err != nil {
		t.Fatalf("Open create failed: %v", err)
	}
	var initialTxID int
	if err := db.View(func(tx *bolt.Tx) error {
		initialTxID = tx.ID()
		if tx.Bucket([]byte("items")) == nil || tx.Bucket([]byte("secondary")) == nil {
			t.Fatal("expected buckets to be created")
		}
		raw := tx.Bucket(spec.MetaBucket).Get(spec.SchemaKey)
		if len(raw) != 8 || binary.BigEndian.Uint64(raw) != spec.SchemaVersion {
			t.Fatalf("unexpected schema bytes: %x", raw)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if mode := dirInfo.Mode().Perm(); mode != 0o700 {
			t.Fatalf("dir mode = %o, want 0700", mode)
		}
		fileInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := fileInfo.Mode().Perm(); mode != 0o600 {
			t.Fatalf("file mode = %o, want 0600", mode)
		}
	}

	// Reopen existing DB: must verify schema via View without taking a write tx.
	reopened, err := Open(path, time.Second, spec)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	var reopenTxID int
	if err := reopened.View(func(tx *bolt.Tx) error {
		reopenTxID = tx.ID()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if reopenTxID != initialTxID {
		t.Fatalf("reopening existing DB incremented bbolt tx ID (%d -> %d)", initialTxID, reopenTxID)
	}

	// Schema mismatch must fail closed.
	wrongSpec := spec
	wrongSpec.SchemaVersion = 99
	if _, err := Open(path, time.Second, wrongSpec); err == nil {
		t.Fatal("expected schema version mismatch error")
	}

	// Relative path allowed when RequireAbs=false.
	relDir := t.TempDir()
	t.Chdir(relDir)
	relSpec := spec
	relSpec.RequireAbs = false
	relDB, err := Open("relative-allowed.db", time.Second, relSpec)
	if err != nil {
		t.Fatalf("expected relative path to succeed with RequireAbs=false: %v", err)
	}
	_ = relDB.Close()
}
