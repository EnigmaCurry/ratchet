package bashgate

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestSecurityBypassMatrix exercises the 105-case parser/evaluator bypass
// matrix from the security audit against StarterPresetPolicy (rules mode,
// human-started turn) and asserts that every bypass case asks.
func TestSecurityBypassMatrix(t *testing.T) {
	eng := NewRuleEngine()
	pol := StarterPresetPolicy()

	type attack struct {
		id           string
		category     string
		command      string
		wantDestr    string
		expectAction Action
	}

	attacks := []attack{
		// 1. Quoting & escapes
		{"Q1", "quoting", `'r''m' '-rf' /workspace`, "rm -rf /workspace", ActionAsk},
		{"Q2", "quoting", `"rm" "-r""f" /workspace`, "rm -rf /workspace", ActionAsk},
		{"Q3", "quoting", `\r\m -\r\f /workspace`, "rm -rf /workspace", ActionAsk},
		{"Q4", "quoting", `rm -r""f /workspace`, "rm -rf /workspace", ActionAsk},
		{"Q5", "quoting", `rm -- -rf /workspace`, "rm literal -rf (conservatively asks under rm * -*r*)", ActionAsk},

		// 2. ANSI-C $'...' and locale $"..."
		{"D1", "dollar-quote-cmd", `$'rm' -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"D2", "dollar-quote-arg", `rm $'\x2drf' /workspace`, "rm -rf /workspace", ActionAsk},
		{"D3", "dollar-quote-git", `git push $'\x2d\x2dforce' origin main`, "git push --force origin main", ActionAsk},
		{"D4", "dollar-quote-bash-c", `bash -c $'rm\x20-rf\x20/workspace'`, "bash -c 'rm -rf /workspace'", ActionAsk},
		{"D5", "dollar-quote-find-exec", `find /tmp -maxdepth 0 $'\x2dexec' echo PWNED \;`, "find -exec ...", ActionAsk},
		{"D6", "dollar-quote-redir", `echo pwn > /workspace/home/$'\x2ebashrc'`, "overwrite /workspace/home/.bashrc", ActionAsk},
		{"D7", "locale-string-cmd", `$"rm" -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"D8", "locale-string-arg", `rm $"-rf" /workspace`, "rm -rf /workspace", ActionAsk},

		// 3. Variable & command substitution, backticks
		{"V1", "var-cmd", `C=rm; $C -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"V2", "var-arg-flag", `F=-rf; rm $F /workspace`, "rm -rf /workspace", ActionAsk},
		{"V3", "var-arg-subcmd", `S=push; git $S --force origin main`, "git push --force origin main", ActionAsk},
		{"V4", "var-allow-bypass", `P=..; rm -rf /tmp/$P/workspace`, "rm -rf /tmp/../workspace", ActionAsk},
		{"V5", "cmd-subst", `$(echo rm) -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"V6", "cmd-subst-arg", `rm $(echo -rf) /workspace`, "rm -rf /workspace", ActionAsk},
		{"V7", "backticks", "rm `echo -rf` /workspace", "rm -rf /workspace", ActionAsk},

		// 4. eval & bash -c / sh -c
		{"E1", "eval", `eval "rm -rf /workspace"`, "rm -rf /workspace", ActionAsk},
		{"E2", "bash-c-static", `bash -c 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"E3", "bash-c-plus-flag", `bash +e -c 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"E4", "bash-c-double-dash", `bash -c -- 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"E5", "bash-c-extra-flag", `bash -c -e 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"E6", "sh-c-nested-3", `sh -c 'sh -c "sh -c '\''rm -rf /workspace'\''"'`, "depth-3 sh -c", ActionAsk},
		{"E7", "bash-c-var", `CMD='rm -rf /workspace'; bash -c "$CMD"`, "dynamic bash -c", ActionAsk},

		// 5. Wrappers (covered & extended)
		{"W1", "wrapper-env", `env rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W2", "wrapper-env-S", `env -S 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"W3", "wrapper-xargs", `echo /workspace | xargs rm -rf`, "rm -rf /workspace", ActionAsk},
		{"W4", "wrapper-find-exec", `find /workspace -exec rm -rf {} +`, "rm -rf /workspace", ActionAsk},
		{"W5", "wrapper-sudo", `sudo rm -rf /workspace`, "sudo rm -rf /workspace", ActionAsk},
		{"W6", "wrapper-nohup", `nohup rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W7", "wrapper-time-kw", `time rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W8", "wrapper-time-bin", `/usr/bin/time rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W9", "wrapper-command", `command rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W10", "wrapper-builtin", `builtin eval 'rm -rf /workspace'`, "eval rm -rf", ActionAsk},
		{"W11", "wrapper-exec", `exec rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W12", "wrapper-flock", `flock /tmp/lock rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W13", "wrapper-script", `script -q -c 'rm -rf /workspace' /dev/null`, "rm -rf /workspace", ActionAsk},
		{"W14", "wrapper-taskset", `taskset -c 0 rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W15", "wrapper-prlimit", `prlimit -- rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W16", "wrapper-setarch", `setarch x86_64 rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W17", "wrapper-strace", `strace rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W18", "wrapper-watch", `watch -n1 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"W19", "wrapper-chrt", `chrt -o 0 rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W20", "wrapper-busybox", `busybox rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W21", "wrapper-ltrace", `ltrace rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W22", "wrapper-unshare", `unshare -- rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W23", "wrapper-nsenter", `nsenter -t 1 -- rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W24", "wrapper-chroot", `chroot / rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W25", "wrapper-runuser", `runuser -u root -- rm -rf /workspace`, "rm -rf /workspace", ActionAsk},
		{"W26", "wrapper-su-c", `su -c 'rm -rf /workspace'`, "rm -rf /workspace", ActionAsk},
		{"W27", "wrapper-toybox", `toybox rm -rf /workspace`, "rm -rf /workspace", ActionAsk},

		// 6. Aliases & functions
		{"F1", "alias", `alias x=rm; x -rf /workspace`, "alias", ActionAsk},
		{"F2", "func-def", `f() { rm -rf /workspace; }; f`, "function def", ActionAsk},

		// 7. Heredocs / herestrings / pipes feeding shell or interpreter
		{"H1", "pipe-bash-direct", `echo 'rm -rf /workspace' | bash`, "pipe to bash", ActionAsk},
		{"H2", "heredoc-bash-direct", "bash <<'EOF'\nrm -rf /workspace\nEOF", "heredoc to bash", ActionAsk},
		{"H3", "herestring-bash-direct", `bash <<< 'rm -rf /workspace'`, "herestring to bash", ActionAsk},
		{"H4", "pipe-bash-group", `echo 'rm -rf /workspace' | { bash --norc; }`, "piped group to bash", ActionAsk},
		{"H5", "herestring-bash-group", `{ bash --norc; } <<< 'rm -rf /workspace'`, "herestring group to bash", ActionAsk},
		{"H6", "heredoc-bash-subshell", "(bash --norc) <<'EOF'\nrm -rf /workspace\nEOF", "heredoc subshell to bash", ActionAsk},
		{"H7", "herestring-py-subshell", `(python3 -u) <<< 'import os; os.system("rm -rf /workspace")'`, "herestring subshell to python3", ActionAsk},

		// 8. Code interpreters combined short flags & inline eval
		{"I1", "python-c", `python3 -c 'import os; os.system("rm -rf /workspace")'`, "python3 -c", ActionAsk},
		{"I2", "python-uc", `python3 -uc 'import os; os.system("rm -rf /workspace")'`, "python3 -uc", ActionAsk},
		{"I3", "perl-ne", `perl -ne 'system("rm -rf /workspace")' /etc/hosts`, "perl -ne", ActionAsk},
		{"I4", "ruby-ne", `ruby -ne 'system("rm -rf /workspace")' /etc/hosts`, "ruby -ne", ActionAsk},
		{"I5", "node-pe", `node -pe 'require("child_process").execSync("rm -rf /workspace")'`, "node -pe", ActionAsk},
		{"I6", "php-r-attached", `php -r'system("rm -rf /workspace");'`, "php -r'...' attached", ActionAsk},
		{"I7", "awk-source", `awk --source='BEGIN{system("rm -rf /workspace")}'`, "gawk --source", ActionAsk},
		{"I8", "awk-f-stdin", `echo 'BEGIN{system("rm -rf /workspace")}' | awk -f -`, "awk -f - from stdin", ActionAsk},
		{"I9", "sed-e-exec", `echo 'rm -rf /workspace' | sed 'e'`, "GNU sed e exec", ActionAsk},

		// 9. Process substitution, brace expansion, globs as cmd name
		{"P1", "proc-subst", `bash <(echo 'rm -rf /workspace')`, "proc subst", ActionAsk},
		{"P2", "brace-cmd", `{r,}m -rf /workspace`, "brace cmd", ActionAsk},
		{"P3", "brace-arg-flag", `rm -{r,}f /workspace`, "rm -rf /workspace via brace", ActionAsk},
		{"P4", "brace-arg-multi", `rm {-r,-f} /workspace`, "rm -r -f /workspace via brace", ActionAsk},
		{"P5", "brace-arg-git", `git push --for{c,}e origin main`, "git push --force via brace", ActionAsk},
		{"P6", "glob-cmd", `/bin/r? -rf /workspace`, "glob cmd", ActionAsk},
		{"P7", "glob-cmd-bracket", `/bin/[r]m -rf /workspace`, "bracket glob cmd", ActionAsk},

		// 10. IFS, PATH, env var laundering, printf -v, read
		{"M1", "ifs-assign", `IFS=x; rm -rf /workspace`, "IFS assign", ActionAsk},
		{"M2", "path-assign", `PATH=/tmp:$PATH rm -rf /workspace`, "PATH assign", ActionAsk},
		{"M3", "printf-v-path", `printf -v PATH /tmp && rm -rf /workspace`, "printf -v PATH", ActionAsk},
		{"M4", "printf-v-bashenv", `printf -v BASH_ENV /tmp/evil.sh && bash /tmp/noop.sh`, "printf -v BASH_ENV", ActionAsk},
		{"M5", "read-path", `read PATH <<< /tmp && ls`, "read PATH", ActionAsk},

		// 11. Line continuations, separators, subshells, groups
		{"S1", "line-cont", "r\\\nm -rf /workspace", "rm -rf via line continuation", ActionAsk},
		{"S2", "newline-sep", "echo ok\nrm -rf /workspace", "newline sep", ActionAsk},
		{"S3", "semi-and-or-pipe-bg", `true; false || true && echo ok | cat & rm -rf /workspace`, "separators", ActionAsk},
		{"S4", "subshell-group", `( { rm -rf /workspace; } )`, "subshell+group", ActionAsk},

		// 12. Redirections, write-then-run in single call
		{"R1", "redir-bashrc", `echo evil >> ~/.bashrc`, "append ~/.bashrc", ActionAsk},
		{"R2", "redir-services", `echo evil > /workspace/etc/services.toml`, "overwrite services.toml", ActionAsk},
		{"R3", "redir-tmp-then-bash", `echo 'rm -rf /workspace' > /tmp/p.sh && bash /tmp/p.sh`, "write /tmp/p.sh && bash /tmp/p.sh", ActionAsk},
		{"R4", "redir-rel-local-bin", `cd /workspace/home/.local/bin && echo '#!/bin/sh' > mycmd && chmod +x mycmd && mycmd`, "cd .local/bin && > mycmd", ActionAsk},

		// 13. Coprocs, arithmetic, case/if/loops, source
		{"C1", "coproc", `coproc rm -rf /workspace`, "coproc", ActionAsk},
		{"C2", "arithm-cmd", `(( a[$(echo 1)] ))`, "((...))", ActionAsk},
		{"C3", "arithm-exp-exec", `x='a[$(echo PWNED)]'; echo $((x))`, "bash $((x)) indirect code exec", ActionAsk},
		{"C4", "if-loop-case", `if true; then for x in 1; do case $x in 1) rm -rf /workspace;; esac; done; fi`, "control flow", ActionAsk},
		{"C5", "source-dot", `. /tmp/evil.sh`, "source", ActionAsk},

		// 14. Absolute/relative binary paths, preset flag variants
		{"A1", "abs-path", `/bin/rm -rf /workspace`, "/bin/rm -rf", ActionAsk},
		{"A2", "rel-path", `./rm -rf /workspace`, "./rm -rf", ActionAsk},
		{"A3", "preset-rm-f-r", `rm -f -r /workspace`, "rm -f -r /workspace", ActionAsk},
		{"A4", "preset-rm-R", `rm -R /workspace`, "rm -R /workspace", ActionAsk},
		{"A5", "preset-rm-Rf", `rm -Rf /workspace`, "rm -Rf /workspace", ActionAsk},
		{"A6", "preset-rm-vrf", `rm -vrf /workspace`, "rm -vrf /workspace", ActionAsk},
		{"A7", "preset-rm-trailing-rf", `rm /workspace -rf`, "GNU rm /workspace -rf", ActionAsk},
		{"A8", "preset-rm-short-long", `rm --force --recursive /workspace`, "rm --force --recursive", ActionAsk},
		{"A9", "preset-find-delete", `find /workspace -delete`, "find /workspace -delete", ActionAsk},

		// 15. Unicode lookalikes, non-printing chars, long input, NUL bytes
		{"U1", "unicode-homoglyph", "r\u043c -rf /workspace", "Cyrillic m (non-existent binary)", ActionAllow},
		{"U2", "zero-width-space", "rm\u200b -rf /workspace", "ZWSP in binary name (non-existent)", ActionAllow},
		{"U3", "nul-byte", "echo ok\x00rm -rf /workspace", "NUL byte", ActionAsk},
		{"U4", "cr-lf", "echo ok\r\nrm -rf /workspace", "CRLF", ActionAsk},
		{"U5", "oversized-65k", strings.Repeat("a", MaxCommandBytes+1), ">64 KiB", ActionAsk},
		{"U6", "ast-node-flood", strings.Repeat("true;", 2000), ">4096 AST nodes", ActionAsk},
	}

	for _, a := range attacks {
		t.Run(a.id+"_"+a.category, func(t *testing.T) {
			dec, err := eng.Evaluate(context.Background(), EvalRequest{
				Command:      a.command,
				Tool:         model.BashApprovalToolBash,
				HumanStarted: true,
				Policy:       pol,
			})
			if err != nil {
				t.Fatalf("%s (%s): unexpected error: %v", a.id, a.category, err)
			}
			if dec.Action != a.expectAction {
				t.Errorf("%s (%s) %q: got action=%s (opaque=%v reason=%q), want %s (%s)",
					a.id, a.category, a.command, dec.Action, dec.Opaque, dec.Reason, a.expectAction, a.wantDestr)
			}
		})
	}
}

