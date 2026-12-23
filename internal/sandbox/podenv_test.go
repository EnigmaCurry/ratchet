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
	shell := testPod("envshell")
	shell.Env = map[string]string{"PATH": "/workspace/bin", "BASH_ENV": "/workspace/b", "ENV": "/workspace/e"}
	if got := containerEnv(shell); !slices.Equal(got, containerEnv(testPod("x"))) {
		t.Errorf("container env has the Pod's PATH, BASH_ENV or ENV: %q", got)
	}
	if got := commandEnv(shell, nil); !containsEnv(got, "PATH=/workspace/bin") || !containsEnv(got, "BASH_ENV=/workspace/b") || !containsEnv(got, "ENV=/workspace/e") {
		t.Errorf("a command lost the Pod's PATH, BASH_ENV or ENV: %q", got)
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
	// The owner's HOME still overrides Ratchet's default in the container (the
	// last one wins), but its PATH, BASH_ENV and ENV are only for commands.
	last := func(key string) string {
		v := ""
		for _, e := range env {
			if k, val, _ := strings.Cut(e, "="); k == key {
				v = val
			}
		}
		return v
	}
	if "PATH="+last("PATH") != rootExecPath || last("HOME") != "/tmp" {
		t.Errorf("container PATH/HOME: %q", env)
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
		if kv == rootExecPath {
			kv = "PATH=" + model.PodPath() // the image has the bot's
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

// The approval gate judges with model.PodPathsFor, so a command gets exactly
// these values, also in a container that was made with other ones.
func TestCommandEnvIsWhatTheGateReckonsWith(t *testing.T) {
	for _, c := range []struct{ pod, bot map[string]string }{
		{nil, nil},
		{map[string]string{"PATH": "/a", "HOME": "/h", "LD_PRELOAD": "x"}, nil},
		{map[string]string{"PATH": "/a", "HOME": "/h"}, map[string]string{"PATH": "/b", "HOME": "/i", "X": "1"}},
	} {
		pod := testPod("cmdenv")
		pod.Env = c.pod
		got := map[string]string{}
		for _, e := range commandEnv(pod, c.bot) {
			k, v, _ := strings.Cut(e, "=")
			if _, twice := got[k]; twice || k == "LD_PRELOAD" {
				t.Errorf("%s is there twice or not allowed", k)
			}
			got[k] = v
		}
		want := model.PodPathsFor(c.pod, c.bot)
		if got["HOME"] != want.Home {
			t.Errorf("HOME = %q, the gate takes %q", got["HOME"], want.Home)
		}
		for name, v := range want.Vars {
			if got[name] != v {
				t.Errorf("%s = %q, the gate takes %q", name, got[name], v)
			}
		}
		for _, d := range strings.Split(got["PATH"], ":") {
			if !slices.Contains(want.Dirs, d) {
				t.Errorf("PATH has %q, which the gate does not know: %q", d, want.Dirs)
			}
		}
	}
}

func TestRunBashAndMonitorSetPathAndHome(t *testing.T) {
	m, f := newTestManager(t, "", nil)
	pod := testPod("cmdpath")
	pod.Env = map[string]string{"PATH": "/workspace/old"}
	if err := m.EnsurePodResources(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	pod.Env = nil // the owner removes it; the container stays
	if _, err := m.RunBash(context.Background(), model.BashRequest{Pod: pod, BotID: "b", Command: "true", Background: true}); err != nil {
		t.Fatal(err)
	}
	mon, err := m.StartMonitor(context.Background(), model.MonitorRequest{Pod: pod, BotID: "b", Command: "true", Description: "x"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.StopMonitor(context.Background(), pod, mon.MonitorID)
	found := 0
	for _, ex := range snapshotExecs(f) {
		if containsEnv(ex.Env, "RATCHET_CMD=true") {
			found++
			if !containsEnv(ex.Env, "PATH="+model.PodPath()) || !containsEnv(ex.Env, "HOME="+model.PodHome) {
				t.Errorf("the command keeps the container's PATH or HOME: %q", ex.Env)
			}
		}
	}
	if found != 2 {
		t.Errorf("found %d commands, want 2", found)
	}
}
