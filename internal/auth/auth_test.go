package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func echoUserHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(UserFromContext(r.Context())))
	})
}

func do(t *testing.T, h http.Handler, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestMiddlewareIdentity(t *testing.T) {
	mw := Middleware("", "")
	h := mw(echoUserHandler())

	cases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{"primary email", map[string]string{"X-Auth-Request-Email": "ryan@example.com"}, "ryan@example.com"},
		{"forwarded email", map[string]string{"X-Forwarded-Email": "carol@example.com"}, "carol@example.com"},
		{"fallback forwarded user", map[string]string{"X-Forwarded-User": "alice"}, "alice"},
		{"trimmed", map[string]string{"X-Forwarded-User": "  alice  "}, "alice"},
		{"fallback auth request user", map[string]string{"X-Auth-Request-User": "bob"}, "bob"},
		{"email wins over opaque oidc sub hash", map[string]string{
			"X-Forwarded-User":    "b7ca6332fdae1fd551368b98e8aceac3db18fc16873a84c667735be6b0461bfa",
			"X-Auth-Request-User": "b7ca6332fdae1fd551368b98e8aceac3db18fc16873a84c667735be6b0461bfa",
			"X-Forwarded-Email":   "ryan@rymcg.tech",
		}, "ryan@rymcg.tech"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := do(t, h, tc.headers)
			if rr.Code != http.StatusOK || rr.Body.String() != tc.want {
				t.Fatalf("code=%d body=%q want=%q", rr.Code, rr.Body.String(), tc.want)
			}
		})
	}

	// Missing identity, no dev user -> 401 JSON.
	rr := do(t, h, nil)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d", rr.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if body["error"] != "unauthorized: missing oauth2-proxy identity header" {
		t.Fatalf("error = %q", body["error"])
	}
}

func TestMiddlewareDevUser(t *testing.T) {
	h := Middleware("", "dev-user")(echoUserHandler())
	rr := do(t, h, nil)
	if rr.Code != http.StatusOK || rr.Body.String() != "dev-user" {
		t.Fatalf("code=%d body=%q", rr.Code, rr.Body.String())
	}

	// A real identity header still wins over dev user.
	rr = do(t, h, map[string]string{"X-Forwarded-User": "alice"})
	if rr.Body.String() != "alice" {
		t.Fatalf("body = %q", rr.Body.String())
	}
}

func TestMiddlewareCustomHeader(t *testing.T) {
	h := Middleware("X-Custom-User", "")(echoUserHandler())
	rr := do(t, h, map[string]string{"X-Custom-User": "zed"})
	if rr.Body.String() != "zed" {
		t.Fatalf("body = %q", rr.Body.String())
	}
	// Still falls back to the standard headers when custom header missing.
	rr = do(t, h, map[string]string{"X-Auth-Request-User": "fallback"})
	if rr.Body.String() != "fallback" {
		t.Fatalf("body = %q", rr.Body.String())
	}
}

func TestWithUserAndFromContext(t *testing.T) {
	ctx := WithUser(context.Background(), "alice")
	if UserFromContext(ctx) != "alice" {
		t.Fatalf("got %q", UserFromContext(ctx))
	}
	if UserFromContext(context.Background()) != "" {
		t.Fatal("expected empty for empty ctx")
	}
}

func TestVerifyWebhookDisabled(t *testing.T) {
	err := VerifyWebhook(model.Webhook{Enabled: false}, http.Header{}, nil)
	if err == nil {
		t.Fatal("expected error for disabled webhook")
	}
}

func TestVerifyWebhookBearer(t *testing.T) {
	wh := model.Webhook{Enabled: true, SecretMode: "bearer", SecretValue: "s3cret"}

	if err := VerifyWebhook(wh, http.Header{"Authorization": []string{"Bearer s3cret"}}, nil); err != nil {
		t.Fatalf("bearer via Authorization: %v", err)
	}
	if err := VerifyWebhook(wh, http.Header{"X-Ratchet-Token": []string{"s3cret"}}, nil); err != nil {
		t.Fatalf("bearer via X-Ratchet-Token: %v", err)
	}
	if err := VerifyWebhook(wh, http.Header{"Authorization": []string{"Bearer wrong"}}, nil); err == nil {
		t.Fatal("expected error for wrong token")
	}
	if err := VerifyWebhook(wh, http.Header{}, nil); err == nil {
		t.Fatal("expected error for missing token")
	}
}

func TestVerifyWebhookHMAC(t *testing.T) {
	secret := "hmac-secret"
	wh := model.Webhook{Enabled: true, SecretMode: "hmac_sha256", SecretValue: secret}
	body := []byte(`{"ref":"refs/heads/main"}`)

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if err := VerifyWebhook(wh, http.Header{"X-Hub-Signature-256": []string{sig}}, body); err != nil {
		t.Fatalf("valid hmac: %v", err)
	}
	if err := VerifyWebhook(wh, http.Header{"X-Hub-Signature-256": []string{"sha256=" + strings.Repeat("0", 64)}}, body); err == nil {
		t.Fatal("expected error for wrong signature")
	}
	if err := VerifyWebhook(wh, http.Header{}, body); err == nil {
		t.Fatal("expected error for missing signature")
	}
	if err := VerifyWebhook(wh, http.Header{"X-Hub-Signature-256": []string{"sha256=nothex"}}, body); err == nil {
		t.Fatal("expected error for non-hex signature")
	}
}

func TestVerifyWebhookUnknownMode(t *testing.T) {
	wh := model.Webhook{Enabled: true, SecretMode: "bogus"}
	if err := VerifyWebhook(wh, http.Header{}, nil); err == nil {
		t.Fatal("expected error for unknown mode")
	}
}

// TestVerifyWebhookWithoutSecret: a webhook without a secret accepts nothing, also not what
// is signed with an empty key, or with one that HMAC takes for the same.
func TestVerifyWebhookWithoutSecret(t *testing.T) {
	body := []byte("{}")
	for _, secret := range []string{"", " ", "\t\n", "\x00", "\x00 \x00"} {
		for _, key := range []string{"", secret} {
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write(body)
			headers := http.Header{
				"X-Hub-Signature-256": {"sha256=" + hex.EncodeToString(mac.Sum(nil))},
				"Authorization":       {"Bearer " + key},
				"X-Ratchet-Token":     {key},
			}
			for _, mode := range []string{"hmac_sha256", "bearer", ""} {
				if err := VerifyWebhook(model.Webhook{Enabled: true, SecretMode: mode, SecretValue: secret}, headers, body); err == nil {
					t.Errorf("%q with secret %q accepts key %q", mode, secret, key)
				}
			}
		}
	}
}
