package ops

import (
	"cmp"
	"context"
	"errors"
	"path"
	"slices"
	"strings"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	maxListEntries = 500
	// listScanMin is how many entries are read at least, so that a listing cut to fewer entries is still
	// sorted in a useful way: servers return them in no particular order.
	listScanMin = 2000
)

// Entry types in results.
const (
	entryFile      = "file"
	entryDirectory = "directory"
	entrySymlink   = "symlink"
	entryOther     = "other"
)

func entryType(t backend.FileType) string {
	switch t {
	case backend.Regular:
		return entryFile
	case backend.Directory:
		return entryDirectory
	case backend.Symlink:
		return entrySymlink
	}
	return entryOther
}

// optional returns nil for an attribute that the server did not report.
func optional[T any](value T, ok bool) *T {
	if !ok {
		return nil
	}
	return &value
}

// ListEntry is one directory entry. Its path is relative to the project root unless the request was not.
type ListEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	Size *int64 `json:"size"`
}

// ListResult lists a directory, subdirectories first.
type ListResult struct {
	Entries   []ListEntry `json:"entries"`
	Truncated bool        `json:"truncated"`
	// SkippedEntries counts names that cannot be used as a path, such as invalid UTF-8.
	SkippedEntries int `json:"skipped_entries"`
	*Envelope
}

// List lists the immediate entries of a directory.
func (p *Project) List(ctx context.Context, relPath string, maxEntries int) (result *ListResult, err error) {
	env := p.newEnvelope(relPath)
	defer p.explain(env, &err)
	parsed, err := parseReadPath(relPath, p.settings)
	if err != nil {
		return nil, err
	}
	if maxEntries < 1 || maxEntries > maxListEntries {
		return nil, invalidArgument("Expected 1 <= max_entries <= 500")
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		env.Path = absolutePath(s, parsed)
		resolved, err := resolveReadPath(ctx, s, parsed, p.settings)
		if err != nil {
			return err
		}
		env.Path = resolved
		scanCap := max(maxEntries, listScanMin)
		found, skipped, err := s.FS().ScanDir(ctx, []byte(resolved), scanCap)
		if err != nil {
			return explainScanError(ctx, s.FS(), resolved, err)
		}
		truncated := len(found) > maxEntries
		found = found[:min(len(found), scanCap)]
		parent := resolved
		if !path.IsAbs(parsed) {
			parent = relativeTo(resolved, s.Root())
		}
		entries := make([]ListEntry, 0, len(found))
		for _, entry := range found {
			entries = append(entries, ListEntry{
				Path: path.Join(parent, string(entry.RawName)), Type: entryType(entry.Attrs.Type),
				Size: optional(entry.Attrs.Size, entry.Attrs.HasSize),
			})
		}
		sortEntries(entries)
		result = &ListResult{
			Entries: entries[:min(len(entries), maxEntries)], Truncated: truncated, SkippedEntries: skipped, Envelope: env,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// explainScanError recognizes a path that is no directory. SFTP v3 servers only report a generic failure
// for that.
func explainScanError(ctx context.Context, fs backend.FileSystem, resolved string, err error) error {
	if !errors.Is(err, backend.ErrIO) {
		return err
	}
	attrs, statErr := fs.Stat(ctx, resolved)
	switch {
	case mustAbort(ctx, statErr):
		return statErr
	case statErr == nil && attrs.Type != backend.Directory:
		return errs.New(errs.NotADirectory, "Path is not a directory")
	}
	return err
}

func sortEntries(entries []ListEntry) {
	folded := make(map[string]string, len(entries))
	for _, entry := range entries {
		folded[entry.Path] = strings.ToLower(entry.Path)
	}
	rank := func(entry ListEntry) int {
		if entry.Type == entryDirectory {
			return 0
		}
		return 1
	}
	slices.SortFunc(entries, func(a, b ListEntry) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(folded[a.Path], folded[b.Path]), cmp.Compare(a.Path, b.Path))
	})
}
