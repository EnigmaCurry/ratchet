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

// TestCorpusWithHomeInSSHCommand: a GIT_SSH_COMMAND that is fixed text, or has only $HOME,
// $PWD and ~, changes nothing for any of these commands, and there is no note.
func TestCorpusWithHomeInSSHCommand(t *testing.T) {
	for _, v := range []string{"ssh -i /k/id", "ssh -i ~/.ssh/id", "ssh -i $HOME/.ssh/id", `ssh -F "${HOME}/c" -o "UserKnownHostsFile=$HOME/kh $PWD/kh"`, "ssh -F $PWD/keys/cfg", "sh -c 'ssh -i $HOME/.ssh/id \"$@\"'"} {
		env := map[string]string{sshVariable: v, "HOME": "/workspace/home"}
		if note := SSHWriteNote(env); note != "" {
			t.Errorf("%q: %s", v, note)
		}
		for _, line := range strings.Split(strings.TrimSpace(commandCorpus), "\n") {
			_, cmd, ok := strings.Cut(line, "\t")
			if !ok || strings.HasPrefix(line, "#") {
				continue
			}
			for _, judge := range []func(map[string]string) Decision{
				func(env map[string]string) Decision { return judgeIn(t, cmd, "", env, nil) },
				func(env map[string]string) Decision { return judgeAllowed(t, cmd, env, nil) },
			} {
				if with, without := judge(env), judge(map[string]string{"HOME": "/workspace/home"}); with.Action != without.Action || with.Reason != without.Reason {
					t.Errorf("%q with %q: %s %s, without: %s %s", cmd, v, with.Action, with.Reason, without.Action, without.Reason)
				}
			}
		}
	}
}
