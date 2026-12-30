package ops

import (
	"context"
	"errors"
	"path"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	outsideProject  = "Path resolves outside REMOTE_PROJECT_ROOT"
	outsideWritable = "Path resolves outside REMOTE_PROJECT_ROOT and SSH_WRITABLE_ROOTS"
	invalidTarget   = "Path resolved to an invalid target"
)

func errParentNotDir() error {
	return errs.New(errs.PathNotFound, "Parent path component is not a directory")
}

// parseWriteFile validates the path of a file to write before a connection is needed.
func parseWriteFile(raw string, s *config.Settings) (string, error) {
	parsed, err := parseWritePath(raw, s)
	if err != nil {
		return "", err
	}
	return parsed, requireFileName(parsed)
}

func requireFileName(parsed string) error {
	if parsed == "." || parsed == "/" {
		return invalidArgument("rel_path must name a file")
	}
	return nil
}

// writeTarget is the file that a write creates or replaces.
type writeTarget struct {
	path     string             // Its directory is canonical.
	existing *backend.FileAttrs // nil if there is no such file yet.
}

// findTarget checks the parsed path against the write policy and looks at what is there. Without
// createParents, a missing parent directory is backend.ErrNotFound.
func (p *Project) findTarget(ctx context.Context, s backend.Session, env *Envelope, parsed string, createParents, createOnly bool) (*writeTarget, error) {
	env.Path = absolutePath(s, parsed)
	parent, err := resolveWriteParent(ctx, s, parsed, p.settings, createParents)
	if err != nil {
		return nil, err
	}
	target := &writeTarget{path: path.Join(parent, path.Base(parsed))}
	env.Path = target.path
	attrs, err := s.FS().Lstat(ctx, target.path) // A symlink must not be followed out of the parent.
	if errors.Is(err, backend.ErrNotFound) {
		if !createParents {
			// OpenSSH resolves a path even if its last component is missing, so the parent may be too.
			_, err = s.FS().Stat(ctx, parent)
			return target, err
		}
		return target, nil
	}
	switch {
	case err != nil:
		return nil, err
	case createOnly:
		return nil, errTargetExists()
	case attrs.Type != backend.Regular:
		return nil, invalidArgument("Existing destination must be a regular file")
	}
	target.existing = &attrs
	return target, nil
}

// resolveWriteParent returns the canonical directory of the file to write. With createParents it creates
// what is missing, but only below a directory where writing is allowed.
func resolveWriteParent(ctx context.Context, s backend.Session, parsed string, settings *config.Settings, createParents bool) (string, error) {
	fs, dir := s.FS(), path.Dir(parsed)
	if !path.IsAbs(parsed) {
		project := scope{roots: []string{s.Root()}}
		if createParents {
			return ensureDir(ctx, fs, s.Root(), dir, project)
		}
		return resolveIn(ctx, fs, path.Join(s.Root(), dir), project, outsideProject)
	}
	allowed, err := allowlist(ctx, s, settings, settings.WritableRoots)
	if err != nil {
		return "", err
	}
	if !createParents {
		parent, err := resolveIn(ctx, fs, dir, allowed, outsideWritable)
		if isAny(err, backend.ErrNotFound, backend.ErrNotDir) && !allowed.unrestricted {
			// Nothing may be revealed about what exists outside of the writable roots.
			if _, _, anchorErr := findAnchor(ctx, fs, dir, allowed); anchorErr != nil {
				return "", anchorErr
			}
		}
		return parent, err
	}

	parent, err := resolveDir(ctx, fs, dir, allowed, outsideWritable)
	notDir := errors.Is(err, backend.ErrNotDir)
	if !notDir && !errors.Is(err, backend.ErrNotFound) {
		return parent, err
	}
	if allowed.unrestricted {
		if notDir {
			return "", errParentNotDir()
		}
		base, rel, err := findAncestor(ctx, fs, dir)
		if err != nil {
			return "", err
		}
		return makeDirs(ctx, fs, base, rel, allowed)
	}
	root, rel, err := findAnchor(ctx, fs, dir, allowed)
	if err != nil {
		return "", err
	}
	if notDir {
		return "", errParentNotDir()
	}
	return ensureDir(ctx, fs, root, rel, scope{roots: []string{root}})
}

// resolveIn returns the canonical form of dir, which must be inside the allowed directories.
func resolveIn(ctx context.Context, fs backend.FileSystem, dir string, allowed scope, outside string) (string, error) {
	resolved, err := fs.Realpath(ctx, dir)
	if err != nil {
		return "", err
	}
	if !isCanonical(resolved) && allowed.unrestricted {
		outside = invalidTarget
	}
	if !isCanonical(resolved) || !allowed.contains(resolved) {
		return "", errs.New(errs.PathOutsideRoot, outside)
	}
	return resolved, nil
}

