package ui

import (
	"os/exec"
	"testing"
)

// TestImageSettingsNodeTests runs web/image-settings.test.mjs: what the page says after
// the image settings are saved.
func TestImageSettingsNodeTests(t *testing.T) {
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/image-settings.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/image-settings.test.mjs failed: %v\n%s", err, out)
	}
}
