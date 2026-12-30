//go:build !windows

package ops

import "io/fs"

func isLocalLink(info fs.FileInfo) bool { return info.Mode()&fs.ModeSymlink != 0 }

func isLocalExecutable(info fs.FileInfo) bool { return info.Mode()&0o111 != 0 }
