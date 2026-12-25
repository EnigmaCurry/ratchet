// Package store implements model.Store on top of SQLite (WAL + FTS5) via
// modernc.org/sqlite and database/sql.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/secrets"
	"github.com/EnigmaCurry/ratchet/internal/vault"
	"github.com/google/uuid"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// ErrNotFound is returned when a requested entity does not exist. It wraps
// model.ErrNotFound, which the HTTP layer answers with a 404.
var ErrNotFound = fmt.Errorf("store: %w", model.ErrNotFound)

// notFoundError names what was not found ("store: bot \"x\" not found") and
// is ErrNotFound (and so model.ErrNotFound) for errors.Is.
type notFoundError struct{ what string }

func (e notFoundError) Error() string { return "store: " + e.what + " not found" }
func (e notFoundError) Is(target error) bool {
	return target == ErrNotFound || target == model.ErrNotFound
}

// SQLiteStore persists all Control Plane entities in a single SQLite database.
type SQLiteStore struct {
	db               *sql.DB
	hold             *sql.DB         // see Open; nil if not opened by it
	read             *sql.DB         // see reader; nil if not opened by Open
	activePrivileged map[string]bool // latched once at startup; immutable after Open

	krMu    sync.RWMutex
	keyring model.PodKeyring
	sealer  *secrets.Sealer // see SetSealer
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

	// Every transaction takes the write lock when it begins, and so waits for its turn.
	// By default SQLite takes it at the first write, and if the transaction has read
	// before and another process has written since, that write fails at once
	// (SQLITE_BUSY_SNAPSHOT), whatever the busy_timeout. Those begun with
	// sql.TxOptions.ReadOnly take no lock.
	//
	// The pragmas are here because each connection needs them, and there can be more than
	// one after the other: when the context of a call ends while it runs, the driver
	// gives up its connection and database/sql opens another.
	params := "?_txlock=immediate&" + busyPragma + "&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)"
	if strings.Contains(dbPath, "?") {
		params = "&" + params[1:]
	}
	db, err := openLogged(dbPath + params)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	// A single shared connection serializes every operation, but for what Stop reads
	// (reader), so concurrent goroutines never observe SQLITE_BUSY. WAL still serves fast reads.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	s := &SQLiteStore{db: db, activePrivileged: map[string]bool{}}

	// The database keeps this one. It waits for the lock of an overlapping process (e.g. a
	// restarting daemon checkpointing WAL on close, or a concurrent CLI command), but not
	// if several change a new database to WAL at once: SQLite then refuses at once all but
	// one, whatever the busy_timeout.
	var jm string
	for began := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		var busy *sqlite.Error
		if err = db.QueryRow("PRAGMA journal_mode=WAL;").Scan(&jm); !errors.As(err, &busy) || busy.Code()&0xff != sqlite3.SQLITE_BUSY || time.Since(began) > model.StoreBusyTimeout {
			break
		}
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("store: pragma journal_mode: %w", err)
	}

	// A second connection that reads once and then does nothing until Close. In WAL mode
	// SQLite keeps its shared lock on the file for as long, by which OpenExclusive of
	// another process knows that the database is in use. The connection above has that lock
	// too, but not while it is replaced after a cancelled call.
	if s.hold, err = sql.Open("sqlite", dbPath+params); err == nil {
		s.hold.SetMaxOpenConns(1)
		err = s.hold.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(new(int))
	}
	if err != nil {
		s.Close()
		return nil, fmt.Errorf("store: hold the database: %w", err)
	}

	if err := s.migrate(); err != nil {
		s.Close()
		return nil, err
	}
	if jm == "wal" { // else a write keeps readers out, or the database is in memory and each connection has its own
		if s.read, err = sql.Open("sqlite", dbPath+params+"&_pragma=query_only(ON)"); err != nil {
			s.Close()
			return nil, fmt.Errorf("store: open sqlite for reading: %w", err)
		}
		s.read.SetMaxOpenConns(1)
	}
	if err := s.latchPrivileged(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Close closes the underlying database handles.
func (s *SQLiteStore) Close() error {
	if s.hold != nil {
		s.hold.Close()
	}
	if s.read != nil {
		s.read.Close()
	}
	return s.db.Close()
}

type stopKey struct{}

// ForStop marks the context of a request to stop a bot. See reader.
func ForStop(ctx context.Context) context.Context { return context.WithValue(ctx, stopKey{}, true) }

func forStop(ctx context.Context) bool { return ctx.Value(stopKey{}) != nil }

// reader is for what a request reads before it is let through: its session, user, bot, Pod
// and membership. Only for Stop is it another connection than that of all other calls. A
// write that waits for another process has that one for as long, and Stop must get through
// to end the wait.
//
// It does not see what that write is about to change, so Stop is also let through for
// someone whose access is being taken away: it does no harm. Any other request must queue
// behind the write. Never use it inside a transaction: it misses what the caller has not
// committed.
func (s *SQLiteStore) reader(ctx context.Context) *sql.DB {
	if s.read != nil && forStop(ctx) {
		return s.read
	}
	return s.db
}

// SetKeyring wires the in-memory Vault keyring used to seal/open Pod content at
// rest. A nil keyring means encrypted Pods fail closed (model.ErrPodLocked).
//
// It also has the Vault cancel, at each unlock and before the key can be used, the commands
// of the Pod that were approved before and have not started: none may outlive a lock.
func (s *SQLiteStore) SetKeyring(kr model.PodKeyring) {
	if v, ok := kr.(*vault.Vault); ok && v != nil {
		v.BeforeUnlock(func(ctx context.Context, podID string) error {
			_, err := s.CancelApprovedBashApprovalsByPod(ctx, podID, model.ApprovalCancelledByLock, nowUTC())
			return err
		})
		v.ReadPodWith(s.GetPod)
	}
	s.krMu.Lock()
	defer s.krMu.Unlock()
	s.keyring = kr
}

// podEncrypted reads a Pod's encrypted flag without opening a rows cursor or tx,
// so it can be called on s.db before any *sql.Rows / *sql.Tx is opened (the DB
// is pinned to a single connection via SetMaxOpenConns(1)).
func (s *SQLiteStore) podEncrypted(ctx context.Context, podID string) (bool, error) {
	var encrypted int
	if err := s.db.QueryRowContext(ctx, `SELECT encrypted FROM pods WHERE id = ?`, podID).Scan(&encrypted); err != nil {
		if err == sql.ErrNoRows {
			return false, ErrNotFound
		}
		return false, err
	}
	return encrypted != 0, nil
}

// botPodEncryption resolves a bot's pod_id and encrypted flag from the bots/pods
// join in one query (safe to run before opening rows/tx on s.db).
func (s *SQLiteStore) botPodEncryption(ctx context.Context, botID string) (string, bool, error) {
	var podID string
	var encrypted int
	err := s.db.QueryRowContext(ctx,
		`SELECT b.pod_id, p.encrypted FROM bots b JOIN pods p ON p.id = b.pod_id WHERE b.id = ?`,
		botID).Scan(&podID, &encrypted)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", false, ErrNotFound
		}
		return "", false, err
	}
	return podID, encrypted != 0, nil
}

