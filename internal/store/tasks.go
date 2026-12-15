package store

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// RecordTaskChain associates a message chain_id with the task that owns it so
// inbound replies on that chain can be routed back to the task.
func (s *SQLiteStore) RecordTaskChain(ctx context.Context, chainID, taskID, podID string) error {
	if chainID == "" {
		return fmt.Errorf("store: task chain_id must not be empty")
	}
	if taskID == "" {
		return fmt.Errorf("store: task chain task_id must not be empty")
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO task_chains (chain_id, task_id, pod_id, created_at) VALUES (?,?,?,?)
		 ON CONFLICT(chain_id) DO NOTHING`,
		chainID, taskID, podID, toNanos(nowUTC()),
	)
	return err
}

// LookupTaskByChain returns the task owning a message chain, or ErrNotFound.
func (s *SQLiteStore) LookupTaskByChain(ctx context.Context, chainID string) (model.Bot, error) {
	var taskID string
	if err := s.db.QueryRowContext(ctx, `SELECT task_id FROM task_chains WHERE chain_id = ?`, chainID).Scan(&taskID); err != nil {
		if err == sql.ErrNoRows {
			return model.Bot{}, ErrNotFound
		}
		return model.Bot{}, err
	}
	return s.GetBot(ctx, taskID)
}

// ListTaskChainsByPod returns a pod's task chain records ordered by created_at.
func (s *SQLiteStore) ListTaskChainsByPod(ctx context.Context, podID string) ([]model.TaskChain, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT chain_id, task_id, pod_id, created_at FROM task_chains WHERE pod_id = ? ORDER BY created_at ASC, chain_id ASC`,
		podID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	chains := []model.TaskChain{}
	for rows.Next() {
		var c model.TaskChain
		var createdAt int64
		if err := rows.Scan(&c.ChainID, &c.TaskID, &c.PodID, &createdAt); err != nil {
			return nil, err
		}
		c.CreatedAt = fromNanos(createdAt)
		chains = append(chains, c)
	}
	return chains, rows.Err()
}
