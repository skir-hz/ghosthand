package ops

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// remoteEntry is anything but a directory on the target.
type remoteEntry struct {
	kind    string // One of the entry types.
	size    int64
	hasSize bool
	sha256  string // Empty if the size already tells that the content differs.
}

// remoteTree is the content of the remote directory. All paths in it are relative.
type remoteTree struct {
	files map[string]remoteEntry
	dirs  map[string]bool
}

func newRemoteTree() *remoteTree {
	return &remoteTree{files: map[string]remoteEntry{}, dirs: map[string]bool{}}
}

func scriptBase64(name string) string {
	return base64.StdEncoding.EncodeToString([]byte(embedassets.MustScript(name)))
}

func buildSyncManifestCommand(target, cleanPath string) string {
	return helperCommand(cleanPath, "sync_manifest_bootstrap.sh", scriptBase64("sync_manifest.py"), target)
}

// syncManifestInput tells the target the sizes of the local files, so that it only reads those that could
// be equal.
func syncManifestInput(files map[string]*syncFile) (string, error) {
	sizes := make(map[string]int64, len(files))
	for name, file := range files {
		sizes[name] = file.size
	}
	return asciiJSON(sizes)
}

// probeRemoteTree lists the target directory with the digests of all files that could be unchanged. It asks
// a helper on the target, and goes through the directory itself if that does not work.
func (p *Project) probeRemoteTree(ctx context.Context, s backend.Session, target string, local *localTree) (*remoteTree, error) {
	input, err := syncManifestInput(local.files)
	if err != nil {
		return nil, err
	}
	command := buildSyncManifestCommand(target, s.Conn().EnvInfo().CleanPath)
	var done backend.CompletedProcess
	if p.settings.IsWSL() {
		done, err = s.Conn().Run(ctx, command, []byte(input))
	} else {
		done, err = runProcess(ctx, s.Conn(), command, []byte(input))
	}
	if mustAbort(ctx, err) {
		return nil, err
	}
	if err == nil && done.ExitStatus != nil && *done.ExitStatus == 0 {
		if tree := parseSyncManifest(done.Stdout); tree != nil {
			return tree, nil
		}
	}
	tree := newRemoteTree()
	if err := tree.scan(ctx, s.FS(), target, "", local); err != nil {
		return nil, err
	}
	return tree, nil
}

// runProcess is Connection.Run with an explicit process, whose channel is closed as soon as ctx is done.
func runProcess(ctx context.Context, conn backend.Connection, command string, stdin []byte) (backend.CompletedProcess, error) {
	proc, err := conn.CreateProcess(ctx, command)
	if err != nil {
		return backend.CompletedProcess{}, err
	}
	defer func() { _ = proc.Close() }() // Also ends the goroutines if ctx is done.
	go func() {
		_, _ = proc.Stdin().Write(stdin) // The command may end without reading it.
		_ = proc.Stdin().Close()
	}()
	stderr := collectStderr(proc.Stderr())
	return interruptible(ctx, func() (backend.CompletedProcess, error) {
		stdout, err := io.ReadAll(proc.Stdout())
		status, waitErr := proc.Wait()
		stderr.wait(settleTimeout)
		return backend.CompletedProcess{ExitStatus: status, Stdout: stdout}, errors.Join(waitErr, err)
	})
}

// parseSyncManifest returns nil unless the output is complete and all paths in it are safe to use.
func parseSyncManifest(output []byte) *remoteTree {
	var manifest struct {
		Files map[string]*struct {
			Type   *string
			Size   *int64
			SHA256 *string
		}
		Dirs []string
	}
	if json.Unmarshal(output, &manifest) != nil || manifest.Files == nil || manifest.Dirs == nil {
		return nil
	}
	tree := newRemoteTree()
	for name, meta := range manifest.Files {
		if !isSafeRelPath(name) || meta == nil || meta.Type == nil {
			return nil
		}
		entry := remoteEntry{kind: *meta.Type}
		if meta.Size != nil {
			entry.size, entry.hasSize = *meta.Size, true
		}
		if meta.SHA256 != nil {
			entry.sha256 = strings.ToLower(*meta.SHA256)
		}
		tree.files[name] = entry
	}
	for _, name := range manifest.Dirs {
		if !isSafeRelPath(name) {
			return nil
		}
		tree.dirs[name] = true
	}
	return tree
}

