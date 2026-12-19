package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
)

var (
	exportKeywordRE = regexp.MustCompile(`(?m)^export `)
	importLineRE    = regexp.MustCompile(`(?m)^import [^\n]*;\n`)
)

// servedModuleForVM returns a served ES module with its `export` keywords and
// `import` lines removed, so it loads as a classic script.
func servedModuleForVM(t *testing.T, path string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s: status = %d", path, rec.Code)
	}
	return importLineRE.ReplaceAllString(exportKeywordRE.ReplaceAllString(rec.Body.String(), ""), "")
}

// tilesScriptForVM returns the tile model, the served /tiles.js and
// /tile-workspaces.js (which imports from it), as one classic script, so the
// VM tests that cut app.js apart can load it into the same context (its
// functions become globals there, as they are imports inside app.js).
func tilesScriptForVM(t *testing.T) string {
	t.Helper()
	return servedModuleForVM(t, "/tiles.js") + "\n" + servedModuleForVM(t, "/tile-workspaces.js")
}

// TestTilesModuleNodeTests runs web/tiles.test.mjs (node --test) against the
// tile model module, so `go test ./...` covers it.
func TestTilesModuleNodeTests(t *testing.T) {
	runWebNodeTest(t, "tiles.test.mjs")
}

// TestTileWorkspacesModuleNodeTests runs web/tile-workspaces.test.mjs (node
// --test) against the tile workspaces module.
func TestTileWorkspacesModuleNodeTests(t *testing.T) {
	runWebNodeTest(t, "tile-workspaces.test.mjs")
}

func runWebNodeTest(t *testing.T, name string) {
	t.Helper()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the web/" + name + " node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", name))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, "--test", testFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node --test web/%s failed: %v\n%s", name, err, string(out))
	}
}
