package sandbox

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// The approval gate protects model.PodPathDirs, so the PATH of a Pod has to be
// exactly that list, for each command of the bot's and in both image files. The
// container's own environment has the system's PATH (shellEnvKeys).
func TestPodPathIsTheListTheGateProtects(t *testing.T) {
	if env := containerEnv(model.Pod{}); !slices.Contains(env, rootExecPath) {
		t.Errorf("the container's PATH is not the system's: %q", env)
	}
	env := commandEnv(model.Pod{}, nil)
	if !slices.Contains(env, "PATH="+strings.Join(model.PodPathDirs, ":")) {
		t.Errorf("PATH of a command differs from model.PodPathDirs: %q", env)
	}
	for name, value := range model.PodPathVars {
		if !slices.Contains(env, name+"="+value) {
			t.Errorf("%s=%s is not in a command's environment", name, value)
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
