package ssh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/skir-hz/ghosthand/internal/backend"
)

const (
	keepaliveRequest   = "keepalive@openssh.com"
	keepaliveMaxMissed = 3
)

// hop is one established SSH connection of the chain.
type hop struct {
	client *xssh.Client
	done   chan struct{} // Closed once the transport has ended for any reason.
}

func newHop(client *xssh.Client, keepalive time.Duration) *hop {
	h := &hop{client: client, done: make(chan struct{})}
	go func() {
		_ = client.Wait()
		close(h.done)
	}()
	if keepalive > 0 {
		go h.keepAlive(keepalive)
	}
	return h
}

// keepAlive closes the connection once the peer has missed keepaliveMaxMissed intervals in a row. Any
// reply counts, including the refusal that servers send for this unknown request type.
func (h *hop) keepAlive(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	replies := make(chan struct{}, 1)
	waiting, missed := false, 0
	for {
		select {
		case <-h.done:
			return
		case <-replies:
			waiting, missed = false, 0
		case <-ticker.C:
			if waiting {
				if missed++; missed >= keepaliveMaxMissed {
					_ = h.client.Close()
					return
				}
				continue
			}
			waiting = true
			go func() {
				if _, _, err := h.client.SendRequest(keepaliveRequest, true, nil); err == nil {
					replies <- struct{}{}
				}
			}()
		}
	}
}

// connection is the chain of hops; the last one is the target.
type connection struct {
	hops      []*hop
	closeOnce sync.Once
}

func (c *connection) client() *xssh.Client { return c.hops[len(c.hops)-1].client }

// dial opens a stream to address, directly or through the last hop. ip is the peer address if known; it
// is empty behind a jump host, which resolves the name itself.
func (c *connection) dial(ctx context.Context, address string) (conn net.Conn, ip string, err error) {
	if len(c.hops) > 0 {
		conn, err = c.client().DialContext(ctx, "tcp", address)
		return conn, "", err
	}
	var dialer net.Dialer
	conn, err = dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, "", err
	}
	if remote, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		ip = remote.IP.String()
	}
	return conn, ip, nil
}

func (c *connection) EnvInfo() backend.EnvInfo {
	return backend.EnvInfo{Transport: backend.TransportSSH}
}

func (c *connection) IsClosed() bool {
	for _, h := range c.hops {
		select {
		case <-h.done:
			return true
		default:
		}
	}
	return false
}

// Close closes all hops at once, from the target back to the first jump host, and waits at most
// CloseTimeout in total. No hop may wait for another: closing a tunneled hop sends a message through the
// jump host, which blocks if that host is dead, until its own socket is closed.
func (c *connection) Close() (err error) {
	c.closeOnce.Do(func() {
		err = backend.CloseBounded(func() error {
			for _, h := range slices.Backward(c.hops) {
				go func() { _ = h.client.Close() }() // The hop is unusable either way.
			}
			for _, h := range c.hops {
				<-h.done
			}
			return nil
		})
	})
	return err
}

// alive asks the server for a reply. The library reports a lost connection and a channel that the server
// closed on its own with the same io.EOF, and only the first may trigger a reconnect.
func (c *connection) alive() bool {
	if c.IsClosed() {
		return false
	}
	return backend.CloseBounded(func() error {
		_, _, err := c.client().SendRequest(keepaliveRequest, true, nil)
		return err
	}) == nil
}

// channelError classifies a failure to open or set up a channel.
func (c *connection) channelError(err error) error {
	var refused *xssh.OpenChannelError
	if errors.As(err, &refused) || c.alive() {
		return backend.Wrap(backend.ErrChannelOpen, err)
	}
	return backend.Wrap(backend.ErrConnectionLost, err)
}

