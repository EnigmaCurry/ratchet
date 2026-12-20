package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// engineSandbox is a fakeSandbox whose container engine refuses encrypted
// Pods (as *sandbox.SandboxManager does on Podman) when reason is set.
type engineSandbox struct {
	*fakeSandbox
	reason string
}

func (e *engineSandbox) EncryptedPodsAvailable(context.Context) error {
	if e.reason == "" {
		return nil
	}
	return fmt.Errorf("%s: %w", e.reason, model.ErrEncryptedPodsUnavailable)
}

// TestCreateEncryptedPodRefusedOnPodman (backlog #102): on an engine that
// refuses encrypted Pods, POST /api/pods with encrypted=true answers 409
// with the reason (before any Vault checks) and creates nothing, /api/me
// carries the reason for the UI, and unencrypted Pods are still created. On
// Docker the request goes on to the Vault checks as before.
func TestCreateEncryptedPodRefusedOnPodman(t *testing.T) {
	const reason = "Encrypted Pods are not available on Podman yet"
	for _, tc := range []struct {
		name   string
		reason string
	}{{"podman", reason}, {"docker", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			st, err := store.Open(filepath.Join(tmp, "ratchet.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer st.Close()
			cfg := config.Config{
				AuthMode:         "proxy",
				AuthUserHeader:   "X-Auth-Request-Email",
				SandboxImage:     "ratchet-sandbox:latest",
				DefaultIdleReapS: 120,
				DataDir:          filepath.Join(tmp, "data"),
			}
			srv := server.New(server.Deps{
				Cfg:             cfg,
				Store:           st,
				Sandbox:         &engineSandbox{fakeSandbox: &fakeSandbox{}, reason: tc.reason},
				Vault:           vault.New(),
				AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
				UserFromContext: auth.UserFromContext,
			})
			do := func(method, path string, body any) *httptest.ResponseRecorder {
				var r io.Reader
				if body != nil {
					b, _ := json.Marshal(body)
					r = bytes.NewReader(b)
				}
				req := httptest.NewRequest(method, path, r)
				req.Header.Set("X-Auth-Request-Email", "ryan@rymcg.tech")
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				return rec
			}

			rec := do(http.MethodPost, "/api/pods", map[string]any{"slug": "secret", "encrypted": true})
			if tc.reason != "" {
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), reason) {
					t.Fatalf("encrypted create = %d %s, want 409 with the reason", rec.Code, rec.Body.String())
				}
				pods, err := st.ListPods(context.Background())
				if err != nil || len(pods) != 0 {
					t.Fatalf("pods after refusal = %v, %v", pods, err)
				}
			} else if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Initialize Vault Security") {
				// No Vault yet: Docker gets past the engine check to the Vault's.
				t.Fatalf("encrypted create on Docker = %d %s, want the Vault 400", rec.Code, rec.Body.String())
			}

			rec = do(http.MethodGet, "/api/me", nil)
			var me model.MeResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("/api/me = %d %s", rec.Code, rec.Body.String())
			}
			if (tc.reason != "") != strings.Contains(me.EncryptedPodsUnavailable, reason) {
				t.Fatalf("encrypted_pods_unavailable = %q", me.EncryptedPodsUnavailable)
			}

			if rec := do(http.MethodPost, "/api/pods", map[string]any{"slug": "plain"}); rec.Code != http.StatusCreated {
				t.Fatalf("unencrypted create = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
