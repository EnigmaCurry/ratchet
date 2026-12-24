package config_test

import (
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
	}
	memory := map[string]float64{
		"": 0, "0": 0, " 4 ": 4, "67108864": 67108864, "-1": 0, "-99999999999999999999": 0, "abc": 0, "4GB": 0,
		"67108865": -1, "100000000": -1, "9223372036854775807": -1, "99999999999999999999": -1,
	}
	for key, tc := range map[string]struct {
		values map[string]float64
		most   float64
		bound  string
		used   func(config.Config) float64
	}{
		"RATCHET_DEFAULT_USER_MAX_CPUS":      {cpus, model.MaxCPULimit, "8192 cores", func(c config.Config) float64 { return c.DefaultUserMaxCPUs }},
		"RATCHET_DEFAULT_USER_MAX_MEMORY_MB": {memory, model.MaxMemoryLimitMB, "67108864 MiB", func(c config.Config) float64 { return float64(c.DefaultUserMaxMemoryMB) }},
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
