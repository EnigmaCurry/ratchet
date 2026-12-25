package store

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestScrubOnFullDisk: a rewrite of the database that finds no room for its log gives back
// what the log took while the server runs on, and a later one finishes. A limit on the size
// of a file, in a process of its own, stands in for the disk.
func TestScrubOnFullDisk(t *testing.T) {
	path := os.Getenv("RATCHET_TEST_FULL_DISK")
	if path == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"seal.db", "forget.db"} {
			cmd := exec.Command(exe, "-test.v", "-test.run=^TestScrubOnFullDisk$")
			cmd.Env = append(os.Environ(), "RATCHET_TEST_FULL_DISK="+filepath.Join(t.TempDir(), name))
			if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
				t.Errorf("%s: %v\n%s", name, err, out)
			}
		}
		return
	}

	size := func(name string) int64 {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		return info.Size()
	}
	oldDatabase(t, path)
	s, _ := keyed(t, path)
	if _, err := s.db.Exec(`CREATE TABLE filler AS WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 4000) SELECT randomblob(2000) FROM n`); err != nil {
		t.Fatal(err)
	}
	check := func() { checkOldRows(t, s) }
	if filepath.Base(path) == "forget.db" { // nothing to seal, but something to remove
		forgetOldRows(t, s)
		check = func() {}
	}
	if _, _, err := s.SealStoredSecrets(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`VACUUM INTO ?`, path+".new"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Room for the new database, but not for the log with it, which is 0.6 % larger.
	signal.Ignore(syscall.SIGXFSZ)
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	full := limit
	full.Cur = uint64(size(path+".new") * 1003 / 1000)
	s, _ = keyed(t, path)
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &full); err != nil {
		t.Fatal(err)
	}
	done, err := s.ScrubSealedSecrets(t.Context())
	t.Logf("no room: %v, %v", done, err)
	if done || err == nil || !strings.Contains(err.Error(), "rewrite the database") {
		t.Errorf("scrubbed without room: %v, %v", done, err)
	}
	if n := size(path + "-wal"); n != 0 {
		t.Errorf("the log keeps %d bytes", n)
	}
	check()
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	if done, err := s.ScrubSealedSecrets(t.Context()); !done || err != nil {
		t.Errorf("with room again: %v, %v", done, err)
	}
	check()
	if n := plainIn(t, path); n != 0 {
		t.Errorf("%d plain secrets are left", n)
	}
}
