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

// TestUnreadableQuadletLabelRefused (#178): with the unit file missing or
// this instance's, destroy refuses, before running the uninstall, when it
// cannot read whether a fixed-name container is Quadlet's; so does reset
// when the unit is missing, and dev.sh, which would replace the container.
func TestUnreadableQuadletLabelRefused(t *testing.T) {
	for _, fail := range []string{"STUB_INSPECT_FAIL=container ratchet", "STUB_INSPECT_FAIL=container ratchet-phonon"} {
		for _, tc := range []struct {
			action string
			unit   bool
		}{{"destroy", false}, {"destroy", true}, {"reset", false}} {
			name := tc.action + " without unit"
			if tc.unit {
				name = tc.action + " with unit"
			}
			t.Run(name+" "+fail, func(t *testing.T) {
				data := instance(t, "inst-a", nil)
				home := t.TempDir()
				if tc.unit {
					home = installUnit(t, "Volume="+data+":/data")
				}
				removed, _, out, err := deployRun(t, cleanRun{
					home: home, env: []string{fail}, labels: map[string]string{"ratchet-phonon": quadletLabels["ratchet-phonon"]},
					resources: []res{{"container", strings.TrimPrefix(fail, "STUB_INSPECT_FAIL=container "), ""}, {"container", "ratchet-pod-a-1", "inst-a"}},
				}, "RATCHET_RUNTIME=podman\nRATCHET_PODMAN_DATA_DIR="+data+"\n", tc.action)
				if err == nil || len(removed) != 0 || !strings.Contains(out, "cannot read the labels of container ratchet") || !strings.Contains(out, "refusing to "+tc.action) {
					t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
				}
			})
		}
		t.Run("dev.sh "+fail, func(t *testing.T) {
			removed, _, out, err := runCleanWith(t, cleanRun{
				script: "dev.sh", env: []string{fail}, tools: append([]string{"id"}, baseTools...), dataDir: t.TempDir(),
				resources: []res{{"container", "ratchet", ""}, {"container", "ratchet-phonon", ""}},
			})
			if err == nil || len(removed) != 0 || !strings.Contains(out, "dev.sh: cannot read the labels of container ratchet") {
				t.Errorf("not refused: %v, removed %v\n%s", err, removed, out)
			}
		})
	}
}
