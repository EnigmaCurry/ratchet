package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/actor"
	"github.com/EnigmaCurry/ratchet/internal/auth"
	"github.com/EnigmaCurry/ratchet/internal/compaction"
	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/llm"
	"github.com/EnigmaCurry/ratchet/internal/model"
	"github.com/EnigmaCurry/ratchet/internal/server"
	"github.com/EnigmaCurry/ratchet/internal/skills"
	"github.com/EnigmaCurry/ratchet/internal/store"
	"github.com/EnigmaCurry/ratchet/internal/ui"
	"github.com/EnigmaCurry/ratchet/internal/web"
)

// memSandbox is a deterministic in-memory SandboxManager used for full-stack
// Control Plane end-to-end integration tests without requiring local dockerd.
type memSandbox struct {
	mu    sync.Mutex
	files map[string]string // key: podID + ":" + path
}

func newMemSandbox() *memSandbox {
	return &memSandbox{files: map[string]string{}}
}

func (m *memSandbox) EnsurePodResources(context.Context, model.Pod) error { return nil }
func (m *memSandbox) RunBash(_ context.Context, req model.BashRequest) (model.BashResult, error) {
	if strings.Contains(req.Command, "big-output") {
		return model.BashResult{Output: strings.Repeat("LOG_LINE_ABCDEF\n", 1024), ExitCode: 0}, nil
	}
	return model.BashResult{Output: "ok: " + req.Command, ExitCode: 0}, nil
}
func (m *memSandbox) ManageProcess(context.Context, model.Pod, string, string, int) (string, error) {
	return "no background jobs", nil
}
func (m *memSandbox) ReadFile(_ context.Context, pod model.Pod, path string, _, _ int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.files[pod.ID+":"+path]
	if !ok {
		return "", fmt.Errorf("file not found: %s", path)
	}
	return "1: " + v, nil
}
func (m *memSandbox) WriteFile(_ context.Context, pod model.Pod, path, content string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[pod.ID+":"+path] = content
	return nil
}
func (m *memSandbox) ReadFileBytes(_ context.Context, pod model.Pod, path string, maxBytes int) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.files[pod.ID+":"+path]
	if !ok {
		return nil, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, path)
	}
	data := []byte(v)
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[:maxBytes]
	}
	return data, nil
}
func (m *memSandbox) ListWorkspaceDir(_ context.Context, pod model.Pod, dirPath string) ([]model.WorkspaceEntry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	clean := filepath.Clean(dirPath)
	prefix := pod.ID + ":" + clean + "/"
	seen := map[string]bool{}
	var entries []model.WorkspaceEntry
	for k, v := range m.files {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rel := strings.TrimPrefix(k, prefix)
		if rel == "" || strings.Contains(rel, "/") {
			continue
		}
		p := clean + "/" + rel
		if seen[p] {
			continue
		}
		seen[p] = true
		entries = append(entries, model.WorkspaceEntry{Name: rel, Path: p, Size: int64(len(v))})
	}
	return entries, nil
}
func (m *memSandbox) StatWorkspaceFile(ctx context.Context, pod model.Pod, path string) (model.WorkspaceFileStat, error) {
	p, err := m.ReadWorkspaceFile(ctx, pod, path, 0)
	if err != nil {
		return model.WorkspaceFileStat{}, err
	}
	return model.WorkspaceFileStat{Path: path, IsDir: p.IsDir, Size: p.TotalSize}, nil
}
func (m *memSandbox) OpenWorkspaceFileRange(ctx context.Context, pod model.Pod, path string, offset, length int64) (io.ReadCloser, error) {
	p, err := m.ReadWorkspaceFile(ctx, pod, path, 0)
	if err != nil {
		return nil, err
	}
	data := p.Data
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	data = data[offset:]
	if length < int64(len(data)) {
		data = data[:length]
	}
	return io.NopCloser(strings.NewReader(string(data))), nil
}
func (m *memSandbox) ReadWorkspaceFile(_ context.Context, pod model.Pod, path string, maxBytes int) (model.WorkspaceFilePreview, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.files[pod.ID+":"+path]
	if !ok {
		return model.WorkspaceFilePreview{}, fmt.Errorf("%w: %s", model.ErrWorkspaceNotFound, path)
	}
	data := []byte(v)
	if maxBytes > 0 && len(data) > maxBytes {
		data = data[:maxBytes]
	}
	return model.WorkspaceFilePreview{
		Path:      path,
		IsDir:     false,
		Data:      data,
		TotalSize: int64(len(v)),
		Truncated: int64(len(v)) > int64(len(data)),
	}, nil
}
func (m *memSandbox) WriteFileBytesIfActive(_ context.Context, pod model.Pod, path string, data []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[pod.ID+":"+path] = string(data)
	return true, nil
}
func (m *memSandbox) WriteFileExact(ctx context.Context, pod model.Pod, path, content string) error {
	return m.WriteFile(ctx, pod, path, content)
}
func (m *memSandbox) EditFileExact(ctx context.Context, pod model.Pod, path, target, replacement string) error {
	return m.EditFile(ctx, pod, path, target, replacement)
}
func (m *memSandbox) EditFile(_ context.Context, pod model.Pod, path, target, replacement string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := pod.ID + ":" + path
	cur, ok := m.files[k]
	if !ok || !strings.Contains(cur, target) {
		return fmt.Errorf("target not found")
	}
	m.files[k] = strings.ReplaceAll(cur, target, replacement)
	return nil
}
func (m *memSandbox) ReadRawFileIfActive(context.Context, model.Pod, string) (string, bool, error) {
	return "", false, nil
}
func (m *memSandbox) ListPodSkillFilesIfActive(context.Context, model.Pod, string) ([]model.SkillFileEntry, bool, error) {
	return nil, false, nil
}
func (m *memSandbox) PodStatus(_ context.Context, pod model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "reaped", ContainerName: "ratchet-pod-" + pod.Slug}, nil
}
func (m *memSandbox) PodTop(_ context.Context, pod model.Pod) (model.PodVMStatus, error) {
	return model.PodVMStatus{PodID: pod.ID, PodSlug: pod.Slug, State: "reaped", ContainerName: "ratchet-pod-" + pod.Slug}, nil
}
func (m *memSandbox) ListPodBinaries(_ context.Context, pod model.Pod, wake bool) (model.PodBinariesResponse, error) {
	return model.PodBinariesResponse{
		PodID:     pod.ID,
		Active:    true,
		State:     "active",
		PathDirs:  []model.PodPathDir{},
		MiseTools: []model.PodMiseTool{},
		Binaries:  []model.PodBinary{},
	}, nil
}
func (m *memSandbox) ApplyPodLimits(context.Context, model.Pod) error { return nil }
func (m *memSandbox) ChangePodLimits(ctx context.Context, pod model.Pod, save func(ctx context.Context) (model.Pod, error)) (model.Pod, error) {
	return save(ctx)
}
func (m *memSandbox) ApplyPodFirewall(context.Context, model.Pod) (bool, bool, error) {
	return false, false, nil
}
func (m *memSandbox) PodFirewallTakenBack(context.Context, model.Pod, *model.PodEgressPolicy) (bool, error) {
	return false, nil
}
func (m *memSandbox) KillPodPID(context.Context, model.Pod, int, string) error  { return nil }
func (m *memSandbox) ResetPodVM(context.Context, model.Pod) error               { return nil }
func (m *memSandbox) RemovePodResources(context.Context, model.Pod, bool) error { return nil }
func (m *memSandbox) RenameBotWorkspace(_ context.Context, pod model.Pod, oldName, newName string) error {
	if oldName == "" || newName == "" || oldName == newName {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prefix := pod.ID + ":/workspace/bots/" + oldName + "/"
	for k, v := range m.files {
		if strings.HasPrefix(k, prefix) {
			newKey := pod.ID + ":/workspace/bots/" + newName + "/" + strings.TrimPrefix(k, prefix)
			delete(m.files, k)
			m.files[newKey] = v
		}
	}
	return nil
}
func (m *memSandbox) ExportWorkspace7z(_ context.Context, pod model.Pod, _ []byte, dst io.Writer) error {
	return nil
}
func (m *memSandbox) ImportWorkspace7z(_ context.Context, pod model.Pod, src io.Reader, _ func(context.Context, model.ArchiveManifest) (model.PodReader, error)) error {
	return nil
}
func (m *memSandbox) WriteWorkspaceFile(_ context.Context, pod model.Pod, path string, src io.Reader) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if src == nil {
		m.files[pod.ID+":"+path] = ""
		return 0, nil
	}
	b, err := io.ReadAll(src)
	if err != nil {
		return 0, err
	}
	m.files[pod.ID+":"+path] = string(b)
	return int64(len(b)), nil
}
func (m *memSandbox) DeleteWorkspacePaths(_ context.Context, pod model.Pod, paths []string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range paths {
		delete(m.files, pod.ID+":"+p)
	}
	return paths, nil
}
func (m *memSandbox) RenameWorkspacePath(_ context.Context, pod model.Pod, srcPath, newName string) (string, error) {
	dst := filepath.Join(filepath.Dir(srcPath), newName)
	m.mu.Lock()
	defer m.mu.Unlock()
	if v, ok := m.files[pod.ID+":"+srcPath]; ok {
		m.files[pod.ID+":"+dst] = v
		delete(m.files, pod.ID+":"+srcPath)
	}
	return dst, nil
}
func (m *memSandbox) MoveWorkspacePaths(_ context.Context, pod model.Pod, paths []string, destDir string) ([]model.WorkspaceMovedItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]model.WorkspaceMovedItem, 0, len(paths))
	for _, p := range paths {
		dst := filepath.Join(destDir, filepath.Base(p))
		if v, ok := m.files[pod.ID+":"+p]; ok {
			m.files[pod.ID+":"+dst] = v
			delete(m.files, pod.ID+":"+p)
		}
		out = append(out, model.WorkspaceMovedItem{From: p, To: dst})
	}
	return out, nil
}
func (m *memSandbox) BeginTurn(string)                              {}
func (m *memSandbox) EndTurn(string)                                {}
func (m *memSandbox) SetExitCallback(func(model.ProcessExitNotice)) {}
func (m *memSandbox) SetVMStatusCallback(func(model.PodVMStatus))   {}
func (m *memSandbox) StartReaper(context.Context)                   {}