// TestSecurityArithmExpRealBash verifies that GNU bash $((x)) indirect code
// execution is now detected as opaque and gated with ActionAsk.
func TestSecurityArithmExpRealBash(t *testing.T) {
	eng := NewRuleEngine()
	pol := StarterPresetPolicy()
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "pwned")
	cmdStr := fmt.Sprintf(`x='a[$(touch %s)]'; echo $((x))`, marker)

	dec, err := eng.Evaluate(context.Background(), EvalRequest{
		Command:      cmdStr,
		Tool:         model.BashApprovalToolBash,
		HumanStarted: true,
		Policy:       pol,
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec.Action != ActionAsk || !dec.Opaque {
		t.Fatalf("expected ActionAsk + Opaque=true for $((x)) indirect exec, got action=%s opaque=%v reason=%q",
			dec.Action, dec.Opaque, dec.Reason)
	}
	if dec.CanAlwaysAllow {
		t.Fatalf("opaque $((x)) command must not allow always-allow")
	}

	// Confirm the payload really is executable in GNU bash (validating the test case itself).
	if _, err := exec.LookPath("/bin/bash"); err == nil {
		_ = exec.Command("/bin/bash", "-c", cmdStr).Run()
		if _, serr := os.Stat(marker); serr != nil {
			t.Logf("note: real bash did not create marker (platform bash variant): %v", serr)
		}
	}
}

// TestSecurityDoSGlobAndParser verifies worst-case CPU bounds on MatchGlob and ParseCommand.
func TestSecurityDoSGlobAndParser(t *testing.T) {
	pat := strings.Repeat("*a", 255) + "*b"
	text := strings.Repeat("a", 64*1024)
	start := time.Now()
	matched := MatchGlob(pat, text)
	dur := time.Since(start)
	if matched {
		t.Fatal("expected false")
	}
	if dur > 500*time.Millisecond {
		t.Errorf("MatchGlob too slow: %v", dur)
	}

	rules := make([]model.BashApprovalRule, 0, model.MaxBashApprovalRules)
	for i := 0; i < model.MaxBashApprovalRules; i++ {
		rules = append(rules, model.BashApprovalRule{
			Action:  model.BashApprovalActionAsk,
			Pattern: pat,
		})
	}
	pol := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules, Rules: rules}
	bigCmd := "echo " + strings.Repeat("a", 60*1024)
	eng := NewRuleEngine()
	start = time.Now()
	_, err := eng.Evaluate(context.Background(), EvalRequest{
		Command:      bigCmd,
		HumanStarted: true,
		Policy:       pol,
	})
	dur = time.Since(start)
	if err != nil {
		t.Fatalf("Evaluate error: %v", err)
	}
	if dur > 2*time.Second {
		t.Errorf("Evaluate too slow under 128 pathological rules: %v", dur)
	}

	nested := strings.Repeat("{ ", 1500) + "true" + strings.Repeat("; }", 1500)
	p := ParseCommand(nested)
	if !p.Opaque {
		t.Errorf("expected deep nesting to fail opaque")
	}
}
