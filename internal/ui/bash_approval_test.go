package ui

import (
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

func TestBashApprovalUIEmbeddedAndUnitTests(t *testing.T) {
	raw, err := fs.ReadFile(distFS, "dist/bash-approval.js")
	if err != nil {
		t.Fatalf("dist/bash-approval.js missing from embedded UI: %v", err)
	}
	if !strings.Contains(string(raw), "renderBashApprovalCardHTML") {
		t.Fatalf("dist/bash-approval.js missing renderBashApprovalCardHTML")
	}

	appRaw, err := fs.ReadFile(distFS, "dist/app.js")
	if err != nil {
		t.Fatalf("dist/app.js missing: %v", err)
	}
	if !strings.Contains(string(appRaw), "/bash-approval.js") {
		t.Fatalf("dist/app.js does not import /bash-approval.js")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	cmd := exec.Command(nodePath, "--test", "../../web/bash-approval.test.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node --test web/bash-approval.test.mjs failed: %v\n%s", err, string(out))
	}
}
