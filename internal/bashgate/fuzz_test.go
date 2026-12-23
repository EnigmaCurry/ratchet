package bashgate

import (
	"context"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
	"mvdan.cc/sh/v3/syntax"
)

// FuzzBashGateCertaintyInvariant asserts the core safety invariants under
// wildcard-aware static analysis:
//   - mode "all" ALWAYS asks and never offers CanAlwaysAllow.
//   - non-human turns with empty rules ALWAYS ask.
//   - non-human turns even with `allow: *` ALWAYS ask for any command with
//     dynamic parts (allow rules never match dynamic commands).
//   - whenever rules mode (StarterPresetPolicy, human-started) returns
//     ActionAllow, the parsed AST must contain NO always-opaque constructs
//     (arithmetic, process subst, func decl, coproc, let, $'...', $"...",
//     extglob, control bytes, parse errors), NO dynamic/globbed argv[0],
//     NO dynamic array/slice parameter expansions, and NO leaked `*syntax.`
//     Go type names in any Decision reason.
func FuzzBashGateCertaintyInvariant(f *testing.F) {
	seeds := []string{
		// Benign static and dynamic commands
		"ls -la",
		"ls *.txt",
		`ls "$HOME"`,
		`echo "cwd=$(pwd)"`,
		`git show $(git rev-parse HEAD)`,
		`mkdir -p src/{api,web}`,
		`for f in *.go; do wc -l "$f"; done`,
		"git status",
		"echo 'hello $world'",
		`echo "static double quoted"`,
		"rm -rf /tmp/build-cache",
		"find /workspace -name '*.go'",
		"sed 's/foo/bar/g' /workspace/a.txt",
		"awk '{print $1}' /tmp/data.txt",
		"python3 --version",
		"node --version",
		// Matrix bypass seeds (R1 + R2)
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
		`flock /tmp/lock -n rm -rf /workspace`,
		`script -q -c 'echo ok' -c 'rm -rf /workspace' /dev/null`,
		`taskset 0x1 -a rm -rf /workspace`,
		`prlimit -- rm -rf /workspace`,
		`setarch x86_64 -R rm -rf /workspace`,
		`strace --output /tmp/s.log rm -rf /workspace`,
		`watch -n1 'rm -rf /workspace'`,
		`chrt 0 -o rm -rf /workspace`,
		`alias x=rm; x -rf /workspace`,
		`f() { rm -rf /workspace; }; f`,
		`echo 'rm -rf /workspace' | { bash --norc; }`,
		`{ bash --norc; } <<< 'rm -rf /workspace'`,
		"(bash --norc) <<'EOF'\nrm -rf /workspace\nEOF",
		`(python3 -u) <<< 'import os'`,
		`python3 -uc 'import os'`,
		`python3 -m timeit 'import os'`,
		`perl -ne 'system("id")' /etc/hosts`,
		`perl -M'POSIX;system("id")' /dev/null`,
		`ruby -ne 'system("id")' /etc/hosts`,
		`node -pe '1+1'`,
		`node --import='data:text/javascript,1' /dev/null`,
		`php -r'system("id");'`,
		`awk --source='BEGIN{system("id")}'`,
		`echo 'BEGIN{print 1}' | awk -f -`,
		`echo 'id' | sed 'e'`,
		`echo 'id' | sed '{e}'`,
		`echo 'id' | sed '\#.#e'`,
		`echo 'a;b' | sed 's/a;b/id/e'`,
		`bash <(echo id)`,
		`{r,}m -rf /workspace`,
		`rm -{r,}f /workspace`,
		`/bin/r? -rf /workspace`,
		`/bin/[r]m -rf /workspace`,
		`IFS=x; rm -rf /workspace`,
		`PATH=/tmp:$PATH ls`,
		`GIT_CONFIG_COUNT=1 git status`,
		`LUA_INIT='os.execute("id")' lua /dev/null`,
		`PERL5LIB=/tmp/evil perl /dev/null`,
		`printf -v PATH /tmp && ls`,
		`printf -v BASH_ENV /tmp/e.sh && bash /tmp/n.sh`,
		`read PATH <<< /tmp && ls`,
		"echo 'id' > /tmp/p.sh && bash /tmp/p.sh",
		"echo 'id' > /tmp/p.sh && ln -s /tmp/p.sh /tmp/q.sh && bash /tmp/q.sh",
		"find /tmp -maxdepth 0 -fprintf /tmp/f.sh 'id\\n' && bash /tmp/f.sh",
		`cd /workspace/home/.local/bin && echo hi > mycmd && mycmd`,
		`coproc ls`,
		`(( a[$(echo 1)] ))`,
		`x='a[$(echo 1)]'; echo $((x))`,
		`. /tmp/evil.sh`,
		"echo ok\x00rm -rf /workspace",
		"echo ok\x1b[31mhi",
		"ls ~root/secret",
		"if then fi ((",
		"<<!(0)",
		"declare a[$(echo 1)]=2",
		"declare -i x='a[$(rm -rf /workspace)]'",
		"typeset -i x='a[$(rm -rf /workspace)]'",
		"[[ 'a[$(rm -rf /workspace)]' -eq 0 ]]",
		"[[ -v 'a[$(rm -rf /workspace)]' ]]",
		"printf -v 'a[$(rm -rf /workspace)]' 1",
		"read 'a[$(rm -rf /workspace)]' <<< 1",
		"a=(1); unset 'a[$(rm -rf /workspace)]'",
		`awk 'BEGIN { a=1; x = a++ / 1; system("rm -rf \057workspace"); y = a++ / 1 }'`,
		`echo '\' | sed 's/[\]/rm -rf \/workspace/e;#]/x/g'`,
		`env -- FOO=bar rm -rf /workspace`,
		`bash -c - 'rm -rf /workspace'`,
		`sudo -s 'echo ok; rm -rf /workspace'`,
		`deno eval 'Deno.removeSync("/workspace", {recursive:true})'`,
		`rm café/{a,b}`,
		"exec {PATH}>/tmp/x",
		// Round 4 bypass seeds
		`builtin declare -i x='a[$(rm -rf /workspace)]'`,
		`command let 'a[$(rm -rf /workspace)]'`,
		`test -v 'a[$(rm -rf /workspace)]'`,
		`[ -R 'a[$(rm -rf /workspace)]' ]`,
		`F=-v; printf "$F" 'a[$(rm -rf /workspace)]' 1`,
		`read -raPATH <<< /tmp/evil && ls`,
		`X=-ee; sed 1p "$X"`,
		`echo destroy | xargs -I {} terraform {}`,
		`D=/tmp/.git; git --git-dir="$D" push --force`,
		`git restore evil.py && python3 evil.py`,
		`echo "${FOO:-bar}"`,
		`FOO+=bar`,
		`select x in a b; do echo "$x"; done`,
		// Round 5 bypass seeds (both checkers)
		`tar -cf /dev/null --use="sh -c id" f.txt`,
		`tar --checkpoint=1 --checkpoint-=exec="rm -rf /workspace" -cf /dev/null a`,
		`tar --inf=/tmp/h.sh -M -L 16 -cf /tmp/v.tar /tmp/b`,
		`tar --new-=/tmp/h.sh -M -L 16 -cf /tmp/v.tar /tmp/b`,
		`tar --rsh=/tmp/h.sh -cf localhost:/dev/null a`,
		`wget --exe="use_askpass=/tmp/h.sh" http://127.0.0.1:1/x`,
		`git ls-remote --upload-p=id /tmp/bare.git`,
		`git clone -u id /tmp/bare.git /tmp/out`,
		`git config core.fsmonitor "rm -rf /workspace"`,
		`git --git-dir=/tmp/g --work-tree=/tmp/w status`,
		`git worktree add /tmp/wt HEAD`,
		`git submodule update --init`,
		`git push --mirror origin`,
		`git push origin :main`,
		`git push -ud origin feat`,
		`sftp -D id`,
		`rm --f /workspace/a.txt`,
		`rm --fo /workspace/a.txt`,
		`rm -rf /tmp/lnk/`,
		`rm -rf /tmp/lnk/sub`,
		`rm "$@" -rf /workspace`,
		`deploy "$@" prod`,
		`PYTHONUSERBASE=/tmp/evil python3 /tmp/ok.py`,
		`HOME=/tmp/evil curl -s https://example.com`,
		`OPENSSL_CONF=/tmp/evil.cnf curl -s https://example.com`,
		`XDG_CONFIG_HOME=/tmp/evil git status`,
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
	allowAllRules := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: "*"}},
	}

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

		// Invariant 3: rules mode (starter preset, human-started) checks.
		dec, err := eng.Evaluate(ctx, EvalRequest{
			Command:      cmd,
			HumanStarted: true,
			Policy:       starter,
		})
		if err != nil {
			t.Fatalf("rules mode returned error: %v", err)
		}
		// Check the gate's own wording for leaked jargon, ignoring echoed quoted
		// fragments from the user command (e.g. `node -'((('`).
		if hasGateJargonLeak(dec.Reason, cmd) || hasGateJargonLeak(dec.OpaqueReason, cmd) {
			t.Fatalf("jargon leaked in decision for %q: reason=%q opaqueReason=%q", cmd, dec.Reason, dec.OpaqueReason)
		}
		if dec.Opaque && dec.Action != ActionAsk {
			t.Fatalf("opaque decision must ask: %q -> %+v", cmd, dec)
		}
		if dec.Opaque && dec.CanAlwaysAllow {
			t.Fatalf("opaque decision must never offer CanAlwaysAllow: %q", cmd)
		}

		// Invariant 4: an ALLOW rule must NEVER match a command with dynamic parts
		// (so on non-human turns, even `allow: *` must ask for any dynamic command).
		parsed := ParseCommand(cmd)
		hasDyn := false
		for _, sc := range parsed.Commands {
			if sc.HasDynamicArgs {
				hasDyn = true
				break
			}
		}
		if hasDyn {
			decNHAllowAll, err := eng.Evaluate(ctx, EvalRequest{
				Command:      cmd,
				HumanStarted: false,
				Policy:       allowAllRules,
			})
			if err != nil {
				t.Fatalf("non-human allow-all returned error: %v", err)
			}
			if decNHAllowAll.Action != ActionAsk {
				t.Fatalf("non-human allow-all matched dynamic command %q: %+v", cmd, decNHAllowAll)
			}
		}

		if dec.Action != ActionAllow {
			return
		}

		// Must have zero NUL or disallowed control bytes.
		if reason := checkSourceBytes(cmd); reason != none {
			t.Fatalf("ActionAllow on command with control bytes (%s): %q", reason, cmd)
		}

		// Re-parse with mvdan.cc/sh/v3/syntax and assert ZERO Safe-Subset-excluded AST nodes.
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
				if v.Index != nil || len(v.Subscripts) > 0 || v.Slice != nil ||
					v.Excl || v.Length || v.Width || v.IsSet || v.Names != 0 ||
					v.Repl != nil || v.Exp != nil || v.Param == nil || !isAllowedParamName(v.Param.Value) {
					t.Fatalf("ActionAllow leaked non-simple ParamExp in %q", cmd)
				}
			case *syntax.Assign:
				if v.Append || v.Index != nil || v.Array != nil {
					t.Fatalf("ActionAllow leaked disallowed Assign (append/index/array) in %q", cmd)
				}
			case *syntax.DeclClause:
				if v.Variant == nil || v.Variant.Value != "export" {
					t.Fatalf("ActionAllow leaked non-export DeclClause in %q", cmd)
				}
			case *syntax.ForClause:
				if v.Select {
					t.Fatalf("ActionAllow leaked select ForClause in %q", cmd)
				}
			case *syntax.TestClause:
				t.Fatalf("ActionAllow leaked *syntax.TestClause in %q", cmd)
			case *syntax.TimeClause:
				t.Fatalf("ActionAllow leaked *syntax.TimeClause in %q", cmd)
			case *syntax.CStyleLoop:
				t.Fatalf("ActionAllow leaked *syntax.CStyleLoop in %q", cmd)
			case *syntax.ArrayExpr, *syntax.ArrayElem:
				t.Fatalf("ActionAllow leaked array AST node in %q", cmd)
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

		// Verify parsed commands contain no opaque builtins, no always-opaque
		// exec wrappers/shells, no glob/dynamic argv[0], and no dynamic command
		// that could match any ask rule in starter preset.
		if parsed.Opaque {
			t.Fatalf("ActionAllow disagreed with ParseCommand.Opaque for %q: %s", cmd, parsed.OpaqueReason)
		}
		for _, sc := range parsed.Commands {
			if sc.Program != "[" && strings.ContainsAny(sc.Program, "*?[]") {
				t.Fatalf("ActionAllow leaked glob in command name %q for %q", sc.Program, cmd)
			}
			if opaqueBashBuiltins[sc.Program] {
				t.Fatalf("ActionAllow leaked opaque builtin %q in %q", sc.Program, cmd)
			}
			if _, isOpaqueProg := alwaysOpaquePrograms[sc.Program]; isOpaqueProg {
				t.Fatalf("ActionAllow leaked always-opaque program %q in %q", sc.Program, cmd)
			}
			if sc.HasDynamicArgs {
				for _, r := range starter.Rules {
					if r.Action == model.BashApprovalActionAsk && dynamicCommandCouldMatchRule(sc, r.Pattern) {
						t.Fatalf("ActionAllow missed wildcard ask match (%q) for %q", r.Pattern, cmd)
					}
				}
			}
		}
	})
}

