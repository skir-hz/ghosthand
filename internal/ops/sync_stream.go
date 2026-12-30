package ops

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	streamDirsBatch   = 500
	streamStderrLimit = 16 * 1024
	// streamLineLimit is the longest line accepted from the receiver. A line can name two escaped paths.
	streamLineLimit = 128 * 1024
)

// streamTimeouts limit how long the receiver may take.
type streamTimeouts struct {
	handshake time.Duration // Until it is ready.
	idle      time.Duration // Without any progress in either direction.
	close     time.Duration // From its last message to its exit.
}

// syncStreamTimeouts is only changed by tests.
var syncStreamTimeouts = streamTimeouts{handshake: 15 * time.Second, idle: 120 * time.Second, close: 10 * time.Second}

// syncReceiver is linux_sync.py in the form that its bootstrap script unpacks.
var syncReceiver = sync.OnceValue(func() string {
	var packed bytes.Buffer
	writer, err := zlib.NewWriterLevel(&packed, zlib.BestCompression)
	if err == nil {
		_, err = io.WriteString(writer, embedassets.MustScript("linux_sync.py"))
	}
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		panic(err) // Impossible for a buffer in memory.
	}
	return base64.StdEncoding.EncodeToString(packed.Bytes())
})

// helperCommand returns the command line that runs an embedded bootstrap script with arguments.
func helperCommand(cleanPath, script string, args ...string) string {
	command := "/bin/sh -c " + pytext.ShellQuote(embedassets.MustScript(script)) + " _ " + pytext.ShellJoin(args)
	if cleanPath != "" {
		command = "PATH=" + pytext.ShellQuote(cleanPath) + " " + command
	}
	return command
}

func buildSyncStreamCommand(payload, target, cleanPath string, chown *string, mode *int) string {
	owner, permissions := "", ""
	if chown != nil {
		owner = *chown
	}
	if mode != nil {
		permissions = strconv.Itoa(*mode)
	}
	return helperCommand(cleanPath, "sync_bundle_bootstrap.sh", payload, target, owner, permissions)
}

// asciiJSON is Python json.dumps(value, ensure_ascii=True, separators=(",", ":")).
func asciiJSON(value any) (string, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", err
	}
	return escapeNonASCII(bytes.TrimSuffix(out.Bytes(), []byte("\n"))), nil
}

// syncStream sends an upload to linux_sync.py through one channel. A writer and a reader run at the same
// time, because the receiver reports each file while the next ones are still on their way.
type syncStream struct {
	*syncUpload
	conn     backend.Connection
	proc     backend.Process
	timeouts streamTimeouts
	lines    *bufio.Reader
	stderr   *stderrTail
	// lastActivity is when data last moved, as nanoseconds after began.
	began        time.Time
	lastActivity atomic.Int64
	// committed is the number of files that the receiver reports at the end. It is set by the reader.
	committed int
}

// stream transfers directories and files, and applies the owner. It reports used as false if the receiver
// did not get ready; nothing has changed on the target then, and another way can be used.
func (u *syncUpload) stream(ctx context.Context, conn backend.Connection) (used bool, err error) {
	command := buildSyncStreamCommand(syncReceiver(), u.target, conn.EnvInfo().CleanPath, u.chown, u.mode)
	proc, err := conn.CreateProcess(ctx, command)
	if err != nil {
		if mustAbort(ctx, err) {
			return false, err
		}
		return false, nil
	}
	defer func() { _ = proc.Close() }() // The outcome is already known.
	s := &syncStream{
		syncUpload: u, conn: conn, proc: proc, timeouts: syncStreamTimeouts, began: time.Now(),
		lines: bufio.NewReaderSize(proc.Stdout(), streamLineLimit), stderr: collectStderr(proc.Stderr()),
	}
	if ready, err := s.handshake(ctx); !ready || err != nil {
		return false, err
	}
	return true, s.transfer(ctx)
}

