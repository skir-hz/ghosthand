package ssh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// recorder wraps the in-memory SFTP handlers and logs every change in the order the server sees it.
type recorder struct {
	inner sftp.Handlers

	mu         sync.Mutex
	log        []string
	failChmod  error
	readerHook func(io.ReaderAt) io.ReaderAt
	listing    []os.FileInfo
}

func newRecorder() *recorder { return &recorder{inner: sftp.InMemHandler()} }

func (r *recorder) handlers() sftp.Handlers {
	return sftp.Handlers{FileGet: r, FilePut: r, FileCmd: r, FileList: r}
}

func (r *recorder) record(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, fmt.Sprintf(format, args...))
}

func (r *recorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	log := r.log
	r.log = nil
	return log
}

func (r *recorder) Fileread(request *sftp.Request) (io.ReaderAt, error) {
	reader, err := r.inner.FileGet.Fileread(request)
	if err == nil && r.readerHook != nil {
		reader = r.readerHook(reader)
	}
	return reader, err
}

type recordingWriter struct {
	io.WriterAt
	r *recorder
}

func (w recordingWriter) WriteAt(p []byte, off int64) (int, error) {
	w.r.record("write %d@%d", len(p), off)
	return w.WriterAt.WriteAt(p, off)
}

func (r *recorder) Filewrite(request *sftp.Request) (io.WriterAt, error) {
	flags := request.Pflags()
	r.record("open creat=%v excl=%v trunc=%v", flags.Creat, flags.Excl, flags.Trunc)
	writer, err := r.inner.FilePut.Filewrite(request)
	return recordingWriter{writer, r}, err
}

func (r *recorder) Filecmd(request *sftp.Request) error {
	if request.Method == "Setstat" {
		if request.AttrFlags().Permissions {
			r.record("chmod %o", request.Attributes().Mode&0o7777)
		}
		if request.AttrFlags().UidGid {
			r.record("chown %d:%d", request.Attributes().UID, request.Attributes().GID)
		}
		return r.failChmod
	}
	r.record("%s", request.Method)
	return r.inner.FileCmd.Filecmd(request)
}

func (r *recorder) PosixRename(request *sftp.Request) error {
	r.record("PosixRename")
	return r.inner.FileCmd.(sftp.PosixRenameFileCmder).PosixRename(request)
}

type infoList struct{ r *recorder }

func (l infoList) ListAt(out []os.FileInfo, offset int64) (int, error) {
	l.r.record("List")
	if offset >= int64(len(l.r.listing)) {
		return 0, io.EOF
	}
	return copy(out, l.r.listing[offset:]), nil
}

func (r *recorder) Filelist(request *sftp.Request) (sftp.ListerAt, error) {
	if request.Method == "List" && r.listing != nil {
		return infoList{r}, nil
	}
	return r.inner.FileList.Filelist(request)
}

func (r *recorder) Lstat(request *sftp.Request) (sftp.ListerAt, error) {
	return r.inner.FileList.(sftp.LstatFileLister).Lstat(request)
}

func recorded(t *testing.T) (*recorder, *testServer, backend.FileSystem) {
	t.Helper()
	r := newRecorder()
	server, cfg := simple(t, func(s *testServer) { s.sftp = serveMemory(r.handlers()) })
	return r, server, mustOpen(t, cfg).FS()
}

