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
//
// In d.rymcg.tech's oauth2-proxy setup, X-Forwarded-User / X-Auth-Request-User
// often carry the OIDC `sub` hash (e.g. a 64-char hex ID from Authentik), while
// X-Auth-Request-Email / X-Forwarded-Email carry the human email address.
// We prefer email / preferred-username headers by default and automatically
// upgrade opaque hex/UUID subject IDs when a human email/username header is
// present on the same request.
func Middleware(authHeader, devUser string) func(http.Handler) http.Handler {
	if authHeader == "" {
		authHeader = "X-Auth-Request-Email"
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user := strings.TrimSpace(r.Header.Get(authHeader))
			if user == "" || isOpaqueSubjectID(user) {
				for _, humanHdr := range []string{
					"X-Auth-Request-Email",
					"X-Forwarded-Email",
					"X-Auth-Request-Preferred-Username",
					"X-Forwarded-Preferred-Username",
				} {
					if v := strings.TrimSpace(r.Header.Get(humanHdr)); v != "" && !isOpaqueSubjectID(v) {
						user = v
						break
					}
				}
			}
			for _, fallback := range []string{
				"X-Auth-Request-Email",
				"X-Forwarded-Email",
				"X-Auth-Request-Preferred-Username",
				"X-Forwarded-Preferred-Username",
				"X-Forwarded-User",
				"X-Auth-Request-User",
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

// isOpaqueSubjectID reports whether s looks like an opaque OIDC `sub` hash or
// UUID (e.g. Authentik's 64-char hex subject ID) rather than an email or username.
func isOpaqueSubjectID(s string) bool {
	if len(s) < 32 || strings.Contains(s, "@") {
		return false
	}
	hexCount := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F'):
			hexCount++
		case c == '-':
		default:
			return false
		}
	}
	return hexCount >= 32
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
