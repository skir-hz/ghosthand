package ops

import (
	"context"
	"errors"
	"path"
	"slices"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const syncTargetIsSymlink = "Remote sync destination must not be a symlink"

func errSyncTargetNotDir() error {
	return errs.New(errs.NotADirectory, "Remote sync destination is not a directory")
}

func errSyncParentNotDir() error {
	return errs.New(errs.NotADirectory, "Remote sync parent path component is not a directory")
}

// resolveSyncTarget checks the destination of a sync against the write policy without changing anything.
// It returns the canonical path and whether that exists. The last component must not be a symlink.
func resolveSyncTarget(ctx context.Context, s backend.Session, parsed string, settings *config.Settings) (target string, exists bool, err error) {
	fs := s.FS()
	if parsed == "." || parsed == "/" {
		resolved, _, err := resolveCWD(ctx, s, parsed, settings)
		if err != nil {
			return "", false, err
		}
		return existingSyncTarget(ctx, fs, resolved)
	}
	if !path.IsAbs(parsed) {
		return findSyncDir(ctx, fs, s.Root(), parsed)
	}
	allowed, err := allowlist(ctx, s, settings, settings.WritableRoots)
	if err != nil {
		return "", false, err
	}
	if allowed.unrestricted {
		return findUnrestrictedSyncDir(ctx, fs, parsed)
	}

	// A writable root itself is a valid target even if it is configured as a symlink. Any other symlink is
	// not, not even one that leads back to a writable root.
	configured := slices.ContainsFunc(settings.WritableRoots, func(root string) bool { return path.Clean(root) == parsed })
	if !configured {
		attrs, err := fs.Lstat(ctx, parsed)
		if err != nil && !isAny(err, backend.ErrNotFound, backend.ErrNotDir) {
			return "", false, err
		}
		if err == nil && attrs.Type == backend.Symlink {
			return "", false, invalidArgument(syncTargetIsSymlink)
		}
	}
	resolved, err := fs.Realpath(ctx, parsed)
	if err != nil && !isAny(err, backend.ErrNotFound, backend.ErrNotDir) {
		return "", false, err
	}
	if err == nil && slices.Contains(allowed.roots, resolved) {
		return existingSyncTarget(ctx, fs, resolved)
	}
	root, rel, err := findAnchor(ctx, fs, parsed, allowed)
	if err != nil {
		return "", false, err
	}
	return findSyncDir(ctx, fs, root, rel)
}

func existingSyncTarget(ctx context.Context, fs backend.FileSystem, resolved string) (string, bool, error) {
	attrs, err := fs.Stat(ctx, resolved)
	if err != nil {
		return "", false, err
	}
	if attrs.Type != backend.Directory {
		return "", false, errSyncTargetNotDir()
	}
	return resolved, true, nil
}

// findSyncDir looks for the directory rel below the canonical directory root. Symlinks on the way must stay
// below root.
func findSyncDir(ctx context.Context, fs backend.FileSystem, root, rel string) (target string, exists bool, err error) {
	current, parts := root, pathParts(rel)
	for i, part := range parts {
		last := i == len(parts)-1
		next := path.Join(current, part)
		attrs, err := fs.Lstat(ctx, next)
		switch {
		case errors.Is(err, backend.ErrNotFound):
			return path.Join(current, path.Join(parts[i:]...)), false, nil
		case err != nil:
			return "", false, err
		case attrs.Type == backend.Symlink && last:
			return "", false, invalidArgument(syncTargetIsSymlink)
		case attrs.Type == backend.Symlink:
			next, err = resolveIn(ctx, fs, next, scope{roots: []string{root}}, "Path resolves outside allowed root")
			if err == nil {
				attrs, err = fs.Stat(ctx, next)
			}
			if errors.Is(err, backend.ErrNotFound) || err == nil && attrs.Type != backend.Directory {
				err = errSyncParentNotDir()
			}
			if err != nil {
				return "", false, err
			}
		case attrs.Type != backend.Directory && last:
			return "", false, errSyncTargetNotDir()
		case attrs.Type != backend.Directory:
			return "", false, errSyncParentNotDir()
		}
		current = next
	}
	return current, true, nil
}

// findUnrestrictedSyncDir looks for an absolute path that may be anywhere.
func findUnrestrictedSyncDir(ctx context.Context, fs backend.FileSystem, parsed string) (target string, exists bool, err error) {
	for ancestor := path.Dir(parsed); ; ancestor = path.Dir(ancestor) {
		base, err := resolveIn(ctx, fs, ancestor, scope{unrestricted: true}, "")
		var attrs backend.FileAttrs
		if err == nil { // OpenSSH resolves a path even if its last component is missing.
			attrs, err = fs.Stat(ctx, base)
		}
		switch {
		case errors.Is(err, backend.ErrNotFound) && ancestor == "/":
			return "", false, errs.New(errs.PathNotFound, "Parent directory does not exist")
		case errors.Is(err, backend.ErrNotFound):
			continue
		case errors.Is(err, backend.ErrNotDir), err == nil && attrs.Type != backend.Directory:
			return "", false, errSyncParentNotDir()
		case err != nil:
			return "", false, err
		case ancestor == path.Dir(parsed):
			return findSyncDir(ctx, fs, base, path.Base(parsed))
		}
		return path.Join(base, relativeTo(parsed, ancestor)), false, nil
	}
}
