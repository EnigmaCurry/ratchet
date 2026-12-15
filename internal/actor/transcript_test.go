package actor

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// ---------------------------------------------------------------------------
// Live repro: a password table hidden past the preview window must stay
// visible through match-centered previews, and be fully readable via seq/full.
// ---------------------------------------------------------------------------

func TestReadTaskQueryCentersMatchAndTruncationHint(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "write passwords")

	// >300 runes; the secret sits past the 260-rune preview window.
	body := strings.Repeat("filler ", 50) + "\nComic-book | DrQuinnQuellsQuantumQuirks#3\n" + strings.Repeat("end ", 20)
	saved, err := env.store.AppendMessage(ctx, model.Message{BotID: task.ID, PodID: pod.ID, Role: "assistant", Content: body})
	if err != nil {
		t.Fatal(err)
	}
	if len([]rune(body)) <= 300 {
		t.Fatalf("test body too short: %d runes", len([]rune(body)))
	}

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: parent}

	// read_task(query="DrQuinn") preview centers around the match and flags truncation.
	out, err := env.engine.toolReadTask(tc, map[string]any{"task_id": task.ID, "query": "DrQuinn"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "DrQuinnQuellsQuantumQuirks#3") {
		t.Fatalf("preview hid the matching text: %q", out)
	}
	if !strings.Contains(out, "truncated:") || !strings.Contains(out, "full=true") {
		t.Fatalf("preview missing truncation hint: %q", out)
	}
	if !strings.Contains(out, fmt.Sprintf("seq=%d", saved.Seq)) {
		t.Fatalf("preview missing seq hint: %q", out)
	}
	if !utf8.ValidString(out) {
		t.Fatalf("preview not valid UTF-8: %q", out)
	}

	// read_task(full=true) returns the complete newline-preserving body.
	full, err := env.engine.toolReadTask(tc, map[string]any{"task_id": task.ID, "full": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full, body) {
		t.Fatalf("full read did not return the complete body: %q", full)
	}

	// read_task(seq=...) reads the single message in full with newlines intact.
	seqOut, err := env.engine.toolReadTask(tc, map[string]any{"task_id": task.ID, "seq": int(saved.Seq)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seqOut, body) {
		t.Fatalf("seq read did not return the complete body: %q", seqOut)
	}
	if !strings.Contains(seqOut, "\nComic-book | DrQuinnQuellsQuantumQuirks#3\n") {
		t.Fatalf("seq read did not preserve newlines: %q", seqOut)
	}
}

// ---------------------------------------------------------------------------
// search_transcript: substring fallback, special chars, seq/full/range reads.
// ---------------------------------------------------------------------------

func TestSearchTranscriptSubstringFallbackAndSpecialChars(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "worker")

	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "the quick brown fox"})
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "password: DrQuinnQuellsQuantumQuirks#3"})
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "the password is foo#3 secret"})
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "assistant", Content: "alpha\nbeta\ngamma"})

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot}

	// camelCase substring "DrQuinn" is missed by whole-token FTS but found by fallback.
	out, err := env.engine.toolSearchTranscript(*tc, map[string]any{"query": "DrQuinn"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "DrQuinnQuellsQuantumQuirks#3") {
		t.Fatalf("substring fallback missed camelCase match: %q", out)
	}

	// Special characters (foo#3) must not blow up and are found via fallback.
	out, err = env.engine.toolSearchTranscript(*tc, map[string]any{"query": "foo#3"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "foo#3") {
		t.Fatalf("special-char query missed match: %q", out)
	}

	// seq reads one message in full with newlines preserved.
	seqOut, err := env.engine.toolSearchTranscript(*tc, map[string]any{"seq": 4})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seqOut, "alpha\nbeta\ngamma") {
		t.Fatalf("seq read did not preserve newlines: %q", seqOut)
	}

	// full=true returns full, newline-preserving bodies.
	full, err := env.engine.toolSearchTranscript(*tc, map[string]any{"full": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full, "alpha\nbeta\ngamma") {
		t.Fatalf("full read did not preserve newlines: %q", full)
	}

	// start_seq/end_seq narrows the range.
	rng, err := env.engine.toolSearchTranscript(*tc, map[string]any{"start_seq": 2, "end_seq": 3})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rng, "the quick brown fox") {
		t.Fatalf("range leaked a message below start_seq: %q", rng)
	}
	if strings.Contains(rng, "alpha") {
		t.Fatalf("range leaked a message above end_seq: %q", rng)
	}
	if !strings.Contains(rng, "DrQuinnQuellsQuantumQuirks#3") || !strings.Contains(rng, "foo#3") {
		t.Fatalf("range missing expected messages: %q", rng)
	}
}

