package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPodSlugModuleNodeTests runs web/podslug.test.mjs (node --test) for the
// client-side Pod slug check, and checks the embedded app.js wires it in.
func TestPodSlugModuleNodeTests(t *testing.T) {
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	if mod := get("/podslug.js"); !strings.Contains(mod, "/^[a-z0-9][a-z0-9_-]{0,62}$/") {
		t.Error("/podslug.js does not carry the server's slug charset (model.PodSlugPattern)")
	}
	appJS := get("/app.js")
	for _, want := range []string{
		`from "/podslug.js";`,
		`pattern="${escAttr(POD_SLUG_INPUT_PATTERN)}"`,
		`slugInp.setCustomValidity(podSlugProblem(slugInp.value))`,
		`const slugProblem = podId ? "" : podSlugProblem(body.slug);`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js is missing %q", want)
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the podslug.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "podslug.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/podslug.test.mjs failed: %v\n%s", err, string(out))
	}
}
