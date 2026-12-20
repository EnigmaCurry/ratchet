package compaction

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// TestTurnGapWithCheckpointFromStore runs the turn gap on a checkpoint and
// transcript loaded from SQLite, as the actor does, so a checkpoint that
// loses its CreatedAt on the way back fails here.
func TestTurnGapWithCheckpointFromStore(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer st.Close()
	pod, err := st.CreatePod(ctx, model.Pod{Slug: "infra"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "coder", ContextWindow: 100000})
	if err != nil {
		t.Fatal(err)
	}
	made := time.Now().UTC()
	appendMsg := func(role string, tokens int, at time.Time) model.Message {
		m, err := st.AppendMessage(ctx, model.Message{BotID: bot.ID, PodID: pod.ID, Role: role, Content: strings.Repeat("x", tokens*4), CreatedAt: at})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	// The kept tail (one turn) predates the checkpoint.
	appendMsg("user", 14000, made.Add(-2*time.Minute))
	last := appendMsg("assistant", 14000, made.Add(-time.Minute))
	cp, err := st.CreateCheckpoint(ctx, model.Checkpoint{BotID: bot.ID, CoveredThroughSeq: last.Seq - 2, SummaryMarkdown: "s", CreatedAt: made})
	if err != nil {
		t.Fatal(err)
	}
	// One new turn after it.
	appendMsg("user", 14000, made.Add(time.Minute))
	appendMsg("assistant", 14000, made.Add(2*time.Minute))

	loaded, err := st.GetCheckpoint(ctx, cp.ID)
	if err != nil {
		t.Fatal(err)
	}
	recent, err := st.ListMessagesAfterSeq(ctx, bot.ID, loaded.CoveredThroughSeq)
	if err != nil {
		t.Fatal(err)
	}
	c := NewCompactor(st, nil, 80, 50, 100000)
	ov := model.PromptOverhead{MaxTokens: 1}
	// 56000 estimated: give it a smaller window so it sits between the high
	// watermark and the gap bypass.
	bot.ContextWindow = 68000 // budget 67999, high 54399, bypass 61199
	if c.ShouldCompact(bot, &loaded, recent, "", ov) {
		t.Fatal("one user turn since the stored checkpoint: the gap must hold")
	}
	appendMsg("user", 10, made.Add(3*time.Minute))
	recent, _ = st.ListMessagesAfterSeq(ctx, bot.ID, loaded.CoveredThroughSeq)
	if !c.ShouldCompact(bot, &loaded, recent, "", ov) {
		t.Fatal("two user turns since the stored checkpoint")
	}
}
