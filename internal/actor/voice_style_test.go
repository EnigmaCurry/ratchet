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

func TestVoiceStyleChattyMultiStepPlainInterimCaramelAndPhonon(t *testing.T) {
	cases := []struct {
		name            string
		ttsBaseURL      string
		caramelBaseURL  string
		botVoice        string
		wantVoice       string
		wantInterimTone string
	}{
		{
			name:            "caramel_defaults_to_thinking_tone",
			ttsBaseURL:      "http://phonon:8880/v1",
			caramelBaseURL:  "http://10.13.17.12:63983",
			botVoice:        "caramel-2-female",
			wantVoice:       "caramel-2-female",
			wantInterimTone: "thinking",
		},
		{
			name:            "phonon_leaves_tone_empty",
			ttsBaseURL:      "http://phonon:8880/v1",
			caramelBaseURL:  "",
			botVoice:        "Harper",
			wantVoice:       "Harper",
			wantInterimTone: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env, ctx := newTestEnv(t)
			pod := env.addPod("pod-chatty-"+tc.name, "chatty-"+strings.ReplaceAll(tc.name, "_", "-"))
			bot := env.addBot("bot-chatty-"+tc.name, pod.ID, "chatty")
			env.engine.deps.Cfg.TTSBaseURL = tc.ttsBaseURL
			env.engine.deps.Cfg.CaramelBaseURL = tc.caramelBaseURL
			bot.TTSEnabled = true
			bot.TTSVoice = tc.botVoice
			bot.TTSStyle = "chatty"
			if _, err := env.store.UpdateBot(ctx, bot); err != nil {
				t.Fatalf("UpdateBot: %v", err)
			}

			step1 := "Let me check the HTTP gateway logs first."
			step2 := "Aha, the TLS renewal timer was disabled in systemd."
			step3 := "Restarting the certificate timer and probing the endpoint now."
			finalReply := "Everything is healthy again! Re-enabling the renewal unit rotated the expired certificate and HTTPS probes are passing."

			env.llm.deltas = nil
			env.llm.byModel[bot.Model] = []model.ChatResponse{
				{
					Content:   step1,
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"journalctl -u gateway"}`)},
				},
				{
					Content:   step2,
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"systemctl status certbot.timer"}`)},
				},
				{
					Content:   step3,
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"systemctl enable --now certbot.timer"}`)},
				},
				{
					Content: finalReply,
				},
			}

			ch, unsub := env.hub.Subscribe()
			if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "fix gateway"); err != nil {
				t.Fatalf("SendUserMessage: %v", err)
			}
			events := collectTurnEvents(t, ch, "HTTPS probes are passing")
			fb, _ := waitForTTSSpeakPhase(t, ch, "fallback")
			unsub()

			var interim []model.TTSSpeakPayload
			for _, ev := range events {
				if ev.Type == "tts_speak" {
					p := ev.Payload.(model.TTSSpeakPayload)
					if p.Phase != "fallback" {
						interim = append(interim, p)
					}
				}
			}
			wantInterim := []string{step1, step2, step3}
			if len(interim) != len(wantInterim) {
				t.Fatalf("expected %d interim tts_speak cues, got %d: %+v", len(wantInterim), len(interim), interim)
			}
			for i, want := range wantInterim {
				if interim[i].Text != want || interim[i].Phase != "interim" || interim[i].Tone != tc.wantInterimTone || interim[i].Voice != tc.wantVoice {
					t.Fatalf("interim[%d] = %+v, want text=%q phase=interim tone=%q voice=%q", i, interim[i], want, tc.wantInterimTone, tc.wantVoice)
				}
			}
			if fb.Text != finalReply || fb.Voice != tc.wantVoice || fb.Phase != "fallback" {
				t.Fatalf("final fallback = %+v, want %q", fb, finalReply)
			}

			persisted, err := env.store.ListSpeechEvents(ctx, bot.ID, 0, 20)
			if err != nil || len(persisted) != 4 {
				t.Fatalf("persisted speech events = %d (%+v), err=%v; want 4", len(persisted), persisted, err)
			}

			// Verify iteration 1's tail reminder encouraged interim updates rather than silencing.
			reqs := env.llm.requestsFor(bot.Model)
			if len(reqs) < 2 {
				t.Fatalf("expected >=2 LLM requests, got %d", len(reqs))
			}
			iter1Tail := reqs[1].Messages[len(reqs[1].Messages)-1].Content
			if !strings.Contains(iter1Tail, "intermediate steps are welcome") || strings.Contains(iter1Tail, "omit <voice> if continuing routine tool calls") {
				t.Fatalf("iter 1 tail reminder did not encourage Chatty interim updates:\n%s", iter1Tail)
			}
		})
	}
}

func TestVoiceStyleChattyExplicitMidTurnTonesDedupCodeAndReasoningSilence(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-chatty-tones", "chatty-tones")
	bot := env.addBot("bot-chatty-tones", pod.ID, "chatty-tones")
	env.engine.deps.Cfg.TTSBaseURL = ""
	env.engine.deps.Cfg.CaramelBaseURL = "http://10.13.17.12:63983"
	bot.TTSEnabled = true
	bot.TTSVoice = "caramel-2-female"
	bot.TTSStyle = "chatty"
	if _, err := env.store.UpdateBot(ctx, bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}

	// Single multi-step turn exercising:
	//  - Step 0: ReasoningContent (<think>) ONLY + empty Content -> silent!
	//  - Step 1: Fenced code block ONLY in Content -> silent (not read as gibberish)!
	//  - Step 2: Explicit <voice tone="excited"> mid-turn cue -> preserves "excited" tone!
	//  - Step 3: Duplicate plain intermediate commentary -> deduplicated cleanly!
	//  - Step 4: Distinct plain intermediate commentary -> spoken with default "thinking" tone!
	//  - Step 5: Final reply with <voice tone="happy"> -> spoken with "happy" tone!
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{
			ReasoningContent: "Secret <think> reasoning about lock contention that must never be spoken aloud.",
			Content:          "",
			ToolCalls:        []model.ToolCall{toolCall("bash", `{"command":"ls"}`)},
		},
		{
			Content:   "```go\nfunc badGibberish() { panic(42) }\n```",
			ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"go vet ./..."}`)},
		},
		{
			Content:   `<voice tone="excited">Eureka! Found the deadlock inside the worker pool!</voice>` + "\n\nPatching worker pool lock order.",
			ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"git diff"}`)},
		},
		{
			Content:   "Eureka! Found the deadlock inside the worker pool!",
			ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"go test ./..."}`)},
		},
		{
			Content:   "Running the race detector across the actor package now.",
			ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"go test -race ./internal/actor/..."}`)},
		},
		{
			Content: `<voice tone="happy">All race tests passed cleanly and the deadlock is gone.</voice>` + "\n\n# Fixed\n\nWorker pool lock order is now consistent.",
		},
	}

	ch, unsub := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "debug deadlock"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	events := collectTurnEvents(t, ch, "Worker pool lock order is now consistent.")
	unsub()

	var spoken []model.TTSSpeakPayload
	for _, ev := range events {
		if ev.Type == "tts_speak" {
			spoken = append(spoken, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken) != 3 {
		t.Fatalf("expected exactly 3 spoken cues (excited mid-turn + thinking plain interim + happy final), got %d: %+v", len(spoken), spoken)
	}
	if spoken[0].Text != "Eureka! Found the deadlock inside the worker pool!" || spoken[0].Tone != "excited" || spoken[0].Phase != "interim" {
		t.Fatalf("spoken[0] = %+v", spoken[0])
	}
	if spoken[1].Text != "Running the race detector across the actor package now." || spoken[1].Tone != "thinking" || spoken[1].Phase != "interim" {
		t.Fatalf("spoken[1] = %+v", spoken[1])
	}
	if spoken[2].Text != "All race tests passed cleanly and the deadlock is gone." || spoken[2].Tone != "happy" || spoken[2].Phase != "followup" {
		t.Fatalf("spoken[2] = %+v", spoken[2])
	}
	for _, s := range spoken {
		if strings.Contains(s.Text, "Secret") || strings.Contains(s.Text, "badGibberish") || strings.Contains(s.Text, "panic") {
			t.Fatalf("leaked <think> or fenced code into speech: %+v", s)
		}
	}
}

func TestVoiceStyleChattyTwelveStepCapReservesFinalReplySlot(t *testing.T) {
	steps := []string{
		"Inspecting the HTTP router configuration first.",
		"Database migration table shows an outdated schema version.",
		"TLS certificate chain in nginx expires tomorrow morning.",
		"Redis cache connection pool is hitting timeouts under load.",
		"Systemd worker unit needs an updated memory ceiling.",
		"Prometheus scrape target returned a stale metrics port.",
		"Docker compose volume mount points to the legacy directory.",
		"Background queue consumer dropped dead-letter retries.",
		"Firewall rules blocked outbound webhook delivery.",
		"OAuth client secret rotation job skipped staging.",
		"GraphQL resolver batcher allocated duplicate cursors.",
		"DNS health probe recovered on the secondary nameserver.",
	}

	t.Run("plain_interim_plus_fallback_final", func(t *testing.T) {
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-chatty-cap1", "chatty-cap1")
		bot := env.addBot("bot-chatty-cap1", pod.ID, "chatty-cap1")
		env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
		bot.TTSEnabled = true
		bot.TTSVoice = "Harper"
		bot.TTSStyle = "chatty"
		if _, err := env.store.UpdateBot(ctx, bot); err != nil {
			t.Fatalf("UpdateBot: %v", err)
		}

		finalText := "All twelve infrastructure checks are remediated and production rollout is green."
		var resps []model.ChatResponse
		for _, s := range steps {
			resps = append(resps, model.ChatResponse{
				Content:   s,
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo step"}`)},
			})
		}
		resps = append(resps, model.ChatResponse{Content: finalText})
		env.llm.byModel[bot.Model] = resps

		ch, unsub := env.hub.Subscribe()
		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "audit all twelve"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		events := collectTurnEvents(t, ch, "production rollout is green")
		fb, _ := waitForTTSSpeakPhase(t, ch, "fallback")
		unsub()

		var interim []model.TTSSpeakPayload
		for _, ev := range events {
			if ev.Type == "tts_speak" {
				p := ev.Payload.(model.TTSSpeakPayload)
				if p.Phase != "fallback" {
					interim = append(interim, p)
				}
			}
		}
		if len(interim) != 9 {
			t.Fatalf("expected intermediate cues capped at maxCues-1 (9), got %d: %+v", len(interim), interim)
		}
		for i := 0; i < 9; i++ {
			if interim[i].Text != steps[i] {
				t.Fatalf("interim[%d] = %q, want %q", i, interim[i].Text, steps[i])
			}
		}
		if fb.Text != finalText {
			t.Fatalf("final reply was starved or wrong: %+v", fb)
		}
	})

	t.Run("streamed_voice_tags_with_long_markdown_still_reserve_final_slot", func(t *testing.T) {
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-chatty-cap2", "chatty-cap2")
		bot := env.addBot("bot-chatty-cap2", pod.ID, "chatty-cap2")
		env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
		bot.TTSEnabled = true
		bot.TTSVoice = "Harper"
		bot.TTSStyle = "chatty"
		if _, err := env.store.UpdateBot(ctx, bot); err != nil {
			t.Fatalf("UpdateBot: %v", err)
		}

		// Each of the 12 tool-calling steps streams <voice>...</voice> followed by
		// a Markdown heading + code fence (which triggers mid-stream cue release
		// while len(allSpoken) < interimMaxCues). Step 10..12 MUST hold at slot 9
		// so the final reply on step 13 still gets slot 10!
		finalCue := "All twelve streamed checks finished and every service is healthy."
		var streamScripts []string
		var resps []model.ChatResponse
		for _, s := range steps {
			streamScripts = append(streamScripts, "<voice>"+s+"</voice>\n\n# Step Notes\n\n```sh\necho ok\n```")
			resps = append(resps, model.ChatResponse{
				Content:   "",
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo step"}`)},
			})
		}
		streamScripts = append(streamScripts, "<voice>"+finalCue+"</voice>\n\n# Final Report\n\nEverything passed.")
		resps = append(resps, model.ChatResponse{Content: ""})

		env.llm.deltas = []model.StreamDelta{{ContentDelta: streamScripts[0]}}
		env.llm.onCall = func(call int, _ model.ChatRequest) {
			if call < len(streamScripts) {
				env.llm.mu.Lock()
				env.llm.deltas = []model.StreamDelta{{ContentDelta: streamScripts[call]}}
				env.llm.mu.Unlock()
			}
		}
		env.llm.byModel[bot.Model] = resps

		ch, unsub := env.hub.Subscribe()
		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "streamed twelve"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		events := collectTurnEvents(t, ch, "Everything passed.")
		unsub()

		var spoken []model.TTSSpeakPayload
		for _, ev := range events {
			if ev.Type == "tts_speak" {
				spoken = append(spoken, ev.Payload.(model.TTSSpeakPayload))
			}
		}
		if len(spoken) != 10 {
			t.Fatalf("expected 10 total cues (9 interim + 1 final), got %d: %+v", len(spoken), spoken)
		}
		for i := 0; i < 9; i++ {
			if spoken[i].Text != steps[i] {
				t.Fatalf("spoken[%d] = %q, want %q", i, spoken[i].Text, steps[i])
			}
		}
		if spoken[9].Text != finalCue || spoken[9].Phase != "followup" {
			t.Fatalf("final slot[9] = %+v, want %q (phase=followup)", spoken[9], finalCue)
		}
	})
}

