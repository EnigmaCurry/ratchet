package server_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestArchiveNotesDroppedEvents: both ways to archive a bot drop its queued events
// and those of its tasks, and show the notes in open browsers. Deleting takes the
// events with it.
func TestArchiveNotesDroppedEvents(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ name, method, path string }{
		{"archive", http.MethodPost, "/archive"},
		{"settings", http.MethodPut, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newTaskTestEnv(t)
			pod, err := env.st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
			if err != nil {
				t.Fatal(err)
			}
			bot, err := env.st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "B"})
			if err != nil {
				t.Fatal(err)
			}
			task, err := env.st.CreateTask(ctx, model.Bot{ParentBotID: bot.ID, TaskTitle: "t"})
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{bot.ID, bot.ID, task.ID} {
				if _, err := env.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: id}); err != nil {
					t.Fatal(err)
				}
			}
			path := "/api/bots/" + bot.ID
			if rec := env.do(t, c.method, path+c.path, `{"archived":true}`); rec.Code != http.StatusOK {
				t.Fatalf("archive = %d: %s", rec.Code, rec.Body)
			}
			shown := map[string]string{}
			for _, ev := range env.hub.events() {
				if ev.Type == "message_created" {
					shown[ev.BotID] += ev.Payload.(model.Message).Content
				}
			}
			if len(shown) != 2 || !strings.Contains(shown[bot.ID], "2 waiting events") || !strings.Contains(shown[task.ID], "1 waiting event was") {
				t.Errorf("notes shown = %q", shown)
			}
			if rec := env.do(t, http.MethodPost, path+"/archive", `{"archived":false}`); rec.Code != http.StatusOK {
				t.Fatalf("unarchive = %d: %s", rec.Code, rec.Body)
			}
			if ids, _ := env.st.ListBotsWithPendingMailbox(ctx); len(ids) != 0 {
				t.Errorf("pending after unarchive: %v", ids)
			}
		})
	}
}