// isSafeRelPath reports whether a path from the target stays below the directory it is joined to. Python
// reports names that are not valid UTF-8 as lone surrogates, which arrive as U+FFFD: such a path would name
// a different file, so it does not count as safe either.
func isSafeRelPath(name string) bool {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.ContainsRune(name, utf8.RuneError) {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func (t *remoteTree) scan(ctx context.Context, fs backend.FileSystem, dir, prefix string, local *localTree) error {
	entries, _, err := fs.ScanDir(ctx, []byte(dir), 0)
	if err != nil {
		return err
	}
	for _, found := range entries {
		full, rel := path.Join(dir, string(found.RawName)), path.Join(prefix, string(found.RawName))
		attrs := found.Attrs
		if attrs.Type == backend.Directory {
			t.dirs[rel] = true
			if err := t.scan(ctx, fs, full, rel, local); err != nil {
				return err
			}
			continue
		}
		entry := remoteEntry{kind: entryType(attrs.Type), size: attrs.Size, hasSize: attrs.HasSize}
		if want := local.files[rel]; attrs.Type == backend.Regular && want != nil && (!attrs.HasSize || attrs.Size == want.size) {
			if entry.sha256, err = hashFile(ctx, fs, full); err != nil {
				return err
			}
			entry.size, entry.hasSize = want.size, true // Equal digests imply equal sizes.
		}
		t.files[rel] = entry
	}
	return nil
}

// syncUpload is a plan with everything that is needed to carry it out.
type syncUpload struct {
	*syncPlan
	local        *localTree
	target       string // Canonical path of the remote directory.
	targetExists bool
	chown        *string
	mode         *int
	progress     *syncProgress
}

// overSFTP transfers directories and files. It returns the absolute paths of all that it has created or
// replaced.
func (u *syncUpload) overSFTP(ctx context.Context, fs backend.FileSystem, concurrency int) (changed []string, err error) {
	if !u.targetExists {
		if changed, err = createSyncTarget(ctx, fs, u.target); err != nil {
			return nil, err
		}
	}
	created, err := u.ensureDirs(ctx, fs, concurrency)
	if err != nil {
		return nil, err
	}
	changed = append(changed, created...)
	for _, group := range []struct {
		names []string
		isNew bool
	}{{u.created, true}, {u.updated, false}} {
		err := runBounded(ctx, concurrency, group.names, func(ctx context.Context, name string) error {
			return u.uploadFile(ctx, fs, name, group.isNew)
		})
		if err != nil {
			return nil, err
		}
		for _, name := range group.names {
			changed = append(changed, path.Join(u.target, name))
		}
	}
	return changed, nil
}

// createSyncTarget creates the missing directory target along with its missing parents.
func createSyncTarget(ctx context.Context, fs backend.FileSystem, target string) (created []string, err error) {
	var missing []string
	for dir := target; ; dir = path.Dir(dir) {
		attrs, err := fs.Lstat(ctx, dir)
		if errors.Is(err, backend.ErrNotFound) {
			if dir == "/" {
				return nil, errs.New(errs.PathNotFound, "Remote sync parent directory does not exist")
			}
			missing = append(missing, dir)
			continue
		}
		switch {
		case err != nil:
			return nil, err
		case attrs.Type == backend.Symlink && dir == target:
			return nil, invalidArgument(syncTargetIsSymlink)
		case attrs.Type != backend.Directory:
			return nil, errs.New(errs.NotADirectory, "Remote sync destination or parent is not a directory")
		}
		break
	}
	for _, dir := range slices.Backward(missing) {
		isNew, attrs, err := createRemoteDir(ctx, fs, dir)
		if err != nil {
			return nil, err
		}
		if isNew {
			created = append(created, dir)
		} else if attrs.Type != backend.Directory {
			return nil, errSyncTargetNotDir()
		}
	}
	return created, nil
}

// createRemoteDir creates a directory, or returns the attributes of what somebody else has created there in
// the meantime.
func createRemoteDir(ctx context.Context, fs backend.FileSystem, dir string) (isNew bool, existing backend.FileAttrs, err error) {
	err = fs.Mkdir(ctx, dir)
	if err == nil {
		return true, existing, nil
	}
	if isAny(err, backend.ErrExists, backend.ErrIO) {
		attrs, statErr := fs.Lstat(ctx, dir)
		if statErr == nil || mustAbort(ctx, statErr) {
			return false, attrs, statErr
		}
	}
	return false, existing, err
}

// ensureDirs creates the missing directories level by level. It also looks at those that should exist, as
// somebody may have replaced one with a symlink that leads somewhere else.
func (u *syncUpload) ensureDirs(ctx context.Context, fs backend.FileSystem, concurrency int) (created []string, err error) {
	for _, level := range byDepth(u.local.dirs) {
		isNew := make([]bool, len(level))
		indexes := make([]int, len(level))
		for i := range indexes {
			indexes[i] = i
		}
		err := runBounded(ctx, concurrency, indexes, func(ctx context.Context, i int) (err error) {
			dir := path.Join(u.target, level[i])
			attrs, err := fs.Lstat(ctx, dir)
			if errors.Is(err, backend.ErrNotFound) {
				isNew[i], attrs, err = createRemoteDir(ctx, fs, dir)
			}
			if err != nil || isNew[i] {
				return err
			}
			return checkSyncSegment(dir, attrs)
		})
		if err != nil {
			return nil, err
		}
		for i, dir := range level {
			if isNew[i] {
				created = append(created, path.Join(u.target, dir))
			}
		}
	}
	return created, nil
}

// byDepth groups relative directories by their depth, from the outermost to the innermost.
func byDepth(dirs map[string]bool) [][]string {
	var levels [][]string
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		depth := strings.Count(dir, "/")
		for len(levels) <= depth {
			levels = append(levels, nil)
		}
		levels[depth] = append(levels[depth], dir)
	}
	return levels
}

// checkSyncSegment refuses to go through anything but a real directory.
func checkSyncSegment(dir string, attrs backend.FileAttrs) error {
	switch attrs.Type {
	case backend.Directory:
		return nil
	case backend.Symlink:
		return invalidArgument("Remote path segment is a symlink, not a directory: " + dir)
	}
	return invalidArgument("Remote path segment is not a directory: " + dir)
}

func (u *syncUpload) uploadFile(ctx context.Context, fs backend.FileSystem, name string, isNew bool) error {
	entry := u.local.files[name]
	target := &writeTarget{path: path.Join(u.target, name)}
	if !isNew {
		attrs, err := fs.Lstat(ctx, target.path)
		switch {
		case errors.Is(err, backend.ErrNotFound): // Deleted since the directory was listed.
		case err != nil:
			return err
		case attrs.Type != backend.Regular:
			return invalidArgument("Existing remote destination must be a regular file: " + name)
		default:
			target.existing = &attrs
		}
	}
	mode := u.mode
	if mode == nil && target.existing == nil && entry.executable {
		executable := 0o755
		mode = &executable
	}
	source, err := entry.open()
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }() // Nothing was written that could get lost.
	// If another upload fails, this one stops at the next chunk. Abandoning a request instead could leave a
	// temporary file behind, or replace the target later on.
	uncanceled := context.WithoutCancel(ctx)
	_, err = replaceFile(uncanceled, fs, target, false, mode, func(file backend.File) error {
		if err := upload(uncanceled, countingFile{file, u.progress, name}, stoppableReader{ctx, source}, entry.size, nil); err != nil {
			return err
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	u.progress.fileDone(name)
	return nil
}

// stoppableReader fails once ctx is done.
type stoppableReader struct {
	ctx context.Context
	io.Reader
}

func (r stoppableReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// countingFile adds what is written to the progress of the sync.
type countingFile struct {
	backend.File
	progress *syncProgress
	name     string
}

func (f countingFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	f.progress.addBytes(n, f.name)
	return n, err
}

func (f countingFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.File.WriteAt(p, off)
	f.progress.addBytes(n, f.name)
	return n, err
}

// deleteFiles deletes files and symlinks below target. Before the first one, it checks that all directories
// on the way are real ones, so that nothing outside of target can be hit. Each level is only looked at once
// the one above is known to be real, as the check itself would follow a symlink there.
func deleteFiles(ctx context.Context, fs backend.FileSystem, target string, names []string, concurrency int) error {
	parents := map[string]bool{}
	for _, name := range names {
		addParents(parents, name)
	}
	for _, level := range byDepth(parents) {
		err := runBounded(ctx, concurrency, level, func(ctx context.Context, rel string) error {
			dir := path.Join(target, rel)
			attrs, err := fs.Lstat(ctx, dir)
			if errors.Is(err, backend.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return checkSyncSegment(dir, attrs)
		})
		if err != nil {
			return err
		}
	}
	return runBounded(ctx, concurrency, names, func(ctx context.Context, name string) error {
		err := fs.Remove(ctx, path.Join(target, name))
		if errors.Is(err, backend.ErrNotFound) {
			return nil
		}
		return err
	})
}

// pruneDirs deletes the directories that are empty, and returns them. One that has got new content since it
// was listed stays.
func (p *Project) pruneDirs(ctx context.Context, fs backend.FileSystem, target string, dirs []string) ([]string, error) {
	keep := []error{backend.ErrNotFound, backend.ErrNotEmpty, backend.ErrExists, backend.ErrUnsupported}
	if !p.settings.IsWSL() {
		keep = append(keep, backend.ErrIO) // SFTP v3 has no code for a directory that is not empty.
	}
	removed := []string{}
	for _, dir := range dirs {
		err := fs.Rmdir(ctx, path.Join(target, dir))
		switch {
		case err == nil:
			removed = append(removed, dir)
		case mustAbort(ctx, err) || !isAny(err, keep...):
			return nil, err
		}
	}
	return removed, nil
}

func buildSyncChownCommand(owner, cleanPath string) string {
	return helperCommand(cleanPath, "sync_chown_bootstrap.sh", scriptBase64("sync_chown.py"), owner)
}

func syncChownInput(paths []string) []byte { return []byte(strings.Join(paths, "\x00") + "\x00") }

// changeRemoteOwner changes the owner of paths, but never of what a symlink leads to.
func changeRemoteOwner(ctx context.Context, conn backend.Connection, owner string, paths []string) error {
	seen := map[string]bool{}
	paths = slices.DeleteFunc(paths, func(name string) bool {
		known := seen[name]
		seen[name] = true
		return known
	})
	done, err := conn.Run(ctx, buildSyncChownCommand(owner, conn.EnvInfo().CleanPath), syncChownInput(paths))
	if err != nil {
		return err
	}
	if done.ExitStatus != nil && *done.ExitStatus == 0 {
		return nil
	}
	reason := pytext.Strip(decodeLossy(done.Stderr))
	if reason == "" {
		reason = "unknown exit status"
		if done.ExitStatus != nil {
			reason = fmt.Sprintf("exit status %d", *done.ExitStatus)
		}
	}
	code := errs.IOError
	if lower := strings.ToLower(reason); strings.Contains(lower, "operation not permitted") || strings.Contains(lower, "permission denied") {
		code = errs.PermissionDenied
	}
	return errs.New(code, fmt.Sprintf("chown %s failed: %s", owner, reason))
}
