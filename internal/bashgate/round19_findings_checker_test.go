package bashgate

import "testing"

// A backslash in front of braces hides a listed option from the form tables: the
// text of a word with braces keeps the backslash, which bash takes away.
func TestG18SB_Findings(t *testing.T) {
	for _, cmd := range []string{
		`fd a.txt \-{j1,x} touch M1`, `rg \-{-pre=./p,i} a a.txt`, `openssl rand \-{out,hex} 4`, `tree \-{o,a} f`, `less \-{o,N}f a`,
		`less \-of} a`, `file \-{C,b} -m a`, `ss \-{K,n}`, `inotifywait \-{o,q} f .`, `journalctl \-{-rotate,q}`, `eslint \-{-fix,-quiet} .`,
		`cargo build \-{-config=a,q}`, `kubectl get p \-{-profile=cpu,v=0}`,
	} {
		if d := g15decide(cmd, true, StarterPresetRules()); d.Action != ActionAsk {
			t.Errorf("runs unasked: %s", cmd)
		}
	}
}
