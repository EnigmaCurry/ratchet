// Package voicestyle defines the selectable voice styles that shape a bot's
// spoken output: what the model is told to say (Prompt), how much of it is
// allowed through (the budget), and how it is rendered (speech, Morse code, or
// a chime).
//
// The <voice> tag mechanics — one tag per message, spoken content must match
// the written reply — are fixed here and never user-editable. Only the short
// "Spoken style" paragraph varies, and the same paragraph feeds every prompt
// that produces spoken text: the live cue section of the system prompt, the
// per-call reminder, and the summarizer used for fallback and on-demand speech.
package voicestyle

import (
	"fmt"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/tone"
)

// Style IDs. The default style is stored as the empty string.
const (
	Default = "default"
	Terse   = "terse"
	Chatty  = "chatty"
	Verbose = "verbose"
	Radio   = "radio"
	Next    = "next"
	Heckler = "heckler"
	Haiku   = "haiku"
	Quiet   = "quiet"
	Morse   = "morse"
	Chime   = "chime"
	Custom  = "prompt"
)

// Renderers.
const (
	RendererTTS   = "tts"
	RendererMorse = "morse"
	RendererChime = "chime"
)

// MaxCustomPromptRunes bounds a user-written style prompt.
const MaxCustomPromptRunes = 2000

// DefaultMaxCuesPerTurn caps how many cues a turn may speak when a style does
// not set MaxCuesPerTurn.
const DefaultMaxCuesPerTurn = 3

// Style is one voice style.
type Style struct {
	ID          string
	Label       string
	Description string

	// Prompt is the "Spoken style" paragraph: length, tone, and what to include.
	Prompt string
	// CueHint is a few words restating the length rule in the per-call reminder.
	CueHint string
	// Editable reports whether the UI lets the user edit Prompt (which turns
	// the selection into the Custom style).
	Editable bool

	Renderer string

	// MaxSentences caps a spoken cue (0 = no sentence cap).
	MaxSentences int
	// MaxRunes caps a spoken cue.
	MaxRunes int
	// VerbatimRunes is the longest plain reply that is spoken exactly as
	// written instead of being summarized (0 = never).
	VerbatimRunes int
	// MaxCuesPerTurn caps how many cues may be spoken in one multi-step turn
	// (0 = DefaultMaxCuesPerTurn).
	MaxCuesPerTurn int

	// ReadAloud speaks the written reply itself, with no <voice> cues and no
	// summarization.
	ReadAloud bool
	// ExplicitOnly speaks only cues the model chose to emit: no verbatim short
	// replies and no fallback summary.
	ExplicitOnly bool
	// FinalOnly restricts cues to the final answer (none on tool kickoffs).
	FinalOnly bool
	// SpeakInterim speaks mid-turn progress commentary (both explicit <voice>
	// cues and short plain-spoken intermediate notes alongside tool_calls)
	// across multi-step tool turns, while keeping raw <think> reasoning silent.
	SpeakInterim bool
}

// EffectiveMaxCuesPerTurn returns s.MaxCuesPerTurn when positive, otherwise
// DefaultMaxCuesPerTurn (3).
func (s Style) EffectiveMaxCuesPerTurn() int {
	if s.MaxCuesPerTurn > 0 {
		return s.MaxCuesPerTurn
	}
	return DefaultMaxCuesPerTurn
}

const defaultPrompt = "Say 1–2 short sentences (10–30 words) in natural, first-person, everyday spoken words, stating only the high-level answer, outcome, or status."

