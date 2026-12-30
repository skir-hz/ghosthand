package ops

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

func localFile(t *testing.T, content string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "local file")
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

// payload is binary data in which every part is different.
func payload(size int) string {
	var out bytes.Buffer
	for i := 0; out.Len() < size; i++ {
		fmt.Fprintf(&out, "\x00\xff\r\n%d", i)
	}
	return out.String()[:size]
}

// recordEvents returns a context and the events that were sent to it.
func recordEvents(t *testing.T) (context.Context, *[]map[string]any) {
	var mu sync.Mutex
	var got []map[string]any
	return events.WithSink(t.Context(), func(event map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, event)
	}), &got
}

func wantFinalEvent(t *testing.T, name string, got []map[string]any, op string, size int) {
	t.Helper()
	if size == 0 {
		if len(got) != 0 {
			t.Errorf("%s: events %v", name, got)
		}
		return
	}
	if len(got) == 0 {
		t.Errorf("%s: no events", name)
		return
	}
	last := got[len(got)-1]
	last["elapsed_ms"] = 0
	want := fmt.Sprintf(`{"bytes_transferred":%d,"elapsed_ms":0,"event":"transfer_progress","final":true,"op":"%s","total_bytes":%d}`, size, op, size)
	if text := toJSON(last); text != want {
		t.Errorf("%s: %s", name, text)
	}
}

func TestPush(t *testing.T) {
	r := newRemote(t, nil)
	for _, size := range []int{0, 1, fileChunkSize, fileChunkSize + 1, 9*fileChunkSize + 4321} {
		content := payload(size)
		local := localFile(t, content)
		ctx, got := recordEvents(t)
		result, err := r.Push(ctx, PushRequest{LocalPath: local, Path: fmt.Sprintf("new/%d.bin", size)})
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		wantKeys(t, result, "local_path", "bytes_transferred", "sha256", "atomic_method")
		node := r.FS.Get(result.Path)
		if string(node.Data) != content || node.Mode != 0o644 || result.SHA256 != digestOf(content) || result.BytesTransferred != int64(size) ||
			result.LocalPath != local || result.AtomicMethod != "rename" {
			t.Errorf("%d bytes: %s, mode %v, %d bytes arrived", size, toJSON(result), node.Mode, len(node.Data))
		}
		wantFinalEvent(t, "push", *got, "push", size)
	}
	r.wantNoTemp(t, "push")

	local := localFile(t, "new")
	r.FS.Add("/srv/app/a", sshtest.Node{Mode: 0o700, Data: []byte("old"), UID: 3, GID: 4})
	push := func(change func(*PushRequest)) (*PushResult, error) {
		request := PushRequest{LocalPath: local, Path: "a"}
		change(&request)
		return r.Push(t.Context(), request)
	}
	if got, err := push(func(*PushRequest) {}); err != nil || got.AtomicMethod != "posix_rename" || r.FS.Get("/srv/app/a").Mode != 0o700 {
		t.Errorf("overwriting is the default: %v", err)
	}
	if _, err := push(func(q *PushRequest) { q.Mode = intp(0o4711) }); err != nil || r.FS.Get("/srv/app/a").Mode != 0o711|os.ModeSetuid || r.FS.Get("/srv/app/a").UID != 3 {
		t.Errorf("mode of an existing file: %v, %+v", err, r.FS.Get("/srv/app/a"))
	}
	if _, err := push(func(q *PushRequest) { q.Path, q.Mode = "b", intp(0) }); err != nil || r.FS.Get("/srv/app/b").Mode != 0 {
		t.Errorf("mode of a new file: %v", err)
	}
	if got, err := push(func(q *PushRequest) { q.Path, q.CreateOnly = "c", true }); err != nil || got.AtomicMethod != "hardlink" {
		t.Errorf("create only: %v", err)
	}
	_, err := push(func(q *PushRequest) { q.CreateOnly = true })
	wantError(t, "create only", err, errs.TargetExists, "/srv/app/a")
	r.wantNoTemp(t, "push")
}

