// node --test web/bash-summary.test.mjs — unit tests for summarizeBashCommand & toolSummary
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";
import vm from "node:vm";

const here = dirname(fileURLToPath(import.meta.url));
const appJS = readFileSync(join(here, "app.js"), "utf8");

const tsStart = appJS.indexOf("function toolIcon(name)");
const tsEnd = appJS.indexOf("// Pair assistant tool_calls");
assert.ok(tsStart >= 0 && tsEnd > tsStart, "failed to slice toolIcon..toolSummary from web/app.js");

const sandbox = {
  splitShowFilePathTarget: (path, startLine, endLine, anchor) => ({ path, startLine, endLine, anchor }),
  normalizePodPreviewPath: (p) => p,
};
vm.createContext(sandbox);
vm.runInContext(appJS.slice(tsStart, tsEnd), sandbox);

test("extracts primary command past leading exports and strips 2>&1 | tail -25", () => {
  const cmd = `export PATH="/workspace/d.rymcg.tech/_scripts/user:$PATH"; export DRT_ENV_DIR="\${HOME}/.local/share/d.rymcg.tech/env"\nd.rymcg.tech make forgejo install 2>&1 | tail -25`;
  assert.equal(sandbox.summarizeBashCommand(cmd), "d.rymcg.tech make forgejo install");
  assert.equal(
    sandbox.toolSummary("bash", JSON.stringify({ command: cmd })),
    "bash — d.rymcg.tech make forgejo install"
  );
});

test("skips set/cd/source/comments, unwraps inline env/subshells/bash -lc, and strips output noise", () => {
  assert.equal(
    sandbox.summarizeBashCommand(
      `set -euo pipefail\ncd /workspace/projects/app && FOO="a;b" BAR=1 npm run build 2>&1 | head -n 40`
    ),
    "npm run build"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`(cd /workspace/repo && git status -sb) 2>/dev/null || true`),
    "git status -sb"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`(\n  # move to repo\n  cd /workspace/repo\n  go test ./...\n) 2>&1 | tail -50`),
    "go test ./..."
  );
  assert.equal(
    sandbox.summarizeBashCommand(`# check running containers\nexport DOCKER_CONTEXT=prod\ndocker ps --format '{{.Names}}'`),
    "docker ps --format '{{.Names}}'"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`bash -lc 'export PATH="$HOME/.local/bin:$PATH"; forgejo --version'`),
    "forgejo --version"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`sleep 3 && curl -fsS http://127.0.0.1:8080/healthz`),
    "curl -fsS http://127.0.0.1:8080/healthz"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`cd /workspace/app && nohup stdbuf -oL python3 -m http.server 8000 >/dev/null 2>&1 & sleep 1`),
    "python3 -m http.server 8000 &"
  );
});

test("handles heredocs, nested $(...) quotes, guards, loops, and setup-only fallbacks", () => {
  assert.equal(
    sandbox.summarizeBashCommand(`cat <<'EOF' > /workspace/etc/services.toml\n[[service]]\nname = "web"\nEOF`),
    "cat <<'EOF' > /workspace/etc/services.toml"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`python3 <<'PY'\nimport sqlite3\nprint("ok")\nPY`),
    "python3 <<'PY'"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`cat <<EOF | kubectl apply -f - 2>&1 | tail -20\napiVersion: v1\nkind: Namespace\nEOF`),
    "cat <<EOF | kubectl apply -f -"
  );
  // Preserves active `tail -f` log following
  assert.equal(
    sandbox.summarizeBashCommand(`tail -n0 -f /workspace/app.log | grep --line-buffered ERROR`),
    "tail -n0 -f /workspace/app.log | grep --line-buffered ERROR"
  );
  // Nested quotes inside $(...)
  assert.equal(
    sandbox.summarizeBashCommand(`export FOO="$(awk -F";" "{print \\$1}" /tmp/f)"; pytest -q`),
    "pytest -q"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`TOKEN="$(cat "/tmp/my token")" curl -fsS https://api.example.com/v1`),
    "curl -fsS https://api.example.com/v1"
  );
  // Shell profile guards
  assert.equal(
    sandbox.summarizeBashCommand(`[ -f ~/.profile ] && . ~/.profile\nd.rymcg.tech status`),
    "d.rymcg.tech status"
  );
  assert.equal(
    sandbox.summarizeBashCommand(
      `if [ -f "$HOME/.env" ]; then\n  set -a\n  source "$HOME/.env"\n  set +a\nfi\ncargo test --workspace 2>&1 | tail -n 30`
    ),
    "cargo test --workspace"
  );
  // Loops remain intact and `dd if=...` / `echo done` never false-trigger compound tracking
  assert.equal(
    sandbox.summarizeBashCommand(`export PATH="/workspace/bin:$PATH"\nfor f in *.go; do gofmt -w "$f"; done`),
    `for f in *.go; do gofmt -w "$f"; done`
  );
  assert.equal(
    sandbox.summarizeBashCommand(`export TMP=/tmp\ndd if=/dev/zero of=/tmp/blob bs=1M count=4 2>/dev/null; ls -lh /tmp/blob`),
    "dd if=/dev/zero of=/tmp/blob bs=1M count=4"
  );
  assert.equal(
    sandbox.summarizeBashCommand(`case "$mode" in a) esac; make deploy`),
    `case "$mode" in a) esac`
  );
  // Pure setup fallbacks
  assert.equal(sandbox.summarizeBashCommand(`export FOO=bar`), "export FOO=bar");
  assert.equal(sandbox.summarizeBashCommand(`set -e\ncd /workspace/projects`), "cd /workspace/projects");
  assert.equal(sandbox.summarizeBashCommand(`sleep 5`), "sleep 5");
  assert.equal(sandbox.toolSummary("bash", JSON.stringify({ command: "   " })), "bash");
});

test("monitor fallback command uses summarizeBashCommand", () => {
  const cmd = `export PATH="/workspace/bin:$PATH"\nuntil curl -fsS http://127.0.0.1:3000/healthz >/dev/null 2>&1; do sleep 2; done`;
  assert.equal(
    sandbox.toolSummary("monitor", JSON.stringify({ command: cmd })),
    "monitor — until curl -fsS http://127.0.0.1:3000/healthz >/dev/null 2>…"
  );
});
