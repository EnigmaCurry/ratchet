package podman_test

import (
	"strings"
	"testing"
)

// quadletLabels marks the fixed-name containers as the production Quadlet
// stack's.
var quadletLabels = map[string]string{
	"ratchet":        "PODMAN_SYSTEMD_UNIT=ratchet.service\n",
	"ratchet-phonon": "PODMAN_SYSTEMD_UNIT=ratchet-phonon.service\n",
}

// TestCleanKeepsUnreadableFixedNames (#178): a production ratchet or
// ratchet-phonon container whose labels cannot be read is never taken for a
// dev one (which clean.sh removes by force): it is kept and named as left.
func TestCleanKeepsUnreadableFixedNames(t *testing.T) {
	for _, name := range []string{"ratchet", "ratchet-phonon"} {
		for _, arg := range []string{"--yes", "--keep-data"} {
			t.Run(name+" "+arg, func(t *testing.T) {
				removed, _, out, err := runCleanWith(t, cleanRun{
					resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
					labels:    quadletLabels,
					env:       []string{"STUB_INSPECT_FAIL=container " + name},
					tools:     baseTools, dataDir: instance(t, "inst-a", nil), args: []string{arg},
				})
				expectSet(t, "removed", removed, "container ratchet-pod-a-1")
				if err == nil || !strings.Contains(out, "  left container "+name+": could not tell whose it is") {
					t.Errorf("not reported: %v\n%s", err, out)
				}
			})
		}
	}
}
