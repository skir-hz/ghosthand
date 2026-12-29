package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// finalPath resolves an existing path through its handle, which covers 8.3 short names, junctions,
// symlinks, and on-disk letter case.
func finalPath(p string) (string, error) {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	// Zero access rights suffice to query the name; backup semantics are required for directories.
	handle, err := windows.CreateFile(name, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	buf := make([]uint16, windows.MAX_PATH)
	for {
		n, err := windows.GetFinalPathNameByHandle(handle, &buf[0], uint32(len(buf)), 0)
		if err != nil {
			return "", err
		}
		if int(n) < len(buf) {
			return stripExtendedPrefix(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n+1)
	}
}

func stripExtendedPrefix(p string) string {
	if rest, ok := strings.CutPrefix(p, `\\?\UNC\`); ok {
		return `\\` + rest
	}
	return strings.TrimPrefix(p, `\\?\`)
}

// resolveExisting applies finalPath to the longest prefix that can be opened.
func resolveExisting(abs string) (string, error) {
	tail := ""
	for current, links := abs, 0; ; {
		final, err := finalPath(current)
		if err == nil {
			return filepath.Join(final, tail), nil
		}
		if errors.Is(err, windows.ERROR_CANT_RESOLVE_FILENAME) { // Symlink loop.
			return "", err
		}
		// A dangling link still resolves to its missing target, which may lead through more links.
		if target, linkErr := os.Readlink(current); linkErr == nil {
			if links++; links > maxSymlinks {
				return "", &os.PathError{Op: "resolve", Path: abs, Err: windows.ERROR_CANT_RESOLVE_FILENAME}
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(current), target)
			}
			current, tail = filepath.Join(target, tail), ""
			continue
		}
		parent := filepath.Dir(current)
		if parent == current {
			return filepath.Join(current, tail), nil
		}
		tail = filepath.Join(filepath.Base(current), tail)
		current = parent
	}
}

const lcmapLowercase = 0x00000100

var procLCMapStringEx = windows.NewLazySystemDLL("kernel32.dll").NewProc("LCMapStringEx")

// normCase lowercases with the invariant-locale file system rules used by Python os.path.normcase;
// strings.ToLower differs for a few letters such as U+0130.
func normCase(p string) string {
	p = strings.ReplaceAll(p, "/", `\`)
	source, err := syscall.UTF16FromString(p)
	if err != nil || len(source) == 1 {
		return p
	}
	source = source[:len(source)-1]
	target := make([]uint16, len(source))
	locale := new(uint16) // LOCALE_NAME_INVARIANT is the empty string.
	n, _, _ := procLCMapStringEx.Call(uintptr(unsafe.Pointer(locale)), lcmapLowercase,
		uintptr(unsafe.Pointer(&source[0])), uintptr(len(source)),
		uintptr(unsafe.Pointer(&target[0])), uintptr(len(target)), 0, 0, 0)
	if n == 0 {
		return strings.ToLower(p)
	}
	return syscall.UTF16ToString(target[:n])
}
