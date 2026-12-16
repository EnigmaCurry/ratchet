package actor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

type fakePreviewController struct {
	mu    sync.Mutex
	calls []model.PreviewDriveRequest
	err   error

	livePort      int
	livePath      string
	liveVPMode    string
	liveW         int
	liveH         int
	reservedCDP   int
	consoleErrors []string
	evalFunc      func(expr string) (evalResult string, evalError string)
	hub           model.EventBroadcaster
}

func newFakePreviewController(hub model.EventBroadcaster) *fakePreviewController {
	return &fakePreviewController{
		liveVPMode:  "responsive",
		liveW:       1280,
		liveH:       800,
		reservedCDP: 43210,
		hub:         hub,
	}
}

func (f *fakePreviewController) ValidatePreviewPort(_ context.Context, _ model.Pod, port int) error {
	f.mu.Lock()
	reserved := f.reservedCDP
	f.mu.Unlock()
	if port == 9222 || (reserved > 0 && port == reserved) {
		return errors.New("port cannot target the internal CDP debugging endpoint")
	}
	return nil
}

func (f *fakePreviewController) DrivePodPreview(_ context.Context, pod model.Pod, req model.PreviewDriveRequest) (model.PreviewDriveResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.err != nil {
		return model.PreviewDriveResult{}, f.err
	}

	if req.Port > 0 {
		f.livePort = req.Port
		if req.Path != "" {
			f.livePath = req.Path
		} else {
			f.livePath = "/"
		}
	} else {
		if f.livePort == 0 {
			return model.PreviewDriveResult{}, errors.New("port is required when no live CDP preview session is active")
		}
		if req.Path != "" {
			f.livePath = req.Path
		}
	}

	if req.ViewportMode != "" {
		f.liveVPMode = req.ViewportMode
	}
	if req.Width > 0 {
		f.liveW = req.Width
	}
	if req.Height > 0 {
		f.liveH = req.Height
	}

	res := model.PreviewDriveResult{
		Port:         f.livePort,
		Path:         f.livePath,
		URL:          fmt.Sprintf("http://127.0.0.1:%d%s", f.livePort, f.livePath),
		ViewportMode: f.liveVPMode,
		Width:        f.liveW,
		Height:       f.liveH,
	}
	if len(f.consoleErrors) > 0 {
		res.ConsoleErrors = append([]string(nil), f.consoleErrors...)
	}
	if strings.TrimSpace(req.EvalJS) != "" && f.evalFunc != nil {
		res.EvalResult, res.EvalError = f.evalFunc(req.EvalJS)
	}
	if req.CaptureScreenshot {
		outPath := req.ScreenshotPath
		if outPath == "" {
			outPath = fmt.Sprintf("/workspace/screenshots/%d-%dx%d-20261215-200000.png", f.livePort, f.liveW, f.liveH)
		}
		res.ScreenshotPath = outPath
		res.ScreenshotWidth = f.liveW
		res.ScreenshotHeight = f.liveH
		if req.FullPage {
			res.ScreenshotHeight = f.liveH * 2
		}
		res.ScreenshotBytes = 4096
		if f.hub != nil {
			f.hub.Publish(model.SSEEvent{
				Type:  "workspace_changed",
				PodID: pod.ID,
				Payload: model.WorkspaceChangedPayload{
					PodID:  pod.ID,
					Paths:  []string{outPath},
					Reason: "screenshot",
				},
			})
		}
	}
	return res, nil
}

func (f *fakePreviewController) lastCall() (model.PreviewDriveRequest, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return model.PreviewDriveRequest{}, 0
	}
	return f.calls[len(f.calls)-1], len(f.calls)
}

func lastShowPreviewPayload(t *testing.T, events []model.SSEEvent) (model.ShowPreviewPayload, bool) {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Type == "show_preview" {
			p, ok := events[i].Payload.(model.ShowPreviewPayload)
			if !ok {
				t.Fatalf("show_preview payload type = %T, want model.ShowPreviewPayload", events[i].Payload)
			}
			return p, true
		}
	}
	return model.ShowPreviewPayload{}, false
}

