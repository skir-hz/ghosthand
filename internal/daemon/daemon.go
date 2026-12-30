// Package daemon implements the local session daemon: authenticated NDJSON over 127.0.0.1, one
// request per connection, pooling one Session per project.
//
// Sudo policy comes only from the user-level config.toml, whose location follows APPDATA /
// XDG_CONFIG_HOME as seen at daemon start. No CLI flag, environment variable, or project dotenv
// setting can enable it.
package daemon

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/version"
)

const (
	defaultReadTimeout  = 30 * time.Second
	defaultDrainTimeout = 3 * time.Second
	sessionCloseTimeout = 5 * time.Second
	idlePollInterval    = time.Second

	lockRetryAttempts = 13
	lockRetryInterval = 20 * time.Millisecond
)

// Daemon serves requests until it is stopped, idle for too long, or its context ends.
type Daemon struct {
	policy    *policyStore
	pool      *pool
	token     string
	port      int
	startedAt time.Time
	gitCommit *string

	readTimeout  time.Duration
	drainTimeout time.Duration

	mu           sync.Mutex
	active       int
	draining     bool // Rejects new requests with DAEMON_STOPPING.
	closing      bool // Refuses new connections; set once shutdown starts waiting for handlers.
	lastActivity time.Time
	conns        map[net.Conn]bool

	stopOnce sync.Once
	stopped  chan struct{}
	handlers sync.WaitGroup
}

// New creates a daemon reading policy from configPath. A nil factory installs the placeholder that
// answers every valid remote action with NOT_IMPLEMENTED.
func New(configPath string, factory ProjectFactory) *Daemon {
	if factory == nil {
		factory = newPlaceholderSession
	}
	secret := make([]byte, 32)
	_, _ = rand.Read(secret) // Never fails: crypto/rand aborts the process instead.
	d := &Daemon{
		policy:       newPolicyStore(configPath),
		pool:         newPool(factory),
		token:        base64.RawURLEncoding.EncodeToString(secret),
		startedAt:    time.Now(),
		readTimeout:  defaultReadTimeout,
		drainTimeout: defaultDrainTimeout,
		lastActivity: time.Now(),
		conns:        map[net.Conn]bool{},
		stopped:      make(chan struct{}),
	}
	if commit := version.ResolvedCommit(); commit != "unknown" {
		d.gitCommit = &commit
	}
	return d
}

// Run owns the state directory for the daemon's lifetime. It returns nil immediately when another
// daemon already holds the lock.
func Run(ctx context.Context) error {
	lockPath, err := ipc.LockPath()
	if err != nil {
		return err
	}
	lock, err := acquireLock(lockPath)
	if err != nil || lock == nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	// Holding the lock proves any daemon.json is from a crashed daemon; drop it so clients polling
	// during startup never connect to the stale port.
	if err := ipc.RemoveState(""); err != nil {
		return err
	}
	configPath, err := ipc.UserConfigPath()
	if err != nil {
		return err
	}
	return New(configPath, newProjectSession).Serve(ctx)
}

// acquireLock retries briefly, because clients probing for a running daemon hold the lock for an
// instant. It returns nil when another daemon keeps it.
func acquireLock(path string) (*ipc.Lock, error) {
	for attempt := 1; ; attempt++ {
		lock, err := ipc.TryLock(path)
		if !errors.Is(err, ipc.ErrLocked) {
			return lock, err
		}
		if attempt == lockRetryAttempts {
			return nil, nil
		}
		time.Sleep(lockRetryInterval)
	}
}