func TestPushWithDigest(t *testing.T) {
	r := newRemote(t, nil)
	local := localFile(t, "new")
	push := func(name, digest string) error {
		_, err := r.Push(t.Context(), PushRequest{LocalPath: local, Path: name, ExpectedSHA256: &digest})
		return err
	}
	r.FS.File("/srv/app/a", "old")
	r.stat = reply(strings.ToUpper(digestOf("old"))+"  -\n", 0)
	if err := push("a", digestOf("old")); err != nil || len(r.FS.Opened()) != 0 {
		t.Errorf("digest from the target: %v, read %q", err, r.FS.Opened())
	}
	if commands := r.Commands(); len(commands) != 1 || !strings.HasSuffix(commands[0], " _ /srv/app/a") || strings.Contains(commands[0], "GH_USER") {
		t.Errorf("commands %q", commands)
	}
	for name, answer := range map[string]func(*sshtest.Command) int{"no command": nil, "garbage": reply("sha256sum: what?\n", 0)} {
		r.FS.File("/srv/app/a", "old")
		r.stat = answer
		if err := push("a", digestOf("old")); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, current := range map[string]string{"a": `"` + digestOf("new") + `"`, "gone": "null", "gone/a": "null", "gone/x/a": "null"} {
		err := push(name, digestOf("old"))
		wantError(t, name, err, errs.SHA256Conflict, "/srv/app/"+name)
		if public, _ := errs.As(err); toJSON(public.Details["current_sha256"]) != current {
			t.Errorf("%s: %s", name, toJSON(err))
		}
	}
	if r.FS.Get("/srv/app/gone") != nil {
		t.Error("a directory was created")
	}
}

// parallel counts how many calls run at the same time. The first few wait for each other.
type parallel struct{ running, most atomic.Int32 }

func (p *parallel) enter() func() {
	now := p.running.Add(1)
	for {
		most := p.most.Load()
		if now <= most || p.most.CompareAndSwap(most, now) {
			break
		}
	}
	for deadline := time.Now().Add(2 * time.Second); p.most.Load() < transferSlots && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	return func() { p.running.Add(-1) }
}

func TestTransfersUseAllSlots(t *testing.T) {
	r := newRemote(t, nil)
	var reads, writes parallel
	r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem {
		return fileHooks{
			FileSystem: fs,
			readAt: func(file backend.File, p []byte, off int64) (int, error) {
				defer reads.enter()()
				time.Sleep(time.Duration(6-off/fileChunkSize%6) * time.Millisecond) // Later chunks arrive first.
				return file.ReadAt(p, off)
			},
			writeAt: func(file backend.File, p []byte, off int64) (int, error) {
				defer writes.enter()()
				return file.WriteAt(p, off)
			},
		}
	})
	content := payload(20*fileChunkSize + 99)
	if _, err := r.Push(t.Context(), PushRequest{LocalPath: localFile(t, content), Path: "big"}); err != nil || string(r.FS.Get("/srv/app/big").Data) != content {
		t.Fatalf("push: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "big")
	got, err := r.Pull(t.Context(), "big", dest, false)
	if err != nil || got.SHA256 != digestOf(content) {
		t.Fatalf("pull: %v", err)
	}
	wantLocal(t, "pull", dest, content)
	if reads.most.Load() != transferSlots || writes.most.Load() != transferSlots {
		t.Errorf("%d reads, %d writes at the same time", reads.most.Load(), writes.most.Load())
	}
}

func wantLocal(t *testing.T, name, file, content string) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil || string(data) != content {
		t.Errorf("%s: %d bytes, %v; want %d bytes", name, len(data), err, len(content))
	}
	wantNoLocalTemp(t, name, filepath.Dir(file))
}

func wantNoLocalTemp(t *testing.T, name, dir string) {
	t.Helper()
	if left, _ := filepath.Glob(filepath.Join(dir, ".ghosthand-pull-*")); len(left) != 0 {
		t.Errorf("%s: %q is left", name, left)
	}
}

func TestPull(t *testing.T) {
	r := newRemote(t, nil)
	dir := t.TempDir()
	for _, size := range []int{0, 1, fileChunkSize, fileChunkSize + 1, 9*fileChunkSize + 4321} {
		content := payload(size)
		r.FS.File("/srv/app/a.bin", content)
		dest := filepath.Join(dir, "new", fmt.Sprint(size))
		ctx, got := recordEvents(t)
		result, err := r.Pull(ctx, "./a.bin", dest, false)
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		wantKeys(t, result, "local_path", "bytes_transferred", "sha256")
		if result.SHA256 != digestOf(content) || result.BytesTransferred != int64(size) || result.LocalPath != dest || result.Path != "/srv/app/a.bin" {
			t.Errorf("%d bytes: %s", size, toJSON(result))
		}
		wantLocal(t, "pull", dest, content)
		wantFinalEvent(t, "pull", *got, "pull", size)
	}
}

func TestPullOfChangingFile(t *testing.T) {
	r := newRemote(t, nil)
	dest := filepath.Join(t.TempDir(), "a")
	for name, tc := range map[string]struct {
		before, now int64 // Size when the transfer starts and ends.
	}{
		"small grows": {1, 100}, "small becomes empty": {100, 0}, "small becomes big": {10, 5*fileChunkSize + 7},
		"grows": {3 * fileChunkSize, 4*fileChunkSize + 777}, "grows by chunks": {3*fileChunkSize - 5, 12*fileChunkSize - 5},
		"shrinks": {10 * fileChunkSize, fileChunkSize + 12345}, "shrinks to a chunk": {10 * fileChunkSize, 2 * fileChunkSize}, "becomes empty": {10 * fileChunkSize, 0},
	} {
		content := payload(int(tc.now))
		r.FS.Add("/srv/app/a", sshtest.Node{Mode: 0o644, Data: []byte(content), Size: &tc.before})
		ctx, got := recordEvents(t)
		result, err := r.Pull(ctx, "a", dest, true)
		if err != nil || result.BytesTransferred != tc.now || result.SHA256 != digestOf(content) {
			t.Errorf("%s: %v, %s", name, err, toJSON(result))
		}
		wantLocal(t, name, dest, content)
		if tc.now > 0 {
			last := (*got)[len(*got)-1]
			if last["total_bytes"] != max(tc.before, tc.now) || last["bytes_transferred"] != tc.now {
				t.Errorf("%s: %v", name, last)
			}
		}
	}
}

// slowFile has only as many bytes as end says. Reads behind the first chunk take a while.
type slowFile struct {
	backend.File
	end     int64
	failAt  int64 // Offset of a read that fails, or -1.
	running atomic.Int32
	started chan struct{} // Receives a value for each slow read.
	release chan struct{} // Lets the slow reads end.
}

func (f *slowFile) ReadAt(p []byte, off int64) (int, error) {
	f.running.Add(1)
	defer f.running.Add(-1)
	if off == f.failAt {
		return 0, backend.Wrap(backend.ErrIO, nil)
	}
	if off >= fileChunkSize {
		f.started <- struct{}{}
		<-f.release
	}
	n := max(0, min(int64(len(p)), f.end-off))
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

func TestDownloadWaitsForItsReads(t *testing.T) {
	const size = 10 * fileChunkSize
	broken := errors.New("disk full")
	for name, tc := range map[string]struct {
		end, failAt int64
		writeErr    error
		wantErr     error
		writes      int
	}{
		"shrinks":     {end: 5, failAt: -1, writes: 1},
		"empty":       {end: 0, failAt: -1},
		"read fails":  {end: size, failAt: 0, wantErr: backend.ErrIO},
		"write fails": {end: size, failAt: -1, writeErr: broken, wantErr: broken, writes: 1},
		"unchanged":   {end: size, failAt: -1, writes: 10},
	} {
		file := &slowFile{end: tc.end, failAt: tc.failAt, started: make(chan struct{}, 100), release: make(chan struct{})}
		go func() {
			for range transferSlots - 1 {
				<-file.started
			}
			time.Sleep(20 * time.Millisecond) // By now, the download has seen the first chunk.
			close(file.release)
		}()
		writes := 0
		err := downloadPipelined(t.Context(), file, size, func(chunk []byte) error {
			writes++
			if len(chunk) == 0 {
				t.Errorf("%s: empty write", name)
			}
			return tc.writeErr
		})
		if !errors.Is(err, tc.wantErr) || writes != tc.writes {
			t.Errorf("%s: %v after %d writes", name, err, writes)
		}
		if running := file.running.Load(); running != 0 {
			t.Errorf("%s: %d reads are still running", name, running)
		}
	}

	file := &slowFile{end: size, failAt: -1, started: make(chan struct{}, 100), release: make(chan struct{})}
	defer close(file.release)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-file.started; cancel() }()
	begin := time.Now()
	err := downloadPipelined(ctx, file, size, func([]byte) error { return nil })
	if !errors.Is(err, context.Canceled) || time.Since(begin) > cleanupTimeout/2 {
		t.Errorf("canceled: %v after %v", err, time.Since(begin))
	}
}

func TestPullCanceledAtTheEnd(t *testing.T) {
	r := newRemote(t, nil)
	const size = 3 * fileChunkSize
	r.FS.File("/srv/app/a", payload(size))
	recording, got := recordEvents(t)
	ctx, cancel := context.WithCancel(recording)
	defer cancel()
	r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem {
		return fileHooks{FileSystem: fs, onClose: cancel} // All content has arrived by then.
	})
	dir := t.TempDir()
	if _, err := r.Pull(ctx, "a", filepath.Join(dir, "a"), false); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 || len(*got) != 0 {
		t.Errorf("files %v, events %v", left, *got)
	}
}

