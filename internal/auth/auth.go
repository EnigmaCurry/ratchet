// Package auth implements oauth2-proxy identity header middleware and webhook
// (bearer / HMAC-SHA256) verification for the Control Plane.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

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

// DevMiddleware authenticates every request as devUser for explicit `dev` mode.
// Unlike Middleware it NEVER consults forwarded identity headers.
func DevMiddleware(devUser string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(WithUser(r.Context(), strings.TrimSpace(devUser))))
		})
	}
}

type sessionCtxKey struct{}

// WithSessionID stores the current login session ID in the context.
func WithSessionID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionCtxKey{}, id)
}

// SessionIDFromContext returns the current login session ID, or "" if absent.
func SessionIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(sessionCtxKey{}).(string)
	return id
}

// SessionCookieName returns the session cookie name. The __Host- prefix enforces
// Secure + Path=/ + no Domain attributes in browsers and is only used for https.
func SessionCookieName(secure bool) string {
	if secure {
		return "__Host-ratchet_session"
	}
	return "ratchet_session"
}

// GenerateToken returns a 32-byte random base64url token plus its SHA-256 hex hash.
func GenerateToken() (raw, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	raw = base64.RawURLEncoding.EncodeToString(b)
	return raw, HashToken(raw), nil
}

// HashToken returns the SHA-256 hex digest of a raw token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// SessionMiddlewareOptions wires the session lookup/touch calls and cookie policy
// into SessionMiddleware.
type SessionMiddlewareOptions struct {
	LookupSession   func(ctx context.Context, tokenHash string) (model.AuthSession, error)
	TouchSession    func(ctx context.Context, id string, at time.Time) error
	CheckUserActive func(ctx context.Context, userID string) bool
	SecureCookies   bool
}

// touchTimeout is how long a request waits to store when its session was last seen.
const touchTimeout = time.Second

// SessionMiddleware authenticates requests via the FIDO2 session cookie. It
// NEVER reads X-Forwarded-* / X-Auth-Request-* headers and NEVER falls back to a
// dev user.
func SessionMiddleware(opts SessionMiddlewareOptions) func(http.Handler) http.Handler {
	if opts.LookupSession == nil {
		opts.LookupSession = func(context.Context, string) (model.AuthSession, error) {
			return model.AuthSession{}, errors.New("auth: session lookup not configured")
		}
	}
	cookieName := SessionCookieName(opts.SecureCookies)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c, err := r.Cookie(cookieName); err == nil && strings.TrimSpace(c.Value) != "" {
				sess, lerr := opts.LookupSession(r.Context(), HashToken(c.Value))
				if lerr == nil && time.Now().Before(sess.ExpiresAt) {
					if opts.CheckUserActive != nil && !opts.CheckUserActive(r.Context(), sess.User) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusForbidden)
						_ = json.NewEncoder(w).Encode(map[string]string{
							"error":     "account is disabled",
							"auth_mode": "fido",
							"login_url": "/login",
						})
						return
					}
					ctx := WithSessionID(WithUser(r.Context(), sess.User), sess.ID)
					if opts.TouchSession != nil && time.Since(sess.LastSeenAt) > 60*time.Second {
						// The next request does it if the database is busy now: this one may
						// be a Stop, which ends that.
						touchCtx, cancel := context.WithTimeout(r.Context(), touchTimeout)
						_ = opts.TouchSession(touchCtx, sess.ID, time.Now().UTC())
						cancel()
					}
					next.ServeHTTP(w, r.WithContext(ctx))
					return
				}
			}

			// Unauthenticated: JSON 401 for API/WebSocket/non-HTML clients, or a
			// login redirect for HTML document navigations.
			isAPI := strings.HasPrefix(r.URL.Path, "/api/")
			isWS := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
			acceptsHTML := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
			if isAPI || isWS || !acceptsHTML || r.Method != http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"error":     "unauthorized",
					"auth_mode": "fido",
					"login_url": "/login",
				})
				return
			}

			dest := "/login"
			if next := safeNextPath(r); next != "" {
				dest = "/login?next=" + next
			}
			http.Redirect(w, r, dest, http.StatusFound)
		})
	}
}

// safeNextPath returns a safe relative path for the ?next= redirect parameter,
// or "" when the request URI is not a plain same-origin path.
func safeNextPath(r *http.Request) string {
	uri := r.URL.RequestURI()
	if !strings.HasPrefix(uri, "/") || strings.HasPrefix(uri, "//") {
		return ""
	}
	if uri == "/login" || strings.HasPrefix(uri, "/login?") {
		return ""
	}
	return uri
}
