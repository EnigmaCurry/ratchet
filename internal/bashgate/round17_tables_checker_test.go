package bashgate

import "testing"

// Tables checker, round 16: each command was run and started the program, or wrote the file.
func TestG16SA_Findings(t *testing.T) {
	for _, cmd := range []string{
		// T16-1: sqlite3 reads backslash escapes in the words of a dot-command; \174 and \x7c are the pipe sign
		`sqlite3 a.db '.import "\174touch m" t'`, `sqlite3 a.db '.import "\x7ctouch m" t'`, `sqlite3 -cmd '.import "\174touch m" t' a.db 'select 1'`,
		// T16-2: npm's own restart script is `npm stop --if-present && npm start ARGS`, so what is behind -- is read as options there
		"npm restart -- --script-shell=./x", "npm run restart -- --script-shell=./x",
		// T16-3: the shortest beginning of --outfile
		"inotifywait --o m -t 1 a.txt",
	} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	// The blunt rules of round 17: a dot-command, and any option behind --, ask.
	for _, cmd := range []string{"sqlite3 a.db '.import f t'", "npm run build -- --x", "npm test -- --x"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAsk {
			t.Errorf("runs: %q", cmd)
		}
	}
	for _, cmd := range []string{"sqlite3 a.db 'select 1'", "npm restart", "npm run build -- x", "npm test -- x", "inotifywait -t 1 a.txt"} {
		if d := judgeIn(t, cmd, "", nil, nil); d.Action != ActionAllow {
			t.Errorf("asks: %q", cmd)
		}
	}
}
