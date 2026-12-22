package actor

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/tone"
	"github.com/EnigmaCurry/ratchet/internal/tts"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

// voiceStyleFor resolves the bot's voice style (see internal/voicestyle): the
// spoken-style prompt, the per-cue budget, and the renderer.
func voiceStyleFor(bot model.Bot) voicestyle.Style {
	return voicestyle.Resolve(bot.TTSStyle, bot.TTSStylePrompt)
}

// ttsConfigured reports whether live spoken summaries are configured for a bot
// (independent of Pod lock state, so prompt injection still happens while the
// Pod is locked even though actual synthesis is suppressed).
func (e *Engine) ttsConfigured(bot model.Bot) bool {
	return bot.TTSEnabled && e.deps.Cfg.TTSEnabled()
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

// ttsVoiceFor resolves the effective voice for a bot: the reserved tone voice
// for Morse/chime styles, otherwise the bot override, then the daemon-wide
// default (falling back to "caramel-2-female" when Caramel-2 is the sole
// configured TTS backend).
func (e *Engine) ttsVoiceFor(bot model.Bot) string {
	v := strings.TrimSpace(bot.TTSVoice)
	if v == "" || strings.EqualFold(v, "default") {
		v = e.deps.Cfg.EffectiveTTSDefaultVoice()
	}
	return voiceStyleFor(bot).Voice(v)
}

const (
	caramelVoiceSystemNote = "\n- Caramel-2 dynamic emotion: `<voice tone=\"...\">` supports `normal`, `thinking`, `happy`, `excited`, `serious`, `shout` — pick the tone that genuinely fits the moment (omit `tone` or use `normal` for neutral speech)." +
		"\n- Caramel-2 delivery hints (inside `<voice>...</voice>` only — never in visible Markdown outside `<voice>`): write numbers out as words (for example \"twenty-four\" instead of \"24\"), and optionally use `<p:200>`, `<p:500>`, or `<p:900>` for short, medium, or long pauses."
	caramelVoiceTailHint = " Caramel-2 voice: inside <voice>...</voice> only (never in visible Markdown outside <voice>), you may set <voice tone=\"...\"> (normal, thinking, happy, excited, serious, shout), write numbers out as words, and use <p:200>, <p:500>, or <p:900> pauses."
)

// isBotCaramelVoice reports whether a bot's effective TTS voice routes to the
// Caramel-2 backend (excluding Phonon voices, ReadAloud/Verbose, Morse, and Chime).
func (e *Engine) isBotCaramelVoice(bot model.Bot) bool {
	style := voiceStyleFor(bot)
	if style.Renderer != voicestyle.RendererTTS || style.ReadAloud {
		return false
	}
	if strings.TrimSpace(e.deps.Cfg.CaramelBaseURL) == "" {
		return false
	}
	effectiveVoice := e.ttsVoiceFor(bot)
	if tone.IsToneVoice(effectiveVoice) {
		return false
	}
	if strings.TrimSpace(e.deps.Cfg.TTSBaseURL) == "" {
		return true
	}
	return tts.IsCaramelVoice(effectiveVoice)
}

// voiceSystemPromptSection returns the "Live Spoken Voice Cues" system prompt
// section for bot, appending Caramel-2 dynamic emotion and delivery hints only
// when the bot's effective voice routes to Caramel-2.
func (e *Engine) voiceSystemPromptSection(bot model.Bot) string {
	section := voiceStyleFor(bot).SystemPromptSection()
	if section == "" {
		return ""
	}
	if e.isBotCaramelVoice(bot) {
		section += caramelVoiceSystemNote
	}
	return section
}

// injectVoiceReminder returns a shallow copy of chatMsgs with the live-voice
// reminder appended to the last non-assistant message, so chatMsgs itself never
// accumulates duplicate reminders across tool iterations.
func (e *Engine) injectVoiceReminder(chatMsgs []model.ChatMessage, bot model.Bot, style voicestyle.Style, iter int, toolKickoffSpoken bool) []model.ChatMessage {
	reminder := style.TailReminder(iter, toolKickoffSpoken)
	if len(chatMsgs) == 0 || reminder == "" {
		return chatMsgs
	}
	if e.isBotCaramelVoice(bot) {
		if strings.HasSuffix(reminder, "]") {
			reminder = reminder[:len(reminder)-1] + caramelVoiceTailHint + "]"
		} else {
			reminder += caramelVoiceTailHint
		}
	}
	out := make([]model.ChatMessage, len(chatMsgs))
	copy(out, chatMsgs)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role != "assistant" {
			out[i].Content += reminder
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
	e.mu.Lock()
	baseCtx := e.baseCtx
	e.mu.Unlock()
	if baseCtx != nil && baseCtx.Err() != nil {
		return
	}
	if !e.wg.TryAdd() {
		return
	}
	go func() {
		defer e.wg.Done()
		ctx, cancel := context.WithTimeout(baseCtx, 15*time.Second)
		defer cancel()
		e.emitFallbackTTSSummary(ctx, pod, bot, savedAsst, prior)
	}()
}

// emitTTSSpeak persists a spoken statement to speech history (best-effort) and
// publishes the corresponding tts_speak SSE event with the persisted row ID.
func (e *Engine) emitTTSSpeak(ctx context.Context, pod model.Pod, bot model.Bot, text, voice, cueTone, phase string, seq int64) {
	cueTone = tts.NormalizeCaramelTone(cueTone)
	now := time.Now().UTC()
	var id int64
	ts := now
	if e.deps.Store != nil {
		saved, err := e.deps.Store.AppendSpeechEvent(ctx, model.SpeechEvent{
			BotID:     bot.ID,
			PodID:     pod.ID,
			Text:      text,
			Voice:     voice,
			Tone:      cueTone,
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
			Tone:  cueTone,
			Phase: phase,
			Seq:   seq,
			TS:    ts.Format(time.RFC3339),
		},
	})
}

// emitFallbackTTSSummary publishes a synthesized spoken summary for a final
// answer that omitted <voice> entirely.
func (e *Engine) emitFallbackTTSSummary(ctx context.Context, pod model.Pod, bot model.Bot, savedAsst model.Message, priorSpoken []string) {
	style := voiceStyleFor(bot)
	if style.ReadAloud || style.ExplicitOnly {
		return
	}
	var summary string
	if isShortPlainSpokenTextMax(savedAsst.Content, style.VerbatimRunes) {
		summary = cleanShortSpokenText(savedAsst.Content)
	} else {
		summary = e.summarizeForFallbackSpeech(ctx, pod, bot, style, savedAsst.Content)
	}
	summary = style.Finalize(summary)
	if summary == "" {
		return
	}
	if style.Renderer != voicestyle.RendererChime && isRedundantSpoken(priorSpoken, summary) {
		return
	}
	if e.isPodLocked(pod) || ctx.Err() != nil {
		return
	}
	e.emitTTSSpeak(ctx, pod, bot, summary, e.ttsVoiceFor(bot), "", "fallback", savedAsst.Seq)
}

// summarizeForFallbackSpeech asks the LLM for a spoken summary of a long
// Markdown reply in the bot's voice style, falling back deterministically when
// the LLM errors or returns empty.
func (e *Engine) summarizeForFallbackSpeech(ctx context.Context, pod model.Pod, bot model.Bot, style voicestyle.Style, content string) string {
	excerpt := strings.TrimSpace(content)
	if runes := []rune(excerpt); len(runes) > 4000 {
		excerpt = string(runes[:2800]) + "\n…\n" + string(runes[len(runes)-1000:])
	}
	target, rerr := e.resolveBotModel(ctx, pod, bot, "chat")
	if rerr != nil {
		return cleanVoiceTextFor(style, content)
	}
	usageBotID, usageTaskID := model.BotUsageIDs(bot)
	req := model.ChatRequest{
		Priority:        model.PriorityUI,
		UserID:          podOwnerID(pod),
		BotID:           usageBotID,
		TaskID:          usageTaskID,
		Purpose:         model.UsagePurposeVoiceSummary,
		Model:           target.ModelID,
		Target:          target,
		MaxTokens:       1024,
		ReasoningEffort: "low",
		Messages: []model.ChatMessage{
			{Role: "system", Content: style.SummarizerSystemPrompt()},
			{Role: "user", Content: "Assistant reply to summarize aloud:\n\n" + excerpt},
		},
	}
	resp, err := e.deps.LLM.CompleteStream(ctx, req, func(model.StreamDelta) {})
	if err != nil {
		return cleanVoiceTextFor(style, content)
	}
	s := cleanVoiceTextFor(style, resp.Content)
	if strings.TrimSpace(s) == "" {
		return cleanVoiceTextFor(style, content)
	}
	return s
}

// ---------------------------------------------------------------------------
// <voice>...</voice> streaming parser & stripper.
// ---------------------------------------------------------------------------

// voiceTagStreamFilter strips inline <voice>...</voice> and
// <voice tone="...">...</voice> tags from a streamed Markdown reply, forwarding
// the visible (tag-free) remainder to onVisible and each cleaned spoken cue
// (plus normalized Caramel tone, or "") to onVoice immediately as its closing
// tag arrives. It never emits a partial tag (zero flicker) and never strips
// tags inside fenced code blocks or inline backtick spans.
type voiceTagStreamFilter struct {
	onVisible func(string)
	onVoice   func(spoken, tone string)

	inVoice            bool
	voiceTone          string
	voiceOpenTag       string
	voiceAtLineStart   bool
	voiceBuf           []byte
	voiceRunes         int
	pendingTag         []byte // partial opening "<voice...>" (normal) or closing "</voice>" (inVoice)
	pendingAtLineStart bool

	inFence     bool
	fenceChar   byte
	fenceRun    []byte
	inBacktick  bool
	atLineStart bool

	visibleNonWSEmitted bool
	trimLeadingBreak    bool
	trimOneNewline      bool

	visibleBuf strings.Builder

	// Per-style cue budget (defaults: 2 sentences / 320 runes).
	maxSentences int
	maxRunes     int
}

func newVoiceTagStreamFilter(onVisible func(string), onVoice func(spoken, tone string)) *voiceTagStreamFilter {
	return &voiceTagStreamFilter{onVisible: onVisible, onVoice: onVoice, atLineStart: true, maxSentences: 2, maxRunes: 320}
}

// newStyledVoiceTagStreamFilter is newVoiceTagStreamFilter with the cue budget
// of a voice style.
func newStyledVoiceTagStreamFilter(style voicestyle.Style, onVisible func(string), onVoice func(spoken, tone string)) *voiceTagStreamFilter {
	f := newVoiceTagStreamFilter(onVisible, onVoice)
	f.maxSentences = style.MaxSentences
	if style.MaxRunes > 0 {
		f.maxRunes = style.MaxRunes
	}
	return f
}

// overflowRunes is how much unclosed <voice> content is buffered before it is
// treated as a malformed tag and released as visible text.
func (f *voiceTagStreamFilter) overflowRunes() int {
	if n := f.maxRunes * 2; n > 600 {
		return n
	}
	return 600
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
		// If b itself is '<', keep it as a fresh closing-tag candidate.
		if b == '<' {
			prefix := append([]byte(nil), f.pendingTag[:len(f.pendingTag)-1]...)
			f.pendingTag = nil
			f.appendVoiceBuf(prefix)
			if f.inVoice {
				f.pendingTag = []byte{'<'}
			} else {
				f.processByte('<')
			}
			return
		}
		held := f.pendingTag
		f.pendingTag = nil
		f.appendVoiceBuf(held)
		return
	}
	if b == '<' {
		f.pendingTag = []byte{'<'}
		return
	}
	f.appendVoiceBuf([]byte{b})
}

// maxVoiceOpenTagInnerBytes caps buffering between "<voice" and ">" so an
// unclosed or malformed "<voice ..." in prose is flushed literally rather than
// swallowing arbitrarily long text.
const maxVoiceOpenTagInnerBytes = 64
const maxVoiceOpenTagBytes = len("<voice") + maxVoiceOpenTagInnerBytes + len(">")

type voiceOpenTagMatch int

const (
	voiceOpenTagInvalid voiceOpenTagMatch = iota
	voiceOpenTagIncomplete
	voiceOpenTagComplete
)

func isHorizSpaceByte(b byte) bool {
	return b == ' ' || b == '\t'
}

func isUnquotedToneByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '-' || b == '_'
}

