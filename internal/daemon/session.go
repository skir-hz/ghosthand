package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
)

// Session executes actions for one project and owns its remote connection. Methods must be safe for
// concurrent use; Close is called once, after the last Call returned or on forced shutdown.
type Session interface {
	Call(ctx context.Context, action string, args Args) (any, error)
	Status() SessionStatus
	Close() error
}

// SessionStatus is the per-session part of daemon.status.
type SessionStatus struct {
	// Target is the resolved user@host once connected, and the configured target before that.
	Target    string
	Connected bool
}

// SessionOptions is everything a ProjectFactory needs to build a session.
type SessionOptions struct {
	Settings       *config.Settings
	SudoEnabled    bool
	OutputCacheDir string
}

// ProjectFactory builds a session. It must not connect, because it runs under the pool lock.
type ProjectFactory func(SessionOptions) (Session, error)

// placeholderSession answers validated requests until the remote backends land in M1a and later.
type placeholderSession struct{ options SessionOptions }

func newPlaceholderSession(options SessionOptions) (Session, error) {
	return placeholderSession{options}, nil
}

func (s placeholderSession) Call(_ context.Context, action string, _ Args) (any, error) {
	if action == "sudo" && !s.options.SudoEnabled {
		return nil, errs.New(errs.SudoDisabled, "Desktop sudo approval is disabled")
	}
	return nil, errs.WithDetails(errs.NotImplemented,
		"Action is not implemented in this build: "+action, map[string]any{"action": action})
}

func (s placeholderSession) Status() SessionStatus {
	return SessionStatus{Target: s.options.Settings.Target()}
}

func (s placeholderSession) Close() error { return nil }

type sessionKey struct{ root, envFile string }

// pooledSession is a Session with the fingerprints it was built from and its in-flight lease count.
// Once retired it takes no new leases and closes when the last one is released.
type pooledSession struct {
	Session
	key         sessionKey
	sudoEnabled bool
	env         config.EnvFingerprint
	policy      config.Fingerprint
	sshConfig   config.Fingerprint
	isWSL       bool

	leases    int // Guarded by pool.mu, like retired.
	retired   bool
	closeOnce sync.Once
	closed    chan struct{}
}

// pool shares one session per project root or explicit env file.
type pool struct {
	factory ProjectFactory

	mu     sync.Mutex
	active []*pooledSession // In creation order, which is also the status order.
	// retiring holds sessions removed from active whose close has not finished.
	retiring map[*pooledSession]bool
}

func newPool(factory ProjectFactory) *pool {
	return &pool{factory: factory, retiring: map[*pooledSession]bool{}}
}

// sshConfigFingerprint tracks ~/.ssh/config edits, which can change alias resolution.
func sshConfigFingerprint() (config.Fingerprint, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return config.Fingerprint{}, err
	}
	return config.FileFingerprint(filepath.Join(home, ".ssh", "config"), false)
}

// lease returns the current session for key, rebuilding it when any configuration changed. The caller
// must release it exactly once.
func (p *pool) lease(ctx context.Context, key sessionKey, policy userPolicy) (*pooledSession, error) {
	session, outdated, err := p.acquire(key, policy)
	// A busy outdated session is closed by its last lease instead, so its in-flight work finishes.
	if outdated != nil {
		p.close(ctx, outdated)
	}
	return session, err
}

// acquire returns the leased session plus a replaced idle session that must be closed.
func (p *pool) acquire(key sessionKey, policy userPolicy) (session, outdated *pooledSession, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	env, err := config.ConfigFingerprint(key.root, key.envFile)
	if err != nil {
		if key.envFile != "" {
			return nil, nil, errs.New(errs.ConfigInvalid, "Invalid env file path: "+key.envFile)
		}
		return nil, nil, errs.New(errs.InvalidArgument, "Invalid project_dir path: "+key.root)
	}
	// Taken before the settings are read, so an edit in between triggers a rebuild. WSL projects do not
	// use the file and must work without it.
	sshConfig, sshErr := sshConfigFingerprint()
	index := slices.IndexFunc(p.active, func(s *pooledSession) bool { return s.key == key })
	if index >= 0 {
		current := p.active[index]
		if current.env == env && current.policy == policy.fingerprint && (current.isWSL || sshErr == nil && current.sshConfig == sshConfig) {
			current.leases++
			return current, nil, nil
		}
		if p.retire(current); current.leases == 0 {
			outdated = current
		}
	}
	session, err = p.build(key, policy, sshErr)
	if err != nil {
		return nil, outdated, err
	}
	session.env, session.policy, session.sshConfig = env, policy.fingerprint, sshConfig
	session.leases = 1
	p.active = append(p.active, session)
	return session, outdated, nil
}

