package actor

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/voicestyle"
)

func TestVoiceTagStreamFilterChunked(t *testing.T) {
	input := "<voice>Opening headline here.</voice>\n\nParagraph body with a table:\n| A | B |\n|---|---|\n| 1 | 2 |\n\n<voice>One extra follow-up caveat.</voice>"
	var visible strings.Builder
	var spoken []string
	var visibleAtVoice []string
	f := newVoiceTagStreamFilter(func(s string) { visible.WriteString(s) }, func(s, _ string) {
		spoken = append(spoken, s)
		visibleAtVoice = append(visibleAtVoice, visible.String())
	})
	for i := 0; i < len(input); i++ {
		f.Write(input[i : i+1])
	}
	f.Flush()

	if len(spoken) != 2 {
		t.Fatalf("expected 2 spoken cues, got %d: %v", len(spoken), spoken)
	}
	if spoken[0] != "Opening headline here." {
		t.Errorf("opening spoken = %q", spoken[0])
	}
	if spoken[1] != "One extra follow-up caveat." {
		t.Errorf("followup spoken = %q", spoken[1])
	}
	// The opening cue must fire before any trailing visible text arrives.
	if visibleAtVoice[0] != "" {
		t.Errorf("opening voice fired after visible text was emitted: %q", visibleAtVoice[0])
	}
	// The follow-up cue must fire before its own trailing text (there is none,
	// so the visible buffer should end at the table body).
	if strings.Contains(visibleAtVoice[1], "caveat") {
		t.Errorf("followup voice fired after its trailing text: %q", visibleAtVoice[1])
	}

	out := visible.String()
	if strings.Contains(out, "<voice") || strings.Contains(out, "</voice") {
		t.Errorf("visible output still contains a voice tag: %q", out)
	}
	if strings.HasPrefix(out, "\n") || strings.HasPrefix(out, " ") {
		t.Errorf("visible output has leading whitespace: %q", out)
	}
	if !strings.Contains(out, "Paragraph body with a table:") {
		t.Errorf("visible output missing body: %q", out)
	}
}

func TestVoiceTagStreamFilterIgnoresCodeBlocksAndInlineCode(t *testing.T) {
	input := "```xml\n<voice>not spoken</voice>\n```\n`<voice>also literal</voice>`"
	var visible strings.Builder
	var spoken []string
	f := newVoiceTagStreamFilter(func(s string) { visible.WriteString(s) }, func(s, _ string) { spoken = append(spoken, s) })
	for i := 0; i < len(input); i++ {
		f.Write(input[i : i+1])
	}
	f.Flush()

	if len(spoken) != 0 {
		t.Fatalf("expected no spoken cues, got %v", spoken)
	}
	if visible.String() != input {
		t.Errorf("code content should pass through untouched:\n got: %q\nwant: %q", visible.String(), input)
	}
}

func TestRedundantFollowupSuppression(t *testing.T) {
	if !isRedundantFollowupSpeech("I checked the logs and found the error.", "I checked the logs and found the error.") {
		t.Errorf("identical followup not suppressed")
	}
	if !isRedundantFollowupSpeech("The build passed with all tests green.", "The build passed with all tests green") {
		t.Errorf("near-identical followup (trailing punctuation) not suppressed")
	}
	if !isRedundantFollowupSpeech("anything", "") {
		t.Errorf("empty next should be redundant")
	}
	if !isRedundantFollowupSpeech("I checked the logs and found a null pointer error in the handler.", "I checked the logs and found a null pointer error in the handler code.") {
		t.Errorf("high-overlap followup not suppressed")
	}
	if !isRedundantFollowupSpeech(
		"I updated the nginx config and restarted the service.",
		"The nginx config has been updated and the service was restarted cleanly.",
	) {
		t.Errorf("paraphrased duplicate followup not suppressed")
	}
	if isRedundantFollowupSpeech("The build passed.", "One caveat: the deploy step needs manual approval.") {
		t.Errorf("distinct followup wrongly suppressed")
	}
	if isRedundantFollowupSpeech("Checking the nginx logs now.", "Found the issue: the TLS certificate expired yesterday.") {
		t.Errorf("distinct kickoff vs outcome wrongly suppressed")
	}
}

func TestCleanVoiceTagTextUnwrapsSpokenTerms(t *testing.T) {
	got := cleanVoiceTagText("Updated `doctl` on `d.rymcg.tech` and edited `/workspace/main.go`.")
	if !strings.Contains(got, "doctl") {
		t.Errorf("doctl was stripped: %q", got)
	}
	if !strings.Contains(got, "d.rymcg.tech") {
		t.Errorf("d.rymcg.tech was stripped: %q", got)
	}
	if strings.Contains(got, "/workspace/main.go") {
		t.Errorf("file path was not stripped: %q", got)
	}
	if strings.Contains(got, "`") {
		t.Errorf("backticks remain: %q", got)
	}
	got2 := cleanVoiceTagText("It runs 24/7 with a **yes/no** toggle and *zero* downtime!")
	if got2 != "It runs 24/7 with a yes/no toggle and zero downtime!" {
		t.Errorf("cleanVoiceTagText mangled ratios/emphasis: %q", got2)
	}
}