// scriptedLLM simulates bifrost SSE responses driven by prompt inspection.
type scriptedLLM struct {
	mu       sync.Mutex
	requests []llmCapturedReq
}

type llmCapturedReq struct {
	Messages []model.ChatMessage    `json:"messages"`
	Tools    []model.ToolDefinition `json:"tools"`
}

func (s *scriptedLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req llmCapturedReq
	_ = json.NewDecoder(r.Body).Decode(&req)

	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.mu.Unlock()

	last := req.Messages[len(req.Messages)-1]
	sys := req.Messages[0].Content

	var content, reasoning string
	var toolCalls []model.ToolCall

	switch {
	// 1. coder receives human instruction -> runs big-output bash command first
	case strings.Contains(sys, "ROLE:CODER") && last.Role == "user" && strings.Contains(last.Content, "build and ask tester"):
		reasoning = "Let me run the build first."
		toolCalls = []model.ToolCall{{
			ID:   "tc-bash-1",
			Type: "function",
			Function: model.ToolCallFunction{
				Name:      "bash",
				Arguments: `{"command":"big-output"}`,
			},
		}}

	// 2. coder gets bash result (spilled blob) -> delegates to intra-pod tester
	case strings.Contains(sys, "ROLE:CODER") && last.Role == "tool" && strings.Contains(last.Content, "Spilled full output"):
		toolCalls = []model.ToolCall{{
			ID:   "tc-send-1",
			Type: "function",
			Function: model.ToolCallFunction{
				Name:      "send_bot_message",
				Arguments: `{"to_bot":"tester","message":"Verify /healthz"}`,
			},
		}}

	// 3. coder after send_bot_message finishes turn
	case strings.Contains(sys, "ROLE:CODER") && last.Role == "tool" && !strings.Contains(last.Content, "Spilled full output"):
		content = "Delegated verification to tester."

	// 4. tester wakes on bot_message from coder -> searches SearXNG then replies to coder
	case strings.Contains(sys, "ROLE:TESTER") && last.Role == "user" && strings.Contains(last.Content, "Verify /healthz"):
		toolCalls = []model.ToolCall{{
			ID:   "tc-search-1",
			Type: "function",
			Function: model.ToolCallFunction{
				Name:      "web_search",
				Arguments: `{"query":"ratchet healthz spec","limit":2}`,
			},
		}}
	case strings.Contains(sys, "ROLE:TESTER") && last.Role == "tool" && strings.Contains(last.Content, "Ratchet Docs"):
		toolCalls = []model.ToolCall{{
			ID:   "tc-reply-1",
			Type: "function",
			Function: model.ToolCallFunction{
				Name:      "send_bot_message",
				Arguments: `{"to_bot":"coder","message":"18/18 healthz tests passed"}`,
			},
		}}
	case strings.Contains(sys, "ROLE:TESTER") && last.Role == "tool":
		content = "Reported test pass back to coder."

	// 5. coder wakes on reply from tester (or chief)
	case strings.Contains(sys, "ROLE:CODER") && last.Role == "user" && strings.Contains(last.Content, "18/18 healthz tests passed"):
		content = "All done: tester confirmed 18/18 passed."

	// 6. concierge/chief attempts cross-pod message to webapp/coder
	case strings.Contains(sys, "ROLE:CHIEF") && last.Role == "user" && strings.Contains(last.Content, "ping webapp"):
		toolCalls = []model.ToolCall{{
			ID:   "tc-xpod-1",
			Type: "function",
			Function: model.ToolCallFunction{
				Name:      "send_bot_message",
				Arguments: `{"to_bot":"webapp/coder","message":"Cross-pod order from chief"}`,
			},
		}}
	case strings.Contains(sys, "ROLE:CHIEF") && last.Role == "tool":
		content = "Cross-pod result: " + last.Content

	// 7. webapp/coder receives privileged order from concierge/chief and replies back
	case strings.Contains(sys, "ROLE:CODER") && last.Role == "user" && strings.Contains(last.Content, "Cross-pod order from chief"):
		toolCalls = []model.ToolCall{{
			ID:   "tc-xreply-1",
			Type: "function",
			Function: model.ToolCallFunction{
				Name:      "send_bot_message",
				Arguments: `{"to_bot":"concierge/chief","message":"Acknowledged by webapp/coder"}`,
			},
		}}

	default:
		content = "Ack."
	}

	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	writeChunk := func(delta map[string]any) {
		b, _ := json.Marshal(map[string]any{
			"choices": []map[string]any{{"index": 0, "delta": delta}},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	if reasoning != "" {
		writeChunk(map[string]any{"reasoning_content": reasoning})
	}
	if content != "" {
		writeChunk(map[string]any{"content": content})
	}
	if len(toolCalls) > 0 {
		for i, tc := range toolCalls {
			writeChunk(map[string]any{
				"tool_calls": []map[string]any{{
					"index": i,
					"id":    tc.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      tc.Function.Name,
						"arguments": tc.Function.Arguments,
					},
				}},
			})
		}
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	if fl != nil {
		fl.Flush()
	}
}

func TestEndToEndFullStack(t *testing.T) {
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "ratchet.db")
	blobsDir := filepath.Join(tmp, "blobs")
	skillsDir := filepath.Join(tmp, "skills")

	// Seed a global SKILL.md to verify progressive-disclosure injection end-to-end.
	if err := os.MkdirAll(filepath.Join(skillsDir, "drtctl-deploy"), 0o755); err != nil {
		t.Fatal(err)
	}
	skillContent := "---\nname: drtctl-deploy\ndescription: Bootstrap d.rymcg.tech droplets via drtctl.\n---\n# drtctl\nRun drtctl."
	if err := os.WriteFile(filepath.Join(skillsDir, "drtctl-deploy", "SKILL.md"), []byte(skillContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Mock SearXNG & LLM servers
	searxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"title": "Ratchet Docs", "url": "https://d.rymcg.tech/ratchet", "content": "Healthz returns 200 OK", "engine": "duckduckgo"},
			},
		})
	}))
	defer searxSrv.Close()

	mockLLM := &scriptedLLM{}
	llmSrv := httptest.NewServer(mockLLM)
	defer llmSrv.Close()

	cfg := config.Config{
		DataDir:              tmp,
		DBPath:               dbPath,
		BlobsDir:             blobsDir,
		GlobalSkillsDir:      skillsDir,
		AuthUserHeader:       "X-Forwarded-User",
		SandboxImage:         "ratchet-sandbox:latest",
		DefaultIdleReapS:     120,
		SearXNGURL:           searxSrv.URL,
		AllowPrivateFetch:    true,
		MaxBotHops:           12,
		BlobSpillBytes:       12 * 1024,
		CompactHighPct:       75,
		CompactLowPct:        35,
		DefaultContextTokens: 32768,
	}

	bootStack := func() (*store.SQLiteStore, *httptest.Server, context.CancelFunc) {
		st, err := store.Open(cfg.DBPath)
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		sb := newMemSandbox()
		lc := llm.NewClient(llmSrv.URL, "", "Qwen4-35B-A3B", 1, 4096)
		sr := web.NewSearcher(cfg.SearXNGURL, "", nil)
		ft := web.NewFetcher(true)
		sm := skills.NewManager(cfg.GlobalSkillsDir, st, sb)
		bs := compaction.NewBlobStore(cfg.BlobsDir, cfg.BlobSpillBytes)
		cp := compaction.NewCompactor(st, lc, 75, 35, 32768)
		hub := actor.NewEventHub()
		eng := actor.NewEngine(actor.Deps{
			Cfg:       cfg,
			Store:     st,
			Sandbox:   sb,
			LLM:       lc,
			Searcher:  sr,
			Fetcher:   ft,
			Skills:    sm,
			Blobs:     bs,
			Compactor: cp,
			Hub:       hub,
		})
		ctx, cancel := context.WithCancel(context.Background())
		if err := eng.Start(ctx); err != nil {
			t.Fatalf("eng.Start: %v", err)
		}
		cfg.AuthMode = "proxy"
		hs := httptest.NewServer(server.New(server.Deps{
			Cfg:             cfg,
			Store:           st,
			Sandbox:         sb,
			Skills:          sm,
			Hub:             hub,
			Actor:           eng,
			SearXNGEnabled:  sr.Enabled(),
			AuthMiddleware:  auth.Middleware(cfg.AuthUserHeader, ""),
			UserFromContext: auth.UserFromContext,
			VerifyWebhook:   auth.VerifyWebhook,
			UIHandler:       ui.Handler(),
		}))
		return st, hs, func() {
			cancel()
			hs.Close()
			eng.Wait()
			_ = st.Close()
		}
	}

	st1, hs1, stop1 := bootStack()

	apiDo := func(base, method, path, body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-User", "ryan@rymcg.tech")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Create webapp pod (allowing privileged messages) and concierge pod (privileged=true, NOT yet restarted!)
	var webappPod, conciergePod model.Pod
	r1 := apiDo(hs1.URL, http.MethodPost, "/api/pods", `{"slug":"webapp","display_name":"WebApp","allow_privileged_messages":true}`)
	_ = json.NewDecoder(r1.Body).Decode(&webappPod)
	r1.Body.Close()

	r2 := apiDo(hs1.URL, http.MethodPost, "/api/pods", `{"slug":"concierge","display_name":"Concierge","privileged":true}`)
	_ = json.NewDecoder(r2.Body).Decode(&conciergePod)
	r2.Body.Close()
	if conciergePod.PrivilegedActive || !conciergePod.PrivilegedRestartNeeded {
		t.Fatalf("newly created privileged pod must NOT be active before restart: %+v", conciergePod)
	}

	// Create bots: webapp/coder, webapp/tester, concierge/chief
	var coder, tester, chief model.Bot
	rc := apiDo(hs1.URL, http.MethodPost, "/api/pods/"+webappPod.ID+"/bots", `{"name":"coder","description":"Writes code","system_prompt":"ROLE:CODER"}`)
	_ = json.NewDecoder(rc.Body).Decode(&coder)
	rc.Body.Close()

	rt := apiDo(hs1.URL, http.MethodPost, "/api/pods/"+webappPod.ID+"/bots", `{"name":"tester","description":"Runs tests","system_prompt":"ROLE:TESTER"}`)
	_ = json.NewDecoder(rt.Body).Decode(&tester)
	rt.Body.Close()

	rh := apiDo(hs1.URL, http.MethodPost, "/api/pods/"+conciergePod.ID+"/bots", `{"name":"chief","description":"Orchestrator","system_prompt":"ROLE:CHIEF"}`)
	_ = json.NewDecoder(rh.Body).Decode(&chief)
	rh.Body.Close()

	// Flow A: Send user instruction to webapp/coder -> bash (>12KB spill) -> tester (SearXNG) -> coder
	rm := apiDo(hs1.URL, http.MethodPost, "/api/bots/"+coder.ID+"/messages", `{"content":"build and ask tester"}`)
	if rm.StatusCode != http.StatusCreated {
		t.Fatalf("send user message status=%d", rm.StatusCode)
	}
	rm.Body.Close()

	waitForBotContent := func(st *store.SQLiteStore, botID, substr string) []model.Message {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			msgs, _ := st.ListMessages(context.Background(), botID, 0, 100)
			for _, m := range msgs {
				if strings.Contains(m.Content, substr) {
					return msgs
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		msgs, _ := st.ListMessages(context.Background(), botID, 0, 100)
		t.Fatalf("timed out waiting for %q in bot %s messages: %+v", substr, botID, msgs)
		return nil
	}

	coderMsgs := waitForBotContent(st1, coder.ID, "All done: tester confirmed 18/18 passed.")
	if len(coderMsgs) < 4 {
		t.Fatalf("expected multi-step coder timeline, got %d messages", len(coderMsgs))
	}

	// Verify global skill progressive disclosure + reasoning stripping on prior turns
	mockLLM.mu.Lock()
	reqsSnapshot := append([]llmCapturedReq(nil), mockLLM.requests...)
	mockLLM.mu.Unlock()
	if len(reqsSnapshot) == 0 || !strings.Contains(reqsSnapshot[0].Messages[0].Content, "drtctl-deploy") {
		t.Fatalf("expected drtctl-deploy skill in static system prompt prefix")
	}
	for _, r := range reqsSnapshot {
		for _, cm := range r.Messages {
			if cm.ReasoningContent != "" {
				t.Fatalf("completed prior turn leaked reasoning_content into subsequent prompt: %+v", cm)
			}
		}
	}

	// Flow B: Before restart, concierge/chief cross-pod message MUST be denied!
	rp := apiDo(hs1.URL, http.MethodPost, "/api/bots/"+chief.ID+"/messages", `{"content":"ping webapp"}`)
	rp.Body.Close()
	waitForBotContent(st1, chief.ID, "Cross-pod result:")
	chiefMsgsBefore, _ := st1.ListMessages(context.Background(), chief.ID, 0, 50)
	deniedFound := false
	for _, m := range chiefMsgsBefore {
		if m.Role == "tool" && (strings.Contains(strings.ToLower(m.Content), "denied") || strings.Contains(strings.ToLower(m.Content), "error") || strings.Contains(strings.ToLower(m.Content), "not allowed") || strings.Contains(strings.ToLower(m.Content), "cannot")) {
			deniedFound = true
		}
	}
	if !deniedFound {
		t.Fatalf("expected cross-pod send_bot_message to be denied before restart: %+v", chiefMsgsBefore)
	}

	// Simulate Ratchet Control Plane restart -> latches concierge.privileged = true!
	stop1()
	st2, hs2, stop2 := bootStack()
	defer stop2()

	var podsAfter []model.PodWithDetails
	rPods := apiDo(hs2.URL, http.MethodGet, "/api/pods", "")
	_ = json.NewDecoder(rPods.Body).Decode(&podsAfter)
	rPods.Body.Close()
	for _, p := range podsAfter {
		if p.Slug == "concierge" && (!p.PrivilegedActive || p.PrivilegedRestartNeeded) {
			t.Fatalf("expected concierge PrivilegedActive=true after restart, got %+v", p.Pod)
		}
	}

	// Flow C: After restart, concierge/chief -> webapp/coder -> reply back to concierge/chief SUCCEEDS!
	rp2 := apiDo(hs2.URL, http.MethodPost, "/api/bots/"+chief.ID+"/messages", `{"content":"ping webapp"}`)
	rp2.Body.Close()
	waitForBotContent(st2, chief.ID, "Acknowledged by webapp/coder")
}
