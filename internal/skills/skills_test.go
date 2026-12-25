package skills

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func writeSkill(t *testing.T, dir, name, description string) string {
	t.Helper()
	path := filepath.Join(dir, name, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# " + name + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseFrontmatter(t *testing.T) {
	name, desc := parseFrontmatter("---\nname: deploy\ndescription: Deploys things\n---\n# body\n", "fallback")
	if name != "deploy" || desc != "Deploys things" {
		t.Fatalf("got name=%q desc=%q", name, desc)
	}

	// Missing name falls back to the directory name.
	name, desc = parseFrontmatter("---\ndescription: only desc\n---\n", "my-dir")
	if name != "my-dir" || desc != "only desc" {
		t.Fatalf("got name=%q desc=%q", name, desc)
	}

	// No frontmatter at all.
	name, _ = parseFrontmatter("# just markdown\n", "plain")
	if name != "plain" {
		t.Fatalf("fallback name = %q", name)
	}

	// CRLF line endings.
	name, desc = parseFrontmatter("---\r\nname: crlf\r\ndescription: d\r\n---\r\n", "fb")
	if name != "crlf" || desc != "d" {
		t.Fatalf("crlf name=%q desc=%q", name, desc)
	}
}

func TestPrecedenceBotOverPodOverGlobal(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "global alpha")
	writeSkill(t, dir, "common", "global common")

	sandbox := &fakeSandbox{
		listActive: true,
		listEntries: []model.SkillFileEntry{
			{Scope: "pod", SandboxPath: "/workspace/skills/common/SKILL.md", Content: "---\nname: common\ndescription: pod common\n---\n"},
			{Scope: "pod", SandboxPath: "/workspace/skills/podium/SKILL.md", Content: "---\nname: podium\ndescription: pod podium\n---\n"},
			{Scope: "bot", SandboxPath: "/workspace/bots/coder/skills/common/SKILL.md", Content: "---\nname: common\ndescription: bot common\n---\n"},
			{Scope: "bot", SandboxPath: "/workspace/bots/coder/skills/bravo/SKILL.md", Content: "---\nname: bravo\ndescription: bot bravo\n---\n"},
		},
	}

	m := NewManager(dir, nil, sandbox)
	got, err := m.ResolveForBot(context.Background(),
		model.Pod{ID: "pod1"}, model.Bot{Name: "coder"})
	if err != nil {
		t.Fatalf("ResolveForBot: %v", err)
	}

	names := make([]string, len(got))
	for i, s := range got {
		names[i] = s.Name
	}
	if want := []string{"alpha", "bravo", "common", "mcp", "podium"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}

	// The "common" collision must resolve to the bot scope.
	for _, s := range got {
		if s.Name == "common" {
			if s.Scope != "bot" || s.Description != "bot common" {
				t.Fatalf("common resolved to scope=%q desc=%q", s.Scope, s.Description)
			}
		}
	}
}

