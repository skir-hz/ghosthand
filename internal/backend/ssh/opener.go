// Package ssh implements the backend contract over x/crypto/ssh and pkg/sftp.
//
// Everything security relevant is explicit here because the libraries do not do it: strict known_hosts
// lookup with derived host key algorithms, a deadline for whole handshakes, and credentials that never
// reach a jump host.
package ssh

import (
	"context"
	"errors"
	"io"
	"net"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const defaultHandshakeTimeout = 15 * time.Second

// Opener opens SSH sessions for one project configuration.
type Opener struct {
	cfg              *config.Settings
	handshakeTimeout time.Duration
	keepalive        time.Duration
	dialAgent        func(context.Context) (net.Conn, error)
}

// Option adjusts an Opener; production code uses the defaults.
type Option func(*Opener)

// WithHandshakeTimeout bounds connecting, key exchange, and authentication of each hop.
func WithHandshakeTimeout(timeout time.Duration) Option {
	return func(o *Opener) { o.handshakeTimeout = timeout }
}

// WithKeepaliveInterval overrides SSH_KEEPALIVE_INTERVAL; zero disables keepalives.
func WithKeepaliveInterval(interval time.Duration) Option {
	return func(o *Opener) { o.keepalive = interval }
}

// WithAgentDialer replaces the connection to the system SSH agent.
func WithAgentDialer(dial func(context.Context) (net.Conn, error)) Option {
	return func(o *Opener) { o.dialAgent = dial }
}

// NewOpener returns an Opener for a project that targets an SSH host.
func NewOpener(cfg *config.Settings, options ...Option) *Opener {
	o := &Opener{
		cfg:              cfg,
		handshakeTimeout: defaultHandshakeTimeout,
		keepalive:        time.Duration(cfg.KeepaliveInterval) * time.Second,
		dialAgent:        dialSystemAgent,
	}
	for _, option := range options {
		option(o)
	}
	return o
}

type session struct {
	conn   *connection
	fs     *fileSystem
	root   string
	target string
}

func (s *session) Conn() backend.Connection { return s.conn }
func (s *session) FS() backend.FileSystem   { return s.fs }
func (s *session) Root() string             { return s.root }
func (s *session) Target() string           { return s.target }

// Close shuts down SFTP and all hops at the same time, so the whole teardown takes at most one
// CloseTimeout. In sequence, a dead jump host would stall every layer above it first.
func (s *session) Close() error {
	var wg sync.WaitGroup
	if s.fs != nil {
		wg.Go(func() { _ = s.fs.Close() }) // Ends with the connection at the latest.
	}
	err := s.conn.Close()
	wg.Wait()
	return err
}

// Open connects through all jump hosts, starts SFTP, and resolves the project root.
func (o *Opener) Open(ctx context.Context) (_ backend.Session, err error) {
	known, err := loadKnownHosts(o.cfg.KnownHosts)
	if err != nil {
		return nil, err
	}
	s := &session{conn: &connection{}, target: o.cfg.Target()}
	defer func() {
		if err != nil {
			_ = s.Close()
		}
	}()
	for _, jump := range o.cfg.Jumps {
		if err := o.addHop(ctx, s.conn, known, jump, credentials{}); err != nil {
			return nil, err
		}
	}
	target := config.Endpoint{Host: o.cfg.Host, User: o.cfg.User, Port: o.cfg.Port, Keys: o.cfg.IdentityFiles}
	if o.cfg.Key != "" {
		target.Keys = []string{o.cfg.Key}
	}
	creds := credentials{password: o.cfg.Password, passphrase: o.cfg.KeyPassphrase}
	if err := o.addHop(ctx, s.conn, known, target, creds); err != nil {
		return nil, err
	}
	if s.fs, err = openFileSystem(ctx, s.conn); err != nil {
		return nil, err
	}
	if s.root, err = resolveRoot(ctx, s.fs, o.cfg.Root); err != nil {
		return nil, err
	}
	return s, nil
}

func resolveRoot(ctx context.Context, fs *fileSystem, configured string) (string, error) {
	const message = "REMOTE_PROJECT_ROOT must resolve to a directory"
	root, err := fs.Realpath(ctx, configured)
	if errors.Is(err, backend.ErrNotFound) {
		return "", backend.Failure(backend.ErrNotFound, errs.PathNotFound, message, err)
	}
	if err != nil {
		return "", err
	}
	isDir, err := fs.IsDir(ctx, root)
	if err != nil {
		return "", err
	}
	if !path.IsAbs(root) || !isDir {
		return "", backend.Failure(backend.ErrNotFound, errs.PathNotFound, message, nil)
	}
	return root, nil
}

// addHop connects to endpoint, through the last hop of conn if there is one, and appends it to conn.
func (o *Opener) addHop(ctx context.Context, conn *connection, known knownHosts, endpoint config.Endpoint, creds credentials) error {
	hopCtx, cancel := context.WithTimeout(ctx, o.handshakeTimeout)
	defer cancel()
	client, err := o.handshake(hopCtx, conn, known, endpoint, creds)
	if err != nil {
		// Only this hop ran out of time; a deadline or cancellation of the caller is reported as such.
		if hopCtx.Err() != nil && ctx.Err() == nil {
			return backend.Wrap(backend.ErrTimeout, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	conn.hops = append(conn.hops, newHop(client, o.keepalive))
	return nil
}

func (o *Opener) handshake(ctx context.Context, conn *connection, known knownHosts, endpoint config.Endpoint, creds credentials) (*xssh.Client, error) {
	// Load keys first: a configuration mistake should not depend on the host being reachable.
	methods, release, err := o.authMethods(ctx, endpoint.Keys, creds)
	if err != nil {
		return nil, err
	}
	defer release()

	address := net.JoinHostPort(endpoint.Host, strconv.Itoa(endpoint.Port))
	raw, ip, err := conn.dial(ctx, address)
	if err != nil {
		return nil, connectFailure(err)
	}
	keys, err := known.lookup(endpoint.Host, ip, endpoint.Port)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	algorithms := keys.algorithms()
	if len(algorithms) == 0 {
		_ = raw.Close()
		return nil, backend.Wrap(backend.ErrHostKeyFailed, errors.New("no usable known_hosts entry"))
	}
	var verified atomic.Bool // Also set again by later key re-exchanges.
	var rejected atomic.Pointer[error]
	clientConfig := &xssh.ClientConfig{
		User:              endpoint.User,
		Auth:              methods,
		HostKeyAlgorithms: algorithms,
		HostKeyCallback: func(address string, remote net.Addr, key xssh.PublicKey) error {
			if err := keys.verify(address, remote, key); err != nil {
				rejected.Store(&err)
				return err
			}
			verified.Store(true)
			return nil
		},
	}

	type result struct {
		client *xssh.Client
		err    error
	}
	done := make(chan result, 1)
	go func() {
		c, channels, requests, err := xssh.NewClientConn(raw, address, clientConfig)
		if err != nil {
			done <- result{err: err}
			return
		}
		done <- result{client: xssh.NewClient(c, channels, requests)}
	}()
	select {
	case r := <-done:
		if r.err == nil {
			return r.client, nil
		}
		if err := rejected.Load(); err != nil {
			return nil, backend.Wrap(backend.ErrHostKeyFailed, *err)
		}
		return nil, classifyHandshake(r.err, verified.Load())
	case <-ctx.Done():
		// A tunneled connection has no deadlines, and closing it only unblocks the handshake once the
		// jump host answers. Even the close itself blocks if the jump host stopped reading. So do not
		// wait: closing the jump host ends the goroutine at the latest.
		go func() {
			_ = raw.Close()
			if r := <-done; r.client != nil {
				_ = r.client.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

// connectFailure reports a hop that could not be reached. It is deliberately not ErrConnectionLost:
// nothing was established that a transparent reconnect could restore.
func connectFailure(cause error) error {
	var refused *xssh.OpenChannelError
	var kind error
	if errors.As(cause, &refused) {
		kind = backend.ErrChannelOpen
	}
	return backend.Failure(kind, errs.ConnectionFailed, "SSH connection failed", cause)
}

// classifyHandshake tells authentication failures from transport failures. x/crypto has no exported type
// for them, but after host key verification only authentication is left, so what remains once network
// errors and unrelated server disconnects are excluded is an authentication failure.
func classifyHandshake(err error, hostVerified bool) error {
	var algorithms *xssh.AlgorithmNegotiationError
	if errors.As(err, &algorithms) && strings.Contains(algorithms.What, "host key") {
		return backend.Wrap(backend.ErrHostKeyFailed, err)
	}
	var network net.Error
	if !hostVerified || errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) {
		return connectFailure(err)
	}
	text := err.Error()
	if strings.Contains(text, "ssh: disconnect, reason") && !strings.Contains(strings.ToLower(text), "authentication") {
		return connectFailure(err)
	}
	return backend.Wrap(backend.ErrAuthFailed, err)
}
