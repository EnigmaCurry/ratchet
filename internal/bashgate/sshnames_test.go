package bashgate

import (
	"context"
	"fmt"
	"math/rand"
	"os/exec"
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
	// a token
	"ssh -i ~/.ssh/id_%h", "ssh -o ControlPath=~/.ssh/cm-%r@%h:%p", "ssh -o IdentityFile=%d/.ssh/k", "ssh -S %C", "ssh -i a%%%h", `ssh -o "ProxyCommand=sh %h"`, `ssh -o "ProxyCommand=/workspace/w.%h"`, "ssh -o CertificateFile=k%u",
	// quotes that the gate does not read
	"ssh -F $'cfg'", "ssh -F$'cfg'", `ssh -F $'\x63fg'`, "ssh $'-Fcfg'", "ssh -o $'IdentityFile=k'", "ssh -o IdentityFile=$'k'", `ssh -F $"cfg"`,
	nested("ssh -F $X", 1), nested("ssh -F $X", 5), nested("ssh -F cfg", 18),
}

var toldSSHValues = []string{
	"", "ssh", "ssh -v", "ssh -F cfg", "ssh -F ~/cfg", "ssh -F ~", "ssh -F $HOME/cfg", `ssh -F "${HOME}/my cfg"`, "ssh -F $PWD/cfg -i $PWD/k", "ssh -F ${PWD}/cfg", "ssh -i /a/$HOME/k", "/usr/bin/ssh -F /a", "/workspace/wrap -v",
	`ssh -l $USER -p "$PORT"`, "ssh -o User=$USER -o Port=$P", "ssh -oStrictHostKeyChecking=accept-new", "ssh -W %h:%p", "ssh -J %r@jump", "ssh -i a%%h", "ssh -i a%20b",
	`ssh -o ProxyCommand="nc %h %p"`, `ssh -o "ProxyCommand=ssh -W [%h]:%p jump"`, `ssh -o ProxyCommand="ssh -F ~/c -W %h:%p -l $USER jump"`, `ssh -o "ProxyCommand cloudflared access ssh --hostname %h"`, `ssh -o ProxyCommand="/usr/bin/nc -X 5 -x 127.0.0.1:9050 %h %p"`,
	`sh -c 'ssh -F cfg "$@"'`, `sh -c "exec ssh -F cfg \"\$@\"" --`, "sh -c 'ssh -F cfg $*'", "LC_ALL=$LANG ssh -F cfg", "sh -c '[ -f /a ] && ssh -F /a'", "ssh -F a{b", "ssh -F {a}",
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
		if note := SSHWriteNote(map[string]string{sshVariable: v}); note != "" {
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
	if note := SSHWriteNote(map[string]string{sshVariable: "ssh -F $X" + strings.Repeat("é", 5000)}); len(note) > 600 {
		t.Errorf("the note is %d bytes long", len(note))
	}
}

// TestSSHNamesInShells runs made-up values as git does, in the shells that are here, with
// a program in the place of ssh that prints its words. Each file that ssh would open must
// ask when the bot writes it.
func TestSSHNamesInShells(t *testing.T) {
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
		untold := SSHWriteNote(env) != ""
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
