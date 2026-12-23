package bashgate

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
		name := filepath.Base(strings.TrimSpace(line))
		if name == "." || strings.HasPrefix(line, "#") {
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

var (
	installedPackages = regexp.MustCompile(`apt-get install((?: +[^ &;|]+)+)`)
	installedPrograms = regexp.MustCompile(`/usr/local/s?bin/[A-Za-z0-9_.-]+|playwright@[0-9.]+`)
	heredoc           = regexp.MustCompile(`<<-?['"]?([A-Za-z_]+)`)
)

// dockerfilePrograms is what the last stage of a Dockerfile installs: its base
// image, the packages, and the programs it puts on PATH itself.
func dockerfilePrograms(dockerfile string) []string {
	var found []string
	var instruction, end string
	for _, line := range strings.Split(dockerfile, "\n") {
		if end != "" {
			if strings.TrimSpace(line) == end {
				end = ""
			}
			continue
		}
		if line = strings.TrimSpace(line); line == "" || line[0] == '#' {
			continue
		}
		text, more := strings.CutSuffix(line, "\\")
		if instruction += " " + strings.TrimSpace(text); more {
			continue
		}
		if m := heredoc.FindStringSubmatch(instruction); m != nil {
			end = m[1]
		}
		instruction = strings.TrimSpace(instruction)
		if strings.HasPrefix(instruction, "FROM ") {
			found = []string{instruction}
		}
		for _, m := range installedPackages.FindAllStringSubmatch(instruction, -1) {
			for _, name := range strings.Fields(m[1]) {
				if name[0] != '-' {
					found = append(found, name)
				}
			}
		}
		found = append(found, installedPrograms.FindAllString(instruction, -1)...)
		instruction = ""
	}
	slices.Sort(found)
	return slices.Compact(found)
}

// TestImageListingIsForThisDockerfile fails when the Dockerfile installs something
// else than when the listing was made.
func TestImageListingIsForThisDockerfile(t *testing.T) {
	dockerfile, err := os.ReadFile(filepath.Join("..", "..", "deploy", "sandbox", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	listing, err := os.ReadFile(imageListing)
	if err != nil {
		t.Fatal(err)
	}
	programs := dockerfilePrograms(string(dockerfile))
	for _, want := range []string{"FROM debian:trixie-slim", "gawk", "docker-compose-plugin", "gh", "/usr/local/bin/doctl", "/usr/local/bin/ratchet-mcp"} {
		if !slices.Contains(programs, want) {
			t.Errorf("%q is not found in the Dockerfile: %q", want, programs)
		}
	}
	hash := func(programs []string) string {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(programs, "\n"))))
	}
	if want := hash(programs); !strings.Contains(string(listing), "\n# dockerfile-programs: "+want+"\n") {
		t.Errorf("the Dockerfile installs other programs than when %s was made: review the new names, put them into the listing and into programs.tsv, and write down this hash: %s", imageListing, want)
	}
	for _, change := range [][2]string{{"        gawk \\\n", "        gawk \\\n        mc \\\n"}, {"        ripgrep \\\n", ""}, {"--no-install-recommends gh ", "--no-install-recommends gh hub "}} {
		changed := strings.Replace(string(dockerfile), change[0], change[1], 1)
		if changed == string(dockerfile) || hash(dockerfilePrograms(changed)) == hash(programs) {
			t.Errorf("putting %q in the place of %q is not noticed", change[1], change[0])
		}
	}
}
