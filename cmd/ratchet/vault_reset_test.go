package main

import (
	"database/sql"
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

// emptyEngine is a container engine that has nothing.
var emptyEngine http.HandlerFunc = func(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/containers/json" {
		_, _ = w.Write([]byte("[]"))
		return
	}
	http.NotFound(w, r)
}

// vault-reset says to restart a running server if it has deleted encrypted Pods.
func TestVaultResetSaysToRestart(t *testing.T) {
	cfg := fidoConfig(t)
	t.Setenv("RATCHET_INSTANCE_ID", "inst-a")
	engine := httptest.NewServer(emptyEngine)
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
	var volumes []string // deleted
	withSidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "ratchet-fw-stuck") && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"Id":"f1","Config":{"Labels":{}},"State":{"Running":true}}`))
		case strings.Contains(r.URL.Path, "ratchet-fw-stuck") || strings.Contains(r.URL.Path, "/f1"):
			http.Error(w, `{"message":"driver failed"}`, http.StatusInternalServerError)
		case strings.Contains(r.URL.Path, "/volumes/") && r.Method == http.MethodDelete:
			volumes = append(volumes, filepath.Base(r.URL.Path))
			w.WriteHeader(http.StatusNoContent)
		case strings.Contains(r.URL.Path, "/volumes/"):
			_, _ = w.Write([]byte(`{"Name":"v","Labels":{}}`))
		default:
			emptyEngine(w, r)
		}
	}))
	defer withSidecar.Close()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stuck != "" && strings.Contains(r.URL.Path, stuck) {
			http.Error(w, `{"message":"driver failed"}`, http.StatusInternalServerError)
			return
		}
		emptyEngine(w, r)
	}))
	defer engine.Close()
	for name, tc := range map[string]struct {
		host string
		kept []string
	}{
		"engine down":          {down.URL, []string{"fine", "stuck"}},
		"unusable address":     {"http://", []string{"fine", "stuck"}},
		"one sidecar is stuck": {withSidecar.URL, []string{"stuck"}},
		"one volume is stuck":  {engine.URL, []string{"stuck"}},
	} {
		t.Run(name, func(t *testing.T) {
			stuck = "stuck"
			fidoConfig(t)
			t.Setenv("RATCHET_INSTANCE_ID", "inst-a")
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
			if !strings.Contains(errs, "for ALL users: the old security keys are still enrolled and still work, until a later run") {
				t.Errorf("does not say that the old keys work: %q", errs)
			}
			for _, id := range []string{"fine", "stuck"} {
				if strings.Contains(errs, "  - "+id+" (Pod "+id+"): ") != slices.Contains(tc.kept, id) {
					t.Errorf("Pod %s: %q", id, errs)
				}
			}
			check(tc.kept, 1)
			if tc.host == withSidecar.URL && !slices.Equal(volumes, []string{"ratchet-ws-fine"}) {
				t.Errorf("volumes deleted: %v", volumes)
			}

			stuck = "" // the engine works again
			t.Setenv("RATCHET_DOCKER_HOST", engine.URL)
			if code, out, errs := captureStdStreams(t, func() int { return runVaultReset([]string{"-yes"}) }); code != 0 || !strings.Contains(out, "complete") {
				t.Errorf("again: exit status %d, %q, %q", code, out, errs)
			}
			check(nil, 0)
		})
	}
}

// The data of a Pod is gone, but its row cannot be deleted: vault-reset does not call that
// "still there", and the next one finishes it.
func TestVaultResetSaysWhatIsLeftOfAPod(t *testing.T) {
	cfg := fidoConfig(t)
	t.Setenv("RATCHET_INSTANCE_ID", "inst-a")
	engine := httptest.NewServer(emptyEngine)
	defer engine.Close()
	t.Setenv("RATCHET_DOCKER_HOST", engine.URL)
	if got := config.FromEnv().DockerHost; got != engine.URL {
		t.Fatalf("the test would use the engine at %q", got)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	media := map[string]string{}
	for _, id := range []string{"fine", "listed"} {
		if _, err := st.CreatePod(t.Context(), model.Pod{ID: id, Slug: id, DisplayName: "Pod " + id, Encrypted: true, EncryptedDEK: "x"}); err != nil {
			t.Fatal(err)
		}
		media[id] = filepath.Join(cfg.DataDir, "media", id)
		if err := os.MkdirAll(media[id], 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateWebAuthnCredential(t.Context(), model.WebAuthnCredential{User: "u", CredentialIDB64: "c", PublicKeyB64: "k", WrappedKey: "w"}); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", cfg.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER stay BEFORE DELETE ON pods WHEN old.id = 'listed' BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	run := func(want int) (out, errs string) {
		t.Helper()
		code, out, errs := captureStdStreams(t, func() int { return runVaultReset([]string{"-yes"}) })
		if code != want {
			t.Errorf("exit status %d, want %d: %q, %q", code, want, out, errs)
		}
		return out, errs
	}
	out, errs := run(vaultResetPodsKept)
	if strings.Contains(errs, "still there") || !strings.Contains(errs, "the data of 1 encrypted Pod(s) was removed, but not their record") ||
		!strings.Contains(errs, "  - listed (Pod listed): ") || !strings.Contains(errs, "disk full") || !strings.Contains(errs, "1 of 2") {
		t.Errorf("%q", errs)
	}
	if !strings.Contains(out, "restart it now") || strings.Contains(out, "complete") {
		t.Errorf("%q", out)
	}
	if _, err := st.GetPod(t.Context(), "listed"); err != nil {
		t.Error(err)
	}
	for id, dir := range media {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the media of %s: %v", id, err)
		}
	}
	if creds, err := st.ListWebAuthnCredentials(t.Context(), "u"); err != nil || len(creds) != 1 {
		t.Errorf("security keys %v, %v", creds, err)
	}
	if _, err := db.Exec(`DROP TRIGGER stay`); err != nil {
		t.Fatal(err)
	}
	if out, _ := run(0); !strings.Contains(out, "complete") {
		t.Errorf("again: %q", out)
	}
}
