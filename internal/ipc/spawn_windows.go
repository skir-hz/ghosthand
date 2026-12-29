package ipc

import (
	"errors"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// startDetached leaves the caller's Job Object when permitted, so a daemon started from an agent
// shell runner survives that runner. DETACHED_PROCESS keeps the interactive desktop session, which
// the sudo approval window needs.
func startDetached(executable string, args []string, dir string, env []string) (*exec.Cmd, error) {
	const flags = windows.DETACHED_PROCESS | windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP
	start := func(flags uint32) (*exec.Cmd, error) {
		cmd := exec.Command(executable, args...) // Nil stdio is connected to NUL.
		cmd.Dir, cmd.Env = dir, env
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags}
		return cmd, cmd.Start()
	}
	cmd, err := start(flags | windows.CREATE_BREAKAWAY_FROM_JOB)
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return start(flags)
	}
	return cmd, err
}
