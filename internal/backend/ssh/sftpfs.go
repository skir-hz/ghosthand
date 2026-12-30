package ssh

import (
	"context"
	"errors"
	"io"
	"os"
	"sync/atomic"

	"github.com/pkg/sftp"

	"github.com/skir-hz/ghosthand/internal/backend"
)

const (
	extPosixRename = "posix-rename@openssh.com"
	extHardlink    = "hardlink@openssh.com"

	modeTypeMask  = 0o170000
	modePermsMask = 0o7777

	// maxReadPacket is the pkg/sftp request size; larger reads are split into concurrent requests.
	maxReadPacket = 1 << 15
)

// fileSystem implements backend.FileSystem over one long-lived SFTP channel.
type fileSystem struct {
	conn    *connection
	client  *sftp.Client
	scanner chan *dirScanner // One slot holding the lazily opened scanner, or nil; also its lock.
	closed  atomic.Bool
}

func openFileSystem(ctx context.Context, conn *connection) (*fileSystem, error) {
	client, err := await(ctx, func() (*sftp.Client, error) {
		return sftp.NewClient(conn.client(), sftp.UseConcurrentWrites(true))
	}, func(client *sftp.Client) { _ = client.Close() })
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, conn.channelError(err)
	}
	fs := &fileSystem{conn: conn, client: client, scanner: make(chan *dirScanner, 1)}
	fs.scanner <- nil
	return fs, nil
}

// Close does not wait for a running ScanDir, which releases its scanner itself.
func (f *fileSystem) Close() error {
	f.closed.Store(true)
	return backend.CloseBounded(func() error {
		f.closeIdleScanner()
		return f.client.Close()
	})
}

func (f *fileSystem) closeIdleScanner() {
	select {
	case scanner := <-f.scanner:
		if scanner != nil {
			_ = scanner.session.Close()
		}
		f.scanner <- nil
	default: // In use.
	}
}

// mapError converts pkg/sftp errors to backend sentinels. End of file only has a meaning for reads and
// is handled there, so everywhere else an EOF is a broken transport.
func mapError(conn *connection, err error) error {
	var status *sftp.StatusError
	var kind error
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, sftp.ErrSSHFxConnectionLost), errors.Is(err, sftp.ErrSSHFxNoConnection):
		kind = backend.ErrConnectionLost
	case errors.Is(err, os.ErrNotExist):
		kind = backend.ErrNotFound
	case errors.Is(err, os.ErrPermission):
		kind = backend.ErrPermission
	case errors.As(err, &status):
		switch status.FxCode() {
		case sftp.ErrSSHFxOpUnsupported:
			kind = backend.ErrUnsupported
		case sftp.ErrSSHFxConnectionLost, sftp.ErrSSHFxNoConnection:
			kind = backend.ErrConnectionLost
		default:
			kind = backend.ErrIO
		}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.ErrClosedPipe):
		kind = backend.ErrConnectionLost
	default:
		if conn != nil && !conn.alive() {
			kind = backend.ErrConnectionLost
		} else {
			kind = backend.ErrIO
		}
	}
	return backend.Wrap(kind, err)
}

func query[T any](ctx context.Context, conn *connection, op func() (T, error)) (T, error) {
	value, err := await(ctx, op, nil)
	return value, mapError(conn, err)
}

func do(ctx context.Context, conn *connection, op func() error) error {
	_, err := query(ctx, conn, func() (struct{}, error) { return struct{}{}, op() })
	return err
}

// create runs an operation that must not find newPath existing. SFTP v3 only reports a generic failure
// for that case, so look again to give the caller a precise answer.
func (f *fileSystem) create(ctx context.Context, newPath string, op func() error) error {
	return f.explainExists(ctx, newPath, do(ctx, f.conn, op))
}

func (f *fileSystem) explainExists(ctx context.Context, newPath string, err error) error {
	if !errors.Is(err, backend.ErrIO) {
		return err
	}
	if _, statErr := f.Lstat(ctx, newPath); statErr != nil {
		return err
	}
	return backend.Wrap(backend.ErrExists, err)
}

func (f *fileSystem) Realpath(ctx context.Context, path string) (string, error) {
	return query(ctx, f.conn, func() (string, error) { return f.client.RealPath(path) })
}

func (f *fileSystem) Stat(ctx context.Context, path string) (backend.FileAttrs, error) {
	return query(ctx, f.conn, func() (backend.FileAttrs, error) { return convertInfo(f.client.Stat(path)) })
}

