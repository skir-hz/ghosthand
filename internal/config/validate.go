package config

import (
	"regexp"
	"strings"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

var (
	// wslUserRE matches POSIX usernames (plus machine accounts ending in '$') passed to wsl.exe --user.
	wslUserRE     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}\$?\z`)
	windowsPathRE = regexp.MustCompile(`^(?:[A-Za-z]:[/\\]|\\\\)`)
)

// IsWindowsPath reports whether p starts with a drive ("C:\\", "C:/") or is a UNC path.
func IsWindowsPath(p string) bool { return windowsPathRE.MatchString(p) }

// ValidWSLUser reports whether name is safe to pass to wsl.exe --user.
func ValidWSLUser(name string) bool { return wslUserRE.MatchString(name) }

// ValidWSLDistro reports whether name is "*" (default distro) or a plain, nonempty distribution name. A
// leading "-" is rejected because wsl.exe would parse it as an option.
func ValidWSLDistro(name string) bool {
	if name == "*" {
		return true
	}
	if name == "" || strings.HasPrefix(name, "-") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return pytext.IsSpace(r) || r < 0x20 || r == 0x7f || strings.ContainsRune(`/\:*?"<>|`, r)
	})
}
