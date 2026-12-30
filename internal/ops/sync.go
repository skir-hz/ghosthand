package ops

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/events"
)

const (
	maxSyncConcurrency = 16
	// fileProgressInterval is how often finished files are reported at most.
	fileProgressInterval = time.Second
)

// How the content got to the target.
const (
	transferNone   = "none"
	transferStream = "stream"
	transferSFTP   = "sftp"
)

var chownRE = regexp.MustCompile(`^(?:[A-Za-z0-9_.-]+(?::[A-Za-z0-9_.-]*)?|:[A-Za-z0-9_.-]+)$`)

// SyncRequest names a local directory whose content a remote directory gets.
type SyncRequest struct {
	LocalDir string // Absolute.
	Path     string
	Delete   bool // Delete remote files that do not exist locally.
	DryRun   bool // Only report what would change.
	Excludes []string
	Chown    *string // USER, USER:GROUP, USER:, or :GROUP.
	Mode     *int    // Of all transferred files. nil keeps the permissions of existing files.
	// Concurrency is the number of parallel operations over SFTP.
	Concurrency int
}

// SyncResult tells what a sync has changed or, for a dry run, would change. Paths are relative to Path.
type SyncResult struct {
	LocalDir         string   `json:"local_dir"`
	DryRun           bool     `json:"dry_run"`
	Delete           bool     `json:"delete"`
	Created          []string `json:"created"`
	Updated          []string `json:"updated"`
	Deleted          []string `json:"deleted"`
	DeletedDirs      []string `json:"deleted_dirs"`
	UnchangedCount   int      `json:"unchanged_count"`
	SkippedSymlinks  int      `json:"skipped_symlinks"`
	BytesTransferred int64    `json:"bytes_transferred"`
	FilesTransferred int      `json:"files_transferred"`
	TransferMode     string   `json:"transfer_mode"`
	DurationMS       int64    `json:"duration_ms"`
	*Envelope
}

// check validates the options that do not depend on this machine or the target.
func (r *SyncRequest) check() error {
	if r.Concurrency < 1 || r.Concurrency > maxSyncConcurrency {
		return invalidArgument("concurrency must be an integer between 1 and 16")
	}
	if r.Mode != nil && (*r.Mode < 0 || *r.Mode > modeBits) {
		return invalidArgument("mode must be an integer between 0 and 0o7777")
	}
	if r.Chown != nil && (!chownRE.MatchString(*r.Chown) || strings.HasPrefix(*r.Chown, "-")) {
		return invalidArgument("chown must match USER, USER:GROUP, USER:, or :GROUP")
	}
	if slices.ContainsFunc(r.Excludes, func(glob string) bool { return glob == "" || strings.ContainsRune(glob, 0) }) {
		return invalidArgument("excludes must be a list of non-empty glob strings without NUL")
	}
	return nil
}

