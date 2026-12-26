package ui

import (
	"os/exec"
	"testing"
)

// TestTaskOutputUnitTests runs web/task-output.test.mjs: a task's deliverable as Markdown.
func TestTaskOutputUnitTests(t *testing.T) {
	nodePath := findNodeBinary()
	if nodePath == "" {
		t.Skip("node not installed")
	}
	if out, err := exec.Command(nodePath, "--test", "../../web/task-output.test.mjs").CombinedOutput(); err != nil {
		t.Fatalf("node --test web/task-output.test.mjs failed: %v\n%s", err, out)
	}
}
