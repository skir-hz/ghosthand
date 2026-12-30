package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	// newFileMode applies to new files unless the request sets a mode.
	newFileMode = 0o644
	setIDBits   = 0o6000
	modeBits    = 0o7777
	// cleanupTimeout bounds how long a finished or failed operation still waits for the target.
	cleanupTimeout = 3 * time.Second
)

// How a new version of a file got its final name.
const (
	atomicHardlink    = "hardlink"
	atomicRename      = "rename"
	atomicPosixRename = "posix_rename"
)

// Written describes the content that a write or patch left on the target.
type Written struct {
	BytesWritten int    `json:"bytes_written"`
	SHA256       string `json:"sha256"`
	AtomicMethod string `json:"atomic_method"`
}

// WriteResult describes a written file.
type WriteResult struct {
	Written
	*Envelope
}

// WriteRequest is a new version of a text file.
type WriteRequest struct {
	Path           string
	Content        string
	ExpectedSHA256 *string // Only replace a file with this digest.
	CreateOnly     bool    // Never replace a file.
}

// Write creates or replaces a file atomically. It creates missing parent directories, unless
// ExpectedSHA256 is set.
func (p *Project) Write(ctx context.Context, req WriteRequest) (result *WriteResult, err error) {
	env := p.newEnvelope(req.Path)
	defer p.explain(env, &err)
	if !utf8.ValidString(req.Content) {
		return nil, invalidArgument("Content must be valid UTF-8")
	}
	parsed, err := parseWriteFile(req.Path, p.settings)
	if err != nil {
		return nil, err
	}
	guard := writeGuard{req.ExpectedSHA256, req.CreateOnly}
	if err := guard.check(); err != nil {
		return nil, err
	}
	err = p.mutate(ctx, env, func(s backend.Session) error {
		target, err := p.findGuarded(ctx, s, env, parsed, guard, func(name string) (string, error) {
			return hashFile(ctx, s.FS(), name)
		})
		if err != nil {
			return err
		}
		written, err := writeContent(ctx, s.FS(), target, []byte(req.Content), req.CreateOnly)
		result = &WriteResult{written, env}
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func writeContent(ctx context.Context, fs backend.FileSystem, target *writeTarget, data []byte, createOnly bool) (out Written, err error) {
	out.BytesWritten, out.SHA256 = len(data), *contentDigest(data)
	out.AtomicMethod, err = replaceFile(ctx, fs, target, createOnly, nil, func(file backend.File) error {
		return upload(ctx, file, bytes.NewReader(data), int64(len(data)), nil)
	})
	return out, err
}

// mutate runs op on an open session. Only one op runs at a time, so that none of them can invalidate what
// another one has just checked. op is never repeated: if the connection is lost, nobody knows how much of
// it has taken effect.
func (p *Project) mutate(ctx context.Context, env *Envelope, op func(backend.Session) error) error {
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	return p.sessions.WithSession(ctx, func(s backend.Session) error {
		env.Target = s.Target()
		return op(s)
	})
}

// writeGuard is the condition for replacing a file. Without any, it is always replaced.
type writeGuard struct {
	expected   *string // Digest of the current content.
	createOnly bool
}

func (g writeGuard) check() error {
	if g.createOnly && g.expected != nil {
		return invalidArgument("create_only and expected_sha256 are mutually exclusive")
	}
	if g.expected != nil && !sha256RE.MatchString(*g.expected) {
		return invalidArgument("expected_sha256 must be a 64-digit hexadecimal hash")
	}
	return nil
}

// verify compares the digest of the current content, which is nil if there is no file.
func (g writeGuard) verify(current *string) error {
	if g.expected == nil || current != nil && *current == strings.ToLower(*g.expected) {
		return nil
	}
	var reported any // A nil *string in a map would not compare equal to nil.
	if current != nil {
		reported = *current
	}
	return errs.WithDetails(errs.SHA256Conflict, "SHA-256 conflict: destination has changed or is missing",
		map[string]any{"current_sha256": reported})
}

// findGuarded is findTarget for an operation that supplies the whole new content. hash is only called if
// the current digest matters.
func (p *Project) findGuarded(ctx context.Context, s backend.Session, env *Envelope, parsed string, guard writeGuard, hash func(name string) (string, error)) (*writeTarget, error) {
	// A file with a known digest already has a directory.
	target, err := p.findTarget(ctx, s, env, parsed, guard.expected == nil, guard.createOnly)
	if guard.expected == nil {
		return target, err
	}
	if errors.Is(err, backend.ErrNotFound) {
		return nil, guard.verify(nil)
	}
	if err != nil {
		return nil, err
	}
	var current *string
	if target.existing != nil {
		digest, err := hash(target.path)
		if err != nil {
			return nil, err
		}
		current = &digest
	}
	return target, guard.verify(current)
}

func errTargetExists() error { return errs.New(errs.TargetExists, "Destination already exists") }

// replaceFile lets fill write a private temporary file next to the target, and gives it the name of the
// target once it is complete. So the target has either its old or its new content at any time. A nil mode
// keeps the permissions of an existing file. It returns how the file got its name.
func replaceFile(ctx context.Context, fs backend.FileSystem, target *writeTarget, createOnly bool, mode *int, fill func(backend.File) error) (method string, err error) {
	temp := path.Join(path.Dir(target.path), ".ssh-mcp-"+randomHex(16)+".tmp")
	file, err := fs.Open(ctx, temp, backend.OpenOptions{Mode: backend.OpenCreateExclusive, Permissions: 0o600})
	if err != nil {
		return "", err
	}
	defer func() {
		if method == "" || method == atomicHardlink { // Otherwise the temporary name is gone.
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
			defer cancel()
			_ = fs.Remove(cleanup, temp) // The outcome of the operation is already decided.
		}
	}()
	if err = fill(file); err == nil {
		err = applyMetadata(ctx, file, target.existing, mode)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", err
	}
	return commitFile(ctx, fs, temp, target, createOnly)
}

func isAny(err error, targets ...error) bool {
	for _, target := range targets {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

// applyMetadata gives an open temporary file the owner and permissions of the file that it replaces. The
// owner comes first, because Linux clears the setuid and setgid bits when it changes. These bits are
// left out if the owner cannot be kept, as they would grant the rights of somebody else.
func applyMetadata(ctx context.Context, file backend.File, existing *backend.FileAttrs, mode *int) error {
	var permissions uint32
	switch {
	case mode != nil:
		permissions = uint32(*mode) & modeBits
	case existing == nil:
		permissions = newFileMode
	default:
		permissions = existing.Mode & modeBits
	}
	if existing != nil && (existing.HasUID || existing.HasGID) {
		id := func(value uint32, ok bool) *int { return optional(int(value), ok) }
		err := file.Chown(ctx, id(existing.UID, existing.HasUID), id(existing.GID, existing.HasGID))
		if err != nil {
			if mustAbort(ctx, err) || !isAny(err, backend.ErrUnsupported, backend.ErrPermission, backend.ErrIO) {
				return err
			}
			permissions &^= setIDBits
		}
	}
	if mode == nil && existing != nil && !existing.HasMode {
		return nil
	}
	err := file.Chmod(ctx, permissions)
	if errors.Is(err, backend.ErrUnsupported) && !mustAbort(ctx, err) {
		return nil // Such a target has no permissions to lose.
	}
	return err
}

// commitFile gives temp the name of the target. If the target did not exist, it uses operations that fail
// if somebody has created it in the meantime. There is no fallback for a missing atomic replacement:
// deleting the target first could lose it.
func commitFile(ctx context.Context, fs backend.FileSystem, temp string, target *writeTarget, createOnly bool) (method string, err error) {
	switch {
	case target.existing != nil:
		method, err = atomicPosixRename, fs.PosixRename(ctx, temp, target.path)
	case createOnly:
		method, err = atomicHardlink, fs.Link(ctx, temp, target.path)
		if !errors.Is(err, backend.ErrUnsupported) {
			break
		}
		fallthrough
	default:
		method, err = atomicRename, fs.Rename(ctx, temp, target.path)
	}
	if err == nil {
		return method, nil
	}
	if target.existing == nil {
		exists := errors.Is(err, backend.ErrExists)
		if !exists && errors.Is(err, backend.ErrIO) { // Some servers have no specific code for it.
			_, statErr := fs.Lstat(ctx, target.path)
			exists = statErr == nil
		}
		if exists {
			return "", errTargetExists()
		}
	}
	if errors.Is(err, backend.ErrUnsupported) {
		return "", errs.New(errs.AtomicUnsupported, "Server does not support the required atomic write operation")
	}
	return "", err
}

// Transfers use several chunks at a time to make up for the round trip time.
const transferSlots = 6

// upload writes all of src to an empty file. size is what src is expected to have; it only decides how to
// write. meter may be nil.
func upload(ctx context.Context, file backend.File, src io.Reader, size int64, meter *progressMeter) error {
	if file.SupportsOffsetPipeline() && size > fileChunkSize {
		return uploadPipelined(ctx, file, src, meter)
	}
	buffer := make([]byte, fileChunkSize)
	for {
		n, err := readChunk(src, buffer)
		if err != nil || n == 0 {
			return err
		}
		written, err := interruptible(ctx, func() (int, error) { return file.Write(buffer[:n]) })
		if err != nil {
			return err
		}
		if written != n {
			return errShortWrite()
		}
		meter.add(n)
	}
}

func errShortWrite() error { return errs.New(errs.IOError, "Incomplete SFTP write") }

// readChunk fills buffer. It returns less only at the end of src, and 0 after the end.
func readChunk(src io.Reader, buffer []byte) (int, error) {
	n, err := io.ReadFull(src, buffer)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		err = nil
	}
	return n, err
}

func uploadPipelined(ctx context.Context, file backend.File, src io.Reader, meter *progressMeter) error {
	type outcome struct {
		chunk   []byte
		written int
		err     error
	}
	outcomes := make(chan outcome, transferSlots)
	running := 0
	defer func() {
		// The caller closes and removes the file next, which must not overtake a write.
		if running == 0 {
			return
		}
		timeout := time.NewTimer(cleanupTimeout)
		defer timeout.Stop()
		for ; running > 0; running-- {
			select {
			case <-outcomes:
			case <-timeout.C:
				return
			}
		}
	}()
	var free [][]byte // Buffers that no write uses anymore.
	offset := int64(0)
	for eof := false; !eof || running > 0; {
		if !eof && running < transferSlots {
			var chunk []byte
			if last := len(free) - 1; last >= 0 {
				chunk, free = free[last], free[:last]
			} else {
				chunk = make([]byte, fileChunkSize)
			}
			n, err := readChunk(src, chunk)
			if err != nil {
				return err
			}
			if n == 0 {
				eof = true
				continue
			}
			running++
			go func(chunk []byte, offset int64) {
				written, err := file.WriteAt(chunk, offset)
				outcomes <- outcome{chunk, written, err}
			}(chunk[:n], offset)
			offset += int64(n)
			continue
		}
		select {
		case done := <-outcomes:
			running--
			if done.err != nil {
				return done.err
			}
			if done.written != len(done.chunk) {
				return errShortWrite()
			}
			meter.add(done.written)
			free = append(free, done.chunk[:cap(done.chunk)])
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