func TestPullWithShortReads(t *testing.T) {
	r := newRemote(t, nil)
	content := payload(4*fileChunkSize + 5)
	r.FS.File("/srv/app/a", content)
	r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem {
		return fileHooks{FileSystem: fs, readAt: func(file backend.File, p []byte, off int64) (int, error) {
			n, err := file.ReadAt(p[:min(len(p), 100_000)], off)
			if n > 0 {
				err = nil
			}
			return n, err
		}}
	})
	dest := filepath.Join(t.TempDir(), "a")
	if _, err := r.Pull(t.Context(), "a", dest, false); err != nil {
		t.Fatal(err)
	}
	wantLocal(t, "short reads", dest, content)
}

func TestSequentialTransfers(t *testing.T) {
	r := newRemote(t, nil)
	r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem { return fileHooks{FileSystem: fs, sequential: true} })
	content := payload(3*fileChunkSize + 5)
	if _, err := r.Push(t.Context(), PushRequest{LocalPath: localFile(t, content), Path: "a"}); err != nil || string(r.FS.Get("/srv/app/a").Data) != content {
		t.Errorf("push: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "a")
	if _, err := r.Pull(t.Context(), "a", dest, false); err != nil {
		t.Fatal(err)
	}
	wantLocal(t, "pull", dest, content)
}

func TestPullDestinations(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/sub/a.txt", "new")
	r.FS.Dir("/srv/app/dir")
	r.FS.Add("/srv/app/pipe", sshtest.Node{Mode: os.ModeNamedPipe | 0o600})
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing")
	occupied := filepath.Join(dir, "occupied", "a.txt")
	for _, name := range []string{existing, filepath.Join(dir, "taken", "a.txt")} {
		_ = os.MkdirAll(filepath.Dir(name), 0o700)
		if err := os.WriteFile(name, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(occupied, 0o700); err != nil {
		t.Fatal(err)
	}
	const remotePath = "/srv/app/sub/a.txt"
	for _, tc := range []struct {
		name, remote, local string
		force               bool
		want                string // The new file or an error code.
		path                string
	}{
		{"exists", "sub/a.txt", existing, false, errs.TargetExists, remotePath},
		{"exists in a directory", "sub/a.txt", filepath.Dir(filepath.Join(dir, "taken", "x")), false, errs.TargetExists, remotePath},
		{"force", "sub/a.txt", existing, true, existing, remotePath},
		{"into a directory", "sub/a.txt", dir, false, filepath.Join(dir, "a.txt"), remotePath},
		{"directory in the way", "sub/a.txt", filepath.Dir(occupied), true, errs.InvalidArgument, remotePath},
		{"file as a parent", "sub/a.txt", filepath.Join(existing, "x", "y"), true, errs.InvalidArgument, remotePath},
		{"relative", "sub/a.txt", "x", false, errs.InvalidArgument, remotePath},
		{"empty", "sub/a.txt", "", false, errs.InvalidArgument, remotePath},
		{"NUL", "sub/a.txt", existing + "\x00", false, errs.InvalidArgument, remotePath},
		{"remote directory", "dir", filepath.Join(dir, "d", "e"), false, errs.IsADirectory, "/srv/app/dir"},
		{"remote pipe", "pipe", filepath.Join(dir, "d", "e"), false, errs.PathNotFound, "/srv/app/pipe"},
		{"remote missing", "gone", filepath.Join(dir, "d", "e"), false, errs.PathNotFound, "/srv/app/gone"},
		{"remote root", ".", filepath.Join(dir, "d", "e"), false, errs.InvalidArgument, "."},
		{"remote /", "/", filepath.Join(dir, "d", "e"), false, errs.InvalidArgument, "/"},
	} {
		got, err := r.Pull(t.Context(), tc.remote, tc.local, tc.force)
		if err != nil {
			wantError(t, tc.name, err, tc.want, tc.path)
		} else if got.LocalPath != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got.LocalPath, tc.want)
		} else {
			wantLocal(t, tc.name, tc.want, "new")
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "d")); err == nil {
		t.Error("a failed pull created a directory")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "taken", "a.txt")); string(data) != "old" {
		t.Error("an existing file was replaced")
	}

	link := filepath.Join(dir, "link")
	if err := os.Symlink(existing, link); err != nil {
		t.Logf("no symlinks here: %v", err)
		return
	}
	_, err := r.Pull(t.Context(), "sub/a.txt", link, true)
	wantError(t, "symlink", err, errs.InvalidArgument, remotePath)
	_ = os.Remove(filepath.Join(dir, "a.txt"))
	if err := os.Symlink(existing, filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	_, err = r.Pull(t.Context(), "sub/a.txt", dir, true)
	wantError(t, "symlink in a directory", err, errs.InvalidArgument, remotePath)
}

func TestLocalNameInDirectory(t *testing.T) {
	dir := t.TempDir()
	unsafe := []string{"..", ".", `a\b`, `..\b`, "../b", "a/b", ""}
	if runtime.GOOS == "windows" {
		unsafe = append(unsafe, "a:b", "C:x", "NUL")
	}
	for _, name := range unsafe {
		if got, err := findLocalDest(dir, name, true); !errs.IsCode(err, errs.InvalidArgument) {
			t.Errorf("%q became %q, %v", name, got, err)
		}
	}
	if got, err := findLocalDest(dir, "..a", true); err != nil || got != filepath.Join(dir, "..a") {
		t.Errorf("%q, %v", got, err)
	}
}

func TestPullCommitRace(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "new")
	dest := filepath.Join(t.TempDir(), "a")
	r.FS.OnRead = func(string, int64) error { return os.WriteFile(dest, []byte("theirs"), 0o600) }
	_, err := r.Pull(t.Context(), "a", dest, false)
	wantError(t, "race", err, errs.TargetExists, "/srv/app/a")
	wantLocal(t, "race", dest, "theirs")
	if _, err := r.Pull(t.Context(), "a", dest, true); err != nil {
		t.Error(err)
	}
	wantLocal(t, "force", dest, "new")
}