func TestNonChattyStylesDoNotSpeakPlainInterimCommentary(t *testing.T) {
	for _, styleID := range []string{"", "terse"} {
		name := styleID
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			env, ctx := newTestEnv(t)
			pod := env.addPod("pod-nonchatty-"+name, "nonchatty-"+name)
			bot := env.addBot("bot-nonchatty-"+name, pod.ID, name)
			env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
			bot.TTSEnabled = true
			bot.TTSVoice = "Harper"
			bot.TTSStyle = styleID
			if _, err := env.store.UpdateBot(ctx, bot); err != nil {
				t.Fatalf("UpdateBot: %v", err)
			}

			env.llm.deltas = nil
			env.llm.byModel[bot.Model] = []model.ChatResponse{
				{
					Content:   "Checking the HTTP gateway logs first.",
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"ls"}`)},
				},
				{
					Content:   "Found an expired certificate in the TLS directory.",
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"ls"}`)},
				},
				{
					Content:   "Restarting the renewal unit now.",
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"ls"}`)},
				},
				{
					Content: "Gateway fixed.",
				},
			}

			ch, unsub := env.hub.Subscribe()
			if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "check gateway"); err != nil {
				t.Fatalf("SendUserMessage: %v", err)
			}
			events := collectTurnEvents(t, ch, "Gateway fixed.")
			fb, _ := waitForTTSSpeakPhase(t, ch, "fallback")
			unsub()

			for _, ev := range events {
				if ev.Type == "tts_speak" {
					p := ev.Payload.(model.TTSSpeakPayload)
					if p.Phase != "fallback" {
						t.Fatalf("style %q unexpectedly spoke plain intermediate commentary: %+v", name, p)
					}
				}
			}
			if fb.Text != "Gateway fixed." {
				t.Fatalf("style %q final fallback = %+v, want %q", name, fb, "Gateway fixed.")
			}
		})
	}
}
