package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

var _ model.PodBootStore = (*SQLiteStore)(nil)

// bootContent is what pin_json and ask_json hold.
type bootContent struct {
	SHA256  string `json:"sha256"`
	Content []byte `json:"content"`
}

func sealBootContent(encrypted bool, dek []byte, podID, scope string, f model.BootFile) (string, error) {
	b, err := json.Marshal(bootContent{SHA256: f.SHA256(), Content: f.Content})
	if err != nil {
		return "", err
	}
	if !encrypted {
		return string(b), nil
	}
	return vault.SealPodText(dek, podID, scope, string(b))
}

// openBootContent returns nil for an empty column.
func openBootContent(encrypted bool, dek []byte, podID, scope, raw string) (*bootContent, error) {
	if raw == "" {
		return nil, nil
	}
	if encrypted {
		plain, err := vault.OpenPodText(dek, podID, scope, raw)
		if err != nil {
			return nil, fmt.Errorf("store: open %s: %w", scope, err)
		}
		raw = plain
	}
	var c bootContent
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, fmt.Errorf("store: decode %s: %w", scope, err)
	}
	return &c, nil
}

type bootRow struct {
	kind, pinRaw, pinnedBy                 string
	askID, askStatus, askRaw, askContainer string
	askProblem                             string
	decidedBy                              string
	pinnedAt, askAt, decidedAt             int64
}

const bootColumns = `kind, pin_json, pinned_by, pinned_at, ask_id, ask_status, ask_json, ask_problem, ask_container, ask_at, decided_by, decided_at`

func scanBootRow(sc rowScanner) (bootRow, error) {
	var r bootRow
	err := sc.Scan(&r.kind, &r.pinRaw, &r.pinnedBy, &r.pinnedAt, &r.askID, &r.askStatus, &r.askRaw, &r.askProblem, &r.askContainer, &r.askAt, &r.decidedBy, &r.decidedAt)
	return r, err
}

func (r bootRow) ask(podID string, c bootContent) model.PodBootAsk {
	a := model.PodBootAsk{
		ID: r.askID, PodID: podID, Kind: r.kind, Status: r.askStatus, Problem: r.askProblem,
		Content: c.Content, SHA256: c.SHA256, ContainerID: r.askContainer,
		CreatedAt: fromNanos(r.askAt), DecidedBy: r.decidedBy,
	}
	if r.decidedAt > 0 {
		t := fromNanos(r.decidedAt)
		a.DecidedAt = &t
	}
	return a
}

// clearAsk is the SET list that drops a row's approval.
const clearAsk = `ask_id = '', ask_status = '', ask_json = '', ask_problem = '', ask_container = '', ask_at = 0, decided_by = '', decided_at = 0`

// CheckPodBootFile implements model.PodBootStore. Reading and changing the row
// is one transaction, so an approval given meanwhile is either seen or refused.
func (s *SQLiteStore) CheckPodBootFile(ctx context.Context, podID, containerID string, f model.BootFile, now time.Time) (model.BootVerdict, error) {
	var v model.BootVerdict
	encrypted, dek, err := s.podWriteDEK(ctx, podID)
	if err != nil {
		return v, err
	}
	defer vault.ZeroBytes(dek)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return v, err
	}
	defer tx.Rollback()

	row, err := scanBootRow(tx.QueryRowContext(ctx, `SELECT `+bootColumns+` FROM pod_boot_files WHERE pod_id = ? AND kind = ?`, podID, f.Kind))
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return v, err
	}

	keep := false // the open approval stays as it is
	switch {
	case f.Problem != "":
		v.Held = model.BootHeldProblem
		keep = row.askStatus == v.Held && row.askProblem == f.Problem
		v.Changed = !keep
	case !f.Runs:
	default:
		sha := f.SHA256()
		pin, err := openBootContent(encrypted, dek, podID, podBootPinScope, row.pinRaw)
		if err != nil {
			return v, err
		}
		if pin != nil && pin.SHA256 == sha {
			v.Run = true
			break
		}
		ask, err := openBootContent(encrypted, dek, podID, podBootAskScope, row.askRaw)
		if err != nil {
			return v, err
		}
		if row.askID != "" && ask != nil && ask.SHA256 == sha {
			v.Held, keep = row.askStatus, true
			break
		}
		v.Held, v.Asked, v.Changed = model.BootHeldPending, true, true
	}

	switch {
	case v.Asked:
		sealed, err := sealBootContent(encrypted, dek, podID, podBootAskScope, f)
		if err != nil {
			return v, err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pod_boot_files (pod_id, kind, ask_id, ask_status, ask_json, ask_container, ask_at) VALUES (?,?,?,?,?,?,?)
			 ON CONFLICT(pod_id, kind) DO UPDATE SET ask_id = excluded.ask_id, ask_status = excluded.ask_status, ask_json = excluded.ask_json, ask_problem = '',
			   ask_container = excluded.ask_container, ask_at = excluded.ask_at, decided_by = '', decided_at = 0`,
			podID, f.Kind, "boot-"+newUUID(), model.BootHeldPending, sealed, containerID, toNanos(now)); err != nil {
			return v, err
		}
	case keep:
		if _, err := tx.ExecContext(ctx, `UPDATE pod_boot_files SET ask_container = ? WHERE pod_id = ? AND kind = ?`, containerID, podID, f.Kind); err != nil {
			return v, err
		}
	case f.Problem != "":
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO pod_boot_files (pod_id, kind, ask_status, ask_problem, ask_container, ask_at) VALUES (?,?,?,?,?,?)
			 ON CONFLICT(pod_id, kind) DO UPDATE SET ask_id = '', ask_status = excluded.ask_status, ask_json = '', ask_problem = excluded.ask_problem,
			   ask_container = excluded.ask_container, ask_at = excluded.ask_at, decided_by = '', decided_at = 0`,
			podID, f.Kind, model.BootHeldProblem, f.Problem, containerID, toNanos(now)); err != nil {
			return v, err
		}
	case row.askStatus != "":
		v.Changed = true
		if _, err := tx.ExecContext(ctx, `UPDATE pod_boot_files SET `+clearAsk+` WHERE pod_id = ? AND kind = ?`, podID, f.Kind); err != nil {
			return v, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.BootVerdict{}, err
	}
	return v, nil
}

