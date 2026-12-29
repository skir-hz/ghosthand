//go:build !windows

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// finalPath resolves every symlink of an existing path.
func finalPath(p string) (string, error) {
	return filepath.EvalSymlinks(p)
}

// resolveExisting follows symlinks component by component and keeps missing components, so a
// dangling link still resolves to its target (filepath.EvalSymlinks would fail instead).
func resolveExisting(abs string) (string, error) {
	resolved := "/"
	pending := strings.Split(abs, "/")
	for links := 0; len(pending) > 0; {
		part := pending[0]
		pending = pending[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			resolved = filepath.Dir(resolved)
			continue
		}
		next := filepath.Join(resolved, part)
		target, err := os.Readlink(next)
		if err != nil { // Not a symlink, missing, or unreadable.
			resolved = next
			continue
		}
		if links++; links > maxSymlinks {
			return "", &os.PathError{Op: "resolve", Path: abs, Err: syscall.ELOOP}
		}
		if filepath.IsAbs(target) {
			resolved = "/"
		}
		pending = append(strings.Split(target, "/"), pending...)
	}
	return resolved, nil
}

func normCase(p string) string { return p }
