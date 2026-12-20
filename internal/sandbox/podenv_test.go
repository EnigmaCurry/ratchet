package sandbox

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

func TestPodEnvDropsReservedKeys(t *testing.T) {
	pod := testPod("envdrop")
	pod.Env = map[string]string{
		"LD_PRELOAD":      "/workspace/x.so",
		"LD_LIBRARY_PATH": "/workspace",
		"PATH":            "/workspace/bin",
		"GCONV_PATH":      "/workspace",
		"RATCHET_CMD":     "id",
		"HOME":            "/tmp",
		"bad-name":        "x",
		"GOOD_VAR":        "ok",
		"SSH_AUTH_SOCK":   "/tmp/agent",
	}
	env := containerEnv(pod)
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		switch k {
		case "LD_PRELOAD", "LD_LIBRARY_PATH", "GCONV_PATH", "RATCHET_CMD", "bad-name":
			t.Errorf("container env kept %q", e)
		}
	}
	if !containsEnv(env, "GOOD_VAR=ok") || !containsEnv(env, "SSH_AUTH_SOCK=/tmp/agent") {
		t.Errorf("container env lost a valid variable: %q", env)
	}
	if containsEnv(env, "PATH=/workspace/bin") || containsEnv(env, "HOME=/tmp") {
		t.Errorf("container env let the Pod override Ratchet's own: %q", env)
	}
	if got := podEnv(pod); !slices.Equal(got, []string{"GOOD_VAR=ok", "SSH_AUTH_SOCK=/tmp/agent"}) {
		t.Errorf("podEnv = %q", got)
	}
}

func TestPodEnvValidationRejectsReserved(t *testing.T) {
	for _, k := range []string{"LD_PRELOAD", "LD_AUDIT", "ld_preload", "GCONV_PATH", "PATH", "RATCHET_X", "HOME", "MISE_DATA_DIR", "A-B", "1X", ""} {
		if model.ValidatePodEnv(map[string]string{k: "v"}) == nil {
			t.Errorf("ValidatePodEnv accepted %q", k)
		}
	}
}

func TestStoredPodEnvDroppedAtBoot(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("legacyenv")
	// A Pod stored before env names were validated boots without the bad keys.
	pod.Env = map[string]string{"LD_PRELOAD": "/workspace/x.so", "GOOD_VAR": "ok"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatalf("EnsurePodResources: %v", err)
	}
	f.mu.Lock()
	c := f.containers["ratchet-pod-legacyenv"]
	f.mu.Unlock()
	if c == nil {
		t.Fatal("container not created")
	}
	if containsEnv(c.env, "LD_PRELOAD=/workspace/x.so") {
		t.Errorf("container env carries the Pod's LD_PRELOAD: %q", c.env)
	}
	if !containsEnv(c.env, "GOOD_VAR=ok") {
		t.Errorf("container env lost GOOD_VAR: %q", c.env)
	}
	for _, ex := range snapshotExecs(f) {
		if containsEnv(ex.Env, "LD_PRELOAD=/workspace/x.so") {
			t.Errorf("exec Env carries the Pod's LD_PRELOAD: %q", ex.Cmd)
		}
	}
}