// Serve listens on 127.0.0.1, publishes daemon.json, and blocks until shutdown has finished.
func (d *Daemon) Serve(ctx context.Context) error {
	// An invalid config.toml still lets the daemon start; requests then report CONFIG_INVALID.
	_, _ = d.policy.load(false)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	d.port = listener.Addr().(*net.TCPAddr).Port
	if err := ipc.WriteState(ipc.State{
		PID: os.Getpid(), Port: d.port, Token: d.token, StartedAt: d.startedAtSeconds(), Version: version.Version,
		GitCommit: d.gitCommit, Protocol: ipc.ProtocolVersion, BuildFingerprint: ipc.BuildFingerprint(),
	}); err != nil {
		return errors.Join(err, listener.Close())
	}
	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	go d.accept(requests, listener)
	go d.watchIdle(requests)
	select {
	case <-ctx.Done():
	case <-d.stopped:
	}
	d.shutdown(listener, cancelRequests)
	return nil
}

// shutdown cancels in-flight work and always finishes in bounded time, so the lock is released even
// when a handler or remote connection hangs.
func (d *Daemon) shutdown(listener net.Listener, cancelRequests context.CancelFunc) {
	d.mu.Lock()
	d.draining, d.closing = true, true
	d.mu.Unlock()
	_ = ipc.RemoveState(d.token)
	_ = listener.Close()
	cancelRequests()
	d.eachConn(func(conn net.Conn) { _ = conn.SetReadDeadline(time.Now()) }) // Wakes half-open connections.
	drained := make(chan struct{})
	go func() {
		d.handlers.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-time.After(d.drainTimeout):
		d.eachConn(func(conn net.Conn) { _ = conn.Close() })
	}
	closing, cancel := context.WithTimeout(context.Background(), sessionCloseTimeout)
	defer cancel()
	d.pool.retireAll(closing, true)
}

func (d *Daemon) eachConn(visit func(net.Conn)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for conn := range d.conns {
		visit(conn)
	}
}

func (d *Daemon) stop() { d.stopOnce.Do(func() { close(d.stopped) }) }

func (d *Daemon) accept(ctx context.Context, listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil { // Transient, such as an aborted connection or exhausted handles.
			time.Sleep(10 * time.Millisecond)
			continue
		}
		_ = conn.SetReadDeadline(time.Now().Add(d.readTimeout))
		if !d.track(conn) {
			_ = conn.Close()
			continue
		}
		go func() {
			defer d.handlers.Done()
			d.handle(ctx, conn)
		}()
	}
}

// track registers an accepted connection as an active request, unless shutdown already began.
func (d *Daemon) track(conn net.Conn) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closing {
		return false
	}
	d.active++
	d.conns[conn] = true
	d.handlers.Add(1)
	return true
}

func (d *Daemon) untrack(conn net.Conn, countsAsActivity bool) {
	_ = conn.Close()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.active--
	delete(d.conns, conn)
	if countsAsActivity {
		d.lastActivity = time.Now()
	}
}

func (d *Daemon) touch() {
	d.mu.Lock()
	d.lastActivity = time.Now()
	d.mu.Unlock()
}

func (d *Daemon) watchIdle(ctx context.Context) {
	ticker := time.NewTicker(idlePollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		_, _ = d.policy.load(false) // Applies an edited idle_timeout_seconds promptly.
		timeout := d.policy.idleTimeout()
		d.mu.Lock()
		idle := d.active == 0 && time.Since(d.lastActivity) >= timeout
		d.mu.Unlock()
		if idle {
			d.stop()
			return
		}
	}
}

// frameWriter serializes event and response frames; nothing may follow the final response.
type frameWriter struct {
	mu        sync.Mutex
	conn      net.Conn
	finalized bool
}

func encodeFrame(value any) ([]byte, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return buf.Bytes(), err
}

func (w *frameWriter) event(payload map[string]any) {
	if _, final := payload["ok"]; final {
		return
	}
	if name, _ := payload["event"].(string); name == "" {
		return
	}
	frame, err := encodeFrame(payload)
	if err != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.finalized {
		_, _ = w.conn.Write(frame) // A lost client is detected by the request itself.
	}
}

