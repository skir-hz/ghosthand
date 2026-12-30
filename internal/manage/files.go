// Package manage implements the self-management commands: init, skill, config open, install, uninstall,
// and update. Every location it writes to is a parameter or struct field, so tests never touch real
// per-user state.
package manage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
)

// isMissing reports that a path does not exist, including one below a regular file.
func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// lstat returns nil without an error for a missing path.
func lstat(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if isMissing(err) {
		return nil, nil
	}
	return info, err
}

// IsLink reports whether info, the result of os.Lstat for path or nil, is a symlink or a Windows junction, which os.Lstat reports
// as an irregular file.
func IsLink(path string, info fs.FileInfo) bool {
	switch {
	case info == nil:
		return false
	case info.Mode()&fs.ModeSymlink != 0:
		return true
	case info.Mode()&fs.ModeIrregular != 0:
		_, err := os.Readlink(path)
		return err == nil
	}
	return false
}

// createSibling creates a temporary file next to path, so a rename to path never crosses file systems.
// Unlike os.CreateTemp, it applies perm (before umask) and keeps suffix, because Windows only runs files
// with a known extension.
func createSibling(path, suffix string, perm fs.FileMode) (*os.File, error) {
	id := make([]byte, 6)
	_, _ = rand.Read(id) // Never fails.
	name := "." + filepath.Base(path) + "." + hex.EncodeToString(id) + suffix
	return os.OpenFile(filepath.Join(filepath.Dir(path), name), os.O_RDWR|os.O_CREATE|os.O_EXCL, perm)
}

// writeFileAtomic replaces path, which keeps its permissions if it exists.
func writeFileAtomic(path string, data []byte) error {
	temp, err := createSibling(path, ".tmp", 0o644)
	if err != nil {
		return err
	}
	_, err = temp.Write(data)
	if info, statErr := os.Stat(path); statErr == nil {
		err = errors.Join(err, os.Chmod(temp.Name(), info.Mode().Perm()))
	}
	if err = errors.Join(err, temp.Close()); err == nil {
		err = retryBusy(func() error { return os.Rename(temp.Name(), path) })
	}
	if err != nil {
		_ = os.Remove(temp.Name())
	}
	return err
}

// createFile writes a new file and fails with fs.ErrExist if path exists, even as a dangling link.
func createFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

// copyExecutable copies source to a new executable sibling of target and returns its path.
func copyExecutable(source io.Reader, target string) (string, error) {
	suffix := ".tmp"
	if runtime.GOOS == "windows" {
		suffix += ".exe"
	}
	temp, err := createSibling(target, suffix, 0o755)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(temp, source)
	if err == nil {
		err = temp.Chmod(0o755) // Independent of the umask, like a package manager.
	}
	if err == nil {
		err = temp.Sync()
	}
	if err = errors.Join(err, temp.Close()); err != nil {
		_ = os.Remove(temp.Name())
		return "", err
	}
	return temp.Name(), nil
}

// retryBusy repeats op for up to half a second on Windows, where virus scanners, readers, and processes
// that are just exiting block replacing and deleting files.
func retryBusy(op func() error) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 25
	}
	for {
		err := op()
		if attempts--; err == nil || isMissing(err) || attempts == 0 {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}
