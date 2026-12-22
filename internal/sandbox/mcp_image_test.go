package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/skills"
)

// TestSandboxDockerfileMCPHeredocsMatchSource keeps the ratchet-mcp build stage
// and built-in MCP skill heredocs in internal/sandbox/sandbox.Dockerfile
// identical to cmd/ratchet-mcp/main.go, internal/mcpclient/*.go, and
// internal/skills/builtin/mcp/SKILL.md so the Dockerfile builds on its own
// (including via `ratchet sandbox build`).
func TestSandboxDockerfileMCPHeredocsMatchSource(t *testing.T) {
	df := EmbeddedSandboxDockerfile

	extractHeredoc := func(open, closeTag string) string {
		t.Helper()
		i := strings.Index(df, open)
		if i < 0 {
			t.Fatalf("sandbox Dockerfile missing heredoc %q", strings.TrimSpace(open))
		}
		body := df[i+len(open):]
		j := strings.Index(body, "\n"+closeTag+"\n")
		if j < 0 {
			t.Fatalf("heredoc %q is not closed by %s", strings.TrimSpace(open), closeTag)
		}
		return body[:j+1]
	}

	// Verify cmd/ratchet-mcp/main.go matches.
	repoRoot := filepath.Join("..", "..")
	mainSrc, err := os.ReadFile(filepath.Join(repoRoot, "cmd", "ratchet-mcp", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	if got := extractHeredoc("COPY <<'RATCHET_MCP_EOF' /src/cmd/ratchet-mcp/main.go\n", "RATCHET_MCP_EOF"); got != string(mainSrc) {
		t.Fatal("cmd/ratchet-mcp/main.go heredoc in sandbox.Dockerfile drifted from cmd/ratchet-mcp/main.go")
	}

	// Verify every non-test Go file in internal/mcpclient matches verbatim.
	mcpDir := filepath.Join(repoRoot, "internal", "mcpclient")
	entries, err := os.ReadDir(mcpDir)
	if err != nil {
		t.Fatal(err)
	}
	var goFiles []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		goFiles = append(goFiles, e.Name())
	}
	sort.Strings(goFiles)
	if len(goFiles) == 0 {
		t.Fatal("no non-test Go files found in internal/mcpclient")
	}
	for _, name := range goFiles {
		src, err := os.ReadFile(filepath.Join(mcpDir, name))
		if err != nil {
			t.Fatal(err)
		}
		open := "COPY <<'RATCHET_MCP_EOF' /src/internal/mcpclient/" + name + "\n"
		if got := extractHeredoc(open, "RATCHET_MCP_EOF"); got != string(src) {
			t.Fatalf("internal/mcpclient/%s heredoc in sandbox.Dockerfile drifted from source", name)
		}
	}

	// Verify built-in MCP SKILL.md matches.
	skillOpen := "COPY --chmod=0644 <<'RATCHET_MCP_SKILL_EOF' " + skills.BuiltinSkillsRoot + "/mcp/SKILL.md\n"
	if got := extractHeredoc(skillOpen, "RATCHET_MCP_SKILL_EOF"); got != skills.BuiltinSkillMCPSource() {
		t.Fatal("built-in mcp SKILL.md heredoc in sandbox.Dockerfile drifted from internal/skills/builtin/mcp/SKILL.md")
	}

	for _, want := range []string{
		"FROM golang:1.26-trixie AS ratchet-mcp\n",
		"RUN cd /src && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/ratchet-mcp ./cmd/ratchet-mcp\n",
		"COPY --from=ratchet-mcp /out/ratchet-mcp /usr/local/bin/ratchet-mcp\n",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("sandbox Dockerfile missing %q", want)
		}
	}
}

func TestRunBashExportsRatchetBotEnv(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	f.commandHandler = func(slug, cmd string) (string, int, time.Duration) {
		return "ok", 0, 0
	}
	pod := testPod("mcpbot")
	if _, err := m.RunBash(context.Background(), model.BashRequest{
		Pod:         pod,
		BotName:     "coder",
		Command:     "echo hi",
		WaitSeconds: 5,
	}); err != nil {
		t.Fatalf("RunBash: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	found := false
	for _, ex := range f.execs {
		for _, kv := range ex.cfg.Env {
			if kv == "RATCHET_BOT=coder" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected RATCHET_BOT=coder in RunBash exec env")
	}
}
