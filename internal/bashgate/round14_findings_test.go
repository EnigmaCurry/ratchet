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
