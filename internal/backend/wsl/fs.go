package wsl

import (
	"context"
	"io"
	"sync"

	"github.com/skir-hz/ghosthand/internal/backend"
)

// attrsReply mirrors _stat_info in wsl_fs.py. Missing and null fields stay nil.
type attrsReply struct {
	Type        int      `json:"type"`
	Size        *int64   `json:"size"`
	Permissions *uint32  `json:"permissions"`
	UID         *uint32  `json:"uid"`
	GID         *uint32  `json:"gid"`
	User        *string  `json:"user"`
	Group       *string  `json:"group"`
	MTime       *float64 `json:"mtime"`
}

func optional[T any](value *T) (out T, ok bool) {
	if value == nil {
		return out, false
	}
	return *value, true
}

func (r attrsReply) attrs() (out backend.FileAttrs) {
	out.Type = backend.FileType(r.Type) // Same numbers on both sides.
	out.Size, out.HasSize = optional(r.Size)
	out.Mode, out.HasMode = optional(r.Permissions)
	out.UID, out.HasUID = optional(r.UID)
	out.GID, out.HasGID = optional(r.GID)
	out.User, out.HasUser = optional(r.User)
	out.Group, out.HasGroup = optional(r.Group)
	out.MTime, out.HasMTime = optional(r.MTime)
	return out
}

// ask is call with a typed reply.
func ask[T any](ctx context.Context, a *agent, request map[string]any) (T, error) {
	reply := new(T)
	if _, err := a.call(ctx, request, nil, reply); err != nil {
		var zero T
		return zero, err
	}
	return *reply, nil
}

func (a *agent) do(ctx context.Context, request map[string]any) error {
	_, err := a.call(ctx, request, nil, nil)
	return err
}

func (a *agent) Realpath(ctx context.Context, path string) (string, error) {
	reply, err := ask[struct {
		Path string `json:"path"`
	}](ctx, a, map[string]any{"op": "realpath", "path": path})
	return reply.Path, err
}

func (a *agent) Stat(ctx context.Context, path string) (backend.FileAttrs, error) {
	return a.stat(ctx, "stat", path)
}

func (a *agent) Lstat(ctx context.Context, path string) (backend.FileAttrs, error) {
	return a.stat(ctx, "lstat", path)
}

func (a *agent) stat(ctx context.Context, op, path string) (backend.FileAttrs, error) {
	reply, err := ask[attrsReply](ctx, a, map[string]any{"op": op, "path": path})
	if err != nil {
		return backend.FileAttrs{}, err
	}
	return reply.attrs(), nil
}

func (a *agent) IsDir(ctx context.Context, path string) (bool, error) {
	return a.test(ctx, "isdir", path)
}

func (a *agent) IsFile(ctx context.Context, path string) (bool, error) {
	return a.test(ctx, "isfile", path)
}

func (a *agent) test(ctx context.Context, op, path string) (bool, error) {
	reply, err := ask[struct {
		Value bool `json:"value"`
	}](ctx, a, map[string]any{"op": op, "path": path})
	return reply.Value, err
}

func (a *agent) Readlink(ctx context.Context, path string) (string, error) {
	reply, err := ask[struct {
		Target string `json:"target"`
	}](ctx, a, map[string]any{"op": "readlink", "path": path})
	return reply.Target, err
}

func (a *agent) ScanDir(ctx context.Context, rawPath []byte, maxEntries int) ([]backend.DirEntry, int, error) {
	request := map[string]any{"op": "scandir"}
	if maxEntries > 0 {
		request["max_entries"] = maxEntries
	}
	var reply struct {
		Entries []struct {
			attrsReply
			Name []byte `json:"name_b64"`
		} `json:"entries"`
		Skipped int `json:"skipped_entries"`
	}
	if _, err := a.call(ctx, request, rawPath, &reply); err != nil {
		return nil, 0, err
	}
	entries := make([]backend.DirEntry, 0, len(reply.Entries))
	for _, entry := range reply.Entries {
		if backend.IsDotEntry(entry.Name) {
			continue
		}
		// The agent only filters names itself when max_entries is set.
		if !backend.ValidEntryName(entry.Name) {
			reply.Skipped++
			continue
		}
		entries = append(entries, backend.DirEntry{RawName: entry.Name, Attrs: entry.attrs()})
	}
	return entries, reply.Skipped, nil
}

func (a *agent) Mkdir(ctx context.Context, path string) error {
	return a.do(ctx, map[string]any{"op": "mkdir", "path": path})
}