func put(t *testing.T, fs backend.FileSystem, name, content string) {
	t.Helper()
	file, err := fs.Open(t.Context(), name, backend.OpenOptions{Mode: backend.OpenCreateExclusive})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(file, content); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, fs backend.FileSystem, name string) string {
	t.Helper()
	file, err := fs.Open(t.Context(), name, backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCreateExclusiveRestrictsBeforeWriting(t *testing.T) {
	r, _, fs := recorded(t)
	put(t, fs, "/new", "secret")
	if got := r.take(); !slices.Equal(got, []string{"open creat=true excl=true trunc=false", "chmod 600", "write 6@0"}) {
		t.Errorf("server saw %q", got)
	}
	_, err := fs.Open(t.Context(), "/new", backend.OpenOptions{Mode: backend.OpenCreateExclusive})
	if !errors.Is(err, backend.ErrExists) || get(t, fs, "/new") != "secret" {
		t.Errorf("an existing file must be refused and kept: %v", err)
	}

	r.failChmod = sftp.ErrSSHFxPermissionDenied
	_, err = fs.Open(t.Context(), "/leak", backend.OpenOptions{Mode: backend.OpenCreateExclusive, Permissions: 0o640})
	if !errors.Is(err, backend.ErrPermission) {
		t.Errorf("a failed chmod must fail the open: %v", err)
	}
	if log := r.take(); !slices.Contains(log, "chmod 640") || log[len(log)-1] != "Remove" {
		t.Errorf("the unprotected file was not removed: %q", log)
	}
	if _, err := fs.Lstat(t.Context(), "/leak"); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("/leak: %v", err)
	}
	r.failChmod = sftp.ErrSSHFxOpUnsupported
	put(t, fs, "/nochmod", "x")
}

func TestRenameSemantics(t *testing.T) {
	r, _, fs := recorded(t)
	ctx := t.Context()
	put(t, fs, "/old", "old")
	put(t, fs, "/new", "new")
	r.take()
	for name, op := range map[string]func() error{
		"Rename": func() error { return fs.Rename(ctx, "/new", "/old") },
		"Link":   func() error { return fs.Link(ctx, "/new", "/old") },
		"Mkdir":  func() error { return fs.Mkdir(ctx, "/old") },
	} {
		if err := op(); !errors.Is(err, backend.ErrExists) || get(t, fs, "/old") != "old" {
			t.Errorf("%s onto an existing path: %v", name, err)
		}
	}
	r.take()
	if err := fs.PosixRename(ctx, "/new", "/old"); err != nil || get(t, fs, "/old") != "new" {
		t.Errorf("PosixRename: %v", err)
	}
	if got := r.take(); !slices.Equal(got, []string{"PosixRename"}) {
		t.Errorf("replacing must be one request, got %q", got)
	}
	if err := fs.Rename(ctx, "/missing", "/x"); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("missing source: %v", err)
	}
}

func TestMissingExtensions(t *testing.T) {
	// The announced extensions are a global of the server library, so this test must not be parallel.
	if err := sftp.SetSFTPExtensions(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sftp.SetSFTPExtensions(extPosixRename, extHardlink) })
	r, _, fs := recorded(t)
	put(t, fs, "/a", "a")
	put(t, fs, "/b", "b")
	r.take()
	for _, op := range []func(context.Context, string, string) error{fs.PosixRename, fs.Link} {
		if err := op(t.Context(), "/a", "/b"); !errors.Is(err, backend.ErrUnsupported) {
			t.Errorf("got %v", err)
		}
	}
	if log := r.take(); len(log) != 0 || get(t, fs, "/b") != "b" {
		t.Errorf("unsupported operations must not touch anything: %q", log)
	}
}

func TestRemoveNeverDeletesDirectories(t *testing.T) {
	r, _, fs := recorded(t)
	ctx := t.Context()
	if err := fs.Mkdir(ctx, "/dir"); err != nil {
		t.Fatal(err)
	}
	r.take()
	err := fs.Remove(ctx, "/dir")
	wantCode(t, err, backend.ErrIO, errs.IOError)
	if isDir, err := fs.IsDir(ctx, "/dir"); !isDir || err != nil || len(r.take()) != 0 {
		t.Errorf("the directory must stay untouched: %v, %v", isDir, err)
	}
	put(t, fs, "/file", "")
	if err := fs.Remove(ctx, "/file"); err != nil {
		t.Error(err)
	}
	wantCode(t, fs.Remove(ctx, "/file"), backend.ErrNotFound, errs.PathNotFound)
	if err := fs.Rmdir(ctx, "/dir"); err != nil {
		t.Error(err)
	}
}

