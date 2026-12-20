package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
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

// TestTileWorkspacesImports: every name of /tile-workspaces.js that app.js
// uses is in its import list (the VM tests load both files as one script, so
// a missing import passes them and breaks only the real page).
func TestTileWorkspacesImports(t *testing.T) {
	appJS, _ := appJSForVM(t)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tile-workspaces.js", nil))
	mod := rec.Body.String()
	m := regexp.MustCompile(`(?s)import \{([^}]*)\} from "/tile-workspaces\.js";`).FindStringSubmatch(appJS)
	if m == nil {
		t.Fatal("app.js does not import /tile-workspaces.js")
	}
	imported := map[string]bool{}
	for _, n := range strings.Split(m[1], ",") {
		if n = strings.TrimSpace(n); n != "" {
			imported[n] = true
		}
	}
	rest := strings.Replace(appJS, m[0], "", 1)
	for _, e := range regexp.MustCompile(`(?m)^export (?:const|function) ([A-Za-z_$][\w$]*)`).FindAllStringSubmatch(mod, -1) {
		if regexp.MustCompile(`\b`+regexp.QuoteMeta(e[1])+`\b`).MatchString(rest) && !imported[e[1]] {
			t.Errorf("app.js uses %s from /tile-workspaces.js without importing it", e[1])
		}
	}
}

// TestTileModulesImportsAllUsed: every name app.js imports from /tiles.js
// and /tile-workspaces.js is used in it (backlog #85: three imports had been
// left behind).
func TestTileModulesImportsAllUsed(t *testing.T) {
	appJS, _ := appJSForVM(t)
	for _, mod := range []string{"/tiles.js", "/tile-workspaces.js"} {
		m := regexp.MustCompile(`(?s)import \{([^}]*)\} from "` + regexp.QuoteMeta(mod) + `";`).FindStringSubmatch(appJS)
		if m == nil {
			t.Fatalf("app.js does not import %s", mod)
		}
		rest := strings.Replace(appJS, m[0], "", 1)
		for _, n := range strings.Split(m[1], ",") {
			if n = strings.TrimSpace(n); n != "" && !regexp.MustCompile(`\b`+regexp.QuoteMeta(n)+`\b`).MatchString(rest) {
				t.Errorf("app.js imports %s from %s and never uses it", n, mod)
			}
		}
	}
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
