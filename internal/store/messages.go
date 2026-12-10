package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// messageSelect joins pods for SenderPodSlug. SenderPodID/SenderPodSlug are
// NULL when empty.
const messageSelect = `SELECT m.seq, m.bot_id, m.pod_id, m.role, m.event_type, m.sender, m.sender_pod_id, m.chain_id, m.hop_count, m.content, m.reasoning_content, m.tool_calls_json, m.tool_call_id, m.blob_id, m.token_estimate, m.created_at, p.slug
FROM messages m LEFT JOIN pods p ON p.id = m.sender_pod_id `

func scanMessage(sc rowScanner, m *model.Message) error {
	var senderPodID, senderPodSlug sql.NullString
	var toolCallsJSON string
	var createdAt int64
	if err := sc.Scan(
		&m.Seq, &m.BotID, &m.PodID, &m.Role, &m.EventType, &m.Sender, &senderPodID,
		&m.ChainID, &m.HopCount, &m.Content, &m.ReasoningContent, &toolCallsJSON,
		&m.ToolCallID, &m.BlobID, &m.TokenEstimate, &createdAt, &senderPodSlug,
	); err != nil {
		return err
	}
	m.SenderPodID = senderPodID.String
	m.SenderPodSlug = senderPodSlug.String
	m.ToolCalls = unmarshalToolCalls(toolCallsJSON)
	m.CreatedAt = fromNanos(createdAt)
	return nil
}

func (s *SQLiteStore) queryMessages(ctx context.Context, query string, args ...any) ([]model.Message, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	msgs := []model.Message{}
	for rows.Next() {
		var m model.Message
		if err := scanMessage(rows, &m); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// AppendMessage inserts a message, returning it with its assigned seq.
func (s *SQLiteStore) AppendMessage(ctx context.Context, msg model.Message) (model.Message, error) {
	if msg.BotID == "" {
		return model.Message{}, fmt.Errorf("store: message bot_id must not be empty")
	}
	if msg.PodID == "" {
		var podID string
		err := s.db.QueryRowContext(ctx, `SELECT pod_id FROM bots WHERE id = ?`, msg.BotID).Scan(&podID)
		if err != nil {
			if err == sql.ErrNoRows {
				return model.Message{}, fmt.Errorf("store: bot %q not found", msg.BotID)
			}
			return model.Message{}, err
		}
		msg.PodID = podID
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = nowUTC()
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (bot_id, pod_id, role, event_type, sender, sender_pod_id, chain_id, hop_count, content, reasoning_content, tool_calls_json, tool_call_id, blob_id, token_estimate, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.BotID, msg.PodID, msg.Role, msg.EventType, msg.Sender, nullableString(msg.SenderPodID),
		msg.ChainID, msg.HopCount, msg.Content, msg.ReasoningContent, marshalToolCalls(msg.ToolCalls),
		msg.ToolCallID, msg.BlobID, msg.TokenEstimate, toNanos(msg.CreatedAt),
	)
	if err != nil {
		return model.Message{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return model.Message{}, err
	}
	msg.Seq = seq
	return msg, nil
}

// ListMessages returns messages for a bot in ascending seq order. A
// beforeSeq <= 0 returns the newest `limit` messages; beforeSeq > 0 returns up
// to `limit` messages with seq < beforeSeq.
func (s *SQLiteStore) ListMessages(ctx context.Context, botID string, beforeSeq int64, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	var query string
	var args []any
	if beforeSeq <= 0 {
		query = messageSelect + `WHERE m.bot_id = ? ORDER BY m.seq DESC LIMIT ?`
		args = []any{botID, limit}
	} else {
		query = messageSelect + `WHERE m.bot_id = ? AND m.seq < ? ORDER BY m.seq DESC LIMIT ?`
		args = []any{botID, beforeSeq, limit}
	}
	msgs, err := s.queryMessages(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	reverse(msgs)
	return msgs, nil
}

// ListMessagesAfterSeq returns all messages with seq > afterSeq, ascending.
func (s *SQLiteStore) ListMessagesAfterSeq(ctx context.Context, botID string, afterSeq int64) ([]model.Message, error) {
	return s.queryMessages(ctx, messageSelect+`WHERE m.bot_id = ? AND m.seq > ? ORDER BY m.seq ASC`, botID, afterSeq)
}

// ListMessagesRange returns messages with seq >= startSeq, ascending, up to limit.
func (s *SQLiteStore) ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	return s.queryMessages(ctx, messageSelect+`WHERE m.bot_id = ? AND m.seq >= ? ORDER BY m.seq ASC LIMIT ?`, botID, startSeq, limit)
}

// SearchMessagesFTS runs an FTS5 match over a bot's messages, strictly scoped
// to botID. User punctuation is quoted into literal phrase tokens so it can
// never produce an FTS5 syntax error.
func (s *SQLiteStore) SearchMessagesFTS(ctx context.Context, botID, query string, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	match := sanitizeFTS5Query(query)
	if match == "" {
		return []model.Message{}, nil
	}
	const q = `SELECT m.seq, m.bot_id, m.pod_id, m.role, m.event_type, m.sender, m.sender_pod_id, m.chain_id, m.hop_count, m.content, m.reasoning_content, m.tool_calls_json, m.tool_call_id, m.blob_id, m.token_estimate, m.created_at, p.slug
FROM messages_fts f
JOIN messages m ON m.seq = f.rowid
LEFT JOIN pods p ON p.id = m.sender_pod_id
WHERE f.messages_fts MATCH ? AND f.bot_id = ?
ORDER BY m.seq DESC LIMIT ?`
	return s.queryMessages(ctx, q, match, botID, limit)
}

func reverse(msgs []model.Message) {
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
}

// sanitizeFTS5Query turns free-form user input into a whitespace-separated
// list of double-quoted phrase tokens, so punctuation and FTS5 operators are
// matched literally rather than parsed as query syntax.
func sanitizeFTS5Query(query string) string {
	fields := strings.Fields(query)
	tokens := make([]string, 0, len(fields))
	for _, f := range fields {
		if !hasAlnum(f) {
			continue
		}
		f = strings.ReplaceAll(f, `"`, `""`)
		tokens = append(tokens, `"`+f+`"`)
	}
	return strings.Join(tokens, " ")
}

func hasAlnum(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return true
		}
	}
	return false
}