func (a *agent) Rmdir(ctx context.Context, path string) error {
	return a.do(ctx, map[string]any{"op": "rmdir", "path": path})
}

// Remove is a plain unlink, which the kernel refuses for directories.
func (a *agent) Remove(ctx context.Context, path string) error {
	return a.do(ctx, map[string]any{"op": "remove", "path": path})
}

func (a *agent) Chmod(ctx context.Context, path string, mode uint32) error {
	return a.do(ctx, map[string]any{"op": "chmod", "path": path, "mode": mode})
}

func (a *agent) Chown(ctx context.Context, path string, uid, gid *int) error {
	return a.do(ctx, map[string]any{"op": "chown", "path": path, "uid": uid, "gid": gid})
}

func (a *agent) Link(ctx context.Context, oldPath, newPath string) error {
	return a.do(ctx, map[string]any{"op": "link", "src": oldPath, "dst": newPath})
}

func (a *agent) Rename(ctx context.Context, oldPath, newPath string) error {
	return a.do(ctx, map[string]any{"op": "rename", "src": oldPath, "dst": newPath})
}

func (a *agent) PosixRename(ctx context.Context, oldPath, newPath string) error {
	return a.do(ctx, map[string]any{"op": "posix_rename", "src": oldPath, "dst": newPath})
}

func (a *agent) Open(ctx context.Context, path string, opts backend.OpenOptions) (backend.File, error) {
	request := map[string]any{"op": "open", "path": path, "mode": "rb"}
	if opts.Mode == backend.OpenCreateExclusive {
		request["mode"], request["permissions"] = "xb", opts.CreatePermissions()
	}
	reply, err := ask[struct {
		Handle int `json:"fh"`
	}](ctx, a, request)
	if err != nil {
		return nil, err
	}
	return &file{ctx: ctx, agent: a, handle: reply.Handle}, nil
}

// file is a handle inside the agent. It tracks its own read position, because a read at an offset moves
// the position in the agent, which ReadAt must not do.
type file struct {
	ctx    context.Context
	agent  *agent
	handle int

	mu     sync.Mutex
	offset int64
	closed bool
}

// SupportsOffsetPipeline is false: requests are serialized on one local pipe, so there is no round trip
// to hide, and the agent can only write sequentially.
func (f *file) SupportsOffsetPipeline() bool { return false }

func (f *file) Read(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, err := f.readChunk(p, f.offset)
	f.offset += int64(n)
	return n, err
}

func (f *file) ReadAt(p []byte, off int64) (n int, err error) {
	for err = f.ctx.Err(); n < len(p) && err == nil; {
		var read int
		read, err = f.readChunk(p[n:], off+int64(n))
		n += read
	}
	return n, err
}

func (f *file) readChunk(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, f.ctx.Err()
	}
	size := min(len(p), ioChunk)
	data, err := f.agent.call(f.ctx, map[string]any{"op": "read", "fh": f.handle, "offset": off, "size": size}, nil, nil)
	if err != nil {
		return 0, err
	}
	if len(data) == 0 {
		return 0, io.EOF
	}
	return copy(p, data), nil
}

func (f *file) Write(p []byte) (written int, err error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	for len(p) > written {
		chunk := p[written:min(len(p), written+ioChunk)]
		var reply struct {
			Written int `json:"written"`
		}
		if _, err := f.agent.call(f.ctx, map[string]any{"op": "write", "fh": f.handle}, chunk, &reply); err != nil {
			return written, err
		}
		written += min(reply.Written, len(chunk))
		if reply.Written != len(chunk) {
			return written, backend.Wrap(backend.ErrIO, io.ErrShortWrite)
		}
	}
	return written, nil
}

func (f *file) WriteAt([]byte, int64) (int, error) {
	return 0, backend.Wrap(backend.ErrUnsupported, nil)
}

func (f *file) Chmod(ctx context.Context, mode uint32) error {
	return f.agent.do(ctx, map[string]any{"op": "fchmod", "fh": f.handle, "mode": mode})
}

func (f *file) Chown(ctx context.Context, uid, gid *int) error {
	return f.agent.do(ctx, map[string]any{"op": "fchown", "fh": f.handle, "uid": uid, "gid": gid})
}

// Close releases the handle even after the context of the file was canceled; otherwise the persistent
// agent would leak it.
func (f *file) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || f.agent.isClosed() {
		return nil
	}
	f.closed = true
	ctx, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), backend.CloseTimeout)
	defer cancel()
	return f.agent.do(ctx, map[string]any{"op": "close_fh", "fh": f.handle})
}
