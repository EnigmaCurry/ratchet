package model

import (
	"slices"
	"strings"
	"testing"
)

func TestValidatePodEnv(t *testing.T) {
	ok := map[string]string{"GOOD": "1", "_x9": "", "SSH_AUTH_SOCK": "/tmp/a", "MISE_EXPERIMENTAL": "1", "LDX": "fine",
		"PATH": "/w/bin:/usr/bin", "HOME": "/w", "USER": "u", "LOGNAME": "u", "MISE_DATA_DIR": "/w", "MISE_CONFIG_DIR": "/w",
		"MISE_CACHE_DIR": "/w", "MISE_TRUSTED_CONFIG_PATHS": "/w", "MISE_YES": "1", "NPM_CONFIG_PREFIX": "/w", "GOPATH": "/w", "CARGO_HOME": "/w", "DRT_ENV_DIR": "/w"}
	if err := ValidatePodEnv(ok); err != nil {
		t.Fatalf("valid env refused: %v", err)
	}
	if err := ValidatePodEnv(nil); err != nil {
		t.Fatalf("nil env refused: %v", err)
	}
	bad := []string{
		"LD_PRELOAD", "LD_LIBRARY_PATH", "LD_AUDIT", "LD_", "Ld_Preload",
		"GCONV_PATH", "gconv_path", "GLIBC_TUNABLES", "LD_TRACE_LOADED_OBJECTS",
		"RATCHET_CMD", "ratchet_x",
		"", "1ABC", "A-B", "A B", "A=B", "BASH_FUNC_x%%", strings.Repeat("A", MaxPodEnvNameLen+1),
	}
	for _, k := range bad {
		err := ValidatePodEnv(map[string]string{"GOOD": "1", k: "v"})
		if err == nil {
			t.Errorf("ValidatePodEnv accepted %q", k)
			continue
		}
		if !strings.Contains(err.Error(), "pod env name") {
			t.Errorf("unclear error for %q: %v", k, err)
		}
	}
	if err := ValidatePodEnv(map[string]string{"X": "a\x00b"}); err == nil {
		t.Error("ValidatePodEnv accepted a NUL in a value")
	}
}

func TestSanitizePodEnv(t *testing.T) {
	in := map[string]string{"GOOD": "1", "LD_PRELOAD": "/x.so", "GCONV_PATH": "/w", "a-b": "c", "NUL": "a\x00"}
	clean, dropped := SanitizePodEnv(in)
	if !slices.Equal(dropped, []string{"GCONV_PATH", "LD_PRELOAD", "NUL", "a-b"}) {
		t.Fatalf("dropped = %q", dropped)
	}
	if len(clean) != 1 || clean["GOOD"] != "1" {
		t.Fatalf("clean = %v", clean)
	}
	if len(in) != 5 {
		t.Fatal("SanitizePodEnv modified its input")
	}
	same, none := SanitizePodEnv(map[string]string{"A": "1"})
	if none != nil || same["A"] != "1" {
		t.Fatalf("valid env changed: %v %v", same, none)
	}
}
