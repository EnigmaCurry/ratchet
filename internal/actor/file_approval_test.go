package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/bashgate"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

const sshConfig = "/workspace/home/.ssh/config"

// oldBashHash was computed before there were approvals of file writes.
const oldBashHash = "40bc9e40f3a377926d3b84463594800f8237ad141c284133d03a97ab035e9342"

type fileGate struct {
	*sqliteActorHarness
	pod model.Pod
	bot model.Bot
}

func newFileGate(t *testing.T, pod model.Pod, botEnv map[string]string) *fileGate {
	t.Helper()
	h := newSQLiteActorHarness(t, "")
	pod.ID, pod.OwnerUserID, pod.Slug = "p-file", "u1", "pfile"
	if pod.Encrypted {
		h.kr.unlock(pod.ID, bytes.Repeat([]byte{7}, 32))
	}
	saved, err := h.st.CreatePod(context.Background(), pod)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := h.st.CreateBot(context.Background(), model.Bot{ID: "b-file", PodID: saved.ID, Name: "dev", Model: "m-file", Env: botEnv})
	if err != nil {
		t.Fatal(err)
	}
	return &fileGate{h, saved, bot}
}

func rulesPolicy(rules ...model.BashApprovalRule) *model.PodBashApprovalPolicy {
	return &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}
}

// say sends a message, to which the bot answers with these calls, and waits for state.
func (g *fileGate) say(t *testing.T, state string, calls ...model.ToolCall) {
	t.Helper()
	g.llm.mu.Lock()
	at := g.llm.callCount
	var steps []model.ChatResponse
	for _, c := range calls {
		steps = append(steps, model.ChatResponse{ToolCalls: []model.ToolCall{c}})
	}
	g.llm.byModel["m-file"] = append(steps, model.ChatResponse{Content: "done"})
	g.llm.mu.Unlock()
	if _, err := g.engine.SendUserMessage(context.Background(), g.bot.ID, "alice", "go"); err != nil {
		t.Fatal(err)
	}
	g.settle(t, state, at)
}

func (g *fileGate) settle(t *testing.T, state string, calls int) {
	t.Helper()
	waitFor(t, func() bool {
		b, _ := g.st.GetBot(context.Background(), g.bot.ID)
		g.engine.mu.Lock()
		running := g.engine.running[g.bot.ID]
		g.engine.mu.Unlock()
		g.llm.mu.Lock()
		defer g.llm.mu.Unlock()
		return b.State == state && !running && g.llm.callCount > calls
	}, "bot is "+state)
}

func (g *fileGate) file(path string) (string, bool) {
	g.sandbox.mu.Lock()
	defer g.sandbox.mu.Unlock()
	s, ok := g.sandbox.writtenFiles[path]
	return s, ok
}

func (g *fileGate) put(path, content string) {
	g.sandbox.mu.Lock()
	defer g.sandbox.mu.Unlock()
	g.sandbox.writtenFiles[path] = content
}

func (g *fileGate) pending(t *testing.T) []model.BashApproval {
	t.Helper()
	list, err := g.st.ListPendingBashApprovalsByBot(context.Background(), g.bot.ID)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func (g *fileGate) one(t *testing.T) model.BashApproval {
	t.Helper()
	list := g.pending(t)
	if len(list) != 1 {
		t.Fatalf("%d cards, want 1", len(list))
	}
	return list[0]
}

func (g *fileGate) resolve(t *testing.T, req model.BashApprovalActionRequest) model.BashApprovalActionResponse {
	t.Helper()
	apr := g.one(t)
	req.CommandSHA256 = apr.CommandSHA256
	g.llm.mu.Lock()
	at := g.llm.callCount
	g.llm.mu.Unlock()
	resp, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "alice", req, true)
	if err != nil {
		t.Fatal(err)
	}
	g.settle(t, model.BotStateSleeping, at)
	return resp
}

// told is every message of the bot's timeline.
func (g *fileGate) told(t *testing.T) string {
	t.Helper()
	msgs, err := g.st.ListMessagesAfterSeq(context.Background(), g.bot.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.EventType + ": " + m.Content + "\n")
	}
	return b.String()
}

func writeCall(path, content string, appended bool) model.ToolCall {
	return toolCallJSON("w", "write_file", map[string]any{"path": path, "content": content, "append": appended})
}

func editCall(path, target, replacement string) model.ToolCall {
	return toolCallJSON("e", "edit_file", map[string]any{"path": path, "target": target, "replacement": replacement})
}

