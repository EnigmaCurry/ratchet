package main

import (
	"context"
	"crypto/sha256"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

func TestDoctorParkedEvents(t *testing.T) {
	ctx := context.Background()
	cfg := fidoConfig(t)
	check := func(status, part string) {
		t.Helper()
		got, detail := doctorStatus(t, cfg, parkedEventsCheck)
		if got != status || !strings.Contains(detail, part) || strings.Contains(detail, "SECRET") {
			t.Errorf("%s %q; want %s %q", got, detail, status, part)
		}
	}
	check("INFO", "no database yet")
	if _, err := os.Stat(cfg.DBPath); err == nil {
		t.Error("doctor made a database")
	}

	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	park := func(botID, status string) {
		t.Helper()
		if _, err := st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: botID, PodID: "p", EventType: model.EventUserMessage, Payload: []byte(`{"content":"SECRET"}`), Status: status}); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"paused", "one", "two"} {
		if _, err := st.CreateBot(ctx, model.Bot{ID: id, PodID: "p", Name: id}); err != nil {
			t.Fatal(err)
		}
		park(id, model.MailboxPending)
		park(id, model.MailboxPausedHopLimit)
	}
	if err := st.UpsertBotBudgetPause(ctx, model.BotBudgetPause{BotID: "paused", PodID: "p"}); err != nil {
		t.Fatal(err)
	}
	park("paused", model.MailboxPausedBudget)
	check("PASS", "no event waits")

	park("one", model.MailboxPausedBudget)
	check("WARN", "1 event of 1 bot:")
	park("one", model.MailboxPausedBudget)
	park("two", model.MailboxPausedBudget)
	sum := func() [32]byte {
		raw, err := os.ReadFile(cfg.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		return sha256.Sum256(raw)
	}
	before := sum()
	check("WARN", "3 events of 2 bots:")
	if sum() != before {
		t.Error("doctor changed the database")
	}

	// What docs/setup.md says: an archive drops them, and the end of a next pause queues them.
	one, err := st.GetBot(ctx, "one")
	if err != nil {
		t.Fatal(err)
	}
	next := model.BotBudgetPause{BotID: one.ID, PodID: one.PodID, PausedAt: time.Now()}
	if err := st.UpsertBotBudgetPause(ctx, next); err != nil {
		t.Fatal(err)
	}
	if _, ended, err := st.EndBudgetPause(ctx, next); err != nil || !ended {
		t.Fatal(ended, err)
	}
	check("WARN", "1 event of 1 bot:")
	bot, err := st.GetBot(ctx, "two")
	if err != nil {
		t.Fatal(err)
	}
	bot.Archived = true
	if _, err := st.UpdateBot(ctx, bot); err != nil {
		t.Fatal(err)
	}
	check("PASS", "no event waits")
}
