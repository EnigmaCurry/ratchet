package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPodLimitsModuleNodeTests runs web/podlimits.test.mjs (node --test), and checks that
// the embedded app.js shows its hints at the limit fields of the Pod settings.
func TestPodLimitsModuleNodeTests(t *testing.T) {
	for path, wants := range map[string][]string{
		"/podlimits.js": {"quota_cpu_cap", "quota_memory_cap_mb"},
		"/app.js":       {`from "/podlimits.js";`, `esc(limitHint(cpuHint, p, "cpu"))`, `esc(limitHint(memHint, p, "memory"))`},
	} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		for _, want := range wants {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s is missing %q", path, want)
			}
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the podlimits.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "podlimits.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/podlimits.test.mjs failed: %v\n%s", err, string(out))
	}
}
