package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

var exportKeywordRE = regexp.MustCompile(`(?m)^export `)

// tilesScriptForVM returns the served /tiles.js with its `export` keywords
// removed, so the VM tests that cut app.js apart can load the tile model as a
// classic script into the same context (its functions become globals there,
// as they are imports inside app.js).
func tilesScriptForVM(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tiles.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /tiles.js: status = %d", rec.Code)
	}
	return exportKeywordRE.ReplaceAllString(rec.Body.String(), "")
}

// TestTilesModuleNodeTests runs web/tiles.test.mjs (node --test) against the
// tile model module, so `go test ./...` covers it.
func TestTilesModuleNodeTests(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the tiles.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "tiles.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, "--test", testFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node --test web/tiles.test.mjs failed: %v\n%s", err, string(out))
	}
}
