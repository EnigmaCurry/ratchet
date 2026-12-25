package server_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/matrix"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// archiveSteps notes the approvals that are cancelled and the Matrix rooms looked up.
type archiveSteps struct{ cancelled, rooms []string }

type approvalActor struct {
	*fakeActor
	steps *archiveSteps
}

func (a approvalActor) ResolveBashApproval(context.Context, string, string, string, model.BashApprovalActionRequest, bool) (model.BashApprovalActionResponse, error) {
	return model.BashApprovalActionResponse{}, nil
}
func (a approvalActor) SweepPodExpiredApprovals(context.Context, string) int { return 0 }
func (a approvalActor) CancelApprovedBashApprovalsForPod(context.Context, string, string) int {
	return 0
}
func (a approvalActor) CancelBotBashApprovals(_ context.Context, botID, _ string) int {
	a.steps.cancelled = append(a.steps.cancelled, botID)
	return 0
}

type roomStore struct {
	*store.SQLiteStore
	steps *archiveSteps
}

func (s roomStore) GetMatrixRoom(ctx context.Context, botID string) (model.MatrixRoom, error) {
	s.steps.rooms = append(s.steps.rooms, botID)
	return s.SQLiteStore.GetMatrixRoom(ctx, botID)
}

// TestArchiveEndsBotBothWays: the archive button and the settings do the same: they
// cancel the bot's approvals, tell Matrix, and leave the bot sleeping.
func TestArchiveEndsBotBothWays(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ name, method, path string }{
		{"archive", http.MethodPost, "/archive"},
		{"settings", http.MethodPut, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newTaskTestEnv(t)
			steps := &archiveSteps{}
			env.srv = server.New(server.Deps{
				Cfg: env.cfg, Store: env.st, Sandbox: env.sb, Hub: env.hub,
				Actor:          approvalActor{env.fa, steps},
				Matrix:         matrix.New(config.Config{}, roomStore{env.st, steps}, nil, nil),
				AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext,
			})
			pod, err := env.st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
			if err != nil {
				t.Fatal(err)
			}
			bot, err := env.st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", DisplayName: "B", State: model.BotStateWaitingInput})
			if err != nil {
				t.Fatal(err)
			}
			if rec := env.do(t, c.method, "/api/bots/"+bot.ID+c.path, `{"archived":true}`); rec.Code != http.StatusOK {
				t.Fatalf("archive = %d: %s", rec.Code, rec.Body)
			}
			if want := []string{bot.ID}; !slices.Equal(steps.cancelled, want) || !slices.Equal(steps.rooms, want) {
				t.Errorf("approvals cancelled for %v, Matrix told about %v; want the bot once each", steps.cancelled, steps.rooms)
			}
			if got, _ := env.st.GetBot(ctx, bot.ID); got.State != model.BotStateSleeping {
				t.Errorf("state = %q, want sleeping", got.State)
			}
		})
	}
}

// staleStore still shows an archived bot as it was before.
type staleStore struct{ *store.SQLiteStore }

func (s staleStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	bot, err := s.SQLiteStore.GetBot(ctx, id)
	bot.Archived = false
	return bot, err
}

// TestWebhookRacesArchive: a webhook whose bot is archived while it is taken in gets
// the same answer as one that comes later.
func TestWebhookRacesArchive(t *testing.T) {
	ctx := context.Background()
	env := newTaskTestEnvWithStore(t, func(st *store.SQLiteStore) model.Store { return staleStore{st} })
	pod, err := env.st.CreatePod(ctx, model.Pod{Slug: "p", DisplayName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := env.st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b", Archived: true})
	if err != nil {
		t.Fatal(err)
	}
	sealWithTestKey(t, env.st)
	if _, err := env.st.CreateWebhook(ctx, model.Webhook{Slug: "hook", PodID: pod.ID, TargetBotID: bot.ID, SecretMode: "bearer", SecretValue: "a-secret-for-tests", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if rec := env.do(t, http.MethodPost, "/api/webhooks/hook", `{}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "archived") {
		t.Errorf("webhook = %d: %s, want 409", rec.Code, rec.Body)
	}
}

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
			if _, err := env.st.CreateSchedule(ctx, model.Schedule{BotID: bot.ID, Kind: "once", NextRunAt: time.Now().Add(-time.Hour), Enabled: true}); err != nil {
				t.Fatal(err)
			}
			if rec := env.do(t, c.method, path+c.path, `{"archived":false}`); rec.Code != http.StatusOK {
				t.Fatalf("unarchive = %d: %s", rec.Code, rec.Body)
			}
			if !slices.ContainsFunc(env.hub.events(), func(ev model.SSEEvent) bool {
				m, ok := ev.Payload.(model.Message)
				return ok && ev.Type == "message_created" && strings.Contains(m.Content, "Unarchived: 1 timer ")
			}) {
				t.Error("the note about the missed timer was not shown")
			}
			if ids, _ := env.st.ListBotsWithPendingMailbox(ctx); len(ids) != 0 {
				t.Errorf("pending after unarchive: %v", ids)
			}
		})
	}
}
