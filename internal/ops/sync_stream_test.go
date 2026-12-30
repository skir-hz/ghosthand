package ops

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/ssh"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// receiver plays linux_sync.py on the file system of the test server.
type receiver struct {
	fs *sshtest.FS
	// onFile runs once a file has arrived. If it returns a line, that is sent instead of storing the file.
	onFile func(name string) (line string)
	onDone func(cmd *sshtest.Command) int // Replaces the regular end.

	mu     sync.Mutex
	frames []string // All frames that arrived completely.
	ended  error    // How the input ended, if not regularly.
}

func (v *receiver) run(cmd *sshtest.Command) int {
	_, _ = io.WriteString(cmd.Stdout, "READY\n")
	input := bufio.NewReader(cmd.Stdin)
	files := 0
	for {
		more, err := v.frame(cmd, input, &files)
		if err != nil {
			v.mu.Lock()
			v.ended = err
			v.mu.Unlock()
			return 2
		}
		if !more {
			break
		}
	}
	if v.onDone != nil {
		return v.onDone(cmd)
	}
	_, _ = fmt.Fprintf(cmd.Stdout, "DONE {\"files\":%d}\n", files)
	return 0
}

func (v *receiver) frame(cmd *sshtest.Command, input io.Reader, files *int) (more bool, err error) {
	var size uint32
	if err := binary.Read(input, binary.BigEndian, &size); err != nil || size == 0 {
		return false, err
	}
	text := make([]byte, size)
	if _, err := io.ReadFull(input, text); err != nil {
		return false, err
	}
	var header struct {
		Op   string
		Dirs []string
		Rel  string
		Size int64
	}
	if err := json.Unmarshal(text, &header); err != nil {
		return false, err
	}
	data := make([]byte, header.Size)
	if _, err := io.ReadFull(input, data); err != nil {
		return false, err
	}
	v.mu.Lock()
	v.frames = append(v.frames, string(text))
	v.mu.Unlock()
	if header.Op == "dirs" {
		v.fs.Dir("/srv/app/dist")
		for _, dir := range header.Dirs {
			v.fs.Dir("/srv/app/dist/" + dir)
		}
		return true, nil
	}
	if v.onFile != nil {
		if line := v.onFile(header.Rel); line != "" {
			_, _ = io.WriteString(cmd.Stdout, line)
			return false, errors.New("refused")
		}
	}
	v.fs.File("/srv/app/dist/"+header.Rel, string(data))
	*files++
	ack, _ := asciiJSON(map[string]any{"rel": header.Rel, "bytes": header.Size})
	_, _ = io.WriteString(cmd.Stdout, "OK "+ack+"\n")
	return true, nil
}

func (r *remote) receive() *receiver {
	v := &receiver{fs: r.FS}
	r.bundle = v.run
	return v
}

// setTimeouts changes the timeouts of streams until the test ends.
func setTimeouts(t *testing.T, change func(*streamTimeouts)) {
	before := syncStreamTimeouts
	change(&syncStreamTimeouts)
	t.Cleanup(func() { syncStreamTimeouts = before })
}

