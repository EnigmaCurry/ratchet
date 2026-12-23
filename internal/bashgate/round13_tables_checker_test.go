package bashgate

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestRedirectionNumbersMatchBash is by the tables checker of round 12: every number in front of / behind every operator: bash's argv against the gate's.
func TestRedirectionNumbersMatchBash(t *testing.T) {
	if testing.Short() {
		t.Skip("runs many scripts")
	}
	dir := t.TempDir()
	nums := []string{"0", "1", "2", "3", "9", "00", "01", "007", "10", "11", "254", "255", "256", "1023", "1024", "65536", "2147483646", "2147483647", "2147483648", "02147483647", "02147483648", "0000000000000000000002147483647", "4294967295", "4294967296", "4294967297", "9223372036854775807", "9223372036854775808", "18446744073709551615", "18446744073709551616", "18446744073709551617", "99999999999999999999999999999999"}
	ops := []string{">f", ">>f", "<in", "<>f", ">|f", ">&2", ">&-", "<&0", "<&-", "&>f", "&>>f", ">&f", "<<<x", ">&3", "<&3", ">&2-", ">&10", ">&02", ">&2147483648", ">& 2", "< in", ">&$NONE", "<<E\nx\nE", "<<-E\nx\nE"}
	os.Mkdir(dir+"/stub", 0o700)
	stub := "#!/bin/bash\n(printf '%s\\0' \"$0\" \"$@\") >\"$LOG\"\n"
	for _, q := range []string{"ls"} {
		os.WriteFile(dir+"/stub/"+q, []byte(stub), 0o700)
	}
	n, al, bad, ran := 0, 0, 0, 0
	for _, num := range nums {
		for _, pre := range []string{" ", "", " a ", " -", "a", " \\\n", " 1 "} {
			for _, op := range ops {
				for _, post := range []string{"", " z"} {
					if strings.HasPrefix(op, "<<") && !strings.HasPrefix(op, "<<<") && post != "" {
						continue
					}
					s := "ls" + pre + num + op + post
					n++
					j := judgeIn(t, s, "", nil, nil)
					if j.Action != ActionAllow {
						continue
					}
					al++
					p := ParseCommand(s)
					if len(p.Commands) != 1 {
						t.Errorf("%q: %d commands", s, len(p.Commands))
						continue
					}
					os.WriteFile(dir+"/in", nil, 0o600)
					os.Remove(dir + "/log")
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					// the logger is a program so that failed redirections do not run it
					c := exec.CommandContext(ctx, "bash", "-c", s)
					c.Dir = dir
					c.Env = []string{"PATH=" + dir + "/stub", "LOG=" + dir + "/log"}
					c.Run()
					cancel()
					l, err := os.ReadFile(dir + "/log")
					if err != nil {
						continue
					}
					ran++
					got := strings.Split(strings.TrimSuffix(string(l), "\x00"), "\x00")
					want := p.Commands[0].Argv
					if strings.Join(got[1:], "\x00") != strings.Join(want[1:], "\x00") {
						bad++
						t.Errorf("%q bash=%q gate=%q", s, got, want)
					}
				}
			}
		}
	}
	t.Logf("forms=%d allowed=%d executed=%d bad=%d", n, al, ran, bad)
}