func TestShowPreviewToolSchemaAndCorePrompt(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-ui", "ui")
	bot := env.addBot("bot-ui", pod.ID, "builder")

	prompt, err := env.engine.BuiltinSystemPrompt(ctx, pod, bot)
	if err != nil {
		t.Fatalf("BuiltinSystemPrompt: %v", err)
	}
	if !strings.Contains(prompt, "show_preview") {
		t.Fatal("BuiltinSystemPrompt missing show_preview instructions")
	}

	defs := env.engine.toolDefinitions(pod, bot)
	var found *model.ToolDefinition
	for i := range defs {
		if defs[i].Function.Name == "show_preview" {
			found = &defs[i]
			break
		}
	}
	if found == nil {
		t.Fatal("show_preview missing from toolDefinitions")
	}
	// Verify GBNF-safe flat primitive schema (no union types, no null required).
	props, ok := found.Function.Parameters["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		t.Fatalf("unexpected show_preview parameters: %+v", found.Function.Parameters)
	}
	for k, raw := range props {
		pm, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("prop %s is not a map: %T", k, raw)
		}
		typ, isStr := pm["type"].(string)
		if !isStr || typ == "" {
			t.Fatalf("prop %s must have primitive string type for GBNF, got %v", k, pm["type"])
		}
	}
	raw, _ := json.Marshal(found)
	if strings.Contains(string(raw), `"required":null`) {
		t.Fatalf("show_preview schema contains null required: %s", string(raw))
	}
}

