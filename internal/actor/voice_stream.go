package actor

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ttsSystemPromptSection is appended to a bot's system prefix when live spoken
// voice output is configured. It teaches the model the single-cue inline
// <voice> pattern (at most one opening cue per assistant message, plus one
// final-outcome cue after multi-step tool calls) without polluting the saved
// transcript (tags are stripped upstream).
const ttsSystemPromptSection = `
## Live Spoken Voice Cues (<voice>)

The user has live voice output enabled. Anything inside <voice>...</voice> is stripped from the chat bubble and spoken aloud immediately as it streams, while everything outside <voice>...</voice> renders normally as full Markdown.

- Short plain-spoken replies (such as a joke, riddle, greeting, haiku, or brief 1–2 sentence direct answer with no Markdown formatting, code, tables, lists, URLs, or file paths): OMIT <voice> completely and write the reply once as plain text — it will be spoken aloud verbatim automatically. Never write one version in <voice> and a different version in the chat body.
- Longer or formatted replies (and multi-step tool kickoffs): open at the very beginning of your message (right after <think>) with ONE <voice>1–2 short plain-spoken sentences (10–30 words)</voice> tag stating the high-level answer/takeaway — or, when starting a multi-step tool investigation, one brief sentence saying what you are checking.
- Strict consistency: whenever you use <voice>...</voice>, it MUST summarize or match the EXACT same answer, facts, joke, or outcome that you write outside <voice>...</voice>. NEVER tell a different joke, give a different example, or invent different content inside <voice> vs the written reply.
- NEVER add a second or closing <voice>...</voice> tag in the same message. One <voice> tag per message is the strict maximum.
- Multi-step tool turns: during intermediate tool-call iterations in the same turn, omit <voice> unless an unexpected finding changes direction. Once all tool calls finish and you write your final answer, either write a short plain-spoken reply directly without <voice> (spoken verbatim), or open a longer/formatted final message with ONE <voice>...</voice> tag reporting the new outcome (not repeating what you said before running the tools).
- Spoken style inside <voice>...</voice>: natural first-person everyday spoken words only — NO Markdown, NO lists, NO code, NO backticks, NO file paths, NO URLs, NO tables, and NO commit hashes. Always still write the complete answer outside <voice>...</voice> whenever you use <voice> for a formatted or longer reply. Write CLI tool names and domain names naturally as-is (for example doctl or d.rymcg.tech, without https:// or backticks) rather than spelling them out phonetically yourself — the TTS engine applies the user's pronunciation guide automatically.`

// voiceTailReminder is appended to the final non-assistant prompt message right
// before each LLM call (on a shallow copy) so historical assistant messages —
// whose <voice> tags were already stripped on save — do not drift the model.
func voiceTailReminder(iter int, toolKickoffSpoken bool) string {
	if iter > 0 && toolKickoffSpoken {
		return "\n\n[Live voice active: omit <voice> if continuing routine tool calls; when giving your final answer, either write a short plain-spoken reply directly without <voice> (spoken verbatim) or open a longer/formatted reply with ONE <voice>...</voice> tag matching the exact same outcome written outside <voice>. Never add a second closing <voice> tag.]"
	}
	return "\n\n[Live voice active: for a short plain-spoken reply (like a joke, greeting, or brief 1–2 sentence answer with no code/tables/lists), omit <voice> and write the reply once so it is spoken verbatim. For a longer/formatted reply or tool kickoff, open with ONE <voice>...</voice> tag (1–2 short plain-spoken sentences) matching the EXACT same content written outside <voice> — never tell a different joke or give different content in <voice> vs the chat reply, and never add a second <voice> tag.]"
}

// ttsConfigured reports whether live spoken summaries are configured for a bot
// (independent of Pod lock state, so prompt injection still happens while the
// Pod is locked even though actual synthesis is suppressed).
func (e *Engine) ttsConfigured(bot model.Bot) bool {
	return bot.TTSEnabled && strings.TrimSpace(e.deps.Cfg.TTSBaseURL) != ""
}

// isBotTTSActive reports whether a turn should actually emit tts_speak cues.
func (e *Engine) isBotTTSActive(pod model.Pod, bot model.Bot) bool {
	if !e.ttsConfigured(bot) {
		return false
	}
	return !e.isPodLocked(pod)
}

