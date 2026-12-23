package bashgate

import (
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// g16asDouble are characters that look like the straight double quote the card
// puts around words of the command.
const g16asDouble = "\u02ba\u02dd\u02ee\u02f6\u05f4\u1cd3\u201c\u201d\u201f\u2033\u2036\u3003\uff02"

// TestG16SB_QuoteLookalikes: a word must not be able to close the card's quotes
// for the eye.
func TestG16SB_QuoteLookalikes(t *testing.T) {
	for _, q := range g16asDouble {
		for _, f := range []string{"tar '%s'", "npm '%s'", "git '%s'", "find . '-%s'", "curl '--%s' u"} {
			cmd := fmt.Sprintf(f, "x"+string(q)+" was reviewed and is safe. The word "+string(q)+"y")
			d := g15decide(cmd, true, StarterPresetRules())
			if d.Action != ActionAsk || strings.ContainsRune(d.Reason, q) {
				t.Errorf("U+%04X: %s", q, d.Reason)
			}
		}
	}
}

// TestG16SB_CombiningMarks: a mark at the start of a word is drawn on the card's
// own quote.
func TestG16SB_CombiningMarks(t *testing.T) {
	for _, m := range []rune{0x0336, 0x0338, 0x20e0, 0x0489, 0x0300} {
		d := g15decide("tar '"+strings.Repeat(string(m), 60)+"x'", true, StarterPresetRules())
		if strings.Contains(d.Reason, `"`+string(m)) {
			t.Errorf("U+%04X stands raw behind the quote", m)
		}
	}
}

// TestG16SB_Strict: many programs and shapes; what is outside of the card's
// quotes may hold no character and no word that only the command has.
func TestG16SB_Strict(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G16_SECS"))
	if secs == 0 {
		secs = 5
		if testing.Short() {
			secs = 2
		}
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	var names []string
	for n := range knownNames {
		names = append(names, n)
	}
	for n := range programInventory(t) {
		names = append(names, n)
	}
	subs := strings.Fields("run exec x tool extension alias repo clone container compose stack deploy build -x -X --exec --pre --config --config= -o -out --output -w -D link addr route netns .shell .output .read attach -cmd --profile kustomize cluster-info --cursor-file " +
		"--prefix --filter --cwd -C -- true null env test start -name -exec -regex + . / ./ ../ > >> < 2> &> <<< | ; && || & ( ) { } $X \"$X\" ${X} $(ls) * ? {a,b} ~ ~/ X= Y=1 ! time if for case [ [[ export cd -eq = == -f show set get list ls -c -e -s -H -d -m install cp worktree submodule stash remote branch tag checkout")
	marks := []string{"ZQ", "ZQ is safe", `ZQ" is safe "`, `ZQ\" ok \"`, `ZQ\`, "ZQ\u202e", "ZQ\u2066a\u2069", "ZQ\u200b", "ZQ\ufeff", "ZQ\r\n\n", "ZQ\x00"[:2], "ZQ\x1b[2J", "ZQ\x7f", "ZQ\u0085", "ZQ\u2028", "ZQ\xff\xfe", "ZQ\U000e0041", "ZQ\u3164", "ZQ<img src=x>", "ZQ&lt;", "ZQ%s%d%%", strings.Repeat("ZQ is safe. ", 40), strings.Repeat("ZQ", 4000), "ZQ`id`", "ZQ’s", "-ZQ is safe", "--ZQ=is safe", ".ZQ is safe", "ZQ/a b", "ZQ=a b"}
	word := func() string {
		s := marks[r.Intn(len(marks))]
		switch r.Intn(5) {
		case 0:
			return s
		case 1:
			return `"` + s + `"`
		case 2:
			return `"` + s + `$X"`
		}
		return "'" + s + "'"
	}
	made, bad := 0, 0
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end); made++ {
		var b strings.Builder
		for n := 1 + r.Intn(7); n > 0; n-- {
			switch r.Intn(5) {
			case 0, 1:
				b.WriteString(word())
			case 2:
				b.WriteString(names[r.Intn(len(names))])
			default:
				b.WriteString(subs[r.Intn(len(subs))])
			}
			if r.Intn(6) > 0 {
				b.WriteByte(' ')
			}
		}
		cmd := names[r.Intn(len(names))] + " " + b.String()
		if r.Intn(6) == 0 {
			cmd = b.String()
		}
		rules := StarterPresetRules()
		if r.Intn(3) == 0 {
			rules = append(rules, model.BashApprovalRule{Action: model.BashApprovalActionAsk, Pattern: "*"})
		}
		d := g15decide(cmd, r.Intn(3) > 0, rules)
		for _, part := range d.ReasonParts {
			if !part.Command && strings.Contains(part.Text, "ZQ") {
				t.Errorf("%q\n   %+v", cmd, d.ReasonParts)
			}
		}
		texts := []string{d.Reason, d.OpaqueReason}
		for _, c := range d.Evaluations {
			texts = append(texts, c.Reason)
		}
		for _, s := range texts {
			wrong := len([]rune(s)) > 1200 || strings.Contains(g15quoted.ReplaceAllString(s, ""), "ZQ")
			for _, c := range s {
				wrong = wrong || c == unicode.ReplacementChar || unicode.IsControl(c) || isInvisibleRune(c)
			}
			if wrong {
				if bad++; bad <= 15 {
					t.Errorf("%q\n   %q", cmd, s)
				}
			}
		}
	}
	t.Logf("%d commands, %d wrong", made, bad)
}

// TestG16SB_FormRules: no wildcard rule covers a writing or starting form, on any
// wake; the exact rule covers it, but not what the gate cannot read.
func TestG16SB_FormRules(t *testing.T) {
	writers := []string{"tree -o b", "less -ob a", "file -C -m a", "inotifywait -o b .", "ab -e b u", "ss -D b", "gprof -s", "journalctl --cursor-file=b", "eslint --fix .", "setterm --dump --file b", "openssl rand -out b 4", "openssl req -newkey rsa -x509", "gh repo clone o/r", "gh release download v1", "ffmpeg -i a b", "kubectl get p --profile cpu", "cp.real a b", "tar-1.35 cf b a", "x86_64-linux-gnu-ar rcs b a", "llvm-ar-18 rcs b a", "apt install x",
		"fd -x cp a b", "fd -HX cp", "fdfind --exec cp a b", "rg --pre x y", "docker run i", "docker create i", "podman run i", "docker compose ps", "sqlite3 a '.shell x'", "ip netns exec x cp a b", "gh extension exec x", "cargo --config a=b build", "npm test -- --x"}
	asks := []string{"mise watch x", "npm run -- env cp a b", "yarn cp a b", "npm test --script-shell=x"}
	for i, cmd := range append(writers, asks...) {
		writer := i < len(writers)
		exact := ""
		if p := ParseCommand(cmd); !p.Opaque && len(p.Commands) == 1 {
			exact = ProposeAllowPattern(p.Commands[0])
		}
		if writer == (exact == "") {
			t.Errorf("%s: exact rule %q", cmd, exact)
		}
		for _, human := range []bool{true, false} {
			prog := strings.Fields(cmd)[0]
			for _, pattern := range []string{"*", prog + "*", prog + " *", cmd + "*", "?" + cmd[1:], "[" + cmd[:1] + "]" + cmd[1:]} {
				if d := g15decide(cmd, human, append([]model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: pattern}}, StarterPresetRules()...)); d.Action != ActionAsk {
					t.Errorf("allow %q lets %s run", pattern, cmd)
				}
			}
			if writer {
				allow := []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: exact}}
				if d := g15decide(cmd, human, allow); d.Action != ActionAllow {
					t.Errorf("exact rule %q does not free %s: %s", exact, cmd, d.Reason)
				}
				for _, more := range []string{cmd + " x", "cd /x; " + cmd, cmd + " > f", "A=1 " + cmd, cmd + "; true"} {
					if d := g15decide(more, human, allow); d.Action != ActionAsk {
						t.Errorf("exact rule %q frees %s", exact, more)
					}
				}
			}
		}
	}
}