// TestFileApprovalApprove: the card shows the change, nothing is written before the
// answer, and then exactly what was shown is.
func TestFileApprovalApprove(t *testing.T) {
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateSleeping, writeCall("/workspace/main.go", "package main", false))
	if s, _ := g.file("/workspace/main.go"); s != "package main" || len(g.pending(t)) != 0 {
		t.Fatalf("an ordinary file: %q", s)
	}

	g.say(t, model.BotStateWaitingInput, writeCall("/workspace/x/../home/.ssh/config", "Host a\n", false))
	if _, ok := g.file("/workspace/x/../home/.ssh/config"); ok {
		t.Fatal("written before the answer")
	}
	p := g.one(t).ToPrompt()
	if p.Tool != "write_file" || p.FilePath != sshConfig || p.Command != "write_file "+sshConfig || p.FileAppend || len(p.FileTexts) != 1 || p.FileTexts[0] != (model.BashApprovalFileText{Kind: "content", Text: "Host a\n", Chars: 7, Lines: 1}) || !p.CanAlwaysAllow || p.Opaque || !strings.Contains(p.Reason, "Writes to") {
		t.Fatalf("the card: %+v", p)
	}
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if s, _ := g.file("/workspace/x/../home/.ssh/config"); s != "Host a\n" {
		t.Fatalf("after the approval: %q", s)
	}
	if told := g.told(t); !strings.Contains(told, "Approved file write (") || !strings.Contains(told, "Wrote 7 bytes") {
		t.Errorf("the bot is told: %s", told)
	}

	// Append adds to what is there when it runs.
	g.put(sshConfig, "Host a\n")
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host b\n", true))
	if p := g.one(t).ToPrompt(); !p.FileAppend || p.FileTexts[0].Text != "Host b\n" {
		t.Fatalf("the card: %+v", p)
	}
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if s, _ := g.file(sshConfig); s != "Host a\nHost b\n" {
		t.Fatalf("after append: %q", s)
	}

	g.say(t, model.BotStateWaitingInput, editCall(sshConfig, "Host b", "Host c"))
	if p := g.one(t).ToPrompt(); p.Tool != "edit_file" || len(p.FileTexts) != 2 || p.FileTexts[0].Text != "Host b" || p.FileTexts[1].Text != "Host c" || p.FileTexts[0].Kind != "old" || p.FileTexts[1].Kind != "new" {
		t.Fatalf("the card: %+v", p)
	}
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if s, _ := g.file(sshConfig); s != "Host a\nHost c\n" {
		t.Fatalf("after the edit: %q", s)
	}

	// The file changed in between: the edit fails and nothing else is replaced.
	g.say(t, model.BotStateWaitingInput, editCall(sshConfig, "Host c", "Host d"))
	g.put(sshConfig, "Host z\n")
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if s, _ := g.file(sshConfig); s != "Host z\n" || !strings.Contains(g.told(t), "target not found") {
		t.Fatalf("after a change in between: %q", s)
	}
}

func TestFileApprovalDenyAndExpire(t *testing.T) {
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host a\n", false))
	g.resolve(t, model.BashApprovalActionRequest{Decision: "deny", Reason: "not this"})
	if _, ok := g.file(sshConfig); ok || !strings.Contains(g.told(t), "File write approval (") || !strings.Contains(g.told(t), "not this") {
		t.Fatalf("denied, written %v: %s", ok, g.told(t))
	}

	g.say(t, model.BotStateWaitingInput, editCall("/workspace/.git/config", "a", "b"))
	id := g.one(t).ID
	g.advance(25 * time.Hour)
	g.llm.mu.Lock()
	at := g.llm.callCount
	g.llm.mu.Unlock()
	if n := g.engine.SweepExpiredApprovals(context.Background()); n != 1 {
		t.Fatalf("%d expired", n)
	}
	g.settle(t, model.BotStateSleeping, at)
	if len(g.sandbox.edited) != 0 || !strings.Contains(g.told(t), "the file write did NOT run") {
		t.Fatalf("expired: %s", g.told(t))
	}
	if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, id, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); err == nil {
		t.Error("an expired card can be approved")
	}
}

