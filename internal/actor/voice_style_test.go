package actor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// styleTurn runs one streamed turn for a fresh TTS-enabled bot in the given
// voice style and returns the tts_speak payloads emitted during it.
func styleTurn(t *testing.T, name, style, stylePrompt, reply, wantInChat string) (*testEnv, model.Bot, []model.TTSSpeakPayload) {
	t.Helper()
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-"+name, name)
	bot := env.addBot("bot-"+name, pod.ID, name)
	env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
	bot.TTSEnabled = true
	bot.TTSVoice = "Harper"
	bot.TTSStyle = style
	bot.TTSStylePrompt = stylePrompt
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}
	env.llm.deltas = []model.StreamDelta{{ContentDelta: reply}}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}
	ch, unsub := env.hub.Subscribe()
	defer unsub()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "go"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	var spoken []model.TTSSpeakPayload
	for _, ev := range collectTurnEvents(t, ch, wantInChat) {
		if ev.Type == "tts_speak" {
			spoken = append(spoken, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	return env, bot, spoken
}

func systemPromptOf(t *testing.T, env *testEnv, bot model.Bot) string {
	t.Helper()
	reqs := env.llm.requestsFor(bot.Model)
	if len(reqs) == 0 || len(reqs[0].Messages) == 0 {
		t.Fatal("no LLM request recorded")
	}
	return reqs[0].Messages[0].Content
}

func TestVoiceStyleMorse(t *testing.T) {
	env, bot, spoken := styleTurn(t, "morse", "morse", "",
		"<voice>Build ok, 2 tests skipped.</voice>\n\n# Summary\n\nBody text here.", "Body text here.")
	if len(spoken) != 1 || spoken[0].Text != "BUILD OK 2 TESTS SKIPPED" || spoken[0].Voice != "morse" {
		t.Fatalf("morse cue = %+v", spoken)
	}
	if sys := systemPromptOf(t, env, bot); !strings.Contains(sys, "keyed aloud as Morse code") {
		t.Fatal("system prompt does not describe the Morse style")
	}
}

func TestVoiceStyleChimeHoldsUntilFinalAnswer(t *testing.T) {
	_, _, spoken := styleTurn(t, "chime", "chime", "",
		"<voice>FAIL</voice>\n\n# Result\n\nThe build broke here.", "The build broke here.")
	if len(spoken) != 1 || spoken[0].Text != "FAIL" || spoken[0].Voice != "chime" {
		t.Fatalf("chime cue = %+v", spoken)
	}
}

func TestVoiceStyleChattyKeepsLongCue(t *testing.T) {
	cue := "So the build is green now. It turned out the cache was stale. I cleared it and reran everything. Two tests are still skipped on purpose. Next I'd look at the flaky one."
	_, _, spoken := styleTurn(t, "chatty", "chatty", "",
		"<voice>"+cue+"</voice>\n\n# Summary\n\nBody text here.", "Body text here.")
	if len(spoken) != 1 || spoken[0].Text != cue {
		t.Fatalf("chatty cue was truncated: %+v", spoken)
	}
}

func TestVoiceStyleTerseCapsToOneSentence(t *testing.T) {
	_, _, spoken := styleTurn(t, "terse", "terse", "",
		"<voice>Build green. Also here is a second sentence.</voice>\n\n# Summary\n\nBody text here.", "Body text here.")
	if len(spoken) != 1 || spoken[0].Text != "Build green." {
		t.Fatalf("terse cue = %+v", spoken)
	}
}

func TestVoiceStyleCustomPromptReachesTheModel(t *testing.T) {
	env, bot, _ := styleTurn(t, "custom", "prompt", "Speak like a pirate.",
		"<voice>Arr, done.</voice>\n\n# Summary\n\nBody text here.", "Body text here.")
	if sys := systemPromptOf(t, env, bot); !strings.Contains(sys, "Spoken style inside <voice>...</voice>: Speak like a pirate.") {
		t.Fatal("custom style prompt missing from the system prompt")
	}
}

func TestVoiceStyleVerboseReadsReplyAloud(t *testing.T) {
	env, bot, spoken := styleTurn(t, "verbose", "verbose", "",
		"# Result\n\nThe build passed.\n\n```sh\nmake test\n```\n\nAll done.", "All done.")
	var texts []string
	for _, s := range spoken {
		if s.Phase != "read" || s.Voice != "Harper" {
			t.Fatalf("unexpected cue %+v", s)
		}
		texts = append(texts, s.Text)
	}
	if got, want := strings.Join(texts, " "), "Result. The build passed. Code block. All done."; got != want {
		t.Fatalf("read aloud %q, want %q", got, want)
	}
	if sys := systemPromptOf(t, env, bot); strings.Contains(sys, "<voice>") {
		t.Fatal("verbose style must not teach <voice> cues")
	}
	// No summarizer pass: the only LLM request is the turn itself.
	time.Sleep(150 * time.Millisecond)
	if n := len(env.llm.requestsFor(bot.Model)); n != 1 {
		t.Fatalf("verbose style made %d LLM requests, want 1", n)
	}
}

func TestVoiceStyleQuietStaysSilent(t *testing.T) {
	env, bot, spoken := styleTurn(t, "quiet", "quiet", "",
		"Here is the plain text answer.", "plain text answer")
	// Neither the verbatim short-reply path nor the fallback summary may speak.
	time.Sleep(200 * time.Millisecond)
	evs, _ := env.store.ListSpeechEvents(context.Background(), bot.ID, 0, 100)
	if len(spoken) != 0 || len(evs) != 0 {
		t.Fatalf("quiet style spoke: live=%+v persisted=%+v", spoken, evs)
	}
}

func TestVoiceStyleQuietSpeaksWhenAsked(t *testing.T) {
	_, _, spoken := styleTurn(t, "quiet2", "quiet", "",
		"<voice>I need the deploy key before I can continue.</voice>\n\nPlease paste the deploy key.", "paste the deploy key")
	if len(spoken) != 1 || spoken[0].Text != "I need the deploy key before I can continue." {
		t.Fatalf("quiet attention cue = %+v", spoken)
	}
}

func TestVoiceStyleHaikuKeepsAllThreeLines(t *testing.T) {
	haiku := "Tests pass, build is green. Two were skipped along the way. Nothing left to do."
	_, _, spoken := styleTurn(t, "haiku", "haiku", "",
		"<voice>Tests pass, build is green.\nTwo were skipped along the way.\nNothing left to do.</voice>\n\n# Summary\n\nBody text here.", "Body text here.")
	if len(spoken) != 1 || spoken[0].Text != haiku {
		t.Fatalf("haiku cue = %+v", spoken)
	}
}
