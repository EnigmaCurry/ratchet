package sandbox

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
)

func TestRootShellExecShape(t *testing.T) {
	ec := rootShellExec("echo hi")
	if ec.User != sandboxRootUserSpec || ec.WorkingDir != "/" {
		t.Fatalf("user/workdir = %q/%q", ec.User, ec.WorkingDir)
	}
	want := []string{"/usr/bin/env", "-i", rootExecPath, "HOME=/root", "/bin/sh", "-c", "echo hi"}
	if !slices.Equal(ec.Cmd, want) {
		t.Fatalf("cmd = %q, want %q", ec.Cmd, want)
	}
	if rootExecPath != "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" {
		t.Fatalf("root PATH = %q", rootExecPath)
	}
	for _, e := range []string{rootExecPath, "LD_PRELOAD=", "LD_LIBRARY_PATH=", "LD_AUDIT=", "GCONV_PATH=", "GLIBC_TUNABLES=", "BASH_ENV=", "ENV=", "SHELLOPTS="} {
		if !containsEnv(ec.Env, e) {
			t.Errorf("root exec Env lacks %q: %q", e, ec.Env)
		}
	}
	// The Env is a copy: a caller appending to it cannot change the next one.
	ec.Env[0] = "PATH=/tmp"
	if rootShellExec("x").Env[0] != rootExecPath {
		t.Fatal("rootShellExec shares its Env slice")
	}
	args := rootShellExec(`echo "$1"`, "a b")
	if got := args.Cmd[len(args.Cmd)-2:]; !slices.Equal(got, []string{"sh", "a b"}) {
		t.Fatalf("args tail = %q", got)
	}
}

// assertRootExecsHardened fails unless every root exec the fake saw went
// through rootShellExec, with its Env unchanged.
func assertRootExecsHardened(t *testing.T, f *fakeDocker) int {
	t.Helper()
	n := 0
	for _, ex := range snapshotExecs(f) {
		if ex.User != sandboxRootUserSpec {
			continue
		}
		n++
		if rootExecScript(ex) == "" {
			t.Errorf("root exec not made by rootShellExec: %q", ex.Cmd)
		}
		if !slices.Equal(ex.Env, rootExecEnv) {
			t.Errorf("root exec Env = %q, want %q", ex.Env, rootExecEnv)
		}
		if ex.WorkingDir != "/" {
			t.Errorf("root exec WorkingDir = %q", ex.WorkingDir)
		}
	}
	return n
}

func TestRootExecsIgnorePodEnv(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("preload")
	// A Pod stored before env names were validated.
	pod.Env = map[string]string{"LD_PRELOAD": "/workspace/x.so", "GOOD_VAR": "ok"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-preload"]
	f.mu.Unlock()
	if c == nil {
		t.Fatal("container not created")
	}
	// Stage A and the firewall's nft load.
	if n := assertRootExecsHardened(t, f); n < 2 {
		t.Errorf("saw %d root execs, want Stage A and the nft load", n)
	}
}

func TestEncryptedMountRootExecHardened(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	m.SetKeyring(&fakeKeyring{deks: map[string][]byte{"pod-encpre": bytes.Repeat([]byte{0xcd}, 32)}})
	pod := testPod("encpre")
	pod.Encrypted = true
	pod.Env = map[string]string{"LD_PRELOAD": "/var/lib/ratchet-cipher/x.so"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	sawMount := false
	for _, ex := range snapshotExecs(f) {
		if strings.Contains(rootExecScript(ex), "gocryptfs -q") {
			sawMount = true
			if !ex.AttachStdin {
				t.Error("gocryptfs mount exec must attach stdin for the key")
			}
		}
	}
	if !sawMount {
		t.Fatal("gocryptfs mount did not run through rootShellExec")
	}
	assertRootExecsHardened(t, f)
}
