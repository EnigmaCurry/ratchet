package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

// rootExecPath is the only PATH of a command Ratchet runs as root.
const rootExecPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// rootExecEnv is the Env of every exec Ratchet runs as root. An exec inherits
// the container's environment (the image's ENV and the Pod's Env, both chosen
// by others) and its own Env only overrides it, so the variables that load
// code into a program or into a shell are emptied here, for the one program
// started under it: /usr/bin/env, which then clears everything (rootShellExec).
var rootExecEnv = []string{
	rootExecPath,
	"HOME=/root",
	"LD_PRELOAD=",
	"LD_LIBRARY_PATH=",
	"LD_AUDIT=",
	"LD_DEBUG=",
	"LD_DEBUG_OUTPUT=",
	"LD_PROFILE=",
	"LD_PROFILE_OUTPUT=",
	"GCONV_PATH=",
	"GLIBC_TUNABLES=",
	"MALLOC_TRACE=",
	"LOCPATH=",
	"NLSPATH=",
	"BASH_ENV=",
	"ENV=",
	"SHELLOPTS=",
	"BASHOPTS=",
	"PS4=",
}

// rootShellExec is the ExecConfig of every shell script Ratchet runs as root
// in a container: as 0:0 from /, with rootExecEnv, through
// `/usr/bin/env -i PATH=... HOME=/root /bin/sh -c script [args...]`, so the
// shell starts with an empty environment (no inherited LD_*, BASH_ENV,
// SHELLOPTS or exported functions) and a fixed PATH. Callers add the Attach*
// flags they need (AttachStdout at least) and must pass the exec's stdout to
// checkRootExec. Use it for any new root exec; never set User to
// sandboxRootUserSpec by hand.
//
// The script runs behind an EXIT trap that prints a per-call sentinel line
// when it exits 0 (so a script may `exit 0` early, but must not `exec` its
// last command or set an EXIT trap of its own). A variable an exec cannot
// empty, such as LD_TRACE_LOADED_OBJECTS in an image's ENV (glibc acts on its
// mere presence: the loader lists libraries and exits 0 without running the
// program), would otherwise make a skipped script look like a success.
func rootShellExec(script string, args ...string) ExecConfig {
	return cleanShellExec(sandboxRootUserSpec, "HOME=/root", rootExecEnv, script, args...)
}

// userShellExec is rootShellExec for a script Ratchet runs as the sandbox
// user but whose outcome it trusts (writeFileAtomic): the same empty
// environment, fixed PATH, working directory / and sentinel, with the
// sandbox user's HOME. Pass its stdout to checkRootExec.
func userShellExec(script string, args ...string) ExecConfig {
	return cleanShellExec(sandboxUserSpec, sandboxHomeEnv, userExecEnv, script, args...)
}

// sandboxHomeEnv is the sandbox user's HOME.
const sandboxHomeEnv = "HOME=/workspace/home"

// userExecEnv is rootExecEnv with the sandbox user's HOME.
var userExecEnv = func() []string {
	env := append([]string(nil), rootExecEnv...)
	for i, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			env[i] = sandboxHomeEnv
		}
	}
	return env
}()

// serverExecTimeout bounds a short server-side exec (a listing, a stat, a
// kill, a top scan) beyond the caller's own ctx, some of them under ps.mu.
// A variable so tests can shorten it.
var serverExecTimeout = 30 * time.Second

// workspaceOpTimeout bounds one workspace op's exec (runWorkspaceOp, under
// ps.mu) beyond the caller's ctx; large copies legitimately take a while.
var workspaceOpTimeout = 10 * time.Minute

// cleanUserExec makes ec run argv as the sandbox user through
// `/usr/bin/env -i PATH=<rootExecPath> HOME=/workspace/home [env...] argv...`
// (backlog #118): a server-side command (a listing, a workspace op, a top
// scan, a tmux stop...) whose argv[0] is a bare interpreter name (sh, bash,
// python3, tmux) found through the container's PATH, which starts with the
// bot's own ~/.local/bin, ran a planted program in its place, one that could
// hold the Pod's lock for the caller's whole ctx. Under env -i, argv[0]
// resolves through the fixed PATH only (the system directories), and no
// inherited variable (the Pod's Env, the image's ENV: LD_*, BASH_ENV, ENV,
// PYTHONSTARTUP, PYTHONPATH...) reaches it; env (a NAME=VALUE list, which
// may override HOME) is all the command gets besides PATH and HOME. ec.Env
// is userExecEnv, for /usr/bin/env itself. ec's other fields (Attach*, Tty)
// are kept; WorkingDir defaults to / (a bot-writable cwd is where python3
// and other tools look for modules and config).
//
// python3 also runs code from the bot-writable HOME and cwd before the
// server's script: ~/.local/lib/python3.X/site-packages/*.pth (the user
// site) and a module in sys.path[0] (the cwd for -c and -) shadowing the
// stdlib, e.g. /workspace/json.py. PYTHONNOUSERSITE=1 and PYTHONSAFEPATH=1
// (3.11+) turn both off for every python3 the command starts, including
// those inside sh scripts; direct python3 calls also pass -I, for older
// Pythons. Never use it for the bot's own commands (RunBash's command,
// terminals, services), which keep the user's env.
func cleanUserExec(ec ExecConfig, env []string, argv ...string) ExecConfig {
	cmd := append([]string{"/usr/bin/env", "-i", rootExecPath, sandboxHomeEnv, "PYTHONNOUSERSITE=1", "PYTHONSAFEPATH=1"}, env...)
	if ec.WorkingDir == "" {
		ec.WorkingDir = "/"
	}
	ec.User = sandboxUserSpec
	ec.Env = append([]string(nil), userExecEnv...)
	ec.Cmd = append(cmd, argv...)
	return ec
}

