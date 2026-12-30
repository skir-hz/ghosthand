package ops

import (
	"io/fs"
	"syscall"
)

// isLocalLink recognizes symlinks, junctions, and all other reparse points.
func isLocalLink(info fs.FileInfo) bool {
	if info.Mode()&fs.ModeSymlink != 0 {
		return true
	}
	attributes, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && attributes.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// isLocalExecutable is false because Windows has no such permission.
func isLocalExecutable(fs.FileInfo) bool { return false }
