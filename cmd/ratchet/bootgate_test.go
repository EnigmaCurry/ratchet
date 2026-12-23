package main

import (
	"os"
	"regexp"
	"testing"
)

// TestSandboxIsGivenToTheServer: server.New makes the server the gate of the
// sandbox it is given (backlog #167). That covers every Pod only if main gives
// it the sandbox that everything else uses, before anything can start a Pod.
func TestSandboxIsGivenToTheServer(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, step := range []string{
		`\bsb, err := sandbox\.NewManager\(cfg\)`,
		`\bsrv := server\.New\(server\.Deps\{\n(\t\t\w+:.*\n)*\t\tSandbox:\s+sb,\n`,
		`\bsb\.StartReaper\(`,
		`\bengine\.Start\(`,
	} {
		at := regexp.MustCompile(step).FindIndex(src)
		if at == nil || at[0] < last {
			t.Fatalf("%s is missing from main.go, or comes too early", step)
		}
		last = at[0]
	}
}