func TestPullIntoChangedDirectory(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "new")
	dir := filepath.Join(t.TempDir(), "dir")
	r.FS.OnRealpath = func(string) error { return os.WriteFile(dir, nil, 0o600) } // After the first checks.
	_, err := r.Pull(t.Context(), "a", filepath.Join(dir, "a"), false)
	wantError(t, "parent became a file", err, errs.InvalidArgument, "/srv/app/a")
	dest := filepath.Join(t.TempDir(), "a")
	r.FS.OnRead = func(string, int64) error { return os.MkdirAll(dest, 0o700) }
	_, err = r.Pull(t.Context(), "a", dest, true)
	wantError(t, "destination became a directory", err, errs.InvalidArgument, "/srv/app/a")
	wantNoLocalTemp(t, "destination became a directory", filepath.Dir(dest))
}

func TestPullOverOpenFile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Windows protects open files")
	}
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "new")
	dest := localFile(t, "old")
	open := func() *os.File {
		file, err := os.Open(dest)
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	file := open()
	_, err := r.Pull(t.Context(), "a", dest, true)
	wantError(t, "open file", err, errs.PermissionDenied, "/srv/app/a")
	wantLocal(t, "open file", dest, "old")
	r.FS.OnRead = func(string, int64) error {
		time.AfterFunc(150*time.Millisecond, func() { _ = file.Close() })
		return nil
	}
	if _, err := r.Pull(t.Context(), "a", dest, true); err != nil {
		t.Errorf("file that is closed soon: %v", err)
	}
	wantLocal(t, "file that is closed soon", dest, "new")
}