func (w *frameWriter) respond(result any, err error) {
	frame, encodeErr := []byte(nil), error(nil)
	if err == nil {
		frame, encodeErr = encodeFrame(struct {
			OK     bool `json:"ok"`
			Result any  `json:"result"`
		}{true, result})
		err = encodeErr
	}
	if err != nil {
		frame, _ = encodeFrame(struct {
			OK    bool        `json:"ok"`
			Error *errs.Error `json:"error"`
		}{false, publicError(err)})
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.finalized = true
	_, _ = w.conn.Write(frame)
}

// publicError hides unexpected failures behind their type name, so stack traces, paths, and secrets
// never cross the IPC boundary.
func publicError(err error) *errs.Error {
	if structured, ok := errs.As(err); ok {
		return structured
	}
	return errs.New(errs.InternalError, fmt.Sprintf("Unexpected daemon error (%T)", err))
}

var errOversized = errors.New("request line is too long")

// readLine reads one line of at most limit bytes; a final unterminated line is returned as is.
func readLine(reader *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line)+len(chunk) > limit {
			return nil, errOversized
		}
		line = append(line, chunk...)
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF) && len(line) > 0:
			return line, nil
		default:
			return line, err
		}
	}
}

func (d *Daemon) handle(ctx context.Context, conn net.Conn) {
	countsAsActivity := false
	defer func() { d.untrack(conn, countsAsActivity) }()
	writer := &frameWriter{conn: conn}
	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := readLine(reader, ipc.MaxRequestBytes)
	switch {
	case ctx.Err() != nil:
		return
	case errors.Is(err, os.ErrDeadlineExceeded):
		writer.respond(nil, errs.New(errs.InvalidRequest, "Timed out waiting for request"))
		return
	case err != nil && !errors.Is(err, errOversized):
		return // The client disconnected without sending a request.
	}
	if err != nil || !json.Valid(line) {
		countsAsActivity = true
		d.touch()
		writer.respond(nil, errs.New(errs.InvalidRequest, "Malformed or oversized request"))
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	req := parseEnvelope(line)
	if countsAsActivity = req.action != "daemon.status"; countsAsActivity {
		d.touch()
	}

	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var disconnected atomic.Bool
	if isCancellable(req.action, req.fields["params"]) {
		go func() {
			_, _ = io.Copy(io.Discard, reader) // Returns once the client closes or resets the socket.
			disconnected.Store(true)
			cancel()
		}()
	}
	result, err := d.respond(requestCtx, req, writer)
	if disconnected.Load() || (ctx.Err() != nil && errors.Is(err, context.Canceled)) {
		// During shutdown the outcome of cancelled work is unknown; closing without a reply makes the
		// client report DAEMON_CONNECTION_LOST, which tells the user to check the remote state.
		return
	}
	writer.respond(result, err)
	if err == nil && (req.action == "daemon.stop" || req.action == "daemon.stop_if_idle") {
		d.stop()
	}
}

// envelope is a request whose fields are not trusted until the token has been verified.
type envelope struct {
	fields map[string]json.RawMessage
	action string
}

var envelopeFields = []string{"action", "params", "project_dir", "env_file", "events", "protocol", "token"}

func parseEnvelope(line []byte) envelope {
	var req envelope
	_ = json.Unmarshal(line, &req.fields) // A non-object has no token and fails authentication.
	req.action, _ = req.text("action")
	return req
}

// text returns a string field; ok is false when it is absent, null, or not a string.
func (r envelope) text(name string) (value string, ok bool) {
	raw := r.fields[name]
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	return value, json.Unmarshal(raw, &value) == nil
}

func (r envelope) has(name string) bool {
	raw, ok := r.fields[name]
	return ok && string(raw) != "null"
}

// check rejects fields this version does not know, so a newer client never has an option ignored.
func (r envelope) check() error {
	var unknown []string
	for name := range r.fields {
		if !slices.Contains(envelopeFields, name) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return errs.WithDetails(errs.InvalidRequest, "Unknown request fields: "+strings.Join(unknown, ", "),
			map[string]any{"fields": unknown})
	}
	if r.has("protocol") && string(r.fields["protocol"]) != fmt.Sprint(ipc.ProtocolVersion) {
		return errs.New(errs.InvalidRequest, "Unsupported protocol version; run 'ghosthand daemon stop' to restart the daemon")
	}
	return nil
}

func (d *Daemon) respond(ctx context.Context, req envelope, writer *frameWriter) (result any, err error) {
	token, _ := req.text("token")
	if subtle.ConstantTimeCompare([]byte(token), []byte(d.token)) != 1 {
		return nil, errs.New(errs.AuthFailed, "Invalid daemon token")
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			result, err = nil, errs.New(errs.InternalError, fmt.Sprintf("Unexpected daemon error (%T)", recovered))
		}
	}()
	if err := req.check(); err != nil {
		return nil, err
	}
	// Progress frames need authentication and an explicit opt-in.
	if string(req.fields["events"]) == "true" {
		ctx = events.WithSink(ctx, writer.event)
	}
	return d.dispatch(ctx, req)
}