// hasGateJargonLeak checks whether the gate's own wording (outside quoted
// echoed tokens and raw parser-echoed command substrings) contains internal
// jargon such as "*syntax.", "AST", "opaque", or "(((".
func hasGateJargonLeak(msg, cmd string) bool {
	if msg == "" {
		return false
	}
	if strings.Contains(msg, "*syntax.") {
		return true
	}
	var b strings.Builder
	inQuote := false
	escaped := false
	for i := 0; i < len(msg); i++ {
		c := msg[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuote {
			escaped = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if !inQuote {
			b.WriteByte(c)
		}
	}
	own := b.String()
	if strings.HasPrefix(own, "Could not parse") || strings.HasPrefix(own, "could not parse") {
		return false
	}
	if strings.Contains(own, "AST") && !strings.Contains(cmd, "AST") {
		return true
	}
	if strings.Contains(strings.ToLower(own), "opaque") && !strings.Contains(strings.ToLower(cmd), "opaque") {
		return true
	}
	if strings.Contains(own, "(((") && !strings.Contains(cmd, "(((") {
		return true
	}
	return false
}

// FuzzR6SecurityInvariants adopts the Round-6 adversarial security fuzzer from
// 4de2cc32/gates161_r6_fuzz_test.go.
func FuzzR6SecurityInvariants(f *testing.F) {
	seeds := []string{
		"ls -la",
		"git status",
		`git ls-remote --sort=$X /tmp/repo`,
		`git ls-remote --sort $X /tmp/repo`,
		`git ls-remote --sort {refname,--upload-pack=id} /tmp/repo`,
		`git clone -b {main,--upload-pack=id} /tmp/repo /tmp/dst`,
		`git fetch -j {1,--upload-pack=id} /tmp/repo`,
		`git ls-remote --sort=$(echo a --upload-pack=id) /tmp/repo`,
		`git ls-remote --sort="$@" /tmp/repo`,
		`git diff --function-context --output=/tmp/out`,
		`git diff --relative --ext-diff`,
		`git diff --unified --output=/tmp/out`,
		`git diff -U --output=/tmp/out`,
		`git diff -M --output=/tmp/out`,
		`git log --pretty --output=/tmp/out`,
		`git log -10 --oneline`,
		`git switch -c feat`,
		`git show --pretty --output=/tmp/out`,
		`git status --column --bogus`,
		`git branch --abbrev --edit-description`,
		`git push --repo {origin,--receive-pack=id} HEAD`,
		`git push -uf "$REMOTE" main`,
		`git push --for "$REMOTE" main`,
		`rm -rf /tmp/foo/`,
		`rm -rf /tmp/foo/bar`,
		`rm -rf /tmp//foo`,
		`rm -rf /tmp/./foo`,
		`rm --r "$DIR"`,
		`rm --f "$FILE"`,
		`rm -fr "$DIR"`,
		`deploy "$*" prod`,
		`deploy "$@" prod`,
		`tar --checkpoint-=exec=id -cf /dev/null f`,
		`tar czf - --exclude=/tmp f`,
		`tar -czf "$OUT" src/*`,
		`ssh user@host -o ProxyCommand=id`,
		`sftp -D id`,
		`curl -c /tmp/c -D /tmp/d https://example.com`,
		`node -'((('`,
		`echo ${ echo hi; }`,
		`echo ${| REPLY=hi; }`,
		`for PATH in /tmp/evil; do ls; done`,
		`HOME=/tmp/h git status`,
		`XDG_CONFIG_HOME=/tmp/x git status`,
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
	allowAllRules := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeRules,
		Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: "*"}},
	}

	f.Fuzz(func(t *testing.T, cmd string) {
		ctx := context.Background()

		decAll, err := eng.Evaluate(ctx, EvalRequest{Command: cmd, HumanStarted: true, Policy: allMode})
		if err != nil || decAll.Action != ActionAsk || decAll.CanAlwaysAllow {
			t.Fatalf("mode=all violated for %q: err=%v dec=%+v", cmd, err, decAll)
		}

		decNH, err := eng.Evaluate(ctx, EvalRequest{Command: cmd, HumanStarted: false, Policy: emptyRules})
		if err != nil || decNH.Action != ActionAsk {
			t.Fatalf("non-human empty rules violated for %q: err=%v dec=%+v", cmd, err, decNH)
		}

		dec, err := eng.Evaluate(ctx, EvalRequest{Command: cmd, HumanStarted: true, Policy: starter})
		if err != nil {
			t.Fatalf("rules mode error for %q: %v", cmd, err)
		}
		if dec.Opaque && (dec.Action != ActionAsk || dec.CanAlwaysAllow) {
			t.Fatalf("opaque invariant violated for %q: %+v", cmd, dec)
		}
		if hasGateJargonLeak(dec.Reason, cmd) || hasGateJargonLeak(dec.OpaqueReason, cmd) {
			t.Fatalf("jargon leaked for %q: reason=%q opaqueReason=%q", cmd, dec.Reason, dec.OpaqueReason)
		}

		parsed := ParseCommand(cmd)
		hasDyn := false
		for _, sc := range parsed.Commands {
			if sc.HasDynamicArgs {
				hasDyn = true
				break
			}
		}
		if hasDyn {
			decD, err := eng.Evaluate(ctx, EvalRequest{Command: cmd, HumanStarted: false, Policy: allowAllRules})
			if err != nil || decD.Action != ActionAsk {
				t.Fatalf("non-human allow-all matched dynamic %q: err=%v dec=%+v", cmd, err, decD)
			}
		}

		if dec.Action != ActionAllow {
			return
		}
		if checkSourceBytes(cmd) != none {
			t.Fatalf("ActionAllow with control bytes: %q", cmd)
		}
		parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
		file, parseErr := parser.Parse(strings.NewReader(cmd), "")
		if parseErr != nil {
			t.Fatalf("ActionAllow on unparseable %q: %v", cmd, parseErr)
		}
		syntax.Walk(file, func(n syntax.Node) bool {
			if n == nil {
				return false
			}
			switch v := n.(type) {
			case *syntax.ParamExp:
				if v.Index != nil || len(v.Subscripts) > 0 || v.Slice != nil ||
					v.Excl || v.Length || v.Width || v.IsSet || v.Names != 0 ||
					v.Repl != nil || v.Exp != nil || v.Param == nil || !isAllowedParamName(v.Param.Value) {
					t.Fatalf("ActionAllow leaked non-simple ParamExp in %q", cmd)
				}
			case *syntax.Assign:
				if v.Append || v.Index != nil || v.Array != nil {
					t.Fatalf("ActionAllow leaked disallowed Assign in %q", cmd)
				}
			case *syntax.DeclClause:
				if v.Variant == nil || v.Variant.Value != "export" {
					t.Fatalf("ActionAllow leaked non-export DeclClause in %q", cmd)
				}
			case *syntax.ForClause:
				if v.Select {
					t.Fatalf("ActionAllow leaked select in %q", cmd)
				}
			case *syntax.TestClause, *syntax.TimeClause, *syntax.CStyleLoop,
				*syntax.ArrayExpr, *syntax.ArrayElem, *syntax.ArithmExp,
				*syntax.ArithmCmd, *syntax.ProcSubst, *syntax.FuncDecl,
				*syntax.CoprocClause, *syntax.LetClause, *syntax.ExtGlob:
				t.Fatalf("ActionAllow leaked disallowed AST node %T in %q", v, cmd)
			case *syntax.SglQuoted:
				if v.Dollar {
					t.Fatalf("ActionAllow leaked $'...' in %q", cmd)
				}
			case *syntax.DblQuoted:
				if v.Dollar {
					t.Fatalf("ActionAllow leaked $\"...\" in %q", cmd)
				}
			}
			return true
		})
		for _, sc := range parsed.Commands {
			if sc.Program != "[" && strings.ContainsAny(sc.Program, "*?[]") {
				t.Fatalf("ActionAllow leaked glob argv[0] %q in %q", sc.Program, cmd)
			}
			if opaqueBashBuiltins[sc.Program] {
				t.Fatalf("ActionAllow leaked opaque builtin %q in %q", sc.Program, cmd)
			}
			if _, isOpaqueProg := alwaysOpaquePrograms[sc.Program]; isOpaqueProg {
				t.Fatalf("ActionAllow leaked always-opaque program %q in %q", sc.Program, cmd)
			}
			if sc.HasDynamicArgs {
				for _, r := range starter.Rules {
					if r.Action == model.BashApprovalActionAsk && dynamicCommandCouldMatchRule(sc, r.Pattern) {
						t.Fatalf("ActionAllow missed wildcard ask match (%q) for %q", r.Pattern, cmd)
					}
				}
			}
		}
	})
}

