package backend

import (
	"context"
	"sync"
	"time"
)

// CloseTimeout bounds a teardown, so a dead peer cannot block shutdown.
const CloseTimeout = 5 * time.Second

// CloseBounded runs a close function to completion in the background and waits for it at most
// CloseTimeout. It takes no context on purpose: canceling a request must not leak its connection.
func CloseBounded(closeFn func() error) error { return closeBounded(closeFn, CloseTimeout) }

func closeBounded(closeFn func() error, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- closeFn() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return Wrap(ErrTimeout, nil)
	}
}

// managedSession gives every opened session an identity: comparing Session values directly would panic
// for implementations of a non-comparable type.
type managedSession struct{ Session }

// Manager shares one lazily opened session between concurrent operations.
type Manager struct {
	opener Opener
	// connecting is a one-slot semaphore instead of a mutex, so waiting for a slow connect honors ctx.
	connecting chan struct{}

	mu      sync.Mutex
	session *managedSession
}

// NewManager returns a Manager that connects on first use.
func NewManager(opener Opener) *Manager {
	return &Manager{opener: opener, connecting: make(chan struct{}, 1)}
}

// WithSession runs fn once with an open session, connecting first if needed. fn is never repeated, so
// this is the only correct choice for operations that change anything. If fn reports a lost
// connection, the session is dropped and the next call reconnects.
func (m *Manager) WithSession(ctx context.Context, fn func(Session) error) error {
	session, err := m.acquire(ctx)
	if err != nil {
		return err
	}
	err = fn(session.Session)
	if IsReconnectable(err) {
		m.discard(session)
	}
	return err
}

// RunIdempotent is WithSession for read-only operations: if the connection is lost, fn runs once more
// on a new session.
func (m *Manager) RunIdempotent(ctx context.Context, fn func(Session) error) error {
	err := m.WithSession(ctx, fn)
	if IsReconnectable(err) && ctx.Err() == nil {
		err = m.WithSession(ctx, fn)
	}
	return err
}

// Current returns the open session, or nil when not connected.
func (m *Manager) Current() Session {
	if session := m.current(); session != nil {
		return session.Session
	}
	return nil
}

func (m *Manager) current() *managedSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil || m.session.Conn().IsClosed() {
		return nil
	}
	return m.session
}

// Close closes the session, waiting for a connection attempt in progress. A later call reconnects.
func (m *Manager) Close() error {
	m.connecting <- struct{}{}
	defer func() { <-m.connecting }()
	return closeSession(m.swap(nil))
}

func (m *Manager) acquire(ctx context.Context) (*managedSession, error) {
	select {
	case m.connecting <- struct{}{}:
		defer func() { <-m.connecting }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if session := m.current(); session != nil {
		return session, nil
	}
	_ = closeSession(m.swap(nil)) // Release what is left of a connection that died while idle.
	opened, err := m.opener.Open(ctx)
	if err != nil {
		return nil, err
	}
	session := &managedSession{opened}
	m.swap(session)
	return session, nil
}

// discard closes a broken session. Several operations usually notice the loss at once, so the shared
// session is only dropped if nobody has replaced it yet.
func (m *Manager) discard(broken *managedSession) {
	m.mu.Lock()
	current := m.session == broken
	if current {
		m.session = nil
	}
	m.mu.Unlock()
	if current {
		_ = closeSession(broken)
	}
}

func (m *Manager) swap(next *managedSession) (previous *managedSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	previous, m.session = m.session, next
	return previous
}

func closeSession(session *managedSession) error {
	if session == nil {
		return nil
	}
	return CloseBounded(session.Close)
}