func TestChownKeepsUnsetID(t *testing.T) {
	r, _, fs := recorded(t)
	put(t, fs, "/f", "")
	attrs, err := fs.Stat(t.Context(), "/f")
	if err != nil {
		t.Fatal(err)
	}
	r.take()
	uid := 12
	if err := fs.Chown(t.Context(), "/f", &uid, nil); err != nil {
		t.Error(err)
	}
	if err := fs.Chown(t.Context(), "/f", nil, nil); err != nil {
		t.Error(err)
	}
	if got := r.take(); !slices.Equal(got, []string{fmt.Sprintf("chown 12:%d", attrs.GID)}) {
		t.Errorf("server saw %q", got)
	}
}

type fakeInfo struct {
	name string
	mode os.FileMode
}

func (i fakeInfo) Name() string       { return i.name }
func (i fakeInfo) Size() int64        { return 5 }
func (i fakeInfo) Mode() os.FileMode  { return i.mode }
func (i fakeInfo) ModTime() time.Time { return time.Unix(1700000000, 0) }
func (i fakeInfo) IsDir() bool        { return i.mode.IsDir() }
func (i fakeInfo) Sys() any           { return nil }

func TestScanDir(t *testing.T) {
	r, _, fs := recorded(t)
	ctx := t.Context()
	r.listing = []os.FileInfo{
		fakeInfo{".", os.ModeDir}, fakeInfo{"..", os.ModeDir}, fakeInfo{"bad\xff", 0}, fakeInfo{"a/b", 0},
		fakeInfo{"dir", os.ModeDir | 0o755}, fakeInfo{"link", os.ModeSymlink | 0o777}, fakeInfo{"中文", 0o640},
	}
	const total = 5000
	for i := range total {
		r.listing = append(r.listing, fakeInfo{fmt.Sprintf("f%05d", i), 0o600})
	}
	entries, skipped, err := fs.ScanDir(ctx, []byte("/"), 0)
	if err != nil || len(entries) != total+3 || skipped != 2 {
		t.Fatalf("full scan: %d entries, %d skipped, %v", len(entries), skipped, err)
	}
	want := backend.FileAttrs{Type: backend.Regular, Size: 5, HasSize: true, Mode: 0o640, HasMode: true, MTime: 1700000000, HasMTime: true}
	if got := entries[2]; string(got.RawName) != "中文" || got.Attrs != want {
		t.Errorf("entry %q %+v", got.RawName, got.Attrs)
	}
	if entries[0].Attrs.Type != backend.Directory || entries[1].Attrs.Type != backend.Symlink {
		t.Errorf("types %v %v", entries[0].Attrs.Type, entries[1].Attrs.Type)
	}
	full := len(r.take())
	for limit, count := range map[int]int{1: 2, 3: 4, 200: 201, total + 3: total + 3} {
		entries, _, err := fs.ScanDir(ctx, []byte("/"), limit)
		if err != nil || len(entries) != count {
			t.Errorf("limit %d: %d entries, %v", limit, len(entries), err)
		}
		// Stopping early must save requests, not just drop entries.
		if requests := len(r.take()); limit <= 200 && requests > full/10 {
			t.Errorf("limit %d still took %d of %d requests", limit, requests, full)
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := fs.ScanDir(canceled, []byte("/"), 0); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled scan: %v", err)
	}
	r.listing = nil
	if _, _, err := fs.ScanDir(ctx, []byte("/missing"), 0); !errors.Is(err, backend.ErrNotFound) {
		t.Errorf("missing directory: %v", err)
	}
	if entries, _, err := fs.ScanDir(ctx, []byte("/"), 0); err != nil || len(entries) != 0 {
		t.Errorf("the scanner must survive a failed request: %v, %v", entries, err)
	}
}

func TestScanDirCancelMidway(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	r := newRecorder()
	blocking := true
	server, cfg := simple(t, func(s *testServer) {
		serve := serveMemory(r.handlers())
		s.sftp = func(channel io.ReadWriteCloser) error {
			s.mu.Lock()
			block := blocking && len(s.log) == 1 // The second SFTP channel is the first scanner.
			s.log = append(s.log, "sftp")
			s.mu.Unlock()
			if block {
				close(entered)
				<-release
			}
			return serve(channel)
		}
	})
	fs := mustOpen(t, cfg).FS()
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-entered
		cancel()
	}()
	if _, _, err := fs.ScanDir(ctx, []byte("/"), 0); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	close(release)
	if _, _, err := fs.ScanDir(t.Context(), []byte("/"), 0); err != nil || server.accepted() != 1 {
		t.Errorf("the next scan must work on the same connection: %v", err)
	}
}

