package ui

import (
	"io/fs"
	"os/exec"
	"strings"
	"testing"
)

func TestBashApprovalUIEmbeddedAndUnitTests(t *testing.T) {
	raw, err := fs.ReadFile(distFS, "dist/bash-approval.js")
	if err != nil {
		t.Fatalf("dist/bash-approval.js missing from embedded UI: %v", err)
	}
	if !strings.Contains(string(raw), "renderBashApprovalCardHTML") {
		t.Fatalf("dist/bash-approval.js missing renderBashApprovalCardHTML")
	}

	appRaw, err := fs.ReadFile(distFS, "dist/app.js")
	if err != nil {
		t.Fatalf("dist/app.js missing: %v", err)
	}
	if !strings.Contains(string(appRaw), "/bash-approval.js") {
		t.Fatalf("dist/app.js does not import /bash-approval.js")
	}

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	cmd := exec.Command(nodePath, "--test", "../../web/bash-approval.test.mjs")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("node --test web/bash-approval.test.mjs failed: %v\n%s", err, string(out))
	}
}

// Keyboard use: removing a rule and redrawing an approval card both destroy the
// focused element, so the focus has to be put somewhere sensible.
func TestBashApprovalKeyboardFocusVM(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available")
	}
	code := slice("function removePodBashApprovalRuleRow(", "function movePodBashApprovalRuleRow(") +
		slice("const BASH_APPROVAL_CONTROLS =", "function handlePodUpdated(")
	script := `
const assert = require("node:assert/strict");
const vm = require("node:vm");
const body = { name: "body" };
const document = { body, activeElement: body, querySelector: () => null };
const mk = (name, extra = {}) => ({ name, disabled: false, focus() { document.activeElement = this; }, ...extra });
let modal = false;
let cleared = 0;
const composer = mk("composer");
const sb = vm.createContext({
  document, console, CSS: { escape: (s) => s }, $: () => null,
  syncPodBashApprovalRuleButtons() {}, clearPodBashApprovalTest() { cleared++; }, isModalOpen: () => modal, findComposerInputForBot: () => composer,
});
vm.runInContext(process.argv[1], sb);

// removing a rule: next row, else previous row, else "Add Rule"
const row = (name) => { const rm = mk("rm-" + name); return { rm, remove() {}, querySelector: () => rm, nextElementSibling: null, previousElementSibling: null }; };
const add = mk("add");
const root = { querySelector: () => add };
const [a, b] = [row("a"), row("b")];
a.nextElementSibling = b; b.previousElementSibling = a;
sb.removePodBashApprovalRuleRow({ closest: () => a }, root);
assert.equal(document.activeElement, b.rm);
sb.removePodBashApprovalRuleRow({ closest: () => b }, root);
assert.equal(document.activeElement, a.rm);
sb.removePodBashApprovalRuleRow({ closest: () => row("only") }, root);
assert.equal(document.activeElement, add);
assert.equal(cleared, 3, "the answer to a tested command goes with the rule");

// approval card
const deny = '[data-action="bash-approval-deny"]';
const btn = mk("deny", { matches: (s) => s === deny, closest: () => ({ dataset: { approvalCard: "A" } }) });
document.activeElement = btn;
assert.equal(sb.focusedBashApprovalControl("A"), deny);
assert.equal(sb.focusedBashApprovalControl("B"), "");
document.querySelector = () => ({ querySelector: (s) => (s === deny ? btn : null) });
document.activeElement = body;
sb.restoreBashApprovalFocus("bot", "A", deny);
assert.equal(document.activeElement, btn, "same control again while the card is open");
document.querySelector = () => ({ querySelector: () => null });
document.activeElement = body;
sb.restoreBashApprovalFocus("bot", "A", deny);
assert.equal(document.activeElement, composer, "message box once the card is closed");
document.activeElement = add;
sb.restoreBashApprovalFocus("bot", "A", deny);
assert.equal(document.activeElement, add, "never steals the focus");
document.activeElement = body;
modal = true;
sb.restoreBashApprovalFocus("bot", "A", deny);
assert.equal(document.activeElement, body, "never reaches behind a dialog");
modal = false;
sb.restoreBashApprovalFocus("bot", "A", "");
assert.equal(document.activeElement, body, "mouse users keep their place");
`
	if out, err := exec.Command(nodeBin, "-e", script, code).CombinedOutput(); err != nil {
		t.Fatalf("approval focus VM test: %v\n%s", err, out)
	}
}