func TestSearchTranscriptDedupesFTSAndFallback(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "worker")

	// Both messages contain the whole token "production", so FTS and the
	// substring fallback would each return them; the merge must not duplicate.
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "production outage"})
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "production server"})

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot}
	out, err := env.engine.toolSearchTranscript(*tc, map[string]any{"query": "production", "limit": 10})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "#1 [") != 1 || strings.Count(out, "#2 [") != 1 {
		t.Fatalf("dedup failed (expected each seq exactly once): %q", out)
	}
}

func TestSearchTranscriptQuerySaturatedLimitIsAscending(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	bot := env.addBot("bot-1", pod.ID, "worker")

	// Three messages share the whole token "match"; the real (and fake) FTS
	// returns them newest-first, so a saturated limit must still come back in
	// ascending seq order.
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "match one"})
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "match two"})
	env.store.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: "user", Content: "match three"})

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: bot}
	out, err := env.engine.toolSearchTranscript(*tc, map[string]any{"query": "match", "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(out, "#2 [") < 0 || strings.Index(out, "#3 [") < 0 {
		t.Fatalf("expected newest two matches (seq 2 and 3), got %q", out)
	}
	if strings.Index(out, "#2 [") > strings.Index(out, "#3 [") {
		t.Fatalf("saturated FTS results not ascending: %q", out)
	}
	if strings.Contains(out, "#1 [") {
		t.Fatalf("saturated limit should drop the oldest match: %q", out)
	}
}

func TestMatchSpanTrimsQuotes(t *testing.T) {
	runes := []rune("the quick brown fox")
	if start, length := matchSpan(runes, `"quick"`); start != 4 || length != 5 {
		t.Fatalf("quoted token matchSpan = (%d, %d), want (4, 5)", start, length)
	}
	if start, _ := matchSpan(runes, `"quick fox"`); start < 0 {
		t.Fatalf("quoted phrase token not matched")
	}
}

// ---------------------------------------------------------------------------
// read_parent_history: seq + full.
// ---------------------------------------------------------------------------

