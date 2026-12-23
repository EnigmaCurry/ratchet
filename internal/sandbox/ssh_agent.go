package sandbox

import (
	"path/filepath"
	"strings"
)

// One long-lived ssh-agent per Pod container. Each bot shell call is its own
// exec, so an agent started with `eval $(ssh-agent)` in one call is gone in the
// next; instead every container gets an agent on a fixed socket, and
// SSH_AUTH_SOCK names it in the container environment (containerEnv) and in the
// execs that set their own environment (RunBash, ServePodTerminal). Keys added
// with ssh-add then last until the container goes away.
//
// The socket lives in the container's own /tmp, not on the persistent
// /workspace volume, so it can never outlive the container. Ratchet never
// restarts a stopped Pod container (ensureLocked reuses only a running one and
// otherwise creates a fresh one, which bootstrap() runs on), so the agent is
// started by Stage B; RunBash and ServePodTerminal start it again on demand,
// for an agent that died and for containers made before it existed.
const (
	podSSHAgentDir  = "/tmp/ratchet-ssh-agent"
	podSSHAgentSock = podSSHAgentDir + "/agent.sock"
)

// sshAgentScript starts the Pod's ssh-agent if its socket does not answer, as
// the sandbox user, in POSIX sh. It is idempotent and cheap when the agent is
// up (one ssh-add -l; exit 0 or 1 means an agent answered; under timeout 3
// where coreutils has it, so a stopped or wedged agent is replaced rather than
// hanging every shell call and terminal on it), refuses a symlinked
// or foreign directory, serializes concurrent starters with flock, kills a
// wedged agent of its own (same command line) and removes its stale socket
// before starting, finds every program on the fixed PATH (RunBash, monitors and
// terminals run it with the bot's), keeps the lock descriptor away from the agent,
// prints nothing, has no single quotes, sets no variables in the calling shell and always succeeds.
var sshAgentScript = `( ` + serverPathSh + `; export PATH; unset BASH_ENV ENV; d=` + podSSHAgentDir + ` s=` + podSSHAgentSock + `; ` +
	`[ -L "$d" ] || { mkdir -p -m 700 "$d" && [ -d "$d" ] && [ -O "$d" ] && chmod 700 "$d" && ` +
	`( flock -w 5 9 || true; t=; command -v timeout >/dev/null && t="timeout 3"; ` +
	`SSH_AUTH_SOCK="$s" $t ssh-add -l >/dev/null 2>&1; ` +
	`if [ $? -gt 1 ]; then for p in /proc/[0-9]*; do ` +
	`[ "$(tr \\0 \\040 < "$p/cmdline")" = "ssh-agent -a $s " ] && kill -KILL "${p#/proc/}"; done; ` +
	`rm -f "$s"; ssh-agent -a "$s" >/dev/null </dev/null 9>&-; fi ) 9>"$d/lock"; }; ` +
	`) >/dev/null 2>&1; true`

// sshAgentEnv is the environment entry that points ssh at the Pod's agent.
const sshAgentEnv = "SSH_AUTH_SOCK=" + podSSHAgentSock

// isPodSSHAgentCmd reports whether a process command line is exactly the Pod's
// own agent (`ssh-agent -a <podSSHAgentSock>`, as sshAgentScript starts it).
// It is plumbing like the init/idle anchors, so it never keeps a Pod awake or
// shows as user work; an ssh-agent started any other way is the user's.
func isPodSSHAgentCmd(cmd string) bool {
	f := strings.Fields(cmd)
	return len(f) == 3 && filepath.Base(f[0]) == "ssh-agent" && f[1] == "-a" && f[2] == podSSHAgentSock
}