func TestDisabledFiltering(t *testing.T) {
	dir := t.TempDir()
	writeSkill(t, dir, "alpha", "desc a")
	writeSkill(t, dir, "bravo", "desc b")
	writeSkill(t, dir, "charlie", "desc c")

	m := NewManager(dir, nil, nil)

	pod := model.Pod{ID: "p", DisabledSkills: []string{"alpha"}}
	bot := model.Bot{Name: "b", DisabledSkills: []string{"bravo"}}

	// ResolveForBot omits disabled skills entirely (built-in mcp stays enabled).
	resolved, err := m.ResolveForBot(context.Background(), pod, bot)
	if err != nil {
		t.Fatalf("ResolveForBot: %v", err)
	}
	resolvedNames := make([]string, len(resolved))
	for i, s := range resolved {
		resolvedNames[i] = s.Name
	}
	if want := []string{"charlie", "mcp"}; !reflect.DeepEqual(resolvedNames, want) {
		t.Fatalf("resolved = %v, want %v", resolvedNames, want)
	}

	// ListAll keeps disabled skills with Enabled=false.
	all, err := m.ListAll(context.Background(), &pod, &bot)
	if err != nil {
		t.Fatalf("ListAll: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("ListAll len = %d, want 4", len(all))
	}
	enabled := map[string]bool{}
	for _, s := range all {
		enabled[s.Name] = s.Enabled
	}
	if enabled["alpha"] || enabled["bravo"] {
		t.Fatalf("disabled skills should be Enabled=false: %v", enabled)
	}
	if !enabled["charlie"] {
		t.Fatalf("charlie should be enabled: %v", enabled)
	}
}

func TestReapedPodCacheFallback(t *testing.T) {
	store := newFakeStore()
	store.cachedPodSkills["pod1|coder"] = []model.SkillMeta{
		{Name: "cached-pod", Description: "pod cached", Scope: "pod", SandboxPath: "/workspace/skills/cached-pod/SKILL.md", Enabled: true},
		{Name: "cached-bot", Description: "bot cached", Scope: "bot", SandboxPath: "/workspace/bots/coder/skills/cached-bot/SKILL.md", Enabled: true},
	}

	sandbox := &fakeSandbox{listActive: false} // reaped
	m := NewManager(t.TempDir(), store, sandbox)

	got, err := m.ResolveForBot(context.Background(),
		model.Pod{ID: "pod1"}, model.Bot{Name: "coder"})
	if err != nil {
		t.Fatalf("ResolveForBot: %v", err)
	}

	names := make([]string, len(got))
	for i, s := range got {
		names[i] = s.Name
	}
	sort.Strings(names)
	if want := []string{"cached-bot", "cached-pod", "mcp"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	if !sandbox.listCalled {
		t.Fatal("ListPodSkillFilesIfActive should have been called to check liveness")
	}
}

func TestFormatSkillsIndexByteStable(t *testing.T) {
	m := NewManager("", nil, nil)
	skills := []model.SkillMeta{
		{Name: "zebra", Description: "z", Scope: "global", SandboxPath: "/opt/ratchet/skills/zebra/SKILL.md", Enabled: true},
		{Name: "alpha", Description: "a", Scope: "bot", SandboxPath: "/workspace/bots/x/skills/alpha/SKILL.md", Enabled: true},
		{Name: "middle", Description: "", Scope: "pod", SandboxPath: "/workspace/skills/middle/SKILL.md", Enabled: false},
		{Name: "mango", Description: "m", Scope: "pod", SandboxPath: "/workspace/skills/mango/SKILL.md", Enabled: true},
	}

	a := m.FormatSkillsIndex(skills)
	b := m.FormatSkillsIndex(skills)
	if a != b {
		t.Fatalf("index not byte-stable:\n%q\n%q", a, b)
	}
	if a == "" {
		t.Fatal("expected non-empty index")
	}
	if !strings.Contains(a, "**alpha**") || !strings.Contains(a, "**zebra**") {
		t.Fatalf("index missing skills: %s", a)
	}
	if strings.Contains(a, "middle") {
		t.Fatalf("disabled skill should be omitted: %s", a)
	}
	// alpha must sort before zebra regardless of input order.
	if strings.Index(a, "alpha") > strings.Index(a, "zebra") {
		t.Fatalf("index not sorted: %s", a)
	}

	if got := m.FormatSkillsIndex([]model.SkillMeta{{Name: "x", Enabled: false}}); got != "" {
		t.Fatalf("all-disabled should return empty, got %q", got)
	}
}

func TestInstallUpdateRemoveGlobal(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	tmp := t.TempDir()
	srcRepo := filepath.Join(tmp, "src")
	runGit(t, tmp, "init", "-b", "main", "src")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(srcRepo, "SKILL.md"), []byte("---\nname: deploy\ndescription: deploys\n---\n# deploy\n"), 0o644)
	runGit(t, srcRepo, "add", ".")
	runGit(t, srcRepo, "-c", "user.name=test", "-c", "user.email=t@e", "commit", "-m", "initial")

	store := newFakeStore()
	skillsDir := filepath.Join(tmp, "skills")
	m := NewManager(skillsDir, store, nil)

	src, err := m.InstallFromGit(context.Background(), model.InstallSkillRequest{
		Scope:   "global",
		RepoURL: srcRepo,
	}, nil)
	if err != nil {
		t.Fatalf("InstallFromGit: %v", err)
	}
	if src.Scope != "global" || src.Name != "src" {
		t.Fatalf("src = %+v", src)
	}
	cloned := filepath.Join(skillsDir, "src", "SKILL.md")
	if _, err := os.Stat(cloned); err != nil {
		t.Fatalf("clone missing SKILL.md: %v", err)
	}
	if len(store.sources) != 1 {
		t.Fatalf("sources recorded = %d", len(store.sources))
	}

	// Add a second commit to the source repo and pull it.
	os.WriteFile(filepath.Join(srcRepo, "extra.txt"), []byte("second"), 0o644)
	runGit(t, srcRepo, "add", ".")
	runGit(t, srcRepo, "-c", "user.name=test", "-c", "user.email=t@e", "commit", "-m", "second")

	before := store.sources[src.ID].UpdatedAt
	time.Sleep(10 * time.Millisecond)
	updated, err := m.UpdateSource(context.Background(), src.ID)
	if err != nil {
		t.Fatalf("UpdateSource: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "src", "extra.txt")); err != nil {
		t.Fatalf("pull did not fetch extra.txt: %v", err)
	}
	if !updated.UpdatedAt.After(before) {
		t.Fatalf("UpdatedAt not touched: %v vs %v", updated.UpdatedAt, before)
	}

	if err := m.RemoveSource(context.Background(), src.ID); err != nil {
		t.Fatalf("RemoveSource: %v", err)
	}
	if _, err := os.Stat(filepath.Join(skillsDir, "src")); !os.IsNotExist(err) {
		t.Fatalf("clone dir still present after remove: %v", err)
	}
	if len(store.sources) != 0 {
		t.Fatalf("source still recorded after remove")
	}
}

func TestInstallPodScopeRunsBashAndRecordsSource(t *testing.T) {
	store := newFakeStore()
	sandbox := &fakeSandbox{
		runBashResult: model.BashResult{Output: "ok", ExitCode: 0},
	}
	m := NewManager(t.TempDir(), store, sandbox)

	src, err := m.InstallFromGit(context.Background(), model.InstallSkillRequest{
		Scope:   "pod",
		PodID:   "pod1",
		RepoURL: "https://github.com/example/skills.git",
		Ref:     "main",
	}, &model.Pod{ID: "pod1"})
	if err != nil {
		t.Fatalf("InstallFromGit: %v", err)
	}
	if src.Scope != "pod" || src.PodID != "pod1" {
		t.Fatalf("src = %+v", src)
	}
	if src.LocalPath != "/workspace/skills/skills" {
		t.Fatalf("local path = %q", src.LocalPath)
	}
	if len(sandbox.runBashCalls) != 1 {
		t.Fatalf("runBash calls = %d", len(sandbox.runBashCalls))
	}
	cmd := sandbox.runBashCalls[0].Command
	if !strings.Contains(cmd, "git clone --depth 1 --branch") || !strings.Contains(cmd, "main") {
		t.Fatalf("clone command missing branch: %q", cmd)
	}
	if !strings.Contains(cmd, "/workspace/skills/skills") {
		t.Fatalf("clone command missing dest: %q", cmd)
	}
	if len(store.sources) != 1 {
		t.Fatalf("sources recorded = %d", len(store.sources))
	}
}

func TestBuiltinMCPSkillDiscoveryOverrideAndRead(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(dir, nil, nil)

	// Built-in mcp skill is present by default.
	got, err := m.ResolveForBot(context.Background(), model.Pod{ID: "p1"}, model.Bot{Name: "b1"})
	if err != nil {
		t.Fatalf("ResolveForBot: %v", err)
	}
	var mcpMeta *model.SkillMeta
	for i := range got {
		if got[i].Name == "mcp" {
			mcpMeta = &got[i]
		}
	}
	if mcpMeta == nil {
		t.Fatalf("built-in mcp skill not discovered: %+v", got)
	}
	if mcpMeta.Scope != scopeBuiltin {
		t.Errorf("mcp scope = %q, want %q", mcpMeta.Scope, scopeBuiltin)
	}
	if mcpMeta.SandboxPath != BuiltinSkillsRoot+"/mcp/SKILL.md" {
		t.Errorf("mcp sandbox path = %q", mcpMeta.SandboxPath)
	}

	// ReadBuiltinFile returns the embedded content and rejects traversal.
	body, ok := ReadBuiltinFile(mcpMeta.SandboxPath)
	if !ok || !strings.Contains(body, "ratchet-mcp") || !strings.Contains(body, "@modelcontextprotocol/server-filesystem@1.0.0") {
		t.Fatalf("ReadBuiltinFile(%q) failed or missing expected content", mcpMeta.SandboxPath)
	}
	if _, ok := ReadBuiltinFile(BuiltinSkillsRoot + "/../etc/passwd"); ok {
		t.Fatal("ReadBuiltinFile allowed path traversal")
	}

	// A global skill named "mcp" overrides the built-in one.
	writeSkill(t, dir, "mcp", "global override")
	got2, err := m.ResolveForBot(context.Background(), model.Pod{ID: "p1"}, model.Bot{Name: "b1"})
	if err != nil {
		t.Fatalf("ResolveForBot override: %v", err)
	}
	for _, s := range got2 {
		if s.Name == "mcp" && (s.Scope != scopeGlobal || s.Description != "global override") {
			t.Fatalf("global override failed: %+v", s)
		}
	}

	// DisabledSkills can disable the built-in skill.
	m2 := NewManager(t.TempDir(), nil, nil)
	got3, err := m2.ResolveForBot(context.Background(), model.Pod{ID: "p1", DisabledSkills: []string{"mcp"}}, model.Bot{Name: "b1"})
	if err != nil {
		t.Fatalf("ResolveForBot disabled: %v", err)
	}
	if len(got3) != 0 {
		t.Fatalf("expected mcp to be disabled, got %+v", got3)
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", full, err, out)
	}
	return string(out)
}

// ---- fakes ----

func newFakeStore() *fakeStore {
	return &fakeStore{
		pods:            map[string]model.Pod{},
		sources:         map[string]model.SkillSource{},
		cachedPodSkills: map[string][]model.SkillMeta{},
	}
}

type fakeStore struct {
	model.Store
	pods            map[string]model.Pod
	sources         map[string]model.SkillSource
	cachedPodSkills map[string][]model.SkillMeta
}

func (f *fakeStore) Close() error { return nil }

func (f *fakeStore) CreatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	f.pods[pod.ID] = pod
	return pod, nil
}
func (f *fakeStore) GetPod(ctx context.Context, id string) (model.Pod, error) {
	return f.pods[id], nil
}
func (f *fakeStore) GetPodBySlug(ctx context.Context, slug string) (model.Pod, error) {
	return model.Pod{}, nil
}
func (f *fakeStore) ListPods(ctx context.Context) ([]model.Pod, error) { return nil, nil }
func (f *fakeStore) UpdatePod(ctx context.Context, pod model.Pod) (model.Pod, error) {
	f.pods[pod.ID] = pod
	return pod, nil
}
func (f *fakeStore) EditPod(context.Context, string, func(model.Pod) (model.PodChange, error)) (before, after model.Pod, err error) {
	return before, after, model.ErrNotFound
}
func (f *fakeStore) SetPodSandboxImage(ctx context.Context, podID, image, setBy string) (model.Pod, error) {
	p := f.pods[podID]
	p.SandboxImage, p.SandboxImageSetBy = image, setBy
	f.pods[podID] = p
	return p, nil
}
func (f *fakeStore) DeletePod(ctx context.Context, id string) error         { return nil }
func (f *fakeStore) IsPodPrivilegedActive(podID string) bool                { return false }
func (f *fakeStore) ReorderPods(ctx context.Context, podIDs []string) error { return nil }

func (f *fakeStore) CreateBot(ctx context.Context, bot model.Bot) (model.Bot, error) { return bot, nil }
func (f *fakeStore) GetBot(ctx context.Context, id string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) GetBotByPodAndName(ctx context.Context, podID, name string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) ListBotsByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	return nil, nil
}
func (f *fakeStore) ListAllBots(ctx context.Context) ([]model.Bot, error) { return nil, nil }
func (f *fakeStore) EditBot(context.Context, string, func(model.Bot) (model.BotChange, error)) (before, after model.Bot, err error) {
	return before, after, errors.New("not used here")
}
func (f *fakeStore) UpdateBotState(ctx context.Context, botID, state string) error { return nil }
func (f *fakeStore) SetBotActiveCheckpoint(ctx context.Context, botID, checkpointID string) error {
	return nil
}
func (f *fakeStore) DeleteBot(ctx context.Context, id string) error { return nil }
func (f *fakeStore) ReorderPodBots(ctx context.Context, podID string, botIDs []string) error {
	return nil
}

