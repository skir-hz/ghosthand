//go:build !windows

package ops

import (
	"io/fs"
	"os"
	"syscall"
)

// openNoFollow makes opening a symlink fail.
const openNoFollow = syscall.O_NOFOLLOW

func chmodCacheDir(path string) error { return os.Chmod(path, 0o700) }

func ownedByUser(info fs.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid()
}
