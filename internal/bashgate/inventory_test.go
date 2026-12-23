package bashgate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// programInventory reads testdata/programs.tsv: name to class.
func programInventory(t *testing.T) map[string]programClass {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "programs.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	classes := map[string]programClass{}
	last := ""
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 4 {
			t.Fatalf("bad line %q", line)
		}
		if f[0] <= last {
			t.Errorf("%q is not in order, or twice", f[0])
		}
		last = f[0]
		classes[f[0]] = programClass(f[1])
	}
	return classes
}

// TestProgramInventory: the gate's lists give every program of the sandbox image
// the class that was reviewed, and the gate acts on it.
func TestProgramInventory(t *testing.T) {
	count := map[programClass]int{}
	for name, want := range programInventory(t) {
		count[want]++
		usual, _ := usualName(name)
		if got := programClassOf(usual); got != want {
			t.Errorf("%s: %s, reviewed as %s", name, got, want)
			continue
		}
		asks := func(args string) bool {
			t.Helper()
			return judgeIn(t, name+args, "", nil, nil).Action == ActionAsk
		}
		for _, prefix := range []string{"", "/usr/bin/", "../bin/"} {
			if name == "[" || name == "test" {
				continue // reads its arguments
			}
			d := judgeIn(t, prefix+name+" a b", "", nil, nil)
			always := engineAsks(t, NewRuleEngine(), prefix+name+" a b", false, starterRulesBelow("*")...)
			switch want {
			case classWriter, classStarter, classAsks:
				if d.Action != ActionAsk || always.Action != ActionAsk {
					t.Errorf("%s%s (%s) runs", prefix, name, want)
				}
				if want == classWriter == d.Opaque {
					t.Errorf("%s%s (%s): opaque is %v", prefix, name, want, d.Opaque)
				}
			case classPlain:
				if d.Opaque || d.Action == ActionAsk && d.MatchedRuleIndex < 0 {
					t.Errorf("%s%s (%s) asks: %s", prefix, name, want, d.Reason)
				}
			}
		}
		switch want {
		case classWriter:
			if !asks(" a b; git status") || !asks(" --version") {
				t.Errorf("%s runs next to git, or with --version", name)
			}
		case classInterpreter:
			if !asks(" -e x") || !asks("") || asks(" ./x") {
				t.Errorf("%s does not run only as INTERPRETER FILE", name)
			}
		}
	}
	t.Logf("%v", count)
}

// starterRulesBelow is the starter preset below an allow rule.
func starterRulesBelow(allow string) []model.BashApprovalRule {
	return append([]model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: allow}}, StarterPresetRules()...)
}

// TestProgramInventoryIsComplete holds a listing of a real image, one name per
// line, against the inventory. RATCHET_PROGRAM_LISTING names the file. In the
// image: compgen -c with an empty bash, or for every folder on PATH: ls.
func TestProgramInventoryIsComplete(t *testing.T) {
	file := os.Getenv("RATCHET_PROGRAM_LISTING")
	if file == "" {
		t.Skip("RATCHET_PROGRAM_LISTING names no listing")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	known := programInventory(t)
	var missing []string
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		name := filepath.Base(strings.TrimSpace(line))
		if name == "." {
			continue
		}
		n++
		if known[name] == "" && !shellKeywords[name] && !slices.Contains(bashBuiltins, name) {
			missing = append(missing, name)
		}
	}
	if n == 0 {
		t.Fatal("the listing is empty")
	}
	if len(missing) > 0 {
		t.Errorf("%d of %d programs are not in testdata/programs.tsv: %s", len(missing), n, strings.Join(missing, " "))
	}
}