func TestSyncOverStream(t *testing.T) {
	r := newRemote(t, nil)
	v := r.receive()
	files := map[string]string{
		"new": "new", "empty": "", "exact": payload(fileChunkSize), "sub/big": payload(5*fileChunkSize + 3), "中 文 😀&": "x",
		"changed": "after", "same": "same", "a changed": "after",
	}
	local := localDir(t, files)
	putLocal(t, local, "none/", "")
	for name, content := range map[string]string{"changed": "before", "a changed": "before", "same": "same", "old/x": "x"} {
		r.FS.File("/srv/app/dist/"+name, content)
	}
	ctx, events := recordEvents(t)
	var got *SyncResult
	changes := r.changesOf(func() {
		var err error
		got, err = r.sync(ctx, local, func(q *SyncRequest) { q.Delete, q.Chown, q.Mode = true, strp("www:"), intp(0) })
		if err != nil {
			t.Fatal(err)
		}
	})
	wantLists(t, "sync", got, "empty exact new sub/big 中 文 😀&", "a changed changed", "old/x", "old")
	size := 0
	for name, content := range files {
		if name != "same" {
			size += len(content)
		}
	}
	if got.TransferMode != "stream" || got.FilesTransferred != 7 || got.BytesTransferred != int64(size) || got.UnchangedCount != 1 {
		t.Errorf("%s", toJSON(got))
	}
	sameFiles(t, "sync", r.remoteFiles("/srv/app/dist"), files)
	header := func(name string, isNew bool) string {
		return fmt.Sprintf(`{"rel":"%s","size":%d,"is_new":%v,"is_exec":false}`, name, len(files[name]), isNew)
	}
	want := []string{
		`{"op":"dirs","dirs":["none","sub"]}`, header("empty", true), header("exact", true), header("new", true), header("sub/big", true),
		strings.Replace(header("中 文 😀&", true), "中 文 😀", `\u4e2d \u6587 \ud83d\ude00`, 1), header("a changed", false), header("changed", false),
	}
	if !slices.Equal(v.frames, want) {
		t.Errorf("frames\n got %q\nwant %q", v.frames, want)
	}
	// Only the deletion uses SFTP, and the receiver takes care of the owner.
	if want := []string{"remove /srv/app/dist/old/x", "rmdir /srv/app/dist/old"}; !slices.Equal(changes, want) {
		t.Errorf("changes %q", changes)
	}
	commands := r.Commands()
	if len(commands) != 2 || !strings.HasSuffix(commands[1], " /srv/app/dist www: 0") {
		t.Errorf("%d commands", len(commands))
	}
	last := (*events)[len(*events)-1]
	if last["final"] != true || last["files_done"] != 7 || last["bytes_transferred"] != int64(size) {
		t.Errorf("last event %v", last)
	}
}

