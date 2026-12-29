package ipc

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrLocked means another process holds the lock.
var ErrLocked = errors.New("lock is held by another process")

// Lock is an exclusive advisory file lock released by Release or process exit.
type Lock struct{ file *os.File }

// TryLock takes the lock without blocking, creating the file and its directory when needed. It
// returns ErrLocked when another holder exists.
func TryLock(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return openLocked(path, os.O_RDWR|os.O_CREATE)
}

func openLocked(path string, flag int) (*Lock, error) {
	file, err := os.OpenFile(path, flag, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Lock{file}, nil
}

// Release unlocks explicitly before closing, because Windows may free a region lock of a closed
// handle only after a delay.
func (l *Lock) Release() error {
	return errors.Join(unlockFile(l.file), l.file.Close())
}

// DaemonRunning probes the daemon lock. A live daemon holds it for its whole lifetime, so a free lock
// proves that any daemon.json is stale.
func DaemonRunning() (bool, error) {
	dir, err := StateDir()
	if err != nil {
		return false, err
	}
	lock, err := openLocked(filepath.Join(dir, LockFile), os.O_RDWR)
	switch {
	case err == nil:
		return false, lock.Release()
	case errors.Is(err, ErrLocked):
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}
