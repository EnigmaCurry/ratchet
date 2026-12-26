package server_test

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/vault"
)

// formBody is what <input name='{"slug":"planted","x":"' value='"}'> in a form with
// enctype="text/plain" sends: JSON.
const formBody = "{\"slug\":\"planted\",\"x\":\"=\"}\r\n"

// signedIn is a fido server and the cookie of a session of its owner.
func signedIn(t *testing.T) (*server.Server, *store.SQLiteStore, *http.Cookie) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ratchet.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := st.CreateAuthSession(context.Background(), model.AuthSession{TokenHash: hash, User: "owner", CreatedAt: now, ExpiresAt: now.Add(time.Hour), LastSeenAt: now}); err != nil {
		t.Fatal(err)
	}
	return newFidoServer(t, st, vault.New()), st, &http.Cookie{Name: "__Host-ratchet_session", Value: raw}
}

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

// refusedAsForm reports whether refuseForms answered, not a handler.
func refusedAsForm(rec *httptest.ResponseRecorder) bool {
	return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), "from a form or a link") ||
		rec.Code == http.StatusUnsupportedMediaType && strings.Contains(rec.Body.String(), "wrong Content-Type")
}

// A form in a file from a Pod, opened by its URL, posts JSON as the user who is signed in. With
// <meta name="referrer" content="origin"> in the file, Origin is ours too. Nothing of it gets
// to a handler: by its navigation, or by its Content-Type in a browser that sends no Sec-Fetch.
func TestFormInServedFileChangesNothing(t *testing.T) {
	srv, st, cookie := signedIn(t)
	site := []string{"Origin", fidoOrigin, "Sec-Fetch-Site", "same-origin"}
	for name, headers := range map[string][]string{
		"without the meta":    {"Origin", "null", "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Content-Type", "text/plain"},
		"with the meta":       append(site, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Content-Type", "text/plain"),
		"text/plain only":     append(site, "Content-Type", "text/plain; charset=utf-8"),
		"no Sec-Fetch at all": {"Origin", fidoOrigin, "Content-Type", "text/plain"},
		"urlencoded":          append(site, "Content-Type", "application/x-www-form-urlencoded"),
		"multipart":           append(site, "Content-Type", "multipart/form-data; boundary=x"),
		"mode only":           append(site, "Sec-Fetch-Mode", "navigate", "Content-Type", "application/json"),
		"document only":       append(site, "Sec-Fetch-Dest", "document", "Content-Type", "application/json"),
		"into a frame":        append(site, "Sec-Fetch-Dest", "iframe", "Content-Type", "application/json"),
	} {
		rec := send(srv, http.MethodPost, "/api/pods", formBody, cookie, headers...)
		if name == "without the meta" {
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
			}
		} else if !refusedAsForm(rec) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	if pods, err := st.ListPods(context.Background()); err != nil || len(pods) != 0 {
		t.Fatalf("Pods %v, %v", pods, err)
	}
	// The page's own request with the same body.
	if rec := send(srv, http.MethodPost, "/api/pods", formBody, cookie, append(site, "Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty", "Content-Type", "application/json")...); rec.Code != http.StatusCreated {
		t.Errorf("the page: %d %s", rec.Code, rec.Body)
	}
}

// Every route that changes something refuses a form, but those with credentials of their own
// in the request, which no browser adds. A new route is found here by itself.
func TestEveryChangingRouteRefusesForms(t *testing.T) {
	ownCredentials := regexp.MustCompile(`^/api/(webhooks/\{slug\}|push/device/.*|ssh/client/register|ssh/pods/.*)$|^/_matrix/`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	route := regexp.MustCompile(`Handle(?:Func)?\("(POST|PUT|PATCH|DELETE) ([^"]+)"`)
	srv, _, cookie := signedIn(t)
	n := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range route.FindAllStringSubmatch(string(src), -1) {
			if ownCredentials.MatchString(m[2]) || strings.HasSuffix(m[2], "/") {
				continue
			}
			n++
			path := regexp.MustCompile(`\{[^}]+\}`).ReplaceAllString(m[2], "x")
			for _, headers := range [][]string{
				{"Origin", fidoOrigin, "Content-Type", "text/plain"},
				{"Origin", fidoOrigin, "Content-Type", "application/x-www-form-urlencoded"},
				{"Origin", fidoOrigin, "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Content-Type", "multipart/form-data; boundary=x"},
			} {
				if rec := send(srv, m[1], path, formBody, cookie, headers...); !refusedAsForm(rec) {
					t.Errorf("%s %s, %v: %d %s", m[1], m[2], headers[2:], rec.Code, rec.Body)
				}
			}
		}
	}
	if n < 100 {
		t.Errorf("only %d routes found", n)
	}
}

// What the page and programs send gets to its handler.
func TestRequestsThatAreNoForms(t *testing.T) {
	h := newPodFileHarness(t)
	var clip bytes.Buffer
	mw := multipart.NewWriter(&clip)
	if fw, err := mw.CreateFormFile("file", "a.webm"); err != nil {
		t.Fatal(err)
	} else if _, err := io.WriteString(fw, "sound"); err != nil {
		t.Fatal(err)
	}
	mw.Close()
	pod := "/api/pods/" + h.pod.ID
	for name, c := range map[string]struct {
		method, path, contentType, body string
		status                          int
	}{
		"JSON":              {"POST", "/api/pods", "application/json", `{"slug":"one"}`, http.StatusCreated},
		"JSON with charset": {"POST", "/api/pods", "Application/JSON; charset=utf-8", `{"slug":"two"}`, http.StatusCreated},
		"no type":           {"POST", "/api/pods", "", `{"slug":"three"}`, http.StatusCreated},
		"no body":           {"POST", pod + "/container/reset", "", "", http.StatusOK},
		"upload":            {"POST", pod + "/workspace/upload?path=/workspace/a.bin", "application/octet-stream", "bytes", http.StatusOK},
		"upload, own type":  {"POST", pod + "/workspace/upload?path=/workspace/a.png", "image/png", "bytes", http.StatusOK},
		"import":            {"POST", pod + "/workspace/import", "application/x-7z-compressed", "7z", http.StatusOK},
		"voice":             {"POST", "/api/transcribe", mw.FormDataContentType(), clip.String(), http.StatusServiceUnavailable}, // none is configured
		"voice as JSON":     {"POST", "/api/transcribe", "application/json", "{}", http.StatusServiceUnavailable},
	} {
		for _, browser := range []bool{true, false} {
			headers := []string{"X-Forwarded-User", "ryan@rymcg.tech"}
			if c.contentType != "" {
				headers = append(headers, "Content-Type", c.contentType)
			}
			body := c.body
			if browser {
				headers = append(headers, "Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "cors", "Sec-Fetch-Dest", "empty")
				body = strings.Replace(body, `{"slug":"`, `{"slug":"browser-`, 1)
			}
			if rec := send(h.srv, c.method, c.path, body, nil, headers...); rec.Code != c.status {
				t.Errorf("%s, browser %v: %d %s, want %d", name, browser, rec.Code, rec.Body, c.status)
			}
		}
	}
	// The raw bodies are no way in for a form either.
	for _, path := range []string{pod + "/workspace/upload?path=/workspace/a", pod + "/workspace/import", "/api/transcribe"} {
		if rec := send(h.srv, "POST", path, formBody, nil, "X-Forwarded-User", "ryan@rymcg.tech", "Content-Type", "text/plain"); !refusedAsForm(rec) {
			t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
		}
	}
}

// Requests that carry their own secret keep any Content-Type: webhook senders choose it, and
// some post forms.
func TestSelfAuthenticatedRoutesTakeAnyContentType(t *testing.T) {
	srv, _, _ := signedIn(t)
	for _, path := range []string{"/api/webhooks/none", "/api/push/device/register", "/api/ssh/client/register", "/api/ssh/pods/x/unlock/begin"} {
		want := send(srv, "POST", path, "{}", nil, "Content-Type", "application/json")
		for _, ct := range []string{"application/x-www-form-urlencoded", "text/plain", ""} {
			if rec := send(srv, "POST", path, "{}", nil, "Content-Type", ct); rec.Code != want.Code || refusedAsForm(rec) {
				t.Errorf("%s with %q: %d %s, want %d", path, ct, rec.Code, rec.Body, want.Code)
			}
		}
	}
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

// An image in a bot's text loads its URL without a click. That starts no Pod and makes no
// backup: of the API only files can be an image. A link starts no Pod either.
func TestImagesLoadOnlyFiles(t *testing.T) {
	h := newPodFileHarness(t)
	h.sb.bytes["/workspace/a.png"] = []byte("png")
	pod := "/api/pods/" + h.pod.ID
	const user = "ryan@rymcg.tech"
	for _, path := range []string{pod + "/binaries?wake=1", pod + "/workspace/export", pod + "/workspace/list", pod + "/workspace/view?path=/workspace/a.png", pod + "/volume?refresh=1", "/api/events", "/api/me"} {
		for _, dest := range []string{"image", "video", "style", "iframe"} {
			if rec := send(h.srv, "GET", path, "", nil, "X-Forwarded-User", user, "Sec-Fetch-Dest", dest, "Sec-Fetch-Mode", "no-cors"); rec.Code != http.StatusForbidden {
				t.Errorf("%s as %s: %d", path, dest, rec.Code)
			}
		}
	}
	if rec := send(h.srv, "GET", pod+"/binaries?wake=1", "", nil, "X-Forwarded-User", user, "Sec-Fetch-Dest", "document", "Sec-Fetch-Mode", "navigate"); rec.Code != http.StatusForbidden {
		t.Errorf("a link starts the Pod: %d", rec.Code)
	}
	for _, c := range [][3]string{
		{pod + "/files?path=/workspace/a.png", "image", "no-cors"},
		{pod + "/files?path=/workspace/a.png", "document", "navigate"},
		{pod + "/files?path=/workspace/a.png", "video", "no-cors"},
		{pod + "/binaries?wake=1", "empty", "cors"},
		{pod + "/binaries?wake=1", "", ""},
		{pod + "/workspace/export", "empty", "cors"},
		{"/api/me", "document", "navigate"},
		{"/favicon.svg", "image", "no-cors"},
	} {
		if rec := send(h.srv, "GET", c[0], "", nil, "X-Forwarded-User", user, "Sec-Fetch-Dest", c[1], "Sec-Fetch-Mode", c[2]); rec.Code != http.StatusOK {
			t.Errorf("%v: %d %s", c, rec.Code, rec.Body)
		}
	}
}
