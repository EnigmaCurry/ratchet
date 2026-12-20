package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const migrationSandboxImageAdminOnly = "pods.sandbox_image.admin_only"

// SandboxImageMigration counts what MigrateSandboxImages did.
type SandboxImageMigration struct {
	// Defaulted rows held the operator image (or the old built-in default, or
	// a derived per-Pod package image) and now hold "" (follow
	// RATCHET_SANDBOX_IMAGE).
	Defaulted int
	// DefaultedPodIDs are those rows' Pods. A container or derived
	// extra-packages image from before may still be built on the old base:
	// the caller stops their containers (the sandbox rebuilds a derived
	// image whose recorded base is not the current one).
	DefaultedPodIDs []string
	// Approved rows hold a custom image on a Pod whose owner is an active
	// admin; the owner is recorded as the admin who set it.
	Approved int
	// Quarantined rows hold a custom image on a non-admin's Pod: it is kept
	// but not used until an admin approves it or the owner resets it.
	Quarantined []QuarantinedSandboxImage
}

// QuarantinedSandboxImage names one Pod quarantined by the migration.
type QuarantinedSandboxImage struct {
	PodID        string
	PodSlug      string
	OwnerUserID  string
	SandboxImage string
}

// MigrateSandboxImages runs once per database (store_migrations marker) when
// custom sandbox images became admin-only:
//
//   - a row naming operatorImage, the old built-in default
//     (model.DefaultSandboxImage) or a derived "ratchet-pod-img-*" tag is
//     rewritten to "" so the Pod follows RATCHET_SANDBOX_IMAGE from now on;
//   - a custom image on a Pod owned by an active admin is recorded as set by
//     that owner (trusted);
//   - any other custom image is left as it is with no setter, which makes it
//     quarantined: the sandbox refuses to start the Pod until an admin
//     approves it or the owner resets it to the default.
//
// Later calls return a zero result. Quarantine itself does not depend on this
// migration: any custom image without a setter is refused at boot.
func (s *SQLiteStore) MigrateSandboxImages(ctx context.Context, operatorImage string) (SandboxImageMigration, error) {
	var out SandboxImageMigration
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()

	var name string
	err = tx.QueryRowContext(ctx, `SELECT name FROM store_migrations WHERE name = ?`, migrationSandboxImageAdminOnly).Scan(&name)
	if err == nil {
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, fmt.Errorf("store: read migration marker: %w", err)
	}

	type row struct {
		id, slug, owner, image, setBy string
		ownerAdmin                    bool
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.id, p.slug, CASE WHEN p.owner_user_id != '' THEN p.owner_user_id ELSE p.created_by END,
		p.sandbox_image, p.sandbox_image_set_by,
		COALESCE((SELECT 1 FROM users u WHERE u.id = (CASE WHEN p.owner_user_id != '' THEN p.owner_user_id ELSE p.created_by END)
			AND LOWER(TRIM(u.role)) = ? AND u.disabled = 0), 0)
		FROM pods p`, model.UserRoleAdmin)
	if err != nil {
		return out, fmt.Errorf("store: read pods.sandbox_image: %w", err)
	}
	var all []row
	for rows.Next() {
		var r row
		var admin int
		if err := rows.Scan(&r.id, &r.slug, &r.owner, &r.image, &r.setBy, &admin); err != nil {
			_ = rows.Close()
			return out, err
		}
		r.ownerAdmin = admin != 0
		all = append(all, r)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	for _, r := range all {
		img := strings.TrimSpace(r.image)
		switch {
		case img == "":
			continue
		case model.IsDefaultSandboxImage(img, operatorImage) || img == model.DefaultSandboxImage || strings.HasPrefix(img, "ratchet-pod-img-"):
			if _, err := tx.ExecContext(ctx, `UPDATE pods SET sandbox_image = '', sandbox_image_set_by = '' WHERE id = ?`, r.id); err != nil {
				return out, fmt.Errorf("store: migrate pods.sandbox_image: %w", err)
			}
			out.Defaulted++
			out.DefaultedPodIDs = append(out.DefaultedPodIDs, r.id)
		case strings.TrimSpace(r.setBy) != "":
			continue
		case r.ownerAdmin:
			if _, err := tx.ExecContext(ctx, `UPDATE pods SET sandbox_image_set_by = ? WHERE id = ?`, r.owner, r.id); err != nil {
				return out, fmt.Errorf("store: migrate pods.sandbox_image_set_by: %w", err)
			}
			out.Approved++
		default:
			out.Quarantined = append(out.Quarantined, QuarantinedSandboxImage{PodID: r.id, PodSlug: r.slug, OwnerUserID: r.owner, SandboxImage: img})
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO store_migrations (name, applied_at) VALUES (?, ?)`, migrationSandboxImageAdminOnly, toNanos(nowUTC())); err != nil {
		return out, fmt.Errorf("store: write migration marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return SandboxImageMigration{}, err
	}
	return out, nil
}

// MigrationDerivedPodImagesPurged marks that every derived per-Pod image from
// before custom images became admin-only has been removed from the engine
// (cmd/ratchet records it once SandboxManager.PurgeDerivedPodImages succeeds).
const MigrationDerivedPodImagesPurged = "sandbox.derived_pod_images.purged"

// HasMigration reports whether the one-shot step name has been recorded.
func (s *SQLiteStore) HasMigration(ctx context.Context, name string) (bool, error) {
	var got string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM store_migrations WHERE name = ?`, name).Scan(&got)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// RecordMigration records the one-shot step name as done (idempotent).
func (s *SQLiteStore) RecordMigration(ctx context.Context, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO store_migrations (name, applied_at) VALUES (?, ?)`, name, toNanos(nowUTC()))
	return err
}