var presets = []Style{
	{
		ID: Default, Label: "Default",
		Description:  "A one or two sentence spoken summary of each reply.",
		Prompt:       defaultPrompt,
		CueHint:      "1–2 short plain-spoken sentences",
		Editable:     true,
		Renderer:     RendererTTS,
		MaxSentences: 2, MaxRunes: 320, VerbatimRunes: 320,
	},
	{
		ID: Terse, Label: "Terse",
		Description:  "One clipped sentence: the outcome and nothing else.",
		Prompt:       "Say one clipped sentence of at most 12 words giving only the outcome. No greetings, no filler, no hedging, and no account of how you got there.",
		CueHint:      "one clipped sentence, 12 words at most",
		Editable:     true,
		Renderer:     RendererTTS,
		MaxSentences: 1, MaxRunes: 120, VerbatimRunes: 120,
	},
	{
		ID: Chatty, Label: "Chatty",
		Description:  "Thinks out loud as it works, plus several conversational sentences on the outcome, why, and what comes next.",
		Prompt:       "Talk like a friendly colleague thinking out loud: 3 to 6 relaxed, conversational, first-person sentences. Give the outcome first, then why it matters or what was interesting about it, then what you would do next. Contractions and a little personality are welcome.",
		CueHint:      "3–6 relaxed conversational sentences",
		Editable:     true,
		Renderer:     RendererTTS,
		MaxSentences: 6, MaxRunes: 900, VerbatimRunes: 320,
		MaxCuesPerTurn: 100,
		SpeakInterim:   true,
	},
	{
		ID: Verbose, Label: "Verbose",
		Description: "Reads the whole written reply aloud as it streams. Code blocks and tables are announced, not read.",
		Renderer:    RendererTTS,
		MaxRunes:    900,
		ReadAloud:   true,
	},
	{
		ID: Radio, Label: "Radio",
		Description:  "Radio-operator brevity, ending in Over or Out.",
		Prompt:       "Speak like a radio operator using brevity procedure: 1 to 3 clipped phrases, outcome first, numbers stated plainly. End with \"Over.\" when you expect the user to respond, or \"Out.\" when the task is finished. Example: Build green. Two tests skipped. Out.",
		CueHint:      "1–3 clipped radio-procedure phrases ending in Over or Out",
		Editable:     true,
		Renderer:     RendererTTS,
		MaxSentences: 4, MaxRunes: 320,
	},
	{
		ID: Next, Label: "Next step",
		Description:  "Skips the recap and says only what you need to do next.",
		Prompt:       "Skip the recap entirely. Say only the single next thing the user needs to do or decide, as one direct sentence in plain spoken words. If nothing is needed from them, say exactly that in a few words, such as: Nothing needed from you.",
		CueHint:      "one sentence naming only the user's next step",
		Editable:     true,
		Renderer:     RendererTTS,
		MaxSentences: 2, MaxRunes: 240, VerbatimRunes: 320,
	},
	{
		ID: Heckler, Label: "Heckler",
		Description:  "Reports the outcome as a heckler in the back row would: sarcastic, but accurate.",
		Prompt:       "Deliver the outcome like a heckler in the back row: 1 to 3 short, dry, sarcastic jabs at the task, the code, or the situation. Playful, never cruel or crude, and never aimed at who the user is. The real outcome must still be unmistakable and every fact must be true.",
		CueHint:      "1–3 short sarcastic heckles that still state the true outcome",
		Editable:     true,
		Renderer:     RendererTTS,
		MaxSentences: 3, MaxRunes: 320,
	},
	{
		ID: Haiku, Label: "Haiku",
		Description: "The outcome as a haiku.",
		Prompt:      "Say the outcome as one haiku: three short phrases of five, seven, and five syllables. End each phrase with a period so it is spoken with a pause. Nothing before or after the haiku.",
		CueHint:     "one haiku: three phrases of 5, 7, and 5 syllables, each ending in a period",
		Editable:    true,
		Renderer:    RendererTTS,
		MaxRunes:    160,
	},
	{
		ID: Quiet, Label: "Quiet",
		Description:  "Silent unless the bot needs you: a question, a failure, or a warning.",
		Prompt:       "When you do speak, say 1–2 short plain sentences naming exactly what you need from the user or what went wrong.",
		CueHint:      "1–2 short plain sentences",
		Renderer:     RendererTTS,
		MaxSentences: 2, MaxRunes: 320,
		ExplicitOnly: true,
	},
	{
		ID: Morse, Label: "Morse",
		Description: "No speech: a few telegraphic words keyed as Morse code (20 WPM characters, Farnsworth-spaced to 15 WPM).",
		Prompt:      "This is keyed as Morse code at about 15 words per minute, so every word costs several seconds. Write 2 to 8 uppercase telegraphic words with no punctuation, outcome only. Common abbreviations are fine (OK, ERR, MSG, CFM, PSE). Example: BUILD OK 2 TESTS SKIPPED",
		CueHint:     "2–8 uppercase telegraphic words, no punctuation",
		Renderer:    RendererMorse,
		MaxRunes:    60,
	},
	{
		ID: Chime, Label: "Chime",
		Description: "No words: a short tone for success, failure, or a question.",
		Prompt:      "Write exactly one word: OK when the task succeeded or the reply is routine, FAIL when something failed or is blocked, ASK when you need the user's answer or decision.",
		CueHint:     "exactly one word: OK, FAIL, or ASK",
		Renderer:    RendererChime,
		MaxRunes:    16,
		FinalOnly:   true,
	},
	{
		ID: Custom, Label: "Custom prompt",
		Description:   "Write your own spoken-style rules.",
		CueHint:       "following the Spoken style rule in your system prompt",
		Editable:      true,
		Renderer:      RendererTTS,
		MaxRunes:      900,
		VerbatimRunes: 320,
	},
}