// TestFileApprovalAlwaysAllow: the rule is for this tool and this file, whatever is written.
func TestFileApprovalAlwaysAllow(t *testing.T) {
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy(model.BashApprovalRule{Action: "allow", Pattern: "*"})}, nil)
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host a\n", false))
	apr := g.one(t)
	for _, pattern := range []string{"write_file *", "write_file /workspace/home/.ssh/*", "*", "edit_file " + sshConfig} {
		if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "alice", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true, AlwaysAllowPattern: pattern}, true); !errors.Is(err, ErrBashApprovalPolicyInvalid) {
			t.Fatalf("%s: %v", pattern, err)
		}
	}
	if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "bob", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true}, false); !errors.Is(err, ErrBashApprovalOwnerRequired) {
		t.Fatalf("not the owner: %v", err)
	}
	resp := g.resolve(t, model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true})
	if resp.Policy == nil || len(resp.Policy.Rules) != 2 || resp.AlwaysAllowPattern != "write_file "+sshConfig {
		t.Fatalf("the rule: %+v", resp)
	}
	g.say(t, model.BotStateSleeping, writeCall(sshConfig, "Host b\n", false))
	if s, _ := g.file(sshConfig); s != "Host b\n" {
		t.Fatalf("with the rule: %q", s)
	}
	g.say(t, model.BotStateWaitingInput, editCall(sshConfig, "Host b", "Host c"))
	g.resolve(t, model.BashApprovalActionRequest{Decision: "deny"})
	g.say(t, model.BotStateWaitingInput, writeCall("/workspace/.git/config", "x", false))
	g.resolve(t, model.BashApprovalActionRequest{Decision: "deny"})
}

// TestAlwaysAllowEventHasTheQuotaCaps: as after a save of the Pod. A sandbox that does not
// answer holds the approval up for a moment only.
func TestAlwaysAllowEventHasTheQuotaCaps(t *testing.T) {
	defer func(d time.Duration) { PodStatusTimeout = d }(PodStatusTimeout)
	for _, answers := range []bool{true, false} {
		g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
		g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host a\n", false))
		hung, want := make(chan struct{}), 0.0
		if answers {
			want, PodStatusTimeout = 1.5, time.Minute
		} else {
			PodStatusTimeout = 20 * time.Millisecond
		}
		g.sandbox.podStatus = func() model.PodVMStatus {
			if !answers {
				<-hung
			}
			return model.PodVMStatus{QuotaCPUCap: 1.5, QuotaMemoryCapMB: 512}
		}
		events, stop := g.hub.Subscribe()
		g.resolve(t, model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true})
		close(hung)
		seen := false
		for len(events) > 0 {
			if pod, ok := (<-events).Payload.(model.Pod); ok {
				seen = true
				if pod.QuotaCPUCap != want || (pod.QuotaMemoryCapMB == 512) != answers || len(pod.BashApprovalPolicy.Rules) != 1 {
					t.Errorf("the sandbox answers %v: %v CPUs, %d MiB, %+v", answers, pod.QuotaCPUCap, pod.QuotaMemoryCapMB, pod.BashApprovalPolicy)
				}
			}
		}
		stop()
		if !seen {
			t.Errorf("the sandbox answers %v: no event with the Pod", answers)
		}
	}
}

// TestAlwaysAllowEventIsNoOlder: what someone else saves while the sandbox is asked for the
// quota caps is in the event too, which comes after theirs.
func TestAlwaysAllowEventIsNoOlder(t *testing.T) {
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host a\n", false))
	events, stop := g.hub.Subscribe()
	defer stop()
	theirs := "Theirs"
	g.sandbox.podStatus = func() model.PodVMStatus {
		if _, _, err := g.st.EditPod(context.Background(), g.pod.ID, func(model.Pod) (model.PodChange, error) {
			return model.PodChange{DisplayName: &theirs}, nil
		}); err != nil {
			t.Error(err)
		}
		return model.PodVMStatus{QuotaCPUCap: 1.5}
	}
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true})
	for len(events) > 0 {
		if pod, ok := (<-events).Payload.(model.Pod); ok {
			if pod.DisplayName != theirs || pod.QuotaCPUCap != 1.5 || len(pod.BashApprovalPolicy.Rules) != 1 {
				t.Errorf("%q, %v CPUs, %+v", pod.DisplayName, pod.QuotaCPUCap, pod.BashApprovalPolicy)
			}
			return
		}
	}
	t.Error("no event with the Pod")
}

// TestFileApprovalModes: off asks for nothing, and all for control files whatever the rules are.
func TestFileApprovalModes(t *testing.T) {
	g := newFileGate(t, model.Pod{BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeOff}}, map[string]string{"GIT_SSH_COMMAND": "ssh -F $X"})
	g.say(t, model.BotStateSleeping, writeCall(sshConfig, "Host a\n", false), editCall(sshConfig, "a", "b"))
	if s, _ := g.file(sshConfig); s != "Host b\n" {
		t.Errorf("mode off: %q", s)
	}

	g = newFileGate(t, model.Pod{BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll, Rules: []model.BashApprovalRule{{Action: "allow", Pattern: "write_file " + sshConfig}}}}, nil)
	g.say(t, model.BotStateSleeping, writeCall("/workspace/main.go", "a", false), editCall("/workspace/main.go", "a", "b"))
	if s, _ := g.file("/workspace/main.go"); s != "b" {
		t.Errorf("an ordinary file in mode all: %q", s)
	}
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host a\n", false))
	apr := g.one(t)
	if apr.Payload.Mode != "all" || apr.Payload.CanAlwaysAllow {
		t.Errorf("the card: %+v", apr.Payload)
	}
	if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "alice", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true, AlwaysAllowPattern: "write_file " + sshConfig}, true); !errors.Is(err, ErrBashApprovalPolicyInvalid) {
		t.Errorf("always allow: %v", err)
	}
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if s, _ := g.file(sshConfig); s != "Host a\n" {
		t.Errorf("approved in mode all: %q", s)
	}
}