// matchVoiceOpenTagPrefix incrementally validates buf as a prefix or complete
// opening <voice> / <voice tone="..."> tag (single-quoted, double-quoted, or
// unquoted; case-insensitive tag and attribute name; optional spaces). Any
// newline, invalid attribute, or length above maxVoiceOpenTagBytes is rejected
// immediately as voiceOpenTagInvalid so prose is flushed literally.
func matchVoiceOpenTagPrefix(buf []byte) (voiceOpenTagMatch, string) {
	if len(buf) == 0 || len(buf) > maxVoiceOpenTagBytes {
		return voiceOpenTagInvalid, ""
	}
	for _, c := range buf {
		if c == '\n' || c == '\r' {
			return voiceOpenTagInvalid, ""
		}
	}
	const prefix = "<voice"
	if len(buf) <= len(prefix) {
		if strings.EqualFold(string(buf), prefix[:len(buf)]) {
			return voiceOpenTagIncomplete, ""
		}
		return voiceOpenTagInvalid, ""
	}
	if !strings.EqualFold(string(buf[:len(prefix)]), prefix) {
		return voiceOpenTagInvalid, ""
	}
	if buf[len(prefix)] == '>' {
		if len(buf) == len(prefix)+1 {
			return voiceOpenTagComplete, ""
		}
		return voiceOpenTagInvalid, ""
	}
	if !isHorizSpaceByte(buf[len(prefix)]) {
		return voiceOpenTagInvalid, ""
	}

	i := len(prefix)
	for i < len(buf) && isHorizSpaceByte(buf[i]) {
		i++
	}
	if i == len(buf) {
		return voiceOpenTagIncomplete, ""
	}
	if buf[i] == '>' {
		if i == len(buf)-1 {
			return voiceOpenTagComplete, ""
		}
		return voiceOpenTagInvalid, ""
	}

	const attr = "tone"
	rem := buf[i:]
	if len(rem) < len(attr) {
		if strings.EqualFold(string(rem), attr[:len(rem)]) {
			return voiceOpenTagIncomplete, ""
		}
		return voiceOpenTagInvalid, ""
	}
	if !strings.EqualFold(string(rem[:len(attr)]), attr) {
		return voiceOpenTagInvalid, ""
	}
	i += len(attr)

	for i < len(buf) && isHorizSpaceByte(buf[i]) {
		i++
	}
	if i == len(buf) {
		return voiceOpenTagIncomplete, ""
	}
	if buf[i] != '=' {
		return voiceOpenTagInvalid, ""
	}
	i++

	for i < len(buf) && isHorizSpaceByte(buf[i]) {
		i++
	}
	if i == len(buf) {
		return voiceOpenTagIncomplete, ""
	}

	var rawTone string
	if buf[i] == '"' || buf[i] == '\'' {
		quote := buf[i]
		i++
		valStart := i
		for i < len(buf) && buf[i] != quote {
			if buf[i] == '<' || buf[i] == '>' {
				return voiceOpenTagInvalid, ""
			}
			i++
		}
		if i == len(buf) {
			return voiceOpenTagIncomplete, ""
		}
		rawTone = string(buf[valStart:i])
		i++ // consume closing quote
	} else {
		valStart := i
		for i < len(buf) && isUnquotedToneByte(buf[i]) {
			i++
		}
		if i == valStart {
			return voiceOpenTagInvalid, ""
		}
		rawTone = string(buf[valStart:i])
		if i == len(buf) {
			return voiceOpenTagIncomplete, ""
		}
	}

	for i < len(buf) && isHorizSpaceByte(buf[i]) {
		i++
	}
	if i == len(buf) {
		return voiceOpenTagIncomplete, ""
	}
	if buf[i] == '>' && i == len(buf)-1 {
		return voiceOpenTagComplete, tts.NormalizeCaramelTone(rawTone)
	}
	return voiceOpenTagInvalid, ""
}

