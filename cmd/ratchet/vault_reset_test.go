package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/store"
)

// vault-reset says to restart a running server if it has deleted encrypted Pods.
func TestVaultResetSaysToRestart(t *testing.T) {
	cfg := fidoConfig(t)
	engine := httptest.NewServer(http.NotFoundHandler())
	defer engine.Close()
	t.Setenv("RATCHET_DOCKER_HOST", engine.URL) // comes before all others
	if got := config.FromEnv().DockerHost; got != engine.URL {
		t.Fatalf("the test would use the engine at %q", got)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, encrypted := range []bool{true, false} {
		if encrypted {
			if _, err := st.CreatePod(t.Context(), model.Pod{ID: "p", Slug: "p", Encrypted: true, EncryptedDEK: "x"}); err != nil {
				t.Fatal(err)
			}
		}
		code, out, errs := captureStdStreams(t, func() int { return runVaultReset([]string{"-yes"}) })
		if code != 0 || strings.Contains(out, "restart it now") != encrypted {
			t.Errorf("Pods deleted: %v: exit status %d, %q, %q", encrypted, code, out, errs)
		}
	}
}
