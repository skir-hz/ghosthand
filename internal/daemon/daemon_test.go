package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/version"
)

const testTimeout = 10 * time.Second

type callFunc func(ctx context.Context, action string, args Args) (any, error)

type fakeSession struct {
	options   SessionOptions
	call      callFunc
	closeGate chan struct{} // When set, Close blocks until it is closed.
	closes    atomic.Int32
}

func (s *fakeSession) Call(ctx context.Context, action string, args Args) (any, error) {
	return s.call(ctx, action, args)
}

func (s *fakeSession) Status() SessionStatus {
	return SessionStatus{Target: s.options.Settings.Target(), Connected: true}
}

func (s *fakeSession) Close() error {
	if s.closeGate != nil {
		<-s.closeGate
	}
	s.closes.Add(1)
	return nil
}

// harness runs a daemon with isolated state, config, and home directories.
type harness struct {
	t          *testing.T
	daemon     *Daemon
	configPath string
	project    string
	done       chan error

	mu       sync.Mutex
	sessions []*fakeSession
	call     callFunc
	gate     chan struct{}
}

func echo(_ context.Context, action string, args Args) (any, error) {
	return map[string]any{"action": action, "args": args}, nil
}

func newHarness(t *testing.T, tune func(*Daemon)) *harness {
	t.Helper()
	root, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(ipc.StateDirEnv, filepath.Join(root, "state"))
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	h := &harness{t: t, configPath: filepath.Join(root, "config.toml"), project: filepath.Join(root, "project"), call: echo}
	h.writeEnv(h.project, "")
	h.daemon = New(h.configPath, func(options SessionOptions) (Session, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		session := &fakeSession{options: options, call: h.call, closeGate: h.gate}
		h.sessions = append(h.sessions, session)
		return session, nil
	})
	if tune != nil {
		tune(h.daemon)
	}
	h.done = make(chan error, 1)
	go func() { h.done <- h.daemon.Serve(context.Background()) }()
	eventually(t, "daemon.json", func() bool { return ipc.ReadState() != nil })
	t.Cleanup(func() {
		h.daemon.stop()
		h.waitStopped()
	})
	return h
}

func (h *harness) waitStopped() {
	h.t.Helper()
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Errorf("Serve: %v", err)
		}
		h.done <- nil
	case <-time.After(testTimeout):
		h.t.Error("daemon did not stop")
	}
}

func (h *harness) writeEnv(dir, extra string) {
	h.t.Helper()
	writeFile(h.t, filepath.Join(dir, ".ghosthand.env"), "SSH_HOST=h\nSSH_USER=u\nREMOTE_PROJECT_ROOT=/srv\n"+extra)
}

func (h *harness) session(index int) *fakeSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessions[index]
}

