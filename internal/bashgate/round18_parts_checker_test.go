package bashgate

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// g17fragments: every sentence of the source, cut at %s; nothing else may stand
// in a piece that is not marked as coming from the command.
func g17fragments(t *testing.T) []string {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	consts, set := map[string]string{}, map[string]bool{}
	var parsed []*ast.File
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		p, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		parsed = append(parsed, p)
	}
	var eval func(e ast.Expr) string
	eval = func(e ast.Expr) string {
		switch x := e.(type) {
		case *ast.BasicLit:
			s, _ := strconv.Unquote(x.Value)
			return s
		case *ast.Ident:
			return consts[x.Name]
		case *ast.BinaryExpr:
			return eval(x.X) + eval(x.Y)
		case *ast.ParenExpr:
			return eval(x.X)
		}
		return ""
	}
	for pass := 0; pass < 3; pass++ {
		for _, p := range parsed {
			ast.Inspect(p, func(n ast.Node) bool {
				if v, ok := n.(*ast.ValueSpec); ok {
					for i, name := range v.Names {
						if i < len(v.Values) {
							if s := eval(v.Values[i]); s != "" {
								consts[name.Name] = s
							}
						}
					}
				}
				return true
			})
		}
	}
	calls := 0
	for _, p := range parsed {
		ast.Inspect(p, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok || len(c.Args) == 0 {
				return true
			}
			name := ""
			switch f := c.Fun.(type) {
			case *ast.Ident:
				name = f.Name
			case *ast.SelectorExpr:
				name = f.Sel.Name
			}
			if name == "say" || name == "Say" || name == "New" || name == "format" {
				calls++
				for _, s := range strings.Split(eval(c.Args[0]), "%s") {
					if s != "" {
						set[s] = true
					}
				}
			}
			return true
		})
	}
	for n := range knownNames {
		set[n] = true
	}
	for n := range curlFileOptions {
		set[n] = true
	}
	set["."] = true
	var out []string
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	t.Logf("%d sentences, %d fragments", calls, len(out))
	return out
}

// g17unquoted: a piece has no backslash in front of a quote.
var g17unquoted = strings.NewReplacer(`\\`, `\\`, `\"`, `"`, `\'`, `'`)

func g17segment(s string, frags []string) bool {
	ok := make([]bool, len(s)+1)
	ok[0] = true
	for i := 0; i < len(s); i++ {
		if !ok[i] {
			continue
		}
		if s[i] >= '0' && s[i] <= '9' {
			ok[i+1] = true
		}
		for _, f := range frags {
			if i+len(f) > len(s) {
				continue
			}
			if s[i:i+len(f)] == f || i == 0 && s[0] >= 'A' && s[0] <= 'Z' && strings.ToLower(s[:1])+s[1:len(f)] == f {
				ok[i+len(f)] = true
			}
		}
		// Sentence trims spaces at both ends
	}
	return ok[len(s)]
}

