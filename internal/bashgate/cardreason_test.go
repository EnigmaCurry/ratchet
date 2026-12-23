package bashgate

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/bashgate/cardtext"
)

// reasonFields are the strings that end up on the card.
var reasonFields = map[string]bool{"Reason": true, "OpaqueReason": true}

// TestReasonsAreMadeInOnePlace: a reason is a cardtext.Text until the last step.
// Its String is the only thing that may be put into a reason field, besides fixed
// text and another reason field. The compiler holds the rest: nothing but a
// constant can be passed as the sentence of a Text.
func TestReasonsAreMadeInOnePlace(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fields, says := 0, 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		check := func(value ast.Expr) {
			fields++
			switch v := value.(type) {
			case *ast.BasicLit:
				return
			case *ast.SelectorExpr:
				if reasonFields[v.Sel.Name] {
					return
				}
			case *ast.CallExpr:
				if s, ok := v.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "String" && len(v.Args) == 0 {
					return
				}
			}
			t.Errorf("%s: a reason that is not made with say(...)", fset.Position(value.Pos()))
		}
		// Variables that go into a reason field are checked by their name.
		locals := map[string]bool{"reason": true, "firstAskReason": true}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok && reasonFields[k.Name] {
					if id, ok := n.Value.(*ast.Ident); ok && locals[id.Name] {
						return true
					}
					check(n.Value)
				}
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					s, field := l.(*ast.SelectorExpr)
					id, local := l.(*ast.Ident)
					if len(n.Rhs) == len(n.Lhs) && (field && reasonFields[s.Sel.Name] || local && e.Name() == "eval.go" && locals[id.Name]) {
						if c, ok := n.Rhs[i].(*ast.CallExpr); ok && local && !strings.HasSuffix(callName(c), ".String") {
							continue // a Text, or it would not compile below
						}
						check(n.Rhs[i])
					}
				}
			case *ast.CallExpr:
				switch callName(n) {
				case "say", "cardtext.Say":
				default:
					return true
				}
				says++
				if lit, ok := n.Args[0].(*ast.BasicLit); ok {
					text, _ := strconv.Unquote(lit.Value)
					if got := strings.Count(text, "%s"); got != len(n.Args)-1 || strings.Count(text, "%") != got {
						t.Errorf("%s: %d parts for %q", fset.Position(n.Pos()), len(n.Args)-1, text)
					}
				}
			}
			return true
		})
	}
	if fields < 15 || says < 150 {
		t.Errorf("only %d fields and %d sentences seen", fields, says)
	}
}

func callName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok {
			return x.Name + "." + f.Sel.Name
		}
		return "." + f.Sel.Name
	}
	return ""
}

// TestCardTextIsReadable: what the card says for everyday mistakes.
func TestCardTextIsReadable(t *testing.T) {
	for cmd, want := range map[string]string{
		"shred -u f":               `Matched rule #12 (ask "rm -r *"). The gate reads shred as rm -r.`,
		"rimraf build":             `Matched rule #12 (ask "rm -r *"). The gate reads rimraf as rm -r.`,
		"shred -u $X":              "The gate reads shred as rm -r.",
		"grm -r x":                 "The gate reads grm as rm.",
		"git 'x y'":                `Git "x y" is not on the gate's list of git commands.`,
		"echo $((a 'x')); ls $'x'": `Could not be parsed as valid shell syntax ("`,
		"git add $X":               `Git add has a variable outside of double quotes in "$X", so it can turn into several words`,
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk || !strings.Contains(d.Reason, want) {
			t.Errorf("%s: %s", cmd, d.Reason)
		}
	}
	if d := judgeIn(t, "rm -r x", "", nil, nil); strings.Contains(d.Reason, "reads") {
		t.Error(d.Reason)
	}
	if got := progText("git-x is safe").String(); got != `"git-x is safe"` {
		t.Error(got)
	}
	if got := cardtext.Word(strings.Repeat("a", 500)).String(); len(got) > 90 {
		t.Error(got)
	}
}
