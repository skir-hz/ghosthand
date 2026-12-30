package ops

import (
	"context"
	"errors"
	"path"
	"strings"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// parseReadPath validates a path before a connection is needed.
func parseReadPath(raw string, s *config.Settings) (string, error) {
	return config.CleanRemotePath(raw, s.EffectiveRestrictToRoot() && len(s.AllReadRoots()) == 0)
}

// resolveReadPath resolves symlinks of a parsed path and checks the result against the read policy.
func resolveReadPath(ctx context.Context, s backend.Session, parsed string, settings *config.Settings) (string, error) {
	return resolvePath(ctx, s, parsed, settings, settings.AllReadRoots(),
		"Path resolves outside REMOTE_PROJECT_ROOT and allowed roots")
}

// resolvePath returns the canonical form of a parsed path. A relative path must stay inside the project
// root. An absolute path must be inside one of roots, unless the settings do not restrict paths at all.
func resolvePath(ctx context.Context, s backend.Session, parsed string, settings *config.Settings, roots []string, outside string) (string, error) {
	resolved, _, err := resolveWithin(ctx, s, parsed, settings, roots, outside)
	return resolved, err
}

// resolveWithin is resolvePath that also returns the canonical roots an absolute path was checked against.
// There are none for a relative path, or without restrictions.
func resolveWithin(ctx context.Context, s backend.Session, parsed string, settings *config.Settings, roots []string, outside string) (string, []string, error) {
	resolved, err := s.FS().Realpath(ctx, absolutePath(s, parsed))
	if err != nil {
		return "", nil, err
	}
	if !path.IsAbs(parsed) {
		if !isCanonical(resolved) || !isWithin(resolved, s.Root()) {
			return "", nil, errs.New(errs.PathOutsideRoot, "Path resolves outside REMOTE_PROJECT_ROOT")
		}
		return resolved, nil, nil
	}
	if !isCanonical(resolved) {
		return "", nil, errs.New(errs.PathOutsideRoot, "Path resolved to an invalid target")
	}
	allowed, err := allowlist(ctx, s, settings, roots)
	if err != nil {
		return "", nil, err
	}
	if !allowed.contains(resolved) {
		return "", nil, errs.New(errs.PathOutsideRoot, outside)
	}
	return resolved, allowed.roots, nil
}

// absolutePath joins a parsed path to the project root unless it is absolute already.
func absolutePath(s backend.Session, parsed string) string {
	if path.IsAbs(parsed) {
		return parsed
	}
	return path.Join(s.Root(), parsed)
}

// scope is a set of canonical directories that a canonical path must be in. The zero value allows nothing.
type scope struct {
	unrestricted bool
	roots        []string
}

func (a scope) contains(p string) bool {
	if a.unrestricted {
		return true
	}
	for _, root := range a.roots {
		if isWithin(p, root) {
			return true
		}
	}
	return false
}

// allowlist returns the scope for absolute paths, with symlinks in the configured roots resolved.
func allowlist(ctx context.Context, s backend.Session, settings *config.Settings, roots []string) (scope, error) {
	if !settings.EffectiveRestrictToRoot() {
		return scope{unrestricted: true}, nil
	}
	var allowed scope
	for _, configured := range roots {
		root, err := s.FS().Realpath(ctx, configured)
		if errors.Is(err, backend.ErrNotFound) {
			continue // An optional directory that is absent must not disable the other roots.
		}
		if err != nil {
			return scope{}, err
		}
		if isCanonical(root) {
			allowed.roots = append(allowed.roots, root)
		}
	}
	return allowed, nil
}

// isCanonical checks a path that the server reported.
func isCanonical(p string) bool { return path.IsAbs(p) && path.Clean(p) == p }

func isWithin(p, root string) bool {
	return p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

// relativeTo returns p relative to root, which must contain it.
func relativeTo(p, root string) string {
	if p == root {
		return "."
	}
	return strings.TrimPrefix(p, strings.TrimSuffix(root, "/")+"/")
}
