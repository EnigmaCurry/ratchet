package ui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The terminal WebSocket's text messages set the Pod's tmux_active as the
// server says. In particular an "error" for one tile (too many views, a view
// name in the way) keeps tmux_active true when the server reports the Pod's
// tmux still running: forcing it false would turn every other tile off.
func TestTerminalTextMessagesTmuxActive(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: %d", rec.Code)
	}
	appJS := rec.Body.String()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for terminal message VM test")
	}
	const startMarker, endMarker = "function handleTerminalTextMessage(", "function connectPodTerminal("
	s := strings.Index(appJS, startMarker)
	if s < 0 {
		t.Fatalf("app.js missing %q", startMarker)
	}
	e := strings.Index(appJS[s:], endMarker)
	if e <= 0 {
		t.Fatalf("app.js missing %q after %q", endMarker, startMarker)
	}
	section := appJS[s : s+e]

	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const disposed = [];
const toasts = [];
const sandbox = {
  disposeTerminalTile: (id, opts) => disposed.push([id, opts]),
  renderSidebar: () => {},
  rerenderTerminalTile: () => {},
  updateTerminalToolbar: () => {},
  handleTerminalLockedMessage: () => {},
  requestAnimationFrame: () => {},
  toast: (msg, kind) => toasts.push([msg, kind]),
};
vm.createContext(sandbox);
vm.runInContext(process.env.SEC_MSG, sandbox);
const send = (pod, msg) => {
  sandbox.__pod = pod;
  sandbox.__ctrl = { tileId: "t1" };
  sandbox.__data = JSON.stringify(msg);
  vm.runInContext("handleTerminalTextMessage(__pod, __ctrl, __data)", sandbox);
  return sandbox.__ctrl;
};

for (const [still, want] of [[true, true], [false, false], [undefined, false], ["true", false]]) {
  const pod = { id: "p", vm_status: { tmux_active: true } };
  const ctrl = send(pod, { type: "error", message: "too many views", tmux_active: still });
  assert.equal(pod.vm_status.tmux_active, want, "error with tmux_active " + JSON.stringify(still));
  assert.equal(ctrl.errorMsg, "too many views");
}
assert.equal(disposed.at(-1)[1].status, "error");
assert.equal(disposed.at(-1)[1].errorMsg, "too many views");
assert.equal(toasts.at(-1)[0], "too many views");
// An error with no message still says something.
send({ id: "p" }, { type: "error", tmux_active: true });
assert.equal(toasts.at(-1)[0], "Terminal error");

const states = { ready: true, detached: true, exit: false, inactive: false };
for (const [type, want] of Object.entries(states)) {
  const pod = { id: "p", vm_status: { tmux_active: !want } };
  send(pod, { type });
  assert.equal(pod.vm_status.tmux_active, want, type);
}
console.log("ok");
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_MSG="+section)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("terminal message VM test failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "ok") {
		t.Fatalf("unexpected output: %s", out)
	}
}