// serverPathSh is a shell assignment of the fixed PATH, for the parts of a
// script that run Ratchet's own commands next to the bot's.
const serverPathSh = rootExecPath

// botShellLauncher starts bash for a script ($1) that ends in a command of the
// bot's: the environment stays as given (the bot's PATH), but bash itself is
// found on the fixed PATH, not in a folder the bot can write. RunBash starts it
// detached and waits for the exit file, so a missing bash is reported there too.
const botShellLauncher = `b=$(` + serverPathSh + `; command -v bash) || {
  m="bash not found in the image's system folders"
  echo "$m" >&2
  if [ -n "${RATCHET_EXIT-}" ]; then echo "$m" > "$RATCHET_LOG"; echo 127 > "$RATCHET_EXIT"; fi
  exit 127
}
exec "$b" --noprofile --norc -c "$1" bash`

// botShellCmd is the exec command of a bash script that keeps the bot's env.
func botShellCmd(script string) []string {
	return []string{"/bin/sh", "-c", botShellLauncher, "sh", script}
}

// cleanShellExec builds rootShellExec and userShellExec execs.
func cleanShellExec(user, home string, execEnv []string, script string, args ...string) ExecConfig {
	sentinel := newRootSentinel()
	wrapped := `trap 'st=$?; if [ "$st" -eq 0 ]; then printf "%s\n" ` + sentinel + `; fi' EXIT` + "\n" + script
	cmd := []string{"/usr/bin/env", "-i", rootExecPath, home, "/bin/sh", "-c", wrapped}
	if len(args) > 0 {
		// $0 for the script, then its arguments.
		cmd = append(cmd, "sh")
		cmd = append(cmd, args...)
	}
	return ExecConfig{
		User:         user,
		WorkingDir:   "/",
		Env:          append([]string(nil), execEnv...),
		Cmd:          cmd,
		rootSentinel: sentinel,
	}
}

// rootSentinelPrefix starts every rootShellExec sentinel.
const rootSentinelPrefix = "ratchet-root-exec-ok-"

func newRootSentinel() string { return rootSentinelPrefix + randomHex(12) }

// randomHex returns n random bytes from crypto/rand as 2n hex digits.
func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("sandbox: crypto/rand: %v", err))
	}
	return hex.EncodeToString(b)
}

// checkRootExec returns an error unless stdout of the exec made by ec (a
// rootShellExec or userShellExec) holds its sentinel line, i.e. the script ran and exited 0.
// what names the step for the error.
func checkRootExec(ec ExecConfig, stdout []byte, what string) error {
	if ec.rootSentinel == "" {
		return fmt.Errorf("sandbox: %s: not a rootShellExec or userShellExec exec", what)
	}
	if hasSentinelLine(ec, stdout) {
		return nil
	}
	return fmt.Errorf("sandbox: %s did not complete: the shell exited 0 without running its script "+
		"(an image ENV such as LD_TRACE_LOADED_OBJECTS?): %s", what, strings.TrimSpace(lastBytes(stdout, 512)))
}

// lastBytes returns at most n trailing bytes of b as a string.
func lastBytes(b []byte, n int) string {
	if len(b) > n {
		b = b[len(b)-n:]
	}
	return string(b)
}

// hasSentinelLine reports whether stdout holds ec's sentinel as a line of its own.
func hasSentinelLine(ec ExecConfig, stdout []byte) bool {
	if ec.rootSentinel == "" {
		return false
	}
	for _, line := range strings.Split(string(stdout), "\n") {
		if strings.TrimRight(line, "\r") == ec.rootSentinel {
			return true
		}
	}
	return false
}

// probePath is the PATH of a probeShellExec shell.
const probePath = "PATH=/usr/bin:/bin"

// probeShellExec is the ExecConfig of a check whose answer Ratchet trusts
// (isEncryptedMounted): run as the sandbox user from /, with rootExecEnv and
// `/usr/bin/env -i PATH=/usr/bin:/bin /bin/sh -c 'test && printf TOKEN'`, so
// neither the Pod's Env (a PATH naming a planted sh) nor the image's ENV
// reaches it. The answer is yes only when probeSucceeded finds the per-call
// token on stdout, never from the exit code alone: a variable an exec cannot
// empty (LD_TRACE_LOADED_OBJECTS) makes the shell exit 0 without running.
// test must be a shell condition (a pipeline or list, no `exit`).
func probeShellExec(test string) ExecConfig {
	sentinel := newRootSentinel()
	return ExecConfig{
		User:         sandboxUserSpec,
		WorkingDir:   "/",
		Env:          append([]string(nil), rootExecEnv...),
		Cmd:          []string{"/usr/bin/env", "-i", probePath, "/bin/sh", "-c", "{ " + test + "; } && printf '%s\\n' " + sentinel},
		rootSentinel: sentinel,
	}
}

// probeSucceeded reports whether the probeShellExec ec ran and its test held.
func probeSucceeded(ec ExecConfig, stdout []byte) bool {
	return hasSentinelLine(ec, stdout)
}