// Sync makes a remote directory equal to a local one. It only transfers files whose content differs, and
// replaces each of them atomically: first all new files, then all changed ones, and at last it deletes
// what is obsolete. Without DryRun, the operation is never repeated, and the caller must not cancel ctx.
func (p *Project) Sync(ctx context.Context, req SyncRequest) (result *SyncResult, err error) {
	started := time.Now()
	env := p.newEnvelope(req.Path)
	defer p.explain(env, &err)
	parsed, err := parseWritePath(req.Path, p.settings)
	if err != nil {
		return nil, err
	}
	env.Path = p.configuredPath(parsed)
	if err := req.check(); err != nil {
		return nil, err
	}
	source, err := resolveSyncSource(req.LocalDir)
	if err != nil {
		return nil, err
	}
	local, err := scanLocalTree(ctx, source, req.Excludes)
	if err != nil {
		return nil, err
	}

	prepare := func(s backend.Session) (*syncUpload, error) {
		env.Path = absolutePath(s, parsed)
		target, exists, err := resolveSyncTarget(ctx, s, parsed, p.settings)
		if err != nil {
			return nil, err
		}
		env.Path = target
		remote := newRemoteTree()
		if exists {
			if remote, err = p.probeRemoteTree(ctx, s, target, local); err != nil {
				return nil, err
			}
		}
		plan, err := planSync(local, remote, req.Delete, req.Excludes)
		if err != nil {
			return nil, err
		}
		result = &SyncResult{
			LocalDir: source, DryRun: req.DryRun, Delete: req.Delete,
			Created: plan.created, Updated: plan.updated, Deleted: plan.deleted, DeletedDirs: plan.prunableDirs,
			UnchangedCount: plan.unchanged, SkippedSymlinks: local.skippedSymlinks, TransferMode: transferNone, Envelope: env,
		}
		progress := &syncProgress{ctx: ctx, files: len(plan.created) + len(plan.updated), started: started, reported: started}
		for _, name := range slices.Concat(plan.created, plan.updated) {
			progress.total += local.files[name].size
		}
		return &syncUpload{
			syncPlan: plan, local: local, target: target, targetExists: exists, chown: req.Chown, mode: req.Mode, progress: progress,
		}, nil
	}
	if req.DryRun {
		err = p.readOnly(ctx, env, func(s backend.Session) error {
			_, err := prepare(s)
			return err
		})
	} else {
		err = p.mutate(ctx, env, func(s backend.Session) error {
			upload, err := prepare(s)
			if err != nil {
				return err
			}
			return p.applySync(ctx, s, upload, req, result)
		})
	}
	if err != nil {
		return nil, err
	}
	result.DurationMS = time.Since(started).Round(time.Millisecond).Milliseconds()
	return result, nil
}

// applySync carries out a plan.
func (p *Project) applySync(ctx context.Context, s backend.Session, upload *syncUpload, req SyncRequest, result *SyncResult) error {
	concurrency := req.Concurrency
	if p.settings.IsWSL() {
		concurrency = 1 // All requests share a pipe, which breaks if one of them is canceled.
	}
	early, late := upload.splitDeleted()
	if err := deleteFiles(ctx, s.FS(), upload.target, early, concurrency); err != nil {
		return err
	}

	streamed := false
	var err error
	if !p.settings.IsWSL() && upload.progress.files >= 2 {
		if streamed, err = upload.stream(ctx, s.Conn()); err != nil {
			return err
		}
	}
	var changed []string
	if !streamed {
		if changed, err = upload.overSFTP(ctx, s.FS(), concurrency); err != nil {
			return err
		}
	}
	if upload.progress.files > 0 {
		result.TransferMode = transferSFTP
		if streamed {
			result.TransferMode = transferStream
		}
		upload.progress.finish()
	}
	result.BytesTransferred, result.FilesTransferred = upload.progress.bytes, upload.progress.done

	result.DeletedDirs = []string{}
	if req.Delete {
		if err := deleteFiles(ctx, s.FS(), upload.target, late, concurrency); err != nil {
			return err
		}
		if result.DeletedDirs, err = p.pruneDirs(ctx, s.FS(), upload.target, upload.prunableDirs); err != nil {
			return err
		}
	}
	if req.Chown != nil && !streamed { // The receiver of the stream has done that itself.
		return changeRemoteOwner(ctx, s.Conn(), *req.Chown, slices.Concat([]string{upload.target}, changed))
	}
	return nil
}

// syncPlan lists what to change, as relative paths in a fixed order. No list is nil.
type syncPlan struct {
	created, updated []string
	deleted          []string
	prunableDirs     []string // Directories that will be empty, with subdirectories first.
	missingDirs      []string
	unchanged        int
}