func (f *fileSystem) Lstat(ctx context.Context, path string) (backend.FileAttrs, error) {
	return query(ctx, f.conn, func() (backend.FileAttrs, error) { return convertInfo(f.client.Lstat(path)) })
}

func convertInfo(info os.FileInfo, err error) (backend.FileAttrs, error) {
	if err != nil {
		return backend.FileAttrs{}, err
	}
	stat, ok := info.Sys().(*sftp.FileStat)
	if !ok {
		return backend.FileAttrs{}, errors.New("unexpected SFTP attributes")
	}
	// pkg/sftp drops the flags that tell which attributes were sent. OpenSSH and all other common
	// servers always send all of them for stat; a zero mode is the one gap that can be recognized.
	attrs := backend.FileAttrs{
		Size: int64(stat.Size), HasSize: true,
		UID: stat.UID, HasUID: true, GID: stat.GID, HasGID: true,
		MTime: float64(stat.Mtime), HasMTime: true,
		Type: fileType(stat.Mode), Mode: stat.Mode & modePermsMask, HasMode: stat.Mode != 0,
	}
	return attrs, nil
}

func (f *fileSystem) hasType(ctx context.Context, path string, want backend.FileType) (bool, error) {
	attrs, err := f.Stat(ctx, path)
	if errors.Is(err, backend.ErrNotFound) || errors.Is(err, backend.ErrPermission) {
		return false, nil
	}
	return err == nil && attrs.Type == want, err
}

func (f *fileSystem) IsDir(ctx context.Context, path string) (bool, error) {
	return f.hasType(ctx, path, backend.Directory)
}

func (f *fileSystem) IsFile(ctx context.Context, path string) (bool, error) {
	return f.hasType(ctx, path, backend.Regular)
}

func (f *fileSystem) Readlink(ctx context.Context, path string) (string, error) {
	return query(ctx, f.conn, func() (string, error) { return f.client.ReadLink(path) })
}

func (f *fileSystem) Mkdir(ctx context.Context, path string) error {
	return f.create(ctx, path, func() error { return f.client.Mkdir(path) })
}

func (f *fileSystem) Rmdir(ctx context.Context, path string) error {
	return do(ctx, f.conn, func() error { return f.client.RemoveDirectory(path) })
}

// Remove is the only place that may call Client.Remove. After a failed file removal that method goes on
// to try RemoveDirectory, so directories are refused here first. What remains is a race: if another
// process replaces the file with an empty directory between the two requests, that directory is
// removed. SFTP v3 offers no atomic check, and a directory with any content is never at risk.
func (f *fileSystem) Remove(ctx context.Context, path string) error {
	attrs, err := f.Lstat(ctx, path)
	if err != nil {
		return err
	}
	if attrs.Type == backend.Directory {
		return backend.Wrap(backend.ErrIO, errors.New("refusing to remove a directory"))
	}
	return do(ctx, f.conn, func() error { return f.client.Remove(path) })
}

func (f *fileSystem) Chmod(ctx context.Context, path string, mode uint32) error {
	return do(ctx, f.conn, func() error { return f.client.Chmod(path, os.FileMode(mode&modePermsMask)) })
}

func (f *fileSystem) Chown(ctx context.Context, path string, uid, gid *int) error {
	return do(ctx, f.conn, func() error {
		return chown(uid, gid, func() (os.FileInfo, error) { return f.client.Stat(path) },
			func(uid, gid int) error { return f.client.Chown(path, uid, gid) })
	})
}

// chown fills in the current value of an ID that stays unchanged, because SFTP always sets both.
func chown(uid, gid *int, stat func() (os.FileInfo, error), apply func(uid, gid int) error) error {
	if uid == nil && gid == nil {
		return nil
	}
	if uid == nil || gid == nil {
		attrs, err := convertInfo(stat())
		if err != nil {
			return err
		}
		currentUID, currentGID := int(attrs.UID), int(attrs.GID)
		if uid == nil {
			uid = &currentUID
		}
		if gid == nil {
			gid = &currentGID
		}
	}
	return apply(*uid, *gid)
}

// requireExtension avoids sending requests the server did not announce, whose handling is undefined.
func (f *fileSystem) requireExtension(name string) error {
	if _, ok := f.client.HasExtension(name); !ok {
		return backend.Wrap(backend.ErrUnsupported, errors.New("server lacks "+name))
	}
	return nil
}

