package bashgate

import (
	_ "embed"
	"strings"
	"testing"
)

//go:embed testdata/commands.tsv
var commandCorpus string

// TestCommandCorpus fixes the decision under the starter preset on a
// human-started turn for several hundred commands bots and people type. A
// changed line is a change in what the owner has to approve: review it, then
// update the file.
func TestCommandCorpus(t *testing.T) {
	run, ask := 0, 0
	for i, line := range strings.Split(strings.TrimSpace(commandCorpus), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		want, cmd, ok := strings.Cut(line, "\t")
		if !ok || want != "run" && want != "ask" {
			t.Fatalf("commands.tsv:%d: want `run` or `ask`, a tab and a command", i+1)
		}
		script := cmd
		if strings.Contains(cmd, "<<") { // here-documents are kept on one line
			script = strings.ReplaceAll(cmd, `\n`, "\n")
		}
		d := presetAction(script, "")
		got := "run"
		if d.Action == ActionAsk {
			got, ask = "ask", ask+1
		} else {
			run++
		}
		if got != want {
			t.Errorf("commands.tsv:%d: %q: %s, want %s: %s", i+1, cmd, got, want, d.Reason)
		}
	}
	t.Logf("%d run, %d ask", run, ask)
}
