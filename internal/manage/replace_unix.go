//go:build !windows

package manage

import (
	"os"
	"os/exec"
)

// replaceExecutable atomically moves temp to target. Running processes keep the old file.
func replaceExecutable(temp, target string) error { return os.Rename(temp, target) }

// removeExecutable deletes target. leftover is always empty here.
func removeExecutable(target string) (leftover string, err error) { return "", os.Remove(target) }

func hideWindow(*exec.Cmd) {}
