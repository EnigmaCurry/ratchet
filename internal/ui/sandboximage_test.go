package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSandboxImageModuleNodeTests runs web/sandboximage.test.mjs (node --test)
// for the admin-only Pod sandbox image UI, and checks app.js wires it in.
func TestSandboxImageModuleNodeTests(t *testing.T) {
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	_ = get("/sandboximage.js")
	appJS := get("/app.js")
	for _, want := range []string{
		`import { sandboxImageRequestValue, renderSandboxImageField, adminSandboxImagesHTML, SANDBOX_IMAGE_AWAITING } from "/sandboximage.js";`,
		`${renderSandboxImageField(p, { admin: isAdmin(), isNew }, field)}`,
		`sandbox_image: sandboxImageRequestValue(get("sandbox_image"), { admin: isAdmin(), isNew: !form.dataset.podId }),`,
		`api("/api/admin/sandbox-images")`,
		`case "approve-pod-sandbox-image":`,
		`case "reset-pod-sandbox-image":`,
		`case "admin-reset-pod-sandbox-image":`,
		`vm.image_quarantined`,
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js is missing %q", want)
		}
	}
	if strings.Contains(appJS, `name="sandbox_image" value="${escAttr(p.sandbox_image`) {
		t.Error("app.js still renders the free-text sandbox image field for every user")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the sandboximage.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "sandboximage.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/sandboximage.test.mjs failed: %v\n%s", err, string(out))
	}
}
