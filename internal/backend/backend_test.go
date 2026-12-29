package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func TestErrorMapping(t *testing.T) {
	for _, tc := range []struct {
		err           error
		transport     string
		code, message string
	}{
		{Wrap(ErrNotFound, os.ErrNotExist), TransportSSH, errs.PathNotFound, "File or directory does not exist"},
		{ErrNotDir, TransportSSH, errs.NotADirectory, "Path is not a directory"},
		{ErrPermission, TransportWSL, errs.PermissionDenied, "Remote file access denied"},
		{ErrHostKeyFailed, TransportSSH, errs.HostKeyFailed, "SSH host key verification failed"},
		{ErrAuthFailed, TransportSSH, errs.AuthFailed, "SSH authentication or private key loading failed"},
		{ErrTimeout, TransportWSL, errs.Timeout, "WSL operation timed out"},
		{fmt.Errorf("x: %w", context.DeadlineExceeded), TransportSSH, errs.Timeout, "SSH operation timed out"},
		{Wrap(ErrConnectionLost, context.DeadlineExceeded), TransportWSL, errs.Timeout, "WSL operation timed out"},
		{ErrConnectionLost, TransportWSL, errs.ConnectionFailed, "WSL connection or channel failed"},
		{ErrChannelOpen, TransportSSH, errs.ConnectionFailed, "SSH connection or channel failed"},
		{ErrConfigInvalid, TransportSSH, errs.ConfigInvalid, "SSH connection configuration is invalid"},
		{ErrExists, TransportSSH, errs.IOError, "Remote file operation failed"},
		{ErrUnsupported, TransportSSH, errs.IOError, "Remote file operation failed"},
		{Failure(ErrNotFound, errs.PathNotFound, "specific", nil), TransportSSH, errs.PathNotFound, "specific"},
		{Failure(nil, errs.ConnectionFailed, "SSH connection failed", errors.New("secret.host refused")), TransportSSH,
			errs.ConnectionFailed, "SSH connection failed"},
		{errors.New("secret.host"), TransportSSH, errs.InternalError, "Unexpected SSH backend error"},
	} {
		got := ToGhosthandError(tc.err, tc.transport)
		if got.ErrorCode != tc.code || got.Message != tc.message {
			t.Errorf("%v: got %s %q, want %s %q", tc.err, got.ErrorCode, got.Message, tc.code, tc.message)
		}
	}
	if ToGhosthandError(nil, TransportSSH) != nil {
		t.Error("nil must stay nil")
	}
}

func TestReconnectable(t *testing.T) {
	lost := Wrap(ErrConnectionLost, io.EOF)
	if !IsReconnectable(lost) || errors.Is(lost, io.EOF) {
		t.Error("a lost connection must be reconnectable and must not look like a normal end of file")
	}
	for _, err := range []error{nil, Wrap(ErrChannelOpen, io.EOF), ErrTimeout, ErrIO, io.EOF, context.Canceled} {
		if IsReconnectable(err) {
			t.Errorf("%v must not be reconnectable", err)
		}
	}
}

func TestValidEntryName(t *testing.T) {
	for name, want := range map[string]bool{"a": true, "中 文": true, "": false, "a/b": false, `a\b`: false, "a\x00": false, "\xff": false,
		".": false, "..": false, "...": true, ".a": true} {
		if ValidEntryName([]byte(name)) != want {
			t.Errorf("%q: want %v", name, want)
		}
	}
}

type fakeConn struct {
	Connection
	closed atomic.Bool
}

func (c *fakeConn) IsClosed() bool { return c.closed.Load() }

type fakeSession struct {
	Session
	conn   fakeConn
	closes atomic.Int32
}

func (s *fakeSession) Conn() Connection { return &s.conn }
func (s *fakeSession) Close() error {
	s.conn.closed.Store(true)
	s.closes.Add(1)
	return nil
}

type fakeOpener struct {
	mu       sync.Mutex
	sessions []*fakeSession
	err      error
	gate     chan struct{}
}

func (o *fakeOpener) Open(ctx context.Context) (Session, error) {
	if o.gate != nil {
		select {
		case <-o.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return nil, o.err
	}
	s := &fakeSession{}
	o.sessions = append(o.sessions, s)
	return s, nil
}

func (o *fakeOpener) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.sessions)
}

