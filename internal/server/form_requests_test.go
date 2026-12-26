package server_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func send(srv http.Handler, method, path, body string, cookie *http.Cookie, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

// Bytes from a Pod that a link can open are a document without rights.
func TestPodBytesHaveNoRights(t *testing.T) {
	h := newPodFileHarness(t)
	pod := "/api/pods/" + h.pod.ID
	media := filepath.Join(h.dataDir, "media", h.pod.ID)
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.svg", "a.png", "a.mp4", "a.html"} {
		h.sb.bytes["/workspace/"+name] = []byte("<svg/>")
		if err := os.WriteFile(filepath.Join(media, name), []byte("<svg/>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for path, disposition := range map[string]string{
		"/files?path=/workspace/a.svg":            "inline",
		"/files?path=/workspace/a.svg&download=1": "attachment",
		"/files?path=/workspace/a.png":            "inline",
		"/files?path=/workspace/a.mp4":            "inline",
		"/files?path=/workspace/a.html":           "attachment",
		"/media/a.svg":                            "",
		"/media/a.png":                            "",
		"/media/a.html":                           "attachment",
		"/workspace/export":                       "attachment",
	} {
		rec := send(h.srv, "GET", pod+path, "", nil, "X-Forwarded-User", "ryan@rymcg.tech")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		policy := map[string]string{}
		for _, d := range strings.Split(rec.Header().Get("Content-Security-Policy"), ";") {
			name, value, _ := strings.Cut(strings.TrimSpace(d), " ")
			policy[name] = value
		}
		for name, want := range map[string]string{"default-src": "'none'", "form-action": "'none'", "base-uri": "'none'", "frame-ancestors": "'none'", "sandbox": ""} {
			if got, ok := policy[name]; !ok || got != want {
				t.Errorf("%s: %s is %q (%v), want %q", path, name, got, ok, want)
			}
		}
		if _, ok := policy["script-src"]; ok || strings.Contains(path, "a.svg") && policy["img-src"] != "data:" {
			t.Errorf("%s: %v", path, policy)
		}
		got, _, _ := strings.Cut(rec.Header().Get("Content-Disposition"), ";")
		if got != disposition || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: headers %v, want %q", path, rec.Header(), disposition)
		}
	}
}