func TestPullFollowsReadPolicy(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.ReadonlyRoots, s.WritableRoots = []string{"/ro"}, []string{"/rw"} })
	for _, name := range []string{"/ro/a", "/rw/a", "/etc/a", "/srv/app/a"} {
		r.FS.File(name, name)
	}
	r.FS.Symlink("/srv/app/out", "/etc/a")
	r.FS.Symlink("/ro/out", "/etc/a")
	dest := filepath.Join(t.TempDir(), "a")
	for name, want := range map[string]string{
		"a": "/srv/app/a", "/ro/a": "/ro/a", "/rw/a": "/rw/a", "/etc/a": "", "out": "", "/ro/out": "", "/srv/app/a": "", "../a": "", "/ro/../etc/a": "",
	} {
		got, err := r.Pull(t.Context(), name, dest, true)
		if want == "" && !errs.IsCode(err, errs.PathOutsideRoot) || want != "" && (err != nil || got.Path != want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	local := localFile(t, "x")
	for name, code := range map[string]string{"/rw/b": "", "/ro/b": errs.PathOutsideRoot, "/etc/b": errs.PathOutsideRoot} {
		if _, err := r.Push(t.Context(), PushRequest{LocalPath: local, Path: name}); (err != nil || code != "") && !errs.IsCode(err, code) {
			t.Errorf("push %s: %v", name, err)
		}
	}
	if slices.Contains(r.FS.Opened(), "/etc/a") {
		t.Error("a file outside was read")
	}
}

func TestPullReconnectsOnce(t *testing.T) {
	for _, size := range []int{10, 10 * fileChunkSize} {
		r := newRemote(t, nil)
		content := payload(size)
		r.FS.File("/srv/app/a", content)
		var drops atomic.Int32
		r.FS.OnRead = func(string, int64) error {
			if drops.Add(-1) >= 0 {
				r.Drop()
				time.Sleep(20 * time.Millisecond)
			}
			return nil
		}
		dir := t.TempDir()
		dest := filepath.Join(dir, "a")
		drops.Store(1)
		if _, err := r.Pull(t.Context(), "a", dest, false); err != nil || r.Accepted() != 2 {
			t.Errorf("%d bytes: %v, %d connections", size, err, r.Accepted())
		}
		wantLocal(t, "reconnect", dest, content)
		drops.Store(1 << 20)
		_, err := r.Pull(t.Context(), "a", dest, true)
		wantError(t, "unstable", err, errs.ConnectionFailed, "/srv/app/a")
		if r.Accepted() != 3 { // The open connection and one more.
			t.Errorf("%d bytes: %d connections", size, r.Accepted())
		}
		wantLocal(t, "unstable", dest, content)
	}
}

func TestPullCancel(t *testing.T) {
	for _, size := range []int{10, 10 * fileChunkSize} {
		r := newRemote(t, nil)
		r.FS.File("/srv/app/a", payload(size))
		started, release := make(chan struct{}, 1000), make(chan struct{})
		r.FS.OnRead = func(string, int64) error { started <- struct{}{}; <-release; return nil }
		ctx, cancel := context.WithCancel(t.Context())
		dir := t.TempDir()
		go func() { <-started; cancel() }()
		begin := time.Now()
		_, err := r.Pull(ctx, "a", filepath.Join(dir, "a"), false)
		if _, structured := errs.As(err); structured || !errors.Is(err, context.Canceled) {
			t.Errorf("%d bytes: %v", size, err)
		}
		if elapsed := time.Since(begin); elapsed > 3*time.Second {
			t.Errorf("%d bytes: took %v", size, elapsed)
		}
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("%d bytes: %v is left", size, left)
		}
		close(release)
	}
}

