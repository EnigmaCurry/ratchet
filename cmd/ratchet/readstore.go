package main

import (
	"errors"

	"github.com/EnigmaCurry/ratchet/internal/store"
)

// openStoreToRead opens the database for a command that only reads. A server may be
// running on it, so this migrates nothing, unless the database is from an older version,
// which could not be read else. The error is os.ErrNotExist if there is none.
func openStoreToRead(dbPath string) (*store.SQLiteStore, error) {
	st, err := store.OpenReadOnly(dbPath)
	if errors.Is(err, store.ErrOldSchema) {
		return store.Open(dbPath)
	}
	return st, err
}
