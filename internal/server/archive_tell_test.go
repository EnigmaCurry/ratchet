package server_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
)

type wakingActor struct {
	*fakeActor
	woken []string
}

func (a *wakingActor) WakePendingForPod(_ context.Context, podID string) {
	a.woken = append(a.woken, podID)
}

// TestArchiveWakesWhoWaits: both ways to archive a bot show the notes of those who wait for
// it, and wake them in each of their Pods. To archive one that nobody waits for wakes no
// other Pod.
func TestArchiveWakesWhoWaits(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ name, method, path string }{
		{"archive", http.MethodPost, "/archive"},
		{"settings", http.MethodPut, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := newTaskTestEnv(t)
			act := &wakingActor{fakeActor: env.fa}
			env.srv = server.New(server.Deps{
				Cfg: env.cfg, Store: env.st, Sandbox: env.sb, Hub: env.hub, Actor: act,
				AuthMiddleware: auth.Middleware(env.cfg.AuthUserHeader, ""), UserFromContext: auth.UserFromContext,
			})
			var pods, peers []string
			var bot model.Bot
			for _, slug := range []string{"home", "away", "other"} {
				pod, err := env.st.CreatePod(ctx, model.Pod{Slug: slug})
				if err != nil {
					t.Fatal(err)
				}
				if slug == "home" {
					if bot, err = env.st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "b"}); err != nil {
						t.Fatal(err)
					}
				}
				peer, err := env.st.CreateBot(ctx, model.Bot{PodID: pod.ID, Name: "peer"})
				if err != nil {
					t.Fatal(err)
				}
				pods, peers = append(pods, pod.ID), append(peers, peer.ID)
			}
			for _, id := range peers[:2] {
				if _, err := env.st.EnqueueMailbox(ctx, model.MailboxEvent{BotID: bot.ID, EventType: model.EventBotMessage, Payload: []byte(`{"sender_bot_id":"` + id + `"}`)}); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 { // the second time there is nothing to tell
				if rec := env.do(t, c.method, "/api/bots/"+bot.ID+c.path, `{"archived":true}`); rec.Code != http.StatusOK {
					t.Fatalf("archive = %d: %s", rec.Code, rec.Body)
				}
			}
			slices.Sort(act.woken)
			slices.Sort(pods[:2])
			if !slices.Equal(act.woken, pods[:2]) {
				t.Errorf("woken: %q, want %q", act.woken, pods[:2])
			}
			var shown []string
			for _, ev := range env.hub.events() {
				if m, ok := ev.Payload.(model.Message); ok && ev.Type == "message_created" && strings.Contains(m.Content, "will not answer") {
					shown = append(shown, m.BotID)
				}
			}
			slices.Sort(shown)
			slices.Sort(peers[:2])
			if !slices.Equal(shown, peers[:2]) {
				t.Errorf("shown to %q, want %q", shown, peers[:2])
			}
		})
	}
}