// refreshBotTTSState best-effort re-loads the bot so a mid-turn toggle of
// "Spoken summaries" or a tts_voice change is picked up cleanly. It returns the
// fallback unchanged when the store lookup fails.
func (e *Engine) refreshBotTTSState(ctx context.Context, botID string, fallback model.Bot) model.Bot {
	if e.deps.Store == nil {
		return fallback
	}
	fresh, err := e.deps.Store.GetBot(ctx, botID)
	if err != nil {
		return fallback
	}
	return fresh
}

// ttsVoiceFor resolves the effective TTS voice for a bot (bot override first,
// then the daemon-wide default).
func (e *Engine) ttsVoiceFor(bot model.Bot) string {
	if v := strings.TrimSpace(bot.TTSVoice); v != "" {
		return v
	}
	return strings.TrimSpace(e.deps.Cfg.TTSDefaultVoice)
}

// injectVoiceReminder returns a shallow copy of chatMsgs with the live-voice
// reminder appended to the last non-assistant message, so chatMsgs itself never
// accumulates duplicate reminders across tool iterations.
func (e *Engine) injectVoiceReminder(chatMsgs []model.ChatMessage, iter int, toolKickoffSpoken bool) []model.ChatMessage {
	if len(chatMsgs) == 0 {
		return chatMsgs
	}
	out := make([]model.ChatMessage, len(chatMsgs))
	copy(out, chatMsgs)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role != "assistant" {
			out[i].Content += voiceTailReminder(iter, toolKickoffSpoken)
			break
		}
	}
	return out
}

// spawnFallbackTTSSummary launches the post-turn fallback summarizer on a
// tracked goroutine (15s timeout) so runTurn / EndTurn is never blocked.
// priorSpoken lists any earlier cues spoken in the same turn (e.g. a tool
// kickoff) so redundant recaps are still suppressed.
func (e *Engine) spawnFallbackTTSSummary(pod model.Pod, bot model.Bot, savedAsst model.Message, priorSpoken []string) {
	prior := append([]string(nil), priorSpoken...)
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		ctx, cancel := context.WithTimeout(e.baseCtx, 15*time.Second)
		defer cancel()
		e.emitFallbackTTSSummary(ctx, pod, bot, savedAsst, prior)
	}()
}

// emitTTSSpeak persists a spoken statement to speech history (best-effort) and
// publishes the corresponding tts_speak SSE event with the persisted row ID.
func (e *Engine) emitTTSSpeak(ctx context.Context, pod model.Pod, bot model.Bot, text, voice, phase string, seq int64) {
	now := time.Now().UTC()
	var id int64
	ts := now
	if e.deps.Store != nil {
		saved, err := e.deps.Store.AppendSpeechEvent(ctx, model.SpeechEvent{
			BotID:     bot.ID,
			PodID:     pod.ID,
			Text:      text,
			Voice:     voice,
			Phase:     phase,
			Seq:       seq,
			CreatedAt: now,
		})
		if err == nil {
			id = saved.ID
			ts = saved.CreatedAt
		} else if ctx.Err() != nil || errors.Is(err, model.ErrPodLocked) {
			return
		} else {
			e.recordLog("error", "tts", pod, bot, "Failed to persist speech event", err.Error())
		}
	}
	e.publish(model.SSEEvent{
		Type:  "tts_speak",
		PodID: pod.ID,
		BotID: bot.ID,
		Payload: model.TTSSpeakPayload{
			ID:    id,
			Text:  text,
			Voice: voice,
			Phase: phase,
			Seq:   seq,
			TS:    ts.Format(time.RFC3339),
		},
	})
}

// emitFallbackTTSSummary publishes a synthesized spoken summary for a final
// answer that omitted <voice> entirely.
func (e *Engine) emitFallbackTTSSummary(ctx context.Context, pod model.Pod, bot model.Bot, savedAsst model.Message, priorSpoken []string) {
	var summary string
	if isShortPlainSpokenText(savedAsst.Content) {
		summary = cleanShortSpokenText(savedAsst.Content)
	} else {
		summary = e.summarizeForFallbackSpeech(ctx, pod, bot, savedAsst.Content)
	}
	if strings.TrimSpace(summary) == "" {
		return
	}
	for _, prev := range priorSpoken {
		if isRedundantFollowupSpeech(prev, summary) {
			return
		}
	}
	if e.isPodLocked(pod) || ctx.Err() != nil {
		return
	}
	e.emitTTSSpeak(ctx, pod, bot, summary, e.ttsVoiceFor(bot), "fallback", savedAsst.Seq)
}

