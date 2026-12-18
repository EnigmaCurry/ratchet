package ui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The Files delete, rename and move requests, sent through the real api()
// helper, must reach the server as a JSON object its strict decoder accepts
// (no unknown fields, no trailing data): not as a JSON string holding JSON.
func TestWorkspaceOpsRequestBodiesDecodeStrictly(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d", rec.Code)
	}
	appJS := rec.Body.String()
	nodeBin := findNodeBinary()
	if nodeBin == "" {
		t.Skip("node binary not available for the workspace ops body VM test")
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
	code := strings.Join([]string{
		"let pendingWsModalOp = null;",
		slice("async function api(path, opts = {})", "// In fido auth mode a 401"),
		slice("async function confirmWorkspaceDelete()", "function openWorkspaceRenameModal("),
		slice("async function submitWorkspaceRename(form)", "function openWorkspaceMoveModal("),
		slice("async function confirmWorkspaceMove()", "function remapWorkspacePath("),
	}, "\n")

	script := `
const vm = require("node:vm");
const sent = [];
const sb = {
  state: {},
  fetch: async (path, init) => {
    sent.push({ path, body: init.body });
    return { ok: true, status: 200, text: async () => "{}" };
  },
  $: () => null,
  closeModal() {}, toast() {}, showWorkspaceModalError() {},
  reconcileWorkspaceAfterDelete: async () => {}, reconcileWorkspaceAfterRelocate: async () => {},
  parentDir: (p) => p.slice(0, p.lastIndexOf("/")) || "/workspace",
  TextEncoder,
};
vm.createContext(sb);
vm.runInContext(process.env.SEC_CODE, sb);
const run = (src) => vm.runInContext(src, sb);
(async () => {
  run('pendingWsModalOp = { kind: "delete", podId: "p1", paths: ["/workspace/a", "/workspace/b"], inFlight: false }');
  await run("confirmWorkspaceDelete()");
  run('pendingWsModalOp = { kind: "rename", podId: "p1", path: "/workspace/a.txt", inFlight: false }');
  sb.__form = { querySelector: () => ({ value: "b.txt" }) };
  await run("submitWorkspaceRename(__form)");
  run('pendingWsModalOp = { kind: "move", podId: "p1", paths: ["/workspace/a"], destDir: "/workspace/docs", inFlight: false }');
  await run("confirmWorkspaceMove()");
  process.stdout.write(JSON.stringify(sent));
})().catch((e) => { console.error(e); process.exit(1); });
`
	cmd := exec.Command(nodeBin, "-e", script)
	cmd.Env = append(os.Environ(), "SEC_CODE="+code)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("workspace ops body VM failed: %v\n%s", err, out)
	}
	var sent []struct {
		Path string `json:"path"`
		Body string `json:"body"`
	}
	if err := json.Unmarshal(out, &sent); err != nil {
		t.Fatalf("decode VM output %q: %v", out, err)
	}
	if len(sent) != 3 {
		t.Fatalf("expected 3 requests, got %d: %s", len(sent), out)
	}
	strict := func(body string, dst any) error {
		dec := json.NewDecoder(bytes.NewReader([]byte(body)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return err
		}
		if dec.More() {
			t.Errorf("trailing data in %q", body)
		}
		return nil
	}

	var del model.WorkspaceDeleteRequest
	if !strings.HasSuffix(sent[0].Path, "/workspace/delete") {
		t.Errorf("first request path = %q", sent[0].Path)
	}
	if err := strict(sent[0].Body, &del); err != nil || strings.Join(del.Paths, ",") != "/workspace/a,/workspace/b" {
		t.Errorf("delete body %q does not decode into WorkspaceDeleteRequest: %v (%+v)", sent[0].Body, err, del)
	}
	var ren model.WorkspaceRenameRequest
	if !strings.HasSuffix(sent[1].Path, "/workspace/rename") {
		t.Errorf("second request path = %q", sent[1].Path)
	}
	if err := strict(sent[1].Body, &ren); err != nil || ren.Path != "/workspace/a.txt" || ren.NewName != "b.txt" {
		t.Errorf("rename body %q does not decode into WorkspaceRenameRequest: %v (%+v)", sent[1].Body, err, ren)
	}
	var mv model.WorkspaceMoveRequest
	if !strings.HasSuffix(sent[2].Path, "/workspace/move") {
		t.Errorf("third request path = %q", sent[2].Path)
	}
	if err := strict(sent[2].Body, &mv); err != nil || strings.Join(mv.Paths, ",") != "/workspace/a" || mv.DestDir != "/workspace/docs" {
		t.Errorf("move body %q does not decode into WorkspaceMoveRequest: %v (%+v)", sent[2].Body, err, mv)
	}
}
