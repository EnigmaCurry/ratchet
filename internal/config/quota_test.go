package config_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
	"github.com/EnigmaCurry/ratchet/internal/model"
)

// setLimitEnv sets these variables, and unsets the other ones that hold a limit or quota.
func setLimitEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{"RATCHET_DEFAULT_USER_MAX", "RATCHET_POD_MAX", "RATCHET_POD_DEFAULT"} {
		for _, what := range []string{"_CPUS", "_MEMORY_MB"} {
			t.Setenv(key+what, env[key+what])
		}
	}
	t.Setenv("RATCHET_AUTH_MODE", "fido")
	t.Setenv("RATCHET_LISTEN_ADDR", "127.0.0.1:8080")
	t.Setenv("RATCHET_DATA_DIR", t.TempDir())
}

// TestLimitsOutOfRange: a number too large to be a limit or quota stops nothing. It is not
// taken for none, but bounded, and a warning says so.
func TestLimitsOutOfRange(t *testing.T) {
	cpus := map[string]float64{ // value to what is used of it
		"": 0, "0": 0, " 4 ": 4, "8192": 8192, "-1": 0, "-1e400": 0, "abc": 0, "4GB": 0, "NaN": 0,
		"8193": -1, "9999": -1, "1e400": -1, "Inf": -1,
		"1_000": 1000, "1e3": 1000, "2.5": 2.5, "10_000": -1, "1__0": 0, "1,000": 0, "0x10": 0,
	}
	memory := map[string]float64{
		"": 0, "0": 0, " 4 ": 4, "67108864": 67108864, "-1": 0, "-99999999999999999999": 0, "abc": 0, "4GB": 0,
		"67108865": -1, "100000000": -1, "9223372036854775807": -1, "99999999999999999999": -1, "1e400": -1, "Inf": -1,
		"1_000": 1000, "1e3": 1000, "1024.0": 1024, "2.5": 0, "100_000_000": -1, "1__0": 0, "1,000": 0, "0x10": 0, "NaN": 0,
	}
	for key, tc := range map[string]struct {
		values map[string]float64
		most   float64
		bound  string
		used   func(config.Config) float64
	}{
		"RATCHET_DEFAULT_USER_MAX_CPUS":      {cpus, model.MaxCPULimit, "8192 cores", func(c config.Config) float64 { return c.DefaultUserMaxCPUs }},
		"RATCHET_DEFAULT_USER_MAX_MEMORY_MB": {memory, model.MaxMemoryLimitMB, "67108864 MiB", func(c config.Config) float64 { return float64(c.DefaultUserMaxMemoryMB) }},
		"RATCHET_POD_MAX_CPUS":               {cpus, model.MaxCPULimit, "8192 cores", func(c config.Config) float64 { return c.MaxPodCPUs }},
		"RATCHET_POD_MAX_MEMORY_MB":          {memory, model.MaxMemoryLimitMB, "67108864 MiB", func(c config.Config) float64 { return float64(c.MaxPodMemoryMB) }},
		"RATCHET_POD_DEFAULT_CPUS":           {cpus, model.MaxCPULimit, "8192 cores", func(c config.Config) float64 { return c.DefaultPodCPUs }},
		"RATCHET_POD_DEFAULT_MEMORY_MB":      {memory, model.MaxMemoryLimitMB, "67108864 MiB", func(c config.Config) float64 { return float64(c.DefaultPodMemoryMB) }},
	} {
		for value, want := range tc.values {
			t.Run(key+"="+value, func(t *testing.T) {
				setLimitEnv(t, map[string]string{key: value})
				c := config.FromEnv()
				if err := c.Validate(); err != nil {
					t.Error(err)
				}
				warnings := strings.Join(c.LimitWarnings, "\n")
				if want < 0 {
					want = tc.most
					if len(c.LimitWarnings) != 1 || !strings.Contains(warnings, key+"="+value+" ") || !strings.Contains(warnings, tc.bound) {
						t.Errorf("warnings %q", warnings)
					}
				} else if warnings != "" {
					t.Errorf("warnings %q", warnings)
				}
				if got := tc.used(c); got != want {
					t.Errorf("uses %v, want %v", got, want)
				}
			})
		}
	}
}

// TestPodDefaultAboveTheMaximum: the settings of a new Pod start with the default, and are
// refused above the maximum.
func TestPodDefaultAboveTheMaximum(t *testing.T) {
	for _, tc := range []struct {
		maxCPUs, cpus, maxMemory, memory string
		wantCPUs                         float64
		wantMemory                       int64
		warnings                         []string
	}{
		{"2", "2", "1024", "1024", 2, 1024, nil},
		{"0", "4", "0", "2048", 4, 2048, nil},
		{"2", "0", "1024", "0", 0, 0, nil},
		{"2", "4", "1024", "2048", 2, 1024, []string{
			"RATCHET_POD_DEFAULT_CPUS=4 is out of range: using RATCHET_POD_MAX_CPUS, 2 cores (0 is no limit)",
			"RATCHET_POD_DEFAULT_MEMORY_MB=2048 is out of range: using RATCHET_POD_MAX_MEMORY_MB, 1024 MiB (0 is no limit)"}},
		{"2", "9999", "1024", "99999999999999999999", 2, 1024, []string{
			"RATCHET_POD_DEFAULT_CPUS=9999 is out of range: using RATCHET_POD_MAX_CPUS, 2 cores (0 is no limit)",
			"RATCHET_POD_DEFAULT_MEMORY_MB=99999999999999999999 is out of range: using RATCHET_POD_MAX_MEMORY_MB, 1024 MiB (0 is no limit)"}},
	} {
		setLimitEnv(t, map[string]string{"RATCHET_POD_MAX_CPUS": tc.maxCPUs, "RATCHET_POD_DEFAULT_CPUS": tc.cpus,
			"RATCHET_POD_MAX_MEMORY_MB": tc.maxMemory, "RATCHET_POD_DEFAULT_MEMORY_MB": tc.memory})
		c := config.FromEnv()
		if c.DefaultPodCPUs != tc.wantCPUs || c.DefaultPodMemoryMB != tc.wantMemory || !slices.Equal(c.LimitWarnings, tc.warnings) {
			t.Errorf("%+v: %v CPUs, %d MiB, warnings %q", tc, c.DefaultPodCPUs, c.DefaultPodMemoryMB, c.LimitWarnings)
		}
	}
}
