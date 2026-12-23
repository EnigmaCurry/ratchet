package bashgate

import "testing"

// -cmd takes -newline for its value, so -init is an option again, and its
// file runs .shell. All of these asked at 481190b.
func TestG17SA_Findings(t *testing.T) {
	for _, cmd := range []string{
		"sqlite3 -cmd -newline -init f", "sqlite3 -separator -cmd -init f a.db", "sqlite3 a.db -nullvalue -newline -init f", "sqlite3 --cmd --newline -init f",
		"sqlite3 -newline -newline -init f 'select 1'", "echo '.shell touch m' > f; sqlite3 -cmd -newline -init f",
		// Harmless, but no option with a value is read.
		"sqlite3 -separator , a.db 'select 1'", "sqlite3 -cmd 'select 1' -newline x a.db 'select 2'", "sqlite3 -nullvalue - -csv a.db 'select 1'",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{"sqlite3 a.db 'select 1'", "sqlite3 -csv -header a.db 'select 1'"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks: %q", cmd)
		}
	}
}