func (h *harness) sessionCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sessions)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(testTimeout); !condition(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

type client struct {
	t      *testing.T
	conn   net.Conn
	reader *bufio.Reader
}

type frame struct {
	OK     *bool           `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		ErrorCode string         `json:"error_code"`
		Message   string         `json:"message"`
		Details   map[string]any `json:"details"`
	} `json:"error"`
	Event string `json:"event"`
}

func (f frame) code() string {
	if f.Error == nil {
		return ""
	}
	return f.Error.ErrorCode
}

func (h *harness) dial() *client {
	h.t.Helper()
	conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(h.daemon.port)))
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = conn.Close() })
	return &client{h.t, conn, bufio.NewReader(conn)}
}

func (c *client) sendRaw(line string) {
	c.t.Helper()
	if _, err := c.conn.Write([]byte(line)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) read() frame {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(testTimeout))
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("read frame: %v", err)
	}
	var f frame
	if err := json.Unmarshal(line, &f); err != nil {
		c.t.Fatalf("%q: %v", line, err)
	}
	return f
}

// start sends an authenticated project request without waiting for the reply.
func (h *harness) start(action string, params any, extra map[string]any) *client {
	h.t.Helper()
	request := map[string]any{"action": action, "token": h.daemon.token}
	if params != nil {
		request["params"] = params
	}
	if !strings.HasPrefix(action, "daemon.") {
		request["project_dir"] = h.project
	}
	for name, value := range extra {
		if value == nil {
			delete(request, name)
			continue
		}
		request[name] = value
	}
	line, err := json.Marshal(request)
	if err != nil {
		h.t.Fatal(err)
	}
	c := h.dial()
	c.sendRaw(string(line) + "\n")
	return c
}

func (h *harness) request(action string, params any, extra map[string]any) frame {
	h.t.Helper()
	return h.start(action, params, extra).read()
}

func (h *harness) status() statusReport {
	h.t.Helper()
	var report statusReport
	if err := json.Unmarshal(h.request("daemon.status", nil, nil).Result, &report); err != nil {
		h.t.Fatal(err)
	}
	return report
}

type obj = map[string]any

func TestStatusStateFileAndStop(t *testing.T) {
	h := newHarness(t, nil)
	state := ipc.ReadState()
	if state.PID != os.Getpid() || state.Port != h.daemon.port || state.Protocol != 1 || state.Version != version.Version ||
		state.BuildFingerprint == "" {
		t.Errorf("unexpected state %+v", state)
	}
	report := h.status()
	if report.PID != os.Getpid() || report.ActiveRequests != 0 || report.IdleTimeoutSeconds != 1200 ||
		report.ConfigPath != h.configPath || report.Executable == "" || report.Sessions == nil || report.ConfigError != "" {
		t.Errorf("unexpected status %+v", report)
	}
	h.request("info", nil, nil)
	if sessions := h.status().Sessions; len(sessions) != 1 || sessions[0].ProjectDir != h.project ||
		sessions[0].Target != "u@h:22" || !sessions[0].Connected || sessions[0].SudoEnabled {
		t.Errorf("unexpected sessions %+v", sessions)
	}
	if got := h.request("daemon.stop", nil, nil); string(got.Result) != `{"stopping":true}` {
		t.Errorf("stop: %s", got.Result)
	}
	if ipc.ReadState() != nil {
		t.Error("daemon.json must be gone before the stop reply")
	}
	h.waitStopped()
	if h.session(0).closes.Load() != 1 {
		t.Error("stop must close the pooled session exactly once")
	}
}

func TestShutdownKeepsSuccessorState(t *testing.T) {
	h := newHarness(t, nil)
	successor := ipc.State{Port: 1, Token: "successor"}
	if err := ipc.WriteState(successor); err != nil {
		t.Fatal(err)
	}
	h.daemon.stop()
	h.waitStopped()
	if state := ipc.ReadState(); state == nil || state.Token != "successor" {
		t.Errorf("another daemon's state was removed: %+v", state)
	}
}

func TestAuthenticationAndEnvelope(t *testing.T) {
	h := newHarness(t, nil)
	for name, tc := range map[string]struct {
		line string
		code string
	}{
		"malformed":         {"{nope}\n", errs.InvalidRequest},
		"not an object":     {"[1]\n", errs.AuthFailed},
		"null":              {"null\n", errs.AuthFailed},
		"missing token":     {`{"action":"daemon.status"}` + "\n", errs.AuthFailed},
		"wrong token":       {`{"action":"daemon.stop","token":"x"}` + "\n", errs.AuthFailed},
		"numeric token":     {`{"action":"daemon.stop","token":1}` + "\n", errs.AuthFailed},
		"token letter case": {fmt.Sprintf(`{"action":"daemon.status","Token":%q}`, h.daemon.token) + "\n", errs.AuthFailed},
		"unknown field":     {fmt.Sprintf(`{"action":"daemon.stop","token":%q,"extra":1}`, h.daemon.token) + "\n", errs.InvalidRequest},
		"newer protocol":    {fmt.Sprintf(`{"action":"daemon.stop","token":%q,"protocol":2}`, h.daemon.token) + "\n", errs.InvalidRequest},
		"unknown action":    {fmt.Sprintf(`{"action":"daemon.nope","token":%q}`, h.daemon.token) + "\n", errs.InvalidArgument},
		"action type":       {fmt.Sprintf(`{"action":5,"token":%q}`, h.daemon.token) + "\n", errs.InvalidArgument},
		"valid":             {fmt.Sprintf(`{"action":"daemon.status","token":%q,"protocol":1}`, h.daemon.token) + "\n", ""},
	} {
		c := h.dial()
		c.sendRaw(tc.line)
		if got := c.read(); got.code() != tc.code {
			t.Errorf("%s: got %q, want %q", name, got.code(), tc.code)
		}
	}
	// A final line without "\n" is still served once the client half-closes.
	c := h.dial()
	c.sendRaw(fmt.Sprintf(`{"action":"daemon.status","token":%q}`, h.daemon.token))
	_ = c.conn.(*net.TCPConn).CloseWrite()
	if got := c.read(); got.code() != "" {
		t.Errorf("unterminated line: %q", got.code())
	}
}

func TestReadTimeoutAndLargeLines(t *testing.T) {
	h := newHarness(t, func(d *Daemon) { d.readTimeout = 300 * time.Millisecond })
	if got := h.dial().read(); got.code() != errs.InvalidRequest || !strings.Contains(got.Error.Message, "Timed out") {
		t.Errorf("silent client: %+v", got.Error)
	}
	content := strings.Repeat("中<&>\n", 200_000)
	got := h.request("write", obj{"rel_path": "a", "content": content}, nil)
	var echoed struct{ Args struct{ Content string } }
	if err := json.Unmarshal(got.Result, &echoed); err != nil || echoed.Args.Content != content {
		t.Errorf("large content was not preserved: %v", err)
	}
	if _, err := readLine(bufio.NewReader(strings.NewReader(strings.Repeat("x", 100)+"\n")), 100); !errors.Is(err, errOversized) {
		t.Errorf("oversized line: %v", err)
	}
	eventually(t, "active count to drop", func() bool { return h.status().ActiveRequests == 0 })
}

func TestProjectSelection(t *testing.T) {
	h := newHarness(t, nil)
	file := filepath.Join(h.project, ".ghosthand.env")
	for name, tc := range map[string]struct {
		extra obj
		code  string
	}{
		"both":            {obj{"env_file": file}, errs.InvalidArgument},
		"neither":         {obj{"project_dir": nil}, errs.InvalidArgument},
		"relative":        {obj{"project_dir": "a/b"}, errs.InvalidArgument},
		"blank":           {obj{"project_dir": "  "}, errs.InvalidArgument},
		"number":          {obj{"project_dir": 1}, errs.InvalidArgument},
		"NUL":             {obj{"project_dir": h.project + "\x00"}, errs.InvalidArgument},
		"missing":         {obj{"project_dir": filepath.Join(h.project, "nope")}, errs.InvalidArgument},
		"file as project": {obj{"project_dir": file}, errs.InvalidArgument},
		"relative env":    {obj{"project_dir": nil, "env_file": "x.env"}, errs.InvalidArgument},
		"missing env":     {obj{"project_dir": nil, "env_file": file + ".nope"}, errs.ConfigMissing},
		"directory env":   {obj{"project_dir": nil, "env_file": h.project}, errs.ConfigInvalid},
		"env file":        {obj{"project_dir": nil, "env_file": file}, ""},
	} {
		if got := h.request("info", nil, tc.extra); got.code() != tc.code {
			t.Errorf("%s: got %q, want %q", name, got.code(), tc.code)
		}
	}
	// A subdirectory shares the project session; an explicit env file gets its own.
	sub := filepath.Join(h.project, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	h.request("info", nil, obj{"project_dir": sub})
	h.request("info", nil, nil)
	if h.sessionCount() != 2 {
		t.Errorf("got %d sessions, want 2", h.sessionCount())
	}
	envSession, projectSession := h.session(0).options, h.session(1).options
	if envSession.OutputCacheDir == projectSession.OutputCacheDir {
		t.Error("env file and project sessions must not share an output cache")
	}
	for _, session := range h.status().Sessions {
		if session.EnvFile != "" && session.EnvFile != file {
			t.Errorf("unexpected env_file %q", session.EnvFile)
		}
	}
}

func TestDaemonIgnoresItsProcessEnvironment(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("SSH_HOST", "leaked.example")
	h.request("info", nil, nil)
	if host := h.session(0).options.Settings.Host; host != "h" {
		t.Errorf("process environment leaked into the project: %q", host)
	}
}

func TestSessionRebuildsOnConfigurationEdits(t *testing.T) {
	h := newHarness(t, nil)
	h.request("info", nil, nil)
	h.request("info", nil, nil)
	if h.sessionCount() != 1 {
		t.Fatalf("got %d sessions, want a reused one", h.sessionCount())
	}
	h.writeEnv(h.project, "SSH_PORT=2222\n")
	h.request("info", nil, nil)
	if h.session(1).options.Settings.Port != 2222 || h.session(0).closes.Load() != 1 {
		t.Error("an env edit must rebuild the session and close the idle one")
	}
	writeFile(t, filepath.Join(h.project, ".env"), "SSH_TARGET_NAME=named\n")
	h.request("info", nil, nil)
	if h.session(2).options.Settings.TargetName != "named" {
		t.Error("a .env edit must rebuild the session")
	}
	writeFile(t, filepath.Join(filepath.Dir(h.project), ".ssh", "config"), "Host x\n")
	h.request("info", nil, nil)
	if h.sessionCount() != 4 {
		t.Error("an ~/.ssh/config edit must rebuild SSH sessions")
	}
	writeFile(t, h.configPath, "enable_sudo = true\n")
	h.request("info", nil, nil)
	if h.sessionCount() != 5 || h.session(3).options.SudoEnabled || !h.session(4).options.SudoEnabled {
		t.Error("a policy edit must rebuild the session with the new grant")
	}

	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), "WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/x\n")
	h.request("info", nil, nil)
	writeFile(t, filepath.Join(filepath.Dir(h.project), ".ssh", "config"), "Host changed\n")
	h.request("info", nil, nil)
	if h.sessionCount() != 6 {
		t.Errorf("got %d sessions; ~/.ssh/config must not affect WSL", h.sessionCount())
	}

	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), "WSL_DISTRO=\n")
	if got := h.request("info", nil, nil); got.code() != errs.ConfigMissing || h.session(5).closes.Load() != 1 {
		t.Errorf("a broken env must retire the old session: %q", got.code())
	}
}

func TestSessionTracksIncludedSSHConfig(t *testing.T) {
	h := newHarness(t, nil)
	ssh := filepath.Join(filepath.Dir(h.project), ".ssh")
	included := filepath.Join(ssh, "conf.d", "prod")
	writeFile(t, filepath.Join(ssh, "config"), "Include conf.d/*\n")
	writeFile(t, included, "Host prod\n HostName first.example\n")
	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), "SSH_HOST_ALIAS=prod\nREMOTE_PROJECT_ROOT=/srv\n")
	h.request("info", nil, nil)
	h.request("info", nil, nil)
	if h.sessionCount() != 1 || h.session(0).options.Settings.Host != "first.example" {
		t.Fatalf("got %d sessions, want one reused session", h.sessionCount())
	}
	writeFile(t, included, "Host prod\n HostName second.example\n")
	h.request("info", nil, nil)
	if h.sessionCount() != 2 || h.session(1).options.Settings.Host != "second.example" || h.session(0).closes.Load() != 1 {
		t.Fatal("editing an included file must retire the session and resolve the alias again")
	}
	if err := os.Remove(included); err != nil {
		t.Fatal(err)
	}
	h.request("info", nil, nil)
	if h.sessionCount() != 3 || h.session(2).options.Settings.Host != "prod" {
		t.Error("removing an included file must rebuild the session")
	}
	writeFile(t, filepath.Join(ssh, "config"), "Match all\n")
	if got := h.request("info", nil, nil); got.code() != errs.ConfigInvalid || h.session(2).closes.Load() != 1 {
		t.Errorf("a forbidden directive must retire the session: %q", got.code())
	}
}

func TestLoadStable(t *testing.T) {
	calls := 0
	load := func(changes int) func() (*config.Settings, error) {
		calls = 0
		return func() (*config.Settings, error) {
			calls++
			return &config.Settings{SSHConfigFiles: []string{fmt.Sprintf("missing-%d", min(calls, changes))}}, nil
		}
	}
	settings, includes, err := loadStable(load(3))
	if err != nil || calls != 4 || !slices.Equal(settings.SSHConfigFiles, []string{"missing-3"}) || len(includes) != 1 {
		t.Errorf("%v after %d calls, %v", err, calls, includes)
	}
	// Files that never stop changing must not keep the pool locked.
	_, _, err = loadStable(load(1000))
	var failure *errs.Error
	if !errors.As(err, &failure) || failure.ErrorCode != errs.ConfigInvalid || calls != maxLoadAttempts {
		t.Errorf("%v after %d calls", err, calls)
	}
	_, includes, err = loadStable(func() (*config.Settings, error) { return &config.Settings{}, nil })
	if err != nil || includes != nil || !(&pooledSession{sshIncludes: includes}).includesUnchanged() {
		t.Errorf("without config files: %v, %v", includes, err)
	}
}

func TestInvalidPolicyIsReportedOnEveryRequest(t *testing.T) {
	h := newHarness(t, nil)
	writeFile(t, h.configPath, "enable_sudo = true\n")
	if got := h.request("sudo", obj{"argv": []string{"/bin/id"}}, nil); got.code() != "" || !h.session(0).options.SudoEnabled {
		t.Fatalf("sudo must be allowed first: %+v", got.Error)
	}
	for _, content := range []string{"enable_sudo = tru\n", "enable_sudo = true\nunknown = 1\n"} {
		writeFile(t, h.configPath, content)
		for range 3 {
			for _, action := range []string{"info", "sudo", "daemon.reload"} {
				var params any
				if action == "sudo" {
					params = obj{"argv": []string{"/bin/id"}}
				}
				if got := h.request(action, params, nil); got.code() != errs.ConfigInvalid {
					t.Fatalf("%q, %s: got %q, want CONFIG_INVALID", content, action, got.code())
				}
			}
		}
		if h.status().ConfigError == "" {
			t.Error("status must report the config error")
		}
	}
	if h.session(0).closes.Load() != 0 {
		t.Error("a failed reload must not close healthy sessions")
	}
	if err := os.Remove(h.configPath); err != nil {
		t.Fatal(err)
	}
	if got := h.request("info", nil, nil); got.code() != "" || h.session(1).options.SudoEnabled {
		t.Error("removing the policy must revoke the grant")
	}
}

// A failed reload must never fall back to the cached grant, even when the edit is invisible in the
// fingerprint because size and mtime stay the same.
func TestPolicyFailsClosedWithUnchangedFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	stamp := time.Unix(1_700_000_000, 0)
	write := func(content string) {
		t.Helper()
		writeFile(t, path, content)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	store := newPolicyStore(path)
	expect := func(step string, force, valid, sudo bool) {
		t.Helper()
		policy, err := store.load(force)
		if (err == nil) != valid || policy.EnableSudo != sudo || !valid && !errs.IsCode(err, errs.ConfigInvalid) {
			t.Errorf("%s: sudo=%v, err=%v", step, policy.EnableSudo, err)
		}
	}
	write("enable_sudo = true\n")
	expect("first load", false, true, true)
	write("enable_sudo = trux\n")
	expect("forced reload of a broken file", true, false, false)
	expect("request after the failed reload", false, false, false)
	expect("another request", false, false, false)
	write("enable_sudo =false\n")
	expect("repaired file", false, true, false)

	write("enable_sudo = true\n")
	expect("forced reload", true, true, true)
	store.path = "bad\x00path" // Makes the fingerprint itself fail, like a revoked permission.
	expect("unreadable metadata", false, false, false)
	store.path = path
	write("enable_sudo =false\n")
	expect("readable again", false, true, false)
}

func TestWSLProjectsDoNotNeedAHomeDirectory(t *testing.T) {
	h := newHarness(t, nil)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if got := h.request("info", nil, nil); got.code() != errs.ConfigInvalid {
		t.Errorf("SSH project: got %q, want CONFIG_INVALID", got.code())
	}
	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), "WSL_DISTRO=*\nREMOTE_PROJECT_ROOT=/x\n")
	for range 2 {
		if got := h.request("info", nil, nil); got.code() != "" {
			t.Errorf("WSL project: %+v", got.Error)
		}
	}
	if h.sessionCount() != 1 {
		t.Errorf("got %d sessions, want one reused WSL session", h.sessionCount())
	}
}

func TestSudoDisabledExplainsPolicyFile(t *testing.T) {
	h := newHarness(t, nil)
	h.mu.Lock()
	h.call = func(context.Context, string, Args) (any, error) {
		return nil, errs.WithDetails(errs.SudoDisabled, "disabled", obj{"process_state": "not_started"})
	}
	h.mu.Unlock()
	got := h.request("sudo", obj{"argv": []string{"/bin/id"}}, nil)
	details := got.Error.Details
	if got.code() != errs.SudoDisabled || !strings.Contains(got.Error.Message, h.configPath) ||
		details["config_path"] != h.configPath || details["project_dir"] != h.project || details["process_state"] != "not_started" {
		t.Errorf("unexpected error %+v", got.Error)
	}
}

// blockingCall reports each started call and returns when released or, if cancellable, cancelled.
func (h *harness) blockingCall() (started chan string, release chan struct{}, cancelled *atomic.Int32) {
	started, release, cancelled = make(chan string, 16), make(chan struct{}), new(atomic.Int32)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.call = func(ctx context.Context, action string, _ Args) (any, error) {
		started <- action
		select {
		case <-ctx.Done():
			cancelled.Add(1)
			return nil, ctx.Err()
		case <-release:
			return "done", nil
		}
	}
	return started, release, cancelled
}

var validParams = map[string]obj{
	"info": {}, "ls": {}, "stat": {"rel_path": "a"}, "search": {"pattern": "p"}, "read": {"rel_path": "a"},
	"read_files": {"files": []obj{{"path": "a"}}}, "write": {"rel_path": "a", "content": ""},
	"patch": {"rel_path": "a", "expected_sha256": "x", "edits": []obj{{"old_text": "a", "new_text": "b"}}},
	"pull":  {"rel_path": "a", "local_path": "b"}, "push": {"rel_path": "a", "local_path": "b"},
	"sync": {"local_dir": "a", "rel_path": "b"}, "exec": {"command": "id"}, "output": {"output_id": "x"},
	"job_start": {"command": "id"}, "job_status": {"job_id": "x"}, "job_kill": {"job_id": "x"},
	"job_list": {}, "job_prune": {}, "sudo": {"argv": []string{"/bin/id"}},
}

func TestClientDisconnectCancelsOnlySafeActions(t *testing.T) {
	type testCase struct {
		action string
		params obj
		cancel bool
	}
	var cases []testCase
	safe := []string{"info", "ls", "stat", "search", "read", "read_files", "pull", "exec", "output", "job_status", "job_list", "sudo"}
	for action, params := range validParams {
		cases = append(cases, testCase{action, params, slices.Contains(safe, action)})
	}
	cases = append(cases,
		testCase{"sync", obj{"local_dir": "a", "rel_path": "b", "dry_run": true}, true},
		testCase{"sync", obj{"local_dir": "a", "rel_path": "b", "dry_run": false}, false})
	if len(validParams) != len(projectActions) {
		t.Fatalf("validParams covers %d of %d actions", len(validParams), len(projectActions))
	}
	h := newHarness(t, nil)
	started, release, cancelled := h.blockingCall()
	mutating := 0
	for _, tc := range cases {
		before := cancelled.Load()
		c := h.start(tc.action, tc.params, nil)
		<-started
		_ = c.conn.Close()
		if tc.cancel {
			eventually(t, tc.action+" to be cancelled", func() bool { return cancelled.Load() == before+1 })
		} else {
			mutating++
		}
	}
	// Give wrongly watched connections time to be noticed, then check that none was cancelled.
	time.Sleep(100 * time.Millisecond)
	eventually(t, "cancelled requests to finish", func() bool { return h.status().ActiveRequests == mutating })
	if got := int(cancelled.Load()); got != len(cases)-mutating {
		t.Errorf("%d calls were cancelled, want %d", got, len(cases)-mutating)
	}
	close(release)
	eventually(t, "mutating requests to finish", func() bool { return h.status().ActiveRequests == 0 })
}

func TestBusySessionClosesAfterLastLease(t *testing.T) {
	h := newHarness(t, nil)
	started, release, cancelled := h.blockingCall()
	first := h.start("write", validParams["write"], nil)
	second := h.start("write", validParams["write"], nil)
	<-started
	<-started

	h.mu.Lock()
	h.call = echo
	h.mu.Unlock()
	h.writeEnv(h.project, "SSH_PORT=2222\n")
	if got := h.request("info", nil, nil); got.code() != "" || h.sessionCount() != 2 {
		t.Fatalf("a new request must get a fresh session: %+v", got.Error)
	}
	if got := h.request("daemon.reload", nil, nil); string(got.Result) != `{"closed_sessions":1,"idle_timeout_seconds":1200}` {
		t.Errorf("reload: %s", got.Result)
	}
	if h.session(0).closes.Load() != 0 || h.session(1).closes.Load() != 1 {
		t.Error("only the idle session may close")
	}
	release <- struct{}{}
	eventually(t, "one write to finish", func() bool { return h.status().ActiveRequests == 1 })
	if h.session(0).closes.Load() != 0 {
		t.Error("the retired session still has a lease")
	}
	release <- struct{}{}
	for _, c := range []*client{first, second} {
		if got := c.read(); got.code() != "" || string(got.Result) != `"done"` {
			t.Errorf("in-flight write was disturbed: %+v", got)
		}
	}
	eventually(t, "the retired session to close", func() bool { return h.session(0).closes.Load() == 1 })
	if cancelled.Load() != 0 {
		t.Error("rebuilding must not cancel in-flight work")
	}
}

func TestSlowCloseDoesNotBlockOtherProjects(t *testing.T) {
	h := newHarness(t, nil)
	gate := make(chan struct{})
	h.gate = gate
	h.request("info", nil, nil)
	h.mu.Lock()
	h.gate = nil
	h.mu.Unlock()
	h.writeEnv(h.project, "SSH_PORT=2222\n")
	slow := h.start("info", nil, nil)
	eventually(t, "the replacement session", func() bool { return h.sessionCount() == 2 })
	other := filepath.Join(filepath.Dir(h.project), "other")
	h.writeEnv(other, "")
	if got := h.request("info", nil, obj{"project_dir": other}); got.code() != "" {
		t.Errorf("other project: %+v", got.Error)
	}
	close(gate)
	if got := slow.read(); got.code() != "" {
		t.Errorf("rebuilt project: %+v", got.Error)
	}
}

func TestStopIfIdle(t *testing.T) {
	h := newHarness(t, nil)
	started, release, _ := h.blockingCall()
	busy := h.start("write", validParams["write"], nil)
	<-started
	got := h.request("daemon.stop_if_idle", nil, nil)
	if got.code() != errs.DaemonBusy || got.Error.Details["active_requests"] != 1.0 {
		t.Errorf("busy: %+v", got.Error)
	}
	release <- struct{}{}
	busy.read()
	eventually(t, "idle", func() bool { return h.status().ActiveRequests == 0 })
	if got := h.request("daemon.stop_if_idle", nil, nil); string(got.Result) != `{"stopped":true}` {
		t.Errorf("idle: %+v", got)
	}
	h.waitStopped()
}

func TestDrainingRejectsRequests(t *testing.T) {
	h := newHarness(t, nil)
	if _, err := h.daemon.beginStop(false); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"info", "daemon.status", "daemon.stop_if_idle"} {
		if got := h.request(action, nil, nil); got.code() != errs.DaemonStopping {
			t.Errorf("%s: %q", action, got.code())
		}
	}
}

func TestStopIsBoundedWithStuckClients(t *testing.T) {
	h := newHarness(t, func(d *Daemon) { d.drainTimeout = 200 * time.Millisecond })
	stuck := make(chan struct{})
	defer close(stuck)
	started := make(chan struct{})
	h.mu.Lock()
	h.call = func(context.Context, string, Args) (any, error) { // Ignores cancellation.
		close(started)
		<-stuck
		return nil, nil
	}
	h.mu.Unlock()
	h.start("write", validParams["write"], nil)
	<-started
	h.dial() // Half-open: never sends a request.
	begin := time.Now()
	h.request("daemon.stop", nil, nil)
	h.waitStopped()
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Errorf("stop took %v", elapsed)
	}
	if h.session(0).closes.Load() != 1 {
		t.Error("a forced stop must close busy sessions")
	}
}

func TestShutdownDropsCancelledReplies(t *testing.T) {
	h := newHarness(t, nil)
	started, _, _ := h.blockingCall()
	c := h.start("write", validParams["write"], nil)
	<-started
	h.request("daemon.stop", nil, nil)
	_ = c.conn.SetReadDeadline(time.Now().Add(testTimeout))
	if line, err := c.reader.ReadBytes('\n'); err == nil {
		t.Errorf("a write with unknown outcome must not get a reply, got %s", line)
	}
}

func TestIdleTimeout(t *testing.T) {
	h := newHarness(t, nil)
	started, release, _ := h.blockingCall()
	busy := h.start("write", validParams["write"], nil)
	<-started
	writeFile(t, h.configPath, "idle_timeout_seconds = 1\n")
	time.Sleep(2500 * time.Millisecond)
	if h.status().IdleTimeoutSeconds != 1 {
		t.Error("an edited timeout must apply to a running daemon")
	}
	release <- struct{}{}
	busy.read()
	// Polling status must not keep the daemon alive.
	deadline := time.Now().Add(testTimeout)
	for ipc.ReadState() != nil {
		if time.Now().After(deadline) {
			t.Fatal("status polling reset the idle timer")
		}
		if conn, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(h.daemon.port))); err == nil {
			_, _ = fmt.Fprintf(conn, `{"action":"daemon.status","token":%q}`+"\n", h.daemon.token)
			_ = conn.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.waitStopped()
}

func TestEventsNeedOptInAndPrecedeTheReply(t *testing.T) {
	h := newHarness(t, nil)
	var leaked events.Callback
	h.mu.Lock()
	h.call = func(ctx context.Context, _ string, _ Args) (any, error) {
		leaked = events.SinkFrom(ctx)
		events.EmitSudoApproved(ctx)
		events.Emit(ctx, obj{"event": "x", "ok": true})
		events.Emit(ctx, obj{"no_event": 1})
		return "done", nil
	}
	h.mu.Unlock()
	c := h.start("pull", validParams["pull"], obj{"events": true})
	if got := c.read(); got.Event != "sudo_approved" || got.OK != nil {
		t.Errorf("first frame: %+v", got)
	}
	if got := c.read(); got.OK == nil || !*got.OK {
		t.Errorf("second frame: %+v", got)
	}
	leaked(obj{"event": "late"}) // Must not write after the final reply.
	if _, err := c.reader.ReadByte(); err == nil {
		t.Error("data followed the final reply")
	}
	for _, opt := range []any{false, 1, "true"} {
		if got := h.request("pull", validParams["pull"], obj{"events": opt}); got.OK == nil {
			t.Errorf("events=%v must not enable event frames", opt)
		}
	}
}

func TestUnexpectedFailuresAreOpaque(t *testing.T) {
	h := newHarness(t, nil)
	for name, call := range map[string]callFunc{
		"error": func(context.Context, string, Args) (any, error) { return nil, errors.New("secret") },
		"panic": func(context.Context, string, Args) (any, error) { panic("secret") },
		"json":  func(context.Context, string, Args) (any, error) { return make(chan int), nil },
	} {
		h.mu.Lock()
		h.call = call
		h.mu.Unlock()
		h.request("daemon.reload", nil, nil) // Rebuilds the session with the new call function.
		got := h.request("info", nil, nil)
		if got.code() != errs.InternalError || strings.Contains(got.Error.Message, "secret") {
			t.Errorf("%s: %+v", name, got.Error)
		}
	}
	h.mu.Lock()
	h.call = echo
	h.mu.Unlock()
	h.request("daemon.reload", nil, nil)
	if got := h.request("info", nil, nil); got.code() != "" {
		t.Errorf("a panic must release its lease: %+v", got.Error)
	}
}

func TestPlaceholderSession(t *testing.T) {
	settings := &config.Settings{Host: "h", User: "u", Port: 22}
	session, err := newPlaceholderSession(SessionOptions{Settings: settings})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := session.Call(context.Background(), "info", nil); !errs.IsCode(err, errs.NotImplemented) {
		t.Errorf("info: %v", err)
	}
	if _, err := session.Call(context.Background(), "sudo", nil); !errs.IsCode(err, errs.SudoDisabled) {
		t.Errorf("sudo without a grant: %v", err)
	}
}

func TestRunRespectsLockAndStaleState(t *testing.T) {
	root := t.TempDir()
	t.Setenv(ipc.StateDirEnv, filepath.Join(root, "state"))
	t.Setenv("APPDATA", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	lockPath, err := ipc.LockPath()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := ipc.TryLock(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	stale := ipc.State{Port: 1, Token: "stale"}
	if err := ipc.WriteState(stale); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background()); err != nil {
		t.Fatalf("a second daemon must exit cleanly: %v", err)
	}
	if state := ipc.ReadState(); state == nil || state.Token != "stale" {
		t.Error("a second daemon must not touch the state of the running one")
	}

	// A transient probe that releases the lock within the retry window must not abort startup.
	go func() {
		time.Sleep(60 * time.Millisecond)
		_ = lock.Release()
	}()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx) }()
	eventually(t, "fresh state", func() bool { state := ipc.ReadState(); return state != nil && state.Token != "stale" })
	if running, err := ipc.DaemonRunning(); err != nil || !running {
		t.Errorf("DaemonRunning = %v, %v", running, err)
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if running, err := ipc.DaemonRunning(); err != nil || running || ipc.ReadState() != nil {
		t.Errorf("after stop: running %v, %v, state %v", running, err, ipc.ReadState())
	}
}