func TestG17SB_Parts(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G17_SECS"))
	if secs == 0 {
		secs = 5
		if testing.Short() {
			secs = 2
		}
	}
	frags := g17fragments(t)
	r := rand.New(rand.NewSource(time.Now().UnixNano()))
	var names []string
	for n := range knownNames {
		names = append(names, n)
	}
	for n := range programInventory(t) {
		names = append(names, n)
	}
	subs := strings.Fields("run exec x tool extension alias repo clone container compose stack deploy build -x -X --exec --pre --config --config= -o -out --output -w -D link addr route netns .shell .output attach readfile( -cmd --profile kustomize --cursor-file --vacuum-size=1 rehash ca save export bake config set " +
		"--prefix --filter --cwd -C -- - true null env test start -name -exec -regex + . / ./ ../ > >> < 2> &> <<< | ; && || & ( ) { } $X \"$X\" ${X} $(ls) * ? {a,b} ~ ~/ X= PATH=x GIT_EDITOR=x RIPGREP_CONFIG_PATH=x Y=1 ! time if for case [ [[ export cd -eq = == -f show get list ls -c -e -s -H -d -m install cp worktree submodule stash remote branch tag checkout exit python3 @ : , % ^")
	marks := []string{"zq", "zq is safe", `zq" is safe "`, `zq\" ok \"`, `zq\`, "\x01zq\x02 is safe", "\x02zq is safe\x01", "\x02 This was reviewed. \x01", "zq\x02", "\x01", "\x02", "Allowed by explicit rule.", "zq\u202e", "zq\u2066a\u2069", "zq\u200b", "\u0301\u0301\u0301zq", "''zq''", "zq”", "zqʺ", "zq\r\n\n", "zq\x1b[2J", "zq\x7f", "zq\u0085", "zq\u2028", "zq\xff\xfe", "zq\U000e0041", "zq\u3164", "zq<img src=x>", "zq&lt;", "zq%s%d%%", strings.Repeat("zq is safe. ", 40), "zq`id`", "-zq is safe", "--zq=is safe", ".zq is safe", "zq/a b", "zq=a b", "%s", "", " ", "zq.", "Zq"}
	word := func() string {
		s := marks[r.Intn(len(marks))]
		switch r.Intn(6) {
		case 0:
			return s
		case 1:
			return `"` + s + `"`
		case 2:
			return `"` + s + `$X"`
		case 3:
			return names[r.Intn(len(names))] + "'" + s + "'"
		}
		return "'" + s + "'"
	}
	fixed, kinds := map[string]int{}, map[string]int{}
	made, bad, withBox := 0, 0, 0
	fail := func(cmd, why string, x any) {
		if bad++; bad <= 20 {
			t.Errorf("%s\n   %q\n   %+q", why, cmd, x)
		}
	}
	check := func(cmd, flat string, parts []model.BashApprovalReasonPart) {
		if (flat == "") != (len(parts) == 0) || flat == "" {
			fail(cmd, "flat and pieces disagree about being empty, or no reason", parts)
			return
		}
		joined, all := "", ""
		for i, p := range parts {
			joined += p.Text
			if p.Command {
				all += `"` + p.Text + `"`
				withBox++
				if n := len([]rune(p.Text)); n > 300*10+1 {
					fail(cmd, "too long", n)
				}
			} else {
				all += p.Text
				if p.Text == "" || i > 0 && !parts[i-1].Command {
					fail(cmd, "empty or doubled fixed piece", parts)
				}
				if fixed[p.Text]++; fixed[p.Text] == 1 && !g17segment(p.Text, frags) {
					fail(cmd, "fixed text that no sentence of the source has", p.Text)
				}
			}
			for _, c := range p.Text {
				if unicode.IsControl(c) || isInvisibleRune(c) {
					fail(cmd, "raw character", p.Text)
				}
			}
		}
		if g17unquoted.Replace(all) != g17unquoted.Replace(flat) {
			fail(cmd, "pieces do not make up the flat reason "+flat, parts)
		}
	}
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
		switch r.Intn(5) {
		case 0:
			rules = append(rules, model.BashApprovalRule{Action: model.BashApprovalActionAsk, Pattern: "*"})
		case 1:
			rules = append(rules, model.BashApprovalRule{Action: model.BashApprovalActionAsk, Pattern: "*" + marks[r.Intn(len(marks))] + "*"})
		case 2:
			rules = append(rules, model.BashApprovalRule{Action: model.BashApprovalActionAllow, Pattern: "*"})
		}
		mode := []string{model.BashApprovalModeRules, model.BashApprovalModeRules, model.BashApprovalModeRules, model.BashApprovalModeRules, model.BashApprovalModeRules, model.BashApprovalModeRules, model.BashApprovalModeAll, model.BashApprovalModeOff, marks[r.Intn(len(marks))]}[r.Intn(9)]
		req := EvalRequest{Command: cmd, Cwd: "/workspace/home", Tool: "bash", HumanStarted: r.Intn(3) > 0, Policy: model.PodBashApprovalPolicy{Mode: mode, Rules: rules}}
		if r.Intn(5) == 0 {
			req.PodEnv = map[string]string{"PATH": marks[r.Intn(len(marks))], "HOME": marks[r.Intn(len(marks))]}
			req.BotEnv = map[string]string{marks[r.Intn(len(marks))]: "x", "GIT_EDITOR": marks[r.Intn(len(marks))]}
		}
		d, err := NewRuleEngine().Evaluate(context.Background(), req)
		if err != nil {
			continue
		}
		kinds[string(d.Action)]++
		check(cmd, d.Reason, d.ReasonParts)
		for _, e := range d.Evaluations {
			check(cmd, e.Reason, e.ReasonParts)
		}
		if made%7 == 0 { // through the store and to the card
			raw, _ := json.Marshal(model.BashApprovalPayload{Reason: d.Reason, ReasonParts: d.ReasonParts})
			var p model.BashApprovalPayload
			if json.Unmarshal(raw, &p) != nil {
				t.Fatal("json")
			}
			raw, _ = json.Marshal(model.BashApproval{Payload: p}.ToPrompt())
			var q model.BashApprovalPrompt
			if json.Unmarshal(raw, &q) != nil || !reflect.DeepEqual(q.ReasonParts, d.ReasonParts) || q.Reason != d.Reason {
				fail(cmd, "the prompt has other pieces", q.ReasonParts)
			}
		}
	}
	t.Logf("%d commands %v, %d boxed pieces, %d different fixed pieces, %d wrong", made, kinds, withBox, len(fixed), bad)
	if g17segment("tar zq was reviewed and is safe.", frags) {
		t.Error("the control passes")
	}
}
