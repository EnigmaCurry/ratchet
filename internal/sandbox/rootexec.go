package sandbox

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
// flags they need. Use it for any new root exec; never set User to
// sandboxRootUserSpec by hand.
func rootShellExec(script string, args ...string) ExecConfig {
	cmd := []string{"/usr/bin/env", "-i", rootExecPath, "HOME=/root", "/bin/sh", "-c", script}
	if len(args) > 0 {
		// $0 for the script, then its arguments.
		cmd = append(cmd, "sh")
		cmd = append(cmd, args...)
	}
	return ExecConfig{
		User:       sandboxRootUserSpec,
		WorkingDir: "/",
		Env:        append([]string(nil), rootExecEnv...),
		Cmd:        cmd,
	}
}
