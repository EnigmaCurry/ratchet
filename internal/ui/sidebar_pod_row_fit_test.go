package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// A crowded Pod row (Privileged, Restart required, the auto-lock countdown,
// a 99+ unread badge) keeps its buttons (>_ + ⚙) visible and in their
// columns at every sidebar width (backlog #71).
//
// What this proves: app.js renders the status (activity, countdown,
// Privileged, Restart required, unread badge) in .pod-status and only the
// three buttons in .pod-pills, each of the two pills with an icon and its
// label; styles.css never shrinks .pod-pills or its buttons, lets
// .pod-status shrink and wrap, gives the name a zero basis (so it gives way
// first), and has the narrow-row rules that turn the two pills into icons.
//
// What it does not prove: it lays nothing out. The columns, the wrapping and
// that no pill is clipped at 288, 230 and 205 px were measured in headless
// Firefox when this was written (backlog #71 report).
func TestSidebarPodRowFitsItsButtons(t *testing.T) {
	h := Handler()
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		return rec.Body.String()
	}
	css := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(get("/styles.css"), "")
	appJS := get("/app.js")

	// decls returns the declarations of the rule whose selector list is
	// exactly sel (whitespace-normalised; later rules override earlier), inside an @container block when
	// inContainer names its container.
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	decls := func(sel, inContainer string) map[string]string {
		t.Helper()
		src := css
		if inContainer != "" {
			i := strings.Index(src, "@container "+inContainer)
			if i < 0 {
				t.Fatalf("styles.css: no @container %s block", inContainer)
			}
			src = src[i:]
			depth, end := 0, -1
			for j, c := range src {
				if c == '{' {
					depth++
				} else if c == '}' {
					depth--
					if depth == 0 {
						end = j
						break
					}
				}
			}
			src = src[strings.Index(src, "{")+1 : end]
		}
		var out map[string]string
		for _, m := range regexp.MustCompile(`([^{};]+)\{([^{}]*)\}`).FindAllStringSubmatch(src, -1) {
			if norm(m[1]) != sel {
				continue
			}
			if out == nil {
				out = map[string]string{}
			}
			for _, d := range strings.Split(m[2], ";") {
				if k, v, ok := strings.Cut(d, ":"); ok {
					out[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
		}
		if out == nil {
			t.Fatalf("styles.css: no rule %q (container %q)", sel, inContainer)
		}
		return out
	}
	expect := func(sel, inContainer string, want map[string]string) {
		t.Helper()
		got := decls(sel, inContainer)
		for k, v := range want {
			if got[k] != v {
				t.Errorf("styles.css %q: %s = %q, want %q", sel, k, got[k], v)
			}
		}
	}
	expect(".pod-row", "", map[string]string{"container": "pod-row / inline-size"})
	expect(".pod-name", "", map[string]string{"flex": "1 1 0", "min-width": "0", "max-width": "max-content"})
	expect(".pod-status", "", map[string]string{"flex-wrap": "wrap", "flex": "0 1 auto", "min-width": "0", "margin-left": "auto"})
	expect(".pod-pills", "", map[string]string{"flex": "0 0 auto"})
	expect(".pod-pills > *", "", map[string]string{"flex": "0 0 auto"})
	if v, ok := decls(".pod-pills", "")["max-width"]; ok {
		t.Errorf("styles.css .pod-pills: max-width %q would let the buttons be squeezed", v)
	}
	expect(".pod-status > .pill:is(.privileged, .restart) > .pill-text", "pod-row", map[string]string{"position": "absolute", "clip-path": "inset(50%)"})
	expect(".pod-status .autolock-glyph", "pod-row", map[string]string{"display": "none"})

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the Pod row render check")
	}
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
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const sandbox = {
  state: { pods: [], closedPods: new Set(["p-full"]), unreadCountByBot: new Map([["b1", 150]]), selectedLockedPodId: null },
  POD_RUNNING_EMOJI: "R", POD_IDLE_EMOJI: "I", POD_LOCKED_EMOJI: "L",
  fmtCPU: () => "0%", fmtBytes: () => "0 B", fmtRelativeUntil: () => "soon", fmtCountdown: () => "14m 12s",
  getPodAutoLockExpiringInfo: (p) => (p.__warn ? { critical: true, pctLabel: "12%", untilIso: "" } : null),
  activePodBots: (p) => p.bots || [], renderBotWithTasks: () => "", podThreads: (p) => p.bots || [], selectedBot: () => null,
};
vm.createContext(sandbox);
vm.runInContext(process.env.SEC_ESC + process.env.SEC_LOCK + process.env.SEC_PILL + process.env.SEC_ROW, sandbox);
const full = { id: "p-full", slug: "full", display_name: "Collapsed Pod", privileged: true, privileged_restart_required: true, __warn: true,
  bots: [{ id: "b1" }], vm_status: { state: "active", tmux_active: false } };
sandbox.state.pods = [full];
sandbox.__p = full;
const html = vm.runInContext("renderPodSection(__p)", sandbox);
const between = (from, to) => {
  const i = html.indexOf(from), j = html.indexOf(to, i + from.length);
  assert.ok(i >= 0 && j > i, "row has " + from + " ... " + to + ": " + html);
  return html.slice(i + from.length, j);
};
const status = between('<span class="pod-status">', '<span class="pod-pills">');
for (const want of ['data-action="open-pod-top"', 'data-action="pod-extend-unlock"', 'class="pill privileged"', 'class="pill restart"', 'pod-unread-badge', ">99+<"]) {
  assert.ok(status.includes(want), ".pod-status holds " + want + ": " + status);
}
const pills = between('<span class="pod-pills">', "</div>");
const buttons = [...pills.matchAll(/<button[^>]*class="icon-btn ([\w-]+)/g)].map((m) => m[1]);
assert.deepEqual(buttons, ["pod-tmux-icon", "pod-add-bot", "pod-settings-btn"], ".pod-pills holds only the three buttons: " + pills);
assert.ok(!/class="pill\b|unread-badge/.test(pills), "no pill or badge among the buttons: " + pills);
for (const cls of ["privileged", "restart"]) {
  const m = status.match(new RegExp('<span class="pill ' + cls + '" title="[^"]+">(<svg class="pill-icon"[^]*?</svg>)<span class="pill-text">([^<]+)</span></span>'));
  assert.ok(m, cls + ": an icon, then its label: " + status);
  assert.ok(m[1].includes('aria-hidden="true"'), cls + ": the icon is hidden from screen readers, the label is read");
}
assert.ok(/<span class="autolock-glyph" aria-hidden="true">⏳<\/span><span data-autolock-countdown-pod="p-full">14m 12s<\/span>/.test(status), "countdown keeps its live span: " + status);
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(),
		"SEC_ESC="+slice("const ESC_MAP =", "function num("),
		"SEC_LOCK="+slice("function isPodLocked(pod)", "// Fully scrub"),
		"SEC_PILL="+slice("function vmPill(vm, pod)", "const SPEAKER_ON_SVG"),
		"SEC_ROW="+slice("function renderPodSection(pod)", "function renderSidebar()"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pod row render check failed: %v\n%s", err, out)
	}
}
