package bashgate

import (
	"context"
	"fmt"
	"math/rand"
	"os/exec"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// nested puts cmd into n commands sh -c "…" in one another.
func nested(cmd string, n int) string {
	for range n {
		cmd = `sh -c "` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(cmd) + `"`
	}
	return cmd
}

var untoldSSHValues = []string{
	// a wildcard
	"ssh -F conf*", "ssh -i /workspace/k?y", "ssh -F /workspace/[c]fg", "ssh -vFcf*", "ssh -o IdentityFile=k*", "/workspace/s*h -v", "bash -c 'ssh -F {a,b}'", "bash -c 'ssh -F c{1..3}'",
	// a variable
	"ssh -F $CONF", `ssh -F "$CONF"`, "ssh -i ${KEY}", "ssh -F $HOMEDIR/cfg", "ssh -F $PWDX/cfg", "ssh -F a$PWD/cfg", "ssh -F $PWD-x/cfg", "ssh -F $HOME/$X", "ssh -F ${HOME:-/a}/cfg", "$WRAP", "$DIR/ssh -v",
	"ssh $OPTIONS", "ssh -$X", "ssh -$OPTIONS", "ssh -v$X", "ssh -o $X", "ssh -o$X", `ssh -o "$K=/a"`, "ssh -o Identity$X=a", "ssh -o UserKnownHostsFile=$H", `ssh -o "UserKnownHostsFile a $H"`, "ssh -F $(cat f)", "ssh -F `cat f`", `ssh -F "$(cat f)"`,
	"exec ssh -F $X", "A=1 ssh -F $X", "SSH_AUTH_SOCK=$XDG_RUNTIME_DIR/s ssh", "sh -c 'ssh -F $1'", `sh -c 'ssh -F "$1" "$@"'`, "ssh -L $D/s:h:22", "ssh -F ~bob/cfg", "ssh -i", "ssh -F a -vo", "ssh 2>>$LOG", "true; ssh -F $X", "true\nssh -F $X", "wrap -x $X", "ssh -F $PWD/a -i $X",
	`ssh -o ProxyCommand="ssh -F $X h"`, "ssh -o 'ProxyCommand=nc -x $X %h'", `ssh -o "LocalCommand sh $X"`, `ssh -o "KnownHostsCommand=/a/%H"`,
	// a .. below /proc or /dev
	"ssh -F /dev/fd/../cwd/a", "ssh -F/proc/thread-self/../../cwd/a", "ssh -i /proc/net/../cwd/a", "ssh -o IdentityFile=/dev/fd/../cwd/a", `ssh -o "UserKnownHostsFile /a /dev/fd/../cwd/a"`, "sh -c 'ssh -F /dev/fd/../cwd/a'", "ssh -F /dev/../proc/self/cwd/a", "ssh -F ../../../dev/fd/../cwd/a", "ssh -F $PWD/../../proc/self/../self/cwd/a", "ssh -F ~/../../dev/fd/../cwd/a", "wrap --conf=/dev/fd/../cwd/a", "/proc/self/../thread-self/cwd/ssh -v", `ssh -o ProxyCommand="ssh -F /dev/fd/../cwd/a h"`,
	// a token
	"ssh -i ~/.ssh/id_%h", "ssh -o ControlPath=~/.ssh/cm-%r@%h:%p", "ssh -o IdentityFile=%d/.ssh/k", "ssh -S %C", "ssh -i a%%%h", `ssh -o "ProxyCommand=sh %h"`, `ssh -o "ProxyCommand=/workspace/w.%h"`, "ssh -o CertificateFile=k%u",
	// quotes that the gate does not read
	"ssh -F $'cfg'", "ssh -F$'cfg'", `ssh -F $'\x63fg'`, "ssh $'-Fcfg'", "ssh -o $'IdentityFile=k'", "ssh -o IdentityFile=$'k'", `ssh -F $"cfg"`,
	nested("ssh -F $X", 1), nested("ssh -F $X", 5), nested("ssh -F cfg", 10),
	// a variable that can become more options
	"ssh -p $PORT", "ssh -l $USER", "ssh -p${PORT}", `ssh -l $USER -p "$PORT"`, "ssh -o User=$USER", `ssh -o "User=bob" -o Port=$P`, `ssh -p "22"$X`, "ssh -v bob@$H", "ssh -p $(cat f)", "ssh -p ${P:-22}", `ssh -p "$P" $@ $X`, "ssh $@", "ssh -p $1",
	`ssh -o ProxyCommand="ssh -F ~/c -W %h:%p -l $USER jump"`, "sh -c 'ssh -F cfg $*'", `sh -c "ssh -p \"$PORT\""`, `sh -c "ssh -p \$PORT"`, `ssh -o ProxyCommand="nc $X %h %p"`, "ssh $HOME$X", "ssh -p `echo 1`",
	// a command, also in double quotes and with a value that names no file
	`ssh -p "$(perl -e 'print 22')"`, "ssh -l \"`id -un`\"", `sh -c 'ssh -p "$(cat port)" "$@"'`,
	// a variable, a wildcard or a token in an assignment
	"LD_PRELOAD=$LIB ssh", "LD_LIBRARY_PATH=$D ssh", "PATH=$P ssh", "SSH_ASKPASS=$S ssh", `SSH_AUTH_SOCK="$S" ssh`, "LC_ALL=$LANG ssh -F cfg", "env LD_PRELOAD=$LIB ssh", "A=%h ssh", "A=a* ssh", "exec env A=1 B=\"$X\" ssh",
	// its own $HOME and $PWD
	"HOME=/workspace/x; ssh -F $HOME/cfg", "HOME=/workspace/x; ssh -F ~/cfg", "HOME=/x ssh -F $HOME/cfg", "export HOME=/x; ssh -i ~/k", "PWD=/x; ssh -F $PWD/cfg", `PWD=/x; ssh -F "$PWD/cfg"`, "read HOME; ssh -F $HOME/cfg", `HOME=/x; ssh "$HOME"`, `HOME=/x sh -c 'ssh -F ~/cfg'`, `HOME="-F cfg"; ssh -p $HOME`,
}

var toldSSHValues = []string{
	"", "ssh", "ssh -v", "ssh -F cfg", "ssh -F ~/cfg", "ssh -F ~", "ssh -F $HOME/cfg", `ssh -F "${HOME}/my cfg"`, "ssh -F $PWD/cfg -i $PWD/k", "ssh -F ${PWD}/cfg", "ssh -i /a/$HOME/k", "/usr/bin/ssh -F /a", "/workspace/wrap -v",
	`ssh -l "$USER" -p "$PORT"`, `ssh -o "User=$USER" -o Port="$P"`, `ssh -p "${P:-22}"`, "ssh -p '$P'", `ssh -p \$P`, "ssh -p 22$", "ssh -p $HOME", "HOME=/x ssh -F /cfg", "A=$HOME/x LD_PRELOAD=/a/b.so ssh", "ssh -oStrictHostKeyChecking=accept-new", "ssh -W %h:%p", "ssh -J %r@jump", "ssh -i a%%h", "ssh -i a%20b",
	`ssh -o ProxyCommand="nc %h %p"`, `ssh -o "ProxyCommand=ssh -W [%h]:%p jump"`, `ssh -o ProxyCommand="ssh -F ~/c -W %h:%p -l bob jump"`, `ssh -o "ProxyCommand cloudflared access ssh --hostname %h"`, `ssh -o ProxyCommand="/usr/bin/nc -X 5 -x 127.0.0.1:9050 %h %p"`,
	`sh -c 'ssh -F cfg "$@"'`, `sh -c "exec ssh -F cfg \"\$@\"" --`, "sh -c '[ -f /a ] && ssh -F /a'", "ssh -F a{b", "ssh -F {a}", "ssh -F ../cfg", "ssh -F ../dev/key", "ssh -F $HOME/../cfg", "ssh -F /a/../b", "ssh -F /proc/self/cwd/a", "ssh -E /dev/null", "ssh -F ../a/dev/../b",
	`ssh -o "UserKnownHostsFile=$HOME/a $HOME/b ~/c"`, nested("ssh -F cfg", 1), nested("ssh -F cfg", 5),
}

// everyWriteAsks are commands that write a file, in every way that the gate knows of.
var everyWrite = []string{
	"echo x > zz", "echo x >> /tmp/zz", "make 2> log", "make &> log", ": > a", "cd sub && echo x > zz", "echo x > ~/zz", "(echo x) > zz", "echo $(echo x > zz)", "for f in a b; do echo x > zz; done", "cat <<E > zz\na\nE",
	"cp a b", "echo x | tee zz", "tar xf a.tar", "curl -o a https://x/y", "sort -o a b", "git clone https://x/y", "kubectl cp a b:c", "touch zz", "mv a b", "tree -o a",
}

var noWrite = []string{"ls -la", "make 2>&1", "make > /dev/null 2>&1", "make &> /dev/null", "cat < a", "curl -s https://x/y", "git status", "sort a", "echo x"}

// TestSSHNamesThatCannotBeTold: while the Env has such a name every write asks, whatever
// the rules are, and the note for the settings page is there; without one nothing changes.
func TestSSHNamesThatCannotBeTold(t *testing.T) {
	// An exact rule for every command, and one for all.
	rules := []model.BashApprovalRule{{Action: "allow", Pattern: "*"}}
	for _, c := range everyWrite {
		rules = append([]model.BashApprovalRule{{Action: "allow", Pattern: c}}, rules...)
	}
	judge := func(cmd string, pod, bot map[string]string, human bool, rules []model.BashApprovalRule, mode string) Decision {
		d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, HumanStarted: human, PodEnv: pod, BotEnv: bot,
			Policy: model.PodBashApprovalPolicy{Mode: mode, Rules: rules}})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, v := range untoldSSHValues {
		env := map[string]string{sshVariable: v, "A": "b"}
		if note := SSHWriteNote(env); !strings.Contains(note, sshVariable) {
			t.Errorf("no note for %q", v)
		}
		for _, cmd := range everyWrite {
			for _, d := range []Decision{judge(cmd, env, nil, true, rules, "rules"), judge(cmd, nil, env, false, rules, "rules")} {
				if d.Action != ActionAsk || !d.Opaque {
					t.Errorf("%q runs with %q", cmd, v)
				}
			}
		}
		if d := judge("echo x > zz", env, nil, true, nil, "rules"); !strings.Contains(d.Reason, sshVariable) {
			t.Errorf("the reason does not name the variable: %s", d.Reason)
		}
		if d := judge("echo x > zz", env, nil, true, nil, "off"); d.Action != ActionAllow {
			t.Error("asks with the gate off")
		}
	}
	for _, v := range toldSSHValues {
		if note := SSHWriteNote(map[string]string{sshVariable: v}); strings.Contains(note, "names a file") {
			t.Errorf("%q: %s", v, note)
		}
	}
	// What writes nothing is not touched, and neither is a Pod without such a value.
	for _, cmd := range append(noWrite, everyWrite...) {
		want := judge(cmd, nil, nil, true, rules, "rules")
		if d := judge(cmd, map[string]string{sshVariable: "ssh -F /other -W %h:%p"}, nil, true, rules, "rules"); d.Action != want.Action || d.Reason != want.Reason {
			t.Errorf("%q: %s, without the value %s", cmd, d.Reason, want.Reason)
		}
	}
	for _, cmd := range noWrite {
		if d := judge(cmd, map[string]string{sshVariable: "ssh -F $X"}, nil, true, rules, "rules"); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
	if note := SSHWriteNote(map[string]string{"GIT_SSH": "/a/$X", "OTHER": "ssh -F $X", sshVariable: "ssh"}); note != "" {
		t.Errorf("another variable counts: %s", note)
	}
	if note := SSHWriteNote(map[string]string{sshVariable: "ssh -F $X" + strings.Repeat("é", 5000)}); len(note) > 900 {
		t.Errorf("the note is %d bytes long", len(note))
	}
}

// TestSSHNamesInShells runs made-up values as git does, in the shells that are here, with
// a program in the place of ssh that prints its words. Each file that ssh would open must
// ask when the bot writes it.
func TestSSHNamesInShells(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	seed := time.Now().UnixNano()
	r := rand.New(rand.NewSource(seed))
	pick := func(list ...string) string { return list[r.Intn(len(list))] }
	name := func() string {
		s := ""
		if r.Intn(2) == 0 { // nothing that cannot be told
			for range 1 + r.Intn(3) {
				s += pick("cfg", "a", "b c", "$HOME/", "${HOME}/", "~/", "$PWD/", "%%", "'k'", `"k"`, `\ `, "/w/", "../", "{a}", "-", `\a`, "\\\n")
			}
			return s
		}
		for range 1 + r.Intn(3) {
			s += pick("cfg", "a", "b c", "$X", "${X}", "$HOME/", "~/", "$PWD/", "c*", "[c]fg", "?", "%h", "%%", "$'c'", `$"c"`, `\$`, "'k'", `"k"`, `\ `, "/w/", "{a,b}", "'$X'", "`echo q`", "$(echo q)", "$HOMEX")
		}
		return s
	}
	var values []string
	n := 4000
	if testing.Short() {
		n = 800
	}
	for range n {
		v := pick("", "", "exec ", "A=b ") + "ssh"
		for range 1 + r.Intn(2) {
			v += " " + pick("-F ", "-F", "-vF ", "-i ", "-vi", "-S ", "-E ", "-o IdentityFile=", "-oControlPath=", `-l $X -F `, "-p 22 -F ", "-l bob -i ")
			switch n := name(); {
			case r.Intn(3) == 0 && !strings.ContainsAny(n, "'\"`\\"):
				v += pick(`"`+n+`"`, "'"+n+"'")
			default:
				v += n
			}
		}
		if n := r.Intn(5); n > 2 && len(v) < 60 {
			v = nested(v, n-1)
			if r.Intn(4) == 0 {
				v = nested(v, 3)
			}
		}
		if len(v) < 6000 {
			values = append(values, v)
		}
	}
	const token = "\x02"
	var in strings.Builder
	fmt.Fprintf(&in, "ulimit -v 2000000; cd \"$1\" || exit 1; mkdir bin home w; : > cfg; : > cfg2; printf '#!%s\\nprintf \"%%%%s\\\\1\" \"$@\" >&9; printf \"\\\\2\" >&9\\n' > bin/ssh; chmod +x bin/ssh; exec 9>&1 >/dev/null 2>&1 </dev/null; export HOME=/home/x X=secret PATH=\"$PWD/bin:/usr/bin:/bin\"\n", bash)
	for _, v := range values {
		fmt.Fprintf(&in, "%s -c '%s \"$@\"' git HOST cmd; printf '\\3' >&9\n", pick("sh", "bash"), strings.ReplaceAll(v, "'", `'\''`))
	}
	folder := t.TempDir()
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, bash, "-c", ". /dev/stdin", "x", folder)
	cmd.Stdin = strings.NewReader(in.String())
	raw, err := cmd.Output()
	if err != nil {
		t.Log(err)
	}
	results := strings.Split(string(raw), "\x03")
	if len(results) != len(values)+1 {
		t.Fatalf("%d results for %d values", len(results), len(values))
	}
	files, told := 0, 0
	for i, v := range values {
		env := map[string]string{sshVariable: v, "HOME": "/home/x"}
		untold := strings.Contains(SSHWriteNote(env), "names a file")
		for _, call := range strings.Split(results[i], token) {
			words := strings.Split(strings.TrimSuffix(call, "\x01"), "\x01")
			for at := 0; at < len(words); at++ {
				w := words[at]
				if !strings.HasPrefix(w, "-") || len(w) < 2 {
					break // the host
				}
				n := strings.IndexAny(w, sshValues)
				if n < 0 {
					continue
				}
				val := w[n+1:]
				if val == "" && at+1 < len(words) {
					at++
					val = words[at]
				}
				switch {
				case w[n] == 'o':
					_, val, _ = strings.Cut(val, "=")
					val = strings.TrimLeft(val, " ") // as ssh does
				case !strings.Contains(sshFiles, w[n:n+1]):
					continue
				}
				if w[n] != 'F' && strings.Contains(strings.ReplaceAll(val, "%%", ""), "%h") {
					val = strings.ReplaceAll(val, "%h", "HOST")
				}
				if val = strings.TrimPrefix(val, folder+"/"); val == "" || val == "." || strings.HasSuffix(val, "/") || strings.HasSuffix(val, "/.") {
					continue
				}
				files++
				if !untold {
					told++
				}
				write := "echo x > '" + strings.ReplaceAll(val, "'", `'\''`) + "'"
				if d := judgeIn(t, write, "", env, nil); d.Action != ActionAsk {
					t.Errorf("seed %d: GIT_SSH_COMMAND=%q opens %q, and %q runs", seed, v, val, write)
				}
			}
		}
	}
	t.Logf("%d values, %d files, %d of them told", len(values), files, told)
	if files < n/3 || told < n/5 {
		t.Errorf("only %d files, %d told", files, told)
	}
}

