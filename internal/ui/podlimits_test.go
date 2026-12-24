package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPodLimitsModuleNodeTests runs web/podlimits.test.mjs (node --test), and checks that
// the embedded app.js shows its hints at the limit fields of the Pod settings, and keeps
// them up to date.
func TestPodLimitsModuleNodeTests(t *testing.T) {
	for path, wants := range map[string][]string{
		"/podlimits.js": {"quota_cpu_cap", "quota_memory_cap_mb"},
		"/app.js": {`from "/podlimits.js";`,
			`<span data-limit-hint="cpu">${esc(limitHint(p, me, "cpu"))}</span>`,
			`<span data-limit-hint="memory">${esc(limitHint(p, me, "memory"))}</span>`,
			"    pod.vm_status = p;\n    syncPodSettingsHints();",         // an event
			"    forgetPreviewOfGonePods();\n    syncPodSettingsHints();", // refreshPods
			"syncLLMGateUI();\n  syncPodSettingsHints();",                 // updateMe
			`"account_quota_updated":
      void refreshMeSilent();`},
	} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d", path, rec.Code)
		}
		for _, want := range wants {
			if !strings.Contains(rec.Body.String(), want) {
				t.Errorf("%s is missing %q", path, want)
			}
		}
	}

	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the podlimits.js node tests")
	}
	testFile, err := filepath.Abs(filepath.Join("..", "..", "web", "podlimits.test.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(nodeBin, "--test", testFile).CombinedOutput(); err != nil {
		t.Fatalf("node --test web/podlimits.test.mjs failed: %v\n%s", err, string(out))
	}
}

// TestAdminUserFormSendsChangedQuotasOnly: a stored quota can be a number that JavaScript
// does not keep, and that the server would refuse as a new one.
func TestAdminUserFormSendsChangedQuotasOnly(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the admin user form test")
	}
	script := slice("async function saveAdminEditUser(form) {", "async function reloadAccountImageSettingsModalBody(") + `
const assert = require("node:assert/strict");
let sent;
const api = async (path, opts) => { sent = opts.body; };
const toast = (text, kind) => assert.equal(kind, "ok", text);
const state = {}, findFormSubmitButton = () => null, openAdminUsersModal = async () => {};
const FormData = class { constructor(form) { this.get = (name) => form.inputs[name]?.value ?? null; } };
const save = async (cpus, memory) => {
  const input = (value, defaultValue) => ({ value, defaultValue });
  const inputs = { username: input("ann", "ann"), role: input("admin", "user"), max_pods: input("3", "3"),
    max_total_cpus: input(cpus, "9999"), max_total_memory_mb: input(memory, "9223372036854776000") };
  await saveAdminEditUser({ dataset: { userId: "u" }, inputs, querySelector: (sel) => inputs[sel.slice(7, -2)] || null });
  assert.equal(sent.role, "admin");
  assert.equal(sent.max_pods, 3);
  return [sent.max_total_cpus, sent.max_total_memory_mb];
};
(async () => {
  assert.deepEqual(await save("9999", "9223372036854776000"), [undefined, undefined]);
  assert.deepEqual(await save("2", "9223372036854776000"), [2, undefined]);
  assert.deepEqual(await save("9999", "1024"), [undefined, 1024]);
  assert.deepEqual(await save("", "0"), [0, 0]);
  console.log("ok");
})().catch((e) => { console.error(e); process.exit(1); });`
	if out, err := exec.Command(nodeBin, "-e", script).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}