// handshake waits until the receiver has checked its arguments and the target. Only a refusal in its own
// words is an error.
func (s *syncStream) handshake(ctx context.Context) (ready bool, err error) {
	type reply struct {
		line string
		err  error
	}
	first := make(chan reply, 1)
	go func() {
		line, err := s.readLine()
		first <- reply{line, err}
	}()
	timeout := time.NewTimer(s.timeouts.handshake)
	defer timeout.Stop()
	select {
	case got := <-first:
		if got.err != nil {
			if lost := s.connectionError(); lost != nil {
				return false, lost
			}
			return false, nil
		}
		if refusal, ok := strings.CutPrefix(got.line, "ERR "); ok {
			return false, parseReceiverError(refusal)
		}
		return got.line == "READY", nil
	case <-timeout.C:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// readLine returns the next line without its end. A line that is cut off by the end of the output counts.
func (s *syncStream) readLine() (string, error) {
	line, err := s.lines.ReadSlice('\n')
	if err != nil && (err != io.EOF || len(line) == 0) {
		return "", err
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}

// wait returns the exit status, unless the receiver takes longer than limit to end.
func (s *syncStream) wait(limit time.Duration) (status *int, ended bool, err error) {
	type exit struct {
		status *int
		err    error
	}
	done := make(chan exit, 1)
	go func() {
		status, err := s.proc.Wait()
		done <- exit{status, err}
	}()
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	select {
	case got := <-done:
		return got.status, true, got.err
	case <-timeout.C:
		return nil, false, nil
	}
}

// connectionError tells whether the output ended because the connection is lost.
func (s *syncStream) connectionError() error {
	_, _, err := s.wait(settleTimeout)
	switch {
	case backend.IsReconnectable(err):
		return err
	case s.conn.IsClosed():
		return backend.Wrap(backend.ErrConnectionLost, err)
	}
	return nil
}

func (s *syncStream) touch() { s.lastActivity.Store(int64(time.Since(s.began))) }

func (s *syncStream) idleFor() time.Duration {
	return time.Since(s.began) - time.Duration(s.lastActivity.Load())
}

// transfer sends everything to a receiver that is ready. From here on, any failure is an error.
func (s *syncStream) transfer(ctx context.Context) error {
	s.touch()
	writing, stopWriting := context.WithCancel(ctx)
	written, received := make(chan error, 1), make(chan error, 1)
	var running sync.WaitGroup
	running.Go(func() { written <- s.writeFrames(writing) })
	running.Go(func() { received <- s.readReplies() })
	// A failure closes the channel, which ends both. Wait for them, because the writer has a local file open,
	// and the reader must not report progress once the sync has returned.
	defer func() {
		stopWriting()
		_ = s.proc.Close()
		ended := make(chan error)
		go func() {
			running.Wait()
			close(ended)
		}()
		_ = awaitWithin(ended, cleanupTimeout)
	}()

	watchdog := time.NewTicker(min(time.Second, s.timeouts.idle/4))
	defer watchdog.Stop()
	for writerEnded, readerEnded := false, false; !writerEnded || !readerEnded; {
		select {
		case err := <-written:
			writerEnded = true
			if err != nil {
				return s.explainWriteError(ctx, err, received, readerEnded)
			}
		case err := <-received:
			readerEnded = true
			if err != nil {
				return err
			}
		case <-watchdog.C:
			if s.idleFor() >= s.timeouts.idle {
				return errs.New(errs.Timeout, "Remote sync receiver stalled with no transfer progress")
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return s.finish()
}

// awaitWithin returns the error that arrives within limit, or nil.
func awaitWithin(result <-chan error, limit time.Duration) error {
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	select {
	case err := <-result:
		return err
	case <-timeout.C:
		return nil
	}
}

// explainWriteError returns the reason why the writer gave up.
func (s *syncStream) explainWriteError(ctx context.Context, err error, received <-chan error, readerEnded bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if _, local := errs.As(err); local {
		// A regular end of the input lets the receiver delete its temporary file before the channel closes.
		_ = s.proc.Stdin().Close()
		_, _, _ = s.wait(cleanupTimeout)
		return err
	}
	// The receiver usually says why it does not read anymore.
	if !readerEnded {
		if reason := awaitWithin(received, 5*time.Second); reason != nil {
			return reason
		}
	}
	if backend.IsReconnectable(err) || s.conn.IsClosed() {
		return backend.Wrap(backend.ErrConnectionLost, err)
	}
	return errs.New(errs.IOError, "Remote sync stream aborted"+s.stderr.note())
}

// finish checks that the receiver has committed everything and ended without an error. It takes no longer
// than the timeout for closing.
func (s *syncStream) finish() error {
	deadline := time.Now().Add(s.timeouts.close)
	status, ended, err := s.wait(s.timeouts.close)
	if err != nil {
		return err
	}
	if !ended {
		return errs.New(errs.Timeout, "Remote sync receiver timed out while closing")
	}
	exit := "unknown"
	if status != nil {
		exit = strconv.Itoa(*status)
	}
	// The status can be missing even though the connection is fine. That must not pass for success.
	if done, total := s.progress.filesDone(), s.progress.files; exit != "0" || s.committed != total || done != total {
		s.stderr.wait(time.Until(deadline)) // It says why.
		return errs.New(errs.IOError, fmt.Sprintf("Remote sync receiver failed (exit=%s, files=%d/%d)%s", exit, done, total, s.stderr.note()))
	}
	return nil
}

// readReplies handles the output of the receiver until it reports the end.
func (s *syncStream) readReplies() error {
	for {
		line, err := s.readLine()
		s.touch()
		if errors.Is(err, bufio.ErrBufferFull) {
			return errs.New(errs.IOError, "Remote sync receiver sent an oversized line")
		}
		if err != nil {
			if lost := s.connectionError(); lost != nil {
				return lost
			}
			s.stderr.wait(settleTimeout)
			return errs.New(errs.IOError, "Remote sync receiver exited before completing transfer"+s.stderr.note())
		}
		kind, body, _ := strings.Cut(line, " ")
		switch kind {
		case "OK":
			var ack struct{ Rel string }
			if json.Unmarshal([]byte(body), &ack) != nil {
				return errs.New(errs.IOError, "Malformed remote sync ACK: "+line)
			}
			s.progress.fileDone(ack.Rel)
		case "DONE":
			var summary struct{ Files *int }
			if json.Unmarshal([]byte(body), &summary) != nil || summary.Files == nil {
				return errs.New(errs.IOError, "Malformed remote sync DONE line: "+line)
			}
			s.committed = *summary.Files
			return nil
		case "ERR":
			return parseReceiverError(body)
		default:
			return errs.New(errs.IOError, "Unexpected output from remote sync receiver: "+line)
		}
	}
}

var receiverErrorCodes = []string{
	errs.InvalidArgument, errs.PathNotFound, errs.NotADirectory, errs.PermissionDenied, errs.TargetExists,
	errs.AtomicUnsupported, errs.IOError,
}

func parseReceiverError(body string) error {
	var reply struct{ Code, Message string }
	if json.Unmarshal([]byte(body), &reply) != nil {
		return errs.New(errs.IOError, "Remote sync failed: "+body)
	}
	if !slices.Contains(receiverErrorCodes, reply.Code) {
		reply.Code = errs.IOError
	}
	if reply.Message == "" {
		reply.Message = "Remote sync failed"
	}
	return errs.New(reply.Code, reply.Message)
}

// writeFrames sends the missing directories, all new files, and then all changed files. Errors of local
// files are public errors; all others are those of the channel.
func (s *syncStream) writeFrames(ctx context.Context) error {
	// Without any directory to create, a missing target still needs an empty frame.
	batches := slices.Collect(slices.Chunk(s.missingDirs, streamDirsBatch))
	if !s.targetExists && len(batches) == 0 {
		batches = [][]string{{}}
	}
	for _, batch := range batches {
		frame, err := frameHeader(struct {
			Op   string   `json:"op"`
			Dirs []string `json:"dirs"`
		}{"dirs", batch})
		if err != nil {
			return err
		}
		if err := s.write(ctx, frame); err != nil {
			return err
		}
	}
	chunk := make([]byte, fileChunkSize)
	for _, group := range []struct {
		names []string
		isNew bool
	}{{s.created, true}, {s.updated, false}} {
		for _, name := range group.names {
			if err := s.writeFile(ctx, name, group.isNew, chunk); err != nil {
				return err
			}
		}
	}
	if err := s.write(ctx, make([]byte, 4)); err != nil {
		return err
	}
	_ = s.proc.Stdin().Close() // The receiver may have ended already; the reader finds out if it failed.
	return nil
}

// frameHeader encodes the start of a frame. What follows it depends on the header.
func frameHeader(header any) ([]byte, error) {
	text, err := asciiJSON(header)
	if err != nil {
		return nil, err
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(text))), text...), nil
}

func (s *syncStream) writeFile(ctx context.Context, name string, isNew bool, chunk []byte) error {
	entry := s.local.files[name]
	source, err := entry.open()
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }() // Nothing was written that could get lost.
	header, err := frameHeader(struct {
		Rel    string `json:"rel"`
		Size   int64  `json:"size"`
		IsNew  bool   `json:"is_new"`
		IsExec bool   `json:"is_exec"`
	}{name, entry.size, isNew, entry.executable})
	if err != nil {
		return err
	}
	for {
		n, err := readChunk(source, chunk)
		if err != nil {
			return err
		}
		data := chunk[:n]
		if header != nil { // It goes out with the first data, so that small files take a single packet.
			data, header = append(header, data...), nil
		}
		if len(data) == 0 {
			return nil
		}
		if err := s.write(ctx, data); err != nil {
			return err
		}
		s.progress.addBytes(n, name)
	}
}

func (s *syncStream) write(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := s.proc.Stdin().Write(data)
	s.touch()
	return err
}

// stderrTail collects the first part of what a process prints on stderr, and discards the rest.
type stderrTail struct {
	done chan struct{}
	mu   sync.Mutex
	text []byte
}

func collectStderr(stderr io.Reader) *stderrTail {
	t := &stderrTail{done: make(chan struct{})}
	go func() {
		defer close(t.done)
		_, _ = io.Copy(t, stderr) // Only diagnostics.
	}()
	return t
}

func (t *stderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text = append(t.text, p[:min(len(p), streamStderrLimit-len(t.text))]...)
	return len(p), nil
}

func (t *stderrTail) wait(limit time.Duration) {
	timeout := time.NewTimer(limit)
	defer timeout.Stop()
	select {
	case <-t.done:
	case <-timeout.C:
	}
}

// note returns the text as the end of an error message.
func (t *stderrTail) note() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if text := pytext.Strip(decodeLossy(t.text)); text != "" {
		return ": " + text
	}
	return ""
}