func TestCloseReleasesTheScanner(t *testing.T) {
	for _, scanning := range []bool{false, true} {
		t.Run(fmt.Sprintf("scanning=%v", scanning), func(t *testing.T) {
			var started, active atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			server, cfg := simple(t, func(s *testServer) {
				serve := s.sftp
				s.sftp = func(channel io.ReadWriteCloser) error {
					active.Add(1)
					defer active.Add(-1)
					if started.Add(1) == 2 { // The scanner uses the second channel.
						close(entered)
						<-release
					}
					return serve(channel)
				}
			})
			fs := mustOpen(t, cfg).FS()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _, _ = fs.ScanDir(t.Context(), []byte("/"), 0)
			}()
			<-entered
			if !scanning {
				close(release)
				<-done
			}
			begin := time.Now()
			if err := fs.Close(); err != nil || time.Since(begin) > backend.CloseTimeout/2 {
				t.Errorf("Close: %v after %v", err, time.Since(begin))
			}
			if scanning {
				close(release)
				<-done
			}
			eventually(t, "both SFTP channels to close", func() bool { return active.Load() == 0 })
			if server.open() != 1 {
				t.Error("closing the file system must not close the connection")
			}
			if _, _, err := fs.ScanDir(t.Context(), []byte("/"), 0); !errors.Is(err, backend.ErrConnectionLost) || started.Load() != 2 {
				t.Errorf("a closed file system must not open a new scanner: %v", err)
			}
		})
	}
}

// failAfter accepts a number of writes and then fails like a closed channel.
type failAfter int

func (w *failAfter) Write(p []byte) (int, error) {
	if *w == 0 {
		return 0, io.EOF
	}
	*w--
	return len(p), nil
}

func TestScanReportsABrokenChannelOverAStatus(t *testing.T) {
	var replies []byte
	reply := func(kind byte, id, value uint32, extra ...byte) {
		body := binary.BigEndian.AppendUint32([]byte{kind}, id)
		body = append(binary.BigEndian.AppendUint32(body, value), extra...)
		replies = append(binary.BigEndian.AppendUint32(replies, uint32(len(body))), body...)
	}
	reply(fxpHandle, 1, 1, 'h')
	reply(fxpStatus, 2, fxPermissionDenied)
	for writes, wantStatus := range map[failAfter]bool{2: false, 3: true} {
		s := &dirScanner{in: &writes, out: bufio.NewReader(bytes.NewReader(replies))}
		_, err := s.scan(t.Context(), []byte("/"), 0)
		var status statusError
		if err == nil || errors.As(err, &status) != wantStatus {
			t.Errorf("status %v: got %v", wantStatus, err)
		}
	}
}

// shortReader answers with at most 1000 bytes per request, like /proc files and some servers do.
type shortReader struct{ io.ReaderAt }

func (r shortReader) ReadAt(p []byte, off int64) (int, error) {
	return r.ReaderAt.ReadAt(p[:min(len(p), 1000)], off)
}

type droppingReader struct {
	io.ReaderAt
	server *testServer
}

func (r droppingReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= 64*1024 {
		r.server.dropAll()
	}
	return r.ReaderAt.ReadAt(p, off)
}

