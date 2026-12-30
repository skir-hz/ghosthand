package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const progressInterval = 1500 * time.Millisecond

// progressMeter counts transferred bytes and reports them as events. A nil meter does nothing.
type progressMeter struct {
	ctx      context.Context // Receives the events.
	op       string
	total    *int64 // Expected size, or nil if unknown.
	done     int64
	started  time.Time
	reported time.Time
}

func newProgressMeter(ctx context.Context, op string, total *int64) *progressMeter {
	now := time.Now()
	return &progressMeter{ctx: ctx, op: op, total: total, started: now, reported: now}
}

func (m *progressMeter) add(n int) {
	if m == nil {
		return
	}
	m.done += int64(n)
	if now := time.Now(); now.Sub(m.reported) >= progressInterval {
		m.reported = now
		m.emit(m.total, false)
	}
}

// finish reports the end of a transfer that had any content.
func (m *progressMeter) finish() {
	if m.done == 0 {
		return
	}
	total := m.done // The file may have grown since its size was determined.
	if m.total != nil {
		total = max(total, *m.total)
	}
	m.emit(&total, true)
}

func (m *progressMeter) emit(total *int64, final bool) {
	events.EmitProgress(m.ctx, events.Progress{
		Op: m.op, BytesTransferred: m.done, TotalBytes: total, ElapsedMS: time.Since(m.started).Round(time.Millisecond).Milliseconds(), Final: final,
	})
}

// PushRequest names a local file to upload.
type PushRequest struct {
	LocalPath      string // Absolute.
	Path           string
	ExpectedSHA256 *string // Only replace a file with this digest.
	CreateOnly     bool    // Never replace a file.
	Mode           *int    // nil keeps the permissions of an existing file.
}

// PushResult describes an uploaded file.
type PushResult struct {
	LocalPath        string `json:"local_path"`
	BytesTransferred int64  `json:"bytes_transferred"`
	SHA256           string `json:"sha256"`
	AtomicMethod     string `json:"atomic_method"`
	*Envelope
}

// Push uploads a file of any content and size, and replaces the destination atomically. It creates missing
// parent directories, unless ExpectedSHA256 is set.
func (p *Project) Push(ctx context.Context, req PushRequest) (result *PushResult, err error) {
	env := p.newEnvelope(req.Path)
	defer p.explain(env, &err)
	parsed, err := parseWriteFile(req.Path, p.settings)
	if err != nil {
		return nil, err
	}
	env.Path = p.configuredPath(parsed)
	if req.Mode != nil && (*req.Mode < 0 || *req.Mode > modeBits) {
		return nil, invalidArgument("mode must be an integer between 0 and 0o7777")
	}
	guard := writeGuard{req.ExpectedSHA256, req.CreateOnly}
	if err := guard.check(); err != nil {
		return nil, err
	}
	source, err := cleanLocalPath(req.LocalPath)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(source)
	if err != nil {
		return nil, explainSourceError(err, source, "Cannot access local source file")
	}
	if !info.Mode().IsRegular() {
		return nil, invalidArgument("Local source must be a regular file: " + source)
	}
	size := info.Size()

	err = p.mutate(ctx, env, func(s backend.Session) error {
		target, err := p.findGuarded(ctx, s, env, parsed, guard, func(name string) (string, error) {
			// Without an owner to look up, this only computes the digest, on the target if possible.
			probe, err := p.probeFile(ctx, s, name, backend.FileAttrs{}, true)
			if err != nil {
				return "", err
			}
			return *probe.sha256, nil
		})
		if err != nil {
			return err
		}
		local, err := os.Open(source)
		if err != nil {
			return explainSourceError(err, source, "Cannot open local source file")
		}
		defer func() { _ = local.Close() }()
		digest := sha256.New()
		meter := newProgressMeter(ctx, "push", &size)
		method, err := replaceFile(ctx, s.FS(), target, req.CreateOnly, req.Mode, func(file backend.File) error {
			if err := upload(ctx, file, io.TeeReader(localSource{local}, digest), size, meter); err != nil {
				return err
			}
			meter.finish()
			return nil
		})
		result = &PushResult{source, meter.done, hex.EncodeToString(digest.Sum(nil)), method, env}
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// configuredPath is absolutePath before a connection has resolved the project root.
func (p *Project) configuredPath(parsed string) string {
	if path.IsAbs(parsed) {
		return parsed
	}
	return path.Join(p.settings.Root, parsed)
}

func cleanLocalPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, 0) || !filepath.IsAbs(raw) {
		return "", invalidArgument("local_path must be an absolute local path")
	}
	return filepath.Clean(raw), nil
}

// isLocalPermission also recognizes a file that another Windows program keeps open.
func isLocalPermission(err error) bool {
	const sharingViolation = syscall.Errno(32)
	return errors.Is(err, fs.ErrPermission) || runtime.GOOS == "windows" && errors.Is(err, sharingViolation)
}

// explainLocalError reports a failure on a file of this machine. The cause names the file.
func explainLocalError(err error, name, action string) error {
	if isLocalPermission(err) {
		return errs.New(errs.PermissionDenied, "Local file access denied: "+name)
	}
	return errs.New(errs.IOError, fmt.Sprintf("%s: %v", action, err))
}

func explainSourceError(err error, source, action string) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errs.New(errs.PathNotFound, "Local source file does not exist: "+source)
	}
	return explainLocalError(err, source, action)
}

