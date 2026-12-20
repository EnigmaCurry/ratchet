package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"
)

// securityKeysVMJS is the embedded /securitykeys.js with its export keywords
// removed, for VM tests that run app.js slices using its helpers (which are
// imports inside app.js).
func securityKeysVMJS(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/securitykeys.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /securitykeys.js: status = %d", rec.Code)
	}
	return exportKeywordRE.ReplaceAllString(rec.Body.String(), "")
}

// TestSecurityKeysModuleNodeTests runs web/securitykeys.test.mjs (node --test)
// against the Security modal key helpers, so `go test ./...` covers it.
func TestSecurityKeysModuleNodeTests(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the securitykeys.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "securitykeys.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/securitykeys.test.mjs failed: %v\n%s", err, string(out))
	}
}
