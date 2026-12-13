//go:build windows

package boltstore

// SyncDir is a no-op on Windows where bbolt commits files durably and directory
// handles do not expose the Unix directory fsync contract.
func SyncDir(string) error { return nil }
