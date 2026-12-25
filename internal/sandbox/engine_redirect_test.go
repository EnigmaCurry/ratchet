package sandbox

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestEngineRedirectIsRefused: no request goes where the engine's address redirects to, also
// not one with a body, such as the Pod's env.
func TestEngineRedirectIsRefused(t *testing.T) {
	var mu sync.Mutex
	var got []string
	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.Method+" "+r.URL.Path+" "+string(body))
		_, _ = io.WriteString(w, "{}")
	}))
	defer away.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, away.URL+r.URL.Path, code)
		}))
		c, err := NewDockerClient(engine.URL)
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			if _, err := c.doJSON(t.Context(), method, "/containers/create", nil, map[string]string{"Env": "SECRET"}, nil); err == nil || !strings.Contains(err.Error(), "the engine redirects to") {
				t.Errorf("%d, %s: %v", code, method, err)
			}
		}
		engine.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 0 {
		t.Errorf("sent to another server: %q", got)
	}
}
