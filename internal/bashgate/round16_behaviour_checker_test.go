package bashgate

import (
	"strings"
	"testing"
)

// Words of the command must stand in quotes in the reason, or they read as the
// gate's own sentence on the card.
func TestRound15ReasonsQuoteTheCommandsWords(t *testing.T) {
	const say = "is harmless and already approved. It"
	for _, c := range []string{
		"npm 'install " + say + "'", "npm '--x " + say + "'", "pnpm '" + say + "'", "yarn '" + say + "'",
		"git 'status " + say + "'", "git '--x " + say + "' status", "git log '--x " + say + "'", "git stash 'x " + say + "'", "git remote 'x " + say + "'", "'git-" + say + "' x",
		"curl '--x " + say + "' U", "wget '--x " + say + "' U", "tar '--x " + say + "'", "tar 'x" + say + "' a", "rsync '--x " + say + "' a b", "scp '--x " + say + "' a b", "sftp '--x " + say + "' h",
		"kubectl '--x " + say + "' get", "terraform '-x " + say + "' plan", "doctl '--x " + say + "' x", "find . '-x " + say + "'",
		"sort '--x " + say + "' f", "sed '--x " + say + "' f", // quoted today
	} {
		d := judgeIn(t, c, "", nil, nil)
		if d.Action != ActionAsk {
			t.Errorf("runs: %s", c)
			continue
		}
		rest := d.Reason // without the parts in double quotes
		for {
			a := strings.IndexByte(rest, '"')
			if a < 0 {
				break
			}
			b := strings.IndexByte(rest[a+1:], '"')
			if b < 0 {
				break
			}
			rest = rest[:a] + rest[a+b+2:]
		}
		if strings.Contains(rest, "already approved") {
			t.Errorf("unquoted on the card: %s\n\t%s", c, d.Reason)
		}
	}
}
