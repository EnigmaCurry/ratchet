package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func echoSessionUser(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(UserFromContext(r.Context()) + "|" + SessionIDFromContext(r.Context())))
}

func TestSessionCookieName(t *testing.T) {
	if got := SessionCookieName(true); got != "__Host-ratchet_session" {
		t.Fatalf("secure cookie name = %q", got)
	}
	if got := SessionCookieName(false); got != "ratchet_session" {
		t.Fatalf("insecure cookie name = %q", got)
	}
}

func TestSessionMiddlewareValidCookieAndIgnoresSpoofedHeaders(t *testing.T) {
	raw, hash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	opts := SessionMiddlewareOptions{
		SecureCookies: true,
		LookupSession: func(_ context.Context, th string) (model.AuthSession, error) {
			if th != hash {
				return model.AuthSession{}, errors.New("not found")
			}
			return model.AuthSession{ID: "sess-1", User: "owner", ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: time.Now().Add(-time.Minute)}, nil
		},
		TouchSession: func(_ context.Context, id string, at time.Time) error { return nil },
	}
	h := SessionMiddleware(opts)(http.HandlerFunc(echoSessionUser))

	req := httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	req.AddCookie(&http.Cookie{Name: "__Host-ratchet_session", Value: raw})
	// Spoofed forwarded/auth headers must be ignored.
	req.Header.Set("X-Forwarded-User", "evil@example.com")
	req.Header.Set("X-Auth-Request-Email", "evil@example.com")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "owner|sess-1" {
		t.Fatalf("code=%d body=%q, want owner|sess-1", rr.Code, rr.Body.String())
	}
}

func TestSessionMiddlewareAPIReturns401JSON(t *testing.T) {
	h := SessionMiddleware(SessionMiddlewareOptions{
		SecureCookies: true,
		LookupSession: func(context.Context, string) (model.AuthSession, error) {
			return model.AuthSession{}, errors.New("not found")
		},
	})(http.HandlerFunc(echoSessionUser))

	req := httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d", rr.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("bad json: %v", err)
	}
	if body["error"] != "unauthorized" || body["auth_mode"] != "fido" || body["login_url"] != "/login" {
		t.Fatalf("body = %+v", body)
	}
}

func TestSessionMiddlewareHTMLRedirect(t *testing.T) {
	h := SessionMiddleware(SessionMiddlewareOptions{
		SecureCookies: true,
		LookupSession: func(context.Context, string) (model.AuthSession, error) {
			return model.AuthSession{}, errors.New("not found")
		},
	})(http.HandlerFunc(echoSessionUser))

	// HTML navigation redirects with a safe ?next=.
	req := httptest.NewRequest(http.MethodGet, "/some/page", nil)
	req.Header.Set("Accept", "text/html")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusFound {
		t.Fatalf("code = %d", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "/login?next=/some/page" {
		t.Fatalf("Location = %q", loc)
	}

	// Open redirect (//evil.com) is rejected: no ?next=.
	req = httptest.NewRequest(http.MethodGet, "//evil.com", nil)
	req.Header.Set("Accept", "text/html")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != "/login" {
		t.Fatalf("open redirect code=%d loc=%q", rr.Code, rr.Header().Get("Location"))
	}
}

func TestSessionMiddlewareUsesInsecureCookieName(t *testing.T) {
	raw, hash, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	h := SessionMiddleware(SessionMiddlewareOptions{
		SecureCookies: false,
		LookupSession: func(_ context.Context, th string) (model.AuthSession, error) {
			if th != hash {
				return model.AuthSession{}, errors.New("not found")
			}
			return model.AuthSession{ID: "sess-2", User: "owner", ExpiresAt: time.Now().Add(time.Hour), LastSeenAt: time.Now()}, nil
		},
	})(http.HandlerFunc(echoSessionUser))

	req := httptest.NewRequest(http.MethodGet, "/api/pods", nil)
	req.AddCookie(&http.Cookie{Name: "ratchet_session", Value: raw})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.HasPrefix(rr.Body.String(), "owner|") {
		t.Fatalf("code=%d body=%q", rr.Code, rr.Body.String())
	}
}

func TestWithSessionIDAndFromContext(t *testing.T) {
	ctx := WithSessionID(context.Background(), "abc")
	if SessionIDFromContext(ctx) != "abc" {
		t.Fatalf("SessionIDFromContext = %q", SessionIDFromContext(ctx))
	}
	if SessionIDFromContext(context.Background()) != "" {
		t.Fatal("expected empty session id")
	}
}

func TestDevMiddleware(t *testing.T) {
	h := DevMiddleware("dev-user")(http.HandlerFunc(echoSessionUser))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Forwarded-User", "evil@example.com")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Body.String() != "dev-user|" {
		t.Fatalf("body = %q, want dev-user|", rr.Body.String())
	}
}

// TestSessionMiddlewareDoesNotWaitToTouch: a request goes through although the store cannot
// note the use of its session.
func TestSessionMiddlewareDoesNotWaitToTouch(t *testing.T) {
	h := SessionMiddleware(SessionMiddlewareOptions{
		LookupSession: func(context.Context, string) (model.AuthSession, error) {
			return model.AuthSession{ID: "s", User: "owner", ExpiresAt: time.Now().Add(time.Hour)}, nil
		},
		TouchSession: func(ctx context.Context, _ string, _ time.Time) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("waits without a limit")
				return nil
			}
			<-ctx.Done()
			return ctx.Err()
		},
	})(http.HandlerFunc(echoSessionUser))
	req := httptest.NewRequest(http.MethodPost, "/api/bots/b/stop", nil)
	req.AddCookie(&http.Cookie{Name: "ratchet_session", Value: "x"})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || rr.Body.String() != "owner|s" {
		t.Fatalf("code=%d body=%q", rr.Code, rr.Body)
	}
}