func (d *Daemon) dispatch(ctx context.Context, req envelope) (any, error) {
	d.mu.Lock()
	draining := d.draining
	d.mu.Unlock()
	if draining {
		return nil, errs.New(errs.DaemonStopping, "Daemon is shutting down")
	}
	switch req.action {
	case "daemon.status":
		return d.status(), nil
	case "daemon.stop":
		return d.beginStop(false)
	case "daemon.stop_if_idle":
		return d.beginStop(true)
	case "daemon.reload":
		// Validate config.toml before retiring healthy sessions.
		policy, err := d.policy.load(true)
		if err != nil {
			return nil, err
		}
		return struct {
			ClosedSessions     int `json:"closed_sessions"`
			IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
		}{d.pool.retireAll(ctx, false), policy.IdleTimeoutSeconds}, nil
	}
	if _, known := projectActions[req.action]; !known {
		return nil, errs.New(errs.InvalidArgument, "Unknown action")
	}
	return d.callProject(ctx, req)
}

// beginStop switches to draining. With ifIdle, the check for other requests and the switch happen
// under one lock, so no request can slip in between.
func (d *Daemon) beginStop(ifIdle bool) (any, error) {
	d.mu.Lock()
	if others := d.active - 1; ifIdle && others > 0 {
		d.mu.Unlock()
		return nil, errs.WithDetails(errs.DaemonBusy, "Daemon has active in-flight requests",
			map[string]any{"active_requests": others})
	}
	d.draining = true
	d.mu.Unlock()
	// Unpublish before replying, so an immediate follow-up client starts a fresh daemon instead of
	// racing against this listener.
	_ = ipc.RemoveState(d.token)
	if ifIdle {
		return map[string]bool{"stopped": true}, nil
	}
	return map[string]bool{"stopping": true}, nil
}

func (d *Daemon) startedAtSeconds() float64 { return float64(d.startedAt.UnixMicro()) / 1e6 }

type statusReport struct {
	PID                int             `json:"pid"`
	Port               int             `json:"port"`
	StartedAt          float64         `json:"started_at"`
	Version            string          `json:"version"`
	GitCommit          *string         `json:"git_commit"`
	ActiveRequests     int             `json:"active_requests"`
	UptimeSeconds      int             `json:"uptime_seconds"`
	IdleSeconds        int             `json:"idle_seconds"`
	IdleTimeoutSeconds int             `json:"idle_timeout_seconds"`
	ConfigPath         string          `json:"config_path"`
	Executable         string          `json:"executable"`
	Sessions           []sessionReport `json:"sessions"`
	ConfigError        string          `json:"config_error,omitempty"`
}

func roundSeconds(duration time.Duration) int { return int(math.RoundToEven(duration.Seconds())) }

