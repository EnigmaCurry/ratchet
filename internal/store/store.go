// Package store implements model.Store on top of SQLite (WAL + FTS5) via
// modernc.org/sqlite and database/sql.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/google/uuid"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a requested entity does not exist.
var ErrNotFound = errors.New("store: not found")

// SQLiteStore persists all Control Plane entities in a single SQLite database.
type SQLiteStore struct {
	db               *sql.DB
	activePrivileged map[string]bool // latched once at startup; immutable after Open
}

// Open opens (creating if necessary) the SQLite database at dbPath, applies the
// WAL/synchronous/foreign-keys/busy-timeout pragmas, creates the schema, and
// latches the set of currently-privileged pods.
func Open(dbPath string) (*SQLiteStore, error) {
	if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("store: create directory %q: %w", dir, err)
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	// A single shared connection serializes every operation, so concurrent
	// goroutines never observe SQLITE_BUSY. WAL still serves fast reads.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &SQLiteStore{db: db, activePrivileged: map[string]bool{}}

	var jm string
	if err := db.QueryRow("PRAGMA journal_mode=WAL;").Scan(&jm); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: pragma journal_mode: %w", err)
	}
	for _, stmt := range []string{
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: %q: %w", stmt, err)
		}
	}

	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.latchPrivileged(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handle.
func (s *SQLiteStore) Close() error { return s.db.Close() }

// IsPodPrivilegedActive reports whether the given pod was privileged when the
// store was opened (i.e. the last daemon startup latched it).
func (s *SQLiteStore) IsPodPrivilegedActive(podID string) bool {
	return s.activePrivileged[podID]
}

func (s *SQLiteStore) latchPrivileged() error {
	rows, err := s.db.Query(`SELECT id FROM pods WHERE privileged = 1`)
	if err != nil {
		return fmt.Errorf("store: latch privileged pods: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("store: latch privileged pods: %w", err)
		}
		s.activePrivileged[id] = true
	}
	return rows.Err()
}

// applyPrivileged populates the derived privileged-active/restart fields from
// the startup-latched set. Toggling Privileged persists but only becomes
// PrivilegedActive after a store reopen (daemon restart).
func (s *SQLiteStore) applyPrivileged(p *model.Pod) {
	p.PrivilegedActive = s.activePrivileged[p.ID]
	p.PrivilegedRestartNeeded = p.Privileged != p.PrivilegedActive
}

func (s *SQLiteStore) migrate() error {
	// Drop legacy FTS5 delete/update triggers created before 1bc4350 that used
	// external-content `VALUES ('delete', ...)` syntax on the normal content-storing
	// `messages_fts` table (which caused `SQL logic error` on message/bot deletion),
	// so `schemaStatements` below recreates them with `DELETE FROM messages_fts`.
	_, _ = s.db.Exec(`DROP TRIGGER IF EXISTS messages_ad;`)
	_, _ = s.db.Exec(`DROP TRIGGER IF EXISTS messages_au;`)

	for i, stmt := range schemaStatements {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: migrate statement %d: %w", i, err)
		}
	}
	// Idempotent column addition for databases created before vision_model
	// existed (existing /data/ratchet.db upgrades automatically). The duplicate
	// column error is ignored so re-running Open is safe.
	if _, err := s.db.Exec(`ALTER TABLE bots ADD COLUMN vision_model TEXT NOT NULL DEFAULT ''`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("store: migrate bots.vision_model: %w", err)
		}
	}
	for _, alter := range []struct {
		name string
		sql  string
	}{
		{"pods.cpu_limit", `ALTER TABLE pods ADD COLUMN cpu_limit REAL NOT NULL DEFAULT 0`},
		{"pods.memory_limit_mb", `ALTER TABLE pods ADD COLUMN memory_limit_mb INTEGER NOT NULL DEFAULT 0`},
		{"pods.encrypted", `ALTER TABLE pods ADD COLUMN encrypted INTEGER NOT NULL DEFAULT 0`},
		{"pods.encrypted_dek", `ALTER TABLE pods ADD COLUMN encrypted_dek TEXT NOT NULL DEFAULT ''`},
		{"pods.auto_lock_seconds", `ALTER TABLE pods ADD COLUMN auto_lock_seconds INTEGER NOT NULL DEFAULT 0`},
	} {
		if _, err := s.db.Exec(alter.sql); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				return fmt.Errorf("store: migrate %s: %w", alter.name, err)
			}
		}
	}
	// Pre-existing webauthn_credentials rows created before user_verification existed
	// were enrolled under `userVerification: "preferred"` (which prompted for PIN and
	// may have wrapped the Vault key under CTAP2 `credWithUV`). Mark those legacy rows
	// 'preferred' so the next touch-only unlock seamlessly migrates their slot to 'discouraged'.
	if _, err := s.db.Exec(`ALTER TABLE webauthn_credentials ADD COLUMN user_verification TEXT NOT NULL DEFAULT 'discouraged'`); err == nil {
		_, _ = s.db.Exec(`UPDATE webauthn_credentials SET user_verification = 'preferred'`)
	} else if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
		return fmt.Errorf("store: migrate webauthn_credentials.user_verification: %w", err)
	}
	return nil
}

// --- helpers ---------------------------------------------------------------

type rowScanner interface {
	Scan(dest ...any) error
}

func newUUID() string { return uuid.NewString() }

func nowUTC() time.Time { return time.Now().UTC() }

// All timestamps are persisted as UTC Unix nanoseconds (INTEGER) so ordering
// and comparisons in SQL are exact and format-independent.
func toNanos(t time.Time) int64 { return t.UTC().UnixNano() }

func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

func validateSlugOrName(v, what string) error {
	if v == "" {
		return fmt.Errorf("store: %s must not be empty", what)
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
			return fmt.Errorf("store: %s %q must be lowercase alphanumeric, hyphen, or underscore", what, v)
		}
	}
	return nil
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func marshalMap(m map[string]string) string {
	if m == nil {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func marshalStringSlice(s []string) string {
	if s == nil {
		return "[]"
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func marshalToolCalls(tc []model.ToolCall) string {
	if tc == nil {
		return "[]"
	}
	b, err := json.Marshal(tc)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func marshalSkills(skills []model.SkillMeta) string {
	if skills == nil {
		return "[]"
	}
	b, err := json.Marshal(skills)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func unmarshalMap(s string) map[string]string {
	m := map[string]string{}
	if s != "" {
		_ = json.Unmarshal([]byte(s), &m)
	}
	return m
}

func unmarshalStringSlice(s string) []string {
	out := []string{}
	if s != "" {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return out
}

func unmarshalToolCalls(s string) []model.ToolCall {
	out := []model.ToolCall{}
	if s != "" {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return out
}

func unmarshalSkills(s string) []model.SkillMeta {
	out := []model.SkillMeta{}
	if s != "" {
		_ = json.Unmarshal([]byte(s), &out)
	}
	return out
}

// nullableString returns nil for an empty string so a FOREIGN KEY column can be
// stored as NULL instead of an empty string.
func nullableString(v string) any {
	if v == "" {
		return nil
	}
	return v
}

var _ model.Store = (*SQLiteStore)(nil)