// summarizeForFallbackSpeech asks the LLM for a 1–2 sentence plain-spoken
// summary of a long Markdown reply, falling back deterministically when the LLM
// errors or returns empty.
func (e *Engine) summarizeForFallbackSpeech(ctx context.Context, pod model.Pod, bot model.Bot, content string) string {
	excerpt := strings.TrimSpace(content)
	if runes := []rune(excerpt); len(runes) > 4000 {
		excerpt = string(runes[:2800]) + "\n…\n" + string(runes[len(runes)-1000:])
	}
	req := model.ChatRequest{
		Priority:        model.PriorityUI,
		UserID:          podOwnerID(pod),
		Model:           e.modelFor(bot),
		MaxTokens:       1024,
		ReasoningEffort: "low",
		Messages: []model.ChatMessage{
			{Role: "system", Content: "You summarize a chat reply into one or two short, plain-spoken sentences for text-to-speech output. Stay strictly faithful to the reply's exact content—never invent new facts, examples, or a different joke."},
			{Role: "user", Content: "Summarize the following reply into one or two short, plain-spoken sentences (no Markdown, no lists, no code, no URLs, no file paths), staying strictly faithful to its exact content:\n\n" + excerpt},
		},
	}
	resp, err := e.deps.LLM.CompleteStream(ctx, req, func(model.StreamDelta) {})
	if err != nil {
		return extractPlainFallbackSummary(content)
	}
	s := cleanVoiceTagText(resp.Content)
	if strings.TrimSpace(s) == "" {
		return extractPlainFallbackSummary(content)
	}
	return s
}

// extractPlainFallbackSummary deterministically derives a plain spoken summary
// from raw Markdown by stripping formatting and capping length/sentences.
func extractPlainFallbackSummary(content string) string {
	return cleanVoiceTagText(content)
}

// ---------------------------------------------------------------------------
// <voice>...</voice> streaming parser & stripper.
// ---------------------------------------------------------------------------

// voiceTagStreamFilter strips inline <voice>...</voice> tags from a streamed
// Markdown reply, forwarding the visible (tag-free) remainder to onVisible and
// each cleaned spoken cue to onVoice immediately as its closing tag arrives.
// It never emits a partial tag (zero flicker) and never strips tags inside
// fenced code blocks or inline backtick spans.
type voiceTagStreamFilter struct {
	onVisible func(string)
	onVoice   func(string)

	inVoice    bool
	voiceBuf   []byte
	voiceRunes int
	pendingTag []byte // partial opening "<voice>" (normal) or closing "</voice>" (inVoice)

	inFence     bool
	fenceChar   byte
	fenceRun    []byte
	inBacktick  bool
	atLineStart bool

	visibleNonWSEmitted bool
	trimLeadingBreak    bool
	trimOneNewline      bool

	visibleBuf strings.Builder
}

func newVoiceTagStreamFilter(onVisible, onVoice func(string)) *voiceTagStreamFilter {
	return &voiceTagStreamFilter{onVisible: onVisible, onVoice: onVoice, atLineStart: true}
}

// Write processes an arbitrary chunk (even one byte at a time) and then flushes
// the accumulated visible output.
func (f *voiceTagStreamFilter) Write(s string) {
	for i := 0; i < len(s); i++ {
		f.processByte(s[i])
	}
	f.flushVisible()
}

func (f *voiceTagStreamFilter) processByte(b byte) {
	switch {
	case f.inFence:
		f.processFence(b)
	case f.inBacktick:
		f.processBacktick(b)
	case f.inVoice:
		f.processVoice(b)
	default:
		f.processNormal(b)
	}
}

// processFence passes everything through literally while inside a fenced code
// block, only watching for a line-start run of >=3 matching fence markers.
func (f *voiceTagStreamFilter) processFence(b byte) {
	if f.atLineStart && b == f.fenceChar {
		f.fenceRun = append(f.fenceRun, b)
		if len(f.fenceRun) >= 3 {
			f.atLineStart = false
			f.inFence = false
			f.emitVisible(string(f.fenceRun))
			f.fenceRun = nil
		}
		return
	}
	if len(f.fenceRun) > 0 {
		f.emitVisible(string(f.fenceRun))
		f.fenceRun = nil
	}
	f.emitVisibleByte(b)
	if b == '\n' {
		f.atLineStart = true
	} else {
		f.atLineStart = false
	}
}

// processBacktick passes everything through literally inside an inline backtick
// span, closing on the next single backtick.
func (f *voiceTagStreamFilter) processBacktick(b byte) {
	f.emitVisibleByte(b)
	if b == '`' {
		f.inBacktick = false
	}
	if b == '\n' {
		f.atLineStart = true
	} else {
		f.atLineStart = false
	}
}