func TestReadIntegrity(t *testing.T) {
	r, server, fs := recorded(t)
	content := strings.Repeat("0123456789abcdef", 20_000)
	put(t, fs, "/big", content)

	file, err := fs.Open(t.Context(), "/big", backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100_000)
	if n, err := file.ReadAt(buf, 5); n != len(buf) || err != nil || string(buf) != content[5:5+len(buf)] {
		t.Errorf("ReadAt: %d, %v", n, err)
	}
	if n, err := file.ReadAt(buf, int64(len(content)-10)); n != 10 || err != io.EOF {
		t.Errorf("ReadAt across the end: %d, %v", n, err)
	}
	_ = file.Close()

	r.readerHook = func(inner io.ReaderAt) io.ReaderAt { return shortReader{inner} }
	file, err = fs.Open(t.Context(), "/big", backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := io.CopyBuffer(struct{ io.Writer }{&out}, struct{ io.Reader }{file}, buf); err != nil || out.String() != content {
		t.Errorf("short replies truncated the file: %d of %d bytes, %v", out.Len(), len(content), err)
	}
	if n, err := file.ReadAt(buf, 0); n != len(buf) || err != nil {
		t.Errorf("ReadAt with short replies: %d, %v", n, err)
	}
	_ = file.Close()

	// A broken transport must not look like the end of the file.
	r.readerHook = func(inner io.ReaderAt) io.ReaderAt { return droppingReader{inner, server} }
	file, err = fs.Open(t.Context(), "/big", backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(file)
	if !errors.Is(err, backend.ErrConnectionLost) || errors.Is(err, io.EOF) {
		t.Errorf("got %v", err)
	}
}

func TestOpenContextBoundsTransfers(t *testing.T) {
	_, _, fs := recorded(t)
	put(t, fs, "/f", "content")
	ctx, cancel := context.WithCancel(t.Context())
	file, err := fs.Open(ctx, "/f", backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := file.Read(make([]byte, 1)); !errors.Is(err, context.Canceled) {
		t.Errorf("Read: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Errorf("Close must still release the handle: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := fs.Open(ctx, "/f", backend.OpenOptions{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Open: %v", err)
	}
}

// TestRealFiles runs against the disk-backed server, whose behavior comes from the operating system.
func TestRealFiles(t *testing.T) {
	_, cfg := simple(t, func(s *testServer) { s.sftp = serveDisk })
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The server names Windows paths "/C:/...".
	cfg.Root = path.Join("/", filepath.ToSlash(dir))
	session := mustOpen(t, cfg)
	fs, ctx := session.FS(), t.Context()
	if session.Root() != cfg.Root {
		t.Errorf("Root %q, want %q", session.Root(), cfg.Root)
	}
	target, temp := path.Join(cfg.Root, "target"), path.Join(cfg.Root, "temp")
	put(t, fs, target, "old")
	content := strings.Repeat("新内容", 100_000)
	put(t, fs, temp, content)
	attrs, err := fs.Stat(ctx, temp)
	if err != nil || attrs.Type != backend.Regular || attrs.Size != int64(len(content)) {
		t.Errorf("Stat: %+v, %v", attrs, err)
	}
	if runtime.GOOS != "windows" {
		if attrs.Mode != 0o600 {
			t.Errorf("mode %o, want 600", attrs.Mode)
		}
		if err := fs.Chmod(ctx, temp, 0o4750); err != nil {
			t.Error(err)
		}
		if attrs, err = fs.Stat(ctx, temp); err != nil || attrs.Mode != 0o4750 {
			t.Errorf("mode %o, %v; want 4750", attrs.Mode, err)
		}
	}
	if err := fs.Rename(ctx, temp, target); !errors.Is(err, backend.ErrExists) {
		t.Errorf("Rename must not overwrite: %v", err)
	}
	if err := fs.PosixRename(ctx, temp, target); err != nil || get(t, fs, target) != content {
		t.Errorf("PosixRename: %v", err)
	}
	entries, skipped, err := fs.ScanDir(ctx, []byte(cfg.Root), 0)
	if err != nil || skipped != 0 || len(entries) != 1 || string(entries[0].RawName) != "target" {
		t.Errorf("ScanDir: %v, %d, %v", entries, skipped, err)
	}

	for _, root := range []string{target, path.Join(cfg.Root, "missing")} {
		cfg.Root = root
		_, err := open(t, cfg)
		wantCode(t, err, backend.ErrNotFound, errs.PathNotFound)
	}
}