// resolveDEK returns the 32-byte DEK for an encrypted Pod (or ErrPodLocked when
// locked / no keyring). For unencrypted Pods it returns (false, nil, nil). The
// returned DEK is a fresh copy the caller must zero.
func (s *SQLiteStore) resolveDEK(podID string, encrypted bool) (bool, []byte, error) {
	if !encrypted {
		return false, nil, nil
	}
	s.krMu.RLock()
	kr := s.keyring
	s.krMu.RUnlock()
	if kr == nil {
		return true, nil, model.ErrPodLocked
	}
	dek, ok := kr.PeekPodDEK(podID)
	if !ok || len(dek) != 32 {
		vault.ZeroBytes(dek)
		return true, nil, model.ErrPodLocked
	}
	return true, dek, nil
}

// podWriteDEK resolves the encryption state and DEK for a Pod being written.
func (s *SQLiteStore) podWriteDEK(ctx context.Context, podID string) (bool, []byte, error) {
	encrypted, err := s.podEncrypted(ctx, podID)
	if err != nil {
		return false, nil, err
	}
	return s.resolveDEK(podID, encrypted)
}

// podReadDEK resolves the encryption state and DEK for a Pod being read.
func (s *SQLiteStore) podReadDEK(ctx context.Context, podID string) (bool, []byte, error) {
	encrypted, err := s.podEncrypted(ctx, podID)
	if err != nil {
		return false, nil, err
	}
	return s.resolveDEK(podID, encrypted)
}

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
		{"pods.owner_user_id", `ALTER TABLE pods ADD COLUMN owner_user_id TEXT NOT NULL DEFAULT ''`},
		{"pods.cpu_limit", `ALTER TABLE pods ADD COLUMN cpu_limit REAL NOT NULL DEFAULT 0`},
		{"pods.memory_limit_mb", `ALTER TABLE pods ADD COLUMN memory_limit_mb INTEGER NOT NULL DEFAULT 0`},
		{"pods.encrypted", `ALTER TABLE pods ADD COLUMN encrypted INTEGER NOT NULL DEFAULT 0`},
		{"pods.encrypted_dek", `ALTER TABLE pods ADD COLUMN encrypted_dek TEXT NOT NULL DEFAULT ''`},
		{"pods.ssh_enabled", `ALTER TABLE pods ADD COLUMN ssh_enabled INTEGER NOT NULL DEFAULT 0`},
		{"pods.speech_enabled", `ALTER TABLE pods ADD COLUMN speech_enabled INTEGER NOT NULL DEFAULT 0`},
		{"pods.auto_lock_seconds", `ALTER TABLE pods ADD COLUMN auto_lock_seconds INTEGER NOT NULL DEFAULT 0`},
		{"pods.sort_order", `ALTER TABLE pods ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`},
		{"pods.preview_key", `ALTER TABLE pods ADD COLUMN preview_key TEXT NOT NULL DEFAULT ''`},
		{"pods.extra_packages", `ALTER TABLE pods ADD COLUMN extra_packages TEXT NOT NULL DEFAULT '[]'`},
		{"pods.egress_policy", `ALTER TABLE pods ADD COLUMN egress_policy TEXT NOT NULL DEFAULT ''`},
		{"pods.bash_approval_policy", `ALTER TABLE pods ADD COLUMN bash_approval_policy TEXT NOT NULL DEFAULT ''`},
		{"pods.sandbox_image_set_by", `ALTER TABLE pods ADD COLUMN sandbox_image_set_by TEXT NOT NULL DEFAULT ''`},
		{"auth_bootstrap_tokens.role", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN role TEXT NOT NULL DEFAULT ''`},
		{"auth_bootstrap_tokens.invited_by", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN invited_by TEXT NOT NULL DEFAULT ''`},
		{"auth_bootstrap_tokens.granted_llm_model_id", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN granted_llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"auth_bootstrap_tokens.granted_vision_llm_model_id", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN granted_vision_llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"auth_bootstrap_tokens.max_pods", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN max_pods INTEGER NOT NULL DEFAULT 0`},
		{"auth_bootstrap_tokens.max_running_pods", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN max_running_pods INTEGER NOT NULL DEFAULT 0`},
		{"auth_bootstrap_tokens.max_total_cpus", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN max_total_cpus REAL NOT NULL DEFAULT 0`},
		{"auth_bootstrap_tokens.max_total_memory_mb", `ALTER TABLE auth_bootstrap_tokens ADD COLUMN max_total_memory_mb INTEGER NOT NULL DEFAULT 0`},
		{"bots.tts_enabled", `ALTER TABLE bots ADD COLUMN tts_enabled INTEGER NOT NULL DEFAULT 0`},
		{"bots.tts_voice", `ALTER TABLE bots ADD COLUMN tts_voice TEXT NOT NULL DEFAULT ''`},
		{"bots.tts_style", `ALTER TABLE bots ADD COLUMN tts_style TEXT NOT NULL DEFAULT ''`},
		{"bots.tts_style_prompt", `ALTER TABLE bots ADD COLUMN tts_style_prompt TEXT NOT NULL DEFAULT ''`},
		{"bots.avatar_head", `ALTER TABLE bots ADD COLUMN avatar_head TEXT NOT NULL DEFAULT ''`},
		{"bots.avatar_config", `ALTER TABLE bots ADD COLUMN avatar_config TEXT NOT NULL DEFAULT ''`},
		{"bots.sort_order", `ALTER TABLE bots ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`},
		{"bots.archived", `ALTER TABLE bots ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`},
		{"bots.disable_auto_tasks", `ALTER TABLE bots ADD COLUMN disable_auto_tasks INTEGER NOT NULL DEFAULT 0`},
		{"bots.kind", `ALTER TABLE bots ADD COLUMN kind TEXT NOT NULL DEFAULT 'bot'`},
		{"bots.parent_bot_id", `ALTER TABLE bots ADD COLUMN parent_bot_id TEXT NOT NULL DEFAULT ''`},
		{"bots.task_title", `ALTER TABLE bots ADD COLUMN task_title TEXT NOT NULL DEFAULT ''`},
		{"bots.task_title_manual", `ALTER TABLE bots ADD COLUMN task_title_manual INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_description", `ALTER TABLE bots ADD COLUMN task_description TEXT NOT NULL DEFAULT ''`},
		{"bots.task_status", `ALTER TABLE bots ADD COLUMN task_status TEXT NOT NULL DEFAULT ''`},
		{"bots.task_seq", `ALTER TABLE bots ADD COLUMN task_seq INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_closed_at", `ALTER TABLE bots ADD COLUMN task_closed_at INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_result", `ALTER TABLE bots ADD COLUMN task_result TEXT NOT NULL DEFAULT ''`},
		{"bots.task_context_snapshot", `ALTER TABLE bots ADD COLUMN task_context_snapshot TEXT NOT NULL DEFAULT ''`},
		{"bots.task_origin", `ALTER TABLE bots ADD COLUMN task_origin TEXT NOT NULL DEFAULT ''`},
		{"bots.task_mode", `ALTER TABLE bots ADD COLUMN task_mode TEXT NOT NULL DEFAULT ''`},
		{"bots.task_reported_to_parent", `ALTER TABLE bots ADD COLUMN task_reported_to_parent INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_description_manual", `ALTER TABLE bots ADD COLUMN task_description_manual INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_requester_bot_id", `ALTER TABLE bots ADD COLUMN task_requester_bot_id TEXT NOT NULL DEFAULT ''`},
		{"bots.task_requester_pod_id", `ALTER TABLE bots ADD COLUMN task_requester_pod_id TEXT NOT NULL DEFAULT ''`},
		{"bots.task_requester_chain_id", `ALTER TABLE bots ADD COLUMN task_requester_chain_id TEXT NOT NULL DEFAULT ''`},
		{"bots.task_requester_hop", `ALTER TABLE bots ADD COLUMN task_requester_hop INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_requester_task_id", `ALTER TABLE bots ADD COLUMN task_requester_task_id TEXT NOT NULL DEFAULT ''`},
		{"bots.next_task_seq", `ALTER TABLE bots ADD COLUMN next_task_seq INTEGER NOT NULL DEFAULT 0`},
		{"messages.tool_error_resolved", `ALTER TABLE messages ADD COLUMN tool_error_resolved INTEGER NOT NULL DEFAULT 0`},
		{"messages.tool_error_resolution", `ALTER TABLE messages ADD COLUMN tool_error_resolution TEXT NOT NULL DEFAULT ''`},
		{"messages.origin", `ALTER TABLE messages ADD COLUMN origin TEXT NOT NULL DEFAULT ''`},
		{"user_settings.tts_pronunciations_json", `ALTER TABLE user_settings ADD COLUMN tts_pronunciations_json TEXT NOT NULL DEFAULT ''`},
		{"user_settings.push_prefs_json", `ALTER TABLE user_settings ADD COLUMN push_prefs_json TEXT NOT NULL DEFAULT '{}'`},
		{"push_devices.last_event_id", `ALTER TABLE push_devices ADD COLUMN last_event_id TEXT NOT NULL DEFAULT ''`},
		{"push_devices.last_event_at", `ALTER TABLE push_devices ADD COLUMN last_event_at TEXT`},
		{"push_devices.last_payload_json", `ALTER TABLE push_devices ADD COLUMN last_payload_json TEXT NOT NULL DEFAULT ''`},
		{"mailbox_events.request_id", `ALTER TABLE mailbox_events ADD COLUMN request_id TEXT NOT NULL DEFAULT ''`},
		{"speech_events.tone", `ALTER TABLE speech_events ADD COLUMN tone TEXT NOT NULL DEFAULT ''`},
		{"users.allow_private_llm_endpoints", `ALTER TABLE users ADD COLUMN allow_private_llm_endpoints INTEGER NOT NULL DEFAULT 0`},
		{"bots.llm_model_id", `ALTER TABLE bots ADD COLUMN llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"bots.vision_llm_model_id", `ALTER TABLE bots ADD COLUMN vision_llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"bots.task_llm_model_id", `ALTER TABLE bots ADD COLUMN task_llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"bots.task_share_parent_context", `ALTER TABLE bots ADD COLUMN task_share_parent_context INTEGER NOT NULL DEFAULT 0`},
		{"bots.task_fallback_noticed_key", `ALTER TABLE bots ADD COLUMN task_fallback_noticed_key TEXT NOT NULL DEFAULT ''`},
		{"bots.holds_parent_context", `ALTER TABLE bots ADD COLUMN holds_parent_context INTEGER NOT NULL DEFAULT 0`},
		{"user_settings.default_llm_model_id", `ALTER TABLE user_settings ADD COLUMN default_llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"user_settings.default_vision_llm_model_id", `ALTER TABLE user_settings ADD COLUMN default_vision_llm_model_id TEXT NOT NULL DEFAULT ''`},
		{"user_llm_grants.token_limit", `ALTER TABLE user_llm_grants ADD COLUMN token_limit INTEGER NOT NULL DEFAULT 0`},
		{"user_llm_grants.budget_period", `ALTER TABLE user_llm_grants ADD COLUMN budget_period TEXT NOT NULL DEFAULT ''`},
		{"bot_budget_pauses.purpose", `ALTER TABLE bot_budget_pauses ADD COLUMN purpose TEXT NOT NULL DEFAULT ''`},
		{"bot_budget_pauses.pause_reason", `ALTER TABLE bot_budget_pauses ADD COLUMN pause_reason TEXT NOT NULL DEFAULT ''`},
	} {
		if _, err := s.db.Exec(alter.sql); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				return fmt.Errorf("store: migrate %s: %w", alter.name, err)
			}
		}
	}
	if _, err := s.db.Exec(`ALTER TABLE webauthn_credentials ADD COLUMN user_verification TEXT NOT NULL DEFAULT 'preferred'`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("store: migrate webauthn_credentials.user_verification: %w", err)
		}
	}
	if _, err := s.db.Exec(`ALTER TABLE webauthn_credentials ADD COLUMN can_login INTEGER NOT NULL DEFAULT 0`); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("store: migrate webauthn_credentials.can_login: %w", err)
		}
	}
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_pods_owner ON pods(owner_user_id)`); err != nil {
		return fmt.Errorf("store: migrate idx_pods_owner: %w", err)
	}
	// preview_key is added above for existing DBs, so its index is created here.
	// Partial: Pods that have never been previewed all hold the empty key.
	if _, err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_pods_preview_key ON pods(preview_key) WHERE preview_key != ''`); err != nil {
		return fmt.Errorf("store: migrate idx_pods_preview_key: %w", err)
	}
	// The parent_bot_id column is added above for existing DBs, so the index is
	// created after the ALTER TABLE migrations (not in schemaStatements).
	if _, err := s.db.Exec(`CREATE INDEX IF NOT EXISTS idx_bots_parent ON bots(parent_bot_id)`); err != nil {
		return fmt.Errorf("store: migrate idx_bots_parent: %w", err)
	}
	// Created after ALTER TABLE mailbox_events ADD COLUMN request_id so both
	// fresh and legacy DBs receive the partial unique index cleanly.
	if _, err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_mailbox_bot_request_id ON mailbox_events(bot_id, request_id) WHERE request_id != ''`); err != nil {
		return fmt.Errorf("store: migrate idx_mailbox_bot_request_id: %w", err)
	}
	_ = s.execIfAny(`SELECT 1 FROM pods WHERE owner_user_id = '' AND created_by != ''`,
		`UPDATE pods SET owner_user_id = created_by WHERE owner_user_id = '' AND created_by != ''`)
	_ = s.execIfAny(`SELECT 1 FROM pods p WHERE p.owner_user_id != '' AND NOT EXISTS (SELECT 1 FROM pod_members m WHERE m.pod_id = p.id AND m.user_id = p.owner_user_id)`,
		`INSERT OR IGNORE INTO pod_members (pod_id, user_id, role, created_at) SELECT id, owner_user_id, 'owner', created_at FROM pods WHERE owner_user_id != ''`)

	// Matrix bridge immediate-idle triggers. Created after ALTER TABLE
	// migrations so legacy DBs have users.disabled, pods.owner_user_id, and
	// bots.archived before the triggers reference them.
	for _, trg := range []string{
		`CREATE TRIGGER IF NOT EXISTS users_disabled_matrix_au AFTER UPDATE OF disabled ON users WHEN new.disabled = 1 AND old.disabled = 0 BEGIN
			UPDATE matrix_rooms SET state = 'idle' WHERE state IN ('active','left') AND bot_id IN
				(SELECT b.id FROM bots b JOIN pods p ON p.id = b.pod_id WHERE p.owner_user_id = new.id);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS pods_owner_matrix_au AFTER UPDATE OF owner_user_id ON pods WHEN old.owner_user_id != new.owner_user_id BEGIN
			UPDATE matrix_rooms SET state = 'idle' WHERE state IN ('active','left') AND bot_id IN
				(SELECT id FROM bots WHERE pod_id = new.id);
		END;`,
		`CREATE TRIGGER IF NOT EXISTS bots_archived_matrix_au AFTER UPDATE OF archived ON bots WHEN new.archived = 1 AND old.archived = 0 BEGIN
			UPDATE matrix_rooms SET state = 'idle' WHERE state IN ('active','left') AND bot_id = new.id;
		END;`,
	} {
		if _, err := s.db.Exec(trg); err != nil {
			return fmt.Errorf("store: migrate matrix idle trigger: %w", err)
		}
	}
	if err := s.migrateMatrixMXIDs(); err != nil {
		return fmt.Errorf("store: migrate matrix mxids: %w", err)
	}

	// Backfill task_mode for legacy task rows created before task_mode existed:
	// bot-origin tasks keep auto-close ("one_off") behaviour and user-origin
	// tasks stay "open_ended". Real bots keep task_mode = ''.
	const noTaskMode = `SELECT 1 FROM bots WHERE kind = 'task' AND task_mode = ''`
	if err := s.execIfAny(noTaskMode, `UPDATE bots SET task_mode = ? WHERE kind = ? AND task_mode = '' AND task_origin = ?`, model.TaskModeOneOff, model.BotKindTask, model.TaskOriginBot); err != nil {
		return fmt.Errorf("store: migrate backfill task_mode one_off: %w", err)
	}
	if err := s.execIfAny(noTaskMode, `UPDATE bots SET task_mode = ? WHERE kind = ? AND task_mode = '' AND task_origin != ?`, model.TaskModeOpenEnded, model.BotKindTask, model.TaskOriginBot); err != nil {
		return fmt.Errorf("store: migrate backfill task_mode open_ended: %w", err)
	}

	// After the columns that the triggers name. This also replaces those of older
	// versions: ones from before 1bc4350 used the external-content
	// `VALUES ('delete', ...)` syntax, which made deleting a message or bot fail, and
	// others put the text of encrypted Pods into the index.
	if err := s.syncSearchTriggers(context.Background()); err != nil {
		return fmt.Errorf("store: migrate message search triggers: %w", err)
	}
	// Scrub any pre-existing FTS rows that duplicate plaintext message bodies of
	// encrypted Pods (replacing the triggers above does not rewrite the index).
	const ofEncryptedPods = `FROM messages_fts WHERE bot_id IN (SELECT b.id FROM bots b JOIN pods p ON p.id = b.pod_id WHERE p.encrypted = 1)`
	if err := s.execIfAny(`SELECT 1 `+ofEncryptedPods, `DELETE `+ofEncryptedPods); err != nil {
		return fmt.Errorf("store: migrate scrub encrypted fts: %w", err)
	}
	// Also those of a bot elsewhere, by the Pod of the message itself.
	const inEncryptedPods = `SELECT d.id FROM messages_fts_docsize d JOIN messages m ON m.seq = d.id WHERE m.pod_id IN (SELECT id FROM pods WHERE encrypted = 1)`
	if err := s.execIfAny(inEncryptedPods, `DELETE FROM messages_fts WHERE rowid IN (`+inEncryptedPods+`)`); err != nil {
		return fmt.Errorf("store: migrate scrub encrypted fts: %w", err)
	}
	if _, _, err := s.repairSearchIndex(context.Background()); err != nil {
		return fmt.Errorf("store: repair message search index: %w", err)
	}
	return nil
}

// --- helpers ---------------------------------------------------------------

// execIfAny runs stmt if find has a row. Open does its writes so: one that changes
// nothing takes the write lock all the same, for which it has to wait beside a server
// that writes, and may wait in vain.
func (s *SQLiteStore) execIfAny(find, stmt string, args ...any) error {
	var found bool
	if err := s.db.QueryRow(`SELECT EXISTS (` + find + `)`).Scan(&found); err != nil || !found {
		return err
	}
	_, err := s.db.Exec(stmt, args...)
	return err
}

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

// IsForeignKeyViolation reports whether err is a write refused because a row it
// refers to is not there: mostly a Pod, bot or task that was deleted after the
// caller had read it.
func IsForeignKeyViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "FOREIGN KEY constraint failed")
}

// IsStoreError reports whether err is surely the store's: SQLite's own, or one with the
// text of the store or of database/sql, also within another. The store passes some errors
// on as they come (a context's, a file's); those are not told from others.
func IsStoreError(err error) bool {
	var refused *sqlite.Error
	return errors.As(err, &refused) || (err != nil && storeErrorText.MatchString(err.Error()))
}

var storeErrorText = regexp.MustCompile(`(^|: )(store|sql): `)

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

func unmarshalOptionalStringSlice(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil || len(out) == 0 {
		return nil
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
