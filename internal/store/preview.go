package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// PreviewKeyLen is the length of a Pod's preview key: 10 random bytes as
// unpadded lowercase base32.
const PreviewKeyLen = 16

var previewKeyEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

func newPreviewKey() (string, error) {
	b := make([]byte, 10)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return strings.ToLower(previewKeyEncoding.EncodeToString(b)), nil
}

// EnsurePodPreviewKey returns the Pod's preview key, generating and storing
// one on first use. The key names the Pod in preview hostnames
// (<port>-<key>.<preview domain>) so the Pod ID never appears in DNS. It is
// not a credential: the preview handler authenticates every request itself.
//
// The key is deliberately kept off model.Pod, so a Pod restored from an
// archive never inherits the archived Pod's key and gets a fresh one here.
func (s *SQLiteStore) EnsurePodPreviewKey(ctx context.Context, podID string) (string, error) {
	for attempt := 0; attempt < 3; attempt++ {
		var key string
		err := s.db.QueryRowContext(ctx, `SELECT preview_key FROM pods WHERE id = ?`, podID).Scan(&key)
		if err == sql.ErrNoRows {
			return "", ErrNotFound
		}
		if err != nil {
			return "", err
		}
		if key != "" {
			return key, nil
		}
		fresh, err := newPreviewKey()
		if err != nil {
			return "", err
		}
		// Only fill an empty key, so two concurrent callers agree on the
		// winner. A (vanishingly unlikely) collision with another Pod's key
		// violates the unique index and is retried with a new key.
		if _, err := s.db.ExecContext(ctx, `UPDATE pods SET preview_key = ? WHERE id = ? AND preview_key = ''`, fresh, podID); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") {
				continue
			}
			return "", err
		}
	}
	return "", ErrNotFound
}

// GetPodByPreviewKey returns the Pod that owns key, or ErrNotFound.
func (s *SQLiteStore) GetPodByPreviewKey(ctx context.Context, key string) (model.Pod, error) {
	if len(key) != PreviewKeyLen {
		return model.Pod{}, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+podColumns+` FROM pods WHERE preview_key = ?`, key)
	var pod model.Pod
	if err := s.scanPod(row, &pod); err != nil {
		if err == sql.ErrNoRows {
			return model.Pod{}, ErrNotFound
		}
		return model.Pod{}, err
	}
	s.applyPrivileged(&pod)
	return pod, nil
}

// GetAuthSession returns a login session by its ID, or ErrNotFound. The
// preview proxy uses it to check, on every request, that the login a preview
// session was opened under still exists; expiry is the caller's to check.
func (s *SQLiteStore) GetAuthSession(ctx context.Context, id string) (model.AuthSession, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+authSessionColumns+` FROM auth_sessions WHERE id = ?`, id)
	var sess model.AuthSession
	if err := scanAuthSession(row, &sess); err != nil {
		if err == sql.ErrNoRows {
			return model.AuthSession{}, ErrNotFound
		}
		return model.AuthSession{}, err
	}
	return sess, nil
}