func TestManagerSharesAndReplacesSessions(t *testing.T) {
	opener := &fakeOpener{}
	m := NewManager(opener)
	ctx := t.Context()
	if m.Current() != nil || m.Close() != nil {
		t.Error("a new manager must be disconnected")
	}
	// All of these operations see the same loss; only one new session may be opened for them.
	const workers = 8
	var ready, wg sync.WaitGroup
	ready.Add(workers)
	var calls atomic.Int32
	for range workers {
		wg.Go(func() {
			first := true
			err := m.RunIdempotent(ctx, func(Session) error {
				calls.Add(1)
				if first {
					first = false
					ready.Done()
					ready.Wait()
					return Wrap(ErrConnectionLost, nil)
				}
				return nil
			})
			if err != nil {
				t.Errorf("RunIdempotent: %v", err)
			}
		})
	}
	wg.Wait()
	if opener.count() != 2 || calls.Load() != 2*workers || opener.sessions[0].closes.Load() != 1 || opener.sessions[1].closes.Load() != 0 {
		t.Errorf("%d sessions, %d calls, closes %d/%d", opener.count(), calls.Load(),
			opener.sessions[0].closes.Load(), opener.sessions[1].closes.Load())
	}

	// A connection that died while idle is replaced before the operation starts.
	opener.sessions[1].conn.closed.Store(true)
	if err := m.WithSession(ctx, func(Session) error { return nil }); err != nil || opener.count() != 3 {
		t.Errorf("idle loss: %v, %d sessions", err, opener.count())
	}
	if err := m.Close(); err != nil || opener.sessions[2].closes.Load() != 1 {
		t.Errorf("Close: %v", err)
	}
	if err := m.WithSession(ctx, func(Session) error { return nil }); err != nil || opener.count() != 4 {
		t.Errorf("a closed manager must reconnect lazily: %v", err)
	}
}

func TestManagerDoesNotRetry(t *testing.T) {
	opener := &fakeOpener{}
	m := NewManager(opener)
	run := func(ctx context.Context, call func(context.Context, func(Session) error) error, result error) (calls int, err error) {
		err = call(ctx, func(Session) error {
			calls++
			return result
		})
		return calls, err
	}
	if calls, err := run(t.Context(), m.WithSession, Wrap(ErrConnectionLost, nil)); calls != 1 || !IsReconnectable(err) || m.Current() != nil {
		t.Errorf("non-idempotent loss: %d calls, %v", calls, err)
	}
	for _, result := range []error{Wrap(ErrChannelOpen, io.EOF), Wrap(ErrTimeout, nil), errors.New("other")} {
		if calls, err := run(t.Context(), m.RunIdempotent, result); calls != 1 || err != result || m.Current() == nil {
			t.Errorf("%v: %d calls, session kept %v", result, calls, m.Current() != nil)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	err := m.RunIdempotent(ctx, func(Session) error {
		cancel()
		return Wrap(ErrConnectionLost, context.Canceled)
	})
	if !errors.Is(err, context.Canceled) || opener.count() != 2 {
		t.Errorf("a canceled operation must not reconnect: %v, %d sessions", err, opener.count())
	}
}

func TestManagerConnectHonorsContext(t *testing.T) {
	opener := &fakeOpener{gate: make(chan struct{})}
	m := NewManager(opener)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			err := m.WithSession(ctx, func(Session) error { return nil })
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("got %v", err)
			}
		})
	}
	wg.Wait()
	close(opener.gate)
	opener.err = errors.New("refused")
	if err := m.WithSession(t.Context(), func(Session) error { return nil }); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("open error: %v", err)
	}
}

// bulkySession is not comparable: using == on two Session values holding it panics.
type bulkySession struct {
	*fakeSession
	_ []int
}

type openerFunc func(context.Context) (Session, error)

func (f openerFunc) Open(ctx context.Context) (Session, error) { return f(ctx) }

func TestManagerAcceptsAnySessionType(t *testing.T) {
	inner := &fakeOpener{}
	m := NewManager(openerFunc(func(ctx context.Context) (Session, error) {
		s, err := inner.Open(ctx)
		return bulkySession{fakeSession: s.(*fakeSession)}, err
	}))
	calls := 0
	err := m.RunIdempotent(t.Context(), func(s Session) error {
		if _, ok := s.(bulkySession); !ok {
			t.Errorf("operations must get the opened session, not %T", s)
		}
		if calls++; calls == 1 {
			return Wrap(ErrConnectionLost, nil)
		}
		return nil
	})
	if err != nil || inner.count() != 2 || inner.sessions[0].closes.Load() != 1 {
		t.Errorf("%v, %d sessions", err, inner.count())
	}
}

func TestCloseBounded(t *testing.T) {
	failure := errors.New("failure")
	if err := CloseBounded(func() error { return failure }); err != failure {
		t.Errorf("got %v", err)
	}
	release, finished := make(chan struct{}), make(chan struct{})
	err := closeBounded(func() error {
		defer close(finished)
		<-release
		return nil
	}, 10*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Errorf("got %v, want a timeout", err)
	}
	close(release)
	<-finished // The close itself is never abandoned.
}
