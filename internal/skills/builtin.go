package skills

import (
	"embed"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// BuiltinSkillsRoot is the read-only sandbox path prefix under which Ratchet's
// built-in skills are exposed to bots (and copied into the sandbox image).
const BuiltinSkillsRoot = "/opt/ratchet/builtin-skills"

//go:embed builtin/*/SKILL.md
var builtinFS embed.FS

// BuiltinSkillMCPSource returns the canonical embedded MCP SKILL.md content.
func BuiltinSkillMCPSource() string {
	b, _ := builtinFS.ReadFile("builtin/mcp/SKILL.md")
	return string(b)
}

// ReadBuiltinFile resolves a sandbox path under BuiltinSkillsRoot (for example
// "/opt/ratchet/builtin-skills/mcp/SKILL.md") against the embedded built-in
// skills filesystem.
func ReadBuiltinFile(sandboxPath string) (string, bool) {
	clean := path.Clean(filepath.ToSlash(strings.TrimSpace(sandboxPath)))
	prefix := BuiltinSkillsRoot + "/"
	if !strings.HasPrefix(clean, prefix) {
		return "", false
	}
	rel := strings.TrimPrefix(clean, prefix)
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") {
		return "", false
	}
	b, err := builtinFS.ReadFile(path.Join("builtin", rel))
	if err != nil {
		return "", false
	}
	return string(b), true
}

func discoverBuiltin() ([]model.SkillMeta, error) {
	var out []model.SkillMeta
	err := fs.WalkDir(builtinFS, "builtin", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "SKILL.md" {
			return nil
		}
		content, err := builtinFS.ReadFile(p)
		if err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, "builtin/")
		fallback := path.Base(path.Dir(rel))
		name, desc := parseFrontmatter(string(content), fallback)
		out = append(out, model.SkillMeta{
			Name:        name,
			Description: desc,
			Scope:       scopeBuiltin,
			SandboxPath: BuiltinSkillsRoot + "/" + rel,
			Enabled:     true,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].SandboxPath < out[j].SandboxPath
	})
	return out, nil
}
