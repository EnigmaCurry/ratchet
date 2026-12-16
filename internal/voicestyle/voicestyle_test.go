package voicestyle

import (
	"strings"
	"testing"
)

func TestNormalizeAndResolve(t *testing.T) {
	for in, want := range map[string]string{"": "", "default": "", " Terse ": "terse", "morse": "morse", "prompt": "prompt"} {
		got, ok := Normalize(in)
		if !ok || got != want {
			t.Errorf("Normalize(%q) = %q, %v; want %q, true", in, got, ok, want)
		}
	}
	if _, ok := Normalize("shouty"); ok {
		t.Error("Normalize accepted an unknown style")
	}
	if s := Resolve("shouty", ""); s.ID != Default {
		t.Errorf("unknown style resolved to %q, want default", s.ID)
	}
	if s := Resolve(Custom, "  Speak like a pirate.  "); s.Prompt != "Speak like a pirate." {
		t.Errorf("custom prompt = %q", s.Prompt)
	}
	if s := Resolve(Custom, ""); s.Prompt != Resolve(Default, "").Prompt {
		t.Error("blank custom prompt should fall back to the default wording")
	}
	// A stored custom prompt never leaks into a preset.
	if s := Resolve(Terse, "Speak like a pirate."); strings.Contains(s.Prompt, "pirate") {
		t.Error("preset picked up the custom prompt")
	}
}

func TestDefaultStyleKeepsOriginalBudget(t *testing.T) {
	s := Resolve("", "")
	if s.MaxSentences != 2 || s.MaxRunes != 320 || s.VerbatimRunes != 320 || s.Renderer != RendererTTS {
		t.Fatalf("default budget changed: %+v", s)
	}
}

func TestPromptsCarryTheStyle(t *testing.T) {
	for _, s := range Presets() {
		s = Resolve(s.ID, "Speak like a pirate.")
		section := s.SystemPromptSection()
		if s.ReadAloud {
			if section != "" || s.TailReminder(0, false) != "" {
				t.Errorf("%s: read-aloud style must not teach <voice> cues", s.ID)
			}
			continue
		}
		if !strings.Contains(section, s.Prompt) {
			t.Errorf("%s: system prompt section is missing the style prompt", s.ID)
		}
		if !strings.Contains(section, "One <voice> tag per message is the strict maximum") {
			t.Errorf("%s: system prompt section lost the one-tag rule", s.ID)
		}
		if !strings.Contains(s.SummarizerSystemPrompt(), s.Prompt) {
			t.Errorf("%s: summarizer prompt is missing the style prompt", s.ID)
		}
		for _, r := range []string{s.TailReminder(0, false), s.TailReminder(2, true)} {
			if !strings.Contains(r, s.CueHint) {
				t.Errorf("%s: reminder is missing the cue hint: %q", s.ID, r)
			}
		}
	}
	if !strings.Contains(Resolve(Quiet, "").SystemPromptSection(), "Stay silent by default") {
		t.Error("quiet style must tell the model to stay silent by default")
	}
}

func TestChattySpeakInterimAndMaxCuesPerTurn(t *testing.T) {
	if got := (Style{}).EffectiveMaxCuesPerTurn(); DefaultMaxCuesPerTurn != 3 || got != DefaultMaxCuesPerTurn {
		t.Fatalf("zero-value EffectiveMaxCuesPerTurn() = %d (default=%d), want 3", got, DefaultMaxCuesPerTurn)
	}
	if got := (Style{MaxCuesPerTurn: -2}).EffectiveMaxCuesPerTurn(); got != 3 {
		t.Fatalf("negative MaxCuesPerTurn EffectiveMaxCuesPerTurn() = %d, want 3", got)
	}
	if got := (Style{MaxCuesPerTurn: 7}).EffectiveMaxCuesPerTurn(); got != 7 {
		t.Fatalf("explicit MaxCuesPerTurn EffectiveMaxCuesPerTurn() = %d, want 7", got)
	}

	for _, preset := range Presets() {
		s := Resolve(preset.ID, "Custom prompt words.")
		if s.ID == Chatty {
			if !s.SpeakInterim {
				t.Fatalf("Chatty SpeakInterim = false, want true")
			}
			if s.MaxCuesPerTurn != 100 || s.EffectiveMaxCuesPerTurn() != 100 {
				t.Fatalf("Chatty EffectiveMaxCuesPerTurn() = %d (MaxCuesPerTurn=%d), want 100", s.EffectiveMaxCuesPerTurn(), s.MaxCuesPerTurn)
			}
			if !strings.Contains(strings.ToLower(s.Description), "out loud") {
				t.Errorf("Chatty Description should mention thinking out loud: %q", s.Description)
			}
			sys := s.SystemPromptSection()
			for _, want := range []string{"thinking out loud", "intermediate progress", "<think>", "trivial or repetitive"} {
				if !strings.Contains(sys, want) {
					t.Errorf("Chatty SystemPromptSection() missing %q:\n%s", want, sys)
				}
			}
			if strings.Contains(sys, "omit <voice> unless an unexpected finding changes direction") {
				t.Errorf("Chatty SystemPromptSection() still suppresses mid-turn speech:\n%s", sys)
			}
			rem := s.TailReminder(1, true)
			for _, want := range []string{"intermediate steps are welcome", "raw <think> stays silent", s.CueHint} {
				if !strings.Contains(rem, want) {
					t.Errorf("Chatty TailReminder(1, true) missing %q:\n%s", want, rem)
				}
			}
			if strings.Contains(rem, "omit <voice> if continuing routine tool calls") {
				t.Errorf("Chatty TailReminder(1, true) must not tell bot to omit mid-turn speech:\n%s", rem)
			}
			continue
		}

		// Every non-Chatty preset (including Default and Custom) must stay
		// SpeakInterim: false and EffectiveMaxCuesPerTurn() == 3.
		if s.SpeakInterim {
			t.Errorf("%s: SpeakInterim = true, want false", s.ID)
		}
		if got := s.EffectiveMaxCuesPerTurn(); got != 3 {
			t.Errorf("%s: EffectiveMaxCuesPerTurn() = %d, want 3", s.ID, got)
		}
		if !s.ReadAloud && !s.ExplicitOnly && !s.FinalOnly {
			if !strings.Contains(s.SystemPromptSection(), "omit <voice> unless an unexpected finding changes direction") {
				t.Errorf("%s: SystemPromptSection() changed unexpectedly", s.ID)
			}
			if !strings.Contains(s.TailReminder(1, true), "omit <voice> if continuing routine tool calls") {
				t.Errorf("%s: TailReminder(1, true) changed unexpectedly: %q", s.ID, s.TailReminder(1, true))
			}
		}
	}
}