func TestShowPreviewNavigationPresetsBookmarksAndScreenshots(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-web", "web")
	bot := env.addBot("bot-web", pod.ID, "frontend")
	bot.DefaultCwd = "/workspace/app"

	pc := newFakePreviewController(env.hub)
	env.engine.SetPreviewController(pc)

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	tc := &toolCtx{ctx: ctx, pod: pod, bot: bot}

	// 1. Default CDP navigation + responsive viewport + bookmark creation.
	out, err := env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"port":          float64(3000),
		"path":          "/app?tab=1",
		"bookmark_name": "Main App",
	})
	if err != nil {
		t.Fatalf("show_preview default: %v", err)
	}
	if !strings.Contains(out, "http://127.0.0.1:3000/app?tab=1") || !strings.Contains(out, `"Main App"`) {
		t.Fatalf("unexpected tool output: %s", out)
	}
	evts := drainEvents(t, ch)
	p, ok := lastShowPreviewPayload(t, evts)
	if !ok {
		t.Fatal("expected show_preview SSE event")
	}
	if p.PodID != pod.ID || p.BotID != bot.ID || p.Port != 3000 || p.Path != "/app?tab=1" || p.Mode != "cdp" || p.ViewportMode != "responsive" || p.BookmarkName != "Main App" || p.BookmarkID == "" {
		t.Fatalf("unexpected show_preview payload: %+v", p)
	}
	firstBMID := p.BookmarkID

	// 2. Device presets: mobile (390x844), tablet (768x1024), laptop (1280x800), desktop (1440x900)
	// set viewport_mode="fixed" and default zoom="fit", reusing the active live port when port is omitted!
	presets := []struct {
		name   string
		w, h   int
		mobile bool
	}{
		{"mobile", 390, 844, true},
		{"tablet", 768, 1024, true},
		{"laptop", 1280, 800, false},
		{"desktop", 1440, 900, false},
	}
	for _, pr := range presets {
		_, err := env.engine.dispatchTool(tc, "show_preview", map[string]any{
			"viewport": pr.name,
		})
		if err != nil {
			t.Fatalf("show_preview preset %s: %v", pr.name, err)
		}
		lastReq, _ := pc.lastCall()
		if lastReq.ViewportMode != "fixed" || lastReq.Width != pr.w || lastReq.Height != pr.h || lastReq.Mobile != pr.mobile {
			t.Fatalf("preset %s drive request = %+v", pr.name, lastReq)
		}
		got, ok := lastShowPreviewPayload(t, drainEvents(t, ch))
		if !ok || got.ViewportMode != "fixed" || got.Width != pr.w || got.Height != pr.h || got.Zoom != "fit" || got.Preset != pr.name || got.Port != 3000 {
			t.Fatalf("preset %s SSE payload = %+v", pr.name, got)
		}
	}

	// 3. Custom width & height + explicit zoom (75%) + zoom-independent screenshot (boolean true) + idempotent bookmark update.
	out, err = env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"port":          3000,
		"path":          "/app?tab=1",
		"width":         1024,
		"height":        640,
		"zoom":          "75%",
		"bookmark_name": "Main App Renamed",
		"screenshot":    true,
		"wait_ms":       25000, // clamped to 5000
	})
	if err != nil {
		t.Fatalf("show_preview custom fixed + screenshot: %v", err)
	}
	lastReq, _ := pc.lastCall()
	if lastReq.Width != 1024 || lastReq.Height != 640 || !lastReq.CaptureScreenshot || lastReq.WaitMS != 5000 {
		t.Fatalf("unexpected drive request: %+v", lastReq)
	}
	evts = drainEvents(t, ch)
	if !containsEventType(evts, "workspace_changed") {
		t.Fatal("expected workspace_changed SSE for screenshot")
	}
	got, ok := lastShowPreviewPayload(t, evts)
	if !ok || got.Width != 1024 || got.Height != 640 || got.Zoom != "75%" || got.BookmarkID != firstBMID || got.ScreenshotPath == "" {
		t.Fatalf("unexpected SSE payload: %+v", got)
	}
	if !strings.Contains(out, "1024x640 PNG") || !strings.Contains(out, "show_file") {
		t.Fatalf("expected screenshot dimensions and show_file hint in output: %s", out)
	}
	bms, _ := env.store.ListPreviewBookmarks(ctx, pod.ID)
	if len(bms) != 1 || bms[0].Name != "Main App Renamed" {
		t.Fatalf("expected bookmark update in place, got %+v", bms)
	}

	// 4. Custom screenshot path (relative to default_cwd) + full_page=true + open=false (headless check: no show_preview SSE!).
	out, err = env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"screenshot": "shots/full.png",
		"full_page":  true,
		"open":       false,
	})
	if err != nil {
		t.Fatalf("show_preview open=false: %v", err)
	}
	if !strings.Contains(out, "/workspace/app/shots/full.png") || !strings.Contains(out, "1024x1280 PNG") {
		t.Fatalf("unexpected full_page output: %s", out)
	}
	evts = drainEvents(t, ch)
	if containsEventType(evts, "show_preview") {
		t.Fatal("open=false must not emit show_preview SSE")
	}
	if !containsEventType(evts, "workspace_changed") {
		t.Fatal("expected workspace_changed SSE even when open=false")
	}

	// 5. iframe mode without screenshot emits show_preview with mode="iframe".
	_, err = env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"port": 5173,
		"path": "/docs",
		"mode": "iframe",
		"zoom": 90,
	})
	if err != nil {
		t.Fatalf("show_preview iframe: %v", err)
	}
	got, ok = lastShowPreviewPayload(t, drainEvents(t, ch))
	if !ok || got.Mode != "iframe" || got.Port != 5173 || got.Path != "/docs" || got.Zoom != "90" {
		t.Fatalf("unexpected iframe payload: %+v", got)
	}
}

