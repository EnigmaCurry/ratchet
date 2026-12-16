package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const messageSelectCols = `SELECT m.seq, m.bot_id, m.pod_id, m.role, m.event_type, m.sender, m.sender_pod_id, m.chain_id, m.hop_count, m.content, m.reasoning_content, m.tool_calls_json, m.tool_call_id, m.tool_error_resolved, m.tool_error_resolution, m.blob_id, m.token_estimate, m.created_at, p.slug, COALESCE((SELECT ep.encrypted FROM pods ep WHERE ep.id = m.pod_id), 0)`

// messageSelect joins pods for SenderPodSlug. SenderPodID/SenderPodSlug are
// NULL when empty.
const messageSelect = messageSelectCols + `
FROM messages m LEFT JOIN pods p ON p.id = m.sender_pod_id `

func scanMessage(sc rowScanner, m *model.Message) error {
	return scanMessageWithDEK(sc, m, nil, "")
}

// scanMessageWithDEK scans a message row and, when dek is non-nil, decrypts the
// sealed content/reasoning/tool_calls/tool_error_resolution columns before
// unmarshaling tool calls. If the Pod is encrypted and dek is nil (a locked-pod
// scan), text fields fail closed to empty while keeping tool_error_resolved.
func scanMessageWithDEK(sc rowScanner, m *model.Message, dek []byte, podID string) error {
	var senderPodID, senderPodSlug sql.NullString
	var toolCallsJSON string
	var toolErrorResolvedInt int
	var rawResolution string
	var createdAt int64
	var podEncryptedInt int
	if err := sc.Scan(
		&m.Seq, &m.BotID, &m.PodID, &m.Role, &m.EventType, &m.Sender, &senderPodID,
		&m.ChainID, &m.HopCount, &m.Content, &m.ReasoningContent, &toolCallsJSON,
		&m.ToolCallID, &toolErrorResolvedInt, &rawResolution, &m.BlobID, &m.TokenEstimate, &createdAt, &senderPodSlug,
		&podEncryptedInt,
	); err != nil {
		return err
	}
	m.ToolErrorResolved = toolErrorResolvedInt != 0
	if dek != nil {
		var err error
		if m.Content, err = vault.OpenPodText(dek, podID, "messages.content", m.Content); err != nil {
			return err
		}
		if m.ReasoningContent, err = vault.OpenPodText(dek, podID, "messages.reasoning", m.ReasoningContent); err != nil {
			return err
		}
		if vault.IsEncryptedPodText(toolCallsJSON) {
			if toolCallsJSON, err = vault.OpenPodText(dek, podID, "messages.tool_calls", toolCallsJSON); err != nil {
				return err
			}
		}
		if m.ToolErrorResolution, err = vault.OpenPodText(dek, podID, messageToolErrorResolutionScope, rawResolution); err != nil {
			return err
		}
	} else if podEncryptedInt != 0 {
		// Locked encrypted Pod: fail closed on all textual columns (never leak
		// ciphertext or legacy unmigrated plaintext), preserving the boolean flag.
		m.Content = ""
		m.ReasoningContent = ""
		toolCallsJSON = "[]"
		m.ToolErrorResolution = ""
	} else if vault.IsEncryptedPodText(rawResolution) {
		m.ToolErrorResolution = ""
	} else {
		m.ToolErrorResolution = rawResolution
	}
	m.SenderPodID = senderPodID.String
	m.SenderPodSlug = senderPodSlug.String
	m.ToolCalls = unmarshalToolCalls(toolCallsJSON)
	m.CreatedAt = fromNanos(createdAt)
	return nil
}