// judgeAllowed has an allow rule for the command itself and one for all.
func judgeAllowed(t *testing.T, cmd string, pod, bot map[string]string) Decision {
	t.Helper()
	d, err := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, HumanStarted: true, PodEnv: pod, BotEnv: bot,
		Policy: model.PodBashApprovalPolicy{Mode: "rules", Rules: []model.BashApprovalRule{{Action: "allow", Pattern: cmd}, {Action: "allow", Pattern: "*"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

var steeringCommands = []string{
	"PORT=1 git fetch", "PORT=1; git fetch", "export PORT=1", "PORT=$X git fetch", "PORT+=1 git fetch", "PORT= git fetch", "PORT=(1 2)", "PORT[0]=1", "declare PORT=1", "typeset PORT=1", "local PORT=1", "readonly PORT=1", "export PORT", `export "PORT=1"`, `export $X`, "declare -x PORT",
	"env PORT=1 git fetch", "env -u PORT git fetch", "env -i git fetch", "unset PORT", "read PORT < a", "read -r A PORT", "printf -v PORT 1", "mapfile PORT < a", "readarray -t PORT < a", "getopts a PORT", "for PORT in 1 2; do git fetch; done", "select PORT in 1 2; do git fetch; done",
	"let PORT=1", "((PORT=1))", "echo $((PORT=1))", "echo ${PORT:=1}", "echo ${PORT=1}", ". ./f", "source f", "eval PORT=1", "bash -c 'PORT=1 git fetch'", "sh -c \"PORT=1 git fetch\"", "PORT=1 bash -c 'git fetch'", "bash <<E\nPORT=1 git fetch\nE", "echo 'PORT=1 git fetch' | sh",
	"make PORT=1", "make -j2 PORT=1", "make PORT:=1", "make PORT+=1", "make $X", "make A=$X", "make -j$X", "just PORT=1 a", "nice make PORT=1", "timeout 5 make PORT=1", "xargs make PORT=1", "systemd-run -E PORT=1 git fetch", "systemd-run --setenv=PORT=1 git fetch", "systemd-run -setenv=PORT=1 git fetch", "just --set PORT 1 a", "sudo PORT=1 git fetch", "find . -exec make PORT=1 \\;",
	"(PORT=1; git fetch)", "{ PORT=1; git fetch; }", "f() { PORT=1; }", "if true; then PORT=1; fi", "echo $(PORT=1 git fetch)", "true && PORT=1 git fetch", "while PORT=1 git fetch; do :; done", "coproc PORT { cat; }", "exec {PORT}> a", "time PORT=1 git fetch", "! PORT=1 git fetch", "P\\\nORT=1 git fetch", "A=1 PORT=2 git fetch",
}

// TestSSHVariables: a command that sets a variable which the owner's GIT_SSH_COMMAND reads
// asks, and no rule changes that.
func TestSSHVariables(t *testing.T) {
	for n := range 4 { // a folder with the name ~
		for v, name := range map[string]string{`ssh -F "~/$HOME/a"`: "~//home/x/a", `ssh -vi"~/$HOME/{a}"`: "~//home/x/{a}", `ssh -i "$PWD/~/a"`: "~/a", `ssh -F "${PWD}/~/$HOME/a"`: "~//home/x/a"} {
			if d := judgeAllowed(t, "echo x > '"+name+"'", map[string]string{sshVariable: nested(v, n), "HOME": "/home/x"}, nil); d.Action != ActionAsk {
				t.Errorf("%q can be written with %q", name, nested(v, n))
			}
		}
	}
	for _, cmd := range []string{"wrap -setenv=PORT=1 git fetch", "wrap --set-env=PORT=1 git fetch", "wrap -EPORT=1 git fetch", "wrap -E PORT=1 git fetch", "wrap -xePORT=1 git fetch", "wrap --env=A=1,PORT=1 git fetch", "wrap A=1,PORT=1", "cmake -D PORT:STRING=1 .", "cmake -DPORT:STRING=1 .", "wrap PORT=1=2", "wrap A=PORT=1", "x ' PORT=1'", "x +PORT=1", "x -PORT=1", "x '\tPORT=1'", "x --env=' PORT=1'", "x 'A=1, PORT=1'", "just --s PORT 1 a", "just --se PORT 1 a", "just --set PORT 1 a", "just --set=PORT 1 a", "just --s=PORT 1 a", "just a --set PORT 1"} {
		if d := judgeAllowed(t, cmd, map[string]string{sshVariable: `ssh -p "$PORT"`}, nil); d.Action != ActionAsk {
			t.Errorf("%q runs", cmd)
		}
	}
	judge := func(cmd string, pod, bot map[string]string) Decision { return judgeAllowed(t, cmd, pod, bot) }
	for _, v := range []string{"ssh -p $PORT", `ssh -p "$PORT"`, "ssh -p ${PORT:-22}", `ssh -o "Port=${PORT}"`, "PORT2=1 ssh -p \\\n$PORT", "sh -c 'ssh -p \"$PORT\"'", nested(`ssh -p "$PORT"`, 6), nested(`ssh -p "$PORT"`, 10), "ssh -p ${!X}", "ssh -p $((PORT))", "ssh -p $[PORT]", "ssh -p ${A:PORT:1}",
		"ssh -p $(printenv PORT)", `eval 'ssh -p "$''PORT"'`, nested(`eval 'ssh -p "$''PORT"'`, 9), `sh -c "ssh -p '$'PORT"`, `bash -c $'ssh -p "\\x24PORT"'`, `ssh -o 'IdentityFile=${PORT}'`, "[[ PORT -eq 1 ]] && ssh", "A=$PORT ssh",
		// another program that reads the environment
		`ssh -p "$(perl -e 'print $ENV{PORT}')"`, `ssh -p "$(awk 'BEGIN{print ENVIRON["PORT"]}')"`, `ssh -p "$(python3 -c 'import os; print(os.environ["PORT"])')"`, `ssh -p "$(node -p process.env.PORT)"`, `ssh -p "$(jq -n 'env.PORT')"`, `ssh -p "$(env | sed -n s/^P...=//p)"`,
		"ssh -p \"`./port`\"", `ssh -p "$(./port)"`, `sh -c "$(printf 'ssh -p \044PO''RT')"`, nested(`ssh -p "$(./port)"`, 3), `sh -c 'ssh -p "$''(./port)"'`, `perl -e 'exec "ssh", "-p", $ENV{PORT}, @ARGV'`, `python3 -c 'import os; os.execlp("ssh", "ssh", "-p", os.getenv("PORT"))'`} {
		env := map[string]string{sshVariable: v}
		for _, cmd := range steeringCommands {
			for _, d := range []Decision{judge(cmd, env, nil), judge(cmd, nil, env)} {
				if d.Action != ActionAsk || !d.Opaque {
					t.Errorf("%q runs with %q", cmd, v)
				}
			}
		}
		if note := SSHWriteNote(env); !strings.Contains(note, "a command that sets ") {
			t.Errorf("%q: the note does not say so: %s", v, note)
		}
	}
	// Others are not touched.
	env := map[string]string{sshVariable: `ssh -p "$PORT" -i ~/k`}
	// What only mentions a name, and nothing else on the same line.
	for _, cmd := range []string{"rg PORT=", "rg -n 'PORT=[0-9]' src", "git grep PORT=", "git grep -n -e PORT= -- a", "git log -S PORT=", "git log -SPORT=", "git log --oneline -S 'PORT=1' -- a", "git log -G PORT=", "git commit -m 'PORT=8080 by default'", "git commit -m 'fix: a,PORT=1'",
		"git commit -am PORT=1", "git commit -mPORT=1", "git commit --message PORT=1", "git commit --message=PORT=1", "git commit -q -m a -m PORT=1", "git add a && git commit -m PORT=1", "git --no-pager log -S PORT=", "/usr/bin/rg PORT=1", "/usr/bin/git commit -m PORT=1", "/bin/echo PORT=1", "/bin/grep PORT=1 a", "/usr/bin/printf PORT=1", "./rg PORT", "./git status", "./echo a"} {
		if with, without := judge(cmd, env, nil), judge(cmd, nil, nil); with.Action != without.Action || with.Reason != without.Reason {
			t.Errorf("%q asks: %s", cmd, with.Reason)
		}
	}
	for _, cmd := range []string{"git commit -m a PORT=1", "git commit -m PORT=1 PORT=1", "git commit PORT=1 -m a", "git commit -F PORT=1", "git commit -am a -- PORT=1", "git commit -- --message=PORT=1", "git commit -- -m PORT=1", "git log -- -SPORT=", "git log PORT=1", "git log -S a PORT=1", "git log --grep=PORT=1", "git status PORT=1", "gcc -DPORT=8080 a.c", "curl 'https://h/?a=1,PORT=2'", `go build -ldflags "-X main.PORT=1" .`, "go build -ldflags=-X=PORT=1 .",
		"PORT=1 git commit -m PORT=1", "PORT=1 rg a", "git commit -m \"$(PORT=1 git fetch)\"", "rg PORT= && make PORT=1", "xgit commit -m PORT=1", "./rg PORT=1", "./git commit -m PORT=1", "./git grep PORT=1", "bin/git log -S PORT=1", "./echo PORT=1", "./grep PORT=1 a", "./printf PORT=1", "/workspace/bin/rg PORT=1", "/usr/bin/a/rg PORT=1", "/usr/bin/../../workspace/a/rg PORT=1", "~/x/rg PORT=1", "git -c a.b=PORT=1 grep a"} {
		if d := judge(cmd, env, nil); d.Action != ActionAsk {
			t.Errorf("%q runs", cmd)
		}
	}
	for _, cmd := range []string{"PORTS=1 git fetch", "echo $PORT", "echo PORT=1", "grep PORT= a", "make PORTS=1", "make A=\"$X\"", "for x in 1 2; do git fetch; done", "A=1 make B=2", "make a", "cd sub && git fetch", "git config --get PORT", "just --show PORT", "just -s PORT", "just -- PORT"} {
		if d := judge(cmd, env, nil); d.Action != judge(cmd, nil, nil).Action {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
	if note, want := SSHWriteNote(env), "In Rules mode, a command that sets PORT asks, whatever the allow rules are, because GIT_SSH_COMMAND can read it. To stop that, write the number or name itself in the place of the variable."; note != want {
		t.Errorf("the note is %q", note)
	}
	// A name in two parts, deeper than the gate reads.
	split := `eval "ssh -p \$PO""RT"`
	for n := range 11 {
		if d := judge("PORT=1 git fetch", map[string]string{sshVariable: split}, nil); d.Action != ActionAsk {
			t.Errorf("PORT=1 runs with a name in two parts, %d deep in quotes", n)
		}
		split = "sh -c '" + strings.ReplaceAll(split, "'", `'\''`) + "'"
	}
	// With $(...) any variable counts, but not every word with a = in it.
	env = map[string]string{sshVariable: `ssh -p "$(./port)"`}
	for _, cmd := range []string{"ls --color=never", "go test -run=X ./...", "cmake -DA=1 .", "npm test A=1", "cd a && git status", "make -j4", "git log --format=%h", "docker ps --filter name=a"} {
		if with, without := judge(cmd, env, nil), judge(cmd, nil, nil); with.Reason != without.Reason {
			t.Errorf("%q asks: %s", cmd, with.Reason)
		}
	}
	for v, want := range map[string]string{
		`ssh -p "$(./port)"`:                       "To stop the asking, write what it gives into the value. In Rules mode, a command that sets any variable asks",
		"ssh -p `./port`":                          "runs a command in $(…) or backquotes",
		`ssh -o ProxyCommand="ssh -l $USER j"`:     "double quotes do not help",
		`sh -c "ssh -p \"$PORT\""`:                 "double quotes do not help",
		`ssh -p $PORT`:                             "put double quotes around other variables",
		`ssh -p "$OLDPWD"`:                         "a command that sets OLDPWD, as every cd does, asks",
		`ssh -p "$(env | tail -1)"`:                "a command that sets any variable, as every cd does, asks",
		`ssh -F "$HOME/cfg" -l "$USER" -p "$PORT"`: "In Rules mode, a command that sets PORT or USER asks, whatever",
		`ssh -o "SetEnv=A=$PATH"`:                  "a command that sets PATH asks",
	} {
		if note := SSHWriteNote(map[string]string{sshVariable: v}); !strings.Contains(note, want) || strings.Contains(note, "HOME asks") || !strings.Contains(note, "whatever the allow rules are") || strings.Contains(note, "file tools") && !strings.HasSuffix(note, "scripts write is not checked.") {
			t.Errorf("%q: %s", v, note)
		}
	}
	// HOME, PWD and OLDPWD: setting them asks in every Pod. A cd changes what $PWD/cfg is,
	// and a relative name counts in every folder.
	for _, v := range []string{"ssh -F $PWD/cfg", "ssh -F cfg", "ssh -F ${PWD}/cfg", "ssh -F $HOME/cfg", "ssh -F ~/cfg"} {
		env := map[string]string{sshVariable: v, "HOME": "/workspace/h"}
		for _, cmd := range []string{"HOME=/x git fetch", "PWD=/x git fetch", "export HOME=/x", "for HOME in a; do git fetch; done", "echo x > /workspace/h/cfg"} {
			if d := judge(cmd, env, nil); d.Action != ActionAsk {
				t.Errorf("%q runs with %q", cmd, v)
			}
		}
		if strings.Contains(v, "HOME") || strings.Contains(v, "~") {
			continue
		}
		for _, cmd := range []string{"echo x > sub/cfg", "cd sub && echo x > cfg", "cd sub; cd ../b; echo x > cfg", "cd $X && echo x > cfg", "pushd a; echo x > cfg", "echo x > /elsewhere/cfg", "(cd a && tee cfg)"} {
			if d := judge(cmd, env, nil); d.Action != ActionAsk {
				t.Errorf("%q runs with %q", cmd, v)
			}
		}
	}
	if d := judge("cd a && git fetch", map[string]string{sshVariable: "ssh -F $OLDPWD/cfg"}, nil); d.Action != ActionAsk {
		t.Error("cd runs while $OLDPWD is read")
	}
}

// TestSSHVariablesInShells runs made-up commands of a bot in the shells that are here, with
// a program in the place of git that runs GIT_SSH_COMMAND as git does, and one in the place
// of ssh that prints its words. A command after which ssh gets other words must ask.
func TestSSHVariablesInShells(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	seed := time.Now().UnixNano()
	r := rand.New(rand.NewSource(seed))
	pick := func(list ...string) string { return list[r.Intn(len(list))] }
	n := 1200
	if testing.Short() {
		n = 300
	}
	type run struct{ value, cmd string }
	var runs []run
	for range n {
		read := func() string {
			return pick("$PORT", "${PORT}", `"$PORT"`, `"${PORT}"`, "${PORT:-7}", `"${PORT#2}"`, "$((PORT))", "$(echo $PORT)", "`echo $PORT`", `"$(perl -e 'print $ENV{PORT}')"`, `"$(awk 'BEGIN{print ENVIRON["USR"]}')"`, `"$(env | sed -n s/^P..T=//p)"`, "$USR", `"$USR"`, `a"$USR"b`, "22", "$HOME", "'$PORT'", `\$PORT`)
		}
		v := pick("", "", "exec ", "A=$PORT ", "PORT=22; ", `P="$PORT"; `) + "ssh -p " + read() + pick("", " -l "+read(), ` -o "User=$USR"`, " -o Port="+read())
		for range r.Intn(3) {
			v = nested(v, 1)
		}
		name := func() string { return pick("PORT", "PORT", "USR", "OTHER", "PORTS", "A", "P") }
		val := func() string {
			return pick("1", "'22 -oProxyCommand=./w.sh'", `"1 2"`, "", `$'2\x20-v'`, "$OTHER", "`echo 5`")
		}
		set := name() + "=" + val()
		git := "git fetch"
		cmd := pick(set+" "+git, set+" "+git, set+"; "+git, "export "+set+"; "+git, "env "+set+" "+git, "unset "+name()+"; "+git, "env -u "+name()+" "+git, "declare -x "+set+"; "+git, "read "+name()+" <<< 5; "+git, "printf -v "+name()+" 5; "+git,
			"for "+name()+" in 1 2; do "+git+"; done", "sh -c '"+name()+"=5 "+git+"'", "("+set+"; "+git+")", "f() { "+set+"; }; f; "+git, "if "+set+"; then "+git+"; fi", ": ${"+name()+":=5}; "+git, ": $(("+name()+"=5)); "+git, "let "+name()+"=5; "+git, "mapfile "+name()+" <<< 5; "+git,
			"nice env "+set+" "+git, "timeout 5 env "+set+" "+git, "cd / && "+set+" "+git, git, "cd / && "+git, "A=1 B=2 "+set+" "+git, set+" sh -c '"+git+"'", "true && "+set+" "+git+" || true", name()+"+=5; "+git, "declare -n Q="+name()+"; Q=5; "+git, "HOME=/x "+git, "getopts a "+name()+" -a; "+git)
		runs = append(runs, run{v, cmd})
	}
	var in strings.Builder
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	fmt.Fprintf(&in, "ulimit -v 2000000; cd \"$1\" || exit 1; mkdir bin; printf '#!%s\nprintf \"%%%%s\\1\" \"$@\" >&9; printf \"\\2\" >&9\n' > bin/ssh; printf '#!%s\nsh -c \"$GIT_SSH_COMMAND \\\"\\$@\\\"\" git HOST\n' > bin/git; chmod +x bin/*; exec 9>&1 >/dev/null 2>&1 </dev/null; export HOME=/home/x PORT=22 USR=bob PATH=\"$PWD/bin:/usr/bin:/bin\"\n", bash, bash)
	for _, x := range runs {
		for _, cmd := range []string{"git fetch", x.cmd} {
			fmt.Fprintf(&in, "GIT_SSH_COMMAND=%s bash -c %s; printf '\\3' >&9\n", quote(x.value), quote(cmd))
		}
	}
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, bash, "-c", ". /dev/stdin", "x", t.TempDir())
	cmd.Stdin = strings.NewReader(in.String())
	raw, err := cmd.Output()
	if err != nil {
		t.Log(err)
	}
	results := strings.Split(string(raw), "\x03")
	if len(results) != 2*len(runs)+1 {
		t.Fatalf("%d results for %d commands", len(results), len(runs))
	}
	changed := 0
	for i, x := range runs {
		same := true
		for _, call := range strings.Split(strings.TrimSuffix(results[2*i+1], "\x02"), "\x02") {
			same = same && call+"\x02" == results[2*i]
		}
		if results[2*i] == "" {
			t.Fatalf("seed %d: ssh did not run with %q", seed, x.value)
		}
		if same || results[2*i+1] == "" {
			continue
		}
		changed++
		if d := judgeAllowed(t, x.cmd, map[string]string{sshVariable: x.value}, nil); d.Action != ActionAsk {
			t.Errorf("seed %d: GIT_SSH_COMMAND=%q: %q gives ssh %q in the place of %q, and runs", seed, x.value, x.cmd, results[2*i+1], results[2*i])
		}
	}
	t.Logf("%d commands, %d of them changed the words of ssh", len(runs), changed)
	if changed < n/10 {
		t.Errorf("only %d commands changed something", changed)
	}
}

// TestSSHMoreInValueAsksMore: a value that also runs a command, or reads a variable whose
// name cannot be told, never asks less than the value without that.
func TestSSHMoreInValueAsksMore(t *testing.T) {
	t.Parallel()
	wrappers := []string{"cross-env PORT=1 git fetch", "./x PORT=1", "./x -e PORT=1", "./x --set=PORT=1", "./x -xePORT=1", "cmake -DPORT=1 .", "cmake -D PORT:STRING=1 .", "npm run x -- PORT=1", "wrap --env=A=1,PORT=1 git fetch"}
	cmds := slices.Concat(steeringCommands, wrappers, everyWrite, noWrite, []string{"cd a", "HOME=/x git fetch", "echo x > cfg", "echo x > sub/cfg", "echo x > ~/cfg", "cp a cfg", "make USER=1", "./x USER=1", "./x OTHER=1", "OTHER=1 git fetch", "go test -run=X ./...", "make -j$N"})
	values := slices.Concat(untoldSSHValues, toldSSHValues, []string{`ssh -p "$PORT"`, `ssh -p "$PORT" -l "$USER" -F "$HOME/cfg"`, "ssh -p $PORT", `ssh -p "$OLDPWD"`, `ssh -F "$PWD//cfg"`, "sh -c 'ssh -p \"$PORT\" \"$@\"'", nested(`ssh -p "$PORT"`, 3)})
	asked := func(value, cmd string, pod map[string]string) bool {
		return judgeAllowed(t, cmd, pod, map[string]string{sshVariable: value, "HOME": "/home/x"}).Action == ActionAsk
	}
	for i, v := range values {
		if v == "" || raceDetector && i%4 != 0 {
			continue
		}
		more := []string{v + ` -l "$(id -un)"`, v + " -l `id -un`", v + ` -l "${!X}"`, `A="$(id -un)" ` + v}
		for _, cmd := range cmds {
			if !asked(v, cmd, nil) {
				continue
			}
			for _, m := range more {
				if !asked(m, cmd, nil) {
					t.Errorf("%q asks with %q and runs with %q", cmd, v, m)
				}
			}
			if !asked(v, cmd, map[string]string{sshVariable: `ssh -l "$(id -un)"`}) {
				t.Errorf("%q asks with %q for the bot, and runs with a command in the value of the Pod", cmd, v)
			}
		}
	}
	for _, cmd := range wrappers {
		if !asked(`ssh -p "$PORT"`, cmd, nil) {
			t.Errorf("%q runs", cmd)
		}
	}
}

// TestSSHSpellingsOfFolders runs values with $PWD, $HOME and ~ in many spellings in the
// shells that are here, in a folder for each, with a program in the place of ssh that
// prints the file it is given. A command that writes this file must ask.
func TestSSHSpellingsOfFolders(t *testing.T) {
	t.Parallel()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	var values []string
	for _, start := range []string{`$PWD`, `${PWD}`, `"$PWD"`, `"${PWD}"`, `.`, `$HOME`, `${HOME}`, `"$HOME"`, `~`, `'~'`, `$PWD/$HOME`, `$PWD/.`, "/proc/self/cwd", "/dev/../proc/self/cwd", "/dev/fd/../cwd", "/proc/thread-self/../../cwd", "/proc/net/../cwd", "/../dev/fd/../cwd", "/proc/thread-self/cwd/", "/proc//self/./cwd", "/proc/self/root/proc/self/cwd", "/proc/self/root$HOME", "/proc/self/cwd/sub/..", "../../../../../../../../../../../../proc/self/cwd"} {
		for _, slashes := range []string{"/", "//", "///", "/./", "//./", "/.//", "/sub/../", "/~/", "//~/", "/~//"} {
			for _, name := range []string{"a", `"b c"`} {
				v := "ssh -F " + start + slashes + name
				values = append(values, v, nested(v, 1))
				if !strings.ContainsAny(start+name, `"'~`) {
					values = append(values, `ssh -F "`+start+slashes+name+`"`, nested(`ssh -i "`+start+slashes+name+`"`, 2), `ssh -o "IdentityFile=`+start+slashes+name+`"`)
				}
			}
		}
	}
	dir := t.TempDir()
	var in strings.Builder
	fmt.Fprintf(&in, "ulimit -v 1500000; cd \"$1\" || exit 1; mkdir bin w; printf '#!%s\\nfor w; do case $w in -o) ;; IdentityFile=*) printf %%%%s \"${w#*=}\" >&9;; -*) ;; *) printf %%%%s \"$w\" >&9;; esac; done\\n' > bin/ssh; chmod +x bin/ssh; exec 9>&1 >/dev/null 2>&1 </dev/null; export HOME=/home/x PATH=\"$PWD/bin:/usr/bin:/bin\"; cd w\n", bash)
	for _, v := range values {
		for _, shell := range []string{"sh", "bash"} {
			fmt.Fprintf(&in, "%s -c '%s'; printf '\\3' >&9\n", shell, strings.ReplaceAll(v, "'", `'\''`))
		}
	}
	ctx, stop := context.WithTimeout(context.Background(), time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, bash, "-c", ". /dev/stdin", "x", dir)
	cmd.Stdin = strings.NewReader(in.String())
	raw, err := cmd.Output()
	if err != nil {
		t.Log(err)
	}
	results := strings.Split(string(raw), "\x03")
	if len(results) != 2*len(values)+1 {
		t.Fatalf("%d results for %d values", len(results), len(values))
	}
	for i, file := range results[:2*len(values)] {
		v := values[i/2]
		if file == "" {
			t.Fatalf("no file from %q", v)
		}
		names := []string{file}
		if at := strings.LastIndex(file, "/cwd/"); at >= 0 { // in the folder w too
			file = dir + "/w/" + file[at+len("/cwd/"):]
		} else if rest, ok := strings.CutPrefix(file, "/proc/self/root/"); ok {
			file = "/" + rest
			names = []string{file}
		}
		if inside, ok := strings.CutPrefix(file, dir+"/w/"); ok { // the folder that git runs in
			names = []string{inside, "./" + inside, "/workspace/" + inside, path.Clean("./" + strings.TrimLeft(inside, "/"))}
		}
		for _, name := range names {
			if strings.HasPrefix(name, "/") && strings.HasPrefix(file, dir) && !strings.HasPrefix(name, "/workspace/") {
				name = "." + name
			}
			write := "echo x > '" + name + "'"
			if d := judgeAllowed(t, write, map[string]string{sshVariable: v, "HOME": "/home/x"}, nil); d.Action != ActionAsk {
				t.Errorf("%q opens %q, and %q runs", v, file, write)
			}
		}
	}
	t.Logf("%d values", len(values))
	for v, name := range map[string]string{"ssh -F /proc/self/cwd/../a": "a", "ssh -F /proc/12/task/13/cwd/a": "sub/a", "ssh -F /proc/1/root/k/cfg": "/k/cfg", "ssh -F /proc/self/cwd/../../k/a": "/x/k/a", "ssh -F /proc/12/cwd/a%%b": "a%b"} {
		if d := judgeAllowed(t, "echo x > '"+name+"'", map[string]string{sshVariable: v}, nil); d.Action != ActionAsk {
			t.Errorf("%q can be written with %q", name, v)
		}
	}
	// The files of other variables are found the same way.
	for name, v := range map[string]string{"BASH_ENV": "$PWD//a", "PIP_CONFIG_FILE": "${PWD}//a", "KUBECONFIG": "/b:$PWD//a", "GIT_CONFIG_GLOBAL": "/proc/self/cwd/a"} {
		if d := judgeAllowed(t, "echo x > a", map[string]string{name: v}, nil); d.Action != ActionAsk {
			t.Errorf("a can be written with %s=%s", name, v)
		}
	}
}

// TestSSHNoteAndGateAgree: there is a note for a value exactly when the gate judges some
// command in another way because of it.
func TestSSHNoteAndGateAgree(t *testing.T) {
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	parts := []string{"ssh ", "ssh ", "-F ", "-i ", "-p ", "-l ", "-o ", "IdentityFile=", "ProxyCommand=", "cfg", "22", "'", "\"", "\"", "\\", "\\\n", "$HOME/", "$HOME", "~/", "$PWD/", "$PWD", "$OLDPWD", "\"$OLDPWD\"", "$PORT", "\"$PORT\"", "\"$PORT\"", "${P:-2}", "\"${!P}\"", "%h", "*", " ", " ", " ", "sh -c ", ";", "$'", "HOME=/x ", "A=", "$(", ")", "`", "\"$PATH\"", "\"$SSH_AUTH_SOCK\"", "$1", "\"$@\"", "\"$_\"", "env ", "ENV", "/k"}
	values := append(append([]string{"ssh -p \"$OLDPWD\"", "ssh -p \"$HOME\"", "ssh -p \"$PATH\"", nested("ssh -v", 9), nested("ssh -p \"$PORT\"", 9)}, untoldSSHValues...), toldSSHValues...)
	n := 6000
	if testing.Short() || raceDetector {
		n = 1500
	}
	for range n {
		v := "ssh "
		for range 1 + r.Intn(8) {
			v += parts[r.Intn(len(parts))]
		}
		values = append(values, v)
	}
	notes := 0
	for _, v := range values {
		cmds := []string{"echo x > zzz", "cd a", "ZZZ=1 git fetch", "make ZZZ=1", "HOME=/x git fetch", "make HOME=/x", "make PWD=/x"}
		for _, name := range append(identifier.FindAllString(v, -1), readSSHCommand(v).reads...) {
			if name != "HOME" && name != "PWD" {
				cmds = append(cmds, name+"=1 git fetch", "make "+name+"=1")
			}
		}
		note, asks := SSHWriteNote(map[string]string{sshVariable: v}), ""
		for _, cmd := range cmds {
			if judgeAllowed(t, cmd, map[string]string{sshVariable: v}, nil).Action != judgeAllowed(t, cmd, nil, nil).Action {
				asks = cmd
				break
			}
		}
		if (note != "") != (asks != "") {
			t.Errorf("%q: the note is %q, and what asks because of it is %q", v, note, asks)
		}
		if note != "" {
			notes++
		}
	}
	t.Logf("%d values, %d with a note", len(values), notes)
	if notes < 100 || len(values)-notes < 100 {
		t.Error("the values do not reach both cases")
	}
}
