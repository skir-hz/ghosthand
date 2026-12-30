package manage

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// replaceExecutable moves temp to target. Windows does not let a running program be overwritten or
// deleted, but it can be renamed, so the old binary becomes target.old. That file is deleted at once if
// possible, or else by the next install, update, or uninstall.
func replaceExecutable(temp, target string) error {
	old := target + oldSuffix
	if err := moveAside(target, old); err != nil {
		return err
	}
	if err := retryBusy(func() error { return os.Rename(temp, target) }); err != nil {
		if undo := retryBusy(func() error { return os.Rename(old, target) }); undo != nil && !isMissing(undo) {
			return errors.Join(err, fmt.Errorf("the previous version could not be restored and is still at %s: %w", old, undo))
		}
		return err
	}
	_ = os.Remove(old)
	return nil
}

// moveAside renames target to old. A missing target is not an error.
func moveAside(target, old string) error {
	if err := os.Remove(old); err != nil && !isMissing(err) {
		return fmt.Errorf("a previous version is still running; close all ghosthand processes and retry: %w", err)
	}
	if err := retryBusy(func() error { return os.Rename(target, old) }); err != nil && !isMissing(err) {
		return err
	}
	return nil
}

// removeExecutable deletes target. If it is still running, it is only moved aside to leftover.
func removeExecutable(target string) (leftover string, err error) {
	// The running program can never delete itself, so do not wait for it.
	if self, err := os.Executable(); err != nil || !sameFile(self, target) {
		if retryBusy(func() error { return os.Remove(target) }) == nil {
			return "", nil
		}
	}
	old := target + oldSuffix
	if err := moveAside(target, old); err != nil {
		return "", err
	}
	if os.Remove(old) == nil {
		return "", nil
	}
	return old, nil
}

func sameFile(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}

// hideWindow keeps a console program from opening a window if this process has no console.
func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