func (d *Daemon) status() statusReport {
	_, configErr := d.policy.load(false)
	executable, _ := os.Executable()
	d.mu.Lock()
	active, idle := max(0, d.active-1), time.Since(d.lastActivity)
	d.mu.Unlock()
	report := statusReport{
		PID: os.Getpid(), Port: d.port, StartedAt: d.startedAtSeconds(), Version: version.Version,
		GitCommit: d.gitCommit, ActiveRequests: active, UptimeSeconds: roundSeconds(time.Since(d.startedAt)),
		IdleSeconds: roundSeconds(idle), IdleTimeoutSeconds: int(d.policy.idleTimeout().Seconds()),
		ConfigPath: d.policy.path, Executable: executable, Sessions: d.pool.report(),
	}
	if configErr != nil {
		report.ConfigError = configErr.Error()
	}
	return report
}

// localPath returns a required absolute path field.
func (r envelope) localPath(name string) (string, error) {
	value, ok := r.text(name)
	if !ok || pytext.Strip(value) == "" || strings.ContainsRune(value, 0) || !filepath.IsAbs(value) {
		return "", errs.New(errs.InvalidArgument, name+" must be an absolute local path")
	}
	return value, nil
}

// locate validates the project selection and returns the session key it maps to.
func (r envelope) locate() (sessionKey, error) {
	if r.has("project_dir") && r.has("env_file") {
		return sessionKey{}, errs.New(errs.InvalidArgument, "project_dir and env_file cannot be combined")
	}
	if r.has("env_file") {
		envFile, err := r.localPath("env_file")
		if err != nil {
			return sessionKey{}, err
		}
		resolved, err := config.ResolvePath(envFile)
		if err != nil {
			return sessionKey{}, errs.New(errs.ConfigInvalid, "Invalid env file path: "+envFile)
		}
		return sessionKey{root: filepath.Dir(resolved), envFile: resolved}, nil
	}
	start, err := r.localPath("project_dir")
	if err != nil {
		return sessionKey{}, err
	}
	info, err := os.Stat(start)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return sessionKey{}, errs.New(errs.InvalidArgument, "Project directory does not exist: "+start)
	case err != nil:
		return sessionKey{}, errs.New(errs.InvalidArgument, "Invalid project_dir path: "+start)
	case !info.IsDir():
		return sessionKey{}, errs.New(errs.InvalidArgument,
			"Project directory is not a directory: "+start+" (use --env-file for an env file path)")
	}
	root, err := config.FindProjectDir(start)
	if err != nil {
		return sessionKey{}, errs.New(errs.InvalidArgument, "Invalid project_dir path: "+start)
	}
	return sessionKey{root: root}, nil
}

func (d *Daemon) callProject(ctx context.Context, req envelope) (any, error) {
	policy, err := d.policy.load(false)
	if err != nil {
		return nil, err
	}
	key, err := req.locate()
	if err != nil {
		return nil, err
	}
	args, err := parseArgs(req.action, req.fields["params"])
	if err != nil {
		return nil, err
	}
	session, err := d.pool.lease(ctx, key, policy)
	if err != nil {
		return nil, err
	}
	defer d.pool.release(ctx, session)
	result, err := session.Call(ctx, req.action, args)
	if disabled, ok := errs.As(err); ok && req.action == "sudo" && disabled.ErrorCode == errs.SudoDisabled {
		return nil, d.explainSudoDisabled(disabled, key)
	}
	return result, err
}

// explainSudoDisabled tells the user which file to edit by hand, since no command may enable sudo.
func (d *Daemon) explainSudoDisabled(err *errs.Error, key sessionKey) error {
	details := map[string]any{}
	for name, value := range err.Details {
		details[name] = value
	}
	details["config_path"], details["project_dir"] = d.policy.path, key.root
	if key.envFile != "" {
		details["env_file"] = key.envFile
	}
	return errs.WithDetails(errs.SudoDisabled, fmt.Sprintf(
		"Desktop sudo approval is disabled for this project. Enable it in %s by setting enable_sudo = true "+
			"or adding %s to sudo_projects.", d.policy.path, pytext.JSONString(key.root)), details)
}