// await runs op, which cannot be canceled itself, and stops waiting once ctx is done. The result of an
// abandoned op is passed to discard so it can be released.
func await[T any](ctx context.Context, op func() (T, error), discard func(T)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := op()
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-ctx.Done():
		if discard != nil {
			go func() {
				if r := <-done; r.err == nil {
					discard(r.value)
				}
			}()
		}
		return zero, ctx.Err()
	}
}

func (c *connection) Run(ctx context.Context, command string, stdin []byte) (backend.CompletedProcess, error) {
	var stdout, stderr bytes.Buffer
	p, err := c.start(ctx, command, func(s *xssh.Session) error {
		s.Stdout, s.Stderr = &stdout, &stderr
		return nil
	})
	if err != nil {
		return backend.CompletedProcess{}, err
	}
	defer func() { _ = p.Close() }()
	go func() {
		// A command may exit without reading its input, so a write error means nothing here.
		_, _ = p.stdin.Write(stdin)
		_ = p.stdin.Close()
	}()
	status, err := await(ctx, p.Wait, nil)
	if err != nil {
		return backend.CompletedProcess{}, err
	}
	return backend.CompletedProcess{ExitStatus: status, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

func (c *connection) CreateProcess(ctx context.Context, command string) (backend.Process, error) {
	var stdout, stderr io.Reader
	p, err := c.start(ctx, command, func(s *xssh.Session) (err error) {
		if stdout, err = s.StdoutPipe(); err == nil {
			stderr, err = s.StderrPipe()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	p.stdout, p.stderr = stdout, stderr
	return p, nil
}

// start opens a session channel, lets connect attach the output streams, and starts command.
func (c *connection) start(ctx context.Context, command string, connect func(*xssh.Session) error) (*process, error) {
	return await(ctx, func() (*process, error) {
		s, err := c.client().NewSession()
		if err != nil {
			return nil, c.channelError(err)
		}
		p := &process{conn: c, session: s}
		p.wait = sync.OnceValues(p.waitOnce)
		if p.stdin, err = s.StdinPipe(); err == nil {
			err = connect(s)
		}
		if err == nil {
			err = s.Start(command)
		}
		if err != nil {
			_ = s.Close()
			return nil, c.channelError(err)
		}
		return p, nil
	}, func(p *process) { _ = p.Close() })
}

type process struct {
	conn    *connection
	session *xssh.Session
	stdin   io.WriteCloser
	stdout  io.Reader
	stderr  io.Reader
	wait    func() (*int, error) // The library supports a single Wait call only.
	closed  atomic.Bool
}

func (p *process) Stdin() io.WriteCloser { return p.stdin }
func (p *process) Stdout() io.Reader     { return p.stdout }
func (p *process) Stderr() io.Reader     { return p.stderr }
func (p *process) Wait() (*int, error)   { return p.wait() }

func (p *process) waitOnce() (*int, error) {
	err := p.session.Wait()
	status := 0
	var exit *xssh.ExitError
	var missing *xssh.ExitMissingError
	switch {
	case err == nil:
		return &status, nil
	case errors.As(err, &exit):
		status = exit.ExitStatus()
		return &status, nil
	case errors.As(err, &missing):
		// Unknown is not success. Without a status the connection may be gone as well.
		if !p.closed.Load() && !p.conn.alive() {
			return nil, backend.Wrap(backend.ErrConnectionLost, err)
		}
		return nil, nil
	}
	return nil, backend.Wrap(backend.ErrIO, err)
}

// Terminate implements backend.Terminator. Whether the signal reaches the command is up to the server.
func (p *process) Terminate() error {
	if err := p.session.Signal(xssh.SIGTERM); err != nil {
		return backend.Wrap(backend.ErrIO, err)
	}
	return nil
}

// Close abandons the command. The server decides what happens to it, so callers that need it gone must
// kill its process group first.
func (p *process) Close() error {
	p.closed.Store(true)
	if err := p.session.Close(); err != nil && !errors.Is(err, io.EOF) {
		return backend.Wrap(backend.ErrIO, err)
	}
	return nil
}