func (f *fakeStore) AppendMessage(ctx context.Context, msg model.Message) (model.Message, error) {
	return msg, nil
}
func (f *fakeStore) ListMessages(ctx context.Context, botID string, beforeSeq int64, limit int) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) ListMessagesAfterSeq(ctx context.Context, botID string, afterSeq int64) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) ListMessagesRange(ctx context.Context, botID string, startSeq int64, limit int) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) SearchMessagesFTS(ctx context.Context, botID, query string, limit int) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) AppendSpeechEvent(ctx context.Context, ev model.SpeechEvent) (model.SpeechEvent, error) {
	return ev, nil
}
func (f *fakeStore) ListSpeechEvents(ctx context.Context, botID string, beforeID int64, limit int) ([]model.SpeechEvent, error) {
	return nil, nil
}

func (f *fakeStore) CreateCheckpoint(ctx context.Context, cp model.Checkpoint) (model.Checkpoint, error) {
	return cp, nil
}
func (f *fakeStore) GetCheckpoint(ctx context.Context, id string) (model.Checkpoint, error) {
	return model.Checkpoint{}, nil
}
func (f *fakeStore) ListCheckpoints(ctx context.Context, botID string) ([]model.Checkpoint, error) {
	return nil, nil
}

func (f *fakeStore) EnqueueMailbox(ctx context.Context, ev model.MailboxEvent) (model.MailboxEvent, error) {
	return ev, nil
}
func (f *fakeStore) ClaimNextMailbox(ctx context.Context, botID string) (*model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) DrainPendingMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) UpdateMailboxStatus(ctx context.Context, id, status string) error { return nil }
func (f *fakeStore) DeleteAdmittingMailboxEvent(ctx context.Context, id string) error {
	return nil
}
func (f *fakeStore) ListPausedMailbox(ctx context.Context, botID string) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) ResumePausedMailbox(ctx context.Context, botID string) (int, error) {
	return 0, nil
}
func (f *fakeStore) ListBotsWithPendingMailbox(ctx context.Context) ([]string, error) {
	return nil, nil
}
func (f *fakeStore) ListProcessingMailboxEvents(ctx context.Context) ([]model.MailboxEvent, error) {
	return nil, nil
}
func (f *fakeStore) ListProcessingMailboxEventsByPod(ctx context.Context, podID string) ([]model.MailboxEvent, error) {
	return nil, nil
}

