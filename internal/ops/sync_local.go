package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// syncFile is a local file as the scan found it.
type syncFile struct {
	path       string // Local path.
	size       int64
	sha256     string
	executable bool
}

// localTree is the content of a local directory. All paths in it are relative and use slashes.
type localTree struct {
	files           map[string]*syncFile
	dirs            map[string]bool // Includes the parents of all files.
	skippedSymlinks int
}

// resolveSyncSource returns the local directory to sync with its own symlinks resolved.
func resolveSyncSource(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || !filepath.IsAbs(raw) {
		return "", invalidArgument("local_dir must be an absolute local path")
	}
	info, err := os.Stat(raw)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", errs.New(errs.PathNotFound, "Local source directory does not exist: "+raw)
	case err != nil:
		return "", explainLocalDirError(err, raw, "Cannot access local source directory")
	case !info.IsDir():
		return "", invalidArgument("Local source must be a directory: " + raw)
	}
	resolved, err := config.ResolvePath(raw)
	if err != nil {
		return "", explainLocalDirError(err, raw, "Cannot access local source directory")
	}
	return resolved, nil
}

func explainLocalDirError(err error, name, action string) error {
	if isLocalPermission(err) {
		return errs.New(errs.PermissionDenied, "Local directory access denied: "+name)
	}
	return errs.New(errs.IOError, fmt.Sprintf("%s %s: %v", action, name, err))
}

// scanLocalTree lists root without following links, and computes the digests of all files on all cores.
func scanLocalTree(ctx context.Context, root string, excludes []string) (*localTree, error) {
	tree := &localTree{files: map[string]*syncFile{}, dirs: map[string]bool{}}
	if err := tree.walk(ctx, root, "", excludes); err != nil {
		return nil, err
	}
	for name := range tree.files {
		addParents(tree.dirs, name)
	}
	err := runBounded(ctx, runtime.GOMAXPROCS(0), slices.Sorted(maps.Keys(tree.files)), func(ctx context.Context, name string) error {
		return tree.files[name].computeDigest(ctx)
	})
	if err != nil {
		return nil, err
	}
	return tree, nil
}

func (t *localTree) walk(ctx context.Context, dir, prefix string, excludes []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return explainLocalDirError(err, dir, "Cannot scan local directory")
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, name := path.Join(prefix, entry.Name()), filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // Deleted since the directory was read.
		}
		if err != nil {
			return explainLocalError(err, name, "Cannot stat local path "+name)
		}
		isDir := info.IsDir() && !isLocalLink(info)
		if syncMatchesExclude(rel, isDir, excludes) {
			continue
		}
		switch {
		case isLocalLink(info):
			t.skippedSymlinks++
			continue
		case !isDir && !info.Mode().IsRegular():
			continue
		case !utf8.ValidString(entry.Name()):
			// Results and the wire format are JSON, which would silently change such a name.
			return errs.New(errs.InvalidArgument, fmt.Sprintf("Local file name is not valid UTF-8: %q", name))
		}
		if !isDir {
			t.files[rel] = &syncFile{path: name, executable: isLocalExecutable(info)}
			continue
		}
		t.dirs[rel] = true
		if err := t.walk(ctx, name, rel, excludes); err != nil {
			return err
		}
	}
	return nil
}

// computeDigest also sets the size to what was read, as directory entries can be out of date on Windows.
func (f *syncFile) computeDigest(ctx context.Context) error {
	file, err := os.Open(f.path)
	if err != nil {
		return explainLocalError(err, f.path, "Cannot read local file "+f.path)
	}
	defer func() { _ = file.Close() }() // Nothing was written that could get lost.
	digest := sha256.New()
	buffer := make([]byte, fileChunkSize)
	for f.size = 0; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := file.Read(buffer)
		digest.Write(buffer[:n])
		f.size += int64(n)
		if err == io.EOF {
			f.sha256 = hex.EncodeToString(digest.Sum(nil))
			return nil
		}
		if err != nil {
			return explainLocalError(err, f.path, "Cannot read local file "+f.path)
		}
	}
}

// syncSource reads a local file that must still be what the scan has seen. It checks that before it
// returns the last bytes, so a changed file never arrives completely.
type syncSource struct {
	entry     *syncFile
	file      *os.File
	remaining int64
	digest    hash.Hash
}

func (f *syncFile) open() (*syncSource, error) {
	file, err := os.Open(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errs.New(errs.PathNotFound, "Local source file disappeared during sync: "+f.path)
	}
	if err != nil {
		return nil, explainLocalError(err, f.path, "Cannot open local file "+f.path)
	}
	source := &syncSource{entry: f, file: file, remaining: f.size, digest: sha256.New()}
	info, err := file.Stat()
	if err == nil && info.Size() != f.size {
		err = f.changed("size")
	} else if err != nil {
		err = errs.New(errs.IOError, fmt.Sprintf("Cannot stat local file %s: %v", f.path, err))
	}
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	return source, nil
}

func (f *syncFile) changed(what string) error {
	return errs.New(errs.IOError, fmt.Sprintf("Local file changed %s during sync: %s", what, f.path))
}

func (s *syncSource) Close() error { return s.file.Close() }

func (s *syncSource) Read(p []byte) (int, error) {
	if s.remaining == 0 && s.entry.size > 0 {
		return 0, io.EOF
	}
	p = p[:min(int64(len(p)), s.remaining)]
	n, err := io.ReadFull(s.file, p)
	switch {
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return 0, s.entry.changed("size")
	case err != nil:
		return 0, s.readError(err)
	}
	s.digest.Write(p)
	s.remaining -= int64(n)
	if s.remaining > 0 {
		return n, nil
	}
	extra, err := io.ReadFull(s.file, make([]byte, 1))
	switch {
	case extra > 0:
		return 0, s.entry.changed("size")
	case err != io.EOF:
		return 0, s.readError(err)
	case hex.EncodeToString(s.digest.Sum(nil)) != s.entry.sha256:
		return 0, s.entry.changed("content")
	case n == 0:
		return 0, io.EOF
	}
	return n, nil
}

func (s *syncSource) readError(err error) error {
	return errs.New(errs.IOError, fmt.Sprintf("Failed reading local file %s: %v", s.entry.path, err))
}

// runBounded calls work for all items, at most concurrency at a time. The first error cancels the other
// calls and is returned once all of them have ended.
func runBounded[T any](ctx context.Context, concurrency int, items []T, work func(context.Context, T) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var next atomic.Int64
	var group sync.WaitGroup
	for range min(concurrency, len(items)) {
		group.Go(func() {
			for ctx.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(items)) {
					return
				}
				if err := work(ctx, items[i]); err != nil {
					cancel(err)
				}
			}
		})
	}
	group.Wait()
	return context.Cause(ctx)
}

// addParents adds all directories above a relative path to dirs.
func addParents(dirs map[string]bool, name string) {
	for dir := path.Dir(name); dir != "." && !dirs[dir]; dir = path.Dir(dir) {
		dirs[dir] = true
	}
}
