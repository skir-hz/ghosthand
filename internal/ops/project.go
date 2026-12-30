package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"sync"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// Project runs the operations of one configured project. It is safe for concurrent use.
type Project struct {
	settings    *config.Settings
	sessions    *backend.Manager
	executor    *Executor
	outputs     *OutputCache
	jobLogs     jobLogCache
	sudoEnabled bool

	// sudoSlot admits one sudo request at a time, so that there is never more than one approval dialog.
	sudoSlot    chan struct{}
	approveSudo sudoApprover

	writeMu sync.Mutex // Held while an operation changes files. Taken before anything in sessions.

	mu        sync.Mutex
	ownerConn backend.Connection // The connection that owners belongs to.
	owners    *ownerCache
}

// NewProject returns a Project that takes its connections from sessions. It does not connect. See
// NewOutputCache for outputCacheDir.
func NewProject(settings *config.Settings, sessions *backend.Manager, sudoEnabled bool, outputCacheDir string) *Project {
	executor := NewExecutor(settings, sessions)
	executor.outputs = NewOutputCache(outputCacheDir)
	return &Project{
		settings: settings, sessions: sessions, executor: executor, outputs: executor.outputs, sudoEnabled: sudoEnabled,
		sudoSlot: make(chan struct{}, 1), approveSudo: approveOnDesktop,
	}
}

// Target returns the resolved target while connected, and the configured one otherwise.
func (p *Project) Target() (target string, connected bool) {
	if session := p.sessions.Current(); session != nil {
		return session.Target(), true
	}
	return p.settings.Target(), false
}

// Close closes the connection. A later operation reconnects.
func (p *Project) Close() error { return p.sessions.Close() }

// envelope identifies a request and tells what it worked on. This is part of every result, and of the
// details of every error.
type envelope interface {
	setTarget(target string)
	details() map[string]any
}

// Envelope is the envelope of operations on files.
type Envelope struct {
	RequestID string `json:"request_id"`
	Target    string `json:"target"`
	// Path is the requested path at first, and becomes more precise while the operation resolves it.
	Path string `json:"path"`
	// Paths lists all resolved targets of a search for several paths.
	Paths []string `json:"paths,omitempty"`
}

func (p *Project) newEnvelope(requested string) *Envelope {
	target, _ := p.Target()
	return &Envelope{RequestID: randomHex(6), Target: target, Path: requested}
}

func (e *Envelope) setTarget(target string) { e.Target = target }

func (e *Envelope) details() map[string]any {
	details := map[string]any{"request_id": e.RequestID, "target": e.Target, "path": e.Path}
	if e.Paths != nil {
		details["paths"] = e.Paths
	}
	return details
}

// subject is the envelope of operations on commands, jobs, and cached output.
type subject struct {
	requestID, target string
	// ids holds what the operation works on under its JSON name: cwd, job_id, or output_id.
	ids map[string]string
}

func (p *Project) newSubject(name, value string) *subject {
	target, _ := p.Target()
	return &subject{randomHex(6), target, map[string]string{name: value}}
}

func (s *subject) setTarget(target string) { s.target = target }

func (s *subject) details() map[string]any {
	details := map[string]any{"request_id": s.requestID, "target": s.target}
	for name, value := range s.ids {
		details[name] = value
	}
	return details
}

// randomHex returns size random bytes in hexadecimal.
func randomHex(size int) string {
	id := make([]byte, size)
	_, _ = rand.Read(id) // Never fails.
	return hex.EncodeToString(id)
}

// readOnly runs op on an open session, and once more on a new one if the connection is lost. So op must
// not change anything on the target, and must not keep results of an earlier attempt.
func (p *Project) readOnly(ctx context.Context, env envelope, op func(backend.Session) error) error {
	return p.sessions.RunIdempotent(ctx, func(s backend.Session) error {
		env.setTarget(s.Target())
		return op(s)
	})
}

// once runs op on an open session and never repeats it: if the connection is lost, nobody knows how much
// of it has taken effect.
func (p *Project) once(ctx context.Context, env envelope, op func(backend.Session) error) error {
	return p.sessions.WithSession(ctx, func(s backend.Session) error {
		env.setTarget(s.Target())
		return op(s)
	})
}

// explain turns *err into the public error of a request, if there is one. A cancellation stays as it is:
// nobody waits for the reply, and the daemon has to recognize it.
func (p *Project) explain(env envelope, err *error) {
	if *err == nil || errors.Is(*err, context.Canceled) {
		return
	}
	public := backend.ToGhosthandError(*err, p.transport())
	details := env.details()
	maps.Copy(details, public.Details)
	*err = errs.WithDetails(public.ErrorCode, public.Message, details)
}

func (p *Project) transport() string {
	if p.settings.IsWSL() {
		return backend.TransportWSL
	}
	return backend.TransportSSH
}

// invalidArgument reports bad request parameters by name.
func invalidArgument(message string, fields ...string) error {
	if len(fields) == 0 {
		return errs.New(errs.InvalidArgument, message)
	}
	return errs.WithDetails(errs.InvalidArgument, message, map[string]any{"fields": fields})
}

// mustAbort reports whether an error in an optional step has to end the whole operation, because the
// connection is lost or the caller has given up.
func mustAbort(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || backend.IsReconnectable(err))
}

// interruptible runs op and stops waiting for it once ctx is done. Reading a remote file cannot be
// canceled, and a server that stopped answering would block it. op may go on in the background, so it
// must release its own resources and hand over data only through its result.
func interruptible[T any](ctx context.Context, op func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		value, err := op()
		done <- outcome{value, err}
	}()
	select {
	case out := <-done:
		return out.value, out.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

// withFile opens a remote file, passes it to read, and closes it. See interruptible for what read may do.
func withFile[T any](ctx context.Context, fs backend.FileSystem, path string, read func(backend.File) (T, error)) (T, error) {
	return interruptible(ctx, func() (T, error) {
		file, err := fs.Open(ctx, path, backend.OpenOptions{Mode: backend.OpenRead})
		if err != nil {
			var zero T
			return zero, err
		}
		defer func() { _ = file.Close() }() // Nothing was written that could get lost.
		return read(file)
	})
}
