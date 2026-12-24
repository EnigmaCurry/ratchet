package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"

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
		"_pragma": {"busy_timeout(5000)", "query_only(1)"},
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
