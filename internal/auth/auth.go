// Package auth implements oauth2-proxy identity header middleware and webhook
// (bearer / HMAC-SHA256) verification for the Control Plane.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type ctxKey struct{}

// WithUser stores the authenticated identity in the context.
func WithUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, ctxKey{}, user)
}

// UserFromContext returns the authenticated identity, or "" if absent.
func UserFromContext(ctx context.Context) string {
	u, _ := ctx.Value(ctxKey{}).(string)
	return u
}

// Middleware extracts the oauth2-proxy identity and rejects requests without
// one (unless devUser is set) with 401 Unauthorized.
func Middleware(authHeader, devUser string) func(http.Handler) http.Handler {
	if authHeader == "" {
		authHeader = "X-Forwarded-User"
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := strings.TrimSpace(r.Header.Get(authHeader))
			for _, fallback := range []string{
				"X-Auth-Request-User",
				"X-Forwarded-Email",
				"X-Auth-Request-Email",
				"X-Auth-Request-Preferred-Username",
				"X-Forwarded-Preferred-Username",
			} {
				if user != "" {
					break
				}
				user = strings.TrimSpace(r.Header.Get(fallback))
			}
			if user == "" {
				user = strings.TrimSpace(devUser)
			}
			if user == "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error": "unauthorized: missing oauth2-proxy identity header",
				})
				return
			}
			next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), user)))
		})
	}
}

// VerifyWebhook authenticates an inbound webhook delivery against its secret.
func VerifyWebhook(wh model.Webhook, headers http.Header, body []byte) error {
	if !wh.Enabled {
		return errors.New("webhook is disabled")
	}

	switch wh.SecretMode {
	case "bearer":
		token := strings.TrimSpace(headers.Get("X-Ratchet-Token"))
		if token == "" {
			if auth := strings.TrimSpace(headers.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
				token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
			}
		}
		if token == "" {
			return errors.New("webhook: missing bearer token")
		}
		if subtle.ConstantTimeCompare([]byte(token), []byte(wh.SecretValue)) != 1 {
			return errors.New("webhook: invalid bearer token")
		}
		return nil

	case "hmac_sha256":
		sig := strings.TrimSpace(headers.Get("X-Hub-Signature-256"))
		if !strings.HasPrefix(sig, "sha256=") {
			return errors.New("webhook: missing X-Hub-Signature-256")
		}
		got, err := hex.DecodeString(strings.TrimPrefix(sig, "sha256="))
		if err != nil {
			return errors.New("webhook: invalid X-Hub-Signature-256")
		}
		mac := hmac.New(sha256.New, []byte(wh.SecretValue))
		mac.Write(body)
		expected := mac.Sum(nil)
		if !hmac.Equal(got, expected) {
			return errors.New("webhook: invalid signature")
		}
		return nil

	default:
		return fmt.Errorf("webhook: unknown secret_mode %q", wh.SecretMode)
	}
}
