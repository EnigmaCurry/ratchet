package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// TestProcTopScriptReadsStatFields (backlog #127): procTopScript, run by a
// real bash over a fake /proc, takes threads, starttime, utime and stime
// from the right /proc/PID/stat fields (whatever the comm holds: spaces,
// parentheses, ") "), RSS from status' VmRSS in kB (whatever the page size),
// and parseProcTopOutput turns them into the process row.
func TestProcTopScriptReadsStatFields(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	root := t.TempDir()
	write := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 200 s of uptime: 20000 ticks.
	write("uptime", "200.00 350.00\n")
	// A real stat layout (from a running bash), with an awkward comm.
	// Fields: pid (comm) state ppid pgrp session tty_nr tpgid flags minflt
	// cminflt majflt cmajflt utime stime cutime cstime priority nice
	// num_threads itrealvalue starttime vsize rss rsslim ...
	write("4242/stat", "4242 (my (odd) ) proc) S 1 4242 4242 34816 4242 4194560 1210 7 0 0 250 50 3 4 20 0 3 0 12345 104857600 999 18446744073709551615 1 1 0 0 0 0 65536 3670020 1266777851 0 0 0 17 2 0 0 0 0 0\n")
	write("4242/status", "Name:\tmy (odd) ) proc\nUid:\t1000\t1000\t1000\t1000\nVmRSS:\t   10240 kB\nThreads:\t3\n")
	write("4242/cmdline", "my-proc\x00--flag\x00")
	// A kernel thread: no VmRSS, empty cmdline.
	write("7/stat", "7 (kworker/0:1-events) I 2 0 0 0 -1 69238880 0 0 0 0 0 12 0 0 20 0 1 0 5 0 0 18446744073709551615 0 0 0 0 0 0 0 2147483647 0 0 0 0 17 0 0 0 0 0 0\n")
	write("7/status", "Name:\tkworker/0:1-events\nUid:\t0\t0\t0\t0\n")
	write("7/cmdline", "")
	// Backlog #126 N2: a cmdline and a comm with tabs and line breaks that
	// would forge a PROC row and a process row if printed as they are.
	write("555/stat", "555 (forger) S 1 555 555 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 100 0 0 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0\n")
	write("555/status", "Uid:\t1000\nVmRSS:\t4 kB\n")
	write("555/cmdline", "a\tb\nPROC\tjob-x\t1\r\n1\t1\troot\tR\t1\t0\t0\t0\t0\t0\tfake\x00z\x00")
	write("556/stat", "556 (x\nPROC\tj\t1) S 1 556 556 0 -1 0 0 0 0 0 1 1 0 0 20 0 1 0 100 0 0 18446744073709551615 0 0 0 0 0 0 0 0 0 0 0 0 17 0 0 0 0 0 0\n")
	write("556/status", "Uid:\t1000\n")
	write("556/cmdline", "")

	cmd := exec.Command(bash, "-c", procTopScript)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RATCHET_TOP_PROC=" + root}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // which it can kill
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("procTopScript: %v\n%s", err, out)
	}
	procs, jobs := parseProcTopOutput(string(out), time.Now(), 1<<30, &podState{procSamples: map[string]procCPUSample{}})
	if len(procs) != 4 || len(jobs) != 0 {
		t.Fatalf("procs = %+v\nscript output:\n%s", procs, out)
	}
	byPID := map[int]int{}
	for i, p := range procs {
		byPID[p.PID] = i
	}
	p := procs[byPID[4242]]
	if p.PPID != 1 || p.State != "S" || p.Threads != 3 || p.RSSBytes != 10240*1024 || p.ElapsedSec != (20000-12345)/100 || p.CPUTimeSec != 3.0 || p.Command != "my-proc --flag" {
		t.Fatalf("pid 4242 = %+v\nscript output:\n%s", p, out)
	}
	if p.MemPercent < 0.97 || p.MemPercent > 0.98 {
		t.Fatalf("pid 4242 MEM%% = %v, want 10 MiB of 1 GiB", p.MemPercent)
	}
	k := procs[byPID[7]]
	if k.PPID != 2 || k.State != "I" || k.Threads != 1 || k.RSSBytes != 0 || k.ElapsedSec != (20000-5)/100 || k.Command != "[kworker/0:1-events]" {
		t.Fatalf("pid 7 = %+v\nscript output:\n%s", k, out)
	}
	if c := procs[byPID[555]].Command; c != "a b PROC job-x 1  1 1 root R 1 0 0 0 0 0 fake z" {
		t.Fatalf("pid 555 command = %q", c)
	}
	if c := procs[byPID[556]].Command; c != "[x PROC j 1]" {
		t.Fatalf("pid 556 command = %q", c)
	}
}
