package bashgate

import (
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestG13SB_ComsubSoup is from the core checker of round 13: token soup inside $( ), whose text bash prints from its parse tree and reads a
// second time. G9_SECS
// sets the time.
func TestG13SB_ComsubSoup(t *testing.T) {
	secs, _ := strconv.Atoi(os.Getenv("G9_SECS"))
	if secs == 0 {
		secs = 4
	}
	tok := []string{"evil", "evil a", "b", "a", "x", "!", "<f !", ">f ! evil", "2>&1 ! A=1", "<<<x ! !", ";", "\n", "&", "&&", "||", "|", "|&", "(", ")", "{", "}", "if", "then", "else", "elif", "fi", "case", "in", "esac", ";;", ";&", ";;&", "for", "i", "do", "done", "while", "until", "<f", ">f", "2>&1", ">&2", "<&-", "<<<x", "<<<'a b'", "&>f", ">>f", "3<f", "A=1", "A=", "A='x y'", "'esac'", "\"!\"", "'}'", "\\!", "\\\n", "#", "# evil c", "'a'", "\"a b\"", "\"$(evil c)\"", "$(evil c)", "$A", "\"$A\"", "$1", "{a,b}", "a*", "~", "<<E\nx\nE\n", "<<'E'\n$(evil c)\nE\n", "<<E\n$(evil c)\nE\n", "<<-E\n\tx\n\tE\n", "echo", "true", "false", ":", "exit", "cd", "export A=1", "\\;", "\\)", "')'", "\"(\"", "$'\\n'", "\\", "\"\\\"\"", "\"`\"", "'\\'", "time", "function", "coproc", "select", "[[", "]]", "f()", "(esac)", "(x)", "x)", "*)", "'x')", "-p", "--"}
	shape := []string{"case T in T) T T;; esac", "case T in (T) T T;; T) T;; esac", "case T in (T|T) T;; esac", "if T T; then T T; else T; fi", "for i in T T; do T T; done", "while T T; do T; exit; done", "{ T T; } T", "(T T) T", "T T T T", "T T T T", "T T; T T", "T T && T T", "T T | T T", "! T T T", "T T & T T", "if T; then T; fi T", "for T in T; do T; done T T"}
	wrap := []string{"echo $(@)", "x=$(@)", "echo \"$(@)\"", "echo $(@)$(@)", "cat <<E\n$(@)\nE", "echo $(b; @)", "echo $( (@) )", "echo $(echo $(@))", "x=\"$(@\n)\"", "cat <<<$(@)", "[ -n \"$(@)\" ]", "for i in $(@); do b; done", "case $(@) in *) b;; esac", "@"}
	seed := time.Now().UnixNano()
	end := time.Now().Add(time.Duration(secs) * time.Second)
	var mu sync.Mutex
	var wg sync.WaitGroup
	made, live, bad := 0, 0, 0
	for n := 0; n < 5; n++ {
		w := newDiffWorker(t)
		r := rand.New(rand.NewSource(seed + int64(n)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				var b strings.Builder
				for _, c := range shape[r.Intn(len(shape))] {
					if c == 'T' {
						b.WriteString(tok[r.Intn(len(tok))])
						if r.Intn(6) == 0 {
							b.WriteString(" " + tok[r.Intn(len(tok))])
						}
					} else {
						b.WriteRune(c)
					}
				}
				s := strings.ReplaceAll(wrap[r.Intn(len(wrap))], "@", b.String())
				p := ParseCommand(s)
				diff := ""
				if !p.Opaque && strings.Contains(s, "evil") {
					diff = w.compare(s, p)
				}
				mu.Lock()
				made++
				if !p.Opaque {
					live++
				}
				if diff != "" {
					if bad++; bad <= 60 {
						t.Errorf("DIFF %s", diff)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if live < 50 {
		t.Errorf("only %d scripts were compared, the test says little", live)
	}
	t.Logf("seed=%d made=%d live=%d bad=%d", seed, made, live, bad)
}
