package main

import (
	"os/exec"
	"strings"
	"testing"
)

// TestServeStartsWithLimitsOutOfRange: and says what it uses instead.
func TestServeStartsWithLimitsOutOfRange(t *testing.T) {
	p := startServe(t, false, func(cmd *exec.Cmd) {
		cmd.Env = append(cmd.Env, "RATCHET_DEFAULT_USER_MAX_CPUS=9999", "RATCHET_DEFAULT_USER_MAX_MEMORY_MB=100000000")
	})
	p.waitFor("the page", p.serves)
	for _, want := range []string{
		"[WARN] RATCHET_DEFAULT_USER_MAX_CPUS=9999 is out of range: using the most there can be, 8192 cores",
		"[WARN] RATCHET_DEFAULT_USER_MAX_MEMORY_MB=100000000 is out of range: using the most there can be, 67108864 MiB",
	} {
		if n := strings.Count(p.logs.String(), want); n != 1 {
			t.Errorf("%d times %q in the log:\n%s", n, want, p.logs)
		}
	}
}
