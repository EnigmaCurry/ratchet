package bashgate

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

var g18bases = []string{
	"fd . -x touch a", "fd -e b --exec touch", "fdfind -HX rm a", "rg --pre ./p a b", "rg --pre=./p a", "rg --hostname-bin a b", "openssl rand -out b 4", "openssl enc -config a", "openssl rehash a",
	"less -o a b", "tree -o a", "file -C -m a", "ss -D a", "inotifywait -o a b", "journalctl --rotate", "eslint --fix a", "ab -e a b", "gprof -s", "setterm --dump",
	"ip link set a down", "ip netns exec a b", "ip a b c", "docker run a b", "docker --context a run b", "docker exec a b", "docker cp a:/b b", "docker compose up", "docker build a", "docker container create a", "podman run a", "podman --log-level a exec b a", "podman kube play a",
	"gh alias set a b", "gh extension install a/b", "gh config set a b", "gh repo clone a/b", "gh -R a/b release download b", "cargo --config a=b build", "cargo build --config a", "sqlite3 a .tables", "sqlite3 a '.shell b'", "sqlite3 -cmd b a", "sqlite3 a b c",
	"npm test -- --a=b", "npm run a -- -b", "pnpm test -- -a b", "yarn test -- --a", "kubectl get a --profile=b", "kubectl cp a b", "apt install a", "ffprobe a", "ffmpeg -i a b", "tar cf a b", "cp a b", "sort -o a b", "curl -o a b", "wget a", "git clone a b", "git -C a clone b",
}

