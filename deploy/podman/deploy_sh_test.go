package podman_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// deployTools are what scripts/deploy.sh's reset and destroy need beyond the
// stubbed podman/docker.
var deployTools = append(append([]string{}, baseTools...), "sqlite3", "mktemp", "tar", "sh", "ls")

// composeDirHere, in a label, stands for the deploy/ directory of deployRun's
// own scratch checkout.
const composeDirHere = "@HERE@/deploy"

// deployRun runs scripts/deploy.sh ACTION with an env file holding envFile,
// answering "y" to its confirmation, from a scratch working directory that
// has a no-op deploy/podman/install.sh.
func deployRun(t *testing.T, o cleanRun, envFile, action string) (removed, kept []string, out string, err error) {
	t.Helper()
	cwd := t.TempDir()
	if err := os.MkdirAll(filepath.Join(cwd, "deploy/podman"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "deploy/podman/install.sh"), []byte("exit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := filepath.Join(cwd, ".env")
	if err := os.WriteFile(env, []byte(envFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if o.labels != nil {
		labels := map[string]string{}
		for c, l := range o.labels {
			labels[c] = strings.ReplaceAll(l, "@HERE@", cwd)
		}
		o.labels = labels
	}
	o.script = "../../scripts/deploy.sh"
	o.dir = cwd
	if o.stdin == "" {
		o.stdin = "y\n"
	}
	o.noDataEnv = true
	o.tools = deployTools
	o.env = append(o.env, "ENV_FILE="+env)
	o.args = append([]string{action}, o.args...)
	return runCleanWith(t, o)
}

// dataVolume is a Compose project's ratchet-data volume, found by compose's
// own labels; withDataVolume adds it to a run.
func withDataVolume(o cleanRun, project string) cleanRun {
	name := project + "_ratchet-data"
	o.resources = append(o.resources, res{"volume", name, ""})
	if o.labels == nil {
		o.labels = map[string]string{}
	}
	o.labels[name] = "com.docker.compose.project=" + project + "\ncom.docker.compose.volume=ratchet-data\n"
	return o
}

func expectSet(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	g := set(got)
	for _, w := range want {
		if !g[w] {
			t.Errorf("%s: missing %s (got %v)", what, w, got)
		}
		delete(g, w)
	}
	for extra := range g {
		t.Errorf("%s: unexpected %s", what, extra)
	}
}

// TestDeployComposeDestroySelectsOnlyThisInstance (#134): the Compose destroy
// path selects Pod resources by the instance id and database in the stack's
// ratchet-data volume, not by the ratchet-ws-*/ratchet-pod-*/ratchet-net-*
// prefixes: another instance's and unknown resources survive, crypt helpers
// go before their Pods and firewall sidecars after them.
func TestDeployComposeDestroySelectsOnlyThisInstance(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "default"
		if legacy {
			name = "--legacy"
		}
		t.Run(name, func(t *testing.T) { composeDestroy(t, legacy) })
	}
}

func composeDestroy(t *testing.T, legacy bool) {
	mine, other := "inst-a", "inst-b"
	data := instance(t, mine, [][3]string{{"pod-l", "u1", "leg"}, {"pod-plain", "", "plain"}, {"pod-busy", "u2", "busy"}})
	leg, busy := key("leg", "pod-l"), key("busy", "pod-busy")
	var args []string
	if legacy {
		args = []string{"--legacy"}
	}
	removed, kept, out, err := deployRun(t, withDataVolume(cleanRun{
		args:     args,
		stubData: data,
		resources: []res{
			{"container", "ratchet-pod-a-1", mine}, {"container", "ratchet-fw-a-1", mine}, {"container", "ratchet-crypt-a-1", mine},
			{"network", "ratchet-net-a-1", mine}, {"volume", "ratchet-ws-a-1", mine},
			{"container", "ratchet-pod-" + leg, ""}, {"volume", "ratchet-ws-" + leg, ""}, {"network", "ratchet-net-" + leg, ""},
			{"volume", "ratchet-ws-plain", ""},
			{"volume", "ratchet-ws-" + busy, ""}, {"container", "ratchet-pod-elsewhere", other},
			{"container", "ratchet-pod-b-1", other}, {"volume", "ratchet-ws-b-1", other}, {"network", "ratchet-net-b-1", other},
			{"volume", "ratchet-ws-stranger", ""}, {"container", "ratchet-pod-stranger", ""}, {"network", "ratchet-net-stranger", ""},
		},
		uses: map[string][]string{"ratchet-pod-elsewhere": {"ratchet-ws-" + busy}},
	}, "ratchet"), "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantRemoved := []string{
		"container ratchet-pod-a-1", "container ratchet-fw-a-1", "container ratchet-crypt-a-1",
		"network ratchet-net-a-1", "volume ratchet-ws-a-1",
		"container ratchet-pod-" + leg, "volume ratchet-ws-" + leg, "network ratchet-net-" + leg,
	}
	wantKept := []string{
		"volume ratchet-ws-" + busy, "container ratchet-pod-elsewhere",
		"container ratchet-pod-b-1", "volume ratchet-ws-b-1", "network ratchet-net-b-1",
		"volume ratchet-ws-stranger", "container ratchet-pod-stranger", "network ratchet-net-stranger",
		"volume ratchet_ratchet-data", // compose down -v is stubbed
	}
	// An ownerless Pod's volume is named after its slug alone: only --legacy takes it.
	if legacy {
		wantRemoved = append(wantRemoved, "volume ratchet-ws-plain")
	} else {
		wantKept = append(wantKept, "volume ratchet-ws-plain")
		if !strings.Contains(out, "keeping unlabelled workspace volumes of ownerless Pods") || !strings.Contains(out, "ratchet-ws-plain; pass --legacy") {
			t.Errorf("no note for the ownerless volume:\n%s", out)
		}
	}
	expectSet(t, "removed", removed, wantRemoved...)
	expectSet(t, "kept", kept, wantKept...)
	pos := map[string]int{}
	for i, r := range removed {
		pos[r] = i
	}
	if pos["container ratchet-crypt-a-1"] > pos["container ratchet-pod-a-1"] || pos["container ratchet-fw-a-1"] < pos["container ratchet-pod-a-1"] {
		t.Errorf("teardown order: %v", removed)
	}
	if !strings.Contains(out, "keeping unlabelled volume ratchet-ws-"+busy) {
		t.Errorf("no note for the busy volume:\n%s", out)
	}
	if t.Failed() {
		t.Log(out)
	}
}

// TestDeployComposeResetKeepsTLS: reset removes this instance's Pod resources
// and wipes the data volume except tls/.
func TestDeployComposeResetKeepsTLS(t *testing.T) {
	data := instance(t, "inst-a", [][3]string{{"pod-o", "u1", "owned"}})
	owned := key("owned", "pod-o")
	if err := os.MkdirAll(filepath.Join(data, "tls"), 0o755); err != nil {
		t.Fatal(err)
	}
	removed, kept, out, err := deployRun(t, withDataVolume(cleanRun{
		stubData:  data,
		resources: []res{{"container", "ratchet-pod-a-1", "inst-a"}, {"volume", "ratchet-ws-" + owned, ""}, {"volume", "ratchet-ws-b-1", "inst-b"}},
	}, "ratchet"), "RATCHET_PROJECT_NAME=ratchet\n", "reset")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed, "container ratchet-pod-a-1", "volume ratchet-ws-"+owned)
	expectSet(t, "kept", kept, "volume ratchet-ws-b-1", "volume ratchet_ratchet-data")
	ents, _ := os.ReadDir(data)
	if len(ents) != 1 || ents[0].Name() != "tls" {
		t.Errorf("data volume after reset: %v", ents)
	}
}

// podmanProd makes a production data dir (instance id and database) and a
// dev data dir, for the RATCHET_RUNTIME=podman paths.
func podmanProd(t *testing.T, prodPods, devPods [][3]string, devID string) (prod, dev, envFile string) {
	t.Helper()
	prod = instance(t, "prod-id", prodPods)
	dev = instance(t, devID, devPods)
	return prod, dev, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR=" + prod + "\nRATCHET_DATA_DIR=" + dev + "\n"
}

// TestDeployPodmanResetSelectsOnlyThisInstance (#134): the Quadlet reset
// path takes only the production instance's Pod resources, never the dev
// stack's (labelled or a legacy name the dev database derives).
func TestDeployPodmanResetSelectsOnlyThisInstance(t *testing.T) {
	prod, _, envFile := podmanProd(t,
		[][3]string{{"pod-p-own", "u1", "own"}, {"pod-p-shared", "", "shared"}},
		[][3]string{{"pod-d-shared", "", "shared"}}, "dev-id")
	removed, kept, out, err := deployRun(t, cleanRun{
		resources: []res{
			{"container", "ratchet-pod-p-1", "prod-id"}, {"volume", "ratchet-ws-p-1", "prod-id"}, {"network", "ratchet-net-p-1", "prod-id"},
			{"volume", "ratchet-ws-" + key("own", "pod-p-own"), ""}, {"container", "ratchet-pod-" + key("own", "pod-p-own"), ""},
			{"volume", "ratchet-ws-shared", ""},
			{"container", "ratchet-pod-d-1", "dev-id"}, {"volume", "ratchet-ws-d-1", "dev-id"}, {"network", "ratchet-net-d-1", "dev-id"},
			{"volume", "ratchet-ws-stranger", ""},
		},
	}, envFile, "reset")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed,
		"container ratchet-pod-p-1", "volume ratchet-ws-p-1", "network ratchet-net-p-1",
		"volume ratchet-ws-"+key("own", "pod-p-own"), "container ratchet-pod-"+key("own", "pod-p-own"))
	expectSet(t, "kept", kept,
		"volume ratchet-ws-shared",
		"container ratchet-pod-d-1", "volume ratchet-ws-d-1", "network ratchet-net-d-1",
		"volume ratchet-ws-stranger")
	if !strings.Contains(out, "keeping unlabelled ratchet-ws-shared: the dev stack's database derives the same name") {
		t.Errorf("no note for the dev twin:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(prod, "ratchet.db")); !os.IsNotExist(err) {
		t.Errorf("prod database survived the reset: %v", err)
	}
}

// TestDeployPodmanDestroyExactFixedNames (#134): destroy removes the Quadlet
// stack's fixed names exactly, not every ratchet* container (the old
// '^(ratchet|...' pattern matched any name starting with "ratchet").
func TestDeployPodmanDestroyExactFixedNames(t *testing.T) {
	prod, _, envFile := podmanProd(t, nil, nil, "dev-id")
	removed, kept, out, err := deployRun(t, cleanRun{
		home: installUnit(t, "Volume="+prod+":/data"),
		resources: []res{
			{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}, {"container", "ratchet-socket-proxy", ""},
			{"network", "ratchet-net", ""}, {"network", "ratchet-control", ""}, {"volume", "ratchet-phonon-cache", ""},
			{"container", "ratchet-pod-p-1", "prod-id"},
			{"container", "ratchet-tmuxtest-x", ""}, {"network", "ratchet-net-d-1", "dev-id"}, {"volume", "ratchet-ws-d-1", "dev-id"},
		},
		labels: map[string]string{
			"ratchet":              "PODMAN_SYSTEMD_UNIT=ratchet.service\n",
			"ratchet-phonon":       "PODMAN_SYSTEMD_UNIT=ratchet-phonon.service\n",
			"ratchet-socket-proxy": "PODMAN_SYSTEMD_UNIT=ratchet-socket-proxy.service\n",
		},
	}, envFile, "destroy")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed,
		"container ratchet", "container ratchet-phonon", "container ratchet-socket-proxy",
		"network ratchet-net", "network ratchet-control", "volume ratchet-phonon-cache", "container ratchet-pod-p-1")
	expectSet(t, "kept", kept, "container ratchet-tmuxtest-x", "network ratchet-net-d-1", "volume ratchet-ws-d-1")
}

// TestDeployPodmanRefuses (#134): the Quadlet reset refuses, before removing
// anything, when the dev stack shares the production instance id, when the
// two data dirs nest, and when the data dir is $HOME.
func TestDeployPodmanRefuses(t *testing.T) {
	cases := map[string]func(t *testing.T, home string) string{
		"shared id": func(t *testing.T, home string) string {
			_, _, envFile := podmanProd(t, nil, nil, "prod-id")
			return envFile
		},
		"nested": func(t *testing.T, home string) string {
			prod := instance(t, "prod-id", nil)
			dev := filepath.Join(prod, "dev")
			if err := os.MkdirAll(dev, 0o755); err != nil {
				t.Fatal(err)
			}
			return "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR=" + prod + "\nRATCHET_DATA_DIR=" + dev + "\n"
		},
		"home": func(t *testing.T, home string) string {
			return "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR=" + home + "\n"
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "precious"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			removed, _, out, err := deployRun(t, cleanRun{
				home:      home,
				resources: []res{{"container", "ratchet-pod-p-1", "prod-id"}, {"volume", "ratchet-ws-p-1", "prod-id"}},
			}, setup(t, home), "reset")
			if err == nil || !strings.Contains(out, "refusing") {
				t.Fatalf("not refused: %v\n%s", err, out)
			}
			if len(removed) != 0 {
				t.Errorf("removed %v before refusing", removed)
			}
			if _, err := os.Stat(filepath.Join(home, "precious")); err != nil {
				t.Errorf("home touched: %v", err)
			}
		})
	}
}

