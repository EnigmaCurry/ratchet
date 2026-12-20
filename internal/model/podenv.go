package model

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// MaxPodEnvNameLen bounds a Pod Env variable name.
const MaxPodEnvNameLen = 256

var podEnvNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// reservedPodEnvKeys are the variables Ratchet sets in every Pod container
// itself (internal/sandbox's containerEnv) or that change how a program is
// loaded or which program runs. A Pod's own Env may not name them: Pod Env is
// owner-controlled and reaches every exec in the container, including the
// ones Ratchet runs as root while booting it. SSH_AUTH_SOCK is not reserved:
// a Pod or bot may point it at another agent.
var reservedPodEnvKeys = map[string]string{
	"PATH":                      "it chooses which programs run",
	"GCONV_PATH":                "it loads code into programs",
	"GLIBC_TUNABLES":            "it changes how programs are loaded",
	"HOME":                      "Ratchet sets it",
	"USER":                      "Ratchet sets it",
	"LOGNAME":                   "Ratchet sets it",
	"MISE_DATA_DIR":             "Ratchet sets it",
	"MISE_CONFIG_DIR":           "Ratchet sets it",
	"MISE_CACHE_DIR":            "Ratchet sets it",
	"MISE_TRUSTED_CONFIG_PATHS": "Ratchet sets it",
	"MISE_YES":                  "Ratchet sets it",
	"NPM_CONFIG_PREFIX":         "Ratchet sets it",
	"GOPATH":                    "Ratchet sets it",
	"CARGO_HOME":                "Ratchet sets it",
}

// PodEnvKeyProblem returns why name may not be a Pod Env variable, or "" when
// it may. It rejects names that are not POSIX names ([A-Za-z_][A-Za-z0-9_]*),
// any LD_ name (the dynamic loader's), the RATCHET_ prefix (Ratchet's own
// variables) and reservedPodEnvKeys.
func PodEnvKeyProblem(name string) string {
	if name == "" || len(name) > MaxPodEnvNameLen || !podEnvNameRe.MatchString(name) {
		return fmt.Sprintf("must match [A-Za-z_][A-Za-z0-9_]* (at most %d characters)", MaxPodEnvNameLen)
	}
	upper := strings.ToUpper(name)
	if strings.HasPrefix(upper, "LD_") {
		return "is reserved (LD_ variables load code into programs)"
	}
	if strings.HasPrefix(upper, "RATCHET_") {
		return "is reserved (RATCHET_ prefix)"
	}
	if why, ok := reservedPodEnvKeys[upper]; ok {
		return "is reserved (" + why + ")"
	}
	return ""
}

// ValidatePodEnv returns an error naming the first (sorted) variable of env
// that a Pod may not set, or whose value holds a NUL character.
func ValidatePodEnv(env map[string]string) error {
	for _, k := range sortedPodEnvKeys(env) {
		if p := PodEnvKeyProblem(k); p != "" {
			return fmt.Errorf("pod env name %q %s", k, p)
		}
		if strings.ContainsRune(env[k], 0) {
			return fmt.Errorf("pod env %s contains a NUL character", k)
		}
	}
	return nil
}

// SanitizePodEnv returns env without the variables ValidatePodEnv rejects, and
// the (sorted) names it dropped. It is for a Pod stored before those rules:
// env itself is never modified.
func SanitizePodEnv(env map[string]string) (map[string]string, []string) {
	var dropped []string
	for _, k := range sortedPodEnvKeys(env) {
		if PodEnvKeyProblem(k) != "" || strings.ContainsRune(env[k], 0) {
			dropped = append(dropped, k)
		}
	}
	if len(dropped) == 0 {
		return env, nil
	}
	clean := make(map[string]string, len(env)-len(dropped))
	bad := make(map[string]bool, len(dropped))
	for _, k := range dropped {
		bad[k] = true
	}
	for k, v := range env {
		if !bad[k] {
			clean[k] = v
		}
	}
	return clean, dropped
}

func sortedPodEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
