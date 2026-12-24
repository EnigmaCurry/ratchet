package bashgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func ownerEnvAction(t *testing.T, name, value, cmd string) (pod, bot Action) {
	t.Helper()
	env := map[string]string{name: value}
	return judgeIn(t, cmd, "", env, nil).Action, judgeIn(t, cmd, "", nil, env).Action
}

// TestOwnerSettings: every variable of the table counts, for the Pod and the bot, no
// script can set it, and the design names it.
func TestOwnerSettings(t *testing.T) {
	design, err := os.ReadFile(filepath.Join("..", "..", "docs", "design.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ownerSettings) < 38 {
		t.Errorf("only %d variables", len(ownerSettings))
	}
	for name, kind := range ownerSettings {
		file := map[ownerSettingKind]string{envFile: "o/x", envFiles: "o/x", envFolder: "o/x/a", envConfigHome: "o/x/git/config", envModules: "o/x/json.py"}[kind]
		for value, want := range map[string]Action{"/workspace/o/x": ActionAsk, "/workspace/p": ActionAllow} {
			if pod, bot := ownerEnvAction(t, name, value, "echo x > "+file); pod != want || bot != want {
				t.Errorf("%s=%s: %s and %s for %s", name, value, pod, bot, file)
			}
		}
		for _, cmd := range []string{name + "=/x true", "export " + name + "=/x"} {
			if d := presetAction(cmd, ""); d.Action != ActionAsk {
				t.Errorf("a script can set %s", name)
			}
		}
		if !strings.Contains(string(design), "`"+name+"`") {
			t.Errorf("docs/design.md does not name %s", name)
		}
	}
}

func TestPythonModulesCount(t *testing.T) {
	for module := range pythonModules {
		if pod, _ := ownerEnvAction(t, "PYTHONPATH", "/workspace/o", "echo x > o/"+module+".py"); pod != ActionAsk {
			t.Errorf("%s.py does not ask", module)
		}
	}
	if len(pythonModules) < 200 {
		t.Errorf("only %d modules", len(pythonModules))
	}
}

// TestPythonModules: every module that the python3 of this machine calls its own counts.
func TestPythonModules(t *testing.T) {
	out, err := exec.Command("python3", "-I", "-c", "import sys; print(*sys.stdlib_module_names)").Output()
	if err != nil {
		t.Skipf("no python3 (3.10 or later): %v", err)
	}
	names := strings.Fields(string(out))
	if len(names) < 200 {
		t.Fatalf("only %d modules", len(names))
	}
	for _, name := range names {
		if !pythonModules[name] {
			t.Errorf("%s is missing", name)
		}
	}
}

func TestOwnerSettingValues(t *testing.T) {
	for _, c := range []struct {
		name, value, cmd string
		want             Action
	}{
		{"PIP_CONFIG_FILE", "/workspace/conf/p.ini", "cd conf; echo x >> p.ini", ActionAsk},
		{"PIP_CONFIG_FILE", "/workspace/conf//./p.ini", "echo x > /workspace/conf/p.ini", ActionAsk},
		{"PIP_CONFIG_FILE", "/workspace/conf/p.ini", "echo x > conf/q.ini", ActionAllow},
		{"PIP_CONFIG_FILE", "~/p.ini", "echo x > ~/p.ini", ActionAsk},
		{"BASH_ENV", "$HOME/e.sh", "echo x > ~/e.sh", ActionAsk},
		{"BASH_ENV", "${HOME}/e.sh", "echo x > ~/e.sh", ActionAsk},
		{"BASH_ENV", "/workspace/e.sh", "echo x > e.sh; ls", ActionAsk},
		{"PIP_CONFIG_FILE", "conf/p.ini", "echo x > conf/p.ini", ActionAsk},
		{"PIP_CONFIG_FILE", "conf/p.ini", "cd conf && echo x > p.ini", ActionAsk},
		{"PIP_CONFIG_FILE", "conf/p.ini", "echo x > /tmp/conf/p.ini", ActionAsk},
		{"PIP_CONFIG_FILE", "conf/p.ini", "echo x > xconf/p.ini", ActionAllow},
		// ../ goes to a folder that depends on where the program starts.
		{"GIT_CONFIG_GLOBAL", "../g", "echo x > ../g", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "../g", "echo x > /g", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "../../c/g", "echo x > c/g", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "../../c/g", "echo x > d/g", ActionAllow},
		{"GIT_CONFIG_GLOBAL", "sub/../g", "echo x > g", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "..", "echo x > a", ActionAllow},
		{"GIT_CONFIG_GLOBAL", "/dev/shm/g", "echo x > /dev/shm/g", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "/etc/../dev/mqueue/g", "echo x > /dev/mqueue/g", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "/dev/shm/g", "echo x > /dev/shm/h", ActionAllow},
		{"GIT_CONFIG_GLOBAL", "/dev/null", "echo x > /dev/null", ActionAllow},
		{"GIT_CONFIG_GLOBAL", "/workspace/a:b", "echo x > a:b", ActionAsk},
		{"GIT_CONFIG_GLOBAL", "", "echo x > a", ActionAllow},
		{"GIT_CONFIG_GLOBAL", ".", "echo x > a", ActionAllow},
		{"GIT_CONFIG_GLOBAL", "/", "echo x > a", ActionAllow},
		{"KUBECONFIG", "/workspace/a:/workspace/b", "echo x > b", ActionAsk},
		{"KUBECONFIG", ":::", "echo x > a", ActionAllow},
		{"npm_config_userconfig", "/workspace/n", "echo x > n", ActionAsk},
		{"NPM_CONFIG_userconfig", "/workspace/n", "echo x > n", ActionAsk},
		{"pip_config_file", "/workspace/n", "echo x > n", ActionAllow}, // pip reads only the other
		{"MISE_OVERRIDE_CONFIG_FILENAMES", "m.toml:n.toml", "echo x > sub/n.toml", ActionAsk},
		{"DOCKER_CONFIG", "conf/d", "echo x > sub/conf/d/config.json", ActionAsk},
		{"DOCKER_CONFIG", "conf/d", "echo x > sub/conf/e/config.json", ActionAllow},
		{"XDG_CONFIG_HOME", "/workspace/c", "echo x > c/mise/config.toml", ActionAsk},
		{"XDG_CONFIG_HOME", "/workspace/c", "echo x > c/myapp/a", ActionAllow},
		{"PYTHONPATH", "/workspace/a:/workspace/src", "echo x > src/json/__init__.py", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/random.cpython-313-aarch64-linux-gnu.so", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/app.py", ActionAllow},
		{"PYTHONPATH", "/workspace/src", "echo x > src/json.txt", ActionAllow},
		{"PYTHONPATH", "/workspace/src", "echo x > src/app/json.py", ActionAllow},
		{"PYTHONPATH", "/workspace/src", "echo x > src/test/test_a.py", ActionAllow},
		{"PYTHONPATH", "/workspace/src", "echo x > src/_colorize.py", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/_weakrefset.py", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/_py_warnings.py", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/_pyrepl/__init__.py", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/_sysconfigdata__linux_x86_64-linux-gnu.py", ActionAsk},
		{"PYTHONPATH", "/workspace/src", "echo x > src/_version.py", ActionAllow},
		{"PYTHONPATH", "/workspace/m.zip", "echo x > m.zip", ActionAsk},
		{"PYTHONPATH", "src", "echo x > sub/src/json.py", ActionAsk},
		{"PYTHONPATH", ".", "echo x > sub/json.py", ActionAsk},
		{"PYTHONPATH", "/workspace:", "echo x > sub/json.py", ActionAsk}, // the empty one is the current folder
		{"PYTHONPATH", "", "echo x > json.py", ActionAllow},              // as if it were not set
		{"PYTHONPATH", "/workspace/src", "echo x > src/json.pyc", ActionAsk},
		{"DOCKER_CONFIG", "conf/d", "echo x > xconf/d/config.json", ActionAllow},
		{"PYTHONPATH", ".", "echo x > sub/app.py", ActionAllow},
		{"OTHER", "/workspace/g", "echo x > g", ActionAllow},
	} {
		if pod, bot := ownerEnvAction(t, c.name, c.value, c.cmd); pod != c.want || bot != c.want {
			t.Errorf("%s=%s %q: %s and %s", c.name, c.value, c.cmd, pod, bot)
		}
	}
}
