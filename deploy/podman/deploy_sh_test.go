package podman_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// deployTools are what scripts/deploy.sh's reset and destroy need beyond the
// stubbed podman/docker.
var deployTools = append(append([]string{}, baseTools...), "sqlite3", "find", "mktemp", "tar", "sh", "ls")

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
	o.script = "../../scripts/deploy.sh"
	o.dir = cwd
	o.stdin = "y\n"
	o.noDataEnv = true
	o.tools = deployTools
	o.env = append(o.env, "ENV_FILE="+env)
	o.args = []string{action}
	return runCleanWith(t, o)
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
	mine, other := "inst-a", "inst-b"
	data := instance(t, mine, [][3]string{{"pod-l", "u1", "leg"}, {"pod-plain", "", "plain"}, {"pod-busy", "", "busy"}})
	leg := key("leg", "pod-l")
	removed, kept, out, err := deployRun(t, cleanRun{
		stubData: data,
		resources: []res{
			{"container", "ratchet-pod-a-1", mine}, {"container", "ratchet-fw-a-1", mine}, {"container", "ratchet-crypt-a-1", mine},
			{"network", "ratchet-net-a-1", mine}, {"volume", "ratchet-ws-a-1", mine},
			{"container", "ratchet-pod-" + leg, ""}, {"volume", "ratchet-ws-" + leg, ""}, {"network", "ratchet-net-" + leg, ""},
			{"volume", "ratchet-ws-plain", ""},
			{"volume", "ratchet-ws-busy", ""}, {"container", "ratchet-pod-elsewhere", other},
			{"container", "ratchet-pod-b-1", other}, {"volume", "ratchet-ws-b-1", other}, {"network", "ratchet-net-b-1", other},
			{"volume", "ratchet-ws-stranger", ""}, {"container", "ratchet-pod-stranger", ""}, {"network", "ratchet-net-stranger", ""},
		},
		uses: map[string][]string{"ratchet-pod-elsewhere": {"ratchet-ws-busy"}},
	}, "RATCHET_PROJECT_NAME=ratchet\n", "destroy")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed,
		"container ratchet-pod-a-1", "container ratchet-fw-a-1", "container ratchet-crypt-a-1",
		"network ratchet-net-a-1", "volume ratchet-ws-a-1",
		"container ratchet-pod-"+leg, "volume ratchet-ws-"+leg, "network ratchet-net-"+leg,
		"volume ratchet-ws-plain")
	expectSet(t, "kept", kept,
		"volume ratchet-ws-busy", "container ratchet-pod-elsewhere",
		"container ratchet-pod-b-1", "volume ratchet-ws-b-1", "network ratchet-net-b-1",
		"volume ratchet-ws-stranger", "container ratchet-pod-stranger", "network ratchet-net-stranger")
	pos := map[string]int{}
	for i, r := range removed {
		pos[r] = i
	}
	if pos["container ratchet-crypt-a-1"] > pos["container ratchet-pod-a-1"] || pos["container ratchet-fw-a-1"] < pos["container ratchet-pod-a-1"] {
		t.Errorf("teardown order: %v", removed)
	}
	if !strings.Contains(out, "keeping unlabelled volume ratchet-ws-busy") {
		t.Errorf("no note for the busy volume:\n%s", out)
	}
	if t.Failed() {
		t.Log(out)
	}
}

// TestDeployComposeResetKeepsTLS: reset removes this instance's Pod resources
// and wipes the data volume except tls/.
func TestDeployComposeResetKeepsTLS(t *testing.T) {
	data := instance(t, "inst-a", [][3]string{{"pod-plain", "", "plain"}})
	if err := os.MkdirAll(filepath.Join(data, "tls"), 0o755); err != nil {
		t.Fatal(err)
	}
	removed, kept, out, err := deployRun(t, cleanRun{
		stubData:  data,
		resources: []res{{"container", "ratchet-pod-a-1", "inst-a"}, {"volume", "ratchet-ws-plain", ""}, {"volume", "ratchet-ws-b-1", "inst-b"}},
	}, "RATCHET_PROJECT_NAME=ratchet\n", "reset")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	expectSet(t, "removed", removed, "container ratchet-pod-a-1", "volume ratchet-ws-plain")
	expectSet(t, "kept", kept, "volume ratchet-ws-b-1")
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
		[][3]string{{"pod-p-own", "", "own"}, {"pod-p-shared", "", "shared"}},
		[][3]string{{"pod-d-shared", "", "shared"}}, "dev-id")
	removed, kept, out, err := deployRun(t, cleanRun{
		resources: []res{
			{"container", "ratchet-pod-p-1", "prod-id"}, {"volume", "ratchet-ws-p-1", "prod-id"}, {"network", "ratchet-net-p-1", "prod-id"},
			{"volume", "ratchet-ws-own", ""}, {"container", "ratchet-pod-own", ""},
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
		"volume ratchet-ws-own", "container ratchet-pod-own")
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
	_, _, envFile := podmanProd(t, nil, nil, "dev-id")
	removed, kept, out, err := deployRun(t, cleanRun{
		resources: []res{
			{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}, {"container", "ratchet-socket-proxy", ""},
			{"network", "ratchet-net", ""}, {"network", "ratchet-control", ""}, {"volume", "ratchet-phonon-cache", ""},
			{"container", "ratchet-pod-p-1", "prod-id"},
			{"container", "ratchet-tmuxtest-x", ""}, {"network", "ratchet-net-d-1", "dev-id"}, {"volume", "ratchet-ws-d-1", "dev-id"},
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