// TestImageToolsRefuseControlFiles: a tool that saves an image takes no name for which
// write_file would ask, whatever the rules are, and an ordinary one as before.
func TestImageToolsRefuseControlFiles(t *testing.T) {
	const refused = "an image is not saved there"
	try := func(mode string, env map[string]string, path string) map[string]error {
		g := newFileGate(t, model.Pod{BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: mode, Rules: []model.BashApprovalRule{{Action: "allow", Pattern: "write_file /workspace/.git/hooks/x.png"}}}}, env)
		errs := map[string]error{}
		for tool, args := range map[string]map[string]any{
			"generate_image":    {"prompt": "a cat", "output_path": path},
			"shader_screenshot": {"path": "a.frag", "output_path": path},
			"shader_filmstrip":  {"path": "a.frag", "output_path": path},
			"show_preview":      {"port": float64(3000), "screenshot": path},
		} {
			g.engine.deps.Cfg.ImageBaseURL = "http://img.invalid/v1"
			g.engine.deps.ImageGen = &fakeImageGen{result: model.ImageGenResult{Data: []byte("PNG"), MIME: "image/png"}}
			tc := &toolCtx{ctx: context.Background(), pod: g.pod, bot: g.bot}
			_, err := g.engine.dispatchTool(tc, tool, args)
			errs[tool] = err
			if _, ok := g.file(path); ok && err != nil && strings.Contains(err.Error(), refused) {
				t.Errorf("%s: %s was written", tool, path)
			}
		}
		return errs
	}
	flagged := map[string]string{"GIT_SSH_COMMAND": "ssh -F $X"}
	for _, c := range []struct {
		mode string
		env  map[string]string
		path string
		want bool
	}{
		{"rules", nil, "/workspace/.git/hooks/x.png", true}, {"all", nil, "/workspace/.git/hooks/x.png", true}, {"rules", nil, "/workspace/home/.ssh/x.png", true}, {"rules", nil, "/workspace/etc/x.png", true},
		{"off", nil, "/workspace/.git/hooks/x.png", false}, {"rules", nil, "/workspace/images/x.png", false}, {"all", nil, "/workspace/images/x.png", false}, {"rules", flagged, "/workspace/images/x.png", true}, {"all", flagged, "/workspace/images/x.png", true}, {"off", flagged, "/workspace/images/x.png", false},
	} {
		for tool, err := range try(c.mode, c.env, c.path) {
			if got := err != nil && strings.Contains(err.Error(), refused); got != c.want {
				t.Errorf("%s to %s in mode %s: %v", tool, c.path, c.mode, err)
			}
		}
	}
	for _, path := range []string{"/workspace/.git/config", "/workspace/.git/hooks/pre-commit", sshConfig, "/workspace/home/.bashrc"} {
		if err := try("all", nil, path)["generate_image"]; err == nil || !strings.Contains(err.Error(), refused) {
			t.Errorf("generate_image to %s: %v", path, err)
		}
	}
}

// TestFileApprovalFlaggedValue: while the bot's GIT_SSH_COMMAND names a file that cannot
// be told every write asks, and there is no rule for it.
func TestFileApprovalFlaggedValue(t *testing.T) {
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, map[string]string{"GIT_SSH_COMMAND": "ssh -F $X"})
	for _, call := range []model.ToolCall{writeCall("/workspace/main.go", "x", false), writeCall(sshConfig, "x", false), editCall("/workspace/main.go", "a", "b")} {
		g.say(t, model.BotStateWaitingInput, call)
		apr := g.one(t)
		if p := apr.Payload; !p.Opaque || p.CanAlwaysAllow || p.SuggestedAllowPattern != "" {
			t.Fatalf("the card: %+v", p)
		}
		if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "alice", model.BashApprovalActionRequest{Decision: "approve", AlwaysAllow: true, AlwaysAllowPattern: bashgate.FileWriteCommand(apr.Payload.Tool, apr.Payload.FilePath)}, true); !errors.Is(err, ErrBashApprovalPolicyInvalid) {
			t.Fatalf("always allow: %v", err)
		}
		g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	}
	if s, _ := g.file("/workspace/main.go"); s != "x" {
		t.Fatalf("approved: %q", s)
	}
}

