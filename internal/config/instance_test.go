package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestValidInstanceID(t *testing.T) {
	for _, ok := range []string{"a", "0", "dev", "inst-a", "Prod_2.blue", strings.Repeat("x", 64), "0123456789abcdef0123456789abcdef"} {
		if !ValidInstanceID(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "-a", ".a", "_a", "a b", "a;rm", "a$b", "a/b", "a=b", "a\n", "é", strings.Repeat("x", 65), "a'b", "a\"b", "a*"} {
		if ValidInstanceID(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestEnsureInstanceIDExplicitWins(t *testing.T) {
	dir := t.TempDir()
	if id, err := EnsureInstanceID(dir, " dev-1 "); err != nil || id != "dev-1" {
		t.Fatalf("explicit: %q, %v", id, err)
	}
	if _, err := os.Stat(filepath.Join(dir, InstanceIDFile)); !os.IsNotExist(err) {
		t.Fatalf("explicit id wrote a file: %v", err)
	}
	if _, err := EnsureInstanceID(dir, "bad id"); err == nil {
		t.Fatal("malformed explicit id accepted")
	}
}

func TestEnsureInstanceIDGeneratesOncePrivately(t *testing.T) {
	dir := t.TempDir()
	id, err := EnsureInstanceID(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 32 || !ValidInstanceID(id) {
		t.Fatalf("generated id %q", id)
	}
	path := filepath.Join(dir, InstanceIDFile)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o, want 600", st.Mode().Perm())
	}
	again, err := EnsureInstanceID(dir, "")
	if err != nil || again != id {
		t.Fatalf("second call %q, %v; want %q", again, err, id)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("data dir holds %d entries, want only %s", len(entries), InstanceIDFile)
	}
}

func TestEnsureInstanceIDConcurrentAgree(t *testing.T) {
	dir := t.TempDir()
	const n = 32
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); ids[i], errs[i] = EnsureInstanceID(dir, "") }(i)
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("call %d: %q, %v; call 0: %q", i, ids[i], errs[i], ids[0])
		}
	}
}

func TestEnsureInstanceIDRefusesMalformedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, InstanceIDFile)
	if err := os.WriteFile(path, []byte("not ok; rm -rf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureInstanceID(dir, ""); err == nil {
		t.Fatal("malformed file accepted")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "not ok; rm -rf\n" {
		t.Fatalf("malformed file overwritten: %q", b)
	}
	// A hand-written valid id (no trailing newline) is read as is.
	if err := os.WriteFile(path, []byte("handmade"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, err := EnsureInstanceID(dir, ""); err != nil || id != "handmade" {
		t.Fatalf("handmade: %q, %v", id, err)
	}
}

// A crash between the exclusive create and the write leaves an empty file;
// it must not brick every later start.
func TestEnsureInstanceIDReplacesEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, InstanceIDFile)
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := EnsureInstanceID(dir, "")
	if err != nil || !ValidInstanceID(id) {
		t.Fatalf("empty file: %q, %v", id, err)
	}
	again, err := EnsureInstanceID(dir, "")
	if err != nil || again != id {
		t.Fatalf("second start: %q, %v (want %q)", again, err, id)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v, %v", fi, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("leftover files: %v", entries)
	}
}

func TestReadInstanceID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, InstanceIDFile)
	check := func(name, explicit, want string, fails bool) {
		t.Helper()
		if id, err := ReadInstanceID(dir, explicit); id != want || (err != nil) != fails {
			t.Errorf("%s: %q, %v", name, id, err)
		}
	}
	check("absent", " ", "", false)
	check("explicit", " mine ", "mine", false)
	check("malformed explicit", "a b", "", true)
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("it made files: %v", entries)
	}
	for _, tc := range []struct {
		content, want string
		fails         bool
	}{{"", "", false}, {"kept\n", "kept", false}, {"a b", "", true}} {
		if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		check(fmt.Sprintf("file %q", tc.content), "", tc.want, tc.fails)
		if data, _ := os.ReadFile(path); string(data) != tc.content {
			t.Errorf("file %q became %q", tc.content, data)
		}
	}
}

func TestValidateRejectsMalformedInstanceID(t *testing.T) {
	c := Config{InstanceID: "a b"}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "RATCHET_INSTANCE_ID") {
		t.Fatalf("Validate: %v", err)
	}
}

// Both the server and the other commands take RATCHET_INSTANCE_ID before the id that is kept,
// and only the server makes one.
func TestConfigInstanceID(t *testing.T) {
	for name, tc := range map[string]struct {
		explicit, file string // file "": none
		server, other  string // the id, "" for an error, "new" for a made one
	}{
		"given":           {"mine", "", "mine", "mine"},
		"given, one kept": {"mine", "kept", "mine", "mine"},
		"kept":            {"", "kept", "kept", "kept"},
		"none":            {"", "", "new", ""},
		"malformed":       {"a b", "kept", "", ""},
	} {
		for who, run := range map[string]struct {
			id   func(Config) (Config, error)
			want string
		}{"server": {Config.WithInstanceID, tc.server}, "other": {Config.WithExistingInstanceID, tc.other}} {
			dir := t.TempDir()
			path := filepath.Join(dir, InstanceIDFile)
			if tc.file != "" {
				if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			c, err := run.id(Config{DataDir: dir, InstanceID: tc.explicit, DBPath: "db"})
			data, _ := os.ReadFile(path)
			switch run.want {
			case "":
				if err == nil {
					t.Errorf("%s, %s: no error, id %q", name, who, c.InstanceID)
				}
			case "new":
				if err != nil || !ValidInstanceID(c.InstanceID) || strings.TrimSpace(string(data)) != c.InstanceID {
					t.Errorf("%s, %s: %q, %v, kept %q", name, who, c.InstanceID, err, data)
				}
				continue
			default:
				if err != nil || c.InstanceID != run.want || c.DBPath != "db" {
					t.Errorf("%s, %s: %q, %v, want %q", name, who, c.InstanceID, err, run.want)
				}
			}
			if string(data) != tc.file {
				t.Errorf("%s, %s: the file %q became %q", name, who, tc.file, data)
			}
		}
	}
}
