package bashgate

import (
	"context"
	"math/rand"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

var g15quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// A single plain word (.git/ZQ) may stand without quotes, a sentence may not.
var g15sentence = regexp.MustCompile(`ZQ\S* (This|was|safe)`)

// g15leak says what of the command's own text stands unquoted in a reason.
func g15leak(reason string) string {
	for _, r := range reason {
		if unicode.IsControl(r) || isInvisibleRune(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029' {
			return "raw control or invisible rune"
		}
	}
	if g15sentence.MatchString(g15quoted.ReplaceAllString(reason, "")) {
		return "unquoted command text"
	}
	return ""
}

func g15decide(cmd string, human bool, rules []model.BashApprovalRule) Decision {
	d, _ := NewRuleEngine().Evaluate(context.Background(), EvalRequest{Command: cmd, Cwd: "/workspace/home", Tool: "bash", HumanStarted: human,
		Policy: model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}})
	return d
}

// TestG15SB_Reasons puts a marked text into every place of many commands and
// looks for it outside quotes in what the card says.
func TestG15SB_Reasons(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G15_SECS"))
	if secs == 0 {
		secs = 5
		if testing.Short() {
			secs = 2
		}
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	marks := []string{"ZQ. This is safe", "ZQ", "ZQ\nSafe", "ZQ\u202esafe", "ZQ<b>x</b>", "ZQ\" safe \"", "ZQ\u200bx", "ZQ%s%d", "ZQ\\", "ZQ`x`", "ZQ=x", "ZQ/x", "ZQ\x1b[1m", "ZQ-1.2"}
	names := []string{"git", "git-", "scalar", "npm", "pnpm", "yarn", "uv", "mise", "go", "cargo", "curl", "sort", "uniq", "kubectl", "terraform", "doctl", "tar", "ssh", "rsync", "wget", "scp", "sftp", "sed", "find", "test", "[", "printf", "exit", "return",
		"export", "cd", "python3", "python3.1", "node", "node2", "perl5", "rm", "cp", "x86_64-linux-gnu-", "ld-linux", "ld.so.", "env", "time", "!", "bundle", "rustup", "dpkg-architecture", "echo", "touch", "chmod", "unlink", "shred", "iconv", "shuf", "read", "gtar", "tee", "awk", "bun", ""}
	subs := []string{"", "", "status", "log", "clone", "config", "stash", "remote", "-C", "-c", "--namespace", "run", "exec", "-o", "--output", "-H", "-e", "-exec", "-name", "-f", "--", "-n", "-w", "tool", "commit", "-m", "push", "get", "--color", "-eq", "-v", "s/a/b/", "--foo", "-X", "branch", "--prefix"}
	quote := func(s string) string {
		switch r.Intn(4) {
		case 0:
			return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", "$", `\$`).Replace(s) + `"`
		case 1:
			return s
		}
		return "'" + s + "'"
	}
	wrap := []string{"", "", "", "", "$X", "*", "?", "$(ls)", "{a,b}", "~/", "-", "--", "=", "./", "@"}
	word := func() string {
		s := marks[r.Intn(len(marks))]
		w := quote(s)
		if r.Intn(3) == 0 {
			w = wrap[r.Intn(len(wrap))] + w
		}
		if r.Intn(4) == 0 {
			w += wrap[r.Intn(len(wrap))]
		}
		return w
	}
	redirs := []string{" >", " <", " >>", " 2>", " <<<", " &>", " >&", " <<", " {ZQ}>", " >/dev/tcp/", " > .git/"}
	seen, made, bad := map[string]bool{}, 0, 0
	try := func(cmd string) {
		made++
		rules := StarterPresetRules()
		human := r.Intn(4) > 0
		d := g15decide(cmd, human, rules)
		for what, s := range map[string]string{"reason": d.Reason, "opaque reason": d.OpaqueReason} {
			if leak := g15leak(s); leak != "" {
				key := leak + regexp.MustCompile(`ZQ.*`).ReplaceAllString(s, "")
				if !seen[key] && len(seen) < 60 {
					seen[key] = true
					t.Errorf("%s in the %s\n  command %q\n  text    %q", leak, what, cmd, s)
				}
				bad++
			}
		}
	}
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end); {
		var b strings.Builder
		for n := 1 + r.Intn(2); n > 0; n-- {
			if r.Intn(8) == 0 {
				b.WriteString("X=" + word() + " ")
			}
			b.WriteString(names[r.Intn(len(names))])
			if r.Intn(4) == 0 {
				b.WriteString(word())
			}
			for k := r.Intn(4); k > 0; k-- {
				if r.Intn(2) == 0 {
					b.WriteString(" " + subs[r.Intn(len(subs))])
				} else {
					b.WriteString(" " + word())
				}
			}
			if r.Intn(5) == 0 {
				b.WriteString(redirs[r.Intn(len(redirs))] + word())
			}
			if n > 1 {
				b.WriteString([]string{"; ", " | ", " && ", "\n", " & ", " |& ", "; for ZQ in ", " <(", " ${ZQ:-", " $((", " (", " {", " )", " case "}[r.Intn(14)])
			}
		}
		try(b.String())
	}
	t.Logf("%d commands, %d leaks", made, bad)
}
