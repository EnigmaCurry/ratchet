package bashgate

import (
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The rules editor marks these rules "Has no effect: ... no rule can allow it",
// but each one does free the command beside it on a timer.
func TestRound16NoEffectMarkIsTrue(t *testing.T) {
	rows := [][2]string{
		{"pipx run*", "pipx runpip black list"},
		{"podman container run*", "podman container runlabel install img"},
		{"find . -name -exec", "find . -name -exec"},
	}
	var pats []string
	for _, r := range rows {
		pats = append(pats, r[0])
	}
	for i, marked := range webNotesOf(t, "noEffectRuleNote", pats) {
		if engineAsks(t, NewRuleEngine(), rows[i][1], false).Action != ActionAsk {
			t.Errorf("%q runs without a rule: the row proves nothing", rows[i][1])
		}
		d := engineAsks(t, NewRuleEngine(), rows[i][1], false, model.BashApprovalRule{Action: "allow", Pattern: rows[i][0]})
		if marked && d.Action != ActionAsk {
			t.Errorf("rule %q is marked \"Has no effect\" but lets %q run", rows[i][0], rows[i][1])
		}
	}
}

// A rule marked "Has no effect" must not free any command on a timer.
func TestZZMarkFuzz(t *testing.T) {
	t.Parallel()
	ls, _ := os.ReadDir("/usr/bin")
	var names []string
	for _, e := range ls {
		names = append(names, e.Name())
	}
	for n := range programInventory(t) {
		names = append(names, n)
	}
	vocab := strings.Fields("run runpip runlabel exec x en env ext extension alias build builder buildx builds create cp compose container image images service stack deploy ps logs kube play tool uvx pip list e ex exe exec-env status log rebase -x -X --exec --exec-batch --pre --pre-glob --config --config=a -exec -execdir -ok -name -e -E -t -c -m -V --version --help -h -- - '' a.py ./a a b/c -C --context --directory -R o/r edit watch w which shell run-script test t install info show help get -n -s -q unshare -a -v play-x rebuild generate systemd machine compose-x envrc tool-stub en-x ls remote stash tag view update -o x=1 .sh")
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	heavy := []string{}
	seen := map[string]bool{}
	for _, c := range alwaysAskCommands() {
		p := strings.Fields(c)[0]
		if strings.Contains(c, " ") && !seen[p] {
			seen[p] = true
			heavy = append(heavy, p)
		}
	}
	for _, p := range webTabledPrograms() {
		heavy = append(heavy, p, p, p+"3", p+"-1.2")
	}
	tableWords := webVocabulary()
	var pats, from []string
	try := func(cmd string) {
		p := ParseCommand(cmd)
		if p.Opaque || len(p.Commands) != 1 {
			return
		}
		exact := ProposeAllowPattern(p.Commands[0])
		if exact == "" {
			return
		}
		for k := 0; k < 4; k++ {
			at := r.Intn(len(exact) + 1)
			pat := exact[:at] + "*"
			switch k {
			case 0:
				pat = exact
			case 1:
				end := at + r.Intn(len(exact)-at+1)
				pat += exact[end:]
			}
			if allowRuleMatches(p.Commands[0], pat) {
				pats, from = append(pats, pat), append(from, cmd)
			}
		}
	}
	for _, n := range names {
		for _, a := range []string{"", " a", " a b", " --version", " -l x"} {
			try(n + a)
		}
	}
	tabled := webTabledPrograms()
	rounds := 250000
	if testing.Short() {
		rounds = 40000
	} else if raceDetector {
		rounds = 80000
	}
	for i := 0; i < rounds; i++ {
		c := heavy[r.Intn(len(heavy))]
		for k := r.Intn(5); k >= 0; k-- {
			c += " " + vocab[r.Intn(len(vocab))]
		}
		try(c)
		c = tabled[r.Intn(len(tabled))]
		if r.Intn(2) == 0 {
			c = "git"
		}
		for k := r.Intn(4); k >= 0; k-- {
			w := tableWords[r.Intn(len(tableWords))]
			if ParseCommand(c+" "+w).Opaque && r.Intn(5) > 0 {
				continue
			}
			c += " " + w
		}
		try(c)
	}
	bad := map[string]bool{}
	n := 0
	for at := 0; at < len(pats); at += 100000 {
		end := min(at+100000, len(pats))
		for i, m := range webNotesOf(t, "noEffectRuleNote", pats[at:end]) {
			if !m || bad[pats[at+i]] {
				continue
			}
			pat, cmd := pats[at+i], from[at+i]
			d := engineAsks(t, NewRuleEngine(), cmd, false, model.BashApprovalRule{Action: "allow", Pattern: pat})
			if d.Action != ActionAsk {
				bad[pat] = true
				if n++; n < 80 {
					t.Errorf("marked, but frees: rule %q command %q", pat, cmd)
				}
			}
		}
	}
	t.Logf("%d rules, %d wrong marks", len(pats), n)
}