func (p *pool) build(key sessionKey, policy userPolicy, sshErr error) (*pooledSession, error) {
	settings, err := config.LoadSettings(config.LoadOptions{CWD: key.root, EnvFile: key.envFile, ProcessEnv: false})
	if err != nil {
		return nil, err
	}
	if sshErr != nil && !settings.IsWSL() {
		return nil, errs.New(errs.ConfigInvalid, "Cannot read OpenSSH client configuration")
	}
	cacheDir, err := ipc.OutputCacheDir(key.root, key.envFile)
	if err != nil {
		return nil, err
	}
	options := SessionOptions{Settings: settings, SudoEnabled: policy.SudoAllowed(key.root), OutputCacheDir: cacheDir}
	session, err := p.factory(options)
	if err != nil {
		return nil, err
	}
	return &pooledSession{
		Session: session, key: key, sudoEnabled: options.SudoEnabled, isWSL: settings.IsWSL(),
		closed: make(chan struct{}),
	}, nil
}

// retire removes a session from the pool; p.mu must be held. A retired session may briefly coexist
// with its replacement, so new requests never wait for old in-flight work.
func (p *pool) retire(session *pooledSession) {
	p.active = slices.DeleteFunc(p.active, func(s *pooledSession) bool { return s == session })
	session.retired = true
	p.retiring[session] = true
}

func (p *pool) release(ctx context.Context, session *pooledSession) {
	p.mu.Lock()
	session.leases--
	last := session.retired && session.leases == 0
	p.mu.Unlock()
	if last {
		p.close(ctx, session)
	}
}

// close closes a retired session exactly once and waits for it, or for ctx; the close itself always
// runs to completion in the background.
func (p *pool) close(ctx context.Context, session *pooledSession) {
	session.closeOnce.Do(func() {
		go func() {
			defer close(session.closed)
			_ = session.Close() // The session is gone either way; nobody could act on the error.
			p.mu.Lock()
			delete(p.retiring, session)
			p.mu.Unlock()
		}()
	})
	select {
	case <-session.closed:
	case <-ctx.Done():
	}
}

// retireAll retires every pooled session and returns how many there were. Busy sessions close on
// their last release, unless force closes everything that is still open.
func (p *pool) retireAll(ctx context.Context, force bool) int {
	p.mu.Lock()
	sessions := slices.Clone(p.active)
	for _, session := range sessions {
		p.retire(session)
	}
	var closing []*pooledSession
	for session := range p.retiring {
		if force || session.leases == 0 {
			closing = append(closing, session)
		}
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, session := range closing {
		wg.Go(func() { p.close(ctx, session) })
	}
	wg.Wait()
	return len(sessions)
}

type sessionReport struct {
	ProjectDir  string `json:"project_dir"`
	Target      string `json:"target"`
	SudoEnabled bool   `json:"sudo_enabled"`
	Connected   bool   `json:"connected"`
	EnvFile     string `json:"env_file,omitempty"`
}

func (p *pool) report() []sessionReport {
	p.mu.Lock()
	sessions := slices.Clone(p.active)
	p.mu.Unlock()
	reports := make([]sessionReport, 0, len(sessions))
	for _, session := range sessions {
		status := session.Status()
		reports = append(reports, sessionReport{
			ProjectDir: session.key.root, Target: status.Target, SudoEnabled: session.sudoEnabled,
			Connected: status.Connected, EnvFile: session.key.envFile,
		})
	}
	return reports
}

// userPolicy is one consistent config.toml snapshot.
type userPolicy struct {
	config.UserConfig
	fingerprint config.Fingerprint
}

// policyStore hot-reloads config.toml whenever its fingerprint changes.
type policyStore struct {
	path string

	mu      sync.Mutex
	current userPolicy
	failed  bool // The last load failed, so current is outdated even if the fingerprint still matches.
}

func newPolicyStore(path string) *policyStore {
	return &policyStore{path: path, current: userPolicy{UserConfig: config.DefaultUserConfig()}}
}

// load returns the current policy. After a failure every later call reads the file again and reports
// CONFIG_INVALID until that succeeds; the outdated policy is never returned.
func (s *policyStore) load(force bool) (userPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fingerprint, err := config.FileFingerprint(s.path, false)
	if err != nil {
		s.failed = true
		return userPolicy{}, errs.New(errs.ConfigInvalid, "Cannot read user config "+s.path+": "+err.Error())
	}
	if force || s.failed || fingerprint != s.current.fingerprint {
		loaded, err := config.LoadUserConfig(s.path)
		s.failed = err != nil
		if err != nil {
			return userPolicy{}, err
		}
		s.current = userPolicy{loaded, fingerprint}
	}
	return s.current, nil
}

// idleTimeout is the last valid setting; a broken config.toml must not change the daemon lifetime.
func (s *policyStore) idleTimeout() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Duration(s.current.IdleTimeoutSeconds) * time.Second
}
