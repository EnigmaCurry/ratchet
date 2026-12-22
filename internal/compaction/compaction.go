// Package compaction implements the two-tier context-compaction strategy:
// Tier 1 Pod-scoped output blob spilling, and Tier 2 high/low watermark
// structured history compaction with KV-cache-stable prompt assembly.
package compaction

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

const (
	spillHeadBytes   = 2048
	spillTailBytes   = 2048
	toolCallOverhead = 20
)

// BlobStore spills oversized Pod-scoped tool output to disk and serves
// ACL-checked, line-numbered reads.
type BlobStore struct {
	blobsDir            string
	spillThresholdBytes int

	krMu           sync.RWMutex
	isPodEncrypted func(ctx context.Context, podID string) (bool, error)
	keyring        model.PodKeyring
}

// NewBlobStore constructs a Tier 1 blob spiller.
func NewBlobStore(blobsDir string, spillThresholdBytes int) *BlobStore {
	return &BlobStore{
		blobsDir:            blobsDir,
		spillThresholdBytes: spillThresholdBytes,
	}
}

// SetKeyring wires the Pod-encryption predicate and keyring so spilled blobs of
// encrypted Pods are sealed at rest and refused while locked.
func (b *BlobStore) SetKeyring(isPodEncrypted func(ctx context.Context, podID string) (bool, error), kr model.PodKeyring) {
	b.krMu.Lock()
	defer b.krMu.Unlock()
	b.isPodEncrypted = isPodEncrypted
	b.keyring = kr
}

// dekFor resolves whether podID is encrypted and, when it is, peeks its DEK
// (returning model.ErrPodLocked while locked). It returns (false, nil, nil) when
// no keyring is configured so existing plaintext behavior is preserved.
func (b *BlobStore) dekFor(podID string) (bool, []byte, error) {
	b.krMu.RLock()
	isEnc := b.isPodEncrypted
	kr := b.keyring
	b.krMu.RUnlock()
	if isEnc == nil || kr == nil {
		return false, nil, nil
	}
	encrypted, err := isEnc(context.Background(), podID)
	if err != nil {
		return false, nil, err
	}
	if !encrypted {
		return false, nil, nil
	}
	dek, ok := kr.PeekPodDEK(podID)
	if !ok || len(dek) != 32 {
		vault.ZeroBytes(dek)
		return true, nil, model.ErrPodLocked
	}
	return true, dek, nil
}

// MaybeSpill returns output unchanged when it fits within the threshold.
// Otherwise it writes the full output to <blobsDir>/<podID>/<uuid>.txt and
// returns a compact head+pointer+tail inline summary plus the blob ID.
func (b *BlobStore) MaybeSpill(podID, output string) (string, string, error) {
	if len(output) <= b.spillThresholdBytes {
		return output, "", nil
	}
	if err := validatePathSegment(podID, "pod"); err != nil {
		return "", "", err
	}
	encrypted, dek, err := b.dekFor(podID)
	if err != nil {
		return "", "", err
	}
	defer vault.ZeroBytes(dek)

	blobID := uuid.NewString()
	dir := filepath.Join(b.blobsDir, podID)
	dirMode := os.FileMode(0o755)
	fileMode := os.FileMode(0o644)
	if encrypted {
		dirMode = 0o700
		fileMode = 0o600
	}
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return "", "", err
	}
	path := filepath.Join(dir, blobID+".txt")
	data := []byte(output)
	if encrypted {
		if data, err = vault.SealPodBytes(dek, podID, "blob:"+blobID, data); err != nil {
			return "", "", err
		}
	}
	if err := os.WriteFile(path, data, fileMode); err != nil {
		return "", "", err
	}

	lines := countLines(output)
	pointer := fmt.Sprintf(
		"\n...[Spilled full output (%d bytes, %d lines) to blob %s at /data/blobs/%s/%s.txt — use read_file or search_transcript(blob_id=%q) to inspect]...\n",
		len(output), lines, blobID, podID, blobID, blobID,
	)
	inline := headBytes(output, spillHeadBytes) + pointer + tailBytes(output, spillTailBytes)
	return inline, blobID, nil
}

