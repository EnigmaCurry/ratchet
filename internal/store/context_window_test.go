package store

import (
	"context"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestMigrateLegacyContextWindowOnlyTouchesOldDefaultOnce(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	p := mustCreatePod(t, s, "infra")
	ids := map[int]string{}
	for i, w := range []int{32768, 0, 65536, 131072} {
		b, err := s.CreateBot(ctx, model.Bot{PodID: p.ID, Name: []string{"legacy", "unset", "custom", "big"}[i], ContextWindow: w})
		if err != nil {
			t.Fatalf("create bot: %v", err)
		}
		ids[w] = b.ID
	}
	n, err := s.MigrateLegacyContextWindow(ctx, 262144)
	if err != nil || n != 2 {
		t.Fatalf("migrate: n=%d err=%v, want 2", n, err)
	}
	want := map[int]int{32768: 262144, 0: 262144, 65536: 65536, 131072: 131072}
	for old, id := range ids {
		b, err := s.GetBot(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if b.ContextWindow != want[old] {
			t.Fatalf("bot with %d now %d, want %d", old, b.ContextWindow, want[old])
		}
	}
	// A bot set to 32768 on purpose after the migration keeps it.
	b, _ := s.GetBot(ctx, ids[65536])
	b.ContextWindow = 32768
	if _, err := s.UpdateBot(ctx, b); err != nil {
		t.Fatalf("update: %v", err)
	}
	n, err = s.MigrateLegacyContextWindow(ctx, 262144)
	if err != nil || n != 0 {
		t.Fatalf("second migrate: n=%d err=%v, want 0", n, err)
	}
	if b, _ := s.GetBot(ctx, ids[65536]); b.ContextWindow != 32768 {
		t.Fatalf("re-run migration overwrote a deliberate 32768: %d", b.ContextWindow)
	}
}

func TestCheckpointCreatedAtRoundTrips(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	p := mustCreatePod(t, s, "infra")
	b, err := s.CreateBot(ctx, model.Bot{PodID: p.ID, Name: "coder"})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 20, 10, 30, 0, 123456789, time.UTC)
	cp, err := s.CreateCheckpoint(ctx, model.Checkpoint{BotID: b.ID, SummaryMarkdown: "s", CreatedAt: at})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.GetCheckpoint(ctx, cp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(at) {
		t.Fatalf("GetCheckpoint CreatedAt = %v, want %v", got.CreatedAt, at)
	}
	list, err := s.ListCheckpoints(ctx, b.ID)
	if err != nil || len(list) != 1 || !list[0].CreatedAt.Equal(at) {
		t.Fatalf("ListCheckpoints = %+v, %v", list, err)
	}
}
