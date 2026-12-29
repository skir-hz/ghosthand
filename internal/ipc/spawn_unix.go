//go:build !windows

package ipc

import (
	"os/exec"
	"syscall"
)

// startDetached runs the daemon in its own session so terminal signals never reach it.
func startDetached(executable string, args []string, dir string, env []string) (*exec.Cmd, error) {
	cmd := exec.Command(executable, args...) // Nil stdio is connected to /dev/null.
	cmd.Dir, cmd.Env = dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd, cmd.Start()
}