func TestFinalizeAndVoice(t *testing.T) {
	morse := Resolve(Morse, "")
	if got := morse.Finalize("Build ok, 2 tests skipped."); got != "BUILD OK 2 TESTS SKIPPED" {
		t.Errorf("morse Finalize = %q", got)
	}
	long := morse.Finalize(strings.Repeat("word ", 40))
	if len(long) > morse.MaxRunes || strings.HasSuffix(long, " ") || !strings.HasSuffix(long, "WORD") {
		t.Errorf("morse Finalize did not cap on a word boundary: %q", long)
	}
	if got := morse.Voice("Harper"); got != "morse" {
		t.Errorf("morse Voice = %q", got)
	}
	chime := Resolve(Chime, "")
	if got := chime.Finalize("the build failed"); got != "FAIL" {
		t.Errorf("chime Finalize = %q", got)
	}
	if got := chime.Finalize("  "); got != "" {
		t.Errorf("chime Finalize of blank = %q, want empty", got)
	}
	if got := Resolve(Chatty, "").Voice("Harper"); got != "Harper" {
		t.Errorf("tts Voice = %q", got)
	}
}

func TestReadAloudChunks(t *testing.T) {
	md := "# Result\n\nThe build **passed** on `main`. See [the log](https://ci.example/1).\n\n" +
		"```go\nfmt.Println(\"never spoken\")\n```\n\n" +
		"| a | b |\n|---|---|\n| 1 | 2 |\n\n" +
		"- first item\n- second item\n\n> Done!"
	got := strings.Join(ReadAloudChunks(md), " ")
	want := "Result. The build passed on main. See the log. Code block. Table. first item. second item. Done!"
	if got != want {
		t.Fatalf("read-aloud text:\n got %q\nwant %q", got, want)
	}
}

func TestReadAloudStreamsFirstParagraphImmediately(t *testing.T) {
	var chunks []string
	c := NewReadAloudChunker(func(s string) { chunks = append(chunks, s) })
	for _, part := range []string{"First para", "graph.\n", "\nSecond one", " is short.\n\nThird.\n"} {
		c.Write(part)
	}
	if len(chunks) != 1 || chunks[0] != "First paragraph." {
		t.Fatalf("before flush: %q", chunks)
	}
	c.Flush()
	if len(chunks) != 2 || chunks[1] != "Second one is short. Third." {
		t.Fatalf("after flush: %q", chunks)
	}
}

func TestReadAloudSplitsAndCaps(t *testing.T) {
	sentence := "This sentence is exactly forty runes long. "
	chunks := ReadAloudChunks(strings.Repeat(sentence, 300))
	if chunks[len(chunks)-1] != readAloudTruncatedNotice {
		t.Fatalf("long reply was not capped: last chunk %q", chunks[len(chunks)-1])
	}
	total := 0
	for _, ch := range chunks[:len(chunks)-1] {
		n := len([]rune(ch))
		if n > readAloudChunkRunes {
			t.Fatalf("chunk of %d runes exceeds %d", n, readAloudChunkRunes)
		}
		if !strings.HasSuffix(ch, ".") {
			t.Fatalf("chunk does not end on a sentence: %q", ch)
		}
		total += n
	}
	if total > readAloudMaxRunes {
		t.Fatalf("spoke %d runes, cap is %d", total, readAloudMaxRunes)
	}
}
