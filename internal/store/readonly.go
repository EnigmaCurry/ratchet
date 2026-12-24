package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// openReadOnly opens the database at dbPath for reading only. Unlike Open it makes no
// file, sets no journal mode and migrates nothing, so it can be used beside a running
// server. (SQLite itself may make the -wal and -shm files of a database that nobody
// has open.)
func openReadOnly(dbPath string) (*sql.DB, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{Scheme: "file", Path: abs, RawQuery: url.Values{
		"mode":    {"ro"},
		"_pragma": {fmt.Sprintf("busy_timeout(%d)", model.StoreBusyTimeout.Milliseconds()), "query_only(1)"},
	}.Encode()}
	return sql.Open("sqlite", dsn.String())
}

// ReadPodNames returns the Pods in the database at dbPath with only what their
// resources are named after: ID, Slug, OwnerUserID and CreatedBy. It only reads
// (openReadOnly), and fails when the database is not of a schema that has these.
func ReadPodNames(ctx context.Context, dbPath string) ([]model.Pod, error) {
	db, err := openReadOnly(dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT p.id, p.slug, p.owner_user_id, p.created_by FROM pods p ORDER BY p.slug, p.id`)
	if err != nil {
		return nil, fmt.Errorf("store: read the Pods: %w", err)
	}
	defer rows.Close()
	var pods []model.Pod
	for rows.Next() {
		var p model.Pod
		if err := rows.Scan(&p.ID, &p.Slug, &p.OwnerUserID, &p.CreatedBy); err != nil {
			return nil, fmt.Errorf("store: read the Pods: %w", err)
		}
		if p.OwnerUserID == "" {
			p.OwnerUserID = p.CreatedBy // as scanPod does
		}
		pods = append(pods, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the Pods: %w", err)
	}
	return pods, nil
}

// ErrOtherSchema is OpenReadOnly's for a database to which Open would have to add
// something. It does not say which version is the older one: the database has no version
// number, and columns that this version does not know can be left from an older one too.
var ErrOtherSchema = errors.New("store: the database is from another version of Ratchet (if from an older one, the server updates it when it starts)")

// OpenReadOnly opens the database at dbPath for one that only reads, such as a command
// beside a running server: it migrates nothing, and every write fails. It never makes
// a database (the error is then os.ErrNotExist), and refuses one that lacks a table or
// column of this version (ErrOtherSchema).
func OpenReadOnly(dbPath string) (*SQLiteStore, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	want, err := wantedColumns()
	if err != nil {
		return nil, err
	}
	db, err := openReadOnly(dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open read-only: %w", err)
	}
	db.SetMaxOpenConns(1) // as Open: the store relies on it
	s := &SQLiteStore{db: db, activePrivileged: map[string]bool{}}
	have, err := s.columns()
	if err == nil {
		for c := range want {
			if !have[c] {
				err = fmt.Errorf("%w (it has no %s)", ErrOtherSchema, c)
				break
			}
		}
	}
	if err == nil {
		err = s.latchPrivileged()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// wantedColumns are the columns of a database that Open has just made.
var wantedColumns = sync.OnceValues(func() (map[string]bool, error) {
	s, err := Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.columns()
})

// columns returns the "table.column" of every table.
func (s *SQLiteStore) columns() (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT m.name || '.' || c.name FROM sqlite_master m JOIN pragma_table_info(m.name) c WHERE m.type = 'table'`)
	if err != nil {
		return nil, fmt.Errorf("store: read the schema: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, fmt.Errorf("store: read the schema: %w", err)
		}
		out[c] = true
	}
	return out, rows.Err()
}