// TestFileApprovalLockedPod: what the card holds is sealed, it survives a lock, and it
// cannot be answered meanwhile.
func TestFileApprovalLockedPod(t *testing.T) {
	var g *fileGate
	for _, sealed := range []bool{false, true} {
		g = newFileGate(t, model.Pod{Encrypted: sealed, BashApprovalPolicy: rulesPolicy()}, nil)
		g.say(t, model.BotStateWaitingInput, editCall(sshConfig, "OLD-CANARY-1", "NEW-CANARY-2"))
		var raw []byte
		files, _ := filepath.Glob(g.dbPath + "*")
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, b...)
		}
		for _, secret := range []string{"OLD-CANARY-1", "NEW-CANARY-2", ".ssh/config"} {
			if bytes.Contains(raw, []byte(secret)) == sealed {
				t.Errorf("encrypted Pod %v: %s in the clear: %v", sealed, secret, !sealed)
			}
		}
	}
	apr := g.one(t)
	g.kr.lock(g.pod.ID)
	if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "alice", model.BashApprovalActionRequest{Decision: "approve"}, true); err == nil {
		t.Fatal("a locked Pod answers")
	}
	if len(g.sandbox.edited) != 0 {
		t.Fatal("written while locked")
	}
	g.kr.unlock(g.pod.ID, bytes.Repeat([]byte{7}, 32))
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if len(g.sandbox.edited) != 1 {
		t.Fatalf("%d edits after unlock", len(g.sandbox.edited))
	}
}

// TestFileApprovalHash: every part of the write is in the hash, and the hash of a command
// is what it was before file writes had approvals.
func TestFileApprovalHash(t *testing.T) {
	base := model.BashApprovalPayload{Tool: "write_file", Command: "write_file /a", Cwd: "/workspace", FilePath: "/a", FileContent: "x"}
	seen := map[string]int{model.ComputeBashApprovalHash("p", "b", base): -1}
	for i, change := range []func(*model.BashApprovalPayload){
		func(p *model.BashApprovalPayload) { p.FilePath = "/b" }, func(p *model.BashApprovalPayload) { p.FileContent = "y" }, func(p *model.BashApprovalPayload) { p.FileAppend = true },
		func(p *model.BashApprovalPayload) { p.EditTarget = "x" }, func(p *model.BashApprovalPayload) { p.EditReplacement = "x" }, func(p *model.BashApprovalPayload) { p.Tool = "edit_file" },
	} {
		p := base
		change(&p)
		h := model.ComputeBashApprovalHash("p", "b", p)
		if j, ok := seen[h]; ok {
			t.Errorf("change %d has the hash of %d", i, j)
		}
		seen[h] = i
	}
	if got := model.ComputeBashApprovalHash("p", "b", model.BashApprovalPayload{Tool: "bash", Command: "ls", Cwd: "/workspace", WaitSeconds: 30}); got != oldBashHash {
		t.Errorf("the hash of a command is now %s", got)
	}
}

// TestFileApprovalPreview: the card gets a bounded start and says how much is missing;
// what is written is all of it.
func TestFileApprovalPreview(t *testing.T) {
	long := strings.Repeat("é\n", 5000) + "END"
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, long, false))
	p := g.one(t).ToPrompt()
	want := model.BashApprovalFileText{Kind: "content", Text: strings.Repeat("é\n", 4000), Chars: 10003, Cut: 2003, Lines: 5001}
	if len(p.FileTexts) != 1 || p.FileTexts[0] != want {
		t.Fatalf("the card: %d characters, %d cut, %d lines", p.FileTexts[0].Chars, p.FileTexts[0].Cut, p.FileTexts[0].Lines)
	}
	if b, _ := json.Marshal(p); strings.Contains(string(b), "END") {
		t.Error("the end is in the card")
	}
	g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
	if s, _ := g.file(sshConfig); s != long {
		t.Errorf("%d bytes written, want %d", len(s), len(long))
	}
}