// Presets returns every selectable style in display order.
func Presets() []Style {
	return append([]Style(nil), presets...)
}

// Normalize maps a requested style ID to its stored form ("" for the default
// style). It reports false for an unknown ID.
func Normalize(id string) (string, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" || id == Default {
		return "", true
	}
	for _, p := range presets {
		if p.ID == id {
			return id, true
		}
	}
	return "", false
}

// NormalizePrompt trims and bounds a custom style prompt.
func NormalizePrompt(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if r := []rune(prompt); len(r) > MaxCustomPromptRunes {
		prompt = strings.TrimSpace(string(r[:MaxCustomPromptRunes]))
	}
	return prompt
}

// Resolve returns the effective style for a stored style ID and custom prompt.
// Unknown IDs resolve to the default style. customPrompt applies only to the
// Custom style; when it is blank the default wording is used.
func Resolve(id, customPrompt string) Style {
	id, _ = Normalize(id)
	if id == "" {
		id = Default
	}
	for _, p := range presets {
		if p.ID != id {
			continue
		}
		if p.ID == Custom {
			p.Prompt = NormalizePrompt(customPrompt)
			if p.Prompt == "" {
				p.Prompt = defaultPrompt
			}
		}
		return p
	}
	return presets[0]
}

// Voice returns the voice name cues are emitted under: the reserved tone voice
// for Morse and chime styles, otherwise botVoice unchanged.
func (s Style) Voice(botVoice string) string {
	switch s.Renderer {
	case RendererMorse:
		return tone.VoiceMorse
	case RendererChime:
		return tone.VoiceChime
	}
	return botVoice
}

// Finalize applies the renderer's own normalization to cleaned spoken text:
// Morse is reduced to keyable characters within budget and a chime to its kind.
func (s Style) Finalize(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	switch s.Renderer {
	case RendererMorse:
		return capWords(tone.SanitizeMorse(text), s.MaxRunes)
	case RendererChime:
		return tone.ClassifyChime(text)
	}
	return text
}

func capWords(s string, max int) string {
	r := []rune(s)
	if max <= 0 || len(r) <= max {
		return s
	}
	cut := string(r[:max])
	if i := strings.LastIndex(cut, " "); i > 0 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut)
}

func (s Style) medium() string {
	switch s.Renderer {
	case RendererMorse:
		return "keyed aloud as Morse code"
	case RendererChime:
		return "played as a status chime"
	}
	return "spoken aloud"
}

const (
	bulletConsistency = "- Strict consistency: whenever you use <voice>...</voice>, it MUST summarize or match the EXACT same answer, facts, joke, or outcome that you write outside <voice>...</voice>. NEVER tell a different joke, give a different example, or invent different content inside <voice> vs the written reply.\n"
	bulletOneTag      = "- NEVER add a second or closing <voice>...</voice> tag in the same message. One <voice> tag per message is the strict maximum.\n"
)

func (s Style) verbatimExamples() string {
	if s.VerbatimRunes >= 320 {
		return "such as a joke, riddle, greeting, haiku, or brief 1–2 sentence direct answer"
	}
	return fmt.Sprintf("a single brief sentence of at most %d characters", s.VerbatimRunes)
}