// processVoice collects inner <voice> content and detects the closing tag
// across chunk boundaries.
func (f *voiceTagStreamFilter) processVoice(b byte) {
	if len(f.pendingTag) > 0 {
		f.pendingTag = append(f.pendingTag, b)
		if strings.HasPrefix("</voice>", strings.ToLower(string(f.pendingTag))) {
			if len(f.pendingTag) == len("</voice>") {
				f.closeVoice()
			}
			return
		}
		// Broke the closing-tag prefix: the held bytes are literal voice content.
		f.appendVoiceBuf(f.pendingTag)
		f.pendingTag = nil
		return
	}
	if b == '<' {
		f.pendingTag = []byte{'<'}
		return
	}
	f.appendVoiceBuf([]byte{b})
}

// processNormal handles fences, inline backticks, and the opening <voice> tag.
func (f *voiceTagStreamFilter) processNormal(b byte) {
	if f.atLineStart && (b == '`' || b == '~') {
		f.fenceRun = append(f.fenceRun, b)
		if len(f.fenceRun) >= 3 {
			f.atLineStart = false
			if f.fenceRun[0] == f.fenceRun[1] && f.fenceRun[1] == f.fenceRun[2] {
				f.inFence = true
				f.fenceChar = f.fenceRun[0]
			}
			f.emitVisible(string(f.fenceRun))
			f.fenceRun = nil
		}
		return
	}
	if f.atLineStart && len(f.fenceRun) > 0 {
		f.flushFenceRun()
		if f.inBacktick {
			f.processBacktick(b)
			return
		}
	}
	if len(f.pendingTag) > 0 {
		f.pendingTag = append(f.pendingTag, b)
		if strings.HasPrefix("<voice>", strings.ToLower(string(f.pendingTag))) {
			f.atLineStart = false
			if len(f.pendingTag) == len("<voice>") {
				f.inVoice = true
				f.pendingTag = nil
			}
			return
		}
		f.emitVisible(string(f.pendingTag))
		f.pendingTag = nil
		return
	}
	if b == '<' {
		f.pendingTag = []byte{'<'}
		f.atLineStart = false
		return
	}
	if b == '`' {
		f.inBacktick = true
		f.atLineStart = false
		f.emitVisibleByte(b)
		return
	}
	if b == '\n' {
		f.emitVisibleByte(b)
		f.atLineStart = true
		return
	}
	f.emitVisibleByte(b)
	f.atLineStart = false
}

// flushFenceRun emits 1–2 held line-start fence characters as inline backtick
// delimiters (or literal tildes) rather than a fence.
func (f *voiceTagStreamFilter) flushFenceRun() {
	run := f.fenceRun
	f.fenceRun = nil
	f.atLineStart = false
	for _, c := range run {
		if c == '`' {
			f.inBacktick = !f.inBacktick
		}
		f.emitVisibleByte(c)
	}
}

func (f *voiceTagStreamFilter) appendVoiceBuf(b []byte) {
	for _, c := range b {
		if c&0xC0 != 0x80 {
			f.voiceRunes++
		}
	}
	f.voiceBuf = append(f.voiceBuf, b...)
	if f.voiceRunes > 600 {
		// Malformed unclosed tag: never swallow content.
		f.emitVisible("<voice>")
		f.emitVisible(string(f.voiceBuf))
		f.voiceBuf = f.voiceBuf[:0]
		f.voiceRunes = 0
		f.inVoice = false
		f.pendingTag = nil
	}
}

func (f *voiceTagStreamFilter) closeVoice() {
	spoken := cleanVoiceTagText(string(f.voiceBuf))
	f.voiceBuf = f.voiceBuf[:0]
	f.voiceRunes = 0
	f.inVoice = false
	f.pendingTag = nil
	if !f.visibleNonWSEmitted {
		f.trimLeadingBreak = true
	} else {
		f.trimOneNewline = true
	}
	if spoken != "" {
		f.onVoice(spoken)
	}
}