// TestFileApprovalLockAfterApproval: a write that was approved and has not started when
// the Pod is locked never happens.
func TestFileApprovalLockAfterApproval(t *testing.T) {
	g := newFileGate(t, model.Pod{Encrypted: true, BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateWaitingInput, writeCall(sshConfig, "Host a\n", false))
	apr := g.one(t)
	ctx := context.Background()
	if _, err := g.st.ApproveBashApproval(ctx, apr.ID, g.bot.ID, "alice", apr.CommandSHA256, "", g.curNow(), nil); err != nil {
		t.Fatal(err)
	}
	if n := g.engine.CancelApprovedBashApprovalsForPod(ctx, g.pod.ID, "system:pod_locked"); n != 1 {
		t.Fatalf("%d cancelled", n)
	}
	g.kr.lock(g.pod.ID)
	g.kr.unlock(g.pod.ID, bytes.Repeat([]byte{7}, 32))
	g.engine.WakePendingForPod(ctx, g.pod.ID)
	if _, err := g.st.ClaimApprovedBashApprovalForRun(ctx, apr.ID, g.bot.ID); err == nil {
		t.Error("it can still run")
	}
	if _, ok := g.file(sshConfig); ok {
		t.Error("written after a lock")
	}
}

// TestFileWriteExact: a write that the owner or a rule allowed is for that path only. If a
// link has come in between, nothing is written, the bot is told, and the card says so.
func TestFileWriteExact(t *testing.T) {
	const old = "OLD\n"
	calls := map[string]model.ToolCall{"write": writeCall(sshConfig, "NEW", false), "append": writeCall(sshConfig, "NEW", true), "edit": editCall(sshConfig, "OLD", "NEW")}
	writes := func(g *fileGate) []string {
		g.sandbox.mu.Lock()
		defer g.sandbox.mu.Unlock()
		return g.sandbox.exactWrites
	}
	failed := func(t *testing.T, g *fileGate) (list []model.BashApprovalDecision) {
		msgs, err := g.st.ListMessagesAfterSeq(context.Background(), g.bot.ID, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range msgs {
			var d model.BashApprovalDecision
			if m.EventType == model.EventBashApprovalDecision && json.Unmarshal([]byte(m.Content), &d) == nil && d.Verdict == model.BashApprovalVerdictFailed {
				list = append(list, d)
			}
		}
		return list
	}
	for name, call := range calls {
		for _, link := range []bool{false, true} {
			for _, by := range []string{"owner", "rule"} {
				var rules []model.BashApprovalRule
				if by == "rule" {
					rules = append(rules, model.BashApprovalRule{Action: "allow", Pattern: call.Function.Name + " " + sshConfig})
				}
				g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy(rules...)}, nil)
				g.put(sshConfig, old)
				swap := func() {
					if link {
						g.sandbox.mu.Lock()
						g.sandbox.links = map[string]string{sshConfig: "/workspace/other"}
						g.sandbox.mu.Unlock()
					}
				}
				id := ""
				if by == "owner" {
					g.say(t, model.BotStateWaitingInput, call)
					id = g.one(t).ID
					swap()
					g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
				} else {
					swap()
					g.say(t, model.BotStateSleeping, call)
				}
				s, _ := g.file(sshConfig)
				if len(writes(g)) != 1 || link != (s == old) {
					t.Errorf("%s by %s, link %v: content %q, exact writes %q", name, by, link, s, writes(g))
				}
				if told := strings.Contains(g.told(t), "error: sandbox: write "+sshConfig+" failed (exit 1): it leads to /workspace/other"); told != link {
					t.Errorf("%s by %s, link %v: told %v\n%s", name, by, link, told, g.told(t))
				}
				marks := failed(t, g)
				if want := link && by == "owner"; want != (len(marks) == 1) || want && (marks[0].ApprovalID != id || !strings.Contains(marks[0].Reason, "it leads to")) {
					t.Errorf("%s by %s, link %v: marked %+v", name, by, link, marks)
				}
			}
		}
	}

	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateSleeping, writeCall("/workspace/a.go", "OLD", false), editCall("/workspace/a.go", "OLD", "NEW"))
	if s, _ := g.file("/workspace/a.go"); s != "NEW" || len(writes(g)) != 0 {
		t.Errorf("an ordinary write: %q, exact %q", s, writes(g))
	}
}