func TestReadParentHistorySeqAndFull(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "do a thing")

	body := "parent line one\nparent line two"
	saved, err := env.store.AppendMessage(ctx, model.Message{BotID: parent.ID, PodID: pod.ID, Role: "user", Content: body})
	if err != nil {
		t.Fatal(err)
	}

	tc := &toolCtx{engine: env.engine, ctx: ctx, pod: pod, bot: env.engine.effectiveBot(ctx, task)}

	seqOut, err := env.engine.toolReadParentHistory(tc, map[string]any{"seq": int(saved.Seq)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(seqOut, body) {
		t.Fatalf("read_parent_history(seq) did not return full body: %q", seqOut)
	}

	full, err := env.engine.toolReadParentHistory(tc, map[string]any{"full": true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full, body) {
		t.Fatalf("read_parent_history(full) did not return full body: %q", full)
	}
}

// ---------------------------------------------------------------------------
// Rune-safe formatting (multibyte UTF-8) + budget/clamping.
// ---------------------------------------------------------------------------

func TestFormatTranscriptPreviewRuneSafeAndCentered(t *testing.T) {
	body := strings.Repeat("あ", 300) + " KEYWORD " + strings.Repeat("🙂", 20)
	msgs := []model.Message{{Seq: 3, Role: "assistant", Sender: "bot", Content: body}}
	out := formatTranscript(msgs, transcriptOptions{query: "keyword"})
	if !utf8.ValidString(out) {
		t.Fatalf("preview not valid UTF-8: %q", out)
	}
	if strings.Contains(out, "\uFFFD") {
		t.Fatalf("preview contains replacement char: %q", out)
	}
	if !strings.Contains(out, "KEYWORD") {
		t.Fatalf("match not centered/visible: %q", out)
	}
	if !strings.Contains(out, "truncated:") {
		t.Fatalf("expected truncation footer: %q", out)
	}
}

func TestFormatTranscriptFullRuneSafeBudget(t *testing.T) {
	body := strings.Repeat("🙂", 60) + " END"
	msgs := []model.Message{{Seq: 7, Role: "assistant", Sender: "bot", Content: body}}

	out := formatTranscript(msgs, transcriptOptions{full: true, maxChars: 30})
	if !utf8.ValidString(out) {
		t.Fatalf("full output not valid UTF-8: %q", out)
	}
	if strings.Contains(out, "\uFFFD") {
		t.Fatalf("full output contains replacement char: %q", out)
	}
	if !strings.Contains(out, "truncated:") || !strings.Contains(out, "max_chars") {
		t.Fatalf("full truncation footer missing: %q", out)
	}
	if !strings.Contains(out, "raise max_chars") {
		t.Fatalf("footer missing raise max_chars hint: %q", out)
	}

	// A generous budget returns the full body intact.
	out2 := formatTranscript(msgs, transcriptOptions{full: true, maxChars: 12000})
	if !strings.Contains(out2, body) {
		t.Fatalf("generous budget did not return the complete body: %q", out2)
	}
}

func TestTranscriptOptionsClampMaxChars(t *testing.T) {
	opts := transcriptOptionsFromArgs(map[string]any{})
	if opts.maxChars != transcriptMaxCharsDefault {
		t.Fatalf("default maxChars = %d, want %d", opts.maxChars, transcriptMaxCharsDefault)
	}
	opts = transcriptOptionsFromArgs(map[string]any{"max_chars": 999999})
	if opts.maxChars != transcriptMaxCharsCap {
		t.Fatalf("maxChars cap = %d, want %d", opts.maxChars, transcriptMaxCharsCap)
	}
	opts = transcriptOptionsFromArgs(map[string]any{"seq": 5})
	if !opts.full {
		t.Fatalf("seq>0 must imply full=true")
	}
}

func TestCenterOnMatchSnippetEllipses(t *testing.T) {
	body := strings.Repeat("a", 1000) + " MATCH " + strings.Repeat("z", 1000)
	runes := []rune(body)
	snippet, shown := centerOnMatch(runes, "match", transcriptPreviewRunes)
	if !strings.HasPrefix(snippet, "...") || !strings.HasSuffix(snippet, "...") {
		t.Fatalf("expected both leading/trailing ellipses: %q", snippet)
	}
	if !strings.Contains(snippet, "MATCH") {
		t.Fatalf("match missing from snippet: %q", snippet)
	}
	if shown != transcriptPreviewRunes {
		t.Fatalf("shown runes = %d, want %d", shown, transcriptPreviewRunes)
	}
	if !utf8.ValidString(snippet) {
		t.Fatalf("snippet not valid UTF-8: %q", snippet)
	}
}

// ---------------------------------------------------------------------------
// Tool schemas expose the new parameters on all three tools.
// ---------------------------------------------------------------------------

func TestTranscriptToolSchemaParams(t *testing.T) {
	env, _ := newTestEnv(t)
	pod := env.addPod("pod-1", "pod1")
	parent := env.addBot("bot-parent", pod.ID, "parent")
	task := env.addTask("task-1", parent.ID, "do a thing")

	assertParams := func(t *testing.T, defs []model.ToolDefinition, name string, want ...string) {
		t.Helper()
		def := findToolDef(defs, name)
		if def == nil {
			t.Fatalf("missing tool %q", name)
		}
		props, _ := def.Function.Parameters["properties"].(map[string]any)
		for _, p := range want {
			if _, ok := props[p]; !ok {
				t.Errorf("%s missing param %q", name, p)
			}
		}
	}

	botDefs := env.engine.toolDefinitions(pod, parent)
	assertParams(t, botDefs, "search_transcript", "seq", "full", "max_chars", "end_seq")
	assertParams(t, botDefs, "read_task", "seq", "full", "max_chars", "end_seq")

	taskDefs := env.engine.toolDefinitions(pod, env.engine.effectiveBot(context.Background(), task))
	assertParams(t, taskDefs, "read_parent_history", "seq", "full", "max_chars", "end_seq")
}

func findToolDef(defs []model.ToolDefinition, name string) *model.ToolDefinition {
	for i := range defs {
		if defs[i].Function.Name == name {
			return &defs[i]
		}
	}
	return nil
}
