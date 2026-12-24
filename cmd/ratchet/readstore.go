package main

import (
	"errors"

	"github.com/EnigmaCurry/ratchet/internal/store"
)

// openStoreToRead opens the database for a command that only reads. A server may be
// running on it, so this migrates nothing, unless the database lacks something that
// this version has, as one from an older version does: it could not be read else. The
// error is os.ErrNotExist if there is none.
func openStoreToRead(dbPath string) (*store.SQLiteStore, error) {
	st, err := store.OpenReadOnly(dbPath)
	if errors.Is(err, store.ErrOtherSchema) {
		return store.Open(dbPath)
	}
	return st, err
}
