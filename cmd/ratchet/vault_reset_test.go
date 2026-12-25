package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

// vault-reset keeps a Pod that the engine cannot remove, with its files and the keys that open
// it, and names it. The next one removes it.
func TestVaultResetKeepsPodsItCannotRemove(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	stuck := "stuck"
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stuck != "" && strings.Contains(r.URL.Path, stuck) {
			http.Error(w, `{"message":"driver failed"}`, http.StatusInternalServerError)
			return
		}
		http.NotFound(w, r)
	}))
	defer engine.Close()
	for name, tc := range map[string]struct {
		host string
		kept []string
	}{
		"engine down":         {down.URL, []string{"fine", "stuck"}},
		"unusable address":    {"http://", []string{"fine", "stuck"}},
		"one volume is stuck": {engine.URL, []string{"stuck"}},
	} {
		t.Run(name, func(t *testing.T) {
			stuck = "stuck"
			fidoConfig(t)
			t.Setenv("RATCHET_DOCKER_HOST", tc.host)
			cfg := config.FromEnv()
			if cfg.DockerHost != tc.host {
				t.Fatalf("the test would use the engine at %q", cfg.DockerHost)
			}
			st, err := store.Open(cfg.DBPath)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			media := func(id string) string { return filepath.Join(cfg.DataDir, "media", id) }
			for _, id := range []string{"fine", "stuck", "plain"} {
				p := model.Pod{ID: id, Slug: id, DisplayName: "Pod " + id}
				if id != "plain" {
					p.Encrypted, p.EncryptedDEK = true, "x"
				}
				if _, err := st.CreatePod(t.Context(), p); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(media(id), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.CreateWebAuthnCredential(t.Context(), model.WebAuthnCredential{User: "u", CredentialIDB64: "c", PublicKeyB64: "k", WrappedKey: "w"}); err != nil {
				t.Fatal(err)
			}
			check := func(kept []string, keys int) {
				t.Helper()
				for _, id := range []string{"fine", "stuck", "plain"} {
					want := id == "plain" || slices.Contains(kept, id)
					if _, err := st.GetPod(t.Context(), id); (err == nil) != want || err != nil && !errors.Is(err, model.ErrNotFound) {
						t.Errorf("Pod %s, kept %v: %v", id, want, err)
					}
					if _, err := os.Stat(media(id)); (err == nil) != want {
						t.Errorf("media of %s, kept %v: %v", id, want, err)
					}
				}
				if creds, err := st.ListWebAuthnCredentials(t.Context(), "u"); err != nil || len(creds) != keys {
					t.Errorf("security keys %v, %v, want %d", creds, err, keys)
				}
			}

			code, out, errs := captureStdStreams(t, func() int { return runVaultReset([]string{"-yes"}) })
			if code != vaultResetPodsKept || strings.Contains(out, "complete") || strings.Contains(out, "restart it now") != (len(tc.kept) == 1) {
				t.Errorf("exit status %d, %q, %q", code, out, errs)
			}
			for _, id := range []string{"fine", "stuck"} {
				if strings.Contains(errs, "  - "+id+" (Pod "+id+"): ") != slices.Contains(tc.kept, id) {
					t.Errorf("Pod %s: %q", id, errs)
				}
			}
			check(tc.kept, 1)

			stuck = "" // the engine works again
			t.Setenv("RATCHET_DOCKER_HOST", engine.URL)
			if code, out, errs := captureStdStreams(t, func() int { return runVaultReset([]string{"-yes"}) }); code != 0 || !strings.Contains(out, "complete") {
				t.Errorf("again: exit status %d, %q, %q", code, out, errs)
			}
			check(nil, 0)
		})
	}
}
