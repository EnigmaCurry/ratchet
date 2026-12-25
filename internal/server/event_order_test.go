package server_test

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// slowReads is a store whose answers are up to 2 ms old when they come.
type slowReads struct{ *store.SQLiteStore }

func (s slowReads) GetPod(ctx context.Context, id string) (model.Pod, error) {
	defer func() { time.Sleep(rand.N(2 * time.Millisecond)) }()
	return s.SQLiteStore.GetPod(ctx, id)
}

func (s slowReads) GetBot(ctx context.Context, id string) (model.Bot, error) {
	defer func() { time.Sleep(rand.N(2 * time.Millisecond)) }()
	return s.SQLiteStore.GetBot(ctx, id)
}

// TestLastEventIsAsStored: of saves at the same time, the last event of a Pod or a bot shows
// what is stored.
func TestLastEventIsAsStored(t *testing.T) {
	env := newStaleEnv(t)
	env.srv = server.New(server.Deps{Cfg: env.cfg, Store: slowReads{env.st.SQLiteStore}, Sandbox: env.sb, Hub: env.hub, Actor: env.fa, Secrets: env.sealer, UserFromContext: asRyan})
	pod, err := env.st.CreatePod(t.Context(), model.Pod{Slug: "p", CreatedBy: "ryan"})
	if err != nil {
		t.Fatal(err)
	}
	bot, err := env.st.CreateBot(t.Context(), model.Bot{PodID: pod.ID, Name: "b", DisplayName: "b"})
	if err != nil {
		t.Fatal(err)
	}
	podPath, botPath := "/api/pods/"+pod.ID, "/api/bots/"+bot.ID
	for name, c := range map[string]struct {
		saves [][2]string // path, body
		shown func(any) (string, bool)
	}{
		"Pod": {[][2]string{
			{podPath + "/bash-approval-policy", `{"mode":"all"}`}, {podPath, `{"display_name":"x%d"}`},
			{podPath + "/bash-approval-policy", `{"mode":"off"}`}, {podPath, `{"display_name":"y%d"}`},
		}, func(v any) (string, bool) {
			p, ok := v.(model.Pod)
			if !ok || p.BashApprovalPolicy == nil {
				return "", ok
			}
			return p.DisplayName + " " + p.BashApprovalPolicy.Mode, ok
		}},
		"bot": {[][2]string{
			{botPath, `{"description":"x%d"}`}, {botPath + "/tts", `{"tts_enabled":true}`},
			{botPath, `{"description":"y%d"}`}, {botPath + "/tts", `{"tts_enabled":false}`},
		}, func(v any) (string, bool) {
			b, ok := v.(model.Bot)
			return fmt.Sprint(b.Description, b.TTSEnabled), ok
		}},
	} {
		older := 0
		for round := range 25 {
			before := len(env.hub.events())
			var wg sync.WaitGroup
			for i := range 8 {
				path, body := c.saves[i%4][0], c.saves[i%4][1]
				if strings.Contains(body, "%d") {
					body = fmt.Sprintf(body, 8*round+i)
				}
				wg.Go(func() {
					method := http.MethodPut
					if strings.HasSuffix(path, "/tts") {
						method = http.MethodPost
					}
					if rec := env.do(t, method, path, body); rec.Code != http.StatusOK {
						t.Errorf("%s %s: %d %s", path, body, rec.Code, rec.Body)
					}
				})
			}
			wg.Wait()
			last, seen := "", 0
			for _, ev := range env.hub.events()[before:] {
				if s, ok := c.shown(ev.Payload); ok {
					last, seen = s, seen+1
				}
			}
			var stored any
			if name == "Pod" {
				stored, err = env.st.GetPod(t.Context(), pod.ID)
			} else {
				stored, err = env.st.GetBot(t.Context(), bot.ID)
			}
			if want, _ := c.shown(stored); err != nil || seen != 8 {
				t.Fatalf("%s: %d events, %v", name, seen, err)
			} else if last != want {
				older++
			}
		}
		if older > 0 {
			t.Errorf("%s: the last event is older than the store in %d of 25 rounds", name, older)
		}
	}
}

// TestRecordEventsGoOneWay: only the functions that read the record at the event send one.
func TestRecordEventsGoOneWay(t *testing.T) {
	direct := regexp.MustCompile(`Type:\s*"(bot_updated|bot_created|pod_updated)"`)
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		for _, m := range direct.FindAllIndex(src, -1) {
			if at := string(src[m[0]:min(len(src), m[1]+120)]); !strings.Contains(at, "ApprovalCountPayload{") && !strings.HasSuffix(path, "record_event.go") {
				t.Errorf("%s: %.80s", path, at)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