func TestTransferErrorsOfThisMachine(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "old")
	local := localFile(t, "new")
	r.FS.OnRealpath = func(string) error { // After the first checks.
		_ = os.Remove(local)
		return nil
	}
	_, err := r.Push(t.Context(), PushRequest{LocalPath: local, Path: "a"})
	wantError(t, "source vanished", err, errs.PathNotFound, "/srv/app/a")
	if string(r.FS.Get("/srv/app/a").Data) != "old" {
		t.Error("the file was replaced")
	}
	r.wantNoTemp(t, "source vanished")

	broken := localSource{nil}
	if _, err := broken.Read(nil); !errs.IsCode(err, errs.IOError) {
		t.Errorf("read error: %v", err)
	}
	if err := explainSourceError(os.ErrPermission, "f", "x"); !errs.IsCode(err, errs.PermissionDenied) {
		t.Errorf("permission: %v", err)
	}
	if err := explainSourceError(io.ErrNoProgress, "f", "x"); !errs.IsCode(err, errs.IOError) {
		t.Errorf("other: %v", err)
	}
}

// TestPeriodicProgress delays one chunk for longer than the interval between two events.
func TestPeriodicProgress(t *testing.T) {
	const chunks = 8
	content := payload(chunks * fileChunkSize)
	check := func(op string, transfer func(ctx context.Context, r *remote) error) {
		t.Run(op, func(t *testing.T) {
			r := newRemote(t, nil)
			r.FS.File("/srv/app/a", content)
			var once sync.Once
			slow := func(off int64) {
				if off == 7*fileChunkSize {
					once.Do(func() { time.Sleep(progressInterval + 50*time.Millisecond) })
				}
			}
			r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem {
				return fileHooks{
					FileSystem: fs,
					readAt:     func(f backend.File, p []byte, off int64) (int, error) { slow(off); return f.ReadAt(p, off) },
					writeAt:    func(f backend.File, p []byte, off int64) (int, error) { slow(off); return f.WriteAt(p, off) },
				}
			})
			ctx, got := recordEvents(t)
			if err := transfer(ctx, r); err != nil {
				t.Fatal(err)
			}
			if len(*got) != 2 {
				t.Fatalf("events: %v", *got)
			}
			first := (*got)[0]
			if _, final := first["final"]; final || first["op"] != op || first["total_bytes"] != int64(len(content)) ||
				first["bytes_transferred"] != int64(len(content)) || first["elapsed_ms"].(int64) < progressInterval.Milliseconds() {
				t.Errorf("first event: %v", first)
			}
			wantFinalEvent(t, op, *got, op, len(content))
		})
	}
	local, dest := localFile(t, content), filepath.Join(t.TempDir(), "a")
	check("push", func(ctx context.Context, r *remote) error {
		_, err := r.Push(ctx, PushRequest{LocalPath: local, Path: "b"})
		return err
	})
	check("pull", func(ctx context.Context, r *remote) error {
		_, err := r.Pull(ctx, "a", dest, false)
		return err
	})
}
