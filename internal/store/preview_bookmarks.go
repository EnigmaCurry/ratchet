package store

import (
	"context"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// AAD scopes for the two encrypted bookmark fields. A bookmark's name and
// path say what the owner is building, so in an encrypted Pod they are sealed
// under the Pod's DEK like the rest of its content. The port stays in the
// clear: it is a number the proxy hostname already shows.
const (
	previewBookmarkNameScope = "pod_preview_bookmarks.name"
	previewBookmarkPathScope = "pod_preview_bookmarks.path"
)

// ListPreviewBookmarks returns a Pod's preview bookmarks in display order.
// For an encrypted Pod it fails closed with model.ErrPodLocked while locked.
func (s *SQLiteStore) ListPreviewBookmarks(ctx context.Context, podID string) ([]model.PreviewBookmark, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, pod_id, name, port, path, sort_order, created_at FROM pod_preview_bookmarks
		 WHERE pod_id = ? ORDER BY sort_order ASC, created_at ASC, id ASC`, podID)
	if err != nil {
		return nil, err
	}
	out := []model.PreviewBookmark{}
	for rows.Next() {
		var b model.PreviewBookmark
		var createdAt int64
		if err := rows.Scan(&b.ID, &b.PodID, &b.Name, &b.Port, &b.Path, &b.SortOrder, &createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		b.CreatedAt = fromNanos(createdAt)
		out = append(out, b)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Resolve the DEK after the rows have closed (single shared connection).
	encFlag, dek, err := s.podWriteDEK(ctx, podID)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	if encFlag {
		for i := range out {
			if out[i].Name, err = vault.OpenPodText(dek, podID, previewBookmarkNameScope, out[i].Name); err != nil {
				return nil, err
			}
			if out[i].Path, err = vault.OpenPodText(dek, podID, previewBookmarkPathScope, out[i].Path); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// sealPreviewBookmark returns the name and path as they are stored.
func (s *SQLiteStore) sealPreviewBookmark(ctx context.Context, b model.PreviewBookmark) (name, path string, err error) {
	encFlag, dek, err := s.podWriteDEK(ctx, b.PodID)
	if err != nil {
		return "", "", err
	}
	defer vault.ZeroBytes(dek)
	name, path = b.Name, b.Path
	if encFlag {
		if name, err = vault.SealPodText(dek, b.PodID, previewBookmarkNameScope, name); err != nil {
			return "", "", err
		}
		if path, err = vault.SealPodText(dek, b.PodID, previewBookmarkPathScope, path); err != nil {
			return "", "", err
		}
	}
	return name, path, nil
}

// CreatePreviewBookmark adds a bookmark at the end of the Pod's list,
// generating an ID and timestamp when absent.
func (s *SQLiteStore) CreatePreviewBookmark(ctx context.Context, b model.PreviewBookmark) (model.PreviewBookmark, error) {
	if b.ID == "" {
		b.ID = newUUID()
	}
	if b.CreatedAt.IsZero() {
		b.CreatedAt = nowUTC()
	}
	name, path, err := s.sealPreviewBookmark(ctx, b)
	if err != nil {
		return model.PreviewBookmark{}, err
	}
	if err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(sort_order), 0) + 1 FROM pod_preview_bookmarks WHERE pod_id = ?`, b.PodID).Scan(&b.SortOrder); err != nil {
		return model.PreviewBookmark{}, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO pod_preview_bookmarks (id, pod_id, name, port, path, sort_order, created_at) VALUES (?,?,?,?,?,?,?)`,
		b.ID, b.PodID, name, b.Port, path, b.SortOrder, toNanos(b.CreatedAt)); err != nil {
		return model.PreviewBookmark{}, err
	}
	return b, nil
}

// UpdatePreviewBookmark replaces the name, port and path of one of a Pod's
// bookmarks. The Pod ID is part of the match, so a bookmark can never be
// edited through another Pod.
func (s *SQLiteStore) UpdatePreviewBookmark(ctx context.Context, b model.PreviewBookmark) error {
	name, path, err := s.sealPreviewBookmark(ctx, b)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE pod_preview_bookmarks SET name = ?, port = ?, path = ? WHERE id = ? AND pod_id = ?`,
		name, b.Port, path, b.ID, b.PodID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePreviewBookmark removes one of a Pod's bookmarks. It needs no key, so
// it works while the Pod is locked.
func (s *SQLiteStore) DeletePreviewBookmark(ctx context.Context, podID, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pod_preview_bookmarks WHERE id = ? AND pod_id = ?`, id, podID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// migratePreviewBookmarks seals bookmark names and paths that were stored in
// the clear before the Pod was encrypted.
func (s *SQLiteStore) migratePreviewBookmarks(ctx context.Context, podID string, dek []byte) error {
	type row struct {
		id, name, path string
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, path FROM pod_preview_bookmarks
		 WHERE pod_id = ? AND (name NOT LIKE ? OR path NOT LIKE ?)`,
		podID, "enc:v1:%", "enc:v1:%")
	if err != nil {
		return err
	}
	var pending []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.name, &r.path); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, r := range pending {
		name, path := r.name, r.path
		if !vault.IsEncryptedPodText(name) && name != "" {
			if name, err = vault.SealPodText(dek, podID, previewBookmarkNameScope, name); err != nil {
				return err
			}
		}
		if !vault.IsEncryptedPodText(path) && path != "" {
			if path, err = vault.SealPodText(dek, podID, previewBookmarkPathScope, path); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pod_preview_bookmarks SET name = ?, path = ? WHERE id = ?`, name, path, r.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}
