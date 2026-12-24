package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestBashWritesNote: a Pod and a bot whose Env makes every write ask say so in the API,
// in the gate's words, as long as it is so.
func TestBashWritesNote(t *testing.T) {
	f := newSandboxImageFixture(t)
	const name = "GIT_SSH_COMMAND"
	unclear, clear := map[string]string{name: "ssh -i ~/.ssh/id_%h"}, map[string]string{name: "ssh -i ~/.ssh/id"}
	want := bashgate.SSHWriteNote(unclear)
	if want == "" || bashgate.SSHWriteNote(clear) != "" {
		t.Fatal("the gate says something else")
	}

	rec := f.do(f.alice.ID, http.MethodPost, "/api/pods", map[string]any{"slug": "note", "env": unclear, "bash_writes_note": "mine"})
	pod := decodePod(t, rec)
	if rec.Code != http.StatusCreated || pod.BashWritesNote != want {
		t.Fatalf("create: %d %q", rec.Code, pod.BashWritesNote)
	}
	path := "/api/pods/" + pod.ID
	read := func() (inOne, inList string, bots []model.Bot) {
		t.Helper()
		var one model.PodWithDetails
		var all []model.PodWithDetails
		for at, to := range map[string]any{path: &one, "/api/pods": &all} {
			rec := f.do(f.alice.ID, http.MethodGet, at, nil)
			if err := json.Unmarshal(rec.Body.Bytes(), to); err != nil {
				t.Fatalf("%s: %v in %s", at, err, rec.Body.String())
			}
		}
		if len(all) != 1 {
			t.Fatalf("%d Pods", len(all))
		}
		return one.BashWritesNote, all[0].BashWritesNote, append(one.Bots, all[0].Bots...)
	}
	one, list, bots := read()
	if one != want || list != want || len(bots) != 2 || bots[0].BashWritesNote != "" {
		t.Fatalf("read: %q, %q, %d bots", one, list, len(bots))
	}

	rec = f.do(f.alice.ID, http.MethodPut, path, map[string]any{"slug": "note", "env": clear, "bash_writes_note": "mine"})
	if got := decodePod(t, rec); rec.Code != http.StatusOK || got.BashWritesNote != "" {
		t.Fatalf("update: %d %q", rec.Code, got.BashWritesNote)
	}
	bot := bots[0]
	bot.Env, bot.BashWritesNote = unclear, "mine"
	rec = f.do(f.alice.ID, http.MethodPut, "/api/bots/"+bot.ID, bot)
	var saved model.Bot
	if err := json.Unmarshal(rec.Body.Bytes(), &saved); err != nil || rec.Code != http.StatusOK || saved.BashWritesNote != want {
		t.Fatalf("bot: %d %s", rec.Code, rec.Body.String())
	}
	one, list, bots = read()
	if one != "" || list != "" || bots[0].BashWritesNote != want || bots[1].BashWritesNote != want {
		t.Fatalf("read again: %q, %q, %q", one, list, bots[0].BashWritesNote)
	}
}
