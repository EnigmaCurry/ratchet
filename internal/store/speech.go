package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const speechEventSelect = `SELECT id, bot_id, pod_id, text, voice, tone, phase, seq, created_at FROM speech_events `

// scanSpeechEvent scans a speech_events row, unsealing the text column when a
// DEK is provided (encrypted Pods store ciphertext at rest).
func scanSpeechEvent(sc rowScanner, ev *model.SpeechEvent, dek []byte, podID string) error {
	var createdAt int64
	if err := sc.Scan(&ev.ID, &ev.BotID, &ev.PodID, &ev.Text, &ev.Voice, &ev.Tone, &ev.Phase, &ev.Seq, &createdAt); err != nil {
		return err
	}
	if dek != nil {
		var err error
		if ev.Text, err = vault.OpenPodText(dek, podID, "speech_events.text", ev.Text); err != nil {
			return err
		}
	}
	ev.CreatedAt = fromNanos(createdAt)
	return nil
}

func (s *SQLiteStore) querySpeechEvents(ctx context.Context, dek []byte, podID, query string, args ...any) ([]model.SpeechEvent, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	evs := []model.SpeechEvent{}
	for rows.Next() {
		var ev model.SpeechEvent
		if err := scanSpeechEvent(rows, &ev, dek, podID); err != nil {
			return nil, err
		}
		evs = append(evs, ev)
	}
	return evs, rows.Err()
}

// AppendSpeechEvent inserts a spoken statement, returning it with its assigned
// id. For encrypted Pods the SQLite row holds ciphertext while the returned
// SpeechEvent keeps its plaintext text so in-turn callers see the original.
func (s *SQLiteStore) AppendSpeechEvent(ctx context.Context, ev model.SpeechEvent) (model.SpeechEvent, error) {
	if ev.BotID == "" {
		return model.SpeechEvent{}, fmt.Errorf("store: speech event bot_id must not be empty")
	}
	if strings.TrimSpace(ev.Text) == "" {
		return model.SpeechEvent{}, fmt.Errorf("store: speech event text must not be empty")
	}
	var encrypted bool
	if ev.PodID == "" {
		podID, enc, err := s.botPodEncryption(ctx, ev.BotID)
		if err != nil {
			if err == ErrNotFound {
				return model.SpeechEvent{}, notFoundError{what: fmt.Sprintf("bot %q", ev.BotID)}
			}
			return model.SpeechEvent{}, err
		}
		ev.PodID = podID
		encrypted = enc
	} else {
		enc, err := s.podEncrypted(ctx, ev.PodID)
		if err != nil {
			if err == ErrNotFound {
				return model.SpeechEvent{}, notFoundError{what: fmt.Sprintf("pod %q", ev.PodID)}
			}
			return model.SpeechEvent{}, err
		}
		encrypted = enc
	}
	if ev.CreatedAt.IsZero() {
		ev.CreatedAt = nowUTC()
	}

	encFlag, dek, err := s.resolveDEK(ev.PodID, encrypted)
	if err != nil {
		return model.SpeechEvent{}, err
	}
	defer vault.ZeroBytes(dek)

	text := ev.Text
	if encFlag {
		if text, err = vault.SealPodText(dek, ev.PodID, "speech_events.text", text); err != nil {
			return model.SpeechEvent{}, err
		}
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO speech_events (bot_id, pod_id, text, voice, tone, phase, seq, created_at)
		 VALUES (?,?,?,?,?,?,?,?)`,
		ev.BotID, ev.PodID, text, ev.Voice, ev.Tone, ev.Phase, ev.Seq, toNanos(ev.CreatedAt),
	)
	if err != nil {
		return model.SpeechEvent{}, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return model.SpeechEvent{}, err
	}
	ev.ID = id
	return ev, nil
}

// ListSpeechEvents returns a bot's speech events in ascending id order. A
// beforeID <= 0 returns the newest `limit` events; beforeID > 0 returns up to
// `limit` events with id < beforeID.
func (s *SQLiteStore) ListSpeechEvents(ctx context.Context, botID string, beforeID int64, limit int) ([]model.SpeechEvent, error) {
	if limit <= 0 {
		return []model.SpeechEvent{}, nil
	}
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.SpeechEvent{}, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	_ = encFlag

	var query string
	var args []any
	if beforeID <= 0 {
		query = speechEventSelect + `WHERE bot_id = ? ORDER BY id DESC LIMIT ?`
		args = []any{botID, limit}
	} else {
		query = speechEventSelect + `WHERE bot_id = ? AND id < ? ORDER BY id DESC LIMIT ?`
		args = []any{botID, beforeID, limit}
	}
	evs, err := s.querySpeechEvents(ctx, dek, podID, query, args...)
	if err != nil {
		return nil, err
	}
	reverseSpeechEvents(evs)
	return evs, nil
}

func reverseSpeechEvents(evs []model.SpeechEvent) {
	for i, j := 0, len(evs)-1; i < j; i, j = i+1, j-1 {
		evs[i], evs[j] = evs[j], evs[i]
	}
}
