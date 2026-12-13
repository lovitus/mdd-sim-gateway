//go:build !windows

package boltstore

import (
	"errors"
	"os"
)

// SyncDir flushes directory metadata so newly created database files survive crashes.
func SyncDir(dir string) error {
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
