package actor

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/skills"
)

func TestToolReadFileServesBuiltinMCPSkillWithoutSandbox(t *testing.T) {
	e := &Engine{}
	tc := &toolCtx{
		ctx: context.Background(),
		pod: model.Pod{ID: "p1", Slug: "p1"},
		bot: model.Bot{ID: "b1", Name: "coder"},
	}
	got, err := e.toolReadFile(tc, map[string]any{
		"path":       skills.BuiltinSkillsRoot + "/mcp/SKILL.md",
		"start_line": 1,
		"end_line":   15,
	})
	if err != nil {
		t.Fatalf("toolReadFile builtin skill: %v", err)
	}
	if !strings.Contains(got, "1: ---") || !strings.Contains(got, "name: mcp") {
		t.Fatalf("unexpected builtin skill content:\n%s", got)
	}
}