func (f *voiceTagStreamFilter) flushInvalidPendingOpenTag() {
	if len(f.pendingTag) == 0 {
		return
	}
	rest := append([]byte(nil), f.pendingTag[1:]...)
	f.pendingTag = nil
	f.pendingAtLineStart = false
	f.emitVisibleByte('<')
	f.atLineStart = false
	for _, c := range rest {
		f.processByte(c)
	}
}

// processNormal handles fences, inline backticks, and the opening <voice ...> tag.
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
		switch status, parsedTone := matchVoiceOpenTagPrefix(f.pendingTag); status {
		case voiceOpenTagIncomplete:
			f.atLineStart = false
			return
		case voiceOpenTagComplete:
			f.atLineStart = false
			f.inVoice = true
			f.voiceTone = parsedTone
			f.voiceOpenTag = string(f.pendingTag)
			f.voiceAtLineStart = f.pendingAtLineStart
			f.pendingAtLineStart = false
			f.pendingTag = nil
			return
		default:
			f.flushInvalidPendingOpenTag()
			return
		}
	}
	if b == '<' {
		f.pendingTag = []byte{'<'}
		f.pendingAtLineStart = f.atLineStart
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
	if f.trimLeadingBreak && isSpaceByte(b) {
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
	if f.voiceRunes > f.overflowRunes() {
		// Malformed unclosed tag: never swallow content.
		openTag := f.voiceOpenTag
		if openTag == "" {
			openTag = "<voice>"
		}
		f.emitVisible(openTag)
		f.emitVisible(string(f.voiceBuf))
		f.voiceBuf = f.voiceBuf[:0]
		f.voiceRunes = 0
		f.inVoice = false
		f.voiceTone = ""
		f.voiceOpenTag = ""
		f.voiceAtLineStart = false
		f.pendingTag = nil
	}
}

func (f *voiceTagStreamFilter) closeVoice() {
	spoken := cleanVoiceTagTextLimits(string(f.voiceBuf), f.maxSentences, f.maxRunes)
	cueTone := f.voiceTone
	wasAtLineStart := f.voiceAtLineStart
	f.voiceBuf = f.voiceBuf[:0]
	f.voiceRunes = 0
	f.inVoice = false
	f.voiceTone = ""
	f.voiceOpenTag = ""
	f.voiceAtLineStart = false
	f.pendingTag = nil
	if !f.visibleNonWSEmitted {
		f.trimLeadingBreak = true
		f.atLineStart = true
	} else {
		f.trimOneNewline = true
		f.atLineStart = wasAtLineStart
	}
	if spoken != "" {
		f.onVoice(spoken, cueTone)
	}
}

// Flush handles end-of-stream: an unconfirmed opening tag is emitted literally,
// and an unclosed <voice> is treated as a short spoken cue when it looks like
// one, otherwise emitted as visible content.
func (f *voiceTagStreamFilter) Flush() {
	if f.inVoice {
		if len(f.pendingTag) > 0 {
			held := f.pendingTag
			f.pendingTag = nil
			f.appendVoiceBuf(held)
		}
		if f.inVoice {
			content := string(f.voiceBuf)
			cueTone := f.voiceTone
			openTag := f.voiceOpenTag
			if openTag == "" {
				openTag = "<voice>"
			}
			f.voiceBuf = f.voiceBuf[:0]
			f.voiceRunes = 0
			f.inVoice = false
			f.voiceTone = ""
			f.voiceOpenTag = ""
			f.voiceAtLineStart = false
			if isShortVoiceCue(content, f.maxRunes) {
				if spoken := cleanVoiceTagTextLimits(content, f.maxSentences, f.maxRunes); spoken != "" {
					f.onVoice(spoken, cueTone)
				}
			} else {
				f.emitVisible(openTag + content)
			}
		}
	} else if len(f.pendingTag) > 0 {
		f.flushInvalidPendingOpenTag()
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
func isShortVoiceCue(s string, maxRunes int) bool {
	if maxRunes < 320 {
		maxRunes = 320
	}
	return utf8.RuneCountInString(s) <= maxRunes && strings.Count(s, "\n") <= 1
}

// ---------------------------------------------------------------------------
// Spoken-text cleaning & deduplication.
// ---------------------------------------------------------------------------

var (
	reThinkBlock       = regexp.MustCompile(`(?is)<think>.*?(?:</think>|$)`)
	reInlineCode       = regexp.MustCompile("`+[^`]*`+")
	reInlineSpokenTerm = regexp.MustCompile("`([A-Za-z0-9][A-Za-z0-9._+-]{0,63})`")
	reInlineHTMLTag    = regexp.MustCompile(`(?i)</?[a-z][a-z0-9-]*(?:\s+[^<>]*?)?\s*/?>`)
	reInlineJSONObject = regexp.MustCompile(`\{\s*"[^"\n]+"\s*:[^}\n]*\}`)
	reGFMTableDelim    = regexp.MustCompile(`^\|?\s*:?-{3,}:?\s*(?:\|\s*:?-{3,}:?\s*)+\|?$`)
	reDiffIndexLine    = regexp.MustCompile(`^index [0-9a-f]{6,}\.\.[0-9a-f]{6,}(?: \d+)?$`)
	reDiffHunkHeader   = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+\d+(?:,\d+)? @@`)
	reImage            = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	reLink             = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reURL              = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s]+`)
	reFilePath         = regexp.MustCompile(`(?:^|[\s("'` + "`" + `])(?:\.{1,2}/[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)*|/[A-Za-z0-9._~-]+(?:/[A-Za-z0-9._~-]+)+)`)
	reNumberedItem     = regexp.MustCompile(`^\d+[.)]\s`)
	reWS               = regexp.MustCompile(`\s+`)
	reCaramelPauseTag  = regexp.MustCompile(`(?i)<p:(\d+)>`)
)

// cleanVoiceTagText turns inner <voice> content into clean spoken text: it
// strips Markdown emphasis/links/backticks/URLs/file paths, collapses
// whitespace, and caps to 2 sentences / 320 runes.
func cleanVoiceTagText(s string) string {
	return cleanVoiceTagTextLimits(s, 2, 320)
}

// cleanVoiceTextFor is cleanVoiceTagText with a voice style's cue budget.
func cleanVoiceTextFor(style voicestyle.Style, s string) string {
	return cleanVoiceTagTextLimits(s, style.MaxSentences, style.MaxRunes)
}

// cleanVoiceTagTextLimits is cleanVoiceTagText with an explicit budget
// (maxSentences 0 = no sentence cap; maxRunes 0 = 320).
func cleanVoiceTagTextLimits(s string, maxSentences, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = 320
	}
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
	var pauseDurations []string
	if strings.Contains(s, "<") && reCaramelPauseTag.MatchString(s) {
		s = strings.ReplaceAll(s, "\x00", "")
		s = reCaramelPauseTag.ReplaceAllStringFunc(s, func(m string) string {
			idx := len(pauseDurations)
			pauseDurations = append(pauseDurations, m[3:len(m)-1])
			return "\x00PAUSE" + strconv.Itoa(idx) + "\x00"
		})
	}
	s = tts.StripTrailingPartialPauseMarker(s)
	s = strings.NewReplacer(
		"**", "",
		"__", "",
		"~~", "",
		"*", "",
		"_", " ",
		"`", " ",
		"#", " ",
		"<", " ",
		">", " ",
		"|", " ",
		"[", " ",
		"]", " ",
	).Replace(s)
	s = reWS.ReplaceAllString(s, " ")
	for i, dur := range pauseDurations {
		s = strings.ReplaceAll(s, "\x00PAUSE"+strconv.Itoa(i)+"\x00", "<p:"+dur+">")
	}
	s = strings.TrimSpace(s)
	if maxSentences > 0 {
		s = capToSentences(s, maxSentences)
	}
	if runes := []rune(s); len(runes) > maxRunes {
		s = string(runes[:maxRunes])
	}
	s = tts.StripTrailingPartialPauseMarker(s)
	if strings.TrimSpace(tts.StripPauseMarkers(s)) == "" {
		return ""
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
			term = i+1 >= len(runes) || runes[i+1] == ' ' || runes[i+1] == '\n' || runes[i+1] == '\t' || runes[i+1] == '<'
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
	return isShortPlainSpokenTextMax(s, 320)
}

// isShortPlainSpokenTextMax is isShortPlainSpokenText with a voice style's
// verbatim threshold (0 = nothing is ever spoken verbatim).
func isShortPlainSpokenTextMax(s string, maxRunes int) bool {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || s == "" || utf8.RuneCountInString(s) > maxRunes {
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

// parseFenceOpen reports whether trimmed opens a CommonMark fenced code block
// (a run of >=3 backticks or tildes; backtick fence info strings may not
// contain backticks).
func parseFenceOpen(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isFenceClose(trimmed string, fenceChar byte, fenceLen int) bool {
	if len(trimmed) < fenceLen {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == fenceChar {
		n++
	}
	if n < fenceLen {
		return false
	}
	return strings.TrimSpace(trimmed[n:]) == ""
}

// stripFencedCodeBlocks removes fenced Markdown code blocks (```+ or ~~~+,
// matching the opening fence character and minimum length and including
// unclosed trailing fences) so raw code is never spoken aloud.
func stripFencedCodeBlocks(s string) string {
	if !strings.Contains(s, "```") && !strings.Contains(s, "~~~") {
		return s
	}
	var out []string
	inFence := false
	var fenceChar byte
	var fenceLen int
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if !inFence {
			if ch, n, ok := parseFenceOpen(trimmed); ok {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			out = append(out, line)
		} else if isFenceClose(trimmed, fenceChar, fenceLen) {
			inFence = false
			fenceChar = 0
			fenceLen = 0
		}
	}
	return strings.Join(out, "\n")
}

// isJSONArrayStartLine reports whether a trimmed line starts an unfenced JSON
// array (such as `[{"id": 1}]`, `["a", "b"]`, `[1, 2]`, `[]`, or a standalone
// `[` line), while allowing ordinary Markdown links `[text](url)` and bracketed
// prose prefixes like `[Note] Checking logs.`.
func isJSONArrayStartLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "[") {
		return false
	}
	rest := strings.TrimLeft(trimmed[1:], " \t")
	if rest == "" {
		return true
	}
	switch rest[0] {
	case '{', '[', '"', ']', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	for _, lit := range []string{"true", "false", "null"} {
		if strings.HasPrefix(rest, lit) && len(rest) > len(lit) {
			next := rest[len(lit)]
			if next == ',' || next == ']' || next == ' ' || next == '\t' {
				return true
			}
		}
	}
	return false
}

func scanJSONBalance(s string, openCh, closeCh byte, depth int) int {
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inStr {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case openCh:
			depth++
		case closeCh:
			depth--
		}
	}
	return depth
}

func isUnifiedDiffStartLine(trimmed string, nextTrimmed string) bool {
	if strings.HasPrefix(trimmed, "diff --git ") ||
		strings.HasPrefix(trimmed, "diff -u ") ||
		strings.HasPrefix(trimmed, "diff -r ") ||
		strings.HasPrefix(trimmed, "diff --cc ") ||
		reDiffIndexLine.MatchString(trimmed) ||
		reDiffHunkHeader.MatchString(trimmed) ||
		strings.HasPrefix(trimmed, "@@ -") {
		return true
	}
	if strings.HasPrefix(trimmed, "--- ") &&
		(strings.HasPrefix(trimmed, "--- a/") || strings.HasPrefix(trimmed, "--- /dev/null") || strings.HasPrefix(nextTrimmed, "+++ ")) {
		return true
	}
	if strings.HasPrefix(trimmed, "+++ ") &&
		(strings.HasPrefix(trimmed, "+++ b/") || strings.HasPrefix(trimmed, "+++ /dev/null")) {
		return true
	}
	return false
}

func hasUpcomingDiffLineBeforeBlank(rawLines []string, from int) bool {
	for j := from + 1; j < len(rawLines); j++ {
		raw := rawLines[j]
		t := strings.TrimSpace(raw)
		if t == "" {
			return false
		}
		if raw[0] == '+' || raw[0] == '-' || raw[0] == '\\' || reDiffHunkHeader.MatchString(t) || strings.HasPrefix(t, "@@ -") {
			return true
		}
	}
	return false
}

func hasStructuredInterimSyntax(s string) bool {
	if strings.ContainsAny(s, "`<>{}") {
		return true
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		next := ""
		if i+1 < len(lines) {
			next = strings.TrimSpace(lines[i+1])
		}
		if isJSONArrayStartLine(t) || isUnifiedDiffStartLine(t, next) || reGFMTableDelim.MatchString(t) {
			return true
		}
	}
	return false
}

func normalizeInterimTrailingColon(cleaned string) string {
	if !strings.HasSuffix(cleaned, ":") || strings.HasSuffix(cleaned, "::") {
		return cleaned
	}
	trimmed := strings.TrimSpace(strings.TrimSuffix(cleaned, ":"))
	if trimmed == "" {
		return ""
	}
	if strings.HasSuffix(trimmed, ".") || strings.HasSuffix(trimmed, "!") || strings.HasSuffix(trimmed, "?") {
		return trimmed
	}
	return trimmed + "."
}

// cleanInterimSpokenText extracts natural spoken prose from plain intermediate
// commentary emitted alongside tool_calls (when no <voice> tag was used). Raw
// <think> blocks, fenced code blocks, tables, lists, headings, blockquotes,
// raw JSON/HTML/diffs, URLs, and file paths are stripped or rejected so code
// and structured dumps are never read aloud as gibberish.
func cleanInterimSpokenText(content string, style voicestyle.Style) string {
	s := strings.TrimSpace(reThinkBlock.ReplaceAllString(content, " "))
	s = strings.TrimSpace(tts.StripPauseMarkers(s))
	if s == "" {
		return ""
	}
	hadFenceOrCode := strings.Contains(s, "```") || strings.Contains(s, "~~~") ||
		reInlineCode.MatchString(reInlineSpokenTerm.ReplaceAllString(s, "$1"))
	if !hadFenceOrCode && !hasStructuredInterimSyntax(s) && isShortPlainSpokenTextMax(s, style.VerbatimRunes) {
		cleaned := cleanShortSpokenText(s)
		words := tokenizeWords(cleaned)
		if len(words) == 0 {
			return ""
		}
		if (strings.HasSuffix(s, ":") || strings.HasSuffix(cleaned, ":")) && len(words) < 3 {
			return ""
		}
		return normalizeInterimTrailingColon(cleaned)
	}

	s = strings.TrimSpace(stripFencedCodeBlocks(s))
	if s == "" {
		return ""
	}
	rawLines := strings.Split(s, "\n")
	skipLine := make([]bool, len(rawLines))
	hadStructured := false

	// Pass 1: mark GFM pipe tables (including 2-column tables without outer
	// pipes) using their delimiter row.
	for i, raw := range rawLines {
		t := strings.TrimSpace(raw)
		if !reGFMTableDelim.MatchString(t) {
			continue
		}
		skipLine[i] = true
		hadStructured = true
		if i > 0 {
			if prev := strings.TrimSpace(rawLines[i-1]); prev != "" && strings.Contains(prev, "|") {
				skipLine[i-1] = true
			}
		}
		for j := i + 1; j < len(rawLines); j++ {
			body := strings.TrimSpace(rawLines[j])
			if body == "" || !strings.Contains(body, "|") {
				break
			}
			skipLine[j] = true
		}
	}

	// Pass 2: strip unfenced JSON blocks, unified diff headers/hunks, HTML
	// blocks, headings, blockquotes, and lists while collecting prose lines.
	var proseLines []string
	jsonDepth := 0
	var jsonOpen, jsonClose byte
	inDiffHeader := false
	inDiffHunk := false

	for i, raw := range rawLines {
		t := strings.TrimSpace(raw)
		if jsonDepth > 0 {
			jsonDepth = scanJSONBalance(t, jsonOpen, jsonClose, jsonDepth)
			if jsonDepth <= 0 {
				jsonDepth = 0
				jsonOpen, jsonClose = 0, 0
			}
			hadStructured = true
			continue
		}
		if t == "" {
			inDiffHeader = false
			inDiffHunk = false
			continue
		}
		nextTrimmed := ""
		if i+1 < len(rawLines) {
			nextTrimmed = strings.TrimSpace(rawLines[i+1])
		}
		if isUnifiedDiffStartLine(t, nextTrimmed) ||
			(inDiffHeader && (strings.HasPrefix(t, "--- ") || strings.HasPrefix(t, "+++ ") ||
				strings.HasPrefix(t, "new file mode ") || strings.HasPrefix(t, "deleted file mode ") ||
				strings.HasPrefix(t, "old mode ") || strings.HasPrefix(t, "new mode ") ||
				strings.HasPrefix(t, "similarity index ") || strings.HasPrefix(t, "rename from ") ||
				strings.HasPrefix(t, "rename to ") || strings.HasPrefix(t, "Binary files "))) {
			inDiffHeader = true
			if reDiffHunkHeader.MatchString(t) || strings.HasPrefix(t, "@@ -") {
				inDiffHunk = true
			}
			hadStructured = true
			continue
		}
		if inDiffHunk {
			if raw[0] == '+' || raw[0] == '-' || raw[0] == ' ' || raw[0] == '\t' || raw[0] == '\\' ||
				t == "}" || t == "};" || t == ")" || t == "];" ||
				hasUpcomingDiffLineBeforeBlank(rawLines, i) {
				hadStructured = true
				continue
			}
			inDiffHeader = false
			inDiffHunk = false
		} else {
			inDiffHeader = false
		}
		if skipLine[i] {
			continue
		}
		if strings.HasPrefix(t, "{") || isJSONArrayStartLine(t) {
			if strings.HasPrefix(t, "{") {
				jsonOpen, jsonClose = '{', '}'
			} else {
				jsonOpen, jsonClose = '[', ']'
			}
			jsonDepth = scanJSONBalance(t, jsonOpen, jsonClose, 0)
			if jsonDepth <= 0 {
				jsonDepth = 0
				jsonOpen, jsonClose = 0, 0
			}
			hadStructured = true
			continue
		}
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "<") ||
			strings.HasPrefix(t, "|") || strings.HasSuffix(t, "|") || strings.Count(t, "|") >= 2 ||
			strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") || strings.HasPrefix(t, "+ ") ||
			t == "---" || t == "***" || t == "___" ||
			reNumberedItem.MatchString(t) {
			hadStructured = true
			continue
		}
		if reInlineJSONObject.MatchString(t) {
			t = strings.TrimSpace(reInlineJSONObject.ReplaceAllString(t, " "))
			hadStructured = true
		}
		if reInlineHTMLTag.MatchString(t) {
			t = strings.TrimSpace(reInlineHTMLTag.ReplaceAllString(t, " "))
		}
		if t != "" {
			proseLines = append(proseLines, t)
		}
	}
	if len(proseLines) == 0 {
		return ""
	}
	prose := strings.TrimSpace(strings.Join(proseLines, " "))
	if prose == "" || strings.HasPrefix(prose, "{") || isJSONArrayStartLine(prose) {
		return ""
	}
	endedColon := strings.HasSuffix(prose, ":")
	maxSentences := style.MaxSentences
	maxRunes := style.MaxRunes
	if maxRunes <= 0 {
		maxRunes = 320
	}
	if utf8.RuneCountInString(prose) > maxRunes && (maxSentences <= 0 || maxSentences > 2) {
		maxSentences = 2
	}
	cleaned := tts.StripPauseMarkers(cleanVoiceTagTextLimits(prose, maxSentences, maxRunes))
	cleaned = strings.TrimSpace(reWS.ReplaceAllString(cleaned, " "))
	if cleaned == "" {
		return ""
	}
	words := tokenizeWords(cleaned)
	if len(words) == 0 {
		return ""
	}
	if (hadFenceOrCode || hadStructured || endedColon) && len(words) < 3 {
		return ""
	}
	return normalizeInterimTrailingColon(cleaned)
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

// isConsecutiveDuplicateSpoken reports whether next has the exact same
// normalized word sequence as the immediately preceding spoken cue in prior.
func isConsecutiveDuplicateSpoken(prior []string, next string) bool {
	nextClean := strings.TrimSpace(tts.StripPauseMarkers(next))
	if nextClean == "" {
		return true
	}
	if len(prior) == 0 {
		return false
	}
	prev := prior[len(prior)-1]
	a := tokenizeWords(prev)
	b := tokenizeWords(next)
	if len(a) == 0 && len(b) == 0 {
		prevClean := strings.TrimSpace(tts.StripPauseMarkers(prev))
		return prevClean != "" && prevClean == nextClean
	}
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	return strings.Join(a, " ") == strings.Join(b, " ")
}

// isRedundantSpoken reports whether next duplicates or closely paraphrases any
// statement already spoken earlier in the same turn.
func isRedundantSpoken(prior []string, next string) bool {
	for _, prev := range prior {
		if isRedundantFollowupSpeech(prev, next) {
			return true
		}
	}
	return false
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
	// coefficient so paraphrased recaps of the same facts are also caught,
	// while still allowing a much longer wrap-up whose content words are
	// predominantly new (>=50% new content words).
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
		if float64(cInter)/float64(minLen) >= 0.60 && float64(cInter)/float64(len(cb)) >= 0.50 {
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
	s = tts.StripPauseMarkers(s)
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