// TestStoppedFileWrite: a write that Stop cuts, before or after the new content is in place, is
// told to the bot and on the card as stopped, not as failed. Other errors stay failures.
func TestStoppedFileWrite(t *testing.T) {
	const plain, memory, stopped = "/workspace/a.txt", "/workspace/bots/dev/MEMORY.md", "stopped; the file may have changed"
	for _, c := range []struct {
		name, path, after string
		call              model.ToolCall
	}{
		{"write", plain, "NEW", writeCall(plain, "NEW", false)},
		{"append", plain, "OLDNEW", writeCall(plain, "NEW", true)},
		{"edit", plain, "NEW", editCall(plain, "OLD", "NEW")},
		{"memory", memory, "NEW", toolCallJSON("m", "memory_update", map[string]any{"action": "write", "content": "NEW"})},
		{"approved write", sshConfig, "NEW", writeCall(sshConfig, "NEW", false)},
		{"approved append", sshConfig, "OLDNEW", writeCall(sshConfig, "NEW", true)},
		{"approved edit", sshConfig, "NEW", editCall(sshConfig, "OLD", "NEW")},
	} {
		for _, how := range []string{"before", "after", "real error"} {
			t.Run(c.name+" "+how, func(t *testing.T) {
				g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
				g.put(c.path, "OLD")
				g.sandbox.cutAfter = how == "after"
				g.sandbox.cutWrite = func() { g.engine.StopBot(g.bot.ID) }
				if how == "real error" {
					g.sandbox.cutWrite = nil
					g.sandbox.writeErr = errors.New("sandbox: write failed (exit 1): no space")
				}
				events, unsubscribe := g.hub.Subscribe()
				defer unsubscribe()
				g.llm.mu.Lock()
				g.llm.byModel["m-file"] = []model.ChatResponse{{ToolCalls: []model.ToolCall{c.call}}, {Content: "done"}}
				g.llm.mu.Unlock()
				if _, err := g.engine.SendUserMessage(context.Background(), g.bot.ID, "alice", "go"); err != nil {
					t.Fatal(err)
				}
				approved := c.path == sshConfig
				if approved {
					waitFor(t, func() bool { return len(g.pending(t)) == 1 }, "a card")
					apr := g.one(t)
					if _, err := g.engine.ResolveBashApproval(context.Background(), g.bot.ID, apr.ID, "alice", model.BashApprovalActionRequest{Decision: "approve", CommandSHA256: apr.CommandSHA256}, true); err != nil {
						t.Fatal(err)
					}
				}
				want, verdict := stopped, model.BashApprovalVerdictStopped
				if how == "real error" {
					want, verdict = "error: sandbox: write failed (exit 1): no space", model.BashApprovalVerdictFailed
				}
				waitFor(t, func() bool {
					told := g.told(t)
					return strings.Contains(told, want) && (!approved || strings.Contains(told, `"verdict":"`+verdict+`"`))
				}, "the bot is told "+want)
				told := g.told(t)
				if strings.Contains(told, "context canceled") || (how != "real error") == strings.Contains(told, "error: ") {
					t.Errorf("told:\n%s", told)
				}
				if approved {
					other := model.BashApprovalVerdictStopped + model.BashApprovalVerdictFailed
					other = strings.Replace(other, verdict, "", 1)
					if strings.Contains(told, `"verdict":"`+other+`"`) || how != "real error" && !strings.Contains(told, `"reason":"`+stopped+`"`) {
						t.Errorf("the card:\n%s", told)
					}
				}
				content := "OLD"
				if how == "after" {
					content = c.after
				}
				if s, _ := g.file(c.path); s != content {
					t.Errorf("content %q, want %q", s, content)
				}
				shown := false // an open view of the file reads it again
				for len(events) > 0 {
					shown = (<-events).Type == "workspace_changed" || shown
				}
				if shown != (how != "real error") {
					t.Errorf("workspace_changed: %v", shown)
				}
			})
		}
	}
}

type unreadableSandbox struct {
	*fakeSandbox
	err error
}

func (u unreadableSandbox) ReadFileBytes(context.Context, model.Pod, string, int) ([]byte, error) {
	return nil, u.err
}

// TestAppendUnreadable: only a missing file is an empty one. Otherwise an append would
// replace what it could not read.
func TestAppendUnreadable(t *testing.T) {
	for _, path := range []string{sshConfig, "/workspace/a.txt"} {
		for _, msg := range []string{"sandbox: read timed out", "sandbox: file /workspace/a.txt exceeds 16777216 bytes", "the engine does not answer"} {
			g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
			g.put(path, "KEEP ME\n")
			g.engine.deps.Sandbox = unreadableSandbox{g.sandbox, errors.New(msg)}
			if path == sshConfig {
				g.say(t, model.BotStateWaitingInput, writeCall(path, "more\n", true))
				g.resolve(t, model.BashApprovalActionRequest{Decision: "approve"})
			} else {
				g.say(t, model.BotStateSleeping, writeCall(path, "more\n", true))
			}
			if s, _ := g.file(path); s != "KEEP ME\n" || !strings.Contains(g.told(t), "nothing was appended, as the file could not be read: "+msg) {
				t.Errorf("%s, %s: %q\n%s", path, msg, s, g.told(t))
			}
		}
	}
	cut := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	cut.put("/workspace/a.txt", "KEEP ME\n")
	cut.engine.deps.Sandbox = unreadableSandbox{cut.sandbox, fmt.Errorf("sandbox: read: %w", context.Canceled)}
	cut.say(t, model.BotStateSleeping, writeCall("/workspace/a.txt", "more\n", true))
	if s, _ := cut.file("/workspace/a.txt"); s != "KEEP ME\n" || !strings.Contains(cut.told(t), "stopped; nothing was appended") || strings.Contains(cut.told(t), "error: ") {
		t.Errorf("stopped while it is read: %q\n%s", s, cut.told(t))
	}
	g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
	g.say(t, model.BotStateSleeping, writeCall("/workspace/new.txt", "first\n", true), writeCall("/workspace/new.txt", "second\n", true))
	if s, _ := g.file("/workspace/new.txt"); s != "first\nsecond\n" {
		t.Errorf("appended to a new file: %q", s)
	}
}

