package bashgate

import (
	"math/rand"
	"regexp"
	"strings"
	"testing"
)

// expansionValues are what the variable $E may hold when the script runs.
var expansionValues = []string{"", "x", "-Icmd", "--output=x", "--upload-pack=cmd", "--", "a --rsh=cmd", "ext::cmd", "::cmd"}

// fuzzWord is one word of the script and what bash makes of it for a value of $E.
type fuzzWord struct {
	src    string
	expand func(e string) []string
}

func fuzzWords(spec optionAllowSpec) []fuzzWord {
	static := func(src, word string) fuzzWord {
		return fuzzWord{src, func(string) []string { return []string{word} }}
	}
	// glued is PREFIX"$E", split is PREFIX$E.
	glued := func(prefix string) fuzzWord {
		return fuzzWord{prefix + `"$E"`, func(e string) []string { return []string{prefix + e} }}
	}
	split := func(prefix string) fuzzWord {
		return fuzzWord{prefix + `$E`, func(e string) []string { return strings.Fields(prefix + e) }}
	}
	words := []fuzzWord{
		static("--", "--"), static("a", "a"), static("./b", "./b"), static("''", ""), static("-", "-"),
		static("-Icmd", "-Icmd"), static("--output=x", "--output=x"), static("ext::cmd", "ext::cmd"),
		glued(""), glued("a"), glued("./"), glued("-"), glued("--"), split(""), split("a"), split("./"),
		{`"$@"`, strings.Fields},
		{`"$E"a`, func(e string) []string { return []string{e + "a"} }},
		{`""$E`, func(e string) []string {
			if f := strings.Fields(e); len(f) > 0 {
				return f
			}
			return []string{""}
		}},
	}
	for _, r := range spec.rules {
		for _, o := range strings.Fields(r.names) {
			words = append(words, static(o, o), glued(o), split(o), glued(o+"x"))
			if strings.HasPrefix(o, "--") {
				words = append(words, glued(o+"="), split(o+"="), static(o+"=v", o+"=v"))
			}
		}
	}
	return words
}

var transportHelper = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9+.-]*)(::|://)`)

// realParse reads finished words the way the program does and returns the first
// thing the table does not list ("" when everything is listed). It shares no
// code with checkOptionAllowList.
func realParse(spec optionAllowSpec, words []string) string {
	operands, done := 0, false
	operand := func(w string) string {
		operands++
		if spec.strictOperands && strings.HasPrefix(w, "-") {
			return w
		}
		if m := transportHelper.FindStringSubmatch(w); spec.repoOperand && operands == 1 && m != nil &&
			(m[2] == "::" || !gitURLSchemes[m[1]]) {
			return w
		}
		return ""
	}
	for i := 0; i < len(words); i++ {
		w := words[i]
		if spec.stopAfterPos > 0 && operands >= spec.stopAfterPos {
			return ""
		}
		switch {
		case !done && w == "--":
			if spec.stopAfterPos > 0 && operands > 0 {
				return ""
			}
			done = true
		case done, w == "-", w != "" && w[0] != '-' && !(spec.legacyFirst && i == 0), w == "":
			if bad := operand(w); bad != "" {
				return bad
			}
		case strings.HasPrefix(w, "--"):
			name, _, eq := strings.Cut(w, "=")
			switch {
			case eq && (spec.longReqArg[name] || spec.longOptArg[name]), !eq && (spec.longNoArg[w] || spec.longOptArg[w]):
			case !eq && spec.longReqArg[w]:
				i++
			default:
				return w
			}
		case spec.allowCountDash && regexp.MustCompile(`^-[0-9]+$`).MatchString(w):
		default:
			legacy := w[0] != '-'
			letters := strings.TrimPrefix(w, "-")
			for j, c := range letters {
				if strings.ContainsRune(spec.shortNoArg, c) {
					continue
				}
				if strings.ContainsRune(spec.shortReqArg, c) {
					if legacy {
						i++
						continue
					}
					if j+1 == len(letters) {
						i++
					}
					break
				}
				if strings.ContainsRune(spec.shortOptArg, c) {
					break
				}
				return w
			}
		}
	}
	return ""
}

// checkExpansionInvariant: when the gate lets a command run unasked, no value
// of $E may make the program see an option, helper or host the table lacks.
func checkExpansionInvariant(t *testing.T, tab optionTable, picks []byte) (allowed bool) {
	words := fuzzWords(tab.spec)
	cmd := tab.name()
	var chosen []fuzzWord
	for _, b := range picks {
		w := words[int(b)%len(words)]
		chosen = append(chosen, w)
		cmd += " " + w.src
	}
	if dec := evalHuman(t, noRulesPolicy(), cmd); dec.Action != ActionAllow {
		return false
	}
	for _, e := range expansionValues {
		var real []string
		for _, w := range chosen {
			real = append(real, w.expand(e)...)
		}
		if bad := realParse(tab.spec, real); bad != "" {
			t.Errorf("%q ran without asking; with E=%q the program sees %q, which is not listed", cmd, e, bad)
		}
	}
	return true
}

func expansionTables() []optionTable {
	var out []optionTable
	for _, tab := range allOptionTables() {
		if tab.prog == "sed" || tab.prog == "find" || len(tab.prefix) == 1 && strings.HasPrefix(tab.prefix[0], "(") {
			continue // these have to be static
		}
		out = append(out, tab)
	}
	return out
}

func TestExpansionInvariantRandom(t *testing.T) {
	t.Parallel()
	rng := rand.New(rand.NewSource(161))
	allowed, total := 0, 0
	for _, tab := range expansionTables() {
		for n := 0; n < 4000; n++ {
			picks := make([]byte, 1+rng.Intn(5))
			rng.Read(picks)
			total++
			if checkExpansionInvariant(t, tab, picks) {
				allowed++
			}
			if t.Failed() {
				return
			}
		}
	}
	if allowed < total/50 {
		t.Errorf("only %d of %d commands were readable, the test says little", allowed, total)
	}
	t.Logf("%d of %d random commands ran unasked, each checked for %d values", allowed, total, len(expansionValues))
}

func FuzzR9ExpansionInvariant(f *testing.F) {
	tables := expansionTables()
	for i := range tables {
		f.Add(byte(i), []byte{19, 0, 8})
		f.Add(byte(i), []byte{20, 0, 5, 1})
	}
	f.Fuzz(func(t *testing.T, which byte, picks []byte) {
		if len(picks) > 8 {
			picks = picks[:8]
		}
		checkExpansionInvariant(t, tables[int(which)%len(tables)], picks)
	})
}
