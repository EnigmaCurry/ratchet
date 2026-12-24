package ui

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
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

// TestAdminUserFormSaves: whatever quotas are stored, the browser sends the form, and only
// the quotas that were edited. One can be a number that JavaScript does not keep, and that
// the server would refuse as a new one.
//
// There is no browser here, so the test takes the fields from the form's markup and applies
// the rule of HTML to their text, exactly and not as doubles, which is what Firefox does: a
// number field is invalid, and nothing is sent, if its value less min is not a multiple of
// step, unless that is "any".
func TestAdminUserFormSaves(t *testing.T) {
	_, slice := appJSForVM(t)
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the admin user form test")
	}
	module, err := filepath.Abs(filepath.Join("..", "..", "web", "podlimits.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := slice("function field(label, inputHTML, hint) {", "function tabBar(") +
		slice("function openAdminEditUserModal(userId) {", "function updateAdminEditUserShareWarn(") +
		slice("async function saveAdminEditUser(form) {", "async function reloadAccountImageSettingsModalBody(") + `
let adminUsersCache = [], markup = "", sent;
const esc = (s) => String(s ?? ""), escAttr = esc, $ = () => null;
const openModal = (title, body) => { markup = body; };
const loadAdminEditUserGrants = async () => {}, openAdminUsersModal = async () => {}, findFormSubmitButton = () => null;
const state = {}, toast = (text, kind) => assert.equal(kind, "ok", text);
const api = async (path, opts) => { sent = JSON.parse(JSON.stringify(opts.body)); };
const FormData = class { constructor(form) { this.get = (name) => form.inputs[name]?.value ?? null; } };

// exact is the number that text says, times 1e30.
function exact(text) {
  const [, sign, whole, part = "", exp = "0"] = /^(-?)([0-9]+)(?:\.([0-9]+))?(?:e([+-]?[0-9]+))?$/.exec(text);
  const zeros = 30 + Number(exp) - part.length;
  assert.ok(zeros >= 0, text);
  return BigInt(sign + whole + part) * 10n ** BigInt(zeros);
}
const valid = (f) => f.step === "any" || (exact(f.value) - exact(f.min)) % exact(f.step ?? "1") === 0n;

// open shows the form for a user with these quotas, as the server's JSON has them.
function open(quotas) {
  adminUsersCache = [JSON.parse('{"id":"u","username":"ann","role":"user",' + quotas + "}")];
  openAdminEditUserModal("u");
  const inputs = { username: { value: "ann", defaultValue: "ann" }, role: { value: "admin" }, disabled: { checked: true } };
  for (const [tag] of markup.matchAll(/<input type="number"[^>]*>/g)) {
    const attr = (name) => new RegExp(" " + name + '="([^"]*)"').exec(tag)?.[1];
    inputs[attr("name")] = { min: attr("min"), step: attr("step"), value: attr("value"), defaultValue: attr("value") };
  }
  return inputs;
}
async function save(inputs) {
  await saveAdminEditUser({ dataset: { userId: "u" }, inputs, querySelector: (sel) => inputs[sel.slice(7, -2)] || null });
  const { max_pods, max_running_pods, max_total_cpus, max_total_memory_mb, ...rest } = sent;
  assert.deepEqual(rest, { username: "ann", role: "admin", disabled: true, allow_private_llm_endpoints: false });
  return Object.fromEntries(Object.entries(sent).filter(([k]) => k.startsWith("max_")));
}

// The check itself: what Firefox refused.
assert.equal(valid({ min: "0", step: "256", value: "9223372036854776000" }), false);
assert.equal(valid({ min: "0", step: "256", value: "1e+30" }), true);
assert.equal(valid({ min: "0", step: "0.5", value: "0.3" }), false);

for (const [name, values] of Object.entries({
  max_total_memory_mb: ["0", "1024", "1000", "67108865", "100000000", "9007199254740993", "4611686018427387904", "9223372036854775807"],
  max_total_cpus: ["0", "2", "2.5", "0.3", "9999", "1000000000.3", "9223372036854775807", "1e300"],
  max_pods: ["0", "3", "9223372036854775807"],
  max_running_pods: ["9223372036854775807"],
})) {
  for (const value of values) {
    const what = name + "=" + value;
    const inputs = open('"' + name + '":' + value);
    assert.equal(Object.values(inputs).filter((f) => f.min).length, 4, "the four quotas");
    for (const [n, f] of Object.entries(inputs)) {
      if (f.min) assert.ok(valid(f), what + ": the browser refuses " + n + " " + JSON.stringify(f));
    }
    assert.equal(Number(inputs[name].value), Number(value), what);
    assert.deepEqual(await save(inputs), {}, what + ": nothing edited");
    inputs[name].value = "4";
    assert.deepEqual(await save(inputs), { [name]: 4 }, what + ": edited");
    inputs[name].value = "";
    assert.deepEqual(await save(inputs), { [name]: 0 }, what + ": emptied");
  }
}
// The usual quotas keep the usual steps.
const usual = open('"max_total_cpus":2.5,"max_total_memory_mb":1024');
assert.deepEqual([usual.max_total_cpus.step, usual.max_total_memory_mb.step], ["0.5", "256"]);
console.log("ok");`
	script = `import assert from "node:assert/strict"; import { stepFor } from ` + strconv.Quote("file://"+module) + ";\n" + script
	if out, err := exec.Command(nodeBin, "--input-type=module", "-e", script).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("%v\n%s", err, out)
	}
}
