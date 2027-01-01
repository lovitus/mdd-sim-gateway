package events

import (
	"errors"

	"github.com/lovitus/mdd-sim-gateway/go-runtime/internal/boltsnapshot"
)

// Backup returns a bounded, transactionally consistent database snapshot.
func (store *BoltStore) Backup() ([]byte, error) {
	if store == nil {
		return nil, errors.New("backup database is unavailable")
	}
	store.mu.RLock()
	defer store.mu.RUnlock()
	if store.closed || store.db == nil {
		return nil, errors.New("backup database is unavailable")
	}
	return boltsnapshot.Read(store.db)
}
