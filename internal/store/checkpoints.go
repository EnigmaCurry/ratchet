package store

import (
	"context"
	"database/sql"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const checkpointColumns = `id, bot_id, covered_through_seq, summary_markdown, token_estimate, created_at`

func scanCheckpoint(sc rowScanner, cp *model.Checkpoint) error {
	var createdAt int64
	if err := sc.Scan(&cp.ID, &cp.BotID, &cp.CoveredThroughSeq, &cp.SummaryMarkdown, &cp.TokenEstimate, &createdAt); err != nil {
		return err
	}
	cp.CreatedAt = fromNanos(createdAt)
	return nil
}

// CreateCheckpoint inserts a compaction checkpoint. For encrypted Pods the
// summary is sealed at rest while the returned checkpoint keeps plaintext.
func (s *SQLiteStore) CreateCheckpoint(ctx context.Context, cp model.Checkpoint) (model.Checkpoint, error) {
	if cp.ID == "" {
		cp.ID = newUUID()
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = nowUTC()
	}
	podID, encrypted, err := s.botPodEncryption(ctx, cp.BotID)
	if err != nil {
		return model.Checkpoint{}, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return model.Checkpoint{}, err
	}
	defer vault.ZeroBytes(dek)

	summary := cp.SummaryMarkdown
	if encFlag {
		if summary, err = vault.SealPodText(dek, podID, "checkpoints.summary", summary); err != nil {
			return model.Checkpoint{}, err
		}
	}

	_, err = s.db.ExecContext(ctx,
		`INSERT INTO checkpoints (`+checkpointColumns+`) VALUES (?,?,?,?,?,?)`,
		cp.ID, cp.BotID, cp.CoveredThroughSeq, summary, cp.TokenEstimate, toNanos(cp.CreatedAt),
	)
	if err != nil {
		return model.Checkpoint{}, err
	}
	return cp, nil
}

// GetCheckpoint returns a checkpoint by ID, decrypting its summary when the
// owning Pod is encrypted (and unlocked).
func (s *SQLiteStore) GetCheckpoint(ctx context.Context, id string) (model.Checkpoint, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+checkpointColumns+` FROM checkpoints WHERE id = ?`, id)
	var cp model.Checkpoint
	if err := scanCheckpoint(row, &cp); err != nil {
		if err == sql.ErrNoRows {
			return model.Checkpoint{}, ErrNotFound
		}
		return model.Checkpoint{}, err
	}
	// Resolve botID -> podID & decrypt AFTER the row query has closed, so the
	// single shared connection never deadlocks (MaxOpenConns(1)).
	podID, encrypted, err := s.botPodEncryption(ctx, cp.BotID)
	if err != nil {
		return model.Checkpoint{}, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return model.Checkpoint{}, err
	}
	defer vault.ZeroBytes(dek)
	if encFlag {
		if cp.SummaryMarkdown, err = vault.OpenPodText(dek, podID, "checkpoints.summary", cp.SummaryMarkdown); err != nil {
			return model.Checkpoint{}, err
		}
	}
	return cp, nil
}

// ListCheckpoints returns a bot's checkpoints ordered by covered_through_seq.
func (s *SQLiteStore) ListCheckpoints(ctx context.Context, botID string) ([]model.Checkpoint, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return nil, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	rows, err := s.db.QueryContext(ctx, `SELECT `+checkpointColumns+` FROM checkpoints WHERE bot_id = ? ORDER BY covered_through_seq ASC`, botID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cps := []model.Checkpoint{}
	for rows.Next() {
		var cp model.Checkpoint
		if err := scanCheckpoint(rows, &cp); err != nil {
			return nil, err
		}
		if encFlag {
			if cp.SummaryMarkdown, err = vault.OpenPodText(dek, podID, "checkpoints.summary", cp.SummaryMarkdown); err != nil {
				return nil, err
			}
		}
		cps = append(cps, cp)
	}
	return cps, rows.Err()
}