// planSync compares both sides. Anything but a regular file in the place of a file, or a directory in the
// place of a directory, is a conflict that the user has to solve.
func planSync(local *localTree, remote *remoteTree, remove bool, excludes []string) (*syncPlan, error) {
	plan := &syncPlan{created: []string{}, updated: []string{}, deleted: []string{}, prunableDirs: []string{}, missingDirs: []string{}}
	for _, dir := range slices.Sorted(maps.Keys(local.dirs)) {
		if _, taken := remote.files[dir]; taken {
			return nil, invalidArgument("Remote non-directory conflicts with local directory: " + dir)
		}
		if !remote.dirs[dir] {
			plan.missingDirs = append(plan.missingDirs, dir)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(local.files)) {
		if remote.dirs[name] {
			return nil, invalidArgument("Remote directory conflicts with local file: " + name)
		}
		want := local.files[name]
		found, exists := remote.files[name]
		switch {
		case !exists:
			plan.created = append(plan.created, name)
		case found.kind != entryFile:
			return nil, invalidArgument("Remote " + found.kind + " conflicts with local file: " + name)
		case found.hasSize && found.size == want.size && found.sha256 == want.sha256:
			plan.unchanged++
		default:
			plan.updated = append(plan.updated, name)
		}
	}
	if remove {
		plan.findObsolete(local, remote, excludes)
	}
	return plan, nil
}

// findObsolete plans to delete what only exists on the target. Sockets, devices, and the like stay.
func (p *syncPlan) findObsolete(local *localTree, remote *remoteTree, excludes []string) {
	keptDirs := maps.Clone(local.dirs)
	for _, name := range slices.Sorted(maps.Keys(remote.files)) {
		kind := remote.files[name].kind
		if local.files[name] == nil && (kind == entryFile || kind == entrySymlink) && !syncMatchesExclude(name, false, excludes) {
			p.deleted = append(p.deleted, name)
		} else {
			addParents(keptDirs, name)
		}
	}
	for dir := range remote.dirs {
		if syncMatchesExclude(dir, true, excludes) {
			keptDirs[dir] = true
			addParents(keptDirs, dir)
		}
	}
	for dir := range remote.dirs {
		if !keptDirs[dir] {
			p.prunableDirs = append(p.prunableDirs, dir)
		}
	}
	slices.SortFunc(p.prunableDirs, func(a, b string) int {
		if depth := strings.Count(b, "/") - strings.Count(a, "/"); depth != 0 {
			return depth
		}
		return strings.Compare(a, b)
	})
}

// splitDeleted returns the files to delete before and after the upload. A file whose name only differs in
// case from an uploaded one must go first: on a case-insensitive file system it is the same file.
func (p *syncPlan) splitDeleted() (early, late []string) {
	uploaded := map[string]bool{}
	for _, name := range slices.Concat(p.created, p.updated) {
		uploaded[foldCase(name)] = true
	}
	for _, name := range p.deleted {
		if uploaded[foldCase(name)] {
			early = append(early, name)
		} else {
			late = append(late, name)
		}
	}
	return early, late
}

// foldCase makes names equal that only differ in case, including letters with several lowercase forms.
func foldCase(name string) string {
	return strings.Map(func(r rune) rune { return unicode.ToLower(unicode.ToUpper(r)) }, name)
}

// syncProgress counts transferred bytes and files, and reports them as events. It is safe for concurrent
// use.
type syncProgress struct {
	ctx     context.Context // Receives the events.
	total   int64           // Bytes to transfer.
	files   int             // Files to transfer.
	started time.Time

	mu       sync.Mutex // Also keeps the events in order.
	bytes    int64
	done     int
	reported time.Time
}

func (p *syncProgress) addBytes(n int, current string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.bytes += int64(n)
	p.report(progressInterval, current)
}

func (p *syncProgress) fileDone(current string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.done++
	p.report(fileProgressInterval, current)
}

func (p *syncProgress) filesDone() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.done
}

// report sends an event unless the last one was less than interval ago.
func (p *syncProgress) report(interval time.Duration, current string) {
	if now := time.Now(); now.Sub(p.reported) >= interval {
		p.reported = now
		p.emit(current, false)
	}
}

func (p *syncProgress) finish() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.emit("", true)
}

func (p *syncProgress) emit(current string, final bool) {
	events.EmitProgress(p.ctx, events.Progress{
		Op: "sync", BytesTransferred: p.bytes, TotalBytes: &p.total,
		ElapsedMS: time.Since(p.started).Round(time.Millisecond).Milliseconds(),
		Files:     &events.SyncFiles{Done: p.done, Total: p.files, Current: current}, Final: final,
	})
}