func TestSyncStreamDirectoryFrames(t *testing.T) {
	many := map[string]string{"a": "", "b": ""}
	for i := range 1100 {
		many[fmt.Sprintf("d%04d/", i)] = ""
	}
	for name, tc := range map[string]struct {
		files  map[string]string
		exists bool
		want   []int // Number of directories in each frame.
	}{
		"flat, new target": {map[string]string{"a": "", "b": ""}, false, []int{0}},
		"flat":             {map[string]string{"a": "", "b": ""}, true, nil},
		"many":             {many, true, []int{500, 500, 100}},
	} {
		r := newRemote(t, nil)
		v := r.receive()
		if tc.exists {
			r.FS.Dir("/srv/app/dist")
		}
		if _, err := r.sync(t.Context(), localDir(t, tc.files), nil); err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, frame := range v.frames {
			var header struct{ Dirs *[]string }
			if _ = json.Unmarshal([]byte(frame), &header); header.Dirs != nil {
				got = append(got, len(*header.Dirs))
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}

// TestSyncStreamFallback checks that a receiver that never got ready is replaced by SFTP.
func TestSyncStreamFallback(t *testing.T) {
	setTimeouts(t, func(limits *streamTimeouts) { limits.handshake = 200 * time.Millisecond })
	files := map[string]string{"a": "a", "b": "b", "sub/c": "c"}
	local := localDir(t, files)
	for name, answer := range map[string]func(*sshtest.Command) int{
		"no python":   reply("", 127),
		"other text":  reply("Welcome!\nREADY\n", 0),
		"almost":      reply("READY?\n", 0),
		"long line":   reply(strings.Repeat("x", 2*streamLineLimit), 0),
		"no newline":  reply("REA", 0),
		"no status":   reply("", sshtest.NoStatus),
		"no reaction": func(cmd *sshtest.Command) int { <-cmd.Closed; return sshtest.NoStatus },
	} {
		r := newRemote(t, nil)
		r.bundle = answer
		got, err := r.sync(t.Context(), local, nil)
		if err != nil || got.TransferMode != "sftp" || got.FilesTransferred != 3 || r.Accepted() != 1 {
			t.Errorf("%s: %v, %s", name, err, toJSON(got))
			continue
		}
		sameFiles(t, name, r.remoteFiles("/srv/app/dist"), files)
	}

	// Neither does it help to refuse more channels.
	r := newRemote(t, nil)
	r.wrapConn(t, func(context.Context, string) (backend.Process, error) {
		return nil, backend.Wrap(backend.ErrChannelOpen, nil)
	})
	if got, err := r.sync(t.Context(), local, nil); err != nil || got.TransferMode != "sftp" {
		t.Errorf("refused channel: %v", err)
	}

	r = newRemote(t, nil)
	r.receive()
	if got, err := r.sync(t.Context(), localDir(t, map[string]string{"a": "a"}), nil); err != nil || got.TransferMode != "sftp" {
		t.Errorf("a single file does not need a stream: %v", err)
	}
}

// connHooks replaces how processes are started.
type connHooks struct {
	backend.Session
	backend.Connection
	create func(ctx context.Context, command string) (backend.Process, error)
}

func (h connHooks) Conn() backend.Connection { return h }
func (h connHooks) Close() error             { return h.Session.Close() }
func (h connHooks) CreateProcess(ctx context.Context, command string) (backend.Process, error) {
	return h.create(ctx, command)
}

type connHooksOpener struct {
	backend.Opener
	create func(ctx context.Context, command string) (backend.Process, error)
}

func (o connHooksOpener) Open(ctx context.Context) (backend.Session, error) {
	session, err := o.Opener.Open(ctx)
	if err != nil {
		return nil, err
	}
	return connHooks{session, session.Conn(), o.create}, nil
}

func (r *remote) wrapConn(t *testing.T, create func(context.Context, string) (backend.Process, error)) {
	_ = r.Project.Close()
	r.Project = NewProject(r.settings, backend.NewManager(connHooksOpener{ssh.NewOpener(r.settings), create}), false, "")
	t.Cleanup(func() { _ = r.Project.Close() })
}

// TestSyncStreamErrors checks that nothing else is tried once the receiver has refused or got ready.
func TestSyncStreamErrors(t *testing.T) {
	setTimeouts(t, func(limits *streamTimeouts) { limits.idle, limits.close = 400*time.Millisecond, 300*time.Millisecond })
	files := map[string]string{"a": "a", "b": payload(20 * fileChunkSize), "c": "c"}
	local := localDir(t, files)
	hang := func(cmd *sshtest.Command) int { <-cmd.Closed; return sshtest.NoStatus }
	after := func(output string, end func(*sshtest.Command) int) func(*receiver) {
		return func(v *receiver) {
			v.onDone = func(cmd *sshtest.Command) int {
				_, _ = io.WriteString(cmd.Stdout, output)
				return end(cmd)
			}
		}
	}
	exits := func(status int) func(*sshtest.Command) int { return func(*sshtest.Command) int { return status } }
	answers := func(answer func(*sshtest.Command) int) func(*receiver) {
		return func(v *receiver) { v.onFile = nil; v.onDone = answer }
	}
	for name, tc := range map[string]struct {
		answer        func(*sshtest.Command) int // Instead of a receiver.
		change        func(*receiver)
		code, message string
	}{
		"refused before the start": {answer: reply(`ERR {"code":"INVALID_ARGUMENT","message":"chown x failed: unknown user x"}`+"\n", 2),
			code: errs.InvalidArgument, message: "chown x failed: unknown user x"},
		"unknown code": {answer: reply(`ERR {"code":"SUDO_BUSY","message":"m"}`+"\n", 2), code: errs.IOError, message: "m"},
		"no message":   {answer: reply(`ERR {"code":"NOT_A_DIRECTORY"}`+"\n", 2), code: errs.NotADirectory, message: "Remote sync failed"},
		"no JSON":      {answer: reply("ERR what?\n", 2), code: errs.IOError, message: "Remote sync failed: what?"},
		"refused file": {change: func(v *receiver) {
			v.onFile = func(name string) string {
				if name == "a" {
					return `ERR {"code":"TARGET_EXISTS","message":"Destination already exists: a"}` + "\n"
				}
				return ""
			}
		}, code: errs.TargetExists, message: "Destination already exists: a"},
		"dies after READY": {answer: func(cmd *sshtest.Command) int {
			_, _ = io.WriteString(cmd.Stderr, "Killed\n")
			return reply("READY\n", 137)(cmd)
		}, code: errs.IOError, message: "Remote sync receiver exited before completing transfer: Killed"},
		"unexpected output": {change: after("hello\n", exits(0)), code: errs.IOError, message: "Unexpected output from remote sync receiver: hello"},
		"malformed ACK":     {change: after("OK what\n", exits(0)), code: errs.IOError, message: "Malformed remote sync ACK: OK what"},
		"malformed DONE":    {change: after("DONE {}\n", exits(0)), code: errs.IOError, message: "Malformed remote sync DONE line: DONE {}"},
		"oversized line":    {change: after(strings.Repeat("x", 2*streamLineLimit), exits(0)), code: errs.IOError, message: "Remote sync receiver sent an oversized line"},
		"wrong count":       {change: after(`DONE {"files":2}`+"\n", exits(0)), code: errs.IOError, message: "Remote sync receiver failed (exit=0, files=3/3)"},
		"missing ACK":       {answer: reply("READY\nDONE {\"files\":3}\n", 0), code: errs.IOError},
		"bad status":        {change: after(`DONE {"files":3}`+"\n", exits(3)), code: errs.IOError, message: "Remote sync receiver failed (exit=3, files=3/3)"},
		"no status":         {change: after(`DONE {"files":3}`+"\n", exits(sshtest.NoStatus)), code: errs.IOError, message: "Remote sync receiver failed (exit=unknown, files=3/3)"},
		"never ends":        {change: after(`DONE {"files":3}`+"\n", hang), code: errs.Timeout, message: "Remote sync receiver timed out while closing"},
		"stalls at the end": {change: answers(hang), code: errs.Timeout, message: "Remote sync receiver stalled with no transfer progress"},
		"never reads": {answer: func(cmd *sshtest.Command) int { _, _ = io.WriteString(cmd.Stdout, "READY\n"); return hang(cmd) },
			code: errs.Timeout, message: "Remote sync receiver stalled with no transfer progress"},
	} {
		r := newRemote(t, nil)
		r.FS.File("/srv/app/dist/obsolete", "x")
		if r.bundle = tc.answer; tc.change != nil {
			tc.change(r.receive())
		}
		var err error
		begin := time.Now()
		changes := r.changesOf(func() { _, err = r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete = true }) })
		wantError(t, name, err, tc.code, "/srv/app/dist")
		if err == nil || tc.message != "" && err.Error() != tc.message {
			t.Errorf("%s: %v", name, err)
		}
		if len(changes) != 0 || r.Accepted() != 1 || time.Since(begin) > 5*time.Second {
			t.Errorf("%s: %q over SFTP, %d connections, %v", name, changes, r.Accepted(), time.Since(begin))
		}
	}
}

func TestSyncStreamLostConnection(t *testing.T) {
	local := localDir(t, map[string]string{"a": "a", "b": payload(10 * fileChunkSize)})
	drop := func(r *remote) int {
		r.Drop()
		return sshtest.NoStatus
	}
	for name, prepare := range map[string]func(r *remote){
		"before READY": func(r *remote) { r.bundle = func(*sshtest.Command) int { return drop(r) } },
		"after READY": func(r *remote) {
			r.bundle = func(cmd *sshtest.Command) int { _, _ = io.WriteString(cmd.Stdout, "READY\n"); return drop(r) }
		},
		"between files": func(r *remote) { r.receive().onFile = func(string) string { drop(r); return "" } },
		"at the end":    func(r *remote) { r.receive().onDone = func(*sshtest.Command) int { return drop(r) } },
	} {
		r := newRemote(t, nil)
		prepare(r)
		_, err := r.sync(t.Context(), local, nil)
		wantError(t, name, err, errs.ConnectionFailed, "/srv/app/dist")
		if r.Accepted() != 1 || len(r.FS.Changes()) != 0 {
			t.Errorf("%s: %d connections, %q over SFTP", name, r.Accepted(), r.FS.Changes())
		}
	}
}

// TestSyncStreamDetectsLocalChanges checks that the receiver never gets all bytes of a changed file, and
// sees a regular end of its input.
func TestSyncStreamDetectsLocalChanges(t *testing.T) {
	big := payload(3 * fileChunkSize)
	for name, tc := range map[string]struct {
		before, now, code string
	}{
		"longer":          {big, big + "x", errs.IOError},
		"shorter":         {big, big[1:], errs.IOError},
		"other content":   {big, "x" + big[1:], errs.IOError},
		"no longer empty": {"", "x", errs.IOError},
		"deleted":         {big, "", errs.PathNotFound},
	} {
		r := newRemote(t, nil)
		v := r.receive()
		local := localDir(t, map[string]string{"a": "a", "b": tc.before, "c": "c"})
		r.FS.File("/srv/app/dist/obsolete", "x")
		r.manifest = func(cmd *sshtest.Command) int { // After the scan.
			if tc.code == errs.PathNotFound {
				_ = os.Remove(filepath.Join(local, "b"))
			} else {
				putLocal(t, local, "b", tc.now)
			}
			return reply(`{"files":{"obsolete":{"type":"file","size":1,"sha256":null}},"dirs":[]}`, 0)(cmd)
		}
		changes := r.changesOf(func() {
			_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete = true })
			wantError(t, name, err, tc.code, "/srv/app/dist")
		})
		if len(changes) != 0 {
			t.Errorf("%s: %q over SFTP", name, changes)
		}
		sameFiles(t, name, r.remoteFiles("/srv/app/dist"), map[string]string{"a": "a", "obsolete": "x"})
		v.mu.Lock()
		if !errors.Is(v.ended, io.EOF) && !errors.Is(v.ended, io.ErrUnexpectedEOF) {
			t.Errorf("%s: the input ended with %v", name, v.ended)
		}
		v.mu.Unlock()
	}
}

