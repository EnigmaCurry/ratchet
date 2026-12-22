//go:build linux

package mcpclient

import (
	"os/exec"
	"syscall"
)

func configureStdioSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
}
