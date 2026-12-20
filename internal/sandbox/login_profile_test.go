package sandbox

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBootstrapSeedsLoginProfile checks that Stage B, the unprivileged
// bootstrap run at every container start, carries the login profile seed.
func TestBootstrapSeedsLoginProfile(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	if err := m.EnsurePodResources(context.Background(), testPod("profile")); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	var found bool
	for _, ex := range snapshotExecs(f) {
		if len(ex.Cmd) >= 3 && ex.Cmd[0] == "bash" && strings.Contains(ex.Cmd[2], "bootstrap.sh") {
			if ex.User != sandboxUserSpec {
				t.Errorf("Stage B user = %q, want %q", ex.User, sandboxUserSpec)
			}
			if !strings.Contains(ex.Cmd[2], loginProfileScript) {
				t.Errorf("Stage B script lacks the login profile seed: %s", ex.Cmd[2])
			}
			found = true
		}
	}
	if !found {
		t.Fatal("Stage B bootstrap exec not found")
	}
}

// runLoginProfileScript runs the seed with bash in home, as Stage B does.
func runLoginProfileScript(t *testing.T, bash, home string) {
	t.Helper()
	runLoginProfileScriptUmask(t, bash, home, "022")
}

// runLoginProfileScriptUmask is runLoginProfileScript under the given umask.
func runLoginProfileScriptUmask(t *testing.T, bash, home, umask string) {
	t.Helper()
	cmd := exec.Command(bash, "--noprofile", "--norc", "-c", "umask "+umask+"; "+loginProfileScript)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("login profile script: %v: %s", err, out)
	}
}

// loginShellRC runs a non-interactive login shell in home with a counting
// ~/.bashrc and returns "VAR COUNT" as it printed them.
func loginShellRC(t *testing.T, bash, home string) string {
	t.Helper()
	rc := "export RATCHET_RC_TEST=from-bashrc\nRATCHET_RC_COUNT=$((${RATCHET_RC_COUNT:-0}+1))\n"
	if err := os.WriteFile(filepath.Join(home, ".bashrc"), []byte(rc), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, "-l", "-c", `echo "$RATCHET_RC_TEST $RATCHET_RC_COUNT"`)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bash -l: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestLoginProfileScript runs the seed with the host's bash against throwaway
// homes: it creates a mode 0644 ~/.profile only when bash has no login file to
// read, never touches the user's files, is idempotent, makes a login shell
// read ~/.bashrc exactly once, and gives way to a later ~/.bash_profile.
func TestLoginProfileScript(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	want := strings.Join(loginProfileLines, "\n") + "\n"

	t.Run("fresh home gets a 0644 profile and login shells read bashrc once", func(t *testing.T) {
		home := t.TempDir()
		runLoginProfileScriptUmask(t, bash, home, "077")
		runLoginProfileScript(t, bash, home) // idempotent
		p := filepath.Join(home, ".profile")
		got, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read .profile: %v", err)
		}
		if string(got) != want {
			t.Fatalf(".profile = %q, want %q", got, want)
		}
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o644 {
			t.Fatalf(".profile mode = %v (err %v), want 0644", fi.Mode().Perm(), err)
		}
		for _, n := range []string{".bash_profile", ".bash_login"} {
			if _, err := os.Lstat(filepath.Join(home, n)); !os.IsNotExist(err) {
				t.Errorf("%s created (err %v)", n, err)
			}
		}
		// The host's /etc/profile runs first under bash -l; the count shows
		// ~/.bashrc was read exactly once all the same.
		if got := loginShellRC(t, bash, home); got != "from-bashrc 1" {
			t.Fatalf("bash -l output = %q, want %q", got, "from-bashrc 1")
		}
	})

	t.Run("a later bash_profile takes over", func(t *testing.T) {
		home := t.TempDir()
		runLoginProfileScript(t, bash, home)
		if err := os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("export RATCHET_RC_TEST=from-bash-profile\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := loginShellRC(t, bash, home); got != "from-bash-profile" {
			t.Fatalf("bash -l output = %q, want %q", got, "from-bash-profile")
		}
	})

	for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
		t.Run("existing "+name+" is left alone", func(t *testing.T) {
			home := t.TempDir()
			const user = "# the user's own\n"
			p := filepath.Join(home, name)
			if err := os.WriteFile(p, []byte(user), 0o600); err != nil {
				t.Fatal(err)
			}
			runLoginProfileScript(t, bash, home)
			if got, _ := os.ReadFile(p); string(got) != user {
				t.Errorf("%s = %q, want it untouched", name, got)
			}
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode changed: %v (err %v)", name, fi.Mode().Perm(), err)
			}
			if name != ".profile" {
				if _, err := os.Lstat(filepath.Join(home, ".profile")); !os.IsNotExist(err) {
					t.Errorf(".profile created beside %s (err %v)", name, err)
				}
			}
		})
	}

	t.Run("dangling bash_profile symlink is left alone", func(t *testing.T) {
		home := t.TempDir()
		if err := os.Symlink(filepath.Join(home, "missing"), filepath.Join(home, ".bash_profile")); err != nil {
			t.Fatal(err)
		}
		runLoginProfileScript(t, bash, home)
		if _, err := os.Lstat(filepath.Join(home, ".profile")); !os.IsNotExist(err) {
			t.Errorf(".profile created beside a .bash_profile symlink (err %v)", err)
		}
	})

	t.Run("unwritable home does not fail", func(t *testing.T) {
		home := t.TempDir()
		if err := os.Chmod(home, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(home, 0o755) })
		runLoginProfileScript(t, bash, home)
	})
}