// resolveDir is resolveIn for a path that must be an existing directory.
func resolveDir(ctx context.Context, fs backend.FileSystem, dir string, allowed scope, outside string) (string, error) {
	resolved, err := resolveIn(ctx, fs, dir, allowed, outside)
	if err != nil {
		return "", err
	}
	attrs, err := fs.Stat(ctx, resolved)
	if err != nil {
		return "", err
	}
	if attrs.Type != backend.Directory {
		return "", errParentNotDir()
	}
	return resolved, nil
}

// ensureDir resolves the directory rel below the canonical directory base, and creates it if necessary.
func ensureDir(ctx context.Context, fs backend.FileSystem, base, rel string, allowed scope) (string, error) {
	resolved, err := resolveDir(ctx, fs, path.Join(base, rel), allowed, outsideProject)
	if !errors.Is(err, backend.ErrNotFound) {
		return resolved, err
	}
	return makeDirs(ctx, fs, base, rel, allowed)
}

// makeDirs creates the missing directories of rel below the canonical directory base. It goes step by
// step, so that a symlink on the way cannot lead to a directory being created outside of allowed.
func makeDirs(ctx context.Context, fs backend.FileSystem, base, rel string, allowed scope) (string, error) {
	current := base
	for _, part := range pathParts(rel) {
		next := path.Join(current, part)
		attrs, err := fs.Lstat(ctx, next)
		switch {
		case errors.Is(err, backend.ErrNotFound):
			if err := makeDir(ctx, fs, next); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case attrs.Type == backend.Symlink:
			next, err = resolveDir(ctx, fs, next, allowed, "Path resolves outside allowed root")
			if errors.Is(err, backend.ErrNotFound) {
				err = errParentNotDir()
			}
			if err != nil {
				return "", err
			}
		case attrs.Type != backend.Directory:
			return "", errParentNotDir()
		}
		current = next
	}
	return resolveIn(ctx, fs, current, allowed, outsideProject)
}

// makeDir creates a directory, unless somebody else was faster.
func makeDir(ctx context.Context, fs backend.FileSystem, name string) error {
	err := fs.Mkdir(ctx, name)
	if errors.Is(err, backend.ErrExists) || errors.Is(err, backend.ErrIO) {
		attrs, statErr := fs.Lstat(ctx, name)
		if mustAbort(ctx, statErr) {
			return statErr
		}
		if statErr == nil && attrs.Type == backend.Directory {
			return nil
		}
	}
	return err
}

// findAncestor returns the canonical form of the closest existing directory above the missing directory
// dir, and what is missing.
func findAncestor(ctx context.Context, fs backend.FileSystem, dir string) (base, rel string, err error) {
	for ancestor := dir; ancestor != "/"; {
		ancestor = path.Dir(ancestor)
		base, err := resolveDir(ctx, fs, ancestor, scope{unrestricted: true}, "")
		if errors.Is(err, backend.ErrNotFound) {
			continue
		}
		if errors.Is(err, backend.ErrNotDir) {
			err = errParentNotDir()
		}
		return base, relativeTo(dir, ancestor), err
	}
	return "", "", errs.New(errs.PathNotFound, "Parent directory does not exist")
}

// findAnchor returns the innermost allowed root that the missing directory dir would be in, and the rest
// of its path. The closest ancestor of dir that can be resolved decides.
func findAnchor(ctx context.Context, fs backend.FileSystem, dir string, allowed scope) (root, rel string, err error) {
	outside := errs.New(errs.PathOutsideRoot, outsideWritable)
	for ancestor := dir; ancestor != "/"; {
		ancestor = path.Dir(ancestor)
		resolved, err := fs.Realpath(ctx, ancestor)
		if errors.Is(err, backend.ErrNotFound) || errors.Is(err, backend.ErrNotDir) {
			continue
		}
		if err != nil {
			return "", "", err
		}
		if !isCanonical(resolved) {
			return "", "", outside
		}
		for _, candidate := range allowed.roots {
			if isWithin(resolved, candidate) && len(candidate) > len(root) {
				root = candidate
			}
		}
		if root == "" {
			return "", "", outside
		}
		attrs, err := fs.Stat(ctx, resolved)
		if err != nil && !errors.Is(err, backend.ErrNotFound) {
			return "", "", err
		}
		if err == nil && attrs.Type != backend.Directory {
			return "", "", errParentNotDir()
		}
		return root, path.Join(relativeTo(resolved, root), relativeTo(dir, ancestor)), nil
	}
	return "", "", outside
}