// TestSyncStreamIsFullDuplex has a receiver whose output blocks if nobody reads it during the upload.
func TestSyncStreamIsFullDuplex(t *testing.T) {
	files := map[string]string{}
	for i := range 1500 {
		files[fmt.Sprintf("%s%d", strings.Repeat("n", 150), i)] = "x"
	}
	proc := newFakeProc(func(p *fakeProc) {
		fake := &receiver{fs: sshtest.NewFS()}
		status := fake.run(&sshtest.Command{Stdin: p.in, Stdout: p.out, Stderr: p.err})
		_, _ = io.WriteString(p.err, strings.Repeat("e", 3*streamStderrLimit)) // Must not block either.
		p.finish(&status, nil)
	})
	r := newRemote(t, nil)
	r.FS.Dir("/srv/app/dist")
	r.manifest = reply(`{"files":{},"dirs":[]}`, 0)
	local, err := scanLocalTree(t.Context(), localDir(t, files), nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planSync(local, newRemoteTree(), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	upload := &syncUpload{syncPlan: plan, local: local, target: "/x", targetExists: true,
		progress: &syncProgress{ctx: t.Context(), files: 1500, total: 1500, started: time.Now(), reported: time.Now()}}
	used, err := upload.stream(t.Context(), &fakeConn{proc: proc})
	if !used || err != nil || upload.progress.done != 1500 || upload.progress.bytes != 1500 {
		t.Errorf("%v, %v, %+v", used, err, upload.progress.done)
	}
	if !proc.closed.Load() {
		t.Error("the process was not closed")
	}
}

type fakeConn struct {
	backend.Connection
	proc backend.Process
}

func (c *fakeConn) EnvInfo() backend.EnvInfo { return backend.EnvInfo{} }
func (c *fakeConn) IsClosed() bool           { return false }
func (c *fakeConn) CreateProcess(context.Context, string) (backend.Process, error) {
	return c.proc, nil
}

func TestSyncStreamWriteError(t *testing.T) {
	local, err := scanLocalTree(t.Context(), localDir(t, map[string]string{"a": payload(1000), "b": "b"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		last string // Output after the input is closed.
		code string
	}{
		"with a reason":    {`ERR {"code":"PERMISSION_DENIED","message":"no"}` + "\n", errs.PermissionDenied},
		"without a reason": {"", errs.IOError},
	} {
		proc := newFakeProc(func(p *fakeProc) {
			_, _ = io.WriteString(p.out, "READY\n")
			_, _ = io.ReadFull(p.in, make([]byte, 10))
			_ = p.in.CloseWithError(syscall.EPIPE)
			time.Sleep(50 * time.Millisecond) // The writer notices first.
			_, _ = io.WriteString(p.out, tc.last)
			code := 2
			p.finish(&code, nil)
		})
		plan := &syncPlan{created: []string{"a", "b"}}
		upload := &syncUpload{syncPlan: plan, local: local, target: "/x", targetExists: true,
			progress: &syncProgress{ctx: t.Context(), files: 2, started: time.Now(), reported: time.Now()}}
		if used, err := upload.stream(t.Context(), &fakeConn{proc: proc}); !used || !errs.IsCode(err, tc.code) {
			t.Errorf("%s: %v, %v", name, used, err)
		}
	}
}

// TestSyncStreamWaitsForReader has transfers that fail while the reader is busy with replies that have
// already arrived. The events are read without a lock, so that the race detector sees a late one as well.
func TestSyncStreamWaitsForReader(t *testing.T) {
	dir := localDir(t, map[string]string{"a": "a", "b": "b", "c": "c"})
	local, err := scanLocalTree(t.Context(), dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "c")); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		created []string
		idle    time.Duration
		cancel  bool
		code    string
	}{
		"local error": {created: []string{"a", "b", "c"}, idle: time.Minute, code: errs.PathNotFound},
		"canceled":    {created: []string{"a", "b"}, idle: time.Minute, cancel: true},
		"stalled":     {created: []string{"a", "b"}, idle: 200 * time.Millisecond, code: errs.Timeout},
	} {
		t.Run(name, func(t *testing.T) {
			setTimeouts(t, func(limits *streamTimeouts) { limits.idle = tc.idle })
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var got []int
			busy := make(chan struct{})
			sink := events.WithSink(t.Context(), func(event map[string]any) {
				if len(got) == 0 {
					close(busy)
				}
				time.Sleep(500 * time.Millisecond)
				got = append(got, event["files_done"].(int))
			})
			progress := &syncProgress{ctx: sink, files: len(tc.created), started: time.Now(), reported: time.Now().Add(-fileProgressInterval)}
			proc := newFakeProc(func(p *fakeProc) {
				_, _ = io.WriteString(p.out, "READY\n")
				_, _ = io.Copy(io.Discard, p.in) // The writer is done.
				_, _ = io.WriteString(p.out, "OK {\"rel\":\"a\"}\nOK {\"rel\":\"b\"}\n")
				<-busy
				if tc.cancel {
					cancel()
				}
				if tc.code == errs.PathNotFound {
					p.finish(status(2), nil)
				}
			})
			upload := &syncUpload{syncPlan: &syncPlan{created: tc.created}, local: local, target: "/x", targetExists: true, progress: progress}
			used, err := upload.stream(ctx, &fakeConn{proc: proc})
			if !used || tc.cancel && !errors.Is(err, context.Canceled) || !tc.cancel && !errs.IsCode(err, tc.code) {
				t.Errorf("%v, %v", used, err)
			}
			if !slices.Equal(got, []int{1}) || progress.done != 2 {
				t.Errorf("events %v, %d files done", got, progress.done)
			}
			time.Sleep(50 * time.Millisecond)
			if len(got) != 1 || progress.done != 2 {
				t.Errorf("late events: %v, %d files done", got, progress.done)
			}
		})
	}
}

// TestSyncStreamCloseTimeout checks that the end of the process and that of its stderr share one timeout.
func TestSyncStreamCloseTimeout(t *testing.T) {
	const limit = time.Second
	local, err := scanLocalTree(t.Context(), localDir(t, map[string]string{"a": "a", "b": "b"}), nil)
	if err != nil {
		t.Fatal(err)
	}
	setTimeouts(t, func(limits *streamTimeouts) { limits.close = limit })
	for name, tc := range map[string]struct {
		status *int // nil if it never ends.
		code   string
		waits  bool
	}{
		"never ends":            {nil, errs.Timeout, true},
		"fails, stderr is open": {status(3), errs.IOError, true},
		"fine, stderr is open":  {status(0), "", false},
	} {
		proc := newFakeProc(func(p *fakeProc) {
			_, _ = io.WriteString(p.out, "READY\n")
			_, _ = io.Copy(io.Discard, p.in)
			_, _ = io.WriteString(p.err, "why")
			_, _ = io.WriteString(p.out, "OK {\"rel\":\"a\"}\nOK {\"rel\":\"b\"}\nDONE {\"files\":2}\n")
		})
		upload := &syncUpload{syncPlan: &syncPlan{created: []string{"a", "b"}}, local: local, target: "/x", targetExists: true,
			progress: &syncProgress{ctx: t.Context(), files: 2, started: time.Now(), reported: time.Now()}}
		begin := time.Now()
		used, err := upload.stream(t.Context(), &fakeConn{proc: exitingProc{proc, tc.status}})
		took := time.Since(begin)
		if !used || (tc.code == "") != (err == nil) || err != nil && !errs.IsCode(err, tc.code) {
			t.Errorf("%s: %v, %v", name, used, err)
		}
		if tc.code == errs.IOError && !strings.HasSuffix(fmt.Sprint(err), ": why") {
			t.Errorf("%s: %v", name, err)
		}
		if took >= 2*limit || (took >= limit) != tc.waits {
			t.Errorf("%s: took %v", name, took)
		}
	}
}

// exitingProc has a status while its output is still open, as if a child process had inherited that.
type exitingProc struct {
	*fakeProc
	status *int
}

func (p exitingProc) Wait() (*int, error) {
	if p.status == nil {
		return p.fakeProc.Wait()
	}
	return p.status, nil
}

func TestSyncProgress(t *testing.T) {
	ctx, got := recordEvents(t)
	p := &syncProgress{ctx: ctx, total: 100, files: 3, started: time.Now(), reported: time.Now()}
	p.addBytes(10, "a")
	p.fileDone("a")
	if len(*got) != 0 {
		t.Errorf("too early: %v", *got)
	}
	p.reported = time.Now().Add(-1200 * time.Millisecond)
	p.addBytes(10, "b") // Data is reported less often than files.
	if len(*got) != 0 {
		t.Errorf("too early: %v", *got)
	}
	p.fileDone("b")
	p.reported = time.Now().Add(-1600 * time.Millisecond)
	p.addBytes(10, "c")
	p.addBytes(10, "c")
	p.finish()
	want := []string{
		`{"bytes_transferred":20,"current_file":"b","elapsed_ms":0,"event":"transfer_progress","files_done":2,"files_total":3,"op":"sync","total_bytes":100}`,
		`{"bytes_transferred":30,"current_file":"c","elapsed_ms":0,"event":"transfer_progress","files_done":2,"files_total":3,"op":"sync","total_bytes":100}`,
		`{"bytes_transferred":40,"elapsed_ms":0,"event":"transfer_progress","files_done":2,"files_total":3,"final":true,"op":"sync","total_bytes":100}`,
	}
	var events []string
	for _, event := range *got {
		event["elapsed_ms"] = 0
		events = append(events, toJSON(event))
	}
	if !slices.Equal(events, want) {
		t.Errorf("got %q\nwant %q", events, want)
	}
}
