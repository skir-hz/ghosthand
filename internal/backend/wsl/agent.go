package wsl

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
)

// Wire format of wsl_fs.py: [u32be meta_len][JSON meta][u32be payload_len][payload], one request at a time.
const (
	maxFrame = 16 << 20
	// ioChunk is the largest payload of one read or write request.
	ioChunk = 1 << 20
	// exitGrace lets the agent leave on its own after its stdin was closed.
	exitGrace = time.Second
)

// agent is the client of the persistent wsl_fs.py process and implements backend.FileSystem.
type agent struct {
	child       *child
	diagnostics *tailBuffer

	turn      chan struct{} // One-slot semaphore: the pipe carries a single request at a time.
	broken    atomic.Bool
	closeOnce sync.Once
}

// tailBuffer keeps the beginning of a stream and discards the rest.
type tailBuffer struct {
	mu   sync.Mutex
	data []byte
	eof  chan struct{}
}

func (b *tailBuffer) fill(r io.Reader) {
	defer close(b.eof)
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		b.mu.Lock()
		b.data = append(b.data, buf[:min(n, diagnosticLimit-len(b.data))]...)
		b.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// bytes returns what was read until the stream ended or ctx is done.
func (b *tailBuffer) bytes(ctx context.Context) []byte {
	select {
	case <-b.eof:
	case <-ctx.Done():
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.data)
}

func newAgent(p *child) *agent {
	a := &agent{child: p, diagnostics: &tailBuffer{eof: make(chan struct{})}, turn: make(chan struct{}, 1)}
	go a.diagnostics.fill(p.stderr) // An unread stderr pipe would eventually block the agent.
	return a
}

func (a *agent) isClosed() bool { return a.broken.Load() || a.child.exited() }

// fail gives up on the pipe. After an interrupted exchange nobody knows which reply comes next, so the
// process is killed and the session has to be reopened.
func (a *agent) fail() {
	a.broken.Store(true)
	a.child.kill()
}

func (a *agent) Close() error {
	a.closeOnce.Do(func() {
		if !a.broken.Swap(true) {
			_ = a.child.stdin.Close()
			a.child.waitExit(exitGrace)
		}
		a.child.terminate()
	})
	return nil
}

// frameError means the stream did not contain a valid frame. received is what was read instead, which
// during the handshake is usually an error message of wsl.exe.
type frameError struct {
	received []byte
	cause    error
}

func (e *frameError) Error() string {
	return fmt.Sprintf("invalid frame from the WSL file agent: %v", e.cause)
}

func readFrame(r io.Reader) (meta, payload []byte, err error) {
	var received []byte
	for _, part := range []*[]byte{&meta, &payload} {
		header := make([]byte, 4)
		n, err := io.ReadFull(r, header)
		received = append(received, header[:n]...)
		if err != nil {
			return nil, nil, &frameError{received, err}
		}
		length := binary.BigEndian.Uint32(header)
		if length > maxFrame {
			return nil, nil, &frameError{received, errors.New("frame too large")}
		}
		*part = make([]byte, length)
		if n, err = io.ReadFull(r, *part); err != nil {
			return nil, nil, &frameError{append(received, (*part)[:n]...), err}
		}
	}
	return meta, payload, nil
}

type failureReply struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

type helloReply struct {
	Distro      string   `json:"distro"`
	User        string   `json:"user"`
	UID         *int     `json:"uid"` // Never default to 0, which is root.
	Root        string   `json:"root"`
	RootIsDir   bool     `json:"root_isdir"`
	DrvFSMounts []string `json:"drvfs_mounts"`
	CleanPath   string   `json:"clean_path"`
}

// exchange performs one request without any locking or cancellation. A failure reported by the agent
// leaves the pipe usable; a *frameError does not.
func (a *agent) exchange(request map[string]any, payload []byte, reply any) ([]byte, error) {
	meta, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, 8+len(meta)+len(payload))
	frame = append(binary.BigEndian.AppendUint32(frame, uint32(len(meta))), meta...)
	frame = append(binary.BigEndian.AppendUint32(frame, uint32(len(payload))), payload...)
	// If the process is gone, reading reports it together with its last words.
	_, _ = a.child.stdin.Write(frame)
	rawReply, data, err := readFrame(a.child.stdout)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(bytes.TrimSpace(rawReply), []byte("{")) { // null would decode without an error.
		return nil, &frameError{rawReply, errors.New("frame metadata must be a JSON object")}
	}
	var failure failureReply
	if err := json.Unmarshal(rawReply, &failure); err != nil {
		return nil, &frameError{rawReply, err}
	}
	if failure.Error != "" {
		return nil, mapFailure(failure)
	}
	if reply != nil {
		if err := json.Unmarshal(rawReply, reply); err != nil {
			return nil, &frameError{rawReply, err}
		}
	}
	return data, nil
}

func mapFailure(failure failureReply) error {
	kind, ok := map[string]error{
		"not_found": backend.ErrNotFound, "not_dir": backend.ErrNotDir, "exists": backend.ErrExists,
		"not_empty": backend.ErrNotEmpty, "permission": backend.ErrPermission, "unsupported": backend.ErrUnsupported,
	}[failure.Error]
	if !ok {
		kind = backend.ErrIO
	}
	return backend.Wrap(kind, errors.New(failure.Message))
}

// call performs one request. Canceling ctx while waiting for a turn is harmless; canceling it later
// costs the session, which is reported as a lost connection so that callers reconnect.
// reply must only be used after a nil error, since an interrupted exchange may still write to it.
func (a *agent) call(ctx context.Context, request map[string]any, payload []byte, reply any) ([]byte, error) {
	for _, value := range request {
		// JSON encoding would silently replace invalid bytes and address a different file.
		if text, ok := value.(string); ok && !utf8.ValidString(text) {
			return nil, backend.Wrap(backend.ErrIO, errors.New("path is not valid UTF-8"))
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case a.turn <- struct{}{}:
		defer func() { <-a.turn }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if a.isClosed() {
		return nil, backend.Wrap(backend.ErrConnectionLost, errors.New("WSL file agent is closed"))
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := a.exchange(request, payload, reply)
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		var broken *frameError
		if errors.As(r.err, &broken) {
			a.fail()
			return nil, backend.Wrap(backend.ErrConnectionLost, broken)
		}
		return r.data, r.err
	case <-ctx.Done():
		a.fail()
		return nil, backend.Wrap(backend.ErrConnectionLost, ctx.Err())
	}
}
