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
	if len(ownerSettings) < 44 {
		t.Errorf("only %d variables", len(ownerSettings))
	}
	for name, kind := range ownerSettings {
		file := map[ownerSettingKind]string{envFile: "o/x", envFiles: "o/x", envFolder: "o/x/a", envConfigHome: "o/x/git/config", envModules: "o/x/json.py", envCommand: "o/x"}[kind]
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
		{"BASH_ENV", "$PWD/e.sh", "echo x > sub/e.sh", ActionAsk},
		{"GIT_SSH", "/workspace/my ssh", "echo x > 'my ssh'", ActionAsk},
		{"GIT_SSH", "ssh", "echo x > ssh", ActionAllow}, // on PATH
		{"GIT_SSH", "wrap.sh", "echo x > wrap.sh", ActionAllow},
		// A file of ssh's is one in the folder git runs in.
		{"GIT_SSH_COMMAND", "ssh -F cfg", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F cfg", "cd sub && echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F cfg", "echo x > sub/cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F cfg", "echo x > cfg2", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -Fcfg", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F 'cfg'", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -i key -o IdentityFile=key2 -oUserKnownHostsFile=h", "echo x > key", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -i key -o IdentityFile=key2 -oUserKnownHostsFile=h", "echo x > key2", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -i key -o IdentityFile=key2 -oUserKnownHostsFile=h", "echo x > h", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -p 22 -o BatchMode=yes", "echo x > 22", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -p 22 -o BatchMode=yes", "echo x > yes", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -p 22 -o BatchMode=yes", "echo x > ssh", ActionAllow},
		// Options in one word.
		{"GIT_SSH_COMMAND", "ssh -vFcfg", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -4vvFcfg", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vF cfg", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vFcfg", "echo x > Fcfg", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -vikey", "echo x > key", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -Ikey.so", "echo x > key.so", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -ES -vSsock", "echo x > sock", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -voIdentityFile=key", "echo x > key", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -zoIdentityFile=key", "echo x > key", ActionAsk}, // an unknown option in front
		{"GIT_SSH_COMMAND", "ssh -2Fcfg", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vo identityfile=key", "echo x > key", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -Fconf/cfg", "echo x > conf/cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vFconf/cfg", "echo x > sub/conf/cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vF/workspace/c", "echo x > c", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vF~/c", "echo x > ~/c", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F 'my cfg'", "echo x > 'my cfg'", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F\"cfg\"", "echo x > cfg", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -vp22 -lbob", "echo x > 22", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -vp22 -lbob", "echo x > bob", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -voBatchMode=yes", "echo x > yes", ActionAllow},
		{"GIT_SSH_COMMAND", "sh -c 'ssh -vFcfg'", "echo x > cfg", ActionAsk},
		// Spellings that ssh or the shell takes too.
		{"GIT_SSH_COMMAND", `ssh -ZFcfg`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -Zikey`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -vZF cfg`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -zFcfg`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "IdentityFile =key"`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "IdentityFile = key"`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o 'IdentityFile "my key"'`, `echo x > 'my key'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "IdentityFile=my\ key"`, `echo x > 'my key'`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c 'ssh -o "IdentityFile =key"'`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o IdentityFile2=key`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o UserKnownHostsFile=-h`, `echo x > ./-h`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "UserKnownHostsFile a b"`, `echo x > b`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o ControlPath=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o RevokedHostKeys=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o PKCS11Provider=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o SmartcardDevice=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o SecurityKeyProvider=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o IdentityAgent=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o ForwardAgent=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o XAuthLocation=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -vocontrolpath=sock`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "ControlPath =sock"`, `echo x > sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o ControlPath=conf/sock`, `echo x > conf/sock`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o ProxyCommand=./wrap`, `echo x > wrap`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "ProxyCommand=sh wrap"`, `echo x > wrap`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o "LocalCommand =sh wrap"`, `echo x > wrap`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o KnownHostsCommand=/workspace/wrap`, `echo x > wrap`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o ProxyCommand=nc`, `echo x > nc`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -o User=bob`, `echo x > bob`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -o "Port =22"`, `echo x > 22`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -i -key`, `echo x > ./-key`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F a=b`, `echo x > a=b`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -vFa=b`, `echo x > a=b`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F=cfg`, `echo x > =cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F my\ cfg`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F /workspace/my\ cfg`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F c\fg`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F "a\"b"`, `echo x > 'a"b'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F 22`, `echo x > 22`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -vF22 -p 23`, `echo x > 22`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -vF22 -p 23`, `echo x > 23`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -F cfg;true`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F "my cfg`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c 'ssh -F "my cfg"'`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `it\'s -F "my cfg"`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `wrap IdentityFile=key`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `wrap identityfile=key`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `A=1 B=2 ssh`, `echo x > B=2`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -o ControlPath=s -p 23`, `echo x > 23`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -bikey`, `echo x > key`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -cikey`, `echo x > key`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh -o "ControlPath=a;b"`, `echo x > 'a;b'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F"a\b"`, `echo x > 'a\b'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F'a\b'`, `echo x > 'a\b'`, ActionAsk},
		// Quotes that do not match or stand in others: each is read by one way of reading only.
		{"GIT_SSH_COMMAND", `ssh -oIdentityFile=my cfg`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh "cfg `, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh \'cfg'`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh \'-vF c\fg\'`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -oControlPath=c\fg'"`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -oControlPath=c\fg'"`, `echo x > c\\fg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh "c\fg"`, `echo x > cfg`, ActionAllow},
		{"GIT_SSH_COMMAND", `ssh 'c\fg'`, `echo x > cfg`, ActionAllow},
		// Quotes with a backslash, inside others.
		{"GIT_SSH_COMMAND", `sh -c "ssh -F \"cfg\""`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "ssh -F \"my cfg\""`, `echo x > 'my cfg'`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "ssh -F \"/workspace/cfg\""`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "ssh -vF\"my cfg\" -i \"key\""`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "ssh -o \"IdentityFile =key\""`, `echo x > key`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "sh -c \"ssh -F \\\"cfg\\\"\""`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "sh -c \"sh -c \\\"ssh -F \\\\\\\"cfg\\\\\\\"\\\"\""`, `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "ssh -p \"22\" -o \"User=bob\""`, `echo x > bob`, ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -F c\\\nfg", `echo x > cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -o ControlPath=a%%b`, `echo x > a%b`, ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "sh -c \"ssh -F \\\"\\\$HOME/cfg\\\"\""`, `echo x > ~/cfg`, ActionAsk},
		{"GIT_SSH_COMMAND", `ssh -F "~/cfg"`, `echo x > '~/cfg'`, ActionAsk},
		{"RUSTC_WRAPPER", "wrap.sh", "echo x > wrap.sh", ActionAllow}, // on PATH
		{"NODE_OPTIONS", "-r hook", "echo x > hook.js", ActionAllow},  // a package
		// cd with a wildcard below the folder.
		{"XDG_CONFIG_HOME", "/workspace/c", "cd c/m*; echo x > config.toml", ActionAsk},
		{"XDG_CONFIG_HOME", "/workspace/c", "cd /workspace/c/m*; echo x > config.toml", ActionAsk},
		{"XDG_CONFIG_HOME", "/workspace/c", `cd c && cd "$X"; echo x > config.toml`, ActionAsk},
		{"XDG_CONFIG_HOME", "/workspace/c", "cd c/myapp; echo x > config.toml", ActionAllow},
		{"XDG_CONFIG_HOME", "/workspace/c", "cd d/m*; echo x > config.toml", ActionAllow},
		{"XDG_CONFIG_HOME", "~/c", "cd ~/c/m*; echo x > config.toml", ActionAsk},
		{"XDG_CONFIG_HOME", "~/c", `cd "$HOME/c/$X"; echo x > config.toml`, ActionAsk},
		{"XDG_CONFIG_HOME", "/workspace/c", "cd $PWD/c/m*; echo x > config.toml", ActionAsk},
		{"XDG_CONFIG_HOME", "~/c", "cd ~/d/m*; echo x > config.toml", ActionAllow},
		{"GIT_SSH_COMMAND", "/workspace/s -v", "echo x > s", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F ~/c -i /workspace/k -oUserKnownHostsFile=/workspace/h", "echo x > ~/c", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F ~/c -i /workspace/k -oUserKnownHostsFile=/workspace/h", "echo x > h", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F ~/c -i /workspace/k -oUserKnownHostsFile=/workspace/h", "echo x > ssh", ActionAllow},
		{"GIT_SSH_COMMAND", "ssh -F/workspace/c", "echo x > c", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F~/c", "echo x > ~/c", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -F$HOME/c", "echo x > ~/c", ActionAsk},
		{"GIT_SSH_COMMAND", "'/workspace/my ssh' -v", "echo x > 'my ssh'", ActionAsk},
		{"GIT_SSH_COMMAND", `sh -c "/workspace/a \"$@\""`, "echo x > a", ActionAsk},
		{"GIT_SSH_COMMAND", "ssh -o UserKnownHostsFile=/dev/null", "echo x > /dev/null", ActionAllow},
		{"RUSTC_WRAPPER", "/workspace/w", "echo x > w", ActionAsk},
		{"GIT_SSH_COMMAND", "a||/workspace/k;ls", "echo x > k", ActionAsk},
		{"NODE_OPTIONS", "-r /workspace/a", "echo x > a.node", ActionAsk},
		{"NODE_OPTIONS", "-r /workspace/a", "echo x > a/index.json", ActionAsk},
		{"RUSTC_WRAPPER", "sccache", "echo x > sccache", ActionAllow},
		{"NODE_OPTIONS", "--max-old-space-size=4096 --require /workspace/a.js", "echo x > a.js", ActionAsk},
		{"NODE_OPTIONS", "--require=./a.js", "echo x > sub/a.js", ActionAsk},
		{"NODE_OPTIONS", "-r /workspace/a", "echo x > a.js", ActionAsk},
		{"NODE_OPTIONS", "-r /workspace/a", "echo x > a/index.js", ActionAsk},
		{"NODE_OPTIONS", "-r /workspace/a", "echo x > a/b.js", ActionAllow},
		{"NODE_OPTIONS", "--import=file:///workspace/a.mjs", "echo x > a.mjs", ActionAsk},
		{"NODE_OPTIONS", `--import "/workspace/a b.mjs"`, "echo x > 'a b.mjs'", ActionAsk},
		{"NODE_OPTIONS", "--diagnostic-dir=/workspace", "echo x > a.txt", ActionAllow},
		{"NODE_OPTIONS", "--max-old-space-size=4096", "echo x > a.js", ActionAllow},
		{"LD_PRELOAD", "/usr/lib/a.so:/workspace/b.so", "echo x > b.so", ActionAsk},
		{"LD_PRELOAD", "/usr/lib/a.so /workspace/b.so", "echo x > b.so", ActionAsk},
		{"LD_PRELOAD", "libjemalloc.so.2", "echo x > a", ActionAllow},
		{"LD_LIBRARY_PATH", "/workspace/lib", "echo x > lib/a.so", ActionAllow}, // stated in the design
		{"OTHER", "/workspace/g", "echo x > g", ActionAllow},
	} {
		if pod, bot := ownerEnvAction(t, c.name, c.value, c.cmd); pod != c.want || bot != c.want {
			t.Errorf("%s=%s %q: %s and %s", c.name, c.value, c.cmd, pod, bot)
		}
	}
}