// ReadBlob returns 1-based line-numbered text for a blob scoped to podID.
func (b *BlobStore) ReadBlob(podID, blobID string, startLine, endLine int) (string, error) {
	if err := validatePathSegment(podID, "pod"); err != nil {
		return "", err
	}
	if err := validateBlobID(blobID); err != nil {
		return "", err
	}
	encrypted, dek, err := b.dekFor(podID)
	if err != nil {
		return "", err
	}
	defer vault.ZeroBytes(dek)

	base := strings.TrimSuffix(blobID, ".txt")
	dir := filepath.Join(b.blobsDir, podID)
	path := filepath.Join(dir, base+".txt")
	if !isWithin(dir, path) {
		return "", errors.New("compaction: cross-pod blob access denied")
	}

	content, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if encrypted {
		content, err = vault.OpenPodBytes(dek, podID, "blob:"+base, content)
		if err != nil {
			return "", err
		}
	}
	return lineNumbered(string(content), startLine, endLine), nil
}

// MigratePodBlobs encrypts any existing <BlobsDir>/<podID>/*.txt file that
// lacks the RPODENC magic (atomic temp-file + rename, mode 0600).
func (b *BlobStore) MigratePodBlobs(podID string, dek []byte) error {
	if err := validatePathSegment(podID, "pod"); err != nil {
		return err
	}
	dir := filepath.Join(b.blobsDir, podID)
	if !isWithin(b.blobsDir, dir) {
		return errors.New("compaction: cross-pod blob migrate denied")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".txt") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if vault.IsEncryptedPodBytes(data) {
			continue
		}
		sealed, err := vault.SealPodBytes(dek, podID, "blob:"+strings.TrimSuffix(e.Name(), ".txt"), data)
		if err != nil {
			return err
		}
		tmp, err := os.CreateTemp(dir, ".migrate-*.txt")
		if err != nil {
			return err
		}
		tmpName := tmp.Name()
		if _, err := tmp.Write(sealed); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			os.Remove(tmpName)
			return err
		}
		if err := tmp.Close(); err != nil {
			os.Remove(tmpName)
			return err
		}
		if err := os.Rename(tmpName, path); err != nil {
			os.Remove(tmpName)
			return err
		}
	}
	return nil
}

// DeletePodBlobs removes <BlobsDir>/<podID> entirely.
func (b *BlobStore) DeletePodBlobs(podID string) error {
	if err := validatePathSegment(podID, "pod"); err != nil {
		return err
	}
	dir := filepath.Join(b.blobsDir, podID)
	if !isWithin(b.blobsDir, dir) {
		return errors.New("compaction: cross-pod blob delete denied")
	}
	return os.RemoveAll(dir)
}