// ApprovedPodBootContent implements model.PodBootStore.
func (s *SQLiteStore) ApprovedPodBootContent(ctx context.Context, podID, kind string) ([]byte, error) {
	encrypted, dek, err := s.podReadDEK(ctx, podID)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	var raw string
	err = s.db.QueryRowContext(ctx, `SELECT pin_json FROM pod_boot_files WHERE pod_id = ? AND kind = ?`, podID, kind).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pin, err := openBootContent(encrypted, dek, podID, podBootPinScope, raw)
	if err != nil || pin == nil {
		return nil, err
	}
	return pin.Content, nil
}

// ClearPodBootFiles implements model.PodBootStore.
func (s *SQLiteStore) ClearPodBootFiles(ctx context.Context, podID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM pod_boot_files WHERE pod_id = ?`, podID)
	return err
}

// ListPodBootFiles implements model.PodBootStore.
func (s *SQLiteStore) ListPodBootFiles(ctx context.Context, podID string) ([]model.PodBootAsk, []model.PodBootPin, error) {
	encrypted, dek, err := s.podReadDEK(ctx, podID)
	if err != nil {
		return nil, nil, err
	}
	defer vault.ZeroBytes(dek)
	rows, err := s.db.QueryContext(ctx, `SELECT `+bootColumns+` FROM pod_boot_files WHERE pod_id = ? ORDER BY kind`, podID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var asks []model.PodBootAsk
	var pins []model.PodBootPin
	for rows.Next() {
		r, err := scanBootRow(rows)
		if err != nil {
			return nil, nil, err
		}
		pin, err := openBootContent(encrypted, dek, podID, podBootPinScope, r.pinRaw)
		if err != nil {
			return nil, nil, err
		}
		if pin != nil {
			pins = append(pins, model.PodBootPin{Kind: r.kind, Content: pin.Content, SHA256: pin.SHA256, PinnedBy: r.pinnedBy, PinnedAt: fromNanos(r.pinnedAt)})
		}
		ask, err := openBootContent(encrypted, dek, podID, podBootAskScope, r.askRaw)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case ask != nil && r.askID != "":
			asks = append(asks, r.ask(podID, *ask))
		case r.askStatus == model.BootHeldProblem:
			asks = append(asks, r.ask(podID, bootContent{}))
		}
	}
	return asks, pins, rows.Err()
}

// DecidePodBootAsk implements model.PodBootStore. A denied approval may still
// be approved (the owner changed their mind), not denied again.
func (s *SQLiteStore) DecidePodBootAsk(ctx context.Context, podID, askID, sha256 string, approve bool, by string, now time.Time) (model.PodBootAsk, error) {
	encrypted, dek, err := s.podWriteDEK(ctx, podID)
	if err != nil {
		return model.PodBootAsk{}, err
	}
	defer vault.ZeroBytes(dek)
	if askID == "" {
		return model.PodBootAsk{}, model.ErrBootAskNotOpen
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.PodBootAsk{}, err
	}
	defer tx.Rollback()
	row, err := scanBootRow(tx.QueryRowContext(ctx, `SELECT `+bootColumns+` FROM pod_boot_files WHERE pod_id = ? AND ask_id = ?`, podID, askID))
	if errors.Is(err, sql.ErrNoRows) {
		return model.PodBootAsk{}, model.ErrBootAskNotOpen
	}
	if err != nil {
		return model.PodBootAsk{}, err
	}
	if row.askStatus != model.BootHeldPending && !(approve && row.askStatus == model.BootHeldDenied) {
		return model.PodBootAsk{}, model.ErrBootAskNotOpen
	}
	c, err := openBootContent(encrypted, dek, podID, podBootAskScope, row.askRaw)
	if err != nil {
		return model.PodBootAsk{}, err
	}
	f := model.BootFile{Kind: row.kind, Runs: true}
	if c != nil {
		f.Content = c.Content
	}
	if c == nil || c.SHA256 != sha256 || f.SHA256() != sha256 {
		return model.PodBootAsk{}, model.ErrBootAskHashMismatch
	}
	if approve {
		sealed, err := sealBootContent(encrypted, dek, podID, podBootPinScope, f)
		if err != nil {
			return model.PodBootAsk{}, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE pod_boot_files SET pin_json = ?, pinned_by = ?, pinned_at = ?, `+clearAsk+` WHERE pod_id = ? AND ask_id = ?`,
			sealed, by, toNanos(now), podID, askID)
		if err != nil {
			return model.PodBootAsk{}, err
		}
	} else if _, err := tx.ExecContext(ctx, `UPDATE pod_boot_files SET ask_status = ?, decided_by = ?, decided_at = ? WHERE pod_id = ? AND ask_id = ?`,
		model.BootHeldDenied, by, toNanos(now), podID, askID); err != nil {
		return model.PodBootAsk{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.PodBootAsk{}, err
	}
	return row.ask(podID, *c), nil
}