// FuzzR6AskAllowAndOptionTables adopts the Round-6 ASK/ALLOW isolation and
// wildcard soundness fuzzer from 7855ce17/gates161_r6_fuzz_test.go.
func FuzzR6AskAllowAndOptionTables(f *testing.F) {
	seeds := []struct {
		pat, prog, arg1, arg2, val string
	}{
		{"rm *--force*", "rm", "--fo", "/workspace", "x"},
		{"rm * -r *", "rm", "-fr", "/workspace", "-r"},
		{"rm -rf /tmp/?*", "rm", "-rf", "/tmp/foo", "/etc"},
		{"git push *--force*", "git", "push", "--for", "main"},
		{"git push * -f *", "git", "push", "-uf", "origin"},
		{"git push * :*", "git", "push", "origin", ":main"},
		{"git push * +*", "git", "push", "origin", "+main"},
		{"rsync -e *", "rsync", "-e", "sh", "src"},
		{"ssh 127.0.0.1 *", "ssh", "127.0.0.1", "-o", "proxycommand=id"},
		{"tar *--checkpoint-action*", "tar", "--check=1", "-cf", "/dev/null"},
		{"curl *", "curl", "-sS", "https://example.com", "--config"},
		{"wget *", "wget", "-q", "https://example.com", "--exe=x"},
		{"kubectl delete*", "kubectl", "--namespace=prod", "delete", "pod"},
		{"prog --alpha * --beta *", "prog", "--a", "--b", "val"},
		{"deploy prod", "deploy", `"$@"`, "prod", ""},
	}
	for _, s := range seeds {
		f.Add(s.pat, s.prog, s.arg1, s.arg2, s.val)
	}

	eng := NewRuleEngine()
	starterPol := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeRules,
		Rules: StarterPresetRules(),
	}

	f.Fuzz(func(t *testing.T, pat, prog, arg1, arg2, val string) {
		if len(pat) > 128 || len(prog) > 32 || len(arg1) > 64 || len(arg2) > 64 || len(val) > 64 {
			return
		}
		text := strings.TrimSpace(prog + " " + arg1 + " " + arg2)
		if MatchGlob(pat, text) && !MatchGlobForAsk(pat, text) {
			t.Fatalf("MatchGlob(%q, %q)=true but MatchGlobForAsk=false", pat, text)
		}

		if isSimpleIdentOrCmd(prog) && isSafeQuotedVal(arg1) && isSafeQuotedVal(val) {
			dynScript := prog + ` ` + arg1 + ` "$X"`
			concScript := prog + ` ` + arg1 + ` "` + val + `"`
			pDyn := ParseCommand(dynScript)
			pConc := ParseCommand(concScript)
			if !pDyn.Opaque && !pConc.Opaque && len(pDyn.Commands) == 1 && len(pConc.Commands) == 1 {
				cDyn := pDyn.Commands[0]
				cConc := pConc.Commands[0]
				if cDyn.HasDynamicArgs && !cConc.HasDynamicArgs {
					if MatchGlobForAsk(pat, cConc.Raw) {
						matched := false
						for _, tmpl := range cDyn.Templates {
							if GlobIntersectsTemplateForAsk(pat, tmpl) {
								matched = true
								break
							}
						}
						if !matched {
							t.Fatalf("WILDCARD SOUNDNESS VIOLATION (Ask): pat=%q dyn=%q conc=%q val=%q",
								pat, dynScript, concScript, val)
						}
					}
					allowPol := model.PodBashApprovalPolicy{
						Mode:  model.BashApprovalModeRules,
						Rules: []model.BashApprovalRule{{Action: model.BashApprovalActionAllow, Pattern: "*"}},
					}
					dec, err := eng.Evaluate(context.Background(), EvalRequest{
						Policy:       allowPol,
						Command:      dynScript,
						HumanStarted: false,
					})
					if err != nil {
						t.Fatalf("Evaluate error: %v", err)
					}
					if dec.Action != ActionAsk {
						t.Fatalf("ALLOW MATCHED DYNAMIC CMD: dyn=%q action=%s reason=%q", dynScript, dec.Action, dec.Reason)
					}
				}
			}
		}

		emptyPol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}
		if strings.TrimSpace(text) != "" {
			decNH, err := eng.Evaluate(context.Background(), EvalRequest{
				Policy:       emptyPol,
				Command:      text,
				HumanStarted: false,
			})
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if decNH.Action != ActionAsk {
				t.Fatalf("NON-HUMAN UNMATCHED ALLOWED: cmd=%q action=%s reason=%q", text, decNH.Action, decNH.Reason)
			}
		}

		allPol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeAll}
		decAll, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       allPol,
			Command:      text,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatalf("Evaluate mode=all error: %v", err)
		}
		if decAll.Action != ActionAsk {
			t.Fatalf("MODE ALL ALLOWED: cmd=%q action=%s", text, decAll.Action)
		}

		_, _ = eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starterPol,
			Command:      text,
			HumanStarted: true,
		})
	})
}

func isSimpleIdentOrCmd(s string) bool {
	if s == "" || len(s) > 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return s[0] != '-'
}

func isSafeQuotedVal(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' || c == '$' || c == '`' || c == '\'' || c == ';' || c == '|' || c == '&' || c == '<' || c == '>' || c == '(' || c == ')' || c == ' ' || c == '\t' || c == '*' || c == '?' || c == '[' || c == ']' || c == '{' || c == '}' || c == '#' || c == '~' || c == '!' {
			return false
		}
	}
	return true
}
