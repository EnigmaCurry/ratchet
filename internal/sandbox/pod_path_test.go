package sandbox

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The approval gate protects model.PodPathDirs, so the PATH of a Pod has to be
// exactly that list, in the container's environment and in both image files.
func TestPodPathIsTheListTheGateProtects(t *testing.T) {
	env := containerEnv(model.Pod{})
	if !slices.Contains(env, "PATH="+strings.Join(model.PodPathDirs, ":")) {
		t.Errorf("PATH of the container differs from model.PodPathDirs: %q", env)
	}
	for name, value := range model.PodPathVars {
		if !slices.Contains(env, name+"="+value) {
			t.Errorf("%s=%s is not in the container's environment", name, value)
		}
	}
	for _, file := range []string{"sandbox.Dockerfile", "../../deploy/sandbox/Dockerfile"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "PATH="+model.PodPath()+"\n") {
			t.Errorf("%s sets another PATH", file)
		}
	}
}
