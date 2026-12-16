package actor

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestShowPreviewEvalJSWaitMSAndConsoleErrors(t *testing.T) {
	env, ctx := newTestEnv(t)
	pod := env.addPod("pod-eval", "eval")
	bot := env.addBot("bot-eval", pod.ID, "verifier")
	bot.DefaultCwd = "/workspace"

	// 1. Verify show_preview tool definition exposes eval_js and wait_ms with updated description.
	defs := env.engine.toolDefinitions(pod, bot)
	var showDef *model.ToolDefinition
	for i := range defs {
		if defs[i].Function.Name == "show_preview" {
			showDef = &defs[i]
			break
		}
	}
	if showDef == nil {
		t.Fatal("show_preview missing from toolDefinitions")
	}
	for _, wantDesc := range []string{"console_errors", "eval_js", "wait_ms"} {
		if !strings.Contains(showDef.Function.Description, wantDesc) {
			t.Fatalf("show_preview description %q missing %q", showDef.Function.Description, wantDesc)
		}
	}
	props, _ := showDef.Function.Parameters["properties"].(map[string]any)
	evalProp, ok := props["eval_js"].(map[string]any)
	if !ok || evalProp["type"] != "string" {
		t.Fatalf("eval_js schema = %+v, want string property", props["eval_js"])
	}
	waitProp, ok := props["wait_ms"].(map[string]any)
	if !ok || waitProp["type"] != "integer" {
		t.Fatalf("wait_ms schema = %+v, want integer property", props["wait_ms"])
	}

	pc := newFakePreviewController(env.hub)
	env.engine.SetPreviewController(pc)

	ch, unsub := env.hub.Subscribe()
	defer unsub()

	tc := &toolCtx{ctx: ctx, pod: pod, bot: bot}

	// 2. Successful eval_js + wait_ms + screenshot + zero console_errors.
	pc.evalFunc = func(expr string) (string, string) {
		if expr == "window.__webglState" {
			return `{"hasProg":true,"fps":60,"status":"running"}`, ""
		}
		return `"ok"`, ""
	}
	out, err := env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"port":       8080,
		"path":       "/shader",
		"wait_ms":    350,
		"eval_js":    "window.__webglState",
		"screenshot": true,
	})
	if err != nil {
		t.Fatalf("show_preview with eval_js: %v", err)
	}
	lastReq, _ := pc.lastCall()
	if lastReq.Port != 8080 || lastReq.Path != "/shader" || lastReq.WaitMS != 350 || lastReq.EvalJS != "window.__webglState" || !lastReq.CaptureScreenshot {
		t.Fatalf("unexpected DrivePodPreview request: %+v", lastReq)
	}
	if !strings.Contains(out, `eval_result: {"hasProg":true,"fps":60,"status":"running"}`) {
		t.Fatalf("missing eval_result in tool output:\n%s", out)
	}
	if strings.Contains(out, "eval_error:") || strings.Contains(out, "console_errors") {
		t.Fatalf("unexpected eval_error or console_errors when none occurred:\n%s", out)
	}
	if !strings.Contains(out, "Saved screenshot:") {
		t.Fatalf("missing screenshot line in tool output:\n%s", out)
	}
	_ = drainEvents(t, ch)

	// 3. eval_error + console_errors + screenshot (non-fatal eval failure still returns screenshot & console_errors).
	pc.consoleErrors = []string{
		"WebGL: INVALID_OPERATION: useProgram: program not valid",
		"Uncaught ReferenceError: uTimeLoc is not defined (http://127.0.0.1:8080/app.js:42:9)",
	}
	pc.evalFunc = func(expr string) (string, string) {
		return "", "TypeError: Cannot read properties of null (reading 'getParameter')"
	}
	out, err = env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"eval_js":    "gl.getParameter(gl.VERSION)",
		"screenshot": "/workspace/screenshots/broken-shader.png",
		"wait_ms":    -250, // clamped to 0
		"open":       false,
	})
	if err != nil {
		t.Fatalf("show_preview with eval_error: %v", err)
	}
	lastReq, _ = pc.lastCall()
	if lastReq.WaitMS != 0 || lastReq.EvalJS != "gl.getParameter(gl.VERSION)" {
		t.Fatalf("expected WaitMS=0 and EvalJS forwarded, got %+v", lastReq)
	}
	for _, want := range []string{
		"Saved screenshot: /workspace/screenshots/broken-shader.png",
		"eval_error: TypeError: Cannot read properties of null (reading 'getParameter')",
		"console_errors (2):",
		"- WebGL: INVALID_OPERATION: useProgram: program not valid",
		"- Uncaught ReferenceError: uTimeLoc is not defined (http://127.0.0.1:8080/app.js:42:9)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("tool output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "eval_result:") {
		t.Fatalf("unexpected eval_result when eval_js threw:\n%s", out)
	}
	_ = drainEvents(t, ch)

	// 4. eval_js forces live Chrome ("cdp") mode even if mode="iframe" was passed, and clamps wait_ms > 5000 -> 5000.
	pc.consoleErrors = nil
	pc.evalFunc = func(string) (string, string) { return "42", "" }
	out, err = env.engine.dispatchTool(tc, "show_preview", map[string]any{
		"port":    5173,
		"path":    "/spa",
		"mode":    "iframe",
		"eval_js": "21 * 2",
		"wait_ms": 9999,
	})
	if err != nil {
		t.Fatalf("show_preview eval_js forcing cdp mode: %v", err)
	}
	lastReq, _ = pc.lastCall()
	if lastReq.Mode != "cdp" || lastReq.WaitMS != 5000 || lastReq.EvalJS != "21 * 2" {
		t.Fatalf("expected Mode='cdp', WaitMS=5000, EvalJS='21 * 2', got %+v", lastReq)
	}
	if !strings.Contains(out, "cdp mode") || !strings.Contains(out, "eval_result: 42") {
		t.Fatalf("unexpected output when eval_js forced cdp mode:\n%s", out)
	}
	ssePayload, ok := lastShowPreviewPayload(t, drainEvents(t, ch))
	if !ok || ssePayload.Mode != "cdp" {
		t.Fatalf("expected show_preview SSE in cdp mode, got ok=%v payload=%+v", ok, ssePayload)
	}

	// 5. Validation: non-string eval_js, oversize eval_js (> 16 KiB), and non-integer wait_ms rejected.
	for _, bad := range []struct {
		name string
		args map[string]any
	}{
		{"non-string eval_js", map[string]any{"port": 8080, "eval_js": 123}},
		{"oversize eval_js", map[string]any{"port": 8080, "eval_js": strings.Repeat("a", 16*1024+1)}},
		{"non-int wait_ms", map[string]any{"port": 8080, "wait_ms": "500"}},
		{"fractional wait_ms", map[string]any{"port": 8080, "wait_ms": 12.5}},
	} {
		if _, err := env.engine.dispatchTool(tc, "show_preview", bad.args); err == nil {
			t.Errorf("%s: expected error, got nil", bad.name)
		}
	}
}
