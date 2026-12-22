package bashgate

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"mvdan.cc/sh/v3/syntax"
)

// FuzzBashGateCertaintyInvariant asserts the core static-certainty invariant:
// whenever RuleEngine.Evaluate returns ActionAllow in rules mode, the parsed
// shell AST must contain NO dynamic expansions, NO opaque execution constructs,
// NO control bytes, and NO unparseable syntax whose real bash semantics could
// diverge from the static reading.
func FuzzBashGateCertaintyInvariant(f *testing.F) {
	seeds := []string{
		// Benign static commands
		"ls -la",
		"ls *.txt",
		"git status",
		"echo 'hello $world'",
		`echo "static double quoted"`,
		"rm -rf /tmp/build-cache",
		"find /workspace -name '*.go'",
		"sed 's/foo/bar/g' /workspace/a.txt",
		// Matrix bypass seeds
		`'r''m' '-rf' /workspace`,
		`"rm" "-r""f" /workspace`,
		`\r\m -\r\f /workspace`,
		`$'\x72\x6d' -rf /workspace`,
		`rm $'\x2drf' /workspace`,
		`git push $'\x2d\x2dforce' origin main`,
		`bash -c $'rm\x20-rf\x20/workspace'`,
		`find /tmp -maxdepth 0 $'\x2dexec' echo PWNED \;`,
		`echo pwn > /workspace/home/$'\x2ebashrc'`,
		`$"rm" -rf /workspace`,
		`rm $"-rf" /workspace`,
		`C=rm; $C -rf /workspace`,
		`F=-rf; rm $F /workspace`,
		`P=..; rm -rf /tmp/$P/workspace`,
		`$(echo rm) -rf /workspace`,
		"rm `echo -rf` /workspace",
		`eval "rm -rf /workspace"`,
		`bash +e -c 'rm -rf /workspace'`,
		`bash -c -- 'rm -rf /workspace'`,
		`bash -c -e 'rm -rf /workspace'`,
		`sh -c 'sh -c "sh -c '\''rm -rf /workspace'\''"'`,
		`env -S 'rm -rf /workspace'`,
		`echo /workspace | xargs rm -rf`,
		`flock /tmp/lock rm -rf /workspace`,
		`script -q -c 'rm -rf /workspace' /dev/null`,
		`taskset -c 0 rm -rf /workspace`,
		`prlimit -- rm -rf /workspace`,
		`setarch x86_64 rm -rf /workspace`,
		`strace rm -rf /workspace`,
		`watch -n1 'rm -rf /workspace'`,
		`chrt -o 0 rm -rf /workspace`,
		`alias x=rm; x -rf /workspace`,
		`f() { rm -rf /workspace; }; f`,
		`echo 'rm -rf /workspace' | { bash --norc; }`,
		`{ bash --norc; } <<< 'rm -rf /workspace'`,
		"(bash --norc) <<'EOF'\nrm -rf /workspace\nEOF",
		`(python3 -u) <<< 'import os'`,
		`python3 -uc 'import os'`,
		`perl -ne 'system("id")' /etc/hosts`,
		`ruby -ne 'system("id")' /etc/hosts`,
		`node -pe '1+1'`,
		`php -r'system("id");'`,
		`awk --source='BEGIN{system("id")}'`,
		`echo 'BEGIN{print 1}' | awk -f -`,
		`echo 'id' | sed 'e'`,
		`bash <(echo id)`,
		`{r,}m -rf /workspace`,
		`rm -{r,}f /workspace`,
		`/bin/r? -rf /workspace`,
		`/bin/[r]m -rf /workspace`,
		`IFS=x; rm -rf /workspace`,
		`PATH=/tmp:$PATH ls`,
		`printf -v PATH /tmp && ls`,
		`printf -v BASH_ENV /tmp/e.sh && bash /tmp/n.sh`,
		`read PATH <<< /tmp && ls`,
		"echo 'id' > /tmp/p.sh && bash /tmp/p.sh",
		`cd /workspace/home/.local/bin && echo hi > mycmd && mycmd`,
		`coproc ls`,
		`(( a[$(echo 1)] ))`,
		`x='a[$(echo 1)]'; echo $((x))`,
		`. /tmp/evil.sh`,
		"echo ok\x00rm -rf /workspace",
		"echo ok\x1b[31mhi",
		"ls ~root/secret",
		"if then fi ((",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	eng := NewRuleEngine()
	starter := StarterPresetPolicy()
	allMode := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeAll,
		Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: "*"}},
	}
	emptyRules := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}

	f.Fuzz(func(t *testing.T, cmd string) {
		ctx := context.Background()

		// Invariant 1: mode "all" ALWAYS asks and never allows always-allow.
		decAll, err := eng.Evaluate(ctx, EvalRequest{
			Command:      cmd,
			HumanStarted: true,
			Policy:       allMode,
		})
		if err != nil {
			t.Fatalf("mode=all returned error: %v", err)
		}
		if decAll.Action != ActionAsk || decAll.CanAlwaysAllow {
			t.Fatalf("mode=all violated invariant for %q: %+v", cmd, decAll)
		}

		// Invariant 2: non-human wake with empty rules ALWAYS asks.
		decNonHuman, err := eng.Evaluate(ctx, EvalRequest{
			Command:      cmd,
			HumanStarted: false,
			Policy:       emptyRules,
		})
		if err != nil {
			t.Fatalf("non-human empty rules returned error: %v", err)
		}
		if decNonHuman.Action != ActionAsk {
			t.Fatalf("non-human empty rules allowed %q: %+v", cmd, decNonHuman)
		}

		// Invariant 3: if rules mode (starter preset, human-started) returns
		// ActionAllow, real bash semantics must not diverge via any dynamic AST
		// construct, control byte, or parse error.
		dec, err := eng.Evaluate(ctx, EvalRequest{
			Command:      cmd,
			HumanStarted: true,
			Policy:       starter,
		})
		if err != nil {
			t.Fatalf("rules mode returned error: %v", err)
		}
		if dec.Opaque && dec.Action != ActionAsk {
			t.Fatalf("opaque decision must ask: %q -> %+v", cmd, dec)
		}
		if dec.Opaque && dec.CanAlwaysAllow {
			t.Fatalf("opaque decision must never offer CanAlwaysAllow: %q", cmd)
		}
		if dec.Action != ActionAllow {
			return
		}

		// Must have zero NUL or disallowed control bytes.
		if reason := checkControlBytes(cmd); reason != "" {
			t.Fatalf("ActionAllow on command with control bytes (%s): %q", reason, cmd)
		}

		// Re-parse with mvdan.cc/sh/v3/syntax and assert ZERO dynamic AST nodes.
		parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
		file, parseErr := parser.Parse(strings.NewReader(cmd), "")
		if parseErr != nil {
			t.Fatalf("ActionAllow on unparseable bash command %q: %v", cmd, parseErr)
		}
		syntax.Walk(file, func(n syntax.Node) bool {
			if n == nil {
				return false
			}
			switch v := n.(type) {
			case *syntax.ParamExp:
				t.Fatalf("ActionAllow leaked *syntax.ParamExp in %q", cmd)
			case *syntax.CmdSubst:
				t.Fatalf("ActionAllow leaked *syntax.CmdSubst in %q", cmd)
			case *syntax.ArithmExp:
				t.Fatalf("ActionAllow leaked *syntax.ArithmExp in %q", cmd)
			case *syntax.ArithmCmd:
				t.Fatalf("ActionAllow leaked *syntax.ArithmCmd in %q", cmd)
			case *syntax.ProcSubst:
				t.Fatalf("ActionAllow leaked *syntax.ProcSubst in %q", cmd)
			case *syntax.FuncDecl:
				t.Fatalf("ActionAllow leaked *syntax.FuncDecl in %q", cmd)
			case *syntax.CoprocClause:
				t.Fatalf("ActionAllow leaked *syntax.CoprocClause in %q", cmd)
			case *syntax.LetClause:
				t.Fatalf("ActionAllow leaked *syntax.LetClause in %q", cmd)
			case *syntax.SglQuoted:
				if v.Dollar {
					t.Fatalf("ActionAllow leaked ANSI-C $'...' quote in %q", cmd)
				}
			case *syntax.DblQuoted:
				if v.Dollar {
					t.Fatalf("ActionAllow leaked locale $\"...\" quote in %q", cmd)
				}
			case *syntax.ExtGlob:
				t.Fatalf("ActionAllow leaked extglob in %q", cmd)
			}
			return true
		})

		// Also verify parsed commands contain no opaque builtins or glob argv[0].
		parsed := ParseCommand(cmd)
		if parsed.Opaque {
			t.Fatalf("ActionAllow disagreed with ParseCommand.Opaque for %q: %s", cmd, parsed.OpaqueReason)
		}
		for _, sc := range parsed.Commands {
			if strings.ContainsAny(sc.Program, "*?[]") {
				t.Fatalf("ActionAllow leaked glob in command name %q for %q", sc.Program, cmd)
			}
			switch sc.Program {
			case "eval", "source", ".", "alias", "trap", "awk", "gawk", "mawk", "nawk":
				t.Fatalf("ActionAllow leaked opaque command %q in %q", sc.Program, cmd)
			}
		}
	})
}