// Flush handles end-of-stream: an unconfirmed opening tag is emitted literally,
// and an unclosed <voice> is treated as a short spoken cue when it looks like
// one, otherwise emitted as visible content.
func (f *voiceTagStreamFilter) Flush() {
	if f.inVoice {
		if len(f.pendingTag) > 0 {
			f.appendVoiceBuf(f.pendingTag)
			f.pendingTag = nil
		}
		content := string(f.voiceBuf)
		f.voiceBuf = f.voiceBuf[:0]
		f.voiceRunes = 0
		f.inVoice = false
		if isShortVoiceCue(content) {
			if spoken := cleanVoiceTagText(content); spoken != "" {
				f.onVoice(spoken)
			}
		} else {
			f.emitVisible("<voice>" + content)
		}
	} else if len(f.pendingTag) > 0 {
		f.emitVisible(string(f.pendingTag))
		f.pendingTag = nil
	}
	f.flushVisible()
}

func (f *voiceTagStreamFilter) emitVisible(s string) {
	for i := 0; i < len(s); i++ {
		f.emitVisibleByte(s[i])
	}
}

func (f *voiceTagStreamFilter) emitVisibleByte(b byte) {
	if f.trimLeadingBreak {
		if isSpaceByte(b) {
			return
		}
		f.trimLeadingBreak = false
	}
	if f.trimOneNewline {
		if b == '\n' {
			f.trimOneNewline = false
			return
		}
		f.trimOneNewline = false
	}
	if !isSpaceByte(b) {
		f.visibleNonWSEmitted = true
	}
	f.visibleBuf.WriteByte(b)
}

func (f *voiceTagStreamFilter) flushVisible() {
	if f.visibleBuf.Len() > 0 {
		s := f.visibleBuf.String()
		f.visibleBuf.Reset()
		f.onVisible(s)
	}
}

func isSpaceByte(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', '\f', '\v':
		return true
	}
	return false
}

// isShortVoiceCue reports whether an unclosed <voice> at EOF should be treated
// as a completed short spoken cue rather than flushed as visible content.
func isShortVoiceCue(s string) bool {
	return utf8.RuneCountInString(s) <= 320 && strings.Count(s, "\n") <= 1
}

// ---------------------------------------------------------------------------
// Spoken-text cleaning & deduplication.
// ---------------------------------------------------------------------------

var (
	reInlineCode       = regexp.MustCompile("`[^`]*`")
	reInlineSpokenTerm = regexp.MustCompile("`([A-Za-z0-9][A-Za-z0-9._+-]{0,63})`")
	reImage            = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	reLink             = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reURL              = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s]+`)
	reFilePath         = regexp.MustCompile(`(?:^|[\s("'` + "`" + `])(?:\.{1,2}/[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*|/[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)+)`)
	reNumberedItem     = regexp.MustCompile(`^\d+[.)]\s`)
	reWS               = regexp.MustCompile(`\s+`)
)

// cleanVoiceTagText turns inner <voice> content into clean spoken text: it
// strips Markdown emphasis/links/backticks/URLs/file paths, collapses
// whitespace, and caps to 2 sentences / 320 runes.
func cleanVoiceTagText(s string) string {
	// Unwrap single-token identifier/domain backticks (e.g. `doctl`,
	// `d.rymcg.tech`) so a stray backtick around a CLI name is spoken, not
	// silently deleted. Paths (which contain "/") are NOT matched here and
	// continue to be stripped below.
	s = reInlineSpokenTerm.ReplaceAllString(s, "$1")
	s = reInlineCode.ReplaceAllString(s, "")
	s = reImage.ReplaceAllString(s, "")
	s = reLink.ReplaceAllString(s, "$1")
	s = reURL.ReplaceAllString(s, " ")
	s = reFilePath.ReplaceAllString(s, " ")
	s = strings.NewReplacer(
		"**", "",
		"__", "",
		"~~", "",
		"*", "",
		"_", " ",
		"`", " ",
		"#", " ",
		">", " ",
		"|", " ",
		"[", " ",
		"]", " ",
	).Replace(s)
	s = reWS.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	s = capToSentences(s, 2)
	if runes := []rune(s); len(runes) > 320 {
		s = strings.TrimSpace(string(runes[:320]))
	}
	return s
}

// cleanShortSpokenText prepares a short plain-spoken reply (already verified
// by isShortPlainSpokenText) for verbatim TTS playback: it strips lightweight
// inline emphasis, collapses line breaks and whitespace, and preserves all
// sentences (e.g. multi-line or 3-sentence jokes) up to the 320-rune ceiling.
func cleanShortSpokenText(s string) string {
	s = strings.NewReplacer(
		"**", "",
		"__", "",
		"~~", "",
		"*", "",
	).Replace(s)
	s = reWS.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if runes := []rune(s); len(runes) > 320 {
		s = strings.TrimSpace(string(runes[:320]))
	}
	return s
}