func (s *SQLiteStore) queryMessages(ctx context.Context, dek []byte, podID, query string, args ...any) ([]model.Message, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	msgs := []model.Message{}
	for rows.Next() {
		var m model.Message
		if err := scanMessageWithDEK(rows, &m, dek, podID); err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	return msgs, rows.Err()
}

// AppendMessage inserts a message, returning it with its assigned seq. For
// encrypted Pods the SQLite row holds ciphertext while the returned Message
// keeps its plaintext fields so in-turn callers see the original content.
func (s *SQLiteStore) AppendMessage(ctx context.Context, msg model.Message) (model.Message, error) {
	if msg.BotID == "" {
		return model.Message{}, fmt.Errorf("store: message bot_id must not be empty")
	}
	var encrypted bool
	if msg.PodID == "" {
		podID, enc, err := s.botPodEncryption(ctx, msg.BotID)
		if err != nil {
			if err == ErrNotFound {
				return model.Message{}, fmt.Errorf("store: bot %q not found", msg.BotID)
			}
			return model.Message{}, err
		}
		msg.PodID = podID
		encrypted = enc
	} else {
		enc, err := s.podEncrypted(ctx, msg.PodID)
		if err != nil {
			if err == ErrNotFound {
				return model.Message{}, fmt.Errorf("store: pod %q not found", msg.PodID)
			}
			return model.Message{}, err
		}
		encrypted = enc
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = nowUTC()
	}

	encFlag, dek, err := s.resolveDEK(msg.PodID, encrypted)
	if err != nil {
		return model.Message{}, err
	}
	defer vault.ZeroBytes(dek)

	content := msg.Content
	reasoning := msg.ReasoningContent
	toolCallsJSON := marshalToolCalls(msg.ToolCalls)
	resolution := msg.ToolErrorResolution
	resolvedInt := 0
	if msg.ToolErrorResolved {
		resolvedInt = 1
	}
	if encFlag {
		if content, err = vault.SealPodText(dek, msg.PodID, "messages.content", content); err != nil {
			return model.Message{}, err
		}
		if reasoning, err = vault.SealPodText(dek, msg.PodID, "messages.reasoning", reasoning); err != nil {
			return model.Message{}, err
		}
		if len(msg.ToolCalls) > 0 {
			if toolCallsJSON, err = vault.SealPodText(dek, msg.PodID, "messages.tool_calls", toolCallsJSON); err != nil {
				return model.Message{}, err
			}
		} else {
			toolCallsJSON = "[]"
		}
		if resolution, err = vault.SealPodText(dek, msg.PodID, messageToolErrorResolutionScope, resolution); err != nil {
			return model.Message{}, err
		}
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (bot_id, pod_id, role, event_type, sender, sender_pod_id, chain_id, hop_count, content, reasoning_content, tool_calls_json, tool_call_id, tool_error_resolved, tool_error_resolution, blob_id, token_estimate, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		msg.BotID, msg.PodID, msg.Role, msg.EventType, msg.Sender, nullableString(msg.SenderPodID),
		msg.ChainID, msg.HopCount, content, reasoning, toolCallsJSON,
		msg.ToolCallID, resolvedInt, resolution, msg.BlobID, msg.TokenEstimate, toNanos(msg.CreatedAt),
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

// MarkToolErrorResolved marks the failed tool-result message matching
// toolCallID on botID as resolved with an optional rune-capped resolution note
// (sealing the note for encrypted Pods). It rejects unknown bots, missing or
// cross-bot toolCallIDs, non-tool or non-error tool messages, and locked
// encrypted Pods.
func (s *SQLiteStore) MarkToolErrorResolved(ctx context.Context, botID, toolCallID, resolution string) (model.Message, error) {
	if strings.TrimSpace(botID) == "" {
		return model.Message{}, fmt.Errorf("store: bot_id must not be empty")
	}
	if strings.TrimSpace(toolCallID) == "" {
		return model.Message{}, fmt.Errorf("store: tool_call_id must not be empty")
	}
	resolution = model.CapToolErrorResolution(resolution)
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		return model.Message{}, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return model.Message{}, err
	}
	defer vault.ZeroBytes(dek)

	candidates, err := s.queryMessages(ctx, dek, podID,
		messageSelect+`WHERE m.bot_id = ? AND m.tool_call_id = ? ORDER BY m.seq DESC`,
		botID, toolCallID,
	)
	if err != nil {
		return model.Message{}, err
	}
	if len(candidates) == 0 {
		return model.Message{}, fmt.Errorf("store: tool call %q not found for bot %q: %w", toolCallID, botID, ErrNotFound)
	}
	var target *model.Message
	for i := range candidates {
		if candidates[i].Role == "tool" {
			target = &candidates[i]
			break
		}
	}
	if target == nil {
		return model.Message{}, fmt.Errorf("store: message for tool_call_id %q has role %q, want \"tool\": %w", toolCallID, candidates[0].Role, ErrNotFound)
	}
	if !target.ToolErrorResolved {
		if target.EventType != model.EventToolResult || !model.IsToolResultError(target.Content) {
			return model.Message{}, fmt.Errorf("store: tool call %q: %w", toolCallID, model.ErrNotFailedToolResult)
		}
	}

	storedResolution := resolution
	if encFlag {
		if storedResolution, err = vault.SealPodText(dek, podID, messageToolErrorResolutionScope, resolution); err != nil {
			return model.Message{}, err
		}
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE messages SET tool_error_resolved = 1, tool_error_resolution = ? WHERE seq = ? AND bot_id = ? AND role = 'tool'`,
		storedResolution, target.Seq, botID,
	); err != nil {
		return model.Message{}, err
	}
	target.ToolErrorResolved = true
	target.ToolErrorResolution = resolution
	return *target, nil
}

// listMessagesRedactedWhenLocked reads a bot's messages in ascending seq order,
// decrypting when unlocked and redacting textual columns (including
// tool_error_resolution) to empty while keeping non-secret flags such as
// tool_error_resolved when the Pod is locked.
func (s *SQLiteStore) listMessagesRedactedWhenLocked(ctx context.Context, botID string) ([]model.Message, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.Message{}, nil
		}
		return nil, err
	}
	_, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		dek = nil
	}
	defer vault.ZeroBytes(dek)
	return s.queryMessages(ctx, dek, podID, messageSelect+`WHERE m.bot_id = ? ORDER BY m.seq ASC`, botID)
}

// ListMessages returns messages for a bot in ascending seq order. A
// beforeSeq <= 0 returns the newest `limit` messages; beforeSeq > 0 returns up
// to `limit` messages with seq < beforeSeq.
func (s *SQLiteStore) ListMessages(ctx context.Context, botID string, beforeSeq int64, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.Message{}, nil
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
	if beforeSeq <= 0 {
		query = messageSelect + `WHERE m.bot_id = ? ORDER BY m.seq DESC LIMIT ?`
		args = []any{botID, limit}
	} else {
		query = messageSelect + `WHERE m.bot_id = ? AND m.seq < ? ORDER BY m.seq DESC LIMIT ?`
		args = []any{botID, beforeSeq, limit}
	}
	msgs, err := s.queryMessages(ctx, dek, podID, query, args...)
	if err != nil {
		return nil, err
	}
	reverse(msgs)
	return msgs, nil
}

// ListMessagesAfterSeq returns all messages with seq > afterSeq, ascending.
func (s *SQLiteStore) ListMessagesAfterSeq(ctx context.Context, botID string, afterSeq int64) ([]model.Message, error) {
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.Message{}, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	_ = encFlag
	return s.queryMessages(ctx, dek, podID, messageSelect+`WHERE m.bot_id = ? AND m.seq > ? ORDER BY m.seq ASC`, botID, afterSeq)
}

// ListMessagesRange returns messages with seq >= startSeq, ascending, up to limit.
func (s *SQLiteStore) ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.Message{}, nil
		}
		return nil, err
	}
	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	_ = encFlag
	return s.queryMessages(ctx, dek, podID, messageSelect+`WHERE m.bot_id = ? AND m.seq >= ? ORDER BY m.seq ASC LIMIT ?`, botID, startSeq, limit)
}

// SearchMessagesFTS runs an FTS5 match over a bot's messages, strictly scoped
// to botID. User punctuation is quoted into literal phrase tokens so it can
// never produce an FTS5 syntax error. For encrypted Pods (whose content is never
// indexed in FTS) it decrypts and matches in-memory instead.
func (s *SQLiteStore) SearchMessagesFTS(ctx context.Context, botID, query string, limit int) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.Message{}, nil
		}
		return nil, err
	}
	if !encrypted {
		match := sanitizeFTS5Query(query)
		if match == "" {
			return []model.Message{}, nil
		}
		const q = messageSelectCols + `
FROM messages_fts f
JOIN messages m ON m.seq = f.rowid
LEFT JOIN pods p ON p.id = m.sender_pod_id
WHERE f.messages_fts MATCH ? AND f.bot_id = ?
ORDER BY m.seq DESC LIMIT ?`
		return s.queryMessages(ctx, nil, "", q, match, botID, limit)
	}

	encFlag, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)
	_ = encFlag

	tokens := searchTokens(query)
	if len(tokens) == 0 {
		return []model.Message{}, nil
	}
	msgs, err := s.queryMessages(ctx, dek, podID, messageSelect+`WHERE m.bot_id = ? ORDER BY m.seq DESC`, botID)
	if err != nil {
		return nil, err
	}
	results := []model.Message{}
	for _, m := range msgs {
		if containsAllTokens(strings.ToLower(m.Content), tokens) {
			results = append(results, m)
			if len(results) == limit {
				break
			}
		}
	}
	return results, nil
}

func reverse(msgs []model.Message) {
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
}

// SearchBotHistory returns a bot's messages within an optional seq range
// (startSeq/endSeq inclusive; <= 0 means unbounded), ordered ascending and
// bounded by limit. When query is non-empty, results are further filtered by a
// case-insensitive substring match against content or reasoning. Encrypted Pods
// are decrypted in Go; a locked Pod returns model.ErrPodLocked.
func (s *SQLiteStore) SearchBotHistory(ctx context.Context, botID string, startSeq, endSeq int64, limit int, query string) ([]model.Message, error) {
	if limit <= 0 {
		return []model.Message{}, nil
	}
	podID, encrypted, err := s.botPodEncryption(ctx, botID)
	if err != nil {
		if err == ErrNotFound {
			return []model.Message{}, nil
		}
		return nil, err
	}
	_, dek, err := s.resolveDEK(podID, encrypted)
	if err != nil {
		return nil, err
	}
	defer vault.ZeroBytes(dek)

	q := messageSelect + ` WHERE m.bot_id = ?`
	args := []any{botID}
	if startSeq > 0 {
		q += ` AND m.seq >= ?`
		args = append(args, startSeq)
	}
	if endSeq > 0 {
		q += ` AND m.seq <= ?`
		args = append(args, endSeq)
	}
	q += ` ORDER BY m.seq ASC`
	// Only the no-query path can be capped in SQL; a text query must scan the
	// whole seq range first so a match past the first `limit` rows is found,
	// then filter-then-cap in Go (mirroring SearchMessagesFTS).
	if strings.TrimSpace(query) == "" {
		q += ` LIMIT ?`
		args = append(args, limit)
	}

	msgs, err := s.queryMessages(ctx, dek, podID, q, args...)
	if err != nil {
		return nil, err
	}
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return msgs, nil
	}
	out := []model.Message{}
	for _, m := range msgs {
		if strings.Contains(strings.ToLower(m.Content), needle) || strings.Contains(strings.ToLower(m.ReasoningContent), needle) {
			out = append(out, m)
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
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

// searchTokens lowercases the alphanumeric tokens of a user query, mirroring
// sanitizeFTS5Query's token splitting for the encrypted in-memory search path.
func searchTokens(query string) []string {
	tokens := []string{}
	for _, f := range strings.Fields(query) {
		if !hasAlnum(f) {
			continue
		}
		tokens = append(tokens, strings.ToLower(f))
	}
	return tokens
}

func containsAllTokens(lowerContent string, tokens []string) bool {
	for _, t := range tokens {
		if !strings.Contains(lowerContent, t) {
			return false
		}
	}
	return true
}
