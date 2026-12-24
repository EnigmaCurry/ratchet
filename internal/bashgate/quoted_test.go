package bashgate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestQuotedCommands(t *testing.T) {
	for cmd, want := range map[string][]string{
		`rm "a b"; rm a b`:                     {`rm 'a b'`, `rm a b`},
		`echo '' "" x\ y 'a"b' "it's"`:         {`echo '' '' 'x y' 'a"b' $'it\'s'`},
		`echo "$X y"  '$X' ${Y}z $Y "${Y}z"`:   {`echo "$X y" '$X' ${Y}z $Y "${Y}z"`},
		`echo 'a b'"$X"c\ d ~/"a b" '~/x' a=~`: {`echo 'a b'"$X"c\ d ~/'a b' '~/x' a=~`},
		`echo *.go '*.go' {a,"b c"}/x a[bc]`:   {`echo *.go '*.go' {a,"b c"}/x a[bc]`},
		`echo "$X\"q"`:                         {`echo "$X\"q"`},
		"echo 'a\nb'":                          {`echo $'a\nb'`},
		`grm "a b"`:                            {`grm 'a b'`},
		`"A=1" x`:                              {`'A=1' x`},
		`export A="b c" B="$X y"; ls`:          {`export 'A=b c' B="$X y"`, `ls`},
		`export "A=$X y"`:                      nil,
		// What argv does not have either: assignments, redirections, the text of $(...).
		`TOKEN=hunter2 echo a > "o ut" <<< hunter3`: {`echo a`},
		`echo "x $(cat 'a b') y"; ls`:               {`cat 'a b'`, `echo "x $(...) y"`, `ls`},
	} {
		var got []string
		for _, c := range ParseCommand(cmd).Commands {
			got = append(got, c.Quoted)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n%q, want\n%q", cmd, got, want)
		}
	}
}

// TestQuotedReadsBack: the text is the same command for the gate.
func TestQuotedReadsBack(t *testing.T) {
	file, err := os.ReadFile(filepath.Join("testdata", "commands.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	var cmds []string
	for _, line := range strings.Split(string(file), "\n") {
		cmds = append(cmds, strings.Split(line, "\t")...)
	}
	tried := 0
	for _, cmd := range append(cmds, `echo "$X" '$X' \$X ''`, `echo ~ '~' ~/x "~/x" a\ b "a\\b" 'a\b'`, `ls {a,b} "{a,b}" \{a,b}`, `echo "a b"*'c d'?`) {
		for _, c := range ParseCommand(cmd).Commands {
			again := ParseCommand(c.Quoted).Commands
			if len(again) == 0 {
				continue // asks alone, as `cat | cmd` can without its pipe
			}
			tried++
			last := again[len(again)-1]
			if !slices.Equal(last.Argv, c.Argv) || !slices.Equal(last.Tilde, c.Tilde) || last.Quoted != c.Quoted || last.HasDynamicArgs != c.HasDynamicArgs && !strings.Contains(cmd, "<<") {
				t.Errorf("%s: %q reads as %q, not %q", cmd, c.Quoted, last.Argv, c.Argv)
			}
		}
	}
	if tried < 500 {
		t.Errorf("only %d commands tried", tried)
	}
}

// TestDecisionShowsNoMoreThanBefore: what a viewer of the Pod gets has nothing of the
// Env, and the new field nothing that argv does not have.
func TestDecisionShowsNoMoreThanBefore(t *testing.T) {
	d := judgeIn(t, `KEY=typed1 echo "$SECRET" ~/x "$HOME/y" "$(printf typed2)"; ls "$SECRET" > typed3`, "",
		map[string]string{"SECRET": "hunter2", "HOME": "/workspace/hunter3"}, map[string]string{"OTHER": "hunter4"})
	if len(d.Evaluations) != 3 {
		t.Fatalf("%d commands: %s", len(d.Evaluations), d.Reason)
	}
	all, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(all), "hunter") {
		t.Errorf("a value of the Env is in %s", all)
	}
	for _, ev := range d.Evaluations {
		if ev.Command.Program != "printf" && strings.Contains(ev.Command.Quoted, "typed") {
			t.Errorf("%q has more than %q", ev.Command.Quoted, ev.Command.Argv)
		}
	}
	if !strings.Contains(string(all), `"quoted":"echo \"$SECRET\" ~/x \"$HOME/y\" \"$(...)\""`) {
		t.Errorf("quoted is missing: %s", all)
	}
}
