package config_test

import (
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/config"
)

// TestDefaultUserQuotaOutOfRange: a number too large to be a quota is not taken for none.
func TestDefaultUserQuotaOutOfRange(t *testing.T) {
	for _, tc := range []struct {
		key, value string
		ok         bool
	}{
		{"RATCHET_DEFAULT_USER_MAX_CPUS", "0", true},
		{"RATCHET_DEFAULT_USER_MAX_CPUS", "8192", true},
		{"RATCHET_DEFAULT_USER_MAX_CPUS", "8193", false},
		{"RATCHET_DEFAULT_USER_MAX_CPUS", "1e400", false},
		{"RATCHET_DEFAULT_USER_MAX_CPUS", "NaN", false},
		{"RATCHET_DEFAULT_USER_MAX_MEMORY_MB", "0", true},
		{"RATCHET_DEFAULT_USER_MAX_MEMORY_MB", "67108864", true},
		{"RATCHET_DEFAULT_USER_MAX_MEMORY_MB", "67108865", false},
		{"RATCHET_DEFAULT_USER_MAX_MEMORY_MB", "99999999999999999999", false},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			t.Setenv(tc.key, tc.value)
			t.Setenv("RATCHET_AUTH_MODE", "fido")
			t.Setenv("RATCHET_LISTEN_ADDR", "127.0.0.1:8080")
			t.Setenv("RATCHET_DATA_DIR", t.TempDir())
			err := config.FromEnv().Validate()
			if (err == nil) != tc.ok || (err != nil && !strings.Contains(err.Error(), tc.key)) {
				t.Errorf("%v", err)
			}
		})
	}
}