func (f *fileSystem) Link(ctx context.Context, oldPath, newPath string) error {
	if err := f.requireExtension(extHardlink); err != nil {
		return err
	}
	return f.create(ctx, newPath, func() error { return f.client.Link(oldPath, newPath) })
}

func (f *fileSystem) Rename(ctx context.Context, oldPath, newPath string) error {
	return f.create(ctx, newPath, func() error { return f.client.Rename(oldPath, newPath) })
}

// PosixRename never falls back to deleting newPath first: a failure in between would lose the file.
func (f *fileSystem) PosixRename(ctx context.Context, oldPath, newPath string) error {
	if err := f.requireExtension(extPosixRename); err != nil {
		return err
	}
	return do(ctx, f.conn, func() error { return f.client.PosixRename(oldPath, newPath) })
}

func (f *fileSystem) Open(ctx context.Context, path string, opts backend.OpenOptions) (backend.File, error) {
	if opts.Mode == backend.OpenRead {
		remote, err := await(ctx, func() (*sftp.File, error) { return f.client.Open(path) },
			func(remote *sftp.File) { _ = remote.Close() })
		if err != nil {
			return nil, mapError(f.conn, err)
		}
		return &file{ctx: ctx, conn: f.conn, remote: remote}, nil
	}
	remove := func(remote *sftp.File) {
		_ = remote.Close()
		_ = f.Remove(context.WithoutCancel(ctx), path)
	}
	remote, err := await(ctx, func() (*sftp.File, error) {
		remote, err := f.client.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
		if err != nil {
			return nil, f.explainExists(ctx, path, mapError(f.conn, err))
		}
		// pkg/sftp cannot pass permissions when creating the file, so the server used its umask. Fix
		// them while the file is still empty; a server without chmod has no permissions to protect.
		err = mapError(f.conn, remote.Chmod(os.FileMode(opts.CreatePermissions()&modePermsMask)))
		if err != nil && !errors.Is(err, backend.ErrUnsupported) {
			remove(remote)
			return nil, err
		}
		return remote, nil
	}, remove)
	if err != nil {
		return nil, err
	}
	return &file{ctx: ctx, conn: f.conn, remote: remote}, nil
}

// file adapts sftp.File. The library has no cancellation for transfers, so ctx is checked between calls
// and callers should transfer in chunks.
type file struct {
	ctx    context.Context
	conn   *connection
	remote *sftp.File
}

func (f *file) SupportsOffsetPipeline() bool { return true }

func (f *file) Read(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := f.remote.Read(p)
	if err == io.EOF && n > 0 && len(p) > maxReadPacket {
		// See ReadAt: a short read is not necessarily the end; the next call finds out.
		return n, nil
	}
	return n, readError(f.conn, err)
}

func (f *file) ReadAt(p []byte, off int64) (n int, err error) {
	for {
		if err := f.ctx.Err(); err != nil {
			return n, err
		}
		large := len(p)-n > maxReadPacket
		read, err := f.remote.ReadAt(p[n:], off+int64(n))
		n += read
		// For concurrent requests pkg/sftp takes any short reply for the end of the file, but /proc
		// files and servers with smaller limits also reply short. Only an empty read is conclusive.
		if err != io.EOF || read == 0 || !large {
			return n, readError(f.conn, err)
		}
	}
}

// readError keeps a genuine end of file, which pkg/sftp returns as the bare value. A wrapped io.EOF
// means the transport broke; passing it on would make a truncated read look complete.
func readError(conn *connection, err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	return mapError(conn, err)
}

func (f *file) Write(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := f.remote.Write(p)
	return n, mapError(f.conn, err)
}

func (f *file) WriteAt(p []byte, off int64) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := f.remote.WriteAt(p, off)
	return n, mapError(f.conn, err)
}

func (f *file) Chmod(ctx context.Context, mode uint32) error {
	return do(ctx, f.conn, func() error { return f.remote.Chmod(os.FileMode(mode & modePermsMask)) })
}

func (f *file) Chown(ctx context.Context, uid, gid *int) error {
	return do(ctx, f.conn, func() error { return chown(uid, gid, f.remote.Stat, f.remote.Chown) })
}

func (f *file) Close() error {
	err := backend.CloseBounded(f.remote.Close)
	if err == nil || errors.Is(err, os.ErrClosed) {
		return nil
	}
	return mapError(f.conn, err)
}
