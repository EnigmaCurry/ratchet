package store

import (
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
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

// TestScrubOfCompactDatabaseOnFullDisk is TestScrubOnFullDisk for a database without free
// pages, which grows when its secrets are sealed: the log can then only be emptied while the
// disk has room for that. The disk is a small one of its own, as a limit on each file cannot
// show what one file takes from the other. The files of the rewrite itself are elsewhere.
func TestScrubOfCompactDatabaseOnFullDisk(t *testing.T) {
	path := os.Getenv("RATCHET_TEST_SMALL_DISK")
	if path == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "-test.v", "-test.run=^TestScrubOfCompactDatabaseOnFullDisk$")
		cmd.Env = append(os.Environ(), "RATCHET_TEST_SMALL_DISK="+filepath.Join(t.TempDir(), "old.db"))
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNS,
			UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
		}
		out, err := cmd.CombinedOutput()
		switch {
		case len(out) == 0 && err != nil, strings.Contains(string(out), "--- SKIP"):
			t.Skipf("no disk of its own here: %v\n%s", err, out)
		case err != nil || !strings.Contains(string(out), "--- PASS"):
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}

	oldDatabase(t, path)
	s, _ := keyed(t, path)
	for _, q := range []string{`CREATE TABLE filler AS WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 4000) SELECT randomblob(2000) FROM n`, `VACUUM`} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(filepath.Dir(path), "disk")
	if err := os.Mkdir(disk, 0o700); err != nil {
		t.Fatal(err)
	}
	size := func(part int) string { return "size=" + strconv.Itoa(len(data)/2*part) }
	if err := syscall.Mount("none", disk, "tmpfs", 0, size(3)); err != nil {
		t.Skip(err)
	}
	defer syscall.Unmount(disk, syscall.MNT_DETACH)
	path = filepath.Join(disk, "r.db")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	free := func() int64 {
		var st syscall.Statfs_t
		if err := syscall.Statfs(disk, &st); err != nil {
			t.Fatal(err)
		}
		return int64(st.Bavail) * int64(st.Bsize)
	}
	before := free()

	for start := range 2 {
		s, _ := keyed(t, path)
		if _, _, err := s.SealStoredSecrets(t.Context()); err != nil {
			t.Fatal(err)
		}
		done, err := s.ScrubSealedSecrets(t.Context())
		t.Logf("start %d, no room: %v, %v; %d of %d bytes are free", start, done, err, free(), before)
		if done || err == nil || !strings.Contains(err.Error(), "rewrite the database") || strings.Contains(err.Error(), "PLAIN") {
			t.Errorf("start %d: scrubbed without room: %v, %v", start, done, err)
		}
		if free() < before*9/10 {
			t.Errorf("start %d: %d bytes are free, before it %d", start, free(), before)
		}
		checkOldRows(t, s)
		s.Close()
	}
	if err := syscall.Mount("none", disk, "tmpfs", syscall.MS_REMOUNT, size(6)); err != nil {
		t.Fatal(err)
	}
	s, _ = keyed(t, path)
	if done, err := s.ScrubSealedSecrets(t.Context()); !done || err != nil {
		t.Errorf("with room again: %v, %v", done, err)
	}
	checkOldRows(t, s)
	if n := plainIn(t, path); n != 0 {
		t.Errorf("%d plain secrets are left", n)
	}
	s.Close()
}