func (f *fakeStore) CreateWebhook(ctx context.Context, wh model.Webhook) (model.Webhook, error) {
	return wh, nil
}
func (f *fakeStore) GetWebhook(ctx context.Context, id string) (model.Webhook, error) {
	return model.Webhook{}, nil
}
func (f *fakeStore) GetWebhookBySlug(ctx context.Context, slug string) (model.Webhook, error) {
	return model.Webhook{}, nil
}
func (f *fakeStore) ListWebhooksByPod(ctx context.Context, podID string) ([]model.Webhook, error) {
	return nil, nil
}
func (f *fakeStore) EditWebhook(context.Context, string, func(model.Webhook) (model.WebhookChange, error)) (before, after model.Webhook, err error) {
	return before, after, model.ErrNotFound
}
func (f *fakeStore) TouchWebhookTriggered(ctx context.Context, id string, at time.Time) error {
	return nil
}
func (f *fakeStore) DeleteWebhook(ctx context.Context, id string) error { return nil }

func (f *fakeStore) CreateSchedule(ctx context.Context, sc model.Schedule) (model.Schedule, error) {
	return sc, nil
}
func (f *fakeStore) GetSchedule(ctx context.Context, id string) (model.Schedule, error) {
	return model.Schedule{}, nil
}
func (f *fakeStore) ListSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	return nil, nil
}
func (f *fakeStore) ListDueSchedules(ctx context.Context, now time.Time) ([]model.Schedule, error) {
	return nil, nil
}
func (f *fakeStore) UpdateScheduleAfterRun(ctx context.Context, id string, nextRun time.Time, enabled bool) error {
	return nil
}
func (f *fakeStore) CancelSchedule(ctx context.Context, id, botID string) error { return nil }
func (f *fakeStore) CancelSchedulesByBot(ctx context.Context, botID string) ([]model.Schedule, error) {
	return nil, nil
}
func (f *fakeStore) CreateTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	return task, nil
}
func (f *fakeStore) RestoreTask(ctx context.Context, task model.Bot) (model.Bot, error) {
	return task, nil
}
func (f *fakeStore) ListTasksByParent(ctx context.Context, parentBotID string) ([]model.Bot, error) {
	return nil, nil
}
func (f *fakeStore) ListTasksByPod(ctx context.Context, podID string) ([]model.Bot, error) {
	return nil, nil
}
func (f *fakeStore) UpdateTaskMetadata(ctx context.Context, taskID, title string, titleManual bool, description string, descriptionManual bool) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) UpdateTaskTitle(ctx context.Context, taskID, title string, manual bool) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) PatchTaskMetadata(ctx context.Context, taskID string, title, description *string) (model.Bot, bool, error) {
	return model.Bot{}, false, nil
}
func (f *fakeStore) UpdateTaskAutoMetadata(ctx context.Context, taskID, title, description string) (model.Bot, bool, bool, error) {
	return model.Bot{}, false, false, nil
}
func (f *fakeStore) CloseTask(ctx context.Context, taskID, result string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) CompleteTask(ctx context.Context, c model.TaskCompletion) ([]model.Message, error) {
	return nil, nil
}
func (f *fakeStore) MarkTaskReportedToParent(ctx context.Context, taskID string) error {
	return nil
}
func (f *fakeStore) ReopenTask(ctx context.Context, taskID string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) SetTaskContextSnapshot(ctx context.Context, taskID, snapshot string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) SetTaskFallbackNoticedKey(ctx context.Context, taskID, key string) error {
	return nil
}
func (f *fakeStore) SetTaskHoldsParentContext(ctx context.Context, taskID string) error {
	return nil
}
func (f *fakeStore) RecordTaskChain(ctx context.Context, chainID, taskID, podID string) error {
	return nil
}
func (f *fakeStore) LookupTaskByChain(ctx context.Context, chainID string) (model.Bot, error) {
	return model.Bot{}, nil
}
func (f *fakeStore) ListTaskChainsByPod(ctx context.Context, podID string) ([]model.TaskChain, error) {
	return nil, nil
}
func (f *fakeStore) SearchBotHistory(ctx context.Context, botID string, startSeq, endSeq int64, limit int, query string) ([]model.Message, error) {
	return nil, nil
}

