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
	// The owner's PATH and HOME still override Ratchet's defaults, as before
	// env names were validated: they come after them (the last one wins).
	last := func(key string) string {
		v := ""
		for _, e := range env {
			if k, val, _ := strings.Cut(e, "="); k == key {
				v = val
			}
		}
		return v
	}
	if last("PATH") != "/workspace/bin" || last("HOME") != "/tmp" {
		t.Errorf("the Pod's PATH/HOME do not override the defaults: %q", env)
	}
	if got := podEnv(pod); !slices.Equal(got, []string{"GOOD_VAR=ok", "HOME=/tmp", "PATH=/workspace/bin", "SSH_AUTH_SOCK=/tmp/agent"}) {
		t.Errorf("podEnv = %q", got)
	}
}

func TestPodEnvValidationRejectsReserved(t *testing.T) {
	for _, k := range []string{"PATH", "HOME", "USER", "LOGNAME", "GOPATH", "CARGO_HOME", "NPM_CONFIG_PREFIX", "MISE_DATA_DIR", "MISE_YES", "DRT_ENV_DIR"} {
		if err := model.ValidatePodEnv(map[string]string{k: "v"}); err != nil {
			t.Errorf("ValidatePodEnv refused %q: %v", k, err)
		}
	}
	for _, k := range []string{"LD_PRELOAD", "LD_AUDIT", "ld_preload", "GCONV_PATH", "GLIBC_TUNABLES", "RATCHET_X", "A-B", "1X", ""} {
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

func TestSandboxDefaultEnvAndDRTEnvDir(t *testing.T) {
	const wantDRT = "DRT_ENV_DIR=/workspace/home/.local/share/d.rymcg.tech/env"
	base := containerEnv(testPod("drt"))
	if !containsEnv(base, wantDRT) {
		t.Fatalf("containerEnv lacks %q: %v", wantDRT, base)
	}
	for _, kv := range base {
		if kv == sshAgentEnv {
			continue // set dynamically at container creation, not in the image
		}
		if !strings.Contains(EmbeddedSandboxDockerfile, kv) {
			t.Errorf("EmbeddedSandboxDockerfile missing containerEnv default %q", kv)
		}
	}
	if !strings.Contains(bootstrapSetupScript, " /workspace/home/.local/share/d.rymcg.tech/env ") {
		t.Errorf("bootstrapSetupScript does not pre-create default DRT_ENV_DIR: %s", bootstrapSetupScript)
	}

	pod := testPod("drt-custom")
	pod.Env = map[string]string{"DRT_ENV_DIR": "/workspace/custom-drt-env"}
	env := containerEnv(pod)
	defIdx, customIdx := -1, -1
	for i, e := range env {
		switch e {
		case wantDRT:
			defIdx = i
		case "DRT_ENV_DIR=/workspace/custom-drt-env":
			customIdx = i
		}
	}
	if defIdx < 0 || customIdx <= defIdx {
		t.Fatalf("expected Pod DRT_ENV_DIR override after default (def=%d, custom=%d): %v", defIdx, customIdx, env)
	}
}
