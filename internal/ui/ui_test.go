package ui

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandlerServesAssets(t *testing.T) {
	h := Handler()
	cases := []struct {
		path     string
		wantType string
	}{
		{"/", "text/html"},
		{"/index.html", "text/html"},
		{"/app.js", "javascript"},
		{"/avatar.js", "javascript"},
		{"/ratchet-font.js", "javascript"},
		{"/ratchet-custom.js", "javascript"},
		{"/goldeneye.js", "javascript"},
		{"/goldeneye.html", "text/html"},
		{"/styles.css", "text/css"},
		{"/favicon.svg", "image/svg+xml"},
		{"/favicon.ico", "image/x-icon"},
		{"/apple-touch-icon.png", "image/png"},
		{"/vendor/marked.min.js", "javascript"},
		{"/vendor/mermaid.min.js", "javascript"},
		{"/vendor/xterm.min.js", "javascript"},
		{"/vendor/xterm-addon-fit.min.js", "javascript"},
		{"/vendor/xterm.css", "text/css"},
		{"/vendor/highlight.min.js", "javascript"},
		{"/vendor/highlight-dockerfile.min.js", "javascript"},
		{"/vendor/highlight-nix.min.js", "javascript"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s: status = %d, want 200", c.path, rec.Code)
			continue
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, c.wantType) {
			t.Errorf("GET %s: Content-Type = %q, want contains %q", c.path, ct, c.wantType)
		}
	}
}

func TestHandlerSPAFallback(t *testing.T) {
	h := Handler()
	req := httptest.NewRequest(http.MethodGet, "/some/deep/client/route", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q, want html", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<!doctype html>") && !strings.Contains(body, "<html") {
		t.Errorf("SPA fallback did not return index.html")
	}
}

func TestHandlerRejectsAPIPaths(t *testing.T) {
	h := Handler()
	for _, p := range []string{"/api/pods", "/api/me", "/api/events", "/api/webhooks/foo"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want 404", p, rec.Code)
		}
	}
}