// TestDeployPodmanDestroyKeepsDevControlPlane (S1, the reviewer's probe P2):
// with prod installed but stopped and a dev.sh stack running, the fixed-name
// containers are dev.sh's (no PODMAN_SYSTEMD_UNIT label), so the Quadlet
// destroy leaves them.
func TestDeployPodmanDestroyKeepsDevControlPlane(t *testing.T) {
	_, _, envFile := podmanProd(t, nil, nil, "dev-id")
	removed, kept, out, err := deployRun(t, cleanRun{
		resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}, {"container", "ratchet-socket-proxy", ""}},
	}, envFile, "destroy")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(removed) != 0 {
		t.Errorf("removed the dev stack's containers: %v\n%s", removed, out)
	}
	expectSet(t, "kept", kept, "container ratchet", "container ratchet-phonon", "container ratchet-socket-proxy")
	if !strings.Contains(out, "keeping container ratchet: not managed by Quadlet") {
		t.Errorf("no note:\n%s", out)
	}
}

// TestDeployOwnerlessLegacyNeedsFlag (S2, the reviewer's probe P5): an
// unlabelled ownerless Pod's workspace volume is named after the slug alone,
// so another stack on the host (another compose project, a dev stack in
// another clone) can have the same name. Compose and Quadlet reset/destroy
// keep it, listing it, unless --legacy is passed.
func TestDeployOwnerlessLegacyNeedsFlag(t *testing.T) {
	for _, runtime := range []string{"compose", "podman"} {
		for _, legacy := range []bool{false, true} {
			name := runtime
			var args []string
			if legacy {
				name += " --legacy"
				args = []string{"--legacy"}
			}
			t.Run(name, func(t *testing.T) {
				o := cleanRun{args: args, resources: []res{{"volume", "ratchet-ws-shared", ""}}}
				envFile := "RATCHET_PROJECT_NAME=staging\n"
				if runtime == "compose" {
					o.stubData = instance(t, "inst-a", [][3]string{{"pod-a", "", "shared"}})
					o = withDataVolume(o, "staging")
				} else {
					prod := instance(t, "prod-id", [][3]string{{"pod-a", "", "shared"}})
					envFile = "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR=" + prod + "\n"
				}
				removed, _, out, err := deployRun(t, o, envFile, "destroy")
				if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				got := set(removed)["volume ratchet-ws-shared"]
				if got != legacy {
					t.Errorf("legacy=%v: removed=%v\n%s", legacy, removed, out)
				}
				if !legacy && !strings.Contains(out, "ratchet-ws-shared; pass --legacy to remove them too") {
					t.Errorf("no note:\n%s", out)
				}
			})
		}
	}
}

