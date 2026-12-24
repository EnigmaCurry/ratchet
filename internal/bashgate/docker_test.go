package bashgate

import (
	"os"
	"strings"
	"testing"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// TestDockerForms: held against the help of docker 29.10.2 in the sandbox image.
func TestDockerForms(t *testing.T) {
	for _, cmd := range strings.Split(`docker secret list
docker secret list -q --filter name=a
docker images --tree
docker image ls --tree -a
docker image list --tree
docker history -H a
docker history -qH a
docker history -Hq --no-trunc a
docker image history -H a
docker service inspect --pretty a
docker node inspect --pretty self
docker config inspect --pretty a
docker service logs --no-task-ids -f a
docker checkpoint ls a
docker checkpoint list a
docker buildx ls
docker buildx ls --no-trunc --format json
docker buildx du --verbose
docker buildx version
docker -l debug ps
docker -D ps`, "\n") {
		if d := presetAction(cmd, ""); d.Action != ActionAllow {
			t.Errorf("%q asks: %s", cmd, d.Reason)
		}
	}
	for _, cmd := range strings.Split(`docker -c other ps
docker -cother ps
docker -c=other ps
docker --context other ps
docker --context=other ps
docker --context default ps
docker -D -c other ps
docker -Dc other ps
docker "-c" other ps
docker ps -c other
docker ps --context other
docker -H tcp://h ps
docker --host=tcp://h ps
docker context use other
docker ps -H tcp://h
docker images -H a
docker container ls -H a
docker history -HX a
docker ps --tree
docker logs --tree a
docker logs --no-task-ids a
docker inspect --pretty a
docker context inspect --pretty a
docker service ls --pretty
docker image inspect --tree a
docker secret remove a
docker secret rm a
docker config remove a
docker checkpoint ls --checkpoint-dir /a b
docker checkpoint rm a b
docker checkpoint create a b
docker buildx ls --builder a
docker buildx du --builder a
docker buildx --builder a ls
docker buildx inspect --bootstrap
docker buildx inspect
docker buildx rm a
docker buildx prune
docker buildx use a
docker buildx bake
docker buildx imagetools inspect a
docker buildx history ls
docker compose ls
docker compose ps
docker compose config
docker compose version
docker compose -f a ps
podman --context a ps
podman -c a ps
podman images --tree
podman history -H a
podman secret list
podman volume remove a
DOCKER_CONTEXT=other docker ps
DOCKER_HOST=tcp://h docker ps
export DOCKER_CONTEXT=other; docker ps
export DOCKER_HOST=tcp://h; docker ps
env DOCKER_HOST=tcp://h docker ps`, "\n") {
		if d := presetAction(cmd, ""); d.Action != ActionAsk {
			t.Errorf("%q runs", cmd)
		}
	}
	// The daemon that the owner chose in the Env is the owner's choice: nothing asks more
	// and nothing asks less with it, and no script can choose another one.
	env := map[string]string{"DOCKER_HOST": "ssh://me@h", "DOCKER_CONTEXT": "prod"}
	for cmd, want := range map[string]Action{"docker ps": ActionAllow, "docker rm a": ActionAllow, "docker run a": ActionAsk, "docker -c other ps": ActionAsk, "DOCKER_CONTEXT=other docker ps": ActionAsk, "unset DOCKER_CONTEXT; docker ps": ActionAsk} {
		if pod, bot := judgeIn(t, cmd, "", env, nil).Action, judgeIn(t, cmd, "", nil, env).Action; pod != want || bot != want {
			t.Errorf("%q with an owner's DOCKER_HOST: %s and %s", cmd, pod, bot)
		}
	}
}

// TestDockerRemoveIsRm: remove and list are other names of rm and ls, so whatever rules
// there are, the one is never looser than the other.
func TestDockerRemoveIsRm(t *testing.T) {
	decide := func(cmd string, human bool, rules ...model.BashApprovalRule) Action {
		return g15decide(cmd, human, rules).Action
	}
	for _, of := range []string{"container", "image", "network", "volume"} {
		for _, rest := range []string{" a", " -f a b", " --frob a", "", " $X", ` "$X"`, " -f a; ls"} {
			rm, remove := "docker "+of+" rm"+rest, "docker "+of+" remove"+rest
			if a, b := decide(rm, true), decide(remove, true); a != b {
				t.Errorf("%q: %s, %q: %s", rm, a, remove, b)
			}
			if a := decide(remove, false); a != ActionAsk {
				t.Errorf("%q runs without a person", remove)
			}
			for _, rule := range []string{"docker " + of + " rm*", "docker " + of + " rm *", "docker * rm *", "docker " + of + " rm -f *", "docker*rm*"} {
				ask := model.BashApprovalRule{Action: "ask", Pattern: rule}
				if decide(rm, true, ask) == ActionAsk && decide(remove, true, ask) != ActionAsk {
					t.Errorf("ask %q: %q asks and %q runs", rule, rm, remove)
				}
				allow := model.BashApprovalRule{Action: "allow", Pattern: rule}
				if decide(rm, false, allow) == ActionAsk && decide(remove, false, allow) != ActionAsk {
					t.Errorf("allow %q: %q asks and %q runs", rule, rm, remove)
				}
			}
		}
		for _, cmd := range []string{"docker -D " + of + " remove a", "docker " + of + " remove -f a", "docker -l debug " + of + " remove a", "/usr/bin/docker " + of + " remove a", "docker '" + of + "' 'remove' a"} {
			if decide(cmd, true, model.BashApprovalRule{Action: "ask", Pattern: "docker " + of + " rm *"}) != ActionAsk {
				t.Errorf("%q gets past the rule for rm", cmd)
			}
		}
	}
	for _, of := range []string{"secret", "volume", "container", "checkpoint"} {
		if decide("docker "+of+" list a", true, model.BashApprovalRule{Action: "ask", Pattern: "docker " + of + " ls*"}) != ActionAsk {
			t.Errorf("docker %s list gets past the rule for ls", of)
		}
	}
}

// TestDockerAliases: an ask rule for one name of a command holds for its other names, as
// docker's help lists them, and an allow rule does not.
func TestDockerAliases(t *testing.T) {
	list, err := os.ReadFile("testdata/docker-aliases.txt")
	if err != nil {
		t.Fatal(err)
	}
	groups, count := 0, 0
	for _, line := range strings.Split(strings.TrimSpace(string(list)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		groups++
		names := strings.Split(line, ", ")
		for _, a := range names {
			for _, b := range names {
				ask, allow := model.BashApprovalRule{Action: "ask", Pattern: a + " *"}, model.BashApprovalRule{Action: "allow", Pattern: a + " *"}
				sub := strings.TrimPrefix(b, "docker ")
				for _, cmd := range []string{b + " x", b + " -f x", "docker -D " + sub + " x", "docker --log-level debug " + sub + " x", "docker -l debug " + sub + " x", "docker --context=a " + sub + " x", "podman " + sub + " x"} {
					count++
					rule := ask
					if strings.HasPrefix(cmd, "podman") {
						rule.Pattern = "podman" + strings.TrimPrefix(rule.Pattern, "docker")
					}
					exact := model.BashApprovalRule{Action: "allow", Pattern: cmd}
					if d := g15decide(cmd, true, []model.BashApprovalRule{rule, exact}); d.Action != ActionAsk || !strings.Contains(d.Reason, rule.Pattern) {
						t.Errorf("ask %q: %q: %s %s", rule.Pattern, cmd, d.Action, d.Reason)
					}
					if a != b && !strings.HasPrefix(cmd, a+" ") {
						if with, without := g15decide(cmd, false, []model.BashApprovalRule{allow}), g15decide(cmd, false, nil); with.Action != without.Action {
							t.Errorf("allow %q lets %q run", allow.Pattern, cmd)
						}
					}
				}
			}
		}
	}
	if groups < 50 {
		t.Errorf("only %d groups", groups)
	}
	t.Logf("%d groups, %d commands", groups, count)
	for cmd, rule := range map[string]string{
		`docker container "$X" a`: "docker rm *", `docker "$X" rm a`: "docker rmi *", "docker $X remove a": "docker container rm *", "docker image $X a": "docker rmi *", "/usr/bin/docker container remove a": "docker rm *",
		"docker container rm -f a": "docker rm -f *", "docker ps -a": "docker container ls*", "docker 'container' rm a": "docker rm *",
	} {
		if d := g15decide(cmd, true, []model.BashApprovalRule{{Action: "ask", Pattern: rule}, {Action: "allow", Pattern: "*"}}); d.Action != ActionAsk || !strings.Contains(d.Reason, rule) {
			t.Errorf("ask %q: %q: %s %s", rule, cmd, d.Action, d.Reason)
		}
	}
	// Another command is no alias, and a name of a container is not read as one.
	for cmd, rule := range map[string]string{"docker volume ls": "docker ps*", "docker container ls": "docker images*", "docker inspect rm": "docker rm*", "docker ps": "docker rm *", "docker logs ps": "docker container ls*", "docker logs a ps": "docker logs a container ls*"} {
		with, without := g15decide(cmd, true, []model.BashApprovalRule{{Action: "ask", Pattern: rule}}), g15decide(cmd, true, nil)
		if with.Action != without.Action {
			t.Errorf("ask %q: %q asks: %s", rule, cmd, with.Reason)
		}
	}
}
