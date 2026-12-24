package bashgate

import (
	"crypto/sha256"
	"fmt"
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

// TestCrossToolClasses: a program with a target in front of its name has the class of the
// one without, for both targets.
func TestCrossToolClasses(t *testing.T) {
	known := programInventory(t)
	n := 0
	for name, class := range known {
		for _, target := range []string{"x86_64-linux-gnu-", "aarch64-linux-gnu-"} {
			plain, ok := strings.CutPrefix(name, target)
			if !ok {
				continue
			}
			n++
			if got, ok := known[plain]; ok && got != class {
				t.Errorf("%s: %s, but %s is %s", name, class, plain, got)
			}
			if other := map[bool]string{true: "aarch64-linux-gnu-", false: "x86_64-linux-gnu-"}[target[0] == 'x'] + plain; known[other] != class {
				t.Errorf("%s: %s, but %s is %q", name, class, other, known[other])
			}
		}
	}
	if n != 72 || known["gp-archive"] != known["gprofng-archive"] {
		t.Errorf("%d names with a target; gp-archive is %s, gprofng-archive %s", n, known["gp-archive"], known["gprofng-archive"])
	}
}

// TestProgramInventoryIsComplete holds the names in testdata/image-programs.txt, or
// in the file that RATCHET_PROGRAM_LISTING names, against the inventory.
func TestProgramInventoryIsComplete(t *testing.T) {
	file := os.Getenv("RATCHET_PROGRAM_LISTING")
	if file == "" {
		file = imageListing
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	known := programInventory(t)
	var missing []string
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		name, _, _ := strings.Cut(line, "\t") // behind it stands where the name is from
		name = filepath.Base(strings.TrimSpace(name))
		if name == "." || strings.HasPrefix(line, "#") || name == "X11" { // no program: a link to /usr/bin itself, which ls shows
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

var imageListing = filepath.Join("testdata", "image-programs.txt")

// dockerfileHash is over every line of a Dockerfile but blank ones and comments: what
// puts a program on PATH has too many forms to list them. Lines with # in a file
// that the Dockerfile holds are left out too; a program's name is never there.
func dockerfileHash(dockerfile string) string {
	h := sha256.New()
	for _, line := range strings.Split(dockerfile, "\n") {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			fmt.Fprintln(h, line)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

// TestImageListingIsForThisDockerfile fails when the Dockerfile is another than
// when the listing was made.
func TestImageListingIsForThisDockerfile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	listing, err := os.ReadFile(imageListing)
	if err != nil {
		t.Fatal(err)
	}
	dockerfile := string(raw)
	want := dockerfileHash(dockerfile)
	if !strings.Contains(string(listing), "\n# dockerfile: "+want+"\n") {
		t.Errorf("the Dockerfile has changed since %s was made. If it puts another program on PATH, put the name into the listing and, with its class, into programs.tsv. Then write down this hash: %s", imageListing, want)
	}
	for _, more := range []string{"RUN npm install -g x", "RUN pip install x", "RUN apt install x", "RUN apt-get -y install x", "COPY x /usr/bin/x", "ADD x /usr/local/bin/", "FROM debian:sid"} {
		if dockerfileHash(dockerfile+"\n"+more) == want {
			t.Errorf("%q is not noticed", more)
		}
	}
	if changed := strings.Replace(dockerfile, "        ripgrep \\\n", "", 1); changed == dockerfile || dockerfileHash(changed) == want {
		t.Error("a package less is not noticed")
	}
	if dockerfileHash("# a comment\n\n"+dockerfile) != want {
		t.Error("a comment changes the hash")
	}
}
