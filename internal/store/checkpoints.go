package store

import (
	"context"
	"database/sql"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

const checkpointColumns = `id, bot_id, covered_through_seq, summary_markdown, token_estimate, created_at`

func scanCheckpoint(sc rowScanner, cp *model.Checkpoint) error {
	var createdAt int64
	return sc.Scan(&cp.ID, &cp.BotID, &cp.CoveredThroughSeq, &cp.SummaryMarkdown, &cp.TokenEstimate, &createdAt)
}

// CreateCheckpoint inserts a compaction checkpoint.
func (s *SQLiteStore) CreateCheckpoint(ctx context.Context, cp model.Checkpoint) (model.Checkpoint, error) {
	if cp.ID == "" {
		cp.ID = newUUID()
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = nowUTC()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO checkpoints (`+checkpointColumns+`) VALUES (?,?,?,?,?,?)`,
		cp.ID, cp.BotID, cp.CoveredThroughSeq, cp.SummaryMarkdown, cp.TokenEstimate, toNanos(cp.CreatedAt),
	)
	if err != nil {
		return model.Checkpoint{}, err
	}
	return cp, nil
}

// GetCheckpoint returns a checkpoint by ID.
func (s *SQLiteStore) GetCheckpoint(ctx context.Context, id string) (model.Checkpoint, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+checkpointColumns+` FROM checkpoints WHERE id = ?`, id)
	var cp model.Checkpoint
	if err := scanCheckpoint(row, &cp); err != nil {
		if err == sql.ErrNoRows {
			return model.Checkpoint{}, ErrNotFound
		}
		return model.Checkpoint{}, err
	}
	return cp, nil
}

// ListCheckpoints returns a bot's checkpoints ordered by covered_through_seq.
func (s *SQLiteStore) ListCheckpoints(ctx context.Context, botID string) ([]model.Checkpoint, error) {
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
		cps = append(cps, cp)
	}
	return cps, rows.Err()
}
