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

// selinuxSandbox is a fakeSandbox whose container host refuses encrypted
// Pods (as *sandbox.SandboxManager does on an SELinux host) when reason is
// set.
type selinuxSandbox struct {
	*fakeSandbox
	reason string
}

func (e *selinuxSandbox) EncryptedPodsAvailable(context.Context) error {
	if e.reason == "" {
		return nil
	}
	return fmt.Errorf("%s: %w", e.reason, model.ErrEncryptedPodsUnavailable)
}

func (e *selinuxSandbox) EncryptedPodsStatus(ctx context.Context) error {
	return e.EncryptedPodsAvailable(ctx)
}

// TestEncryptedPodsRefusedOnSELinux (#103): on a host that refuses
// encrypted Pods (SELinux enabled), POST /api/pods with encrypted=true and
// POST /api/pods/{id}/unlock answer 409 with the reason (before any Vault
// checks) and create nothing, /api/me carries the reason for the UI, and
// unencrypted Pods are still created. Without SELinux the requests go on to
// the Vault checks as before.
func TestEncryptedPodsRefusedOnSELinux(t *testing.T) {
	const reason = "Encrypted Pods are not yet supported on SELinux hosts."
	for _, tc := range []struct {
		name   string
		reason string
	}{{"selinux", reason}, {"no selinux", ""}} {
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
				Sandbox:         &selinuxSandbox{fakeSandbox: &fakeSandbox{}, reason: tc.reason},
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
				// No Vault yet: it gets past the SELinux check to the Vault's.
				t.Fatalf("encrypted create without SELinux = %d %s, want the Vault 400", rec.Code, rec.Body.String())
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

			// Unlocking an existing encrypted Pod.
			ctx := context.Background()
			user, err := st.GetUserByUsername(ctx, "ryan@rymcg.tech")
			if err != nil {
				t.Fatal(err)
			}
			enc, err := st.CreatePod(ctx, model.Pod{OwnerUserID: user.ID, CreatedBy: user.ID, Slug: "enc", DisplayName: "Enc", Encrypted: true})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SetPodMember(ctx, enc.ID, user.ID, model.PodRoleOwner); err != nil {
				t.Fatal(err)
			}
			rec = do(http.MethodPost, "/api/pods/"+enc.ID+"/unlock", map[string]any{"method": "recovery", "recovery_key": "RATCHET-RK-WRONG"})
			if tc.reason != "" {
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), reason) {
					t.Fatalf("unlock = %d %s, want 409 with the reason", rec.Code, rec.Body.String())
				}
			} else if rec.Code == http.StatusConflict {
				t.Fatalf("unlock without SELinux = %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