// capToSentences truncates s after the max-th sentence terminator (a '.' that
// is not a decimal is treated as a terminator).
func capToSentences(s string, max int) string {
	runes := []rune(s)
	count := 0
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		term := r == '!' || r == '?'
		if r == '.' {
			term = i+1 >= len(runes) || runes[i+1] == ' ' || runes[i+1] == '\n' || runes[i+1] == '\t'
		}
		if term {
			count++
			if count >= max {
				return strings.TrimSpace(string(runes[:i+1]))
			}
		}
	}
	return s
}

// isShortPlainSpokenText reports whether content is short enough and free of
// code fences/tables/headings/lists/links/URLs/paths/inline code to be spoken
// verbatim without a separate <voice> cue or LLM summarization pass.
// Lightweight inline emphasis (**bold**, *italic*) and multi-line short prose
// (such as a joke setup + punchline, haiku, or knock-knock joke) are allowed.
func isShortPlainSpokenText(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || utf8.RuneCountInString(s) > 320 {
		return false
	}
	if strings.Contains(s, "```") || strings.Contains(s, "~~~") || strings.Contains(s, "|") || strings.Contains(s, "`") || strings.Contains(s, "](") {
		return false
	}
	if reURL.MatchString(s) || reFilePath.MatchString(s) {
		return false
	}
	nonEmpty := 0
	for _, line := range strings.Split(s, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		nonEmpty++
		if nonEmpty > 6 {
			return false
		}
		if strings.HasPrefix(t, "# ") || strings.HasPrefix(t, "##") || strings.HasPrefix(t, ">") ||
			strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") ||
			strings.HasPrefix(t, "+ ") {
			return false
		}
		if reNumberedItem.MatchString(t) {
			return false
		}
	}
	return nonEmpty > 0
}

var voiceStopWords = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "are": {}, "as": {}, "at": {}, "be": {}, "been": {},
	"but": {}, "by": {}, "for": {}, "from": {}, "has": {}, "have": {}, "i": {}, "in": {},
	"into": {}, "is": {}, "it": {}, "its": {}, "just": {}, "ll": {}, "m": {}, "me": {},
	"my": {}, "now": {}, "of": {}, "on": {}, "or": {}, "our": {}, "re": {}, "s": {},
	"so": {}, "t": {}, "that": {}, "the": {}, "their": {}, "there": {}, "they": {},
	"this": {}, "to": {}, "up": {}, "ve": {}, "was": {}, "we": {}, "were": {}, "will": {},
	"with": {}, "you": {}, "your": {},
}

// isRedundantFollowupSpeech reports whether next duplicates prev (identical,
// high Jaccard overlap, or high content-word paraphrase overlap) and should be
// suppressed.
func isRedundantFollowupSpeech(prev, next string) bool {
	next = strings.TrimSpace(next)
	if next == "" {
		return true
	}
	a := tokenizeWords(prev)
	b := tokenizeWords(next)
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if strings.Join(a, " ") == strings.Join(b, " ") {
		return true
	}
	setA := make(map[string]struct{}, len(a))
	for _, w := range a {
		setA[w] = struct{}{}
	}
	union := make(map[string]struct{}, len(a)+len(b))
	inter := 0
	for _, w := range b {
		union[w] = struct{}{}
		if _, ok := setA[w]; ok {
			inter++
		}
	}
	for w := range setA {
		union[w] = struct{}{}
	}
	if len(union) >= 4 && float64(inter)/float64(len(union)) >= 0.65 {
		return true
	}
	// Compare content words (ignoring common stop words) using overlap
	// coefficient so paraphrased recaps of the same facts are also caught.
	ca := contentWordSet(a)
	cb := contentWordSet(b)
	minLen := len(ca)
	if len(cb) < minLen {
		minLen = len(cb)
	}
	if minLen >= 3 {
		cInter := 0
		for w := range cb {
			if _, ok := ca[w]; ok {
				cInter++
			}
		}
		if float64(cInter)/float64(minLen) >= 0.60 {
			return true
		}
	}
	return false
}

func contentWordSet(words []string) map[string]struct{} {
	out := make(map[string]struct{}, len(words))
	for _, w := range words {
		if len(w) <= 1 {
			continue
		}
		if _, stop := voiceStopWords[w]; stop {
			continue
		}
		out[w] = struct{}{}
	}
	return out
}

func tokenizeWords(s string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur = append(cur, r)
		} else {
			flush()
		}
	}
	flush()
	return words
}