func validatePathSegment(s, what string) error {
	if s == "" {
		return fmt.Errorf("compaction: empty %s id", what)
	}
	if s == "." || s == ".." {
		return fmt.Errorf("compaction: invalid %s id %q", what, s)
	}
	if strings.Contains(s, "..") || strings.ContainsAny(s, `/\`) {
		return fmt.Errorf("compaction: invalid %s id %q", what, s)
	}
	return nil
}

func validateBlobID(blobID string) error {
	if err := validatePathSegment(blobID, "blob"); err != nil {
		return err
	}
	base := strings.TrimSuffix(blobID, ".txt")
	if base == "" || base == "." || base == ".." {
		return fmt.Errorf("compaction: invalid blob id %q", blobID)
	}
	return nil
}

func isWithin(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// headBytes returns up to n leading bytes, trimmed to a UTF-8 boundary.
func headBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// tailBytes returns up to n trailing bytes, trimmed to a UTF-8 boundary.
func tailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	start := len(s) - n
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

// lineNumbered renders lines[startLine..endLine] (1-based, inclusive) with
// "N: " prefixes.
func lineNumbered(content string, startLine, endLine int) string {
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if startLine < 1 {
		startLine = 1
	}
	if endLine <= 0 || endLine > len(lines) {
		endLine = len(lines)
	}
	if startLine > len(lines) {
		return ""
	}
	var sb strings.Builder
	for i := startLine; i <= endLine; i++ {
		fmt.Fprintf(&sb, "%d: %s\n", i, lines[i-1])
	}
	return sb.String()
}

// Compactor implements Tier 2 high/low watermark structured compaction.
type Compactor struct {
	store                model.Store
	llm                  model.LLMClient
	highPct              int
	lowPct               int
	defaultContextWindow int

	usageMu sync.Mutex
	usage   map[string]promptUsage // bot ID -> latest provider-reported prompt size
}

// promptUsage is the provider-reported prompt size of a bot's latest LLM call.
type promptUsage struct {
	checkpointID string // the checkpoint that prompt was built on
	promptTokens int
	throughSeq   int64 // transcript rows through this seq were in that prompt
}

const (
	// defaultReplyReserve is the reply budget kept out of the window when the
	// request does not name one (the LLM client's own default max_tokens).
	defaultReplyReserve = 16384
	// minTurnsBetweenCompactions is how many new user turns must follow a
	// checkpoint before the next automatic compaction, unless the prompt would
	// otherwise no longer fit the window.
	minTurnsBetweenCompactions = 2
	// summaryMaxTokens is the size the checkpoint summary is asked to stay under.
	summaryMaxTokens = 2048
	// summaryReasoningHeadroom is added to the summary's max_tokens so a
	// reasoning model's thinking cannot use up the budget before the summary.
	summaryReasoningHeadroom = 8192
)

// NewCompactor constructs a Tier 2 compactor.
func NewCompactor(store model.Store, llm model.LLMClient, highPct, lowPct, defaultContextWindow int) *Compactor {
	return &Compactor{
		store:                store,
		llm:                  llm,
		highPct:              highPct,
		lowPct:               lowPct,
		defaultContextWindow: defaultContextWindow,
		usage:                map[string]promptUsage{},
	}
}

// EstimateTokens approximates token count with the ~4 chars/token heuristic.
func (c *Compactor) EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	return (len(text) + 3) / 4
}

// sentToModel reports whether BuildPromptMessages sends a transcript row.
func sentToModel(m model.Message) bool {
	return m.EventType != model.EventErrorNotice && m.Role != "system"
}

// estimateMessage counts what BuildPromptMessages sends for m: nothing for
// UI-only rows, and no reasoning for assistant rows (it is stripped there).
func (c *Compactor) estimateMessage(m model.Message) int {
	if !sentToModel(m) {
		return 0
	}
	n := c.EstimateTokens(m.Content)
	if m.Role != "assistant" {
		n += c.EstimateTokens(m.ReasoningContent)
	}
	for _, tc := range m.ToolCalls {
		n += c.EstimateTokens(tc.Function.Name) + c.EstimateTokens(tc.Function.Arguments) + toolCallOverhead
	}
	return n
}

// estimateTools counts the tool schemas as they go on the wire.
func (c *Compactor) estimateTools(tools []model.ToolDefinition) int {
	if len(tools) == 0 {
		return 0
	}
	raw, err := json.Marshal(tools)
	if err != nil {
		return 0
	}
	return (len(raw) + 3) / 4
}

// estimateTotal estimates the prompt a turn sends: the system prefix, the
// checkpoint summary, the transcript after it, and the tool schemas.
func (c *Compactor) estimateTotal(systemPrefix string, checkpoint *model.Checkpoint, recent []model.Message, tools []model.ToolDefinition) int {
	total := c.EstimateTokens(systemPrefix) + c.estimateTools(tools)
	if checkpoint != nil {
		total += c.EstimateTokens(checkpoint.SummaryMarkdown) + toolCallOverhead
	}
	for _, m := range recent {
		total += c.estimateMessage(m)
	}
	return total
}

// RecordPromptUsage remembers the provider-reported prompt size of a bot's
// latest LLM call. Calls with no usage (promptTokens <= 0) are ignored, so a
// provider that never reports usage leaves the compactor on its estimate.
func (c *Compactor) RecordPromptUsage(botID, checkpointID string, promptTokens int, throughSeq int64) {
	if botID == "" || promptTokens <= 0 {
		return
	}
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	if c.usage == nil {
		c.usage = map[string]promptUsage{}
	}
	c.usage[botID] = promptUsage{checkpointID: checkpointID, promptTokens: promptTokens, throughSeq: throughSeq}
}

// ForgetPromptUsage clears any remembered provider-reported prompt size for
// botID so a subsequent ContextUsage measurement starts from zero instead of a
// stale report made on a deleted transcript or superseded checkpoint.
func (c *Compactor) ForgetPromptUsage(botID string) {
	c.usageMu.Lock()
	defer c.usageMu.Unlock()
	delete(c.usage, botID)
}

// reportedTotal is the last provider-reported prompt size plus the estimate
// of the rows added since, or 0 when there is no usable report (none, or one
// made on a different checkpoint's prompt).
func (c *Compactor) reportedTotal(botID string, checkpoint *model.Checkpoint, recent []model.Message) int {
	c.usageMu.Lock()
	u, ok := c.usage[botID]
	c.usageMu.Unlock()
	if !ok {
		return 0
	}
	cpID := ""
	if checkpoint != nil {
		cpID = checkpoint.ID
	}
	if u.checkpointID != cpID {
		return 0
	}
	total := u.promptTokens
	for _, m := range recent {
		if m.Seq > u.throughSeq {
			total += c.estimateMessage(m)
		}
	}
	return total
}

// contextWindow is the bot's context window, or the configured default.
func (c *Compactor) contextWindow(bot model.Bot) int {
	if bot.ContextWindow > 0 {
		return bot.ContextWindow
	}
	return c.defaultContextWindow
}

// promptBudget is the part of the window the prompt may use: the window less
// the reply reserve (the request's max_tokens, or 16384 when unset). The
// reserve never takes more than half the window, so a small window still
// leaves the prompt room instead of compacting after every turn.
func (c *Compactor) promptBudget(bot model.Bot, overhead model.PromptOverhead) int {
	window := c.contextWindow(bot)
	reserve := overhead.MaxTokens
	if reserve <= 0 {
		reserve = defaultReplyReserve
	}
	if reserve > window/2 {
		reserve = window / 2
	}
	budget := window - reserve
	if budget < 0 {
		budget = 0
	}
	return budget
}

// contextUsage is the single measure ShouldCompact derives from: tokens is
// the larger of the estimate and the provider-reported size (plus rows added
// since), window is the bot's full context window, and compactAt is the token
// count at which automatic compaction triggers (highPct of the window less
// the reply reserve).
func (c *Compactor) contextUsage(bot model.Bot, checkpoint *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) (tokens, window, compactAt int) {
	tokens = c.estimateTotal(systemPrefix, checkpoint, recent, overhead.Tools)
	if r := c.reportedTotal(bot.ID, checkpoint, recent); r > tokens {
		tokens = r
	}
	return tokens, c.contextWindow(bot), c.promptBudget(bot, overhead) * c.highPct / 100
}

// userTurnsSince counts user turns that arrived after the checkpoint was made.
func userTurnsSince(checkpoint *model.Checkpoint, recent []model.Message) int {
	n := 0
	for _, m := range recent {
		if m.Role == "user" && sentToModel(m) && m.CreatedAt.After(checkpoint.CreatedAt) {
			n++
		}
	}
	return n
}

// ContextUsage is contextUsage for the UI's context gauge: the same tokens,
// window and trigger point (compact_at, in tokens) automatic compaction uses.
func (c *Compactor) ContextUsage(bot model.Bot, checkpoint *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) model.ContextUsage {
	tokens, window, compactAt := c.contextUsage(bot, checkpoint, recent, systemPrefix, overhead)
	return model.ContextUsage{Tokens: tokens, Window: window, CompactAt: compactAt}
}

// ShouldCompact reports whether the context is at/above the high watermark
// and there is enough history to compact. After a checkpoint it waits for
// minTurnsBetweenCompactions new user turns, but only while the prompt is
// below the midpoint between the high watermark and the full prompt budget:
// one more turn from there could overflow the window, since nothing compacts
// mid-turn.
func (c *Compactor) ShouldCompact(bot model.Bot, checkpoint *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) bool {
	_, due := c.CompactionCheck(bot, checkpoint, recent, systemPrefix, overhead)
	return due
}

// CompactionCheck is ShouldCompact together with the measurement it decided
// on, so a caller can report exactly what the decision saw (one estimate).
func (c *Compactor) CompactionCheck(bot model.Bot, checkpoint *model.Checkpoint, recent []model.Message, systemPrefix string, overhead model.PromptOverhead) (model.ContextUsage, bool) {
	u := c.ContextUsage(bot, checkpoint, recent, systemPrefix, overhead)
	if len(recent) < 4 || u.Tokens < u.CompactAt {
		return u, false
	}
	gapBypass := u.CompactAt + (c.promptBudget(bot, overhead)-u.CompactAt)/2
	if checkpoint != nil && userTurnsSince(checkpoint, recent) < minTurnsBetweenCompactions && u.Tokens < gapBypass {
		return u, false
	}
	return u, true
}

// BuildPromptMessages assembles a KV-cache-stable prompt: static system prefix,
// optional checkpoint context, then append-only recent messages with reasoning
// stripped from completed assistant turns.
func (c *Compactor) BuildPromptMessages(systemPrefix string, checkpoint *model.Checkpoint, recent []model.Message) []model.ChatMessage {
	out := []model.ChatMessage{
		{Role: "system", Content: systemPrefix},
	}
	var covered int64
	if checkpoint != nil {
		covered = checkpoint.CoveredThroughSeq
		out = append(out, model.ChatMessage{
			Role:    "system",
			Content: fmt.Sprintf("[Compacted History Checkpoint through seq %d]\n\n%s", checkpoint.CoveredThroughSeq, checkpoint.SummaryMarkdown),
		})
	}
	var active []model.Message
	for _, m := range recent {
		if m.Seq <= covered {
			continue
		}
		// Skip UI-only error/system notices so failed turns never poison
		// subsequent LLM conversation history.
		if m.EventType == model.EventErrorNotice || m.Role == "system" {
			continue
		}
		active = append(active, m)
	}
	active = orderToolResultsBeforeInterleaved(active)

	for _, m := range active {
		content := m.Content
		if m.EventType == model.EventBotMessage {
			crossPod := m.SenderPodID != "" && m.PodID != "" && m.SenderPodID != m.PodID
			content = model.FormatBotMessagePrompt(m.Sender, m.SenderPodSlug, crossPod, content)
		} else if m.EventType == model.EventTaskEvent {
			// task_event rows are persisted as raw JSON (for archive remapping /
			// UI cards); render a readable summary for the model instead.
			content = model.FormatTaskEventContent(m.Content)
		}
		cm := model.ChatMessage{
			Role:       m.Role,
			Content:    content,
			ToolCalls:  m.ToolCalls,
			ToolCallID: m.ToolCallID,
		}
		if m.Role != "assistant" {
			cm.ReasoningContent = m.ReasoningContent
		}
		// Merge adjacent user messages (e.g. after a failed turn produced no
		// assistant reply) so strict Jinja chat templates stay alternating.
		if cm.Role == "user" && len(out) > 0 && out[len(out)-1].Role == "user" {
			out[len(out)-1].Content += "\n\n" + cm.Content
			continue
		}
		// Merge adjacent plain assistant messages (e.g. on later turns after a
		// mid-stream inbound user message received a lower seq than Turn 1's
		// assistant reply, producing [user1, user2, asst1, asst2] in seq order)
		// so strict alternating Jinja chat templates never see consecutive
		// assistant roles.
		if cm.Role == "assistant" && len(out) > 0 && out[len(out)-1].Role == "assistant" && len(out[len(out)-1].ToolCalls) == 0 {
			switch {
			case out[len(out)-1].Content == "":
				out[len(out)-1].Content = cm.Content
			case cm.Content != "":
				out[len(out)-1].Content += "\n\n" + cm.Content
			}
			out[len(out)-1].ToolCalls = cm.ToolCalls
			continue
		}
		// Strict Jinja guard: llama.cpp chat templates reject a user message
		// that immediately follows a tool result without an assistant turn
		// boundary. This happens when a turn suspended on an interview prompt
		// (role="tool") and the user's reply arrives as the next user message,
		// or when an interleaved/recovery user message follows a tool result.
		if cm.Role == "user" && len(out) > 0 && out[len(out)-1].Role == "tool" {
			bridge := "Presented questions to user and awaiting answers."
			if m.EventType == model.EventSystemNotice || strings.Contains(out[len(out)-1].Content, "interrupted by Ratchet daemon restart") {
				bridge = "Turn interrupted; reading system recovery notice."
			} else if m.EventType == model.EventTaskEvent {
				bridge = "Tool execution complete; reading task event."
			} else if m.EventType == model.EventBashApprovalResponse {
				bridge = "Requested operator approval for command and awaiting decision."
			}
			out = append(out, model.ChatMessage{Role: "assistant", Content: bridge})
		}
		out = append(out, cm)
	}
	return out
}

func matchesAssistantToolCall(asst, candidate model.Message) bool {
	if candidate.Role != "tool" {
		return false
	}
	tid := strings.TrimSpace(candidate.ToolCallID)
	for _, tc := range asst.ToolCalls {
		if strings.TrimSpace(tc.ID) == tid {
			return true
		}
	}
	return false
}

// orderToolResultsBeforeInterleaved ensures that whenever an inbound user/task
// message was persisted to SQLite while a tool batch was in flight (or before
// restart recovery synthesized an interrupted tool result), all matching
// role=="tool" results before the next assistant message are placed immediately
// after their assistant(tool_calls) message without dropping any interleaved
// messages.
func orderToolResultsBeforeInterleaved(msgs []model.Message) []model.Message {
	if len(msgs) < 3 {
		return msgs
	}
	out := make([]model.Message, 0, len(msgs))
	i := 0
	for i < len(msgs) {
		m := msgs[i]
		if m.Role != "assistant" || len(m.ToolCalls) == 0 {
			out = append(out, m)
			i++
			continue
		}
		nextAsst := i + 1
		for nextAsst < len(msgs) && msgs[nextAsst].Role != "assistant" {
			nextAsst++
		}
		out = append(out, m)
		var deferred []model.Message
		for k := i + 1; k < nextAsst; k++ {
			if matchesAssistantToolCall(m, msgs[k]) {
				out = append(out, msgs[k])
			} else {
				deferred = append(deferred, msgs[k])
			}
		}
		out = append(out, deferred...)
		i = nextAsst
	}
	return out
}

// Compact folds messages older than the low watermark into a structured
// checkpoint summary and persists it as the bot's active checkpoint. Returns
// (nil, nil) when nothing older than the low-watermark tail needs compacting.
func (c *Compactor) Compact(ctx context.Context, pod model.Pod, bot model.Bot, systemPrefix string, overhead model.PromptOverhead) (*model.Checkpoint, error) {
	return c.compact(ctx, pod, bot, systemPrefix, overhead, false)
}

// CompactNow runs an explicit operator-triggered compaction ("Compact Now"),
// folding all uncompacted messages up through the current head of the thread
// into a structured checkpoint even on brief conversations. Returns (nil, nil)
// when there are no new compactable messages since the active checkpoint.
func (c *Compactor) CompactNow(ctx context.Context, pod model.Pod, bot model.Bot, systemPrefix string) (*model.Checkpoint, error) {
	return c.compact(ctx, pod, bot, systemPrefix, model.PromptOverhead{}, true)
}

func (c *Compactor) compact(ctx context.Context, _ model.Pod, bot model.Bot, systemPrefix string, overhead model.PromptOverhead, manual bool) (*model.Checkpoint, error) {
	var prev *model.Checkpoint
	if bot.ActiveCheckpointID != "" && c.store != nil {
		if cp, err := c.store.GetCheckpoint(ctx, bot.ActiveCheckpointID); err == nil {
			prev = &cp
		}
	}

	var covered int64
	if prev != nil {
		covered = prev.CoveredThroughSeq
	}

	var msgs []model.Message
	if c.store != nil {
		var err error
		msgs, err = c.store.ListMessagesAfterSeq(ctx, bot.ID, covered)
		if err != nil {
			return nil, err
		}
	}
	if !hasCompactableMessages(msgs) {
		return nil, nil
	}

	var split int
	priority := model.PriorityCompaction
	if manual {
		// Explicit "Compact Now" folds the entire uncompacted conversation up to
		// the latest message into a fresh checkpoint at interactive priority.
		split = len(msgs)
		priority = model.PriorityUI
	} else {
		target := c.promptBudget(bot, overhead) * c.lowPct / 100
		// After the fixed prefix and tool schemas, give about two thirds of the
		// low watermark to the recent tail that stays verbatim and the rest to
		// the new summary.
		tailBudget := (target - c.EstimateTokens(systemPrefix) - c.estimateTools(overhead.Tools)) * 2 / 3
		if tailBudget < 0 {
			tailBudget = 0
		}
		split = chooseSplit(msgs, tailBudget, c.estimateMessage)
	}
	if split <= 0 || !hasCompactableMessages(msgs[:split]) {
		return nil, nil
	}

	summary, err := c.summarize(ctx, bot, prev, msgs[:split], priority)
	if err != nil {
		return nil, err
	}

	cp := model.Checkpoint{
		ID:                uuid.NewString(),
		BotID:             bot.ID,
		CoveredThroughSeq: msgs[split-1].Seq,
		SummaryMarkdown:   summary,
		TokenEstimate:     c.EstimateTokens(summary),
		CreatedAt:         time.Now(),
	}
	created := cp
	if c.store != nil {
		created, err = c.store.CreateCheckpoint(ctx, cp)
		if err != nil {
			return nil, err
		}
		if err := c.store.SetBotActiveCheckpoint(ctx, bot.ID, created.ID); err != nil {
			return nil, err
		}
	}
	// The last reported prompt size was for the old checkpoint's prompt.
	c.ForgetPromptUsage(bot.ID)
	return &created, nil
}

func hasCompactableMessages(msgs []model.Message) bool {
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice || m.Role == "system" {
			continue
		}
		return true
	}
	return false
}

// msgGroup is a run of messages that must stay together across a split: a
// single non-tool message, or an assistant-with-toolcalls plus its tool results.
type msgGroup struct {
	start  int // inclusive index into msgs
	end    int // exclusive index into msgs
	tokens int
}

func buildGroups(msgs []model.Message, est func(model.Message) int) []msgGroup {
	var groups []msgGroup
	i := 0
	for i < len(msgs) {
		m := msgs[i]
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			end := i + 1
			for end < len(msgs) && msgs[end].Role == "tool" {
				end++
			}
			// Extend the group through the last matching tool result before the
			// next assistant message so an interleaved user/task message persisted
			// mid-tool-call never causes chooseSplit to separate assistant(ToolCalls)
			// from its tool result.
			for k := end; k < len(msgs) && msgs[k].Role != "assistant"; k++ {
				if matchesAssistantToolCall(m, msgs[k]) {
					end = k + 1
				}
			}
			groups = append(groups, msgGroup{start: i, end: end, tokens: groupTokens(msgs[i:end], est)})
			i = end
		} else {
			groups = append(groups, msgGroup{start: i, end: i + 1, tokens: est(m)})
			i++
		}
	}
	return groups
}

func groupTokens(msgs []model.Message, est func(model.Message) int) int {
	total := 0
	for _, m := range msgs {
		total += est(m)
	}
	return total
}

// chooseSplit picks the index where the recent tail begins, keeping whole
// groups under maxTailTokens, never splitting a tool-call assistant from its
// tool results, and ensuring the remaining verbatim tail starts on a user turn
// (so strict alternating user/assistant Jinja templates never see an orphaned
// assistant message immediately after the system checkpoint). The latest
// turn, from its opening user message on, is never folded, even when it is
// over budget.
func chooseSplit(msgs []model.Message, maxTailTokens int, est func(model.Message) int) int {
	groups := buildGroups(msgs, est)
	isUserStart := func(g int) bool {
		m := msgs[groups[g].start]
		return m.Role == "user" && m.EventType != model.EventErrorNotice
	}
	splitGroup := len(groups)
	tailTokens := 0
	for g := len(groups) - 1; g >= 0; g-- {
		if tailTokens+groups[g].tokens > maxTailTokens {
			break
		}
		tailTokens += groups[g].tokens
		splitGroup = g
	}
	if splitGroup == 0 {
		return 0
	}
	turn := latestTurnStart(msgs, groups, isUserStart)
	// Move forward to the first user turn inside the budgeted tail, but never
	// past the latest turn's opening user message.
	for g := splitGroup; g < len(groups); g++ {
		if isUserStart(g) {
			if turn >= 0 && turn < g {
				return groups[turn].start
			}
			return groups[g].start
		}
	}
	if turn >= 0 {
		return groups[turn].start
	}
	// No user turn after the checkpoint at all: fold everything.
	return len(msgs)
}

// latestTurnStart returns the group index of the latest turn's opening user
// message, or -1 if there is none. Walking back from the end, it skips the
// turn's final reply (plain assistant messages) and stops at the previous
// turn's final reply; the earliest user message in between opened the turn
// (later ones were injected mid-turn at tool boundaries).
func latestTurnStart(msgs []model.Message, groups []msgGroup, isUserStart func(int) bool) int {
	isFinalReply := func(g int) bool {
		m := msgs[groups[g].start]
		return m.Role == "assistant" && len(m.ToolCalls) == 0
	}
	g := len(groups) - 1
	for g >= 0 && isFinalReply(g) {
		g--
	}
	turn := -1
	for ; g >= 0 && !isFinalReply(g); g-- {
		if isUserStart(g) {
			turn = g
		}
	}
	return turn
}

func (c *Compactor) summarize(ctx context.Context, bot model.Bot, prev *model.Checkpoint, msgs []model.Message, priority model.Priority) (string, error) {
	var sb strings.Builder
	sb.WriteString("You are compacting the older portion of a long-lived agent conversation for bot " + bot.Name + ".\n")
	sb.WriteString("Produce a concise structured Markdown summary using EXACTLY these sections:\n\n")
	sb.WriteString("## Objectives\n\n## Pod Workspace & Infra State\n\n## Decisions & Findings\n\n## Peer Bot Handoffs\n\n## Archive Pointers\n\n")
	sb.WriteString("Preserve exact paths, SHAs, IPs, hostnames and concrete facts. Do not invent details.\n")
	sb.WriteString(fmt.Sprintf("Keep the whole summary under %d tokens (about %d words).\n", summaryMaxTokens, summaryMaxTokens*3/4))
	if prev != nil && prev.SummaryMarkdown != "" {
		sb.WriteString("\nFold this previous checkpoint summary into the new one:\n\n" + prev.SummaryMarkdown + "\n")
	}
	sb.WriteString("\nHistory to compact:\n\n")
	for _, m := range msgs {
		if m.EventType == model.EventErrorNotice || m.Role == "system" {
			continue
		}
		sb.WriteString(fmt.Sprintf("[seq %d] %s: %s\n", m.Seq, m.Role, m.Content))
		for _, tc := range m.ToolCalls {
			sb.WriteString(fmt.Sprintf("  tool_call %s(%s)\n", tc.Function.Name, tc.Function.Arguments))
		}
	}

	var pod model.Pod
	var userID string
	if c.store != nil {
		if p, err := c.store.GetPod(ctx, bot.PodID); err == nil {
			pod = p
			if p.OwnerUserID != "" {
				userID = p.OwnerUserID
			} else {
				userID = p.CreatedBy
			}
		}
	}
	reqModel := bot.Model
	var target *model.LLMTarget
	if resolver, ok := c.llm.(model.LLMResolver); ok && resolver != nil {
		resolved, rerr := resolver.ResolveBotModel(ctx, pod, bot, "chat")
		if rerr != nil {
			return "", fmt.Errorf("compaction: resolve LLM model: %w", rerr)
		}
		target = resolved
		if resolved != nil && resolved.ModelID != "" {
			reqModel = resolved.ModelID
		}
	}
	maxTok := summaryMaxTokens + summaryReasoningHeadroom
	if target != nil && target.MaxTokensCeiling > 0 && maxTok > target.MaxTokensCeiling {
		maxTok = target.MaxTokensCeiling
	}
	usageBotID, usageTaskID := model.BotUsageIDs(bot)
	req := model.ChatRequest{
		Priority: priority,
		UserID:   userID,
		BotID:    usageBotID,
		TaskID:   usageTaskID,
		Purpose:  model.UsagePurposeCompaction,
		Model:    reqModel,
		Target:   target,
		Messages: []model.ChatMessage{{Role: "user", Content: sb.String()}},
		// The summary is asked to stay under summaryMaxTokens; the headroom
		// is for a reasoning model's thinking, which shares max_tokens.
		MaxTokens: maxTok,
	}
	var out strings.Builder
	resp, err := c.llm.CompleteStream(ctx, req, func(d model.StreamDelta) {
		out.WriteString(d.ContentDelta)
	})
	if err != nil {
		return "", fmt.Errorf("compaction: LLM summary: %w", err)
	}
	summary := strings.TrimSpace(out.String())
	if summary == "" {
		summary = strings.TrimSpace(resp.Content)
	}
	if summary == "" {
		return "", errors.New("compaction: LLM returned empty summary")
	}
	return summary, nil
}