func TestActorTurnTwoBeatInlineVoiceAndFallback(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-tts", "tts")
	bot := env.addBot("bot-tts", pod.ID, "tts")

	env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
	bot.TTSEnabled = true
	bot.TTSVoice = "Harper"
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}

	// --- Turn 1: single-iteration reply with an accidental closing <voice> ---
	// Only the opening cue is spoken (at most 1 <voice> per LLM iteration),
	// while BOTH <voice> tags are still stripped from visible Markdown.
	env.llm.deltas = []model.StreamDelta{
		{ContentDelta: "<voice>Opening headline here.</voice>\n\n# Heading\n\nBody text with **bold**."},
		{ContentDelta: "\n\n<voice>One extra follow-up caveat.</voice>"},
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}

	ch, unsub := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "turn one"); err != nil {
		t.Fatalf("SendUserMessage turn1: %v", err)
	}
	events := collectTurnEvents(t, ch, "Body text with")
	unsub()

	var opening model.TTSSpeakPayload
	var spokenTurn1 []model.TTSSpeakPayload
	openingIdx, msgCreatedIdx := -1, -1
	for i, ev := range events {
		if ev.Type == "tts_speak" {
			p, _ := ev.Payload.(model.TTSSpeakPayload)
			spokenTurn1 = append(spokenTurn1, p)
			if p.Phase == "opening" && openingIdx < 0 {
				opening, openingIdx = p, i
			}
		}
		if ev.Type == "message_created" {
			msgCreatedIdx = i
		}
	}
	if len(spokenTurn1) != 1 || opening.Voice != "Harper" || opening.Text != "Opening headline here." {
		t.Errorf("turn1 expected exactly 1 opening tts_speak, got %+v", spokenTurn1)
	}
	if openingIdx < 0 || msgCreatedIdx < 0 || openingIdx >= msgCreatedIdx {
		t.Errorf("opening tts_speak should arrive before message_created (opening=%d msg=%d)", openingIdx, msgCreatedIdx)
	}
	for _, ev := range events {
		if ev.Type == "token_delta" {
			if p, ok := ev.Payload.(tokenDeltaPayload); ok && strings.Contains(p.Delta, "<voice") {
				t.Errorf("token_delta leaked <voice>: %q", p.Delta)
			}
		}
	}
	msgs, _ := env.store.ListMessages(ctx, bot.ID, 0, 0)
	var asstContent string
	for _, m := range msgs {
		if m.Role == "assistant" && strings.Contains(m.Content, "Body text with") {
			asstContent = m.Content
		}
	}
	if asstContent == "" || strings.Contains(asstContent, "<voice") || strings.Contains(asstContent, "follow-up caveat") {
		t.Errorf("turn1 persisted content not clean: %q", asstContent)
	}
	if !strings.HasPrefix(strings.TrimSpace(asstContent), "# Heading") {
		t.Errorf("turn1 persisted content wrong: %q", asstContent)
	}

	// --- Turn 1b: multi-iteration tool turn DOES speak kickoff + final outcome ---
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{
			Content:   "<voice>Checking the workspace files now.</voice>",
			ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"ls"}`)},
		},
		{
			Content: "<voice>All files look healthy and no errors were found.</voice>\n\n# Workspace Check\n\nEverything in `/workspace` is clean.\n\n<voice>Extra closing recap that must be suppressed.</voice>",
		},
	}
	ch1b, unsub1b := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "turn one b"); err != nil {
		t.Fatalf("SendUserMessage turn1b: %v", err)
	}
	events1b := collectTurnEvents(t, ch1b, "Everything in `/workspace` is clean")
	unsub1b()

	var spoken1b []model.TTSSpeakPayload
	for _, ev := range events1b {
		if ev.Type == "tts_speak" {
			spoken1b = append(spoken1b, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken1b) != 2 {
		t.Fatalf("turn1b expected 2 tts_speak cues (kickoff + final), got %d: %+v", len(spoken1b), spoken1b)
	}
	if spoken1b[0].Phase != "opening" || spoken1b[0].Text != "Checking the workspace files now." {
		t.Errorf("turn1b opening = %+v", spoken1b[0])
	}
	if spoken1b[1].Phase != "followup" || spoken1b[1].Text != "All files look healthy and no errors were found." {
		t.Errorf("turn1b followup = %+v", spoken1b[1])
	}

	// --- Turn 2: model emits ONLY <voice> short answer. ---
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "<voice>Short direct answer.</voice>"}}
	ch2, unsub2 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "turn two"); err != nil {
		t.Fatalf("SendUserMessage turn2: %v", err)
	}
	events2 := collectTurnEvents(t, ch2, "Short direct answer.")
	unsub2()

	var spoken2 []model.TTSSpeakPayload
	for _, ev := range events2 {
		if ev.Type == "tts_speak" {
			spoken2 = append(spoken2, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken2) != 1 || spoken2[0].Phase != "opening" || spoken2[0].Text != "Short direct answer." {
		t.Errorf("turn2 expected one opening tts_speak, got %+v", spoken2)
	}
	msgs, _ = env.store.ListMessages(ctx, bot.ID, 0, 0)
	foundShort := false
	for _, m := range msgs {
		if m.Role == "assistant" && m.Content == "Short direct answer." {
			foundShort = true
		}
	}
	if !foundShort {
		t.Errorf("turn2 persisted content should be %q (not empty)", "Short direct answer.")
	}

	// --- Turn 3: model omits <voice> entirely -> async fallback. ---
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "Here is the plain text answer."}}
	ch3, unsub3 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "turn three"); err != nil {
		t.Fatalf("SendUserMessage turn3: %v", err)
	}
	events3 := collectTurnEvents(t, ch3, "plain text answer")
	fallback, fbEvents := waitForTTSSpeakPhase(t, ch3, "fallback")
	unsub3()
	events3 = append(events3, fbEvents...)

	if fallback.Text != "Here is the plain text answer." || fallback.Voice != "Harper" {
		t.Errorf("turn3 fallback wrong: %+v", fallback)
	}
	ttsCount := 0
	for _, ev := range events3 {
		if ev.Type == "tts_speak" {
			ttsCount++
			if p, ok := ev.Payload.(model.TTSSpeakPayload); ok && p.Phase != "fallback" {
				t.Errorf("turn3 unexpected non-fallback tts_speak: %+v", p)
			}
		}
	}
	if ttsCount != 1 {
		t.Errorf("turn3 expected exactly 1 tts_speak (fallback), got %d", ttsCount)
	}

	// --- Turn 4: TTS disabled -> no voice instructions, no tts_speak. ---
	bot.TTSEnabled = false
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot turn4: %v", err)
	}
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "No TTS here."}}
	ch4, unsub4 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "turn four"); err != nil {
		t.Fatalf("SendUserMessage turn4: %v", err)
	}
	events4 := collectTurnEvents(t, ch4, "No TTS here")
	unsub4()

	for _, ev := range events4 {
		if ev.Type == "tts_speak" {
			t.Errorf("turn4 should not emit tts_speak, got %+v", ev.Payload)
		}
	}
	reqs := env.llm.requestsFor(bot.Model)
	if len(reqs) == 0 {
		t.Fatalf("no requests recorded")
	}
	last := reqs[len(reqs)-1]
	if len(last.Messages) == 0 || strings.Contains(last.Messages[0].Content, "Live Spoken Voice Cues") {
		t.Errorf("turn4 system prompt should not contain voice instructions")
	}
}

// subscribeFirehose subscribes like EventHub.Subscribe, with room for every
// event of a long turn. The hub evicts (closes) a subscriber that is a full
// subscriberBuffer behind when a critical event arrives, by design: a browser
// then reconnects and resyncs. A test that reads every event of a turn of
// hundreds of tool steps is not a browser, and on a loaded host its reader
// can fall that far behind the actor.
func subscribeFirehose(h *EventHub) (<-chan model.SSEEvent, func()) {
	return h.subscribeBuffered(1 << 14)
}

// collectTurnEvents reads events until the assistant message_created whose
// content contains want is observed, returning every event seen (including
// token_delta / tts_speak that preceded it).
func collectTurnEvents(t *testing.T, ch <-chan model.SSEEvent, want string) []model.SSEEvent {
	t.Helper()
	var out []model.SSEEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("subscriber evicted after %d events, before the assistant message containing %q", len(out), want)
			}
			out = append(out, ev)
			if ev.Type == "message_created" {
				if p, ok := ev.Payload.(model.Message); ok && p.Role == "assistant" && strings.Contains(p.Content, want) {
					return out
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for assistant message containing %q", want)
		}
	}
}

// waitForTTSSpeakPhase blocks until a tts_speak event of the given phase is
// received, returning it plus the events consumed while waiting.
func waitForTTSSpeakPhase(t *testing.T, ch <-chan model.SSEEvent, phase string) (model.TTSSpeakPayload, []model.SSEEvent) {
	t.Helper()
	var events []model.SSEEvent
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("subscriber evicted after %d events, before tts_speak phase=%q", len(events), phase)
			}
			events = append(events, ev)
			if ev.Type == "tts_speak" {
				if p, ok := ev.Payload.(model.TTSSpeakPayload); ok && p.Phase == phase {
					return p, events
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for tts_speak phase=%q", phase)
		}
	}
}

func TestActorSpeechEventsPersist(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-tts", "tts")
	bot := env.addBot("bot-tts", pod.ID, "tts")

	env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
	bot.TTSEnabled = true
	bot.TTSVoice = "Harper"
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}

	// --- Inline <voice> persists a speech event with a non-zero ID. ---
	env.llm.deltas = []model.StreamDelta{
		{ContentDelta: "<voice>Opening headline here.</voice>\n\n# Summary\n\nBody text here."},
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}
	ch, unsub := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "inline turn"); err != nil {
		t.Fatalf("SendUserMessage inline: %v", err)
	}
	events := collectTurnEvents(t, ch, "Body text here.")
	unsub()

	var inline model.TTSSpeakPayload
	for _, ev := range events {
		if ev.Type == "tts_speak" {
			inline = ev.Payload.(model.TTSSpeakPayload)
		}
	}
	if inline.ID == 0 || inline.Text != "Opening headline here." {
		t.Fatalf("inline tts_speak missing persisted ID: %+v", inline)
	}
	evs, _ := env.store.ListSpeechEvents(ctx, bot.ID, 0, 100)
	if len(evs) != 1 || evs[0].ID != inline.ID || evs[0].Text != "Opening headline here." || evs[0].Phase != "opening" {
		t.Fatalf("inline speech event not persisted: %+v", evs)
	}

	// --- Fallback summary persists a speech event with a non-zero ID. ---
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: "Here is the plain text answer."}}
	ch2, unsub2 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "fallback turn"); err != nil {
		t.Fatalf("SendUserMessage fallback: %v", err)
	}
	fallback, fbEvents := waitForTTSSpeakPhase(t, ch2, "fallback")
	unsub2()
	_ = fbEvents
	if fallback.ID == 0 || fallback.Text != "Here is the plain text answer." {
		t.Fatalf("fallback tts_speak missing persisted ID: %+v", fallback)
	}
	evs, _ = env.store.ListSpeechEvents(ctx, bot.ID, 0, 100)
	if len(evs) != 2 {
		t.Fatalf("expected 2 persisted speech events, got %+v", evs)
	}
	foundFallback := false
	for _, ev := range evs {
		if ev.Phase == "fallback" && ev.Text == "Here is the plain text answer." && ev.ID == fallback.ID {
			foundFallback = true
		}
	}
	if !foundFallback {
		t.Fatalf("fallback speech event not persisted with matching ID: %+v", evs)
	}
}

func TestActorShortPlainReplyConsistency(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-joke", "joke")
	bot := env.addBot("bot-joke", pod.ID, "joke")

	env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
	bot.TTSEnabled = true
	bot.TTSVoice = "Harper"
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}

	// 1. Regression: if the LLM puts Joke A inside <voice> and Joke B as a
	// short plain reply outside <voice>, spoken audio MUST match Joke B
	// (the chat log) verbatim and NEVER speak Joke A.
	env.llm.deltas = []model.StreamDelta{
		{ContentDelta: "<voice>Why do programmers prefer dark mode? Because light attracts bugs!</voice>\n\n"},
		{ContentDelta: "Why did the scarecrow win an award?\n\n"},
		{ContentDelta: "**Because he was outstanding in his field!**"},
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}
	ch1, unsub1 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "tell me a joke"); err != nil {
		t.Fatalf("SendUserMessage joke1: %v", err)
	}
	events1 := collectTurnEvents(t, ch1, "scarecrow")
	unsub1()

	var spoken1 []model.TTSSpeakPayload
	for _, ev := range events1 {
		if ev.Type == "tts_speak" {
			spoken1 = append(spoken1, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	wantSpoken1 := "Why did the scarecrow win an award? Because he was outstanding in his field!"
	if len(spoken1) != 1 || spoken1[0].Text != wantSpoken1 {
		t.Fatalf("joke1 expected single verbatim spoken joke %q, got %+v", wantSpoken1, spoken1)
	}
	if strings.Contains(spoken1[0].Text, "dark mode") {
		t.Fatalf("joke1 leaked divergent <voice> joke: %+v", spoken1[0])
	}

	// 2. Multi-line / multi-sentence knock-knock joke omitting <voice> must be
	// spoken verbatim in full (punchline preserved, no 2-sentence truncation,
	// no extra LLM summarization call).
	env.llm.deltas = nil
	knockKnock := "Knock, knock!\nWho's there?\nLettuce.\nLettuce who?\nLettuce in, it's cold out here!"
	beforeReqs := len(env.llm.requestsFor(bot.Model))
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: knockKnock}}
	ch2, unsub2 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "tell me a knock-knock joke"); err != nil {
		t.Fatalf("SendUserMessage joke2: %v", err)
	}
	_ = collectTurnEvents(t, ch2, "Lettuce in")
	fb2, _ := waitForTTSSpeakPhase(t, ch2, "fallback")
	unsub2()

	wantSpoken2 := "Knock, knock! Who's there? Lettuce. Lettuce who? Lettuce in, it's cold out here!"
	if fb2.Text != wantSpoken2 {
		t.Fatalf("joke2 fallback = %q, want %q", fb2.Text, wantSpoken2)
	}
	if gotReqs := len(env.llm.requestsFor(bot.Model)) - beforeReqs; gotReqs != 1 {
		t.Fatalf("joke2 expected 1 LLM call (no summarizer call), got %d", gotReqs)
	}

	// 3. Multi-step tool turn: kickoff uses <voice>, final short plain answer
	// omits <voice> -> BOTH kickoff and final answer (preserving "24/7") speak.
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{
		{
			Content:   "<voice>Checking the service status now.</voice>",
			ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo ok"}`)},
		},
		{
			Content: "The service is up and running 24/7 with no errors.",
		},
	}
	ch3, unsub3 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "check status"); err != nil {
		t.Fatalf("SendUserMessage tool+short: %v", err)
	}
	events3 := collectTurnEvents(t, ch3, "running 24/7")
	fb3, _ := waitForTTSSpeakPhase(t, ch3, "fallback")
	unsub3()

	var opening3 []model.TTSSpeakPayload
	for _, ev := range events3 {
		if ev.Type == "tts_speak" {
			opening3 = append(opening3, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(opening3) != 1 || opening3[0].Text != "Checking the service status now." {
		t.Fatalf("tool+short kickoff wrong: %+v", opening3)
	}
	if fb3.Text != "The service is up and running 24/7 with no errors." {
		t.Fatalf("tool+short final fallback = %q", fb3.Text)
	}

	// 4. Short reply containing inline code / file path MUST still use the
	// <voice> cue rather than speaking raw code/paths aloud.
	env.llm.deltas = []model.StreamDelta{
		{ContentDelta: "<voice>Edit the Ratchet config file to change that setting.</voice>\n\n"},
		{ContentDelta: "Edit `/etc/ratchet/config.toml`."},
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}
	ch4, unsub4 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "where is the config"); err != nil {
		t.Fatalf("SendUserMessage code-path: %v", err)
	}
	events4 := collectTurnEvents(t, ch4, "/etc/ratchet/config.toml")
	unsub4()

	var spoken4 []model.TTSSpeakPayload
	for _, ev := range events4 {
		if ev.Type == "tts_speak" {
			spoken4 = append(spoken4, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken4) != 1 || spoken4[0].Text != "Edit the Ratchet config file to change that setting." {
		t.Fatalf("code-path reply should speak <voice> cue, got %+v", spoken4)
	}
}

func TestActorTTSConfiguredWithCaramelOnly(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-caramel", "caramel")
	bot := env.addBot("bot-caramel", pod.ID, "caramel")

	// Phonon unset, Caramel configured standalone.
	env.engine.deps.Cfg.TTSBaseURL = ""
	env.engine.deps.Cfg.CaramelBaseURL = "http://10.13.17.12:63983"
	env.engine.deps.Cfg.TTSDefaultVoice = "default"
	bot.TTSEnabled = true
	bot.TTSVoice = ""
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot: %v", err)
	}

	env.llm.deltas = []model.StreamDelta{
		{ContentDelta: "<voice>Caramel standalone is live.</voice>\n\n# Status\n\nDetailed report body."},
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}

	ch, unsub := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "status"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	events := collectTurnEvents(t, ch, "Detailed report body.")
	unsub()

	var spoken []model.TTSSpeakPayload
	for _, ev := range events {
		if ev.Type == "tts_speak" {
			spoken = append(spoken, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken) != 1 {
		t.Fatalf("expected 1 tts_speak event with Caramel-only config, got %+v", spoken)
	}
	if spoken[0].Text != "Caramel standalone is live." || spoken[0].Voice != "caramel-2-female" {
		t.Fatalf("unexpected Caramel tts_speak payload: %+v", spoken[0])
	}
}

func TestActorTTSLiteralDefaultResolvesConfiguredCaramelDefault(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-caramel-def", "caramel-def")
	bot := env.addBot("bot-caramel-def", pod.ID, "caramel-def")

	// Both backends configured + RATCHET_TTS_DEFAULT_VOICE=caramel-2-female +
	// bot.TTSVoice literally "default" -> resolves to "caramel-2-female".
	env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
	env.engine.deps.Cfg.CaramelBaseURL = "http://10.13.17.12:63983"
	env.engine.deps.Cfg.TTSDefaultVoice = "caramel-2-female"
	bot.TTSEnabled = true
	bot.TTSVoice = "default"
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot literal default: %v", err)
	}
	env.llm.deltas = []model.StreamDelta{
		{ContentDelta: "<voice>Literal default resolved to Caramel.</voice>\n\n# Status\n\nSecond body."},
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}

	ch2, unsub2 := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "status two"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	events2 := collectTurnEvents(t, ch2, "Second body.")
	unsub2()

	var spoken2 []model.TTSSpeakPayload
	for _, ev := range events2 {
		if ev.Type == "tts_speak" {
			spoken2 = append(spoken2, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken2) != 1 || spoken2[0].Voice != "caramel-2-female" {
		t.Fatalf("expected literal 'default' bot voice to resolve to caramel-2-female, got %+v", spoken2)
	}
}

func TestVoiceTagStreamFilterToneAttributesChunkedAndMalformed(t *testing.T) {
	type gotCue struct {
		spoken string
		tone   string
	}
	runByteByByte := func(t *testing.T, input string) (string, []gotCue) {
		t.Helper()
		var visible strings.Builder
		var cues []gotCue
		f := newVoiceTagStreamFilter(
			func(s string) { visible.WriteString(s) },
			func(s, tone string) { cues = append(cues, gotCue{spoken: s, tone: tone}) },
		)
		for i := 0; i < len(input); i++ {
			f.Write(input[i : i+1])
		}
		f.Flush()
		return visible.String(), cues
	}

	// 1. Double-quoted, single-quoted, unquoted, optional spaces, case-insensitivity, and <p:500> pause preservation.
	t.Run("quotes_unquoted_case_and_pauses", func(t *testing.T) {
		cases := []struct {
			name     string
			in       string
			wantVis  string
			wantText string
			wantTone string
		}{
			{
				name:     "double_quoted_happy",
				in:       `<voice tone="happy">Great news! <p:500> Twenty-four tests passed.</voice>` + "\n\n# Report\n\nAll green.",
				wantVis:  "# Report\n\nAll green.",
				wantText: "Great news! <p:500> Twenty-four tests passed.",
				wantTone: "happy",
			},
			{
				name:     "single_quoted_thinking",
				in:       `<voice tone='thinking'>Hmm, <p:200> let me check that. <p:900> Almost ready.</voice>` + "\n\nBody.",
				wantVis:  "Body.",
				wantText: "Hmm, <p:200> let me check that. <p:900> Almost ready.",
				wantTone: "thinking",
			},
			{
				name:     "unquoted_serious",
				in:       `<voice tone=serious>Hold on, one migration failed.</voice>` + "\n\nDetails.",
				wantVis:  "Details.",
				wantText: "Hold on, one migration failed.",
				wantTone: "serious",
			},
			{
				name:     "case_insensitive_with_spaces",
				in:       `<VOICE   TONE = "EXCITED"  >Ship it!</VOICE>` + "\n\nShipped.",
				wantVis:  "Shipped.",
				wantText: "Ship it!",
				wantTone: "excited",
			},
			{
				name:     "normal_and_shout",
				in:       `<Voice Tone='Shout'>Watch out!</Voice>` + "\n\nAlert.",
				wantVis:  "Alert.",
				wantText: "Watch out!",
				wantTone: "shout",
			},
			{
				name:     "bare_voice_with_spaces",
				in:       `<voice   >Plain neutral cue.</voice>` + "\n\nNeutral body.",
				wantVis:  "Neutral body.",
				wantText: "Plain neutral cue.",
				wantTone: "",
			},
			{
				name:     "unknown_tone_falls_back_to_empty_and_still_strips_tag",
				in:       `<voice tone="sarcastic">Oh sure, that totally worked.</voice>` + "\n\nActual fix below.",
				wantVis:  "Actual fix below.",
				wantText: "Oh sure, that totally worked.",
				wantTone: "",
			},
			{
				name:     "unquoted_unknown_tone_falls_back_to_empty",
				in:       `<voice tone=melancholy>Alas, a segfault.</voice>` + "\n\nBacktrace.",
				wantVis:  "Backtrace.",
				wantText: "Alas, a segfault.",
				wantTone: "",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				vis, cues := runByteByByte(t, tc.in)
				if vis != tc.wantVis {
					t.Fatalf("visible = %q, want %q", vis, tc.wantVis)
				}
				if len(cues) != 1 || cues[0].spoken != tc.wantText || cues[0].tone != tc.wantTone {
					t.Fatalf("cues = %+v, want [{spoken:%q tone:%q}]", cues, tc.wantText, tc.wantTone)
				}
			})
		}
	})

	// 2. Malformed, overflowing (>64 inner bytes), invalid attributes, or unclosed opening tags
	// MUST be flushed literally as visible text so normal prose is NEVER swallowed.
	t.Run("malformed_and_overflow_emitted_literally", func(t *testing.T) {
		longOpen := `<voice tone="` + strings.Repeat("x", 80) + `">Normal prose continues safely.`
		malformedCases := []string{
			longOpen,
			`<voice tone="unclosed at eof`,
			`<voice tone="newline` + "\n" + `in tag">still prose`,
			`<voice foo="bar">invalid attribute name stays visible`,
			`<voice tone="happy" extra="1">extra attribute stays visible`,
			`<voicemail>not a voice tag</voicemail>`,
			`<voice tone=>missing value stays visible`,
			`<voice tone="missing-quote>prose after bracket`,
		}
		for _, in := range malformedCases {
			vis, cues := runByteByByte(t, in)
			if len(cues) != 0 {
				t.Fatalf("input %q unexpectedly produced voice cues: %+v", in, cues)
			}
			if vis != in {
				t.Fatalf("input %q swallowed or altered prose:\n got: %q\nwant: %q", in, vis, in)
			}
		}

		// A broken opening tag interrupted by a newline before a code fence must
		// preserve line-start fence detection so the fenced <voice> stays literal.
		fenceAfterBroken := "<voice tone=\"oops\n```\n<voice tone=\"happy\">inside fence</voice>\n```"
		vis, cues := runByteByByte(t, fenceAfterBroken)
		if len(cues) != 0 || vis != fenceAfterBroken {
			t.Fatalf("fence after broken tag failed: cues=%+v vis=%q", cues, vis)
		}

		// stripVoiceTags (used by auto-captured task deliverables) strips <voice tone="..."> too.
		if got := stripVoiceTags(`<voice tone="happy">Done! <p:500> Shipped.</voice>` + "\n\nDeliverable body."); got != "Deliverable body." {
			t.Fatalf("stripVoiceTags with tone = %q", got)
		}

		// Pause-only <voice><p:500></voice> cues produce "" (never wordless "<p:500>").
		for _, pauseOnly := range []string{`<p:500>`, `  <p:200>  <p:900> `, "**`rm -rf`** https://example.com <p:500>"} {
			if got := cleanVoiceTagText(pauseOnly); got != "" {
				t.Fatalf("cleanVoiceTagText(%q) = %q, want empty", pauseOnly, got)
			}
		}
		visPause, cuesPause := runByteByByte(t, `<voice tone="thinking"><p:500></voice>`+"\n\nVisible prose.")
		if len(cuesPause) != 0 || visPause != "Visible prose." {
			t.Fatalf("pause-only <voice> should emit 0 cues and strip tag: cues=%+v vis=%q", cuesPause, visPause)
		}

		// Rune truncation slicing at index 0 ('<'), '<p', '<p:', or '<p:50' of '<p:500>'
		// strips the broken trailing fragment cleanly.
		for pad := 0; pad <= 5; pad++ {
			prefix := strings.Repeat("a", 119-pad) // maxRunes=120 cuts right across "<p:500>"
			got := cleanVoiceTagTextLimits(prefix+" <p:500> tail", 0, 120)
			if strings.Contains(got, "<") {
				t.Fatalf("pad=%d cleanVoiceTagTextLimits left broken '<' fragment: %q", pad, got)
			}
			if got != prefix {
				t.Fatalf("pad=%d cleanVoiceTagTextLimits = %q, want %q", pad, got, prefix)
			}
		}

		// Same-line code fence right after a line-start </voice> (both opening and mid-message)
		// keeps atLineStart=true so <voice> inside the fence is preserved literally.
		sameLineFence := "<voice tone=\"happy\">Here.</voice>~~~sh\n<voice>in code</voice>\n~~~"
		visFence1, cuesFence1 := runByteByByte(t, sameLineFence)
		if len(cuesFence1) != 1 || cuesFence1[0].spoken != "Here." || visFence1 != "~~~sh\n<voice>in code</voice>\n~~~" {
			t.Fatalf("same-line fence after opening </voice>: cues=%+v vis=%q", cuesFence1, visFence1)
		}
		midMsgFence := "Intro.\n<voice tone=\"thinking\">Next.</voice>````go\n<voice>in 4-tick fence</voice>\n````"
		visFence2, cuesFence2 := runByteByByte(t, midMsgFence)
		if len(cuesFence2) != 1 || cuesFence2[0].spoken != "Next." || visFence2 != "Intro.\n````go\n<voice>in 4-tick fence</voice>\n````" {
			t.Fatalf("same-line fence after mid-message line-start </voice>: cues=%+v vis=%q", cuesFence2, visFence2)
		}
	})
}

func TestActorCaramelToneEndToEndAndPromptGating(t *testing.T) {
	// 1. End-to-end turn with <voice tone="happy"> and <p:500> emits & persists tone + pause marker.
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-caramel-tone", "caramel-tone")
	bot := env.addBot("bot-caramel-tone", pod.ID, "caramel-tone")

	env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
	env.engine.deps.Cfg.CaramelBaseURL = "http://10.13.17.12:63983"
	env.engine.deps.Cfg.TTSDefaultVoice = "default"
	bot.TTSEnabled = true
	bot.TTSVoice = "caramel-2-female"
	if _, err := env.store.UpdateBot(context.Background(), bot); err != nil {
		t.Fatalf("UpdateBot caramel: %v", err)
	}

	streamText := `<voice tone="happy">All twenty-four checks passed! <p:500> Ready to deploy.</voice>` + "\n\n# Deploy Ready\n\n24/24 checks green."
	env.llm.deltas = nil
	for i := 0; i < len(streamText); i++ {
		env.llm.deltas = append(env.llm.deltas, model.StreamDelta{ContentDelta: streamText[i : i+1]})
	}
	env.llm.byModel[bot.Model] = []model.ChatResponse{{Content: ""}}

	ch, unsub := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "deploy check"); err != nil {
		t.Fatalf("SendUserMessage: %v", err)
	}
	events := collectTurnEvents(t, ch, "24/24 checks green.")
	unsub()

	var spoken []model.TTSSpeakPayload
	for _, ev := range events {
		if ev.Type == "tts_speak" {
			spoken = append(spoken, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spoken) != 1 {
		t.Fatalf("expected 1 tts_speak event, got %+v", spoken)
	}
	if spoken[0].Tone != "happy" || spoken[0].Voice != "caramel-2-female" || spoken[0].Text != "All twenty-four checks passed! <p:500> Ready to deploy." {
		t.Fatalf("unexpected tts_speak payload: %+v", spoken[0])
	}
	persisted, err := env.store.ListSpeechEvents(ctx, bot.ID, 0, 10)
	if err != nil || len(persisted) != 1 || persisted[0].Tone != "happy" || persisted[0].Text != spoken[0].Text {
		t.Fatalf("persisted speech events = %+v, err=%v", persisted, err)
	}

	// Verify Caramel prompt guidance WAS injected into system prompt & tail reminder.
	reqs := env.llm.requestsFor(bot.Model)
	if len(reqs) == 0 || len(reqs[0].Messages) < 2 {
		t.Fatalf("expected recorded LLM request, got %+v", reqs)
	}
	sysPrompt := reqs[0].Messages[0].Content
	tailMsg := reqs[0].Messages[len(reqs[0].Messages)-1].Content
	for _, needle := range []string{`<voice tone="...">`, `thinking`, `excited`, `<p:500>`, `twenty-four`, "inside `<voice>...</voice>` only"} {
		if !strings.Contains(sysPrompt, needle) {
			t.Errorf("Caramel system prompt missing %q:\n%s", needle, sysPrompt)
		}
	}
	if !strings.Contains(tailMsg, `<voice tone="...">`) || !strings.Contains(tailMsg, `<p:500>`) || !strings.Contains(tailMsg, `inside <voice>...</voice> only`) {
		t.Errorf("Caramel tail reminder missing Caramel tone/pause/scope hint:\n%s", tailMsg)
	}

	// 1b. <voice>-only reply preserves <p:500> in the spoken Caramel cue while stripping <p:500> from chat bubble content,
	//     and a pause-only <voice><p:500></voice> does NOT suppress fallback summary of the real reply.
	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{{
		Content: `<voice tone="excited">Boom! <p:500> Twenty-four green!</voice>`,
	}}
	chOnly, unsubOnly := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "voice only"); err != nil {
		t.Fatalf("SendUserMessage voice-only: %v", err)
	}
	eventsOnly := collectTurnEvents(t, chOnly, "Boom! Twenty-four green!")
	unsubOnly()
	var spokenOnly []model.TTSSpeakPayload
	for _, ev := range eventsOnly {
		if ev.Type == "tts_speak" {
			spokenOnly = append(spokenOnly, ev.Payload.(model.TTSSpeakPayload))
		}
	}
	if len(spokenOnly) != 1 || spokenOnly[0].Tone != "excited" || spokenOnly[0].Text != "Boom! <p:500> Twenty-four green!" {
		t.Fatalf("voice-only reply clobbered <p:500> or tone: %+v", spokenOnly)
	}

	env.llm.deltas = nil
	env.llm.byModel[bot.Model] = []model.ChatResponse{{
		Content: `<voice tone="thinking"><p:500></voice>` + "\n\nFallback plain reply works.",
	}}
	chPauseOnly, unsubPauseOnly := env.hub.Subscribe()
	if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "pause only"); err != nil {
		t.Fatalf("SendUserMessage pause-only: %v", err)
	}
	_ = collectTurnEvents(t, chPauseOnly, "Fallback plain reply works.")
	fbPauseOnly, _ := waitForTTSSpeakPhase(t, chPauseOnly, "fallback")
	unsubPauseOnly()
	if fbPauseOnly.Text != "Fallback plain reply works." {
		t.Fatalf("expected fallback speech after pause-only <voice>, got %+v", fbPauseOnly)
	}

	// 2. Prompt gating matrix: Caramel guidance MUST appear ONLY when effective voice routes to Caramel,
	// and NEVER for Phonon, Morse, or Chime.
	matrix := []struct {
		name           string
		ttsBaseURL     string
		caramelBaseURL string
		defaultVoice   string
		botVoice       string
		botStyle       string
		wantCaramel    bool
	}{
		{"caramel_standalone_default", "", "http://caramel:63983", "default", "", "", true},
		{"both_explicit_caramel_male", "http://phonon:8880/v1", "http://caramel:63983", "default", "caramel-2-male", "", true},
		{"both_custom_caramel_colon", "http://phonon:8880/v1", "http://caramel:63983", "default", "caramel:narrator", "", true},
		{"both_daemon_default_caramel", "http://phonon:8880/v1", "http://caramel:63983", "caramel-2-female", "default", "", true},
		{"phonon_only", "http://phonon:8880/v1", "", "default", "Harper", "", false},
		{"both_phonon_voice", "http://phonon:8880/v1", "http://caramel:63983", "caramel-2-female", "Harper", "", false},
		{"both_default_phonon", "http://phonon:8880/v1", "http://caramel:63983", "default", "", "", false},
		{"caramel_standalone_morse_excluded", "", "http://caramel:63983", "default", "caramel-2-female", "morse", false},
		{"caramel_standalone_chime_excluded", "", "http://caramel:63983", "default", "caramel-2-female", "chime", false},
		{"caramel_standalone_verbose_excluded", "", "http://caramel:63983", "default", "caramel-2-female", "verbose", false},
	}
	for _, tc := range matrix {
		t.Run(tc.name, func(t *testing.T) {
			e2, ctx2 := newTestEnv(t)
			p2 := e2.addPod("pod-"+tc.name, strings.ReplaceAll(tc.name, "_", "-"))
			b2 := e2.addBot("bot-"+tc.name, p2.ID, "b")
			e2.engine.deps.Cfg.TTSBaseURL = tc.ttsBaseURL
			e2.engine.deps.Cfg.CaramelBaseURL = tc.caramelBaseURL
			e2.engine.deps.Cfg.TTSDefaultVoice = tc.defaultVoice
			b2.TTSEnabled = true
			b2.TTSVoice = tc.botVoice
			b2.TTSStyle = tc.botStyle
			if _, err := e2.store.UpdateBot(ctx2, b2); err != nil {
				t.Fatalf("UpdateBot: %v", err)
			}
			builtin, err := e2.engine.BuiltinSystemPrompt(ctx2, p2, b2)
			if err != nil {
				t.Fatalf("BuiltinSystemPrompt: %v", err)
			}
			hasToneSys := strings.Contains(builtin, `<voice tone="...">`) || strings.Contains(builtin, `<p:500>`)
			if hasToneSys != tc.wantCaramel {
				t.Fatalf("BuiltinSystemPrompt Caramel guidance = %v, want %v:\n%s", hasToneSys, tc.wantCaramel, builtin)
			}
			rem := e2.engine.injectVoiceReminder([]model.ChatMessage{{Role: "user", Content: "hi"}}, b2, voiceStyleFor(b2), 0, false)
			hasToneRem := strings.Contains(rem[0].Content, `<voice tone="...">`) || strings.Contains(rem[0].Content, `<p:500>`)
			if hasToneRem != tc.wantCaramel {
				t.Fatalf("injectVoiceReminder Caramel guidance = %v, want %v:\n%s", hasToneRem, tc.wantCaramel, rem[0].Content)
			}
		})
	}
}

func TestCleanInterimSpokenText(t *testing.T) {
	chatty := voicestyle.Resolve(voicestyle.Chatty, "")

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain_short_commentary",
			in:   "Let me check the server logs first.",
			want: "Let me check the server logs first.",
		},
		{
			name: "unwraps_single_token_identifiers",
			in:   "Checking `doctl` auth against `d.rymcg.tech` now.",
			want: "Checking doctl auth against d.rymcg.tech now.",
		},
		{
			name: "pure_fenced_code_block_silent",
			in:   "```go\nfunc main() {\n\tfmt.Println(\"never spoken\")\n}\n```",
			want: "",
		},
		{
			name: "unclosed_fenced_code_block_silent",
			in:   "~~~python\ndef helper(x):\n    return x * 2",
			want: "",
		},
		{
			name: "dangling_one_word_stub_before_fence_silent",
			in:   "Running:\n```sh\ngo test -race ./...\n```",
			want: "",
		},
		{
			name: "prose_plus_fenced_code_block_speaks_only_prose",
			in:   "Let me run a quick reproducer script for the race condition:\n```sh\ngo test -race ./internal/actor/...\n```",
			want: "Let me run a quick reproducer script for the race condition.",
		},
		{
			name: "markdown_table_silent",
			in:   "| Col A | Col B |\n|---|---|\n| 1 | 2 |",
			want: "",
		},
		{
			name: "bullet_list_silent",
			in:   "- first item\n- second item\n- third item",
			want: "",
		},
		{
			name: "inline_think_block_only_silent",
			in:   "<think>Let me carefully analyze mutex lock ordering here.</think>",
			want: "",
		},
		{
			name: "inline_think_block_stripped_before_commentary",
			in:   "<think>Internal monologue stays silent.</think>\n\nChecking the TLS renewal timer next.",
			want: "Checking the TLS renewal timer next.",
		},
		{
			name: "short_json_object_silent",
			in:   `{"status": "ok", "count": 42}`,
			want: "",
		},
		{
			name: "short_json_array_silent",
			in:   `[{"id": 1, "name": "gw"}]`,
			want: "",
		},
		{
			name: "multiline_json_object_silent",
			in:   "{\n  \"action\": \"restart\",\n  \"service\": \"nginx\"\n}",
			want: "",
		},
		{
			name: "two_word_intro_stub_before_json_block_silent",
			in:   "Response payload:\n{\n  \"a\": 1,\n  \"b\": [2, 3]\n}",
			want: "",
		},
		{
			name: "prose_before_and_after_unfenced_json_keeps_only_prose",
			in:   "Let me inspect the health response first:\n{\n  \"status\": \"degraded\",\n  \"brace\": \"}\"\n}\nChecking the upstream logs next.",
			want: "Let me inspect the health response first: Checking the upstream logs next.",
		},
		{
			name: "short_unfenced_unified_diff_silent",
			in:   "--- a/foo.go\n+++ b/foo.go\n@@ -1,2 +1,2 @@\n-oldCall()\n+newCall()",
			want: "",
		},
		{
			name: "full_unfenced_git_diff_silent",
			in:   "diff --git a/foo.go b/foo.go\nindex 1234567..89abcdef 100644\n--- a/foo.go\n+++ b/foo.go\n@@ -10,4 +10,4 @@ func run() {\n \tctx := context.Background()\n-\toldCall(ctx)\n+\tnewCall(ctx)\n }",
			want: "",
		},
		{
			name: "prose_plus_unfenced_diff_speaks_only_prose",
			in:   "Applying a targeted patch to the handler now:\ndiff --git a/foo.go b/foo.go\nindex 1234567..89abcdef 100644\n--- a/foo.go\n+++ b/foo.go\n@@ -10,4 +10,4 @@\nctx := context.Background()\n-oldCall(ctx)\n+newCall(ctx)\n}",
			want: "Applying a targeted patch to the handler now.",
		},
		{
			name: "four_backtick_nested_fence_silent",
			in:   "````md\nHere is an example:\n```sh\nrm -rf /important\n```\n````",
			want: "",
		},
		{
			name: "four_backtick_fence_does_not_close_on_info_string",
			in:   "````md\n````notaclose\nsecret code\n````",
			want: "",
		},
		{
			name: "two_column_gfm_table_without_outer_pipes_silent",
			in:   "Header A | Header B\n--- | ---\n1 | 2\n3 | 4",
			want: "",
		},
		{
			name: "prose_around_outer_pipeless_gfm_table_speaks_only_prose",
			in:   "Checked the port mapping:\n\nService | Port\n:--- | ---:\napi | 8080\n\nProbing the health endpoint next.",
			want: "Checked the port mapping: Probing the health endpoint next.",
		},
		{
			name: "trailing_partial_pause_marker_below_max_runes_stripped",
			in:   "Let me check the logs <p:50",
			want: "Let me check the logs",
		},
		{
			name: "inline_html_tags_stripped_cleanly",
			in:   "Checking <code>serveEnter</code> and <b>auth</b> next.",
			want: "Checking serveEnter and auth next.",
		},
		{
			name: "two_word_backtick_identifier_cue_preserved",
			in:   "Inspecting `serveEnter`.",
			want: "Inspecting serveEnter.",
		},
		{
			name: "one_word_stub_with_multitoken_inline_code_still_silent",
			in:   "Running `go test -race ./...`.",
			want: "",
		},
		{
			name: "leading_markdown_link_not_mistaken_for_json_array",
			in:   "[the build log](https://ci.example/1) shows a timeout on port 8080.",
			want: "the build log shows a timeout on port 8080.",
		},
		{
			name: "fast_path_wordless_dashes_silent",
			in:   "---",
			want: "",
		},
		{
			name: "fast_path_wordless_ellipsis_silent",
			in:   "...",
			want: "",
		},
		{
			name: "fast_path_wordless_emoji_silent",
			in:   "👍",
			want: "",
		},
		{
			name: "trailing_double_colon_cpp_namespace_preserved_fast_path",
			in:   "Checking C++ namespace std::",
			want: "Checking C++ namespace std::",
		},
		{
			name: "trailing_double_colon_cpp_namespace_preserved_slow_path",
			in:   "Checking C++ namespace std::\n```cpp\nint x = 1;\n```",
			want: "Checking C++ namespace std::",
		},
		{
			name: "trailing_colon_after_ellipsis_no_fourth_dot",
			in:   "Checking the test output...:",
			want: "Checking the test output...",
		},
		{
			name: "trailing_colon_after_period_no_double_dot",
			in:   "Checking the logs first.:",
			want: "Checking the logs first.",
		},
		{
			name: "trailing_colon_after_question_or_exclamation_preserved",
			in:   "Did the shader compile cleanly?:",
			want: "Did the shader compile cleanly?",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanInterimSpokenText(tc.in, chatty); got != tc.want {
				t.Fatalf("cleanInterimSpokenText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// cleanVoiceTagTextLimits directly strips trailing partial <p:... even below
	// maxRunes and strips stray '<' without breaking valid <p:500> markers.
	if got := cleanVoiceTagText("Checking twenty-four logs <p:50"); got != "Checking twenty-four logs" {
		t.Fatalf("cleanVoiceTagText partial pause = %q", got)
	}
	if got := cleanVoiceTagText("Checking <code>serveEnter</code> <p:500> next."); got != "Checking code serveEnter /code <p:500> next." && strings.Contains(got, "<code") {
		t.Fatalf("cleanVoiceTagText leaked raw '<code': %q", got)
	}
	if !strings.Contains(cleanVoiceTagText("Great! <p:500> Done."), "<p:500>") {
		t.Fatalf("cleanVoiceTagText broke valid <p:500>")
	}

	// Short kickoff must not suppress a much longer final wrap-up whose content
	// words are predominantly new.
	if isRedundantFollowupSpeech(
		"Checking nginx TLS certificate.",
		"All fixed! The nginx TLS certificate had expired yesterday because the systemd renewal timer was disabled, so I restarted it and verified HTTPS.",
	) {
		t.Fatal("comprehensive final wrap-up wrongly marked redundant against 4-word interim kickoff")
	}

	// Wordless consecutive duplicate cues (e.g. emoji or punctuation cues) are
	// suppressed when identical, while distinct wordless or word-bearing cues pass.
	if !isConsecutiveDuplicateSpoken([]string{"👍"}, "👍") {
		t.Fatal("expected identical emoji cues to be treated as consecutive duplicate")
	}
	if !isConsecutiveDuplicateSpoken([]string{"👍"}, "👍 <p:200>") {
		t.Fatal("expected identical emoji cue with pause tag to be treated as consecutive duplicate")
	}
	if !isConsecutiveDuplicateSpoken([]string{"..."}, "...") {
		t.Fatal("expected identical punctuation cues to be treated as consecutive duplicate")
	}
	if isConsecutiveDuplicateSpoken([]string{"👍"}, "🎉") {
		t.Fatal("distinct emoji cues must not be treated as consecutive duplicate")
	}
	if isConsecutiveDuplicateSpoken([]string{"👍"}, "All green.") {
		t.Fatal("emoji followed by word cue must not be treated as consecutive duplicate")
	}
}

func TestChattyNoSkipRealUserEightAndFifteenStepTurns(t *testing.T) {
	chatty := voicestyle.Resolve(voicestyle.Chatty, "")

	rawEight := []string{
		"Mesh tessellated (18,432 vertices, 33,856 triangles). Now the 3D renderer that draws it and feeds it to the shader as a texture:",
		"Let me clean up that buffer-reference hack — keep the buffers in closure scope instead:",
		"Fixing a generator bug in the codegen — quick retry:",
		"That screenshot looks identical to the previous failure — likely a cached page. Let me bust the cache and check the real error:",
		"The shader comment contains backticks that break the JS template literal — escaping them in the test generator:",
		"The screenshot timed out — likely the heavier shader is still compiling on software WebGL. Let me check its state:",
		"The preview bounced back to the main page — retaking the screenshot on the test page:",
		"The preset is live. Now verifying it compiles inside the actual playground app:",
	}
	wantEight := []string{
		"Mesh tessellated (18,432 vertices, 33,856 triangles). Now the 3D renderer that draws it and feeds it to the shader as a texture.",
		"Let me clean up that buffer-reference hack — keep the buffers in closure scope instead.",
		"Fixing a generator bug in the codegen — quick retry.",
		"That screenshot looks identical to the previous failure — likely a cached page. Let me bust the cache and check the real error.",
		"The shader comment contains backticks that break the JS template literal — escaping them in the test generator.",
		"The screenshot timed out — likely the heavier shader is still compiling on software WebGL. Let me check its state.",
		"The preview bounced back to the main page — retaking the screenshot on the test page.",
		"The preset is live. Now verifying it compiles inside the actual playground app.",
	}

	// 1. Verify cleanInterimSpokenText preserves every one of the 8 real lines
	// without dropping or truncating numbers with commas, parens, em-dashes,
	// "backticks", "JS", or "WebGL", while turning trailing ':' into '.'.
	for i, raw := range rawEight {
		if got := cleanInterimSpokenText(raw, chatty); got != wantEight[i] {
			t.Fatalf("cleanInterimSpokenText(line %d) = %q, want %q", i+1, got, wantEight[i])
		}
	}

	// 2. End-to-end 8-tool-call Chatty turn + final wrap-up (+ exact consecutive
	// repeat suppression check): ALL 8 real lines + final wrap-up MUST speak!
	t.Run("eight_real_user_lines_plus_consecutive_repeat_and_final_wrapup", func(t *testing.T) {
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-chatty-8", "chatty-8")
		bot := env.addBot("bot-chatty-8", pod.ID, "chatty-8")
		env.engine.deps.Cfg.TTSBaseURL = ""
		env.engine.deps.Cfg.CaramelBaseURL = "http://10.13.17.12:63983"
		bot.TTSEnabled = true
		bot.TTSVoice = "caramel-2-female"
		bot.TTSStyle = voicestyle.Chatty
		if _, err := env.store.UpdateBot(ctx, bot); err != nil {
			t.Fatalf("UpdateBot: %v", err)
		}

		finalWrap := "All set! The tessellated 3D mesh renderer and WebGL shader preset are live and verified end to end inside the playground."
		var resps []model.ChatResponse
		for i, line := range rawEight {
			resps = append(resps, model.ChatResponse{
				Content:   line,
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo step"}`)},
			})
			// Inject an exact consecutive duplicate right after step 3 (even with '.' instead of ':')
			// and verify it IS suppressed while all 8 real updates speak.
			if i == 2 {
				resps = append(resps, model.ChatResponse{
					Content:   wantEight[2],
					ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo retry-dup"}`)},
				})
			}
		}
		resps = append(resps, model.ChatResponse{Content: finalWrap})
		env.llm.byModel[bot.Model] = resps

		ch, unsub := env.hub.Subscribe()
		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "build 3d shader preset"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		events := collectTurnEvents(t, ch, "verified end to end inside the playground")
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
		if len(interim) != len(wantEight) {
			t.Fatalf("expected all %d real interim lines spoken (consecutive duplicate suppressed), got %d: %+v", len(wantEight), len(interim), interim)
		}
		for i, want := range wantEight {
			if interim[i].Text != want || interim[i].Phase != "interim" || interim[i].Tone != "thinking" {
				t.Fatalf("interim[%d] = %+v, want text=%q phase=interim tone=thinking", i, interim[i], want)
			}
		}
		if fb.Text != finalWrap || fb.Phase != "fallback" {
			t.Fatalf("final wrap-up = %+v, want %q", fb, finalWrap)
		}
	})

	// 3. End-to-end 15-step Chatty turn sharing dense domain vocabulary
	// ("screenshot", "preview", "test", "page", "shader", "generator", "cache")
	// that previously triggered BOTH the 9-cue ceiling AND >=60% fuzzy word-overlap
	// drops, plus a dropped/empty <voice> tag falling back to intermediate prose.
	t.Run("fifteen_step_high_overlap_chatty_turn_speaks_all_fifteen_plus_final", func(t *testing.T) {
		env, ctx := newTestEnv(t)
		pod := env.addPod("pod-chatty-15", "chatty-15")
		bot := env.addBot("bot-chatty-15", pod.ID, "chatty-15")
		env.engine.deps.Cfg.TTSBaseURL = "http://phonon:8880/v1"
		bot.TTSEnabled = true
		bot.TTSVoice = "Harper"
		bot.TTSStyle = voicestyle.Chatty
		if _, err := env.store.UpdateBot(ctx, bot); err != nil {
			t.Fatalf("UpdateBot: %v", err)
		}

		type stepSpec struct {
			raw  string
			want string
		}
		fifteen := []stepSpec{
			{
				raw:  "Inspecting the existing playground shader preset layout and preview harness:",
				want: "Inspecting the existing playground shader preset layout and preview harness.",
			},
			{
				// Shares >=60% content words ("preview", "screenshot", "test", "page") with real line #7!
				raw:  "Let me check the preview screenshot on the test page:",
				want: "Let me check the preview screenshot on the test page.",
			},
			{
				raw:  rawEight[0],
				want: wantEight[0],
			},
			{
				raw:  rawEight[1],
				want: wantEight[1],
			},
			{
				raw:  rawEight[2],
				want: wantEight[2],
			},
			{
				// Empty/pause-only <voice> tag before valid intermediate prose: actor.go:554
				// must still speak the valid intermediate prose!
				raw:  "<voice><p:500></voice>\n\nRebuilding the shader bundle and reloading the test page preview:",
				want: "Rebuilding the shader bundle and reloading the test page preview.",
			},
			{
				raw:  rawEight[3],
				want: wantEight[3],
			},
			{
				// Explicit <voice> tag + file path outside <voice> sharing >=60% content words
				// with step 2 ("preview", "screenshot", "test", "page"): must NOT be dropped mid-stream!
				raw:  "<voice>Opening a fresh preview screenshot on the test page now.</voice>\n\nSaving `/workspace/screenshots/test-page.png`.",
				want: "Opening a fresh preview screenshot on the test page now.",
			},
			{
				raw:  rawEight[4],
				want: wantEight[4],
			},
			{
				raw:  rawEight[5],
				want: wantEight[5],
			},
			{
				raw:  rawEight[6],
				want: wantEight[6],
			},
			{
				raw:  "WebGL compilation finished — checking frame timing and uniform bindings:",
				want: "WebGL compilation finished — checking frame timing and uniform bindings.",
			},
			{
				raw:  "Wiring the new preset thumbnail into the gallery manifest:",
				want: "Wiring the new preset thumbnail into the gallery manifest.",
			},
			{
				raw:  rawEight[7],
				want: wantEight[7],
			},
			{
				raw:  "Running the full headless browser regression suite across all presets:",
				want: "Running the full headless browser regression suite across all presets.",
			},
		}

		// Sanity-prove that the old whole-turn fuzzy filter WOULD have falsely dropped
		// line #7 ("The preview bounced back to the main page — retaking the screenshot on the test page.")
		// against step 2 ("Let me check the preview screenshot on the test page.")!
		if !isRedundantFollowupSpeech(fifteen[1].want, wantEight[6]) {
			t.Fatalf("expected old fuzzy filter to overlap >=60%% between %q and %q", fifteen[1].want, wantEight[6])
		}

		finalWrap := "Everything passed! All fifteen build and verification steps completed, and the new 3D WebGL preset is rendering smoothly in the playground."
		var resps []model.ChatResponse
		for _, st := range fifteen {
			resps = append(resps, model.ChatResponse{
				Content:   st.raw,
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo step"}`)},
			})
		}
		resps = append(resps, model.ChatResponse{Content: finalWrap})
		env.llm.byModel[bot.Model] = resps

		ch, unsub := env.hub.Subscribe()
		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "run 15-step build"); err != nil {
			t.Fatalf("SendUserMessage: %v", err)
		}
		events := collectTurnEvents(t, ch, "rendering smoothly in the playground")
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
		if len(interim) != 15 {
			t.Fatalf("expected all 15 interim steps spoken, got %d: %+v", len(interim), interim)
		}
		for i, st := range fifteen {
			if interim[i].Text != st.want {
				t.Fatalf("interim[%d] = %q, want %q", i, interim[i].Text, st.want)
			}
		}
		if fb.Text != finalWrap || fb.Phase != "fallback" {
			t.Fatalf("final wrap-up = %+v, want %q", fb, finalWrap)
		}

		// Verify that when an explicit non-empty <voice> tag on a Chatty tool step
		// is suppressed as an exact consecutive duplicate alongside path-bearing
		// body prose, cleanInterimSpokenText does NOT fall through and speak the
		// mangled chat body aloud (while pause-only <voice><p:500></voice> in
		// step 6 above still fell back cleanly because len(iterSpoken) == 0).
		persistedBeforeDupVoice, err := env.store.ListSpeechEvents(ctx, bot.ID, 0, 100)
		if err != nil {
			t.Fatalf("ListSpeechEvents before dup voice: %v", err)
		}
		env.llm.byModel[bot.Model] = []model.ChatResponse{
			{
				Content:   "<voice>Checking the build logs now.</voice>\n\nChecking `/workspace/build.log`.",
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo step1"}`)},
			},
			{
				Content:   "<voice>Checking the build logs now.</voice>\n\nChecking the build logs in `/workspace/build.log` (attempt 2):",
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo step2"}`)},
			},
			{
				Content: "The build finished cleanly with zero warnings.",
			},
		}
		chDup, unsubDup := env.hub.Subscribe()
		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "dup voice tag check"); err != nil {
			t.Fatalf("SendUserMessage dup voice: %v", err)
		}
		eventsDup := collectTurnEvents(t, chDup, "zero warnings")
		fbDup, _ := waitForTTSSpeakPhase(t, chDup, "fallback")
		unsubDup()

		var interimDup []model.TTSSpeakPayload
		for _, ev := range eventsDup {
			if ev.Type == "tts_speak" {
				p := ev.Payload.(model.TTSSpeakPayload)
				if p.Phase != "fallback" {
					interimDup = append(interimDup, p)
				}
			}
		}
		if len(interimDup) != 1 || interimDup[0].Text != "Checking the build logs now." {
			t.Fatalf("expected suppressed duplicate <voice> step NOT to scrape body prose, got %+v", interimDup)
		}
		if fbDup.Text != "The build finished cleanly with zero warnings." {
			t.Fatalf("unexpected final fallback after dup voice turn: %+v", fbDup)
		}
		persistedAfterDupVoice, err := env.store.ListSpeechEvents(ctx, bot.ID, 0, 100)
		if err != nil || len(persistedAfterDupVoice) != len(persistedBeforeDupVoice)+2 {
			t.Fatalf("persisted speech count = %d (want %d), err=%v", len(persistedAfterDupVoice), len(persistedBeforeDupVoice)+2, err)
		}

		// Also verify final wrap-ups STILL suppress parroting an opening cue via
		// isRedundantSpoken (both the inline <voice> cue and the async post-turn
		// fallback summary pass when the body matches the parroted <voice>).
		reqsBeforeParrot := len(env.llm.requestsFor(bot.Model))
		persistedBeforeParrot := len(persistedAfterDupVoice)
		env.llm.byModel[bot.Model] = []model.ChatResponse{
			{
				Content:   "Checking the nginx configuration and service logs now.",
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo check"}`)},
			},
			{
				Content:   "Inspecting the systemd timer unit.",
				ToolCalls: []model.ToolCall{toolCall("bash", `{"command":"echo timer"}`)},
			},
			{
				Content: "<voice>I checked the nginx configuration and service logs.</voice>\n\n# Report\n\nChecked the nginx configuration and service logs.",
			},
			{
				// Response for async summarizeForFallbackSpeech pass on the # Report reply.
				Content: "Checked the nginx configuration and service logs.",
			},
		}
		ch2, unsub2 := env.hub.Subscribe()
		if _, err := env.engine.SendUserMessage(ctx, bot.ID, "ryan", "parrot final check"); err != nil {
			t.Fatalf("SendUserMessage parrot: %v", err)
		}
		events2 := collectTurnEvents(t, ch2, "Checked the nginx configuration and service logs.")
		// Wait for the async spawnFallbackTTSSummary goroutine's LLM summarizer
		// request (4th LLM call of this turn) to complete and drain any events.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if len(env.llm.requestsFor(bot.Model)) >= reqsBeforeParrot+4 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(40 * time.Millisecond)
		for draining := true; draining; {
			select {
			case ev := <-ch2:
				events2 = append(events2, ev)
			default:
				draining = false
			}
		}
		unsub2()

		var spoken2 []model.TTSSpeakPayload
		for _, ev := range events2 {
			if ev.Type == "tts_speak" {
				spoken2 = append(spoken2, ev.Payload.(model.TTSSpeakPayload))
			}
		}
		if len(spoken2) != 2 {
			t.Fatalf("expected 2 interim cues and suppressed parroted final <voice>/fallback, got %d: %+v", len(spoken2), spoken2)
		}
		persistedAfterParrot, err := env.store.ListSpeechEvents(ctx, bot.ID, 0, 100)
		if err != nil || len(persistedAfterParrot) != persistedBeforeParrot+2 {
			t.Fatalf("persisted speech events after parroted final = %d (want %d), err=%v", len(persistedAfterParrot), persistedBeforeParrot+2, err)
		}
	})
}