func TestShowPreviewValidationAndLockedPod(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-sec", "sec")
	pod.Encrypted = true
	bot := env.addBot("bot-sec", pod.ID, "secbot")

	locked := false
	env.engine.deps.IsPodLocked = func(p model.Pod) bool {
		return p.Encrypted && locked
	}
	pc := newFakePreviewController(env.hub)
	env.engine.SetPreviewController(pc)

	ch, unsub := env.hub.Subscribe()
	defer unsub()
	tc := &toolCtx{ctx: ctx, pod: pod, bot: bot}

	badCases := []struct {
		name string
		args map[string]any
	}{
		{"no port and no active session", map[string]any{}},
		{"port zero", map[string]any{"port": 0}},
		{"port too high", map[string]any{"port": 70000}},
		{"non-int port", map[string]any{"port": "3000"}},
		{"relative path", map[string]any{"port": 3000, "path": "index.html"}},
		{"external authority path", map[string]any{"port": 3000, "path": "//evil.example/x"}},
		{"backslash path", map[string]any{"port": 3000, "path": `/\evil`}},
		{"reserved preview path", map[string]any{"port": 3000, "path": "/__ratchet_preview/enter"}},
		{"bad mode", map[string]any{"port": 3000, "mode": "popup"}},
		{"bad preset", map[string]any{"port": 3000, "viewport": "watch"}},
		{"width too small", map[string]any{"port": 3000, "width": 100, "height": 400}},
		{"height too big", map[string]any{"port": 3000, "width": 800, "height": 5000}},
		{"width without height", map[string]any{"port": 3000, "width": 800}},
		{"bad zoom", map[string]any{"port": 3000, "zoom": "huge"}},
		{"screenshot outside workspace", map[string]any{"port": 3000, "screenshot": "/tmp/x.png"}},
		{"screenshot dotdot", map[string]any{"port": 3000, "screenshot": "/workspace/../etc/x.png"}},
		{"screenshot ratchet dir", map[string]any{"port": 3000, "screenshot": "/workspace/.ratchet/x.png"}},
		{"screenshot non-png", map[string]any{"port": 3000, "screenshot": "/workspace/x.jpg"}},
		{"control char bookmark", map[string]any{"port": 3000, "bookmark_name": "bad\nname"}},
		{"iframe without port", map[string]any{"mode": "iframe"}},
		{"iframe default internal cdp port 9222", map[string]any{"port": 9222, "mode": "iframe"}},
		{"iframe active ephemeral cdp port", map[string]any{"port": 43210, "mode": "iframe"}},
		{"cdp active ephemeral cdp port", map[string]any{"port": 43210, "mode": "cdp"}},
	}
	for _, c := range badCases {
		if _, err := env.engine.dispatchTool(tc, "show_preview", c.args); err == nil {
			t.Errorf("%s: expected validation error, got nil", c.name)
		}
		if evts := drainEvents(t, ch); len(evts) != 0 {
			t.Errorf("%s: emitted unexpected SSE events on error: %+v", c.name, evts)
		}
	}

	// Lock the encrypted Pod: show_preview must fail closed with ErrPodLocked,
	// never drive CDP, never write bookmarks, and emit zero SSE events.
	locked = true
	_, callsBefore := pc.lastCall()
	_, err := env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"port":          3000,
		"path":          "/secret",
		"bookmark_name": "Top Secret",
		"screenshot":    true,
	})
	if !errors.Is(err, model.ErrPodLocked) {
		t.Fatalf("locked pod err = %v, want ErrPodLocked", err)
	}
	_, callsAfter := pc.lastCall()
	if callsAfter != callsBefore {
		t.Fatalf("PreviewController called %d times on locked Pod", callsAfter-callsBefore)
	}
	if bms, _ := env.store.ListPreviewBookmarks(ctx, pod.ID); len(bms) != 0 {
		t.Fatalf("locked Pod wrote bookmarks: %+v", bms)
	}
	if evts := drainEvents(t, ch); len(evts) != 0 {
		t.Fatalf("locked Pod emitted SSE events: %+v", evts)
	}
}
