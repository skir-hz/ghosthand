package config

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// maxSymlinks bounds how many links one path may lead through, like the Linux kernel limit.
const maxSymlinks = 40

// ResolvePath returns the absolute path with symlinks, junctions, short names, and drive-letter case
// resolved for the part that exists; missing trailing components are kept as given (Python
// Path.resolve()). It fails only for paths the OS cannot interpret or that contain a symlink loop.
func ResolvePath(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return resolveExisting(abs)
}

// CanonicalPath returns the comparison key of an existing path: fully resolved and, on Windows,
// lowercased. Unlike ResolvePath it fails when the path cannot be opened, so policy checks can deny.
func CanonicalPath(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", errors.New("path contains a NUL byte")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	final, err := finalPath(abs)
	if err != nil {
		return "", err
	}
	return normCase(final), nil
}

// CacheKeyPath is the case-normalized ResolvePath used to derive per-project storage scopes. It must
// stay identical to the Python baseline so both versions address the same directories.
func CacheKeyPath(p string) (string, error) {
	resolved, err := ResolvePath(p)
	if err != nil {
		return "", err
	}
	return normCase(resolved), nil
}

// ExpandUser replaces a leading "~" with the home directory and normalizes separators.
func ExpandUser(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~"+string(filepath.Separator)) {
		if home, err := os.UserHomeDir(); err == nil {
			p = home + p[1:]
		}
	}
	return filepath.FromSlash(p)
}

// FindProjectDir returns the nearest resolved directory at or above start that contains
// .ghosthand.env, else the resolved start itself. A lone .env never marks a project.
func FindProjectDir(start string) (string, error) {
	base, err := ResolvePath(start)
	if err != nil {
		return "", err
	}
	for dir := base; ; {
		if info, err := os.Stat(filepath.Join(dir, ProjectEnvFiles[0])); err == nil && info.Mode().IsRegular() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return base, nil
		}
		dir = parent
	}
}

// Fingerprint is a cheap comparable change marker for a config file; the zero value means "absent".
type Fingerprint struct {
	Present bool
	MTimeNS int64
	Size    int64
}

// FileFingerprint stats p. A missing file, or a non-regular one when regularOnly is set, is absent.
func FileFingerprint(p string, regularOnly bool) (Fingerprint, error) {
	info, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return Fingerprint{}, nil
	}
	if err != nil {
		return Fingerprint{}, err
	}
	if regularOnly && !info.Mode().IsRegular() {
		return Fingerprint{}, nil
	}
	return Fingerprint{Present: true, MTimeNS: info.ModTime().UnixNano(), Size: info.Size()}, nil
}

// EnvFingerprint covers the files that configure one project: {env file, absent} for an explicit
// --env-file, otherwise {.ghosthand.env, .env}.
type EnvFingerprint [2]Fingerprint

// ConfigFingerprint fingerprints the project dotenv files, or only envFile when it is non-empty.
func ConfigFingerprint(projectDir, envFile string) (EnvFingerprint, error) {
	var out EnvFingerprint
	if envFile != "" {
		fp, err := FileFingerprint(envFile, true)
		out[0] = fp
		return out, err
	}
	for i, name := range ProjectEnvFiles {
		fp, err := FileFingerprint(filepath.Join(projectDir, name), true)
		if err != nil {
			return out, err
		}
		out[i] = fp
	}
	return out, nil
}

// NormalizePOSIX collapses repeated slashes and "." segments but keeps ".." (Python PurePosixPath).
func NormalizePOSIX(p string) string {
	prefix := ""
	if strings.HasPrefix(p, "/") {
		prefix = "/"
		// POSIX gives exactly two leading slashes an implementation-defined meaning.
		if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
			prefix = "//"
		}
	}
	var parts []string
	for part := range strings.SplitSeq(p, "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if joined := prefix + strings.Join(parts, "/"); joined != "" {
		return joined
	}
	return "."
}

func hasDotDot(p string) bool {
	for part := range strings.SplitSeq(p, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

const (
	relativePathHint = "Expected a relative POSIX path within REMOTE_PROJECT_ROOT without '..'"
	posixPathHint    = `Expected a POSIX path without '..', '\\', or NUL`
)

// CleanRemotePath validates a user-supplied remote path before cleaning it: empty paths, NUL, "\",
// and any ".." segment are rejected first, because cleaning would silently hide a traversal. With
// relativeOnly, absolute paths are rejected too.
func CleanRemotePath(raw string, relativeOnly bool) (string, error) {
	hint := posixPathHint
	if relativeOnly {
		hint = relativePathHint
	}
	if raw == "" || strings.ContainsAny(raw, "\x00\\") {
		return "", errs.New(errs.InvalidArgument, hint)
	}
	if hasDotDot(raw) || (relativeOnly && path.IsAbs(raw)) {
		return "", errs.New(errs.PathOutsideRoot, hint)
	}
	return path.Clean(raw), nil
}
