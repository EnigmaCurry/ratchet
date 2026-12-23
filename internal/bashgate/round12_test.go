package bashgate

import (
	"testing"
)

// TestRound12 has numbers and here-documents that bash and the parser read differently: which ask, and which run.
func TestRound12(t *testing.T) {
	for _, cmd := range []string{
		// numbers in front of a redirection that are, or could be, arguments
		"git checkout HEAD 1766400000000>f", "git restore 2147483648<f", "ls 2147483647>f", "ls 10>f", "ls 01>f", "ls 00>&1",
		"ls 99999999999<<<x", "ls 99999999999<<E\nE", "ls 2>&10", "ls 2>&01", "ls 1>&2-", "ls {v}>f", "ls {1}>f && git push -f",
		// a here-document that the parser ends in the middle of a line
		"cat <<E\na $(ls)E\necho '$(evil)'\nE", "cat <<E\n${A}E\necho '$(evil)'\nE", "cat <<-E\n\t$A\tE\necho '$(evil)'\nE", "cat <<E\n$((1))E\necho '$(evil)'",
		"x=$(cat <<E\n${A}E\necho '$(evil)'\nE\n)", "cat <<A <<B\n${X}A\nB\necho '$(evil)'\nA\nB", "cat <<E\ntext",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{
		"cat <<E\na $(ls)\nE", "cat <<E\n${A}E b\nE\nls", "cat <<-E\n\ta $A\n\tE\nls", "cat <<E\nE", "cat <<A <<B\n$X\nA\nb\nB\nls", "x=$(cat <<'E'\n${A}E\nE\n)",
		"ls 1&>f", "ls 1&>>f", "make 2>&1 | tail -5", "make 2>/dev/null", "ls 3<f", "ls 1 >f", "ls 2147483648 >f", "ls >&2", "ls 2>&-",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks %q: %s", cmd, d.Reason)
		}
	}
	for _, cmd := range []string{"evil 1&>f", "evil 2147483648&>>f"} {
		if p := ParseCommand(cmd); len(p.Commands) != 1 || len(p.Commands[0].Argv) != 2 {
			t.Errorf("%q: the number is an argument: %+v", cmd, p.Commands)
		}
	}
}
