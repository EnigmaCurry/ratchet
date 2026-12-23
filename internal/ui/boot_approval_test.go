package ui

import (
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

func TestBootApprovalUIEmbeddedAndUnitTests(t *testing.T) {
	for file, want := range map[string]string{
		"dist/boot-approval.js": "renderBootApprovalCardHTML",
		"dist/app.js":           "/boot-approval.js",
	} {
		raw, err := fs.ReadFile(distFS, file)
		if err != nil {
			t.Fatalf("embedded UI: %v", err)
		}
		if !strings.Contains(string(raw), want) {
			t.Fatalf("%s does not contain %q", file, want)
		}
	}
	nodePath := findNodeBinary()
	if nodePath == "" {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/boot-approval.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/boot-approval.test.mjs failed: %v\n%s", err, out)
	}
}