// TestFileTextCutHidden: the card says when hidden characters are in the part it leaves out.
func TestFileTextCutHidden(t *testing.T) {
	fill := strings.Repeat("a", model.MaxBashApprovalFileTextRunes)
	for text, want := range map[string]bool{
		fill + "plain é 漢\t\n": false, "\u202e" + fill: false, "\u202e" + fill[1:]: false,
		fill + "\u202e": true, fill + "\u200b": true, fill + "\r": true, fill + "\x00": true, fill + "\u00a0": true, fill + "\u2028": true,
		fill + "\u2800": true, fill + "\ufe0f": true, fill + "\u3164": true, fill + "\u034f": true, fill + "\U000e0041": true, fill + "\ue000": true, fill + "\xff": true, fill + "\u0378": true,
	} {
		apr := model.BashApproval{Payload: model.BashApprovalPayload{Tool: "write_file", FilePath: sshConfig, FileContent: text}}
		if got := apr.ToPrompt().FileTexts[0].CutHidden; got != want {
			t.Errorf("%+q: %v, want %v", strings.TrimPrefix(text, fill), got, want)
		}
	}
}

// TestFileWriteOutsideWorkspace: what the sandbox refuses is refused at once, in every
// mode. Nobody is asked about a write that cannot happen.
func TestFileWriteOutsideWorkspace(t *testing.T) {
	for _, mode := range []string{"off", "rules", "all"} {
		g := newFileGate(t, model.Pod{BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: mode}}, nil)
		paths := []string{"~/.ssh/config", ".git/config", "/etc/gitconfig", "/workspace/../etc/gitconfig", "/workspacex/.npmrc", " /workspace/.npmrc"}
		var calls []model.ToolCall
		for _, p := range paths {
			calls = append(calls, writeCall(p, "x", false), editCall(p, "x", "y"))
		}
		g.say(t, model.BotStateSleeping, calls...)
		if n := len(g.pending(t)); n != 0 {
			t.Errorf("%s: %d cards", mode, n)
		}
		if n := strings.Count(g.told(t), "writes only files in /workspace"); n != len(calls) {
			t.Errorf("%s: told %d times, want %d", mode, n, len(calls))
		}
		for _, p := range paths {
			if _, ok := g.file(p); ok {
				t.Errorf("%s: %q written", mode, p)
			}
		}
	}
}

// TestFileApprovalActivity: the list of bots names the tool that waits.
func TestFileApprovalActivity(t *testing.T) {
	for call, want := range map[*model.ToolCall]string{
		new(writeCall(sshConfig, "x", false)): "Awaiting write_file approval", new(editCall(sshConfig, "a", "b")): "Awaiting edit_file approval",
		new(toolCallJSON("b", "bash", map[string]any{"command": "npx x"})): "Awaiting bash approval",
	} {
		g := newFileGate(t, model.Pod{BashApprovalPolicy: rulesPolicy()}, nil)
		g.say(t, model.BotStateWaitingInput, *call)
		if live, _ := g.engine.LiveState(g.bot.ID); live.CurrentActivity != want {
			t.Errorf("%q, want %q", live.CurrentActivity, want)
		}
	}
}

// TestFilePathsAsTested: the tool does with each path what "Test a Command" says of it
// (the same list in internal/server; the web test sends the same paths unchanged).
func TestFilePathsAsTested(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "bashgate", "testdata", "file-paths.json"))
	var paths map[string]string
	if err != nil || json.Unmarshal(raw, &paths) != nil || len(paths) < 20 {
		t.Fatal("no paths", err)
	}
	for _, mode := range []string{"rules", "all"} {
		for path, want := range paths {
			g := newFileGate(t, model.Pod{BashApprovalPolicy: &model.PodBashApprovalPolicy{Mode: mode}}, nil)
			state := model.BotStateSleeping
			if want == "ask" {
				state = model.BotStateWaitingInput
			}
			g.say(t, state, writeCall(path, "x", false))
			_, written := g.file(path)
			if asked := len(g.pending(t)) == 1; asked != (want == "ask") || written != (want == "allow") {
				t.Errorf("%s %q: asked %v, written %v, want %s", mode, path, asked, written, want)
			}
		}
	}
}
