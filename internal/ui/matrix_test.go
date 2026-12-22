package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The Matrix UI appears only when the server offers the bridge and only to a
// Pod's owner, warns before a Pod is opted in, and escapes what it shows.
func TestMatrixUIVM(t *testing.T) {
	appJS, slice := appJSForVM(t)
	if !strings.Contains(appJS, "${me && me.matrix_enabled ? `") {
		t.Fatal("the Matrix menu item must depend on matrix_enabled")
	}
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	script := `const assert = require("node:assert/strict");
const state = { me: { user: "u1", matrix_enabled: false } };
const renderMarkdown = (s) => s, unwrapEventContent = (s) => s, fmtShortWhen = () => "", fmtDate = () => "";
` + strings.Join([]string{
		slice("const ESC_MAP", "function esc(s) {"),
		slice("function esc(s) {", "\n}\n") + "\n}\n",
		slice("function escAttr(s) {", "\n}\n") + "\n}\n",
		slice("function field(label, inputHTML, hint) {", "\n}\n") + "\n}\n",
		slice("function renderUserMessage(m) {", "function renderAssistantTurn("),
		slice("function canBridgePodToMatrix(p) {", "async function openMatrixModal("),
		slice("function renderPodMatrix(p, st) {", "// drawPodMatrix redraws"),
	}, "\n") + `
const mine = { id: "p1", owner_user_id: "u1" };
assert.equal(canBridgePodToMatrix(mine), false);
state.me.matrix_enabled = true;
assert.equal(canBridgePodToMatrix(mine), true);
assert.equal(canBridgePodToMatrix({ id: "p2", owner_user_id: "u2" }), false);
assert.equal(canBridgePodToMatrix({}), false);

const base = { enabled: false, linked: true, mxid: "@<b>:example.com", bots: 2, active: 0, left: 0 };
const off = renderPodMatrix(mine, base);
assert.match(off, /stored unencrypted on the homeserver/);
assert.match(off, /without your passkey/);
assert.match(off, /matrix-pod-enable/);
assert.doesNotMatch(off, /<b>:example|privileged|matrix-pod-remove/);
assert.match(renderPodMatrix({ ...mine, privileged: true }, base), /This Pod is privileged/);
assert.doesNotMatch(renderPodMatrix(mine, { ...base, linked: false }), /matrix-pod-enable/);
assert.doesNotMatch(renderPodMatrix(mine, { unavailable: "Encrypted" }), /<button/);
const on = renderPodMatrix(mine, { ...base, enabled: true, provisioned: true, active: 1, left: 1, error: "<x>" });
assert.match(on, /1 of 2 bots connected · you left 1 room\b/);
assert.match(on, /&lt;x&gt;/);
for (const act of ["disable", "invite", "remove"]) assert.match(on, new RegExp("matrix-pod-" + act));

assert.match(renderMatrixAccount({ server_name: "example.com" }), /data-form="matrix-link"/);
assert.match(renderMatrixAccount({ pending_mxid: "@me:example.com", bridge_bot: "@r:example.com" }), /data-form="matrix-verify"/);
assert.match(renderMatrixAccount({ linked: true, mxid: "@me:example.com" }), /matrix-unlink/);
assert.match(renderUserMessage({ content: "x", origin: "matrix" }), /via Matrix/);
assert.doesNotMatch(renderUserMessage({ content: "x" }), /Matrix/);
`
	path := filepath.Join(t.TempDir(), "matrix.cjs")
	if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, path).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