func (f *fakeStore) CreateSkillSource(ctx context.Context, src model.SkillSource) (model.SkillSource, error) {
	f.sources[src.ID] = src
	return src, nil
}
func (f *fakeStore) GetSkillSource(ctx context.Context, id string) (model.SkillSource, error) {
	if s, ok := f.sources[id]; ok {
		return s, nil
	}
	return model.SkillSource{}, os.ErrNotExist
}
func (f *fakeStore) ListSkillSources(ctx context.Context, scope, podID string) ([]model.SkillSource, error) {
	return nil, nil
}
func (f *fakeStore) TouchSkillSource(ctx context.Context, id string, at time.Time) error {
	if s, ok := f.sources[id]; ok {
		s.UpdatedAt = at
		f.sources[id] = s
	}
	return nil
}
func (f *fakeStore) DeleteSkillSource(ctx context.Context, id string) error {
	delete(f.sources, id)
	return nil
}
func (f *fakeStore) SaveCachedMemory(ctx context.Context, botID, content string) error { return nil }
func (f *fakeStore) GetCachedMemory(ctx context.Context, botID string) (string, error) {
	return "", nil
}
func (f *fakeStore) SaveCachedPodSkills(ctx context.Context, podID, botName string, skills []model.SkillMeta) error {
	f.cachedPodSkills[podID+"|"+botName] = skills
	return nil
}
func (f *fakeStore) GetCachedPodSkills(ctx context.Context, podID, botName string) ([]model.SkillMeta, error) {
	return f.cachedPodSkills[podID+"|"+botName], nil
}
func (f *fakeStore) DeleteVaultConfigIfOrphan(ctx context.Context, user string) (bool, error) {
	return false, nil
}
func (f *fakeStore) RotateVaultRecoveryKey(ctx context.Context, user, vaultPubB64, recoverySaltB64, recoveryWrappedKey string, rotatedAt time.Time) error {
	return nil
}
func (f *fakeStore) DeleteWebAuthnCredentialGuarded(ctx context.Context, id, user string, keepLastLogin bool, vaultPubB64 string) (bool, error) {
	return false, nil
}
func (f *fakeStore) CreateVaultWithCredential(ctx context.Context, cfg model.VaultConfig, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (f *fakeStore) CreateVaultForCredential(ctx context.Context, cfg model.VaultConfig, id, wrappedKey, prfSaltB64 string) error {
	return nil
}
func (f *fakeStore) GetVaultConfig(ctx context.Context, user string) (*model.VaultConfig, error) {
	return nil, nil
}
func (f *fakeStore) CreateWebAuthnCredential(ctx context.Context, cred model.WebAuthnCredential) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (f *fakeStore) ListWebAuthnCredentials(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	return nil, nil
}
func (f *fakeStore) GetWebAuthnCredentialByCredID(ctx context.Context, credIDB64 string) (model.WebAuthnCredential, error) {
	return model.WebAuthnCredential{}, os.ErrNotExist
}
func (f *fakeStore) UpdateWebAuthnCredentialUsage(ctx context.Context, id string, signCount uint32, usedAt time.Time) error {
	return nil
}
func (f *fakeStore) UpdateWebAuthnCredentialSlot(ctx context.Context, id, wrappedKey, userVerification string) error {
	return nil
}
func (f *fakeStore) CreateWebAuthnCredentialInVault(ctx context.Context, cred model.WebAuthnCredential, vaultPubB64 string) (model.WebAuthnCredential, error) {
	return cred, nil
}
func (f *fakeStore) EnableWebAuthnCredentialVault(ctx context.Context, id, user, wrappedKey, prfSaltB64, vaultPubB64 string) error {
	return nil
}
func (f *fakeStore) DeleteWebAuthnCredential(ctx context.Context, id, user string) error {
	return nil
}
func (f *fakeStore) MigrateEncryptedPod(ctx context.Context, podID string) error { return nil }

// --- FIDO2 login session / bootstrap stubs (unused by these tests) ---------

func (f *fakeStore) CreateAuthSession(ctx context.Context, s model.AuthSession) (model.AuthSession, error) {
	return s, nil
}
func (f *fakeStore) GetAuthSessionByTokenHash(ctx context.Context, tokenHash string) (model.AuthSession, error) {
	return model.AuthSession{}, nil
}
func (f *fakeStore) TouchAuthSession(ctx context.Context, id string, at time.Time) error { return nil }
func (f *fakeStore) ListAuthSessions(ctx context.Context, user string) ([]model.AuthSession, error) {
	return nil, nil
}
func (f *fakeStore) DeleteAuthSession(ctx context.Context, id, user string) error { return nil }
func (f *fakeStore) DeleteAllAuthSessions(ctx context.Context, user string) error { return nil }
func (f *fakeStore) DeleteOtherAuthSessions(ctx context.Context, user, currentID string) error {
	return nil
}
func (f *fakeStore) PruneExpiredAuthSessions(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) CreateBootstrapToken(ctx context.Context, t model.AuthBootstrapToken) (model.AuthBootstrapToken, error) {
	return t, nil
}
func (f *fakeStore) GetBootstrapTokenByHash(ctx context.Context, tokenHash string) (model.AuthBootstrapToken, error) {
	return model.AuthBootstrapToken{}, nil
}
func (f *fakeStore) ReleaseBootstrapToken(ctx context.Context, tokenHash string, consumedAt time.Time) error {
	return nil
}

func (f *fakeStore) ConsumeBootstrapToken(ctx context.Context, tokenHash string, now time.Time) (model.AuthBootstrapToken, error) {
	return model.AuthBootstrapToken{}, nil
}
func (f *fakeStore) ListLoginCredentials(ctx context.Context) ([]model.WebAuthnCredential, error) {
	return nil, nil
}
func (f *fakeStore) CountLoginCredentials(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) GetLoginOwnerUser(ctx context.Context) (string, error)  { return "", nil }
func (f *fakeStore) SetWebAuthnCredentialCanLogin(ctx context.Context, credID string, canLogin bool) error {
	return nil
}
func (f *fakeStore) CreateUser(ctx context.Context, u model.User) (model.User, error) { return u, nil }
func (f *fakeStore) GetUser(ctx context.Context, id string) (model.User, error) {
	return model.User{}, errors.New("not found")
}
func (f *fakeStore) GetUserByUsername(ctx context.Context, username string) (model.User, error) {
	return model.User{}, errors.New("not found")
}
func (f *fakeStore) EnsureUser(ctx context.Context, id, username, role string) (model.User, error) {
	return model.User{ID: id, Username: username, Role: role}, nil
}
func (f *fakeStore) ListUsers(ctx context.Context) ([]model.User, error) { return nil, nil }
func (f *fakeStore) EditUser(context.Context, string, func(model.User, int) (model.UserChange, error)) (before, after model.User, err error) {
	return before, after, nil
}
func (f *fakeStore) CountUsers(ctx context.Context) (int, error)        { return 0, nil }
func (f *fakeStore) CountActiveAdmins(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) SetPodMember(ctx context.Context, podID, userID string, role model.PodRole) error {
	return nil
}
func (f *fakeStore) RemovePodMember(ctx context.Context, podID, userID string) error { return nil }
func (f *fakeStore) GetPodMemberRole(ctx context.Context, podID, userID string) (model.PodRole, error) {
	return model.PodRoleOwner, nil
}
func (f *fakeStore) ListPodMembers(ctx context.Context, podID string) ([]model.PodMember, error) {
	return nil, nil
}
func (f *fakeStore) CheckPodAccess(ctx context.Context, userID, podID string, minRole model.PodRole) (bool, error) {
	return true, nil
}
func (f *fakeStore) GetPodBySlugForUser(ctx context.Context, userID, slug string) (model.Pod, error) {
	return model.Pod{}, errors.New("not found")
}
func (f *fakeStore) GetPodBySlugOrIDForUser(ctx context.Context, userID, ref string) (model.Pod, error) {
	return model.Pod{}, errors.New("not found")
}
func (f *fakeStore) ListPodsForUser(ctx context.Context, userID string) ([]model.Pod, error) {
	return nil, nil
}
func (f *fakeStore) CountPodsByOwner(ctx context.Context, ownerUserID string) (int, error) {
	return 0, nil
}
func (f *fakeStore) ReorderPodsForUser(ctx context.Context, userID string, podIDs []string) error {
	return nil
}
func (f *fakeStore) ListPendingBootstrapTokens(ctx context.Context, now time.Time) ([]model.AuthBootstrapToken, error) {
	return nil, nil
}
func (f *fakeStore) DeleteBootstrapToken(ctx context.Context, id string) error { return nil }
func (f *fakeStore) ListLoginCredentialsForUser(ctx context.Context, user string) ([]model.WebAuthnCredential, error) {
	return nil, nil
}

func (f *fakeStore) GetUserSettings(ctx context.Context, user string) (*model.UserSettings, error) {
	return nil, nil
}
func (f *fakeStore) EditUserSettings(context.Context, string, func(model.UserSettings) (model.UserSettingsChange, error)) (before, after model.UserSettings, err error) {
	return before, after, nil
}
func (f *fakeStore) ResolveImageGenSettings(ctx context.Context, preferredUser string) (*model.UserSettings, error) {
	return nil, nil
}
func (f *fakeStore) CreatePushPairCode(ctx context.Context, code model.PushPairCode) (model.PushPairCode, error) {
	return code, nil
}
func (f *fakeStore) ConsumePushPairCode(ctx context.Context, codeHash string) (model.PushPairCode, error) {
	return model.PushPairCode{}, nil
}
func (f *fakeStore) PruneExpiredPushPairCodes(ctx context.Context) (int, error) { return 0, nil }
func (f *fakeStore) CreatePushDevice(ctx context.Context, dev model.PushDevice) (model.PushDevice, error) {
	return dev, nil
}
func (f *fakeStore) GetPushDevice(ctx context.Context, id string) (model.PushDevice, error) {
	return model.PushDevice{}, nil
}
func (f *fakeStore) ListPushDevicesByUser(ctx context.Context, user string) ([]model.PushDevice, error) {
	return nil, nil
}
func (f *fakeStore) ListActivePushDevices(ctx context.Context) ([]model.PushDevice, error) {
	return nil, nil
}
func (f *fakeStore) EditPushDevice(context.Context, string, func(model.PushDevice) (model.PushDeviceChange, error)) (before, after model.PushDevice, err error) {
	return before, after, model.ErrNotFound
}
func (f *fakeStore) MarkPushDeviceResult(ctx context.Context, id, status, lastError string, sentAt *time.Time) error {
	return nil
}
func (f *fakeStore) UpdatePushDeviceLatestEvent(ctx context.Context, id, lastEventID string, lastEventAt time.Time, lastPayloadJSON string) error {
	return nil
}
func (f *fakeStore) DeletePushDevice(ctx context.Context, id string) error { return nil }

func (f *fakeStore) GetPodBySlugOrID(ctx context.Context, ref string) (model.Pod, error) {
	return model.Pod{}, nil
}

func (f *fakeStore) CreateSSHPairCode(ctx context.Context, code model.SSHPairCode) (model.SSHPairCode, error) {
	return model.SSHPairCode{}, nil
}

func (f *fakeStore) ConsumeSSHPairCode(ctx context.Context, codeHash string, now time.Time) (model.SSHPairCode, error) {
	return model.SSHPairCode{}, nil
}

func (f *fakeStore) CreateSSHClient(ctx context.Context, client model.SSHClient) (model.SSHClient, error) {
	return client, nil
}

func (f *fakeStore) GetSSHClient(ctx context.Context, id string) (model.SSHClient, error) {
	return model.SSHClient{}, nil
}

func (f *fakeStore) ListSSHClientsByUser(ctx context.Context, userID string) ([]model.SSHClient, error) {
	return nil, nil
}

func (f *fakeStore) TouchSSHClient(ctx context.Context, id string, at time.Time) error { return nil }

func (f *fakeStore) DeleteSSHClient(ctx context.Context, id string) error { return nil }

func (f *fakeStore) CreateSSHAuthorizedKey(ctx context.Context, key model.SSHAuthorizedKey) (model.SSHAuthorizedKey, error) {
	return key, nil
}

func (f *fakeStore) GetSSHAuthorizedKey(ctx context.Context, id string) (model.SSHAuthorizedKey, error) {
	return model.SSHAuthorizedKey{}, nil
}

func (f *fakeStore) GetSSHAuthorizedKeyByFingerprint(ctx context.Context, userID, fingerprint string) (model.SSHAuthorizedKey, error) {
	return model.SSHAuthorizedKey{}, nil
}

func (f *fakeStore) ListSSHAuthorizedKeys(ctx context.Context, userID string) ([]model.SSHAuthorizedKey, error) {
	return nil, nil
}

func (f *fakeStore) DeleteSSHAuthorizedKey(ctx context.Context, id string) error { return nil }

type fakeSandbox struct {
	listActive    bool
	listEntries   []model.SkillFileEntry
	listErr       error
	listCalled    bool
	runBashCalls  []model.BashRequest
	runBashResult model.BashResult
}

func (s *fakeSandbox) ListPodSkillFilesIfActive(ctx context.Context, pod model.Pod, botName string) ([]model.SkillFileEntry, bool, error) {
	s.listCalled = true
	return s.listEntries, s.listActive, s.listErr
}

func (s *fakeSandbox) RunBash(ctx context.Context, req model.BashRequest) (model.BashResult, error) {
	s.runBashCalls = append(s.runBashCalls, req)
	return s.runBashResult, nil
}

func (s *fakeSandbox) EnsurePodResources(ctx context.Context, pod model.Pod) error { return nil }
func (s *fakeSandbox) ManageProcess(ctx context.Context, pod model.Pod, action, procID string, tailLines int) (string, error) {
	return "", nil
}
func (s *fakeSandbox) ReadFile(ctx context.Context, pod model.Pod, path string, startLine, endLine int) (string, error) {
	return "", nil
}
func (s *fakeSandbox) ReadFileBytes(ctx context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	return nil, nil
}
func (s *fakeSandbox) ListWorkspaceDir(ctx context.Context, pod model.Pod, dirPath string) ([]model.WorkspaceEntry, error) {
	return []model.WorkspaceEntry{}, nil
}
func (s *fakeSandbox) StatWorkspaceFile(ctx context.Context, pod model.Pod, path string) (model.WorkspaceFileStat, error) {
	return model.WorkspaceFileStat{}, nil
}
func (s *fakeSandbox) OpenWorkspaceFileRange(ctx context.Context, pod model.Pod, path string, offset, length int64) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("")), nil
}
func (s *fakeSandbox) ReadWorkspaceFile(ctx context.Context, pod model.Pod, path string, maxBytes int) (model.WorkspaceFilePreview, error) {
	return model.WorkspaceFilePreview{}, nil
}
func (s *fakeSandbox) WriteFileBytesIfActive(ctx context.Context, pod model.Pod, path string, data []byte) (bool, error) {
	return false, nil
}
func (s *fakeSandbox) WriteFile(ctx context.Context, pod model.Pod, path, content string) error {
	return nil
}
func (s *fakeSandbox) EditFile(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	return nil
}
func (s *fakeSandbox) WriteFileExact(ctx context.Context, pod model.Pod, path, content string) error {
	return nil
}
func (s *fakeSandbox) EditFileExact(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	return nil
}
func (s *fakeSandbox) ReadRawFileIfActive(ctx context.Context, pod model.Pod, path string) (string, bool, error) {
	return "", false, nil
}
func (s *fakeSandbox) PodStatus(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{}, nil
}
func (s *fakeSandbox) PodTop(ctx context.Context, pod model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{}, nil
}
func (s *fakeSandbox) ListPodBinaries(ctx context.Context, pod model.Pod, wake bool) (model.PodBinariesResponse, error) {
	return model.PodBinariesResponse{
		PodID:     pod.ID,
		PathDirs:  []model.PodPathDir{},
		MiseTools: []model.PodMiseTool{},
		Binaries:  []model.PodBinary{},
	}, nil
}
func (s *fakeSandbox) ApplyPodLimits(ctx context.Context, pod model.Pod) error { return nil }
func (s *fakeSandbox) ChangePodLimits(ctx context.Context, pod model.Pod, save func(ctx context.Context) (model.Pod, error)) (model.Pod, error) {
	return save(ctx)
}
func (s *fakeSandbox) ApplyPodFirewall(ctx context.Context, pod model.Pod) (bool, bool, error) {
	return false, false, nil
}
func (s *fakeSandbox) PodFirewallTakenBack(context.Context, model.Pod, *model.PodEgressPolicy) (bool, error) {
	return false, nil
}
func (s *fakeSandbox) KillPodPID(ctx context.Context, pod model.Pod, pid int, signal string) error {
	return nil
}
func (s *fakeSandbox) ResetPodVM(ctx context.Context, pod model.Pod) error { return nil }
func (s *fakeSandbox) RemovePodResources(ctx context.Context, pod model.Pod, removeVolume bool) error {
	return nil
}
func (s *fakeSandbox) RenameBotWorkspace(ctx context.Context, pod model.Pod, oldName, newName string) error {
	return nil
}
func (s *fakeSandbox) ExportWorkspace7z(ctx context.Context, pod model.Pod, _ []byte, dst io.Writer) error {
	return nil
}
func (s *fakeSandbox) ImportWorkspace7z(ctx context.Context, pod model.Pod, src io.Reader, _ func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	return nil
}
func (s *fakeSandbox) WriteWorkspaceFile(ctx context.Context, pod model.Pod, path string, src io.Reader) (int64, error) {
	if src == nil {
		return 0, nil
	}
	b, err := io.ReadAll(src)
	if err != nil {
		return 0, err
	}
	return int64(len(b)), nil
}
func (s *fakeSandbox) DeleteWorkspacePaths(ctx context.Context, pod model.Pod, paths []string) ([]string, error) {
	return paths, nil
}
func (s *fakeSandbox) RenameWorkspacePath(ctx context.Context, pod model.Pod, srcPath, newName string) (string, error) {
	return filepath.Join(filepath.Dir(srcPath), newName), nil
}
func (s *fakeSandbox) MoveWorkspacePaths(ctx context.Context, pod model.Pod, paths []string, destDir string) ([]model.WorkspaceMovedItem, error) {
	return nil, nil
}
func (s *fakeSandbox) BeginTurn(podID string)                           {}
func (s *fakeSandbox) EndTurn(podID string)                             {}
func (s *fakeSandbox) SetExitCallback(fn func(model.ProcessExitNotice)) {}
func (s *fakeSandbox) SetVMStatusCallback(fn func(model.PodVMStatus))   {}
func (s *fakeSandbox) StartReaper(ctx context.Context)                  {}
