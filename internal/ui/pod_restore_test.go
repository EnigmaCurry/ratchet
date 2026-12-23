package ui

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPodRestoreUIEmbeddedAndUnitTests(t *testing.T) {
	for file, want := range map[string]string{"pod-restore.js": "readImportAnswer", "app.js": "/pod-restore.js"} {
		raw, err := distFS.ReadFile("dist/" + file)
		if err != nil || !strings.Contains(string(raw), want) {
			t.Fatalf("dist/%s has no %s (%v)", file, want, err)
		}
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/pod-restore.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/pod-restore.test.mjs failed: %v\n%s", err, out)
	}
}
