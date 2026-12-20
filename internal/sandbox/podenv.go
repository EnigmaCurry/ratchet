package sandbox

import (
	"log"
	"strconv"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// podEnv is a Pod's own Env as "K=V" entries (sorted), without the variables
// a Pod may not set (model.PodEnvKeyProblem). The API refuses them; a Pod
// stored before that rule has them dropped here.
func podEnv(pod model.Pod) []string {
	clean, _ := model.SanitizePodEnv(pod.Env)
	return sortedEnv(clean)
}

// logDroppedPodEnv logs the Pod Env variables podEnv drops, once per
// container creation.
func logDroppedPodEnv(pod model.Pod) {
	if _, dropped := model.SanitizePodEnv(pod.Env); len(dropped) > 0 {
		for i, k := range dropped {
			dropped[i] = strconv.Quote(k)
		}
		log.Printf("sandbox [WARN] pod %s: ignoring reserved or invalid env variable(s) %s; remove them from the Pod's environment",
			podKey(pod), strings.Join(dropped, ", "))
	}
}
