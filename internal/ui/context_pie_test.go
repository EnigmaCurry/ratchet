package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestContextPieModuleNodeTests runs web/context-pie.test.mjs (node --test)
// against the context usage pie's helpers, so `go test ./...` covers it, and
// checks app.js wires the compactor's context_usage into the pie.
func TestContextPieModuleNodeTests(t *testing.T) {
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	appJS := get("/app.js")
	for _, want := range []string{
		`from "/context-pie.js";`,
		"case \"context_usage\":\n      handleContextUsage(ev);",
		"if (live.context_usage) setContextUsage(botId, live.context_usage);",
		"${contextPieHTML(bot)}",
		"      contextPieHTML(bot),\n",
	} {
		if !strings.Contains(appJS, want) {
			t.Errorf("app.js is missing %q", want)
		}
	}
	if !strings.Contains(get("/context-pie.js"), "export function contextUsageView(") {
		t.Error("/context-pie.js is not the pie module")
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the context-pie.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "context-pie.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/context-pie.test.mjs failed: %v\n%s", err, string(out))
	}
}

// TestContextPieSeqMergeWiringVM runs app.js's real setContextUsage and
// contextPieHTML (with the real context-pie.js) in a VM: a newer seq replaces
// the bot's usage, an older or unusable one is dropped (and reported as no
// change, so nothing re-renders), bots keep their own values, and the pie is
// drawn from what was kept.
func TestContextPieSeqMergeWiringVM(t *testing.T) {
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	appJS := get("/app.js")
	pieJS := exportKeywordRE.ReplaceAllString(get("/context-pie.js"), "")
	slice := func(startMarker, endMarker string) string {
		t.Helper()
		s := strings.Index(appJS, startMarker)
		if s < 0 {
			t.Fatalf("app.js missing start marker %q", startMarker)
		}
		e := strings.Index(appJS[s:], endMarker)
		if e <= 0 {
			t.Fatalf("app.js missing end marker %q after %q", endMarker, startMarker)
		}
		return appJS[s : s+e]
	}
	code := slice("const ESC_MAP =", "function num(") + slice("function contextPieHTML(bot)", "function taskStatusPillHTML(")

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the context pie VM test")
	}
	script := filepath.Join(t.TempDir(), "pie.js")
	if err := os.WriteFile(script, []byte(contextPieWiringScript), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(nodeBin, script)
	cmd.Env = append(os.Environ(), "SEC_PIE="+pieJS, "SEC_CODE="+code)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

const contextPieWiringScript = `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const sb = { state: { contextUsage: new Map() } };
vm.createContext(sb);
vm.runInContext(process.env.SEC_PIE + "\n" + process.env.SEC_CODE + "\nthis.setContextUsage = setContextUsage; this.contextPieHTML = contextPieHTML;", sb);
const u = (tokens, seq, extra = {}) => ({ tokens, window: 1000, compact_at: 600, seq, ...extra });

assert.equal(sb.contextPieHTML({ id: "a" }), "", "no usage yet: no pie");
assert.equal(sb.setContextUsage("a", u(100, 5)), true, "first usage is kept");
assert.equal(sb.state.contextUsage.get("a").tokens, 100);
assert.equal(sb.setContextUsage("a", u(900, 4)), false, "an older seq is dropped");
assert.equal(sb.state.contextUsage.get("a").tokens, 100, "older seq leaves the kept usage");
assert.equal(sb.setContextUsage("a", { tokens: 5, window: 0, seq: 9 }), false, "an unusable payload is dropped");
assert.equal(sb.setContextUsage("", u(1, 99)), false, "no bot id: dropped");
assert.equal(sb.setContextUsage("a", u(650, 6)), true, "a newer seq replaces it");
assert.equal(sb.state.contextUsage.get("a").tokens, 650);
assert.equal(sb.setContextUsage("b", u(10, 1)), true, "another bot has its own usage");
assert.equal(sb.state.contextUsage.get("a").tokens, 650, "bot b does not touch bot a");

const pie = sb.contextPieHTML({ id: "a" });
assert.match(pie, /class="ctx-pie due"/, "650 >= compact_at 600: due");
assert.match(pie, /data-bot-id="a"/);
assert.match(pie, /role="img"/);
assert.match(pie, /aria-label="Context 65% — ~650 \/ 1k tokens · compacts at ~600 \(60%\)"/);
assert.match(sb.contextPieHTML({ id: "b" }), /class="ctx-pie ok"/);
console.log("ok");
`
