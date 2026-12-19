package ui

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// TestPodServicesModuleNodeTests runs web/podservices.test.mjs (node --test)
// against the Pod services and views model, so `go test ./...` covers it.
func TestPodServicesModuleNodeTests(t *testing.T) {
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the podservices.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "podservices.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/podservices.test.mjs failed: %v\n%s", err, string(out))
	}
}
