// Package skills implements layered SKILL.md discovery, precedence resolution,
// the zero-wakeup cache for reaped Pods, and Git skill repository management.
package skills

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// Scope constants for skills.
const (
	scopeBot     = "bot"
	scopePod     = "pod"
	scopeGlobal  = "global"
	scopeBuiltin = "builtin"
)

// Manager discovers and manages user-installable skills.
type Manager struct {
	globalSkillsDir string
	store           model.Store
	sandbox         model.SandboxManager
}

// NewManager constructs a SkillManager. sandbox and store may be nil for
// read-only discovery in constrained contexts; Git management requires store.
func NewManager(globalSkillsDir string, store model.Store, sandbox model.SandboxManager) *Manager {
	return &Manager{
		globalSkillsDir: globalSkillsDir,
		store:           store,
		sandbox:         sandbox,
	}
}

// ResolveForBot returns only the enabled skills for a bot, ordered by name.
func (m *Manager) ResolveForBot(ctx context.Context, pod model.Pod, bot model.Bot) ([]model.SkillMeta, error) {
	skills, err := m.discover(ctx, &pod, &bot)
	if err != nil {
		return nil, err
	}
	podDisabled := toSet(pod.DisabledSkills)
	botDisabled := toSet(bot.DisabledSkills)
	out := make([]model.SkillMeta, 0, len(skills))
	for _, s := range skills {
		if podDisabled[s.Name] || botDisabled[s.Name] {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// ListAll returns every discovered skill, marking disabled ones Enabled=false.
func (m *Manager) ListAll(ctx context.Context, pod *model.Pod, bot *model.Bot) ([]model.SkillMeta, error) {
	skills, err := m.discover(ctx, pod, bot)
	if err != nil {
		return nil, err
	}
	podDisabled := map[string]bool{}
	if pod != nil {
		podDisabled = toSet(pod.DisabledSkills)
	}
	botDisabled := map[string]bool{}
	if bot != nil {
		botDisabled = toSet(bot.DisabledSkills)
	}
	for i := range skills {
		if podDisabled[skills[i].Name] || botDisabled[skills[i].Name] {
			skills[i].Enabled = false
		}
	}
	return skills, nil
}

// FormatSkillsIndex renders a deterministic, byte-stable Markdown index of
// enabled skills for the static system prompt. Empty when no skills are enabled.
func (m *Manager) FormatSkillsIndex(skills []model.SkillMeta) string {
	enabled := make([]model.SkillMeta, 0, len(skills))
	for _, s := range skills {
		if s.Enabled {
			enabled = append(enabled, s)
		}
	}
	if len(enabled) == 0 {
		return ""
	}
	sort.Slice(enabled, func(i, j int) bool { return enabled[i].Name < enabled[j].Name })

	var sb strings.Builder
	sb.WriteString("Available skills (read the full `SKILL.md` with `read_file` when relevant):\n")
	for _, s := range enabled {
		sb.WriteString(fmt.Sprintf("- **%s** (`%s`)", s.Name, s.SandboxPath))
		if s.Description != "" {
			sb.WriteString(": " + s.Description)
		}
		sb.WriteString("\n")
	}
	return strings.TrimRight(sb.String(), "\n")
}

// discover merges builtin, global, pod and bot skills with bot > pod > global > builtin precedence.
func (m *Manager) discover(ctx context.Context, pod *model.Pod, bot *model.Bot) ([]model.SkillMeta, error) {
	merged := map[string]model.SkillMeta{}

	builtins, err := discoverBuiltin()
	if err != nil {
		return nil, err
	}
	for _, s := range builtins {
		merged[s.Name] = s
	}

	globals, err := m.discoverGlobal()
	if err != nil {
		return nil, err
	}
	for _, s := range globals {
		merged[s.Name] = s
	}

	if m.sandbox != nil && pod != nil {
		botName := ""
		if bot != nil {
			botName = bot.Name
		}
		podBot, err := m.loadPodBotSkills(ctx, *pod, botName)
		if err != nil {
			return nil, err
		}
		sort.Slice(podBot, func(i, j int) bool {
			if podBot[i].Name != podBot[j].Name {
				return podBot[i].Name < podBot[j].Name
			}
			return podBot[i].Scope < podBot[j].Scope
		})
		for _, s := range podBot {
			if s.Scope == scopePod {
				merged[s.Name] = s
			}
		}
		for _, s := range podBot {
			if s.Scope == scopeBot {
				merged[s.Name] = s
			}
		}
	}

	result := make([]model.SkillMeta, 0, len(merged))
	for _, s := range merged {
		result = append(result, s)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

// discoverGlobal walks the Control Plane skills directory for SKILL.md files.
func (m *Manager) discoverGlobal() ([]model.SkillMeta, error) {
	if m.globalSkillsDir == "" {
		return nil, nil
	}
	if _, err := os.Stat(m.globalSkillsDir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var out []model.SkillMeta
	err := filepath.WalkDir(m.globalSkillsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() != "SKILL.md" {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		fallback := filepath.Base(filepath.Dir(path))
		name, desc := parseFrontmatter(string(content), fallback)
		rel, relErr := filepath.Rel(m.globalSkillsDir, path)
		if relErr != nil {
			rel = path
		}
		out = append(out, model.SkillMeta{
			Name:        name,
			Description: desc,
			Scope:       scopeGlobal,
			SandboxPath: "/opt/ratchet/skills/" + filepath.ToSlash(rel),
			HostPath:    path,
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

// loadPodBotSkills reads pod/bot skills from an active container or the
// zero-wakeup cache when the container is reaped.
func (m *Manager) loadPodBotSkills(ctx context.Context, pod model.Pod, botName string) ([]model.SkillMeta, error) {
	entries, active, err := m.sandbox.ListPodSkillFilesIfActive(ctx, pod, botName)
	if err != nil {
		return nil, err
	}
	if active {
		skills := parseEntries(entries)
		if m.store != nil {
			_ = m.store.SaveCachedPodSkills(ctx, pod.ID, botName, skills)
		}
		return skills, nil
	}

	if m.store == nil {
		return nil, nil
	}
	cached, err := m.store.GetCachedPodSkills(ctx, pod.ID, botName)
	if err != nil {
		// A locked encrypted Pod must not leak cached pod skills, but it also
		// must not fail the whole ListSkills call: global skills still load.
		if errors.Is(err, model.ErrPodLocked) {
			return nil, nil
		}
		return nil, err
	}
	for i := range cached {
		cached[i].Enabled = true
	}
	return cached, nil
}

func parseEntries(entries []model.SkillFileEntry) []model.SkillMeta {
	skills := make([]model.SkillMeta, 0, len(entries))
	for _, e := range entries {
		fallback := filepath.Base(filepath.Dir(e.SandboxPath))
		name, desc := parseFrontmatter(e.Content, fallback)
		scope := e.Scope
		if scope != scopePod && scope != scopeBot {
			scope = scopePod
		}
		skills = append(skills, model.SkillMeta{
			Name:        name,
			Description: desc,
			Scope:       scope,
			SandboxPath: e.SandboxPath,
			Enabled:     true,
		})
	}
	return skills
}

// parseFrontmatter extracts name and description from a SKILL.md YAML header.
func parseFrontmatter(content, fallbackName string) (string, string) {
	name := strings.TrimSpace(fallbackName)
	description := ""
	content = strings.TrimPrefix(content, "\ufeff")
	content = strings.ReplaceAll(content, "\r\n", "\n")
	if !strings.HasPrefix(content, "---\n") {
		return name, description
	}
	body := strings.TrimPrefix(content, "---\n")
	end := strings.Index(body, "\n---")
	if end < 0 {
		return name, description
	}
	fm := body[:end]

	var parsed struct {
		Name        string `yaml:"name"`
		Description string `yaml:"description"`
	}
	if err := yaml.Unmarshal([]byte(fm), &parsed); err == nil {
		if v := strings.TrimSpace(parsed.Name); v != "" {
			name = v
		}
		description = strings.TrimSpace(parsed.Description)
	}
	return name, description
}

// InstallFromGit clones a Git skill repository for the requested scope and
// records the resulting SkillSource.
func (m *Manager) InstallFromGit(ctx context.Context, req model.InstallSkillRequest, pod *model.Pod) (model.SkillSource, error) {
	repoURL := strings.TrimSpace(req.RepoURL)
	if repoURL == "" {
		return model.SkillSource{}, errors.New("skills: repo_url is required")
	}
	slug := slugFromRepoURL(repoURL)
	if slug == "" {
		return model.SkillSource{}, errors.New("skills: cannot derive a repository name from URL")
	}

	src := model.SkillSource{
		ID:        uuid.NewString(),
		Scope:     req.Scope,
		Name:      slug,
		RepoURL:   repoURL,
		Ref:       req.Ref,
		UpdatedAt: time.Now(),
	}

	switch req.Scope {
	case scopeGlobal:
		if m.globalSkillsDir == "" {
			return model.SkillSource{}, errors.New("skills: global skills directory is not configured")
		}
		dest := filepath.Join(m.globalSkillsDir, slug)
		if err := gitClone(ctx, repoURL, req.Ref, dest); err != nil {
			return model.SkillSource{}, err
		}
		src.LocalPath = dest
	case scopePod:
		if m.sandbox == nil || pod == nil {
			return model.SkillSource{}, errors.New("skills: pod-scoped install requires a sandbox and a pod")
		}
		dest := "/workspace/skills/" + slug
		cmd := buildCloneCommand(repoURL, req.Ref, dest) + "\n" + symlinkCommand(dest)
		res, err := m.sandbox.RunBash(ctx, model.BashRequest{Pod: *pod, Command: cmd})
		if err != nil {
			return model.SkillSource{}, err
		}
		if res.ExitCode != 0 {
			return model.SkillSource{}, fmt.Errorf("skills: pod clone failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Output))
		}
		src.LocalPath = dest
		src.PodID = pod.ID
		// Refresh the zero-wakeup cache while the container is awake.
		_ = m.refreshPodSkills(ctx, *pod, "")
	default:
		return model.SkillSource{}, fmt.Errorf("skills: unknown scope %q", req.Scope)
	}

	if m.store == nil {
		return src, nil
	}
	return m.store.CreateSkillSource(ctx, src)
}

// UpdateSource pulls the latest ref for an installed skill source.
func (m *Manager) UpdateSource(ctx context.Context, sourceID string) (model.SkillSource, error) {
	if m.store == nil {
		return model.SkillSource{}, errors.New("skills: store is required")
	}
	src, err := m.store.GetSkillSource(ctx, sourceID)
	if err != nil {
		return model.SkillSource{}, err
	}

	switch src.Scope {
	case scopeGlobal:
		if err := gitPull(ctx, src.LocalPath); err != nil {
			return src, err
		}
	case scopePod:
		if m.sandbox == nil {
			return src, errors.New("skills: sandbox is required for pod update")
		}
		pod, err := m.store.GetPod(ctx, src.PodID)
		if err != nil {
			return src, err
		}
		res, err := m.sandbox.RunBash(ctx, model.BashRequest{
			Pod:     pod,
			Command: "git -C " + shellQuote(src.LocalPath) + " pull --ff-only",
		})
		if err != nil {
			return src, err
		}
		if res.ExitCode != 0 {
			return src, fmt.Errorf("skills: pod pull failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Output))
		}
	default:
		return src, fmt.Errorf("skills: unknown scope %q", src.Scope)
	}

	now := time.Now()
	if err := m.store.TouchSkillSource(ctx, sourceID, now); err != nil {
		return src, err
	}
	src.UpdatedAt = now
	return src, nil
}

// RemoveSource deletes an installed skill repository and its DB record.
func (m *Manager) RemoveSource(ctx context.Context, sourceID string) error {
	if m.store == nil {
		return errors.New("skills: store is required")
	}
	src, err := m.store.GetSkillSource(ctx, sourceID)
	if err != nil {
		return err
	}

	switch src.Scope {
	case scopeGlobal:
		if err := removeUnderDir(m.globalSkillsDir, src.LocalPath); err != nil {
			return err
		}
	case scopePod:
		if m.sandbox == nil {
			return errors.New("skills: sandbox is required for pod removal")
		}
		pod, err := m.store.GetPod(ctx, src.PodID)
		if err != nil {
			return err
		}
		res, err := m.sandbox.RunBash(ctx, model.BashRequest{
			Pod:     pod,
			Command: "rm -rf " + shellQuote(src.LocalPath),
		})
		if err != nil {
			return err
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("skills: pod remove failed (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Output))
		}
	default:
		return fmt.Errorf("skills: unknown scope %q", src.Scope)
	}

	return m.store.DeleteSkillSource(ctx, sourceID)
}

func (m *Manager) refreshPodSkills(ctx context.Context, pod model.Pod, botName string) error {
	if m.sandbox == nil {
		return nil
	}
	entries, active, err := m.sandbox.ListPodSkillFilesIfActive(ctx, pod, botName)
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	if m.store == nil {
		return nil
	}
	return m.store.SaveCachedPodSkills(ctx, pod.ID, botName, parseEntries(entries))
}

func toSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		if v := strings.TrimSpace(it); v != "" {
			m[v] = true
		}
	}
	return m
}

// slugFromRepoURL derives a filesystem-safe slug from a Git URL.
func slugFromRepoURL(repoURL string) string {
	u := strings.TrimSpace(repoURL)
	u = strings.TrimSuffix(u, "/")
	u = strings.TrimSuffix(u, ".git")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return strings.TrimSpace(u)
}

func gitClone(ctx context.Context, repoURL, ref, dest string) error {
	args := []string{"clone", "--depth", "1"}
	if strings.TrimSpace(ref) != "" {
		args = append(args, "--branch", ref)
	}
	args = append(args, repoURL, dest)
	out, err := exec.CommandContext(ctx, "git", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("skills: git clone %s: %s: %w", repoURL, strings.TrimSpace(string(out)), err)
	}
	return nil
}

func gitPull(ctx context.Context, localPath string) error {
	out, err := exec.CommandContext(ctx, "git", "-C", localPath, "pull", "--ff-only").CombinedOutput()
	if err != nil {
		return fmt.Errorf("skills: git pull in %s: %s: %w", localPath, strings.TrimSpace(string(out)), err)
	}
	return nil
}

func buildCloneCommand(repoURL, ref, dest string) string {
	args := []string{"git", "clone", "--depth", "1"}
	if strings.TrimSpace(ref) != "" {
		args = append(args, "--branch", shellQuote(ref))
	}
	args = append(args, shellQuote(repoURL), shellQuote(dest))
	return strings.Join(args, " ")
}

// symlinkCommand symlinks <dest>/skills/<name> into /workspace/skills/<name> so
// multi-skill repositories are discoverable by the flat pod-local convention.
func symlinkCommand(dest string) string {
	d := shellQuote(dest)
	return fmt.Sprintf(`if [ -d %[1]s/skills ]; then for d in %[1]s/skills/*/; do n=$(basename "$d"); ln -sfn %[1]s/skills/"$n" /workspace/skills/"$n"; done; fi`, d)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func removeUnderDir(root, target string) error {
	cleanRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	cleanTarget, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("skills: refusing to remove %q outside %q", target, root)
	}
	return os.RemoveAll(cleanTarget)
}