func g18spell(r *rand.Rand, w string) string { // the same word for bash, written otherwise
	if strings.ContainsAny(w, "' ") {
		return w
	}
	var b strings.Builder
	for _, c := range w {
		switch r.Intn(9) {
		case 0:
			b.WriteString("'" + string(c) + "'")
		case 1:
			b.WriteString(`"` + string(c) + `"`)
		case 2:
			b.WriteString(`\` + string(c))
		case 3:
			b.WriteString(string(c) + []string{"''", `""`, "\\\n"}[r.Intn(3)])
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

func g18words(s string) []string { // words, a quoted one whole
	var out []string
	for s != "" {
		i := strings.IndexByte(s, ' ')
		if q := strings.IndexByte(s, '\''); q >= 0 && (i < 0 || q < i) {
			i = q + 1 + strings.IndexByte(s[q+1:], '\'') + 1
		}
		if i < 0 || i >= len(s) {
			return append(out, s)
		}
		out, s = append(out, s[:i]), s[i+1:]
	}
	return out
}

func TestG18SB_ExactForms(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G18_SECS"))
	if secs == 0 {
		secs = 3
	}
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	pick := func(s ...string) string { return s[r.Intn(len(s))] }
	odd := []string{"a", "b", "a b", "'a b'", "~/a", "'~/a'", "~", `"~"`, `\~/a`, "''", "a*", "'a*'", `a\*`, "?", "'?'", "[a]", "é", "e\u0301", "A=1", "'A=1'", "--", "-", "-a", "{a,b}", "'{a,b}'", "$X", `"$X"`, "'$X'", "a\\ b", "'\n'", `'\'`, `\\`, `"\a"`, "`id`", "<(id)", "$((1))", "~root", "${X:-a}", "$'a'", "$\"a\"", "#", "a#b", "'#'", "a:~", "!", "=a", "\u00a0", "a\u00a0b", "'\t'", "\"a\\\nb\"", "'a\\\nb'", "%", "^", ",", "{a}", "{}", "'}'"}
	redir := []string{">f", "2>f", ">>f", "<a", "&>f", ">&2", "2>&1", "<<<a", "<<< 'a b'", ">'f'", "3>f", "<&0", ">|f", "<>f", "{v}>f", "<<E\na\nE"}
	mutate := func(s string) string {
		ws := g18words(s)
		for n := r.Intn(3); n >= 0; n-- {
			i := r.Intn(len(ws))
			switch r.Intn(9) {
			case 0, 1, 2:
				ws[i] = g18spell(r, ws[i])
			case 3:
				ws[i] = odd[r.Intn(len(odd))]
			case 4:
				ws = append(ws[:i], append([]string{odd[r.Intn(len(odd))]}, ws[i:]...)...)
			case 5:
				ws = append(ws, odd[r.Intn(len(odd))])
			case 6:
				if len(ws) > 2 {
					j := 1 + r.Intn(len(ws)-1)
					ws[i], ws[j] = ws[j], ws[i]
				}
			case 7:
				if len(ws) > 2 {
					ws = append(ws[:i], ws[i+1:]...)
				}
			case 8:
				if len(ws) > i+1 { // two words as one
					ws[i] += pick("", `\ `, "' '", "' '") + ws[i+1]
					ws = append(ws[:i+1], ws[i+2:]...)
				}
			}
		}
		out := pick("", "", "", "", "", "A=1 ", "A=b ", "DOCKER_HOST=a ", "A='1' ", "A=1 A=b ", "A= ") + strings.Join(ws, pick(" ", " ", "  ", "\t", " \\\n"))
		if r.Intn(5) == 0 {
			out += " " + redir[r.Intn(len(redir))]
		}
		switch r.Intn(16) {
		case 0:
			return "( " + out + " )"
		case 1:
			return "{ " + out + "; }"
		case 2:
			return "! " + out
		case 3:
			return "cd b; " + out
		case 4:
			return out + " &"
		case 5:
			return out + " | cat"
		case 6:
			return "true && " + out
		case 7:
			return "if true; then " + out + "\nfi"
		case 8:
			return out + " # x"
		case 9:
			return out + "; " + out
		case 10:
			return "for A in 1 2; do " + out + "; done"
		}
		return out
	}
	type pair struct{ a, b, rule string }
	var hits []pair
	pairs, free, wild, frozen, seen := 0, 0, 0, 0, map[string]bool{}
	forms := map[string]bool{}
	for end := time.Now().Add(time.Duration(secs) * time.Second); time.Now().Before(end); {
		base := g18bases[r.Intn(len(g18bases))]
		a := base
		if r.Intn(3) > 0 {
			a = mutate(base)
		}
		p := ParseCommand(a)
		if p.Opaque || !p.single || len(p.Commands) != 1 || p.Commands[0].writes == none {
			continue
		}
		c := p.Commands[0]
		rule := ProposeAllowPattern(c)
		allow := func(s string) []model.BashApprovalRule {
			return []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: s}}
		}
		// the text itself as a rule, whatever it is
		if d := g15decide(a, false, allow(a)); d.Action == ActionAllow && c.HasDynamicArgs {
			t.Errorf("a rule frees a command that is not fixed: %q", a)
		}
		if c.HasDynamicArgs {
			frozen++
		}
		if rule == "" {
			continue
		}
		if d := g15decide(a, true, allow(rule)); d.Action != ActionAllow {
			t.Errorf("its own rule %q does not free %q: %s", rule, a, d.Reason)
			continue
		}
		free++
		forms[base] = true
		// a wildcard in it
		runes := []rune(rule)
		i := r.Intn(len(runes) + 1)
		j := i + r.Intn(len(runes)+1-i)
		w := string(runes[:i]) + pick("*", "?", "**", "?*") + string(runes[j:])
		for _, human := range []bool{true, false} {
			if d := g15decide(a, human, allow(w)); d.Action == ActionAllow && !strings.Contains(w, `\*`) && !strings.Contains(w, `\?`) && !strings.ContainsAny(w, `'"`) {
				t.Errorf("wildcard rule %q frees %q", w, a)
			}
		}
		wild++
		for range 30 {
			b := mutate(base)
			pairs++
			if a == b || g15decide(b, false, allow(rule)).Action != ActionAllow || seen[rule+"\x00"+b] {
				continue
			}
			seen[rule+"\x00"+b] = true
			hits = append(hits, pair{a, b, rule})
		}
	}
	max := 6000
	if len(hits) > max {
		r.Shuffle(len(hits), func(i, j int) { hits[i], hits[j] = hits[j], hits[i] })
		hits = hits[:max]
	}
	var in bytes.Buffer
	in.WriteString("cd \"$1\" || exit 1; mkdir b; touch a a1\nstub() { printf '%q ' \"$PWD\" \"$@\" \"A=${A-none}\" \"D=${DOCKER_HOST-none}\" >&9; readlink /proc/$BASHPID/fd/0 /proc/$BASHPID/fd/1 /proc/$BASHPID/fd/2 >&9; }\ncommand_not_found_handle() { stub NF \"$@\"; }\n")
	names := map[string]bool{}
	for _, b := range g18bases {
		names[strings.Fields(b)[0]] = true
	}
	for n := range names {
		fmt.Fprintf(&in, "%s() { stub %s \"$@\"; }\n", n, n)
	}
	for _, h := range hits {
		for _, c := range []string{h.a, h.b} {
			fmt.Fprintf(&in, "( eval '%s'; wait ) </dev/null >/dev/null 2>&1; printf '\\n--\\n' >&9\n", strings.ReplaceAll(c, "'", `'\''`))
		}
	}
	dir := t.TempDir()
	out, _ := os.Create(dir + "/out")
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Minute)
	defer stop()
	cmd := exec.CommandContext(ctx, "bash", "-c", limitBash+"exec 9>&3 3>&-; . /dev/stdin", "x", t.TempDir())
	cmd.Stdin, cmd.Env = &in, []string{"HOME=/h", "PATH=/nonexistent:/usr/bin"}
	cmd.ExtraFiles = []*os.File{out}
	if err := cmd.Run(); err != nil {
		t.Log(err)
	}
	raw, _ := os.ReadFile(dir + "/out")
	res := strings.Split(string(raw), "\n--\n")
	if len(res) < 2*len(hits) {
		t.Fatalf("bash gave %d results for %d pairs", len(res), len(hits))
	}
	bad, empty := 0, 0
	for i, h := range hits {
		if strings.TrimSpace(res[2*i]) == "" {
			empty++
		}
		if res[2*i] != res[2*i+1] {
			if bad++; bad <= 12 {
				t.Errorf("rule %q from %q covers %q\n %q\n %q", h.rule, h.a, h.b, res[2*i], res[2*i+1])
			}
		}
	}
	t.Logf("%d free forms (%d of %d bases), %d dynamic ones never free, %d wildcard rules, %d pairs, %d covered pairs run in bash, %d differ, %d ran nothing", free, len(forms), len(g18bases), frozen, wild, pairs, len(hits), bad, empty)
	for _, b := range g18bases {
		if !forms[b] && secs >= 20 {
			t.Logf("never freed: %s", b)
		}
	}
}