// localSource is a file to upload whose read errors are not mistaken for those of the target.
type localSource struct{ *os.File }

func (f localSource) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if err != nil && err != io.EOF {
		err = errs.New(errs.IOError, fmt.Sprintf("Failed reading local source file: %v", err))
	}
	return n, err
}

// PullResult describes a downloaded file.
type PullResult struct {
	LocalPath        string `json:"local_path"`
	BytesTransferred int64  `json:"bytes_transferred"`
	SHA256           string `json:"sha256"`
	*Envelope
}

// Pull downloads a file of any content and size. localPath is absolute; if it is a directory, the file
// keeps its name. An existing file is only replaced with force.
func (p *Project) Pull(ctx context.Context, relPath, localPath string, force bool) (result *PullResult, err error) {
	env := p.newEnvelope(relPath)
	defer p.explain(env, &err)
	parsed, err := parseReadPath(relPath, p.settings)
	if err != nil {
		return nil, err
	}
	if err := requireFileName(parsed); err != nil {
		return nil, err
	}
	env.Path = p.configuredPath(parsed)
	dest, err := cleanLocalPath(localPath)
	if err != nil {
		return nil, err
	}
	if dest, err = findLocalDest(dest, path.Base(parsed), force); err != nil {
		return nil, err
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		env.Path = absolutePath(s, parsed)
		resolved, err := resolveReadPath(ctx, s, parsed, p.settings)
		if err != nil {
			return err
		}
		env.Path = resolved
		attrs, err := s.FS().Stat(ctx, resolved)
		if err != nil {
			return err
		}
		switch attrs.Type {
		case backend.Regular:
		case backend.Directory:
			return errs.New(errs.IsADirectory, "Path is a directory, not a regular file")
		default:
			return errs.New(errs.PathNotFound, "Path must be a regular file")
		}
		meter := newProgressMeter(ctx, "pull", optional(attrs.Size, attrs.HasSize))
		digest, err := saveLocal(ctx, dest, force, func(write func([]byte) error) error {
			err := download(ctx, s.FS(), resolved, meter.total, func(chunk []byte) error {
				if err := write(chunk); err != nil {
					return err
				}
				meter.add(len(chunk))
				return nil
			})
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err // Nobody wants the file anymore.
			}
			meter.finish()
			return nil
		})
		result = &PullResult{dest, meter.done, digest, env}
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// findLocalDest returns the file to create for a download. name is what it is called in a directory.
func findLocalDest(dest, name string, force bool) (string, error) {
	if err := refuseLocalSymlink(dest); err != nil {
		return "", err
	}
	if info, err := os.Stat(dest); err == nil && info.IsDir() {
		// The target chose the name, so it must not have a special meaning on this machine.
		candidate := filepath.Join(dest, name)
		if !filepath.IsLocal(name) || strings.Contains(name, `\`) || runtime.GOOS == "windows" && strings.Contains(name, ":") ||
			filepath.Dir(candidate) != dest {
			return "", invalidArgument("Remote filename " + pytext.Repr(name) +
				" is not safe as an automatic local destination name; specify an explicit local file path")
		}
		dest = candidate
	}
	exists, err := localFileExists(dest)
	if err != nil {
		return "", err
	}
	if exists && !force {
		return "", errLocalExists(dest)
	}
	for dir := filepath.Dir(dest); ; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(dir); err == nil {
			if info, err := os.Stat(dir); err != nil || !info.IsDir() {
				return "", errLocalParent(dir)
			}
			return dest, nil
		}
		if dir == filepath.Dir(dir) {
			return dest, nil // Creating the directory will tell what is wrong.
		}
	}
}

func errLocalExists(dest string) error {
	return errs.New(errs.TargetExists, "Local destination already exists: "+dest+" (pass --force to overwrite)")
}

func errLocalParent(dir string) error {
	return invalidArgument("Local destination parent is not a directory: " + dir)
}

func refuseLocalSymlink(dest string) error {
	if info, err := os.Lstat(dest); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return invalidArgument("Local destination must not be a symlink")
	}
	return nil
}

// localFileExists reports whether there is a file to replace, and fails if there is anything else.
func localFileExists(dest string) (bool, error) {
	if err := refuseLocalSymlink(dest); err != nil {
		return false, err
	}
	info, err := os.Stat(dest)
	switch {
	case err != nil && isLocalPermission(err):
		return false, explainLocalError(err, dest, "")
	case err != nil:
		return false, nil // Any other problem shows up when the file is created.
	case !info.Mode().IsRegular():
		return false, invalidArgument("Local destination must be a regular file")
	}
	return true, nil
}

// saveLocal creates dest with the content that fill writes, and returns its digest. dest gets its name
// only once the content is complete.
func saveLocal(ctx context.Context, dest string, force bool, fill func(write func([]byte) error) error) (string, error) {
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		if isLocalPermission(err) {
			return "", errs.New(errs.PermissionDenied, "Local directory access denied: "+dir)
		}
		if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
			return "", invalidArgument(fmt.Sprintf("Cannot create local destination directory %s: %v", dir, err))
		}
		return "", errs.New(errs.IOError, fmt.Sprintf("Cannot create local destination directory %s: %v", dir, err))
	}
	temp := filepath.Join(dir, ".ghosthand-pull-"+randomHex(16)+".tmp")
	file, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", explainLocalError(err, temp, "Cannot create local temporary file")
	}
	defer func() {
		_ = file.Close()    // Only matters after an error; a complete file is closed below.
		_ = os.Remove(temp) // Fails if the file was renamed.
	}()
	digest := sha256.New()
	err = fill(func(chunk []byte) error {
		if _, err := file.Write(chunk); err != nil {
			return explainLocalError(err, temp, "Failed writing local temporary file")
		}
		digest.Write(chunk)
		return nil
	})
	if err != nil {
		return "", err
	}
	if err := file.Close(); err != nil {
		return "", errs.New(errs.IOError, fmt.Sprintf("Failed closing local temporary file: %v", err))
	}
	return hex.EncodeToString(digest.Sum(nil)), publishLocal(ctx, temp, dest, force)
}

// publishLocal gives a complete temporary file its final name. Without force, it does not replace a file
// that somebody else has created in the meantime.
func publishLocal(ctx context.Context, temp, dest string, force bool) error {
	exists, err := localFileExists(dest)
	if err != nil {
		return err
	}
	if !force {
		if exists {
			return errLocalExists(dest)
		}
		err := os.Link(temp, dest)
		if err == nil {
			return nil
		}
		// Without hard links, a small gap remains between this check and the rename.
		if _, statErr := os.Lstat(dest); statErr == nil || errors.Is(err, fs.ErrExist) {
			return errLocalExists(dest)
		}
	}
	err = renameLocal(ctx, temp, dest, 25)
	if err == nil || err == ctx.Err() {
		return err
	}
	return explainLocalError(err, dest, "Failed committing local file")
}

// renameLocal replaces dest with temp. On Windows, a virus scanner or indexer often keeps a new file open
// for a moment, so it tries again up to retries times.
func renameLocal(ctx context.Context, temp, dest string, retries int) error {
	for ; ; retries-- {
		err := os.Rename(temp, dest)
		if err == nil || runtime.GOOS != "windows" || retries <= 0 || !isLocalPermission(err) {
			return err
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// download passes the content of a remote file to write, in order. size is the expected size or nil; what
// counts is the end of the file when it is reached.
func download(ctx context.Context, remote backend.FileSystem, name string, size *int64, write func([]byte) error) error {
	file, err := remote.Open(ctx, name, backend.OpenOptions{Mode: backend.OpenRead})
	if err != nil {
		return err
	}
	defer func() {
		if ctx.Err() != nil {
			go func() { _ = file.Close() }() // It waits for reads that are still running.
			return
		}
		_ = file.Close() // Nothing was written that could get lost.
	}()
	if size != nil && *size > fileChunkSize && file.SupportsOffsetPipeline() {
		return downloadPipelined(ctx, file, *size, write)
	}
	buffer := make([]byte, fileChunkSize)
	for {
		n, err := interruptible(ctx, func() (int, error) { return file.Read(buffer) })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n > 0 {
			if err := write(buffer[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func downloadPipelined(ctx context.Context, file backend.File, size int64, write func([]byte) error) error {
	type outcome struct {
		data []byte
		err  error
	}
	type pending struct {
		want    int
		outcome chan outcome
	}
	// A read that is given up goes on in the background, but nobody uses its buffer again.
	start := func(chunk []byte, offset int64) pending {
		p := pending{len(chunk), make(chan outcome, 1)}
		go func() {
			n, err := readFullAt(file, chunk, offset)
			p.outcome <- outcome{chunk[:n], err}
		}()
		return p
	}
	finish := func(p pending) ([]byte, error) {
		select {
		case done := <-p.outcome:
			if done.err != nil {
				return nil, done.err
			}
			if len(done.data) == 0 {
				return done.data, nil
			}
			return done.data, write(done.data)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	var window []pending // In the order of the file.
	defer func() {
		// The caller closes the file next, so let the other reads end first. A canceled request does not
		// wait for them.
		if len(window) == 0 || ctx.Err() != nil {
			return
		}
		timeout := time.NewTimer(cleanupTimeout)
		defer timeout.Stop()
		for _, p := range window {
			select {
			case <-p.outcome:
			case <-timeout.C:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	var free [][]byte
	for offset := int64(0); offset < size || len(window) > 0; {
		if offset < size && len(window) < transferSlots {
			var chunk []byte
			if last := len(free) - 1; last >= 0 {
				chunk, free = free[last], free[:last]
			} else {
				chunk = make([]byte, fileChunkSize)
			}
			chunk = chunk[:min(fileChunkSize, size-offset)]
			window = append(window, start(chunk, offset))
			offset += int64(len(chunk))
			continue
		}
		head := window[0]
		window = window[1:]
		data, err := finish(head)
		if err != nil {
			return err
		}
		if len(data) < head.want {
			return nil // The file has become shorter.
		}
		free = append(free, data[:cap(data)])
	}
	for { // The file may have become longer.
		data, err := finish(start(free[0][:fileChunkSize], size))
		if err != nil || len(data) < fileChunkSize {
			return err
		}
		size += int64(len(data))
	}
}

// readFullAt fills p. It returns less only at the end of the file, which is not an error.
func readFullAt(file backend.File, p []byte, offset int64) (n int, err error) {
	for n < len(p) {
		read, err := file.ReadAt(p[n:], offset+int64(n))
		n += read
		if err == io.EOF || err == nil && read == 0 {
			break
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
