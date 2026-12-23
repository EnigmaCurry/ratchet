package bashgate

import (
	"context"
	"testing"
)

// TestG13SB_Findings has the findings of the core checker of round 13: every row ran unasked at d8a4c1c.
func TestG13SB_Findings(t *testing.T) {
	for _, r := range [][2]string{
		// R13-1: inside $( ) bash prints what it parsed, redirections last, and reads that again. So "!" behind a
		// leading redirection is the keyword, and the next word is the program. The gate takes "!" for the program.
		{"R13-1", `echo "$(</dev/null ! rm -rf src)"`},
		{"R13-1", `echo "$(</dev/null ! git push --force)"`},
		{"R13-1", `echo "$(</dev/null ! bash -c 'evil')"`},
		{"R13-1", `echo "$(</dev/null ! git -c core.pager=evil -p log)"`},
		{"R13-1", `echo "$(</dev/null ! eval "$X")"`},
		{"R13-1", `x=$(2>&1 ! kubectl delete ns prod)`},
		{"R13-1", `x=$(2>/dev/null ! cp evil ~/go/bin/git); git status`},
		{"R13-1", "cat <<E\n$(<<<x ! ! rm -rf src)\nE"},
		{"R13-1", `echo $(true; ( >f ! A=1 rm -rf src ))`},
		// R13-2: the subcommand of go and cargo is a word that is not fixed text, behind an option.
		{"R13-2", `X=install; go -C m "$X" ./git; git status`},
		{"R13-2", `X=install; go -C=m $X ./git; git status`},
		{"R13-2", `go -C m {install,-v} ./git; git status`},
		{"R13-2", `go -C m $(echo install) ./git; git status`},
		{"R13-2", `go -C m in"$NONE"stall ./git; git status`},
		{"R13-2", `X=install; cargo +nightly $X git; git status`},
		{"R13-2", `X=install; git status; cargo -q "$X" --path .`},
	} {
		if d := judgeIn(t, r[1], "", nil, nil); d.Action == ActionAllow {
			t.Errorf("%s runs unasked: %s", r[0], r[1])
		}
	}
}

// TestG13SA_Findings has those of the tables checker. Its rows with `fdfind -x`
// and `tmux new -d CMD` are left out: programs that also do something else stay
// a documented residual.
func TestG13SA_Findings(t *testing.T) {
	for _, cmd := range []string{
		// T13-1: `install` in a variable behind an option of go or cargo
		`X=install; go -C src/git "$X" .; git status`, `X=install; go -C src/git $X .; git status`, `go -C src/git "$(echo install)" .; git status`,
		`go -C src/git {install,.}; git status`, `for x in install; do go -C src/git $x .; done; git status`,
		`X=install; cargo -q "$X" --path a; git status`, `X=install; cargo +stable "$X" a; git status`,
		// T13-2: programs that only start another program, missing in alwaysOpaquePrograms
		"cp evil .git/config; setpriv git status", "setpriv cp evil .git/config; git status", "cp evil .git/config; uname26 git status", "cp evil .git/config; ssh-agent git status",
		"cp evil .git/config; mise exec -- git status", "cp evil .git/config; mise x -- git status", "cp evil .git/config; uv run git status", "cp evil .git/config; tini -s -- git status",
		"cp evil .git/config; pipesz -c git status", "cp evil .git/config; choom -n 0 -- git status",
		"setpriv rm -rf d", "ssh-agent rm -rf d", "mise exec -- rm -rf d", "setpriv git push --force origin main",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
}

// TestRound13InstallHiddenBehindAnOption has the behaviour checker's.
// The subcommand of go and cargo stands in a variable behind an option or a
// +toolchain word. bash runs "install" there; the gate has to ask, as it does
// for `V=install; go $V ./git && git status`.
func TestRound13InstallHiddenBehindAnOption(t *testing.T) {
	e := NewRuleEngine()
	for _, c := range []string{
		"V=install; go $V ./git && git status", // asks today
		"V=install; go -C . $V ./git && git status",
		"V=install; go -C . \"$V\" ./git && git status",
		"for v in install; do go -C . \"$v\" ./git; done; git status",
		"go -C . $(echo install) ./git && git status",
		"go -C . inst{all,} ./git && git status",
		"V=install; cargo +nightly $V git && git status",
		"V=install; cargo -q \"$V\" git && git status",
	} {
		d, err := e.Evaluate(context.Background(), EvalRequest{Command: c, Tool: "bash", HumanStarted: true, Policy: StarterPresetPolicy()})
		if err != nil {
			t.Fatal(err)
		}
		if d.Action != ActionAsk {
			t.Errorf("runs unasked: %s", c)
		}
	}
}