// TestDeployComposeRefusesUnreadableVolume (N3): when the ratchet-data volume
// exists but the instance id and database cannot be read from it, destroy
// refuses before compose down -v deletes them (which would orphan this
// instance's Pods); --force goes ahead without removing Pod resources. With
// no volume at all there is nothing to lose and it goes ahead.
func TestDeployComposeRefusesUnreadableVolume(t *testing.T) {
	data := instance(t, "inst-a", nil)
	base := withDataVolume(cleanRun{stubData: data, env: []string{"STUB_RUN_FAIL=1"},
		resources: []res{{"container", "ratchet-pod-a-1", "inst-a"}}}, "ratchet")

	removed, _, out, err := deployRun(t, base, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err == nil || !strings.Contains(out, "Refusing to destroy") || !strings.Contains(out, "--force") {
		t.Fatalf("not refused: %v\n%s", err, out)
	}
	if len(removed) != 0 {
		t.Errorf("removed %v before refusing", removed)
	}

	forced := base
	forced.args = []string{"--force"}
	removed, kept, out, err := deployRun(t, forced, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err != nil || !strings.Contains(out, "without it no Pod containers, networks, workspaces or images would be removed") || !strings.Contains(out, "--force: going ahead") {
		t.Fatalf("--force: %v\n%s", err, out)
	}
	if len(removed) != 0 || !set(kept)["container ratchet-pod-a-1"] {
		t.Errorf("--force removed %v, kept %v", removed, kept)
	}

	lsFail := base
	lsFail.env = []string{"STUB_VOLUME_LS_FAIL=1"}
	removed, _, out, err = deployRun(t, lsFail, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err == nil || !strings.Contains(out, "cannot list the ratchet project's volumes") || len(removed) != 0 {
		t.Errorf("volume ls failure not refused: %v, removed %v\n%s", err, removed, out)
	}

	removed, _, out, err = deployRun(t, cleanRun{stubData: data, resources: []res{{"container", "ratchet-pod-a-1", "inst-a"}}},
		"RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err != nil || !strings.Contains(out, "no ratchet-data volume for project ratchet") || len(removed) != 0 {
		t.Errorf("no volume: %v, removed %v\n%s", err, removed, out)
	}
}

// TestDeployComposeDataVolumeLookup (R1, R2): two volumes carrying the
// project's ratchet-data labels are ambiguous, so reset/destroy refuse
// (--force goes ahead without removing Pod resources); with no labelled
// volume, compose's exact name PROJECT_ratchet-data is used.
func TestDeployComposeDataVolumeLookup(t *testing.T) {
	data := instance(t, "inst-a", nil)
	pod := []res{{"container", "ratchet-pod-a-1", "inst-a"}}

	two := withDataVolume(cleanRun{stubData: data, resources: pod}, "ratchet")
	two.resources = append(two.resources, res{"volume", "copy_ratchet-data", ""})
	two.labels["copy_ratchet-data"] = two.labels["ratchet_ratchet-data"]
	removed, _, out, err := deployRun(t, two, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err == nil || !strings.Contains(out, "2 volumes carry the ratchet project's ratchet-data labels") || len(removed) != 0 {
		t.Errorf("two labelled volumes not refused: %v, removed %v\n%s", err, removed, out)
	}
	two.args = []string{"--force"}
	removed, _, out, err = deployRun(t, two, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err != nil || !strings.Contains(out, "without it no Pod containers, networks, workspaces or images would be removed") || !strings.Contains(out, "--force: going ahead") || len(removed) != 0 {
		t.Errorf("two labelled volumes with --force: %v, removed %v\n%s", err, removed, out)
	}

	byName := cleanRun{stubData: data, resources: append(pod, res{"volume", "ratchet_ratchet-data", ""})}
	removed, _, out, err = deployRun(t, byName, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed (exact name)", removed, "container ratchet-pod-a-1")
}

func TestDotenvLoadAllowlistAndCRLF(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, "test.env")
	// Use CRLF line endings to verify both allowlist filtering and CR stripping.
	content := strings.Join([]string{
		`RATCHET_AUTH_MODE="fido"`,
		`RATCHET_MATRIX_ENABLED=true`,
		`COMPOSE_PROFILES=tts,transcribe`,
		`DOCKER_BUILDKIT=1`,
		`BUILDKIT_PROGRESS=plain`,
		`TZ=UTC`,
		`HTTP_PROXY=http://proxy.example:8080`,
		`HTTPS_PROXY=https://proxy.example:8443`,
		`NO_PROXY=localhost,127.0.0.1`,
		`http_proxy=http://lower.example:8080`,
		`https_proxy=https://lower.example:8443`,
		`no_proxy=localhost`,
		`HF_TOKEN='hf-single'`,
		`COMPOSE_FILE=/tmp/blocked-compose.yml`,
		`COMPOSE_PROJECT_NAME=blocked-proj`,
		`PATH=/tmp/blocked-path`,
		`LD_PRELOAD=/tmp/blocked-secret-value`,
	}, "\r\n") + "\r\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	dotenvScript, err := filepath.Abs("../lib/dotenv.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-euo", "pipefail", "-c", `
source "$1"
dotenv_load "$2"
for k in RATCHET_AUTH_MODE RATCHET_MATRIX_ENABLED COMPOSE_PROFILES DOCKER_BUILDKIT BUILDKIT_PROGRESS TZ HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy HF_TOKEN COMPOSE_FILE COMPOSE_PROJECT_NAME; do
    printf '%s=%s\n' "$k" "${!k-<unset>}"
done
`, "bash", dotenvScript, envPath)
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err != nil {
		t.Fatalf("dotenv_load failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"RATCHET_AUTH_MODE=fido\n",
		"RATCHET_MATRIX_ENABLED=true\n",
		"COMPOSE_PROFILES=tts,transcribe\n",
		"DOCKER_BUILDKIT=1\n",
		"BUILDKIT_PROGRESS=plain\n",
		"TZ=UTC\n",
		"HTTP_PROXY=http://proxy.example:8080\n",
		"HTTPS_PROXY=https://proxy.example:8443\n",
		"NO_PROXY=localhost,127.0.0.1\n",
		"http_proxy=http://lower.example:8080\n",
		"https_proxy=https://lower.example:8443\n",
		"no_proxy=localhost\n",
		"HF_TOKEN=hf-single\n",
		"COMPOSE_FILE=<unset>\n",
		"COMPOSE_PROJECT_NAME=<unset>\n",
		"ignoring disallowed environment key COMPOSE_FILE",
		"ignoring disallowed environment key COMPOSE_PROJECT_NAME",
		"ignoring disallowed environment key PATH",
		"ignoring disallowed environment key LD_PRELOAD",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "blocked-secret-value") {
		t.Errorf("disallowed key warning leaked value:\n%s", out)
	}
}

// TestDeployVaultResetRestarts: the server is restarted when Pods can have been deleted, also
// if others could not be (exit status 3 of `ratchet vault-reset`), and the status is passed on.
func TestDeployVaultResetRestarts(t *testing.T) {
	for _, runtime := range []string{"podman", "docker"} {
		for status, restarts := range map[int]bool{0: true, 1: false, 2: false, 3: true, 125: false} {
			t.Run(fmt.Sprintf("%s, %d", runtime, status), func(t *testing.T) {
				_, _, out, err := deployRun(t, cleanRun{env: []string{fmt.Sprintf("STUB_EXEC_RC=%d", status)}, args: []string{"-yes"}},
					"RATCHET_RUNTIME="+runtime+"\n", "vault-reset")
				got := 0
				var exit *exec.ExitError
				if errors.As(err, &exit) {
					got = exit.ExitCode()
				} else if err != nil {
					t.Fatal(err)
				}
				if got != status || !strings.Contains(out, "vault-reset -yes") || strings.Contains(out, " restart ratchet") != restarts {
					t.Errorf("exit status %d, output:\n%s", got, out)
				}
			})
		}
	}
}