// SystemPromptSection returns the "Live Spoken Voice Cues" section appended to
// a bot's built-in system prompt, or "" for styles that use no <voice> cues.
func (s Style) SystemPromptSection() string {
	if s.ReadAloud {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n## Live Spoken Voice Cues (<voice>)\n\n")
	fmt.Fprintf(&b, "The user has live voice output enabled (voice style: %s). Anything inside <voice>...</voice> is stripped from the chat bubble and %s immediately as it streams, while everything outside <voice>...</voice> renders normally as full Markdown.\n\n", s.Label, s.medium())

	switch {
	case s.ExplicitOnly:
		b.WriteString("- Stay silent by default: routine answers, greetings, progress updates, tool kickoffs, and successful outcomes get NO <voice> tag at all.\n")
		b.WriteString("- Use ONE <voice>...</voice> tag at the very beginning of your message (right after <think>) ONLY when you need the user's attention: you are asking them a question or need a decision, something failed or is blocked, or you are warning them about a risk.\n")
		b.WriteString(bulletConsistency)
		b.WriteString(bulletOneTag)
	case s.FinalOnly:
		b.WriteString("- Every final reply: open at the very beginning of your message (right after <think>) with ONE <voice>...</voice> tag.\n")
		b.WriteString("- While you are still making tool calls, omit <voice> entirely.\n")
		b.WriteString(bulletOneTag)
	case s.VerbatimRunes > 0:
		fmt.Fprintf(&b, "- Short plain-spoken replies (%s, with no Markdown formatting, code, tables, lists, URLs, or file paths): OMIT <voice> completely and write the reply once as plain text — it will be spoken aloud verbatim automatically. Never write one version in <voice> and a different version in the chat body.\n", s.verbatimExamples())
		b.WriteString("- Longer or formatted replies (and multi-step tool kickoffs): open at the very beginning of your message (right after <think>) with ONE <voice>...</voice> tag stating the high-level answer/takeaway — or, when starting a multi-step tool investigation, one brief sentence saying what you are checking.\n")
		b.WriteString(bulletConsistency)
		b.WriteString(bulletOneTag)
		if s.SpeakInterim {
			b.WriteString("- Multi-step tool turns (thinking out loud): as you work through multi-step tool calls, you may speak brief intermediate progress or thinking-out-loud updates whenever you start a new step, find something interesting, or change approach — either via ONE <voice>...</voice> tag or by writing a short plain-spoken intermediate note alongside your tool call (spoken aloud automatically). Keep raw <think> internal monologue strictly silent, and do not narrate trivial or repetitive steps. Once all tool calls finish, deliver your conversational wrap-up (either a short plain-spoken reply without <voice>, or ONE <voice>...</voice> tag opening a longer/formatted final answer) covering the outcome without repeating earlier updates.\n")
		} else {
			b.WriteString("- Multi-step tool turns: during intermediate tool-call iterations in the same turn, omit <voice> unless an unexpected finding changes direction. Once all tool calls finish and you write your final answer, either write a short plain-spoken reply directly without <voice> (spoken verbatim), or open a longer/formatted final message with ONE <voice>...</voice> tag reporting the new outcome (not repeating what you said before running the tools).\n")
		}
	default:
		b.WriteString("- Every reply (and every multi-step tool kickoff): open at the very beginning of your message (right after <think>) with ONE <voice>...</voice> tag stating the high-level answer/takeaway — or, when starting a multi-step tool investigation, saying what you are checking.\n")
		b.WriteString(bulletConsistency)
		b.WriteString(bulletOneTag)
		if s.SpeakInterim {
			b.WriteString("- Multi-step tool turns (thinking out loud): as you work through multi-step tool calls, you may speak brief intermediate progress or thinking-out-loud updates whenever you start a new step, find something interesting, or change approach via ONE <voice>...</voice> tag. Keep raw <think> internal monologue strictly silent, and do not narrate trivial or repetitive steps. Once all tool calls finish, open your final answer with ONE <voice>...</voice> tag reporting the new outcome without repeating earlier updates.\n")
		} else {
			b.WriteString("- Multi-step tool turns: during intermediate tool-call iterations in the same turn, omit <voice> unless an unexpected finding changes direction. Once all tool calls finish, open your final answer with ONE <voice>...</voice> tag reporting the new outcome (not repeating what you said before running the tools).\n")
		}
	}

	fmt.Fprintf(&b, "- Spoken style inside <voice>...</voice>: %s\n", strings.TrimSpace(s.Prompt))
	b.WriteString("- Format inside <voice>...</voice>: plain words only — NO Markdown, NO lists, NO code, NO backticks, NO file paths, NO URLs, NO tables, and NO commit hashes. Always still write the complete answer outside <voice>...</voice> whenever you use <voice>.")
	if s.Renderer == RendererTTS {
		b.WriteString(" Write CLI tool names and domain names naturally as-is (for example doctl or d.rymcg.tech, without https:// or backticks) rather than spelling them out phonetically yourself — the TTS engine applies the user's pronunciation guide automatically.")
	}
	return b.String()
}

// TailReminder returns the short reminder appended to the last non-assistant
// prompt message before each LLM call, or "" for styles without <voice> cues.
func (s Style) TailReminder(iter int, toolKickoffSpoken bool) string {
	switch {
	case s.ReadAloud:
		return ""
	case s.ExplicitOnly:
		return fmt.Sprintf("\n\n[Live voice active (quiet style): add NO <voice> tag unless you need the user's attention — a question, a decision, a failure, or a warning. Only then open with ONE <voice>...</voice> tag (%s) matching the exact content written outside <voice>.]", s.CueHint)
	case s.FinalOnly:
		return fmt.Sprintf("\n\n[Live voice active (%s style): omit <voice> while making tool calls; open your final answer with ONE <voice>...</voice> tag containing %s. Never add a second <voice> tag.]", strings.ToLower(s.Label), s.CueHint)
	case s.VerbatimRunes > 0:
		if iter > 0 && toolKickoffSpoken {
			if s.SpeakInterim {
				return fmt.Sprintf("\n\n[Live voice active (chatty style): brief spoken progress updates on meaningful intermediate steps are welcome — write a short plain-spoken note alongside your tool call (spoken verbatim) or open with ONE <voice>...</voice> tag — without narrating trivial steps or repeating what was already said (raw <think> stays silent). When giving your final conversational wrap-up, write a short plain-spoken reply without <voice> or open a longer/formatted reply with ONE <voice>...</voice> tag (%s) matching the exact outcome written outside <voice>. Never add a second <voice> tag.]", s.CueHint)
			}
			return fmt.Sprintf("\n\n[Live voice active: omit <voice> if continuing routine tool calls; when giving your final answer, either write a short plain-spoken reply directly without <voice> (spoken verbatim) or open a longer/formatted reply with ONE <voice>...</voice> tag (%s) matching the exact same outcome written outside <voice>. Never add a second closing <voice> tag.]", s.CueHint)
		}
		if s.SpeakInterim {
			return fmt.Sprintf("\n\n[Live voice active (chatty style): for a short plain-spoken reply or brief intermediate tool-step note (%s, with no code/tables/lists), omit <voice> and write it once so it is spoken verbatim. For a longer/formatted reply, tool kickoff, or expressive mid-turn update, open with ONE <voice>...</voice> tag (%s for final wrap-ups, or 1–2 brief sentences for tool steps) matching the EXACT same content written outside <voice> — raw <think> stays silent, and never add a second <voice> tag.]", s.verbatimExamples(), s.CueHint)
		}
		return fmt.Sprintf("\n\n[Live voice active: for a short plain-spoken reply (%s, with no code/tables/lists), omit <voice> and write the reply once so it is spoken verbatim. For a longer/formatted reply or tool kickoff, open with ONE <voice>...</voice> tag (%s) matching the EXACT same content written outside <voice> — never tell a different joke or give different content in <voice> vs the chat reply, and never add a second <voice> tag.]", s.verbatimExamples(), s.CueHint)
	default:
		if iter > 0 && toolKickoffSpoken {
			if s.SpeakInterim {
				return fmt.Sprintf("\n\n[Live voice active: brief spoken progress updates on meaningful intermediate steps are welcome via ONE <voice>...</voice> tag without repeating what was already said (raw <think> stays silent); open your final answer with ONE <voice>...</voice> tag (%s) matching the exact same outcome written outside <voice>. Never add a second <voice> tag.]", s.CueHint)
			}
			return fmt.Sprintf("\n\n[Live voice active: omit <voice> if continuing routine tool calls; open your final answer with ONE <voice>...</voice> tag (%s) matching the exact same outcome written outside <voice>. Never add a second closing <voice> tag.]", s.CueHint)
		}
		return fmt.Sprintf("\n\n[Live voice active: open your reply or tool kickoff with ONE <voice>...</voice> tag (%s) matching the EXACT same content written outside <voice>, and never add a second <voice> tag.]", s.CueHint)
	}
}

// SummarizerSystemPrompt returns the system prompt for the LLM pass that turns
// a finished written reply into spoken text (fallback and on-demand speech).
func (s Style) SummarizerSystemPrompt() string {
	style := strings.TrimSpace(s.Prompt)
	if style == "" {
		style = defaultPrompt
	}
	return "You write the voice summary of an AI assistant's chat reply; your output is " + s.medium() + ". Spoken style: " + style + " Stay strictly faithful to the reply's exact content—never invent different facts, examples, or jokes. Plain words only: NO markdown, NO bullet points, NO code, NO file paths, NO URLs, NO tables, NO commit hashes, and NO surrounding quotes. Output only the words themselves."
}