// CountPendingPodBootAsks implements model.PodBootStore. Lock-safe.
func (s *SQLiteStore) CountPendingPodBootAsks(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pod_id, COUNT(1) FROM pod_boot_files WHERE ask_status IN (?, ?) GROUP BY pod_id`, model.BootHeldPending, model.BootHeldProblem)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out[id] = n
	}
	return out, rows.Err()
}

// HeldPodBootFiles implements model.PodBootStore. Lock-safe.
func (s *SQLiteStore) HeldPodBootFiles(ctx context.Context, podID, containerID string) ([]model.BootHeld, error) {
	if containerID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT kind, ask_status, ask_problem FROM pod_boot_files WHERE pod_id = ? AND ask_container = ? AND ask_status != '' ORDER BY kind`, podID, containerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.BootHeld
	for rows.Next() {
		var h model.BootHeld
		if err := rows.Scan(&h.Kind, &h.State, &h.Detail); err != nil {
			return nil, err
		}
		h.Path = model.BootFilePath(h.Kind)
		out = append(out, h)
	}
	return out, rows.Err()
}

// migratePodBootFiles seals rows written before the Pod was encrypted.
func (s *SQLiteStore) migratePodBootFiles(ctx context.Context, podID string, dek []byte) error {
	for _, c := range []struct{ column, scope string }{{"pin_json", podBootPinScope}, {"ask_json", podBootAskScope}} {
		rows, err := s.db.QueryContext(ctx, `SELECT kind, `+c.column+` FROM pod_boot_files WHERE pod_id = ?`, podID)
		if err != nil {
			return err
		}
		plain := map[string]string{}
		for rows.Next() {
			var kind, raw string
			if err := rows.Scan(&kind, &raw); err != nil {
				rows.Close()
				return err
			}
			if raw != "" && !vault.IsEncryptedPodText(raw) {
				plain[kind] = raw
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for kind, raw := range plain {
			sealed, err := vault.SealPodText(dek, podID, c.scope, raw)
			if err != nil {
				return err
			}
			if _, err := s.db.ExecContext(ctx, `UPDATE pod_boot_files SET `+c.column+` = ? WHERE pod_id = ? AND kind = ? AND `+c.column+` = ?`, sealed, podID, kind, raw); err != nil {
				return err
			}
		}
	}
	return nil
}
