package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// These read before they write, beside a server that writes all the time.
func TestLLMAddBesideABusyServer(t *testing.T) {
	ctx := context.Background()
	cfg := fidoConfig(t)
	t.Setenv("RATCHET_SECRETS_KEY_FILE", filepath.Join(cfg.DataDir, "secrets.key"))
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.EnsureUser(ctx, "admin", "admin", model.UserRoleAdmin); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreatePod(ctx, model.Pod{ID: "p", Slug: "p"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateBot(ctx, model.Bot{ID: "b", PodID: "p", Name: "b", State: model.BotStateSleeping}); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if rc := executeLLM(args, strings.NewReader(""), &out, &errOut); rc != 0 {
			t.Errorf("%v: exit status %d: %s", args, rc, errOut.String())
		}
	}
	run("add-endpoint", "--name", "seed", "--base-url", "https://llm.example.com/v1")

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := st.AppendMessage(ctx, model.Message{BotID: "b", PodID: "p", Role: "user", Content: "zebra"}); err != nil {
				t.Errorf("the server's write failed: %v", err)
				return
			}
		}
	}()
	for i := range 40 {
		run("add-endpoint", "--name", fmt.Sprint("e", i), "--base-url", "https://llm.example.com/v1")
		run("add-model", "--endpoint", "seed", "--model-id", fmt.Sprint("m", i))
	}
	close(stop)
	<-done
}
