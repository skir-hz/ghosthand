package ops

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

func TestGoldenCancelGroupCommands(t *testing.T) {
	var cases struct {
		CancelGroup []struct {
			Group     int
			CleanPath *string `json:"clean_path"`
			Command   string
		} `json:"cancel_group"`
	}
	loadGolden(t, "remote_commands.json", &cases)
	if len(cases.CancelGroup) < 3 {
		t.Fatal("golden cases are missing")
	}
	text := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	for _, tc := range cases.CancelGroup {
		if got := BuildCancelGroupCommand(tc.Group, text(tc.CleanPath)); got != tc.Command {
			t.Errorf("group %d:\n got %s\nwant %s", tc.Group, got, tc.Command)
		}
	}
}

func TestBuildExecCommand(t *testing.T) {
	const (
		received = `export GHOSTHAND_COMMAND; `
		marker   = `printf "%s\n" "GH-STDIN-0" >&2; `
		inLogin  = `exec "$sh_bin" -c 'eval "unset GHOSTHAND_COMMAND;$GHOSTHAND_COMMAND"'`
	)
	for _, tc := range []struct {
		opts ExecCommandOptions
		end  string // What the wrapper does once it has the command.
	}{
		{ExecCommandOptions{}, posixShellExec},
		{ExecCommandOptions{Search: true}, `exec /bin/sh -c 'eval "unset GHOSTHAND_COMMAND;$GHOSTHAND_COMMAND"'`},
		{ExecCommandOptions{MergeStderr: true}, posixShellExec + " 2>&1"},
		// The marker must stay on stderr, so it comes before the redirection.
		{ExecCommandOptions{MergeStderr: true, ReadyMarker: "GH-STDIN-0"}, marker + posixShellExec + " 2>&1"},
		{ExecCommandOptions{ReadyMarker: "GH-STDIN-0", CleanPath: "/my tools:/bin"}, marker + posixShellExec},
	} {
		launch := BuildExecCommand("/srv/it's 目录", tc.opts)
		if !strings.HasPrefix(launch, "exec /bin/sh -c '") {
			t.Errorf("%+v: the login shell would stay in the process list: %s", tc.opts, launch)
		}
		// csh expands "!" even in single quotes, and rejects a quoted line break. fish unescapes \\ and \'.
		if strings.ContainsAny(launch, "\n!") || strings.Contains(launch, `\\`) || strings.Contains(launch, `\'`) {
			t.Errorf("%+v: not safe for all login shells: %s", tc.opts, launch)
		}
		// Undo the two levels of quoting around the wrapper. Only closing quotes may follow it.
		plain := strings.ReplaceAll(strings.ReplaceAll(launch, `'"'"'`, "'"), `'"'"'`, "'")
		if _, end, _ := strings.Cut(plain, received); strings.TrimRight(end, "'") != strings.TrimRight(tc.end, "'") {
			t.Errorf("%+v: the wrapper ends with %s, want %s", tc.opts, end, tc.end)
		}
		want := 0
		if tc.opts.CleanPath != "" {
			want = 2 // For setsid and python3.
		}
		if n := strings.Count(plain, `$(PATH='/my tools:/bin'; command -v `); n != want {
			t.Errorf("%+v: %d lookups with the clean PATH, want %d", tc.opts, n, want)
		}
	}
	if !strings.HasSuffix(posixShellExec, inLogin) {
		t.Errorf("the login shell is started with %s", posixShellExec)
	}
	search := ExecCommandOptions{Search: true}
	merged := ExecCommandOptions{Search: true, MergeStderr: true}
	if BuildExecCommand("/", search) != BuildExecCommand("/", merged) {
		t.Error("a search must never merge stderr")
	}
	for command, want := range map[string]string{
		"ls":          "start\n1\nls\n",
		"a\n\n b\\\n": "start\n4\na\n\n b\\\n\n",
	} {
		if got := launchInput(command); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		if got, ok := sshtest.ReadLaunchInput(strings.NewReader(want)); !ok || got != command {
			t.Errorf("read back %q", got)
		}
	}
}

// fakeProc is an in-process remote command. Its script runs as the remote side.
type fakeProc struct {
	in               *io.PipeReader
	stdin            io.WriteCloser
	outR, errR       *io.PipeReader
	out, err         *io.PipeWriter
	exit             chan struct{} // Closed by finish or Close.
	once             sync.Once
	status           *int
	waitErr          error
	closed           atomic.Bool
	unreadAtWait     atomic.Bool
	outDone, errDone atomic.Bool
	marker           string // Only for scripts.
	command          string // What the client asked to run.
}

type eofFlag struct {
	io.Reader
	flag *atomic.Bool
}

func (r eofFlag) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil {
		r.flag.Store(true)
	}
	return n, err
}

func newFakeProc(script func(p *fakeProc)) *fakeProc {
	p := &fakeProc{exit: make(chan struct{})}
	p.in, p.stdin = io.Pipe()
	p.outR, p.out = io.Pipe()
	p.errR, p.err = io.Pipe()
	go script(p)
	return p
}

// finish ends the remote command. A nil status means that the server never reported one.
func (p *fakeProc) finish(status *int, err error) {
	p.once.Do(func() {
		p.status, p.waitErr = status, err
		_ = p.in.CloseWithError(syscall.EPIPE)
		_ = p.out.Close()
		_ = p.err.Close()
		close(p.exit)
	})
}

func (p *fakeProc) Stdin() io.WriteCloser { return p.stdin }
func (p *fakeProc) Stdout() io.Reader     { return eofFlag{p.outR, &p.outDone} }
func (p *fakeProc) Stderr() io.Reader     { return eofFlag{p.errR, &p.errDone} }

func (p *fakeProc) Wait() (*int, error) {
	if !p.outDone.Load() || !p.errDone.Load() {
		p.unreadAtWait.Store(true)
	}
	<-p.exit
	return p.status, p.waitErr
}

func (p *fakeProc) Close() error {
	p.closed.Store(true)
	p.finish(nil, nil)
	return nil
}

// handshake plays the launcher and returns the input that follows the command.
func (p *fakeProc) handshake(group, marker string) *bufio.Reader {
	_, _ = io.WriteString(p.err, group+"\n")
	in := bufio.NewReader(p.in)
	var ok bool
	if p.command, ok = sshtest.ReadLaunchInput(in); !ok {
		p.finish(status(125), nil)
		return in
	}
	if marker != "" {
		_, _ = io.WriteString(p.err, marker+"\n")
	}
	return in
}

func status(code int) *int { return &code }

var markerRE = regexp.MustCompile(`GH-STDIN-[0-9a-f]{32}`)

// fakeSession is a remote host without processes of its own.
type fakeSession struct {
	backend.Session
	backend.Connection
	backend.FileSystem
	links map[string]string // Realpath results that differ from the path; "" means missing.
	files map[string]bool   // Paths that are not directories.
	proc  func(command string) (*fakeProc, error)
	run   func(ctx context.Context, command string) (backend.CompletedProcess, error)
	clean string // EnvInfo.CleanPath.

	transport string // EnvInfo.Transport; "" means "ssh".

	mu       sync.Mutex
	launches []string
	procs    []*fakeProc
	cancels  []string
	early    bool // A process was closed before its group was ended.
}

func (s *fakeSession) Conn() backend.Connection { return s }
func (s *fakeSession) FS() backend.FileSystem   { return s }
func (s *fakeSession) Root() string             { return "/srv/app" }
func (s *fakeSession) Close() error             { return nil }
func (s *fakeSession) IsClosed() bool           { return false }
func (s *fakeSession) EnvInfo() backend.EnvInfo {
	return backend.EnvInfo{Transport: cmp.Or(s.transport, "ssh"), CleanPath: s.clean}
}

func (s *fakeSession) IsDir(_ context.Context, p string) (bool, error) { return !s.files[p], nil }

func (s *fakeSession) Realpath(_ context.Context, p string) (string, error) {
	target, ok := s.links[p]
	switch {
	case !ok:
		return p, nil
	case target == "":
		return "", backend.Wrap(backend.ErrNotFound, nil)
	}
	return target, nil
}

func (s *fakeSession) CreateProcess(_ context.Context, command string) (backend.Process, error) {
	p, err := s.proc(command)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.launches = append(s.launches, command)
	if err != nil {
		return nil, err
	}
	s.procs = append(s.procs, p)
	return p, nil
}

func (s *fakeSession) Run(ctx context.Context, command string, _ []byte) (backend.CompletedProcess, error) {
	s.mu.Lock()
	s.cancels = append(s.cancels, command)
	for _, p := range s.procs {
		s.early = s.early || p.closed.Load()
	}
	s.mu.Unlock()
	if s.run == nil {
		return backend.CompletedProcess{ExitStatus: status(0)}, nil
	}
	return s.run(ctx, command)
}

// executor returns an Executor whose sessions are all s, and the number of sessions opened so far.
func executor(s *fakeSession, change func(*config.Settings)) (*Executor, *atomic.Int32) {
	settings := &config.Settings{Root: "/srv/app", OutputLimit: 12_000, MaxConcurrentExec: 4}
	if change != nil {
		change(settings)
	}
	opens := new(atomic.Int32)
	return NewExecutor(settings, backend.NewManager(opener{s, opens})), opens
}

type opener struct {
	session *fakeSession
	opens   *atomic.Int32
}

func (o opener) Open(context.Context) (backend.Session, error) {
	o.opens.Add(1)
	return o.session, nil
}

// simple returns a remote side that performs the handshake and then runs script.
func simple(script func(p *fakeProc, in *bufio.Reader)) func(string) (*fakeProc, error) {
	return func(command string) (*fakeProc, error) {
		return newFakeProc(func(p *fakeProc) { script(p, p.handshake("4321", markerRE.FindString(command))) }), nil
	}
}

// hang blocks like a long command until the process is closed.
func hang(p *fakeProc, _ *bufio.Reader) {
	_, _ = io.WriteString(p.out, "partial password=hunter2\n进")
	_, _ = p.out.Write([]byte("\xe5\xba")) // The timeout cuts this character off.
	<-p.exit
}

func TestExecValidation(t *testing.T) {
	blocked := func(s *config.Settings) { s.CommandBlacklist = []*regexp.Regexp{regexp.MustCompile(`rm\s+-rf`)} }
	restricted := func(s *config.Settings) { s.ReadonlyRoots = []string{"/data"} }
	for name, tc := range map[string]struct {
		req    ExecRequest
		change func(*config.Settings)
		code   string
	}{
		"empty cwd comes first":  {ExecRequest{CWD: "", Command: "", Timeout: 0}, blocked, errs.InvalidArgument},
		"cwd before timeout":     {ExecRequest{CWD: "../x", Command: "", Timeout: 0}, blocked, errs.PathOutsideRoot},
		"backslash":              {ExecRequest{CWD: `a\b`, Command: "ls", Timeout: 1}, nil, errs.InvalidArgument},
		"NUL in cwd":             {ExecRequest{CWD: "a\x00", Command: "ls", Timeout: 1}, nil, errs.InvalidArgument},
		"absolute cwd forbidden": {ExecRequest{CWD: "/data", Command: "ls", Timeout: 1}, restricted, errs.PathOutsideRoot},
		"timeout before blocked": {ExecRequest{CWD: ".", Command: "rm -rf /", Timeout: 0}, blocked, errs.InvalidArgument},
		"blank command":          {ExecRequest{CWD: ".", Command: " \n\t", Timeout: 1}, nil, errs.InvalidArgument},
		"NUL in command":         {ExecRequest{CWD: ".", Command: "a\x00b", Timeout: 1}, nil, errs.InvalidArgument},
		"output limit first":     {ExecRequest{CWD: ".", Command: "rm -rf /", Timeout: 1, MaxOutputChars: status(99)}, blocked, errs.InvalidArgument},
		"blocked":                {ExecRequest{CWD: ".", Command: "rm  -rf /", Timeout: 1}, blocked, errs.CommandBlocked},
		"blocked multi-line":     {ExecRequest{CWD: ".", Command: "ls\nrm -rf /\n", Timeout: 1}, blocked, errs.CommandBlocked},
	} {
		e, opens := executor(&fakeSession{}, tc.change)
		if _, err := e.Exec(t.Context(), tc.req); !errs.IsCode(err, tc.code) {
			t.Errorf("%s: got %v, want %s", name, err, tc.code)
		}
		if opens.Load() != 0 {
			t.Errorf("%s: a rejected request must not connect", name)
		}
	}

	s := &fakeSession{proc: simple(func(p *fakeProc, in *bufio.Reader) {
		data, _ := io.ReadAll(in)
		_, _ = p.out.Write(data)
		p.finish(status(0), nil)
	})}
	e, _ := executor(s, blocked)
	input := "rm -rf /"
	got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "cat", Timeout: 5, Stdin: &input})
	if err != nil || got.Stdout != input {
		t.Errorf("stdin must not be checked against the blacklist: %v, %+v", err, got)
	}
}

func TestExecWorkingDirectory(t *testing.T) {
	writable := func(s *config.Settings) {
		s.WritableRoots, s.ReadonlyRoots = []string{"/gone", "/out"}, []string{"/data"}
	}
	links := map[string]string{
		"/srv/app/link": "/etc", "/srv/app/in": "/srv/app/sub", "/gone": "", "/out": "/real/out", "/out/x": "/real/out/x",
		"/outside": "/real/outside", "/srv/app/missing": "", "/weird": "relative", "/srv/app/dots": "/srv/app/../etc",
	}
	for _, tc := range []struct {
		cwd    string
		change func(*config.Settings)
		want   string // Directory or error code.
	}{
		{".", nil, "/srv/app"},
		{"./a//b/", nil, "/srv/app/a/b"},
		{"in", nil, "/srv/app/sub"},
		{"link", nil, errs.PathOutsideRoot},
		{"dots", nil, errs.PathOutsideRoot},
		{"missing", nil, errs.PathNotFound},
		{"file", nil, errs.PathNotFound},
		{"/etc", nil, "/etc"},
		{"/weird", nil, errs.PathOutsideRoot},
		{"/out/x", writable, "/real/out/x"},
		{"/out", writable, "/real/out"},
		{"/outside", writable, errs.PathOutsideRoot},
		{"/data", writable, errs.PathOutsideRoot},
		{"/etc", writable, errs.PathOutsideRoot},
		{"a", writable, "/srv/app/a"},
	} {
		s := &fakeSession{links: links, files: map[string]bool{"/srv/app/file": true},
			proc: simple(func(p *fakeProc, _ *bufio.Reader) { p.finish(status(0), nil) })}
		e, _ := executor(s, tc.change)
		got, err := e.Exec(t.Context(), ExecRequest{CWD: tc.cwd, Command: "ls", Timeout: 5})
		if path.IsAbs(tc.want) {
			if err != nil || got.CWD != tc.want || s.launches[0] != BuildExecCommand(tc.want, ExecCommandOptions{}) {
				t.Errorf("%s: got %v, %+v, want %s", tc.cwd, err, got, tc.want)
			}
		} else if public := backend.ToGhosthandError(err, "ssh"); public == nil || public.ErrorCode != tc.want || len(s.launches) != 0 {
			t.Errorf("%s: got %v, want %s", tc.cwd, err, tc.want)
		}
	}
}

func TestExecResults(t *testing.T) {
	for name, tc := range map[string]struct {
		status *int
		state  ProcessState
	}{
		"success":        {status(0), ProcessExited},
		"failure":        {status(3), ProcessExited},
		"missing status": {nil, ProcessUnknown},
	} {
		s := &fakeSession{proc: simple(func(p *fakeProc, in *bufio.Reader) {
			if _, err := in.ReadByte(); err != io.EOF {
				t.Errorf("%s: stdin must be closed right after the handshake: %v", name, err)
			}
			for _, b := range []byte("中文 \x1b[1mAPI_TOKEN=abc\n") {
				_, _ = p.out.Write([]byte{b})
			}
			_, _ = p.err.Write([]byte("10%\r20%\rdone\xe4\xb8"))
			p.finish(tc.status, nil)
		})}
		e, _ := executor(s, nil)
		requested := 300_000
		got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "x", Timeout: 5, MaxOutputChars: &requested})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if (got.ExitCode == nil) != (tc.status == nil) || got.ExitCode != nil && *got.ExitCode != *tc.status ||
			got.ProcessState != tc.state || got.TimedOut || got.ErrorCode != "" {
			t.Errorf("%s: %+v", name, got)
		}
		if got.Stdout != "中文 API_TOKEN=[REDACTED]\n" || got.Stderr != "done\ufffd" {
			t.Errorf("%s: output %q, %q", name, got.Stdout, got.Stderr)
		}
		if got.OutputLimit != 200_000 || got.OutputLimitClampedFrom == nil || *got.OutputLimitClampedFrom != requested {
			t.Errorf("%s: limit %+v", name, got)
		}
		if len(s.cancels) != 0 || !s.procs[0].closed.Load() || s.procs[0].unreadAtWait.Load() {
			t.Errorf("%s: a finished process must be fully read, awaited, and released", name)
		}
	}
}

// TestExecLauncherKilled checks that the status of a killed launcher is not taken for the end of the command.
func TestExecLauncherKilled(t *testing.T) {
	for name, tc := range map[string]struct {
		transport string
		exit      int
		probe     *int
		checked   bool
		state     ProcessState
		wantExit  *int
	}{
		"ssh, running":       {"ssh", 143, status(1), true, ProcessStillRunning, nil},
		"ssh, SIGKILL":       {"ssh", 137, status(1), true, ProcessStillRunning, nil},
		"ssh, ended":         {"ssh", 143, status(0), true, ProcessExited, status(143)},
		"ssh, unknown":       {"ssh", 143, status(2), true, ProcessUnknown, status(143)},
		"ssh, no answer":     {"ssh", 143, nil, true, ProcessUnknown, status(143)},
		"ssh, plain failure": {"ssh", 15, status(1), false, ProcessExited, status(15)},
		"wsl, running":       {"wsl", 15, status(1), true, ProcessStillRunning, nil},
		"wsl, SIGKILL":       {"wsl", 9, status(1), true, ProcessStillRunning, nil},
		"wsl, plain failure": {"wsl", 1, status(1), false, ProcessExited, status(1)},
		"wsl, killed child":  {"wsl", 143, status(1), false, ProcessExited, status(143)}, // Reported by a launcher that is fine.
	} {
		s := &fakeSession{transport: tc.transport, run: exits(tc.probe)}
		s.proc = simple(func(p *fakeProc, _ *bufio.Reader) { p.finish(status(tc.exit), nil) })
		e, _ := executor(s, nil)
		got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "x", Timeout: 5})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.ProcessState != tc.state || (got.ExitCode == nil) != (tc.wantExit == nil) || got.ExitCode != nil && *got.ExitCode != *tc.wantExit ||
			got.TimedOut || got.ErrorCode != "" {
			t.Errorf("%s: %+v", name, got)
		}
		if checked := len(s.cancels) == 1 && strings.HasSuffix(s.cancels[0], " sh 4321"); checked != tc.checked || len(s.cancels) > 1 {
			t.Errorf("%s: ran %q", name, s.cancels)
		}
	}

	s := &fakeSession{proc: simple(func(p *fakeProc, _ *bufio.Reader) { p.finish(status(143), nil) })}
	e, _ := executor(s, nil)
	got, err := e.runCommand(t.Context(), s, "/srv/app", "x", runOptions{timeout: 5 * time.Second, limit: 100, search: true})
	if err != nil || *got.ExitCode != 143 || got.ProcessState != ProcessExited || len(s.cancels) != 0 {
		t.Errorf("a search needs no check: %v, %+v, %q", err, got, s.cancels)
	}
}

func TestExecTruncatesPerStream(t *testing.T) {
	s := &fakeSession{proc: simple(func(p *fakeProc, _ *bufio.Reader) {
		_, _ = io.WriteString(p.out, strings.Repeat("行\n", 5000))
		_, _ = io.WriteString(p.err, "short")
		p.finish(status(0), nil)
	})}
	e, _ := executor(s, nil)
	limit := 100
	got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "x", Timeout: 5, MaxOutputChars: &limit})
	if err != nil || !got.StdoutTruncated || got.StderrTruncated || len([]rune(got.Stdout)) > limit || got.Stderr != "short" ||
		!strings.Contains(got.Stdout, "characters omitted") {
		t.Errorf("%v, %+v", err, got)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"exit_code":0`, `"process_state":"exited"`, `"timed_out":false`, `"output_limit":100`, `"cwd":"/srv/app"`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("%s is missing in %s", field, data)
		}
	}
}

func TestExecOptionsReachTheLaunchCommand(t *testing.T) {
	s := &fakeSession{proc: simple(func(p *fakeProc, _ *bufio.Reader) {
		_, _ = io.WriteString(p.out, "password=raw\n")
		p.finish(status(0), nil)
	})}
	e, _ := executor(s, nil)
	if _, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "make", Timeout: 5, MergeStderr: true}); err != nil {
		t.Fatal(err)
	}
	if want := BuildExecCommand("/srv/app", ExecCommandOptions{MergeStderr: true}); s.launches[0] != want {
		t.Errorf("got %s", s.launches[0])
	}
	got, err := e.runCommand(t.Context(), s, "/srv/app", "rg x", runOptions{timeout: time.Minute, limit: 8, search: true})
	if err != nil || got.Stdout != "password" || !got.StdoutTruncated {
		t.Errorf("a search needs the raw start of stdout: %v, %+v", err, got)
	}
	if want := BuildExecCommand("/srv/app", ExecCommandOptions{Search: true}); s.launches[1] != want || s.procs[1].command != "rg x" {
		t.Errorf("got %s", s.launches[1])
	}
}

func TestExecStdin(t *testing.T) {
	input := strings.Repeat("数据😀\n", 100_000)
	s := &fakeSession{proc: simple(func(p *fakeProc, in *bufio.Reader) {
		// Echoing while reading deadlocks unless all streams move at the same time.
		n, err := io.Copy(p.out, in)
		_, _ = fmt.Fprintf(p.err, "%d %v", n, err)
		p.finish(status(0), nil)
	})}
	e, _ := executor(s, nil)
	limit := 1_000_000
	got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "cat", Timeout: 30, Stdin: &input, MaxOutputChars: &limit})
	if err != nil || got.Stderr != fmt.Sprintf("%d <nil>", len(input)) || !strings.HasPrefix(got.Stdout, "数据😀\n") {
		t.Fatalf("%v, stderr %q", err, got.Stderr)
	}
	first := markerRE.FindString(s.launches[0])
	if _, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "cat", Timeout: 30, Stdin: new(string)}); err != nil {
		t.Fatalf("empty input: %v", err)
	}
	if second := markerRE.FindString(s.launches[1]); first == "" || second == "" || first == second {
		t.Errorf("each run needs its own marker: %q, %q", first, second)
	}
}

func TestExecForwardsTheCleanPath(t *testing.T) {
	const clean = "/usr/local/bin:/opt/my tools"
	s := &fakeSession{proc: simple(hang), clean: clean}
	e, _ := executor(s, nil)
	if got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "sleep 100", Timeout: 1}); err != nil || !got.TimedOut {
		t.Fatalf("%v, %+v", err, got)
	}
	if want := BuildExecCommand("/srv/app", ExecCommandOptions{CleanPath: clean}); s.launches[0] != want {
		t.Errorf("launched %s", s.launches[0])
	}
	if want := BuildCancelGroupCommand(4321, clean); len(s.cancels) != 1 || s.cancels[0] != want {
		t.Errorf("canceled with %q", s.cancels)
	}
}

// brokenStdin fails like a pipe or channel whose reader is gone, but accepts the command.
type brokenStdin struct {
	io.WriteCloser
	writeErr, closeErr error
	started, closed    atomic.Bool
}

func (w *brokenStdin) Write(p []byte) (int, error) {
	if !w.started.Swap(true) || w.writeErr == nil {
		return w.WriteCloser.Write(p)
	}
	return 0, w.writeErr
}

func (w *brokenStdin) Close() error {
	w.closed.Store(true)
	_ = w.WriteCloser.Close()
	return w.closeErr
}

func TestExecStdinErrors(t *testing.T) {
	input := "data"
	for name, tc := range map[string]struct {
		writeErr, closeErr error
		tolerated          bool
	}{
		"EPIPE":          {fmt.Errorf("write: %w", syscall.EPIPE), nil, true},
		"ECONNRESET":     {syscall.ECONNRESET, nil, true},
		"SSH channel":    {io.EOF, nil, true},
		"in process":     {io.ErrClosedPipe, nil, true},
		"close":          {nil, io.EOF, true},
		"other on write": {errors.New("disk on fire"), nil, false},
		"other on close": {nil, errors.New("disk on fire"), false},
	} {
		var stdin *brokenStdin
		s := &fakeSession{proc: func(command string) (*fakeProc, error) {
			p := newFakeProc(func(p *fakeProc) {
				in := p.handshake("4321", markerRE.FindString(command))
				if !tc.tolerated {
					_, _ = io.Copy(io.Discard, in)
					<-p.exit
				}
				_, _ = io.WriteString(p.out, "done early")
				p.finish(status(7), nil)
			})
			stdin = &brokenStdin{WriteCloser: p.stdin, writeErr: tc.writeErr, closeErr: tc.closeErr}
			p.stdin = stdin
			return p, nil
		}}
		e, _ := executor(s, nil)
		got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "head -1", Timeout: 5, Stdin: &input})
		if tc.tolerated {
			if err != nil || *got.ExitCode != 7 || got.Stdout != "done early" || len(s.cancels) != 0 || !stdin.closed.Load() {
				t.Errorf("%s: %v, %+v", name, err, got)
			}
		} else if err == nil || len(s.cancels) != 1 || s.early {
			t.Errorf("%s: got %v and %d cancellations", name, err, len(s.cancels))
		}
	}
}

func TestExecHandshakeFailures(t *testing.T) {
	input := "data"
	lost := backend.Wrap(backend.ErrConnectionLost, io.EOF)
	for name, tc := range map[string]struct {
		script  func(p *fakeProc)
		cancels int
		code    string
	}{
		"no group":      {func(p *fakeProc) { p.finish(status(125), nil) }, 0, errs.ExecStartFailed},
		"noise":         {func(p *fakeProc) { p.handshake("bash: warning", "") }, 0, errs.ExecStartFailed},
		"group zero":    {func(p *fakeProc) { p.handshake("0", "") }, 0, errs.ExecStartFailed},
		"group one":     {func(p *fakeProc) { p.handshake("1", "") }, 0, errs.ExecStartFailed},
		"negative":      {func(p *fakeProc) { p.handshake("-42", "") }, 0, errs.ExecStartFailed},
		"signed":        {func(p *fakeProc) { p.handshake("+42", "") }, 0, errs.ExecStartFailed},
		"other digits":  {func(p *fakeProc) { p.handshake("４２", "") }, 0, errs.ExecStartFailed},
		"overflow":      {func(p *fakeProc) { p.handshake("99999999999999999999", "") }, 0, errs.ExecStartFailed},
		"endless line":  {func(p *fakeProc) { p.handshake(strings.Repeat("1", 1<<20), "") }, 0, errs.ExecStartFailed},
		"cut off group": {func(p *fakeProc) { _, _ = io.WriteString(p.err, "4321"); p.finish(status(125), nil) }, 0, errs.ExecStartFailed},
		"endless zeros": {func(p *fakeProc) { _, _ = io.WriteString(p.err, strings.Repeat("0", handshakeLineLimit-4)+"4321") }, 0, errs.ExecStartFailed},
		"wrong marker":  {func(p *fakeProc) { p.handshake("42", "GH-STDIN-other") }, 1, errs.ExecStartFailed},
		"cut off marker": {func(p *fakeProc) {
			p.handshake("42", "")
			_, _ = io.WriteString(p.err, p.marker)
			p.finish(status(1), nil)
		}, 1, errs.ExecStartFailed},
		"no marker":       {func(p *fakeProc) { p.handshake("42", ""); p.finish(status(1), nil) }, 1, errs.ExecStartFailed},
		"connection lost": {func(p *fakeProc) { p.finish(nil, lost) }, 0, errs.ConnectionFailed},
	} {
		s := &fakeSession{proc: func(command string) (*fakeProc, error) {
			return newFakeProc(func(p *fakeProc) {
				p.marker = markerRE.FindString(command)
				tc.script(p)
			}), nil
		}}
		e, opens := executor(s, nil)
		got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "cat", Timeout: 30, Stdin: &input})
		if public := backend.ToGhosthandError(err, "ssh"); got != nil || public == nil || public.ErrorCode != tc.code {
			t.Errorf("%s: got %v, want %s", name, err, tc.code)
		}
		if len(s.cancels) != tc.cancels || s.early || !s.procs[0].closed.Load() || opens.Load() != 1 {
			t.Errorf("%s: %d cancellations, early %v", name, len(s.cancels), s.early)
		}
	}
}

func TestExecNeverRetries(t *testing.T) {
	lost := backend.Wrap(backend.ErrConnectionLost, nil)
	for name, proc := range map[string]func(string) (*fakeProc, error){
		"start": func(string) (*fakeProc, error) { return nil, lost },
		"end":   simple(func(p *fakeProc, _ *bufio.Reader) { p.finish(nil, lost) }),
	} {
		s := &fakeSession{proc: proc}
		e, opens := executor(s, nil)
		_, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "make deploy", Timeout: 30})
		if !backend.IsReconnectable(err) || len(s.launches) != 1 || opens.Load() != 1 {
			t.Errorf("%s: got %v after %d launches", name, err, len(s.launches))
		}
	}
}

func TestExecTimeout(t *testing.T) {
	for name, tc := range map[string]struct {
		run  func(context.Context, string) (backend.CompletedProcess, error)
		want ProcessState
	}{
		"terminated":    {exits(status(0)), ProcessTerminated},
		"still running": {exits(status(1)), ProcessStillRunning},
		"probe failed":  {exits(status(2)), ProcessUnknown},
		"no status":     {exits(nil), ProcessUnknown},
		"cancel failed": {func(context.Context, string) (backend.CompletedProcess, error) {
			return backend.CompletedProcess{ExitStatus: status(0)}, backend.ErrChannelOpen
		}, ProcessUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &fakeSession{proc: simple(hang)}
			s.run = func(ctx context.Context, command string) (backend.CompletedProcess, error) {
				_, _ = io.WriteString(s.procs[0].err, "Terminated\n") // Must still be read, but not reported.
				return tc.run(ctx, command)
			}
			e, _ := executor(s, nil)
			got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "sleep 100", Timeout: 1})
			if err != nil {
				t.Fatal(err)
			}
			if !got.TimedOut || got.ExitCode != nil || got.ErrorCode != errs.Timeout || got.ProcessState != tc.want || got.DurationMS < 1000 {
				t.Errorf("%+v", got)
			}
			if got.Stderr != "" || got.Stdout != "partial password=[REDACTED]\n进" {
				t.Errorf("partial output %q", got.Stdout)
			}
			if len(s.cancels) != 1 || s.cancels[0] != BuildCancelGroupCommand(4321, "") || s.early || !s.procs[0].closed.Load() {
				t.Errorf("cancellations %q, early %v", s.cancels, s.early)
			}
		})
	}
	t.Run("only during the cleanup", func(t *testing.T) {
		t.Parallel()
		// The process fails by itself, with an error that looks like the end of the time limit.
		s := &fakeSession{proc: simple(func(p *fakeProc, _ *bufio.Reader) { p.finish(nil, context.DeadlineExceeded) })}
		s.run = func(context.Context, string) (backend.CompletedProcess, error) {
			time.Sleep(1200 * time.Millisecond)
			return backend.CompletedProcess{ExitStatus: status(0)}, nil
		}
		e, _ := executor(s, nil)
		got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "x", Timeout: 1})
		if got != nil || !errors.Is(err, context.DeadlineExceeded) || len(s.cancels) != 1 {
			t.Errorf("%v, %+v, %q", err, got, s.cancels)
		}
	})
	t.Run("during the handshake", func(t *testing.T) {
		t.Parallel()
		s := &fakeSession{proc: func(string) (*fakeProc, error) { return newFakeProc(func(p *fakeProc) { <-p.exit }), nil }}
		e, _ := executor(s, nil)
		got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "x", Timeout: 1})
		if err != nil || !got.TimedOut || got.ProcessState != ProcessUnknown || len(s.cancels) != 0 {
			t.Errorf("%v, %+v, %q", err, got, s.cancels)
		}
	})
}

func exits(status *int) func(context.Context, string) (backend.CompletedProcess, error) {
	return func(context.Context, string) (backend.CompletedProcess, error) {
		return backend.CompletedProcess{ExitStatus: status}, nil
	}
}

func TestExecCancellation(t *testing.T) {
	t.Run("while running", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &fakeSession{proc: simple(func(p *fakeProc, in *bufio.Reader) {
			cancel()
			hang(p, in)
		})}
		s.run = func(ctx context.Context, _ string) (backend.CompletedProcess, error) {
			deadline, ok := ctx.Deadline()
			if left := time.Until(deadline); ctx.Err() != nil || !ok || left < 7*time.Second || left > cancelGroupTimeout {
				t.Errorf("the cleanup needs its own time limit: %v, %v", ctx.Err(), left)
			}
			return backend.CompletedProcess{ExitStatus: status(0)}, nil
		}
		e, _ := executor(s, nil)
		got, err := e.Exec(ctx, ExecRequest{CWD: ".", Command: "sleep 100", Timeout: 60})
		if got != nil || !errors.Is(err, context.Canceled) || len(s.cancels) != 1 || s.early || !s.procs[0].closed.Load() {
			t.Errorf("%v, %+v, %d cancellations", err, got, len(s.cancels))
		}
	})
	t.Run("during the timeout cleanup", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := &fakeSession{proc: simple(hang)}
		s.run = func(ctx context.Context, _ string) (backend.CompletedProcess, error) {
			cancel()
			return backend.CompletedProcess{ExitStatus: status(0)}, ctx.Err()
		}
		e, _ := executor(s, nil)
		if got, err := e.Exec(ctx, ExecRequest{CWD: ".", Command: "sleep 100", Timeout: 1}); got != nil || !errors.Is(err, context.Canceled) {
			t.Errorf("a canceled request must not report a timeout: %v, %+v", err, got)
		}
	})
	t.Run("deadline of the caller", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		s := &fakeSession{proc: simple(hang)}
		e, _ := executor(s, nil)
		got, err := e.Exec(ctx, ExecRequest{CWD: ".", Command: "sleep 100", Timeout: 60})
		if got != nil || !errors.Is(err, context.DeadlineExceeded) || len(s.cancels) != 1 {
			t.Errorf("%v, %+v, %d cancellations", err, got, len(s.cancels))
		}
	})
	t.Run("group arrives too late", func(t *testing.T) {
		x := &execution{}
		if x.abort() != 0 || x.begin(42) {
			t.Error("a command must not start after its execution was aborted")
		}
	})
}

func TestExecSlots(t *testing.T) {
	const total, limit = 6, 2
	var running, peak atomic.Int32
	release := make(chan struct{})
	s := &fakeSession{proc: simple(func(p *fakeProc, _ *bufio.Reader) {
		n := running.Add(1)
		for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
		}
		<-release
		running.Add(-1)
		p.finish(status(0), nil)
	})}
	e, _ := executor(s, func(s *config.Settings) { s.MaxConcurrentExec = limit })
	results := make(chan error, total)
	for range total {
		go func() {
			_, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "x", Timeout: 30})
			results <- err
		}()
	}
	for running.Load() < limit {
		time.Sleep(time.Millisecond)
	}
	waiting, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := e.Exec(waiting, ExecRequest{CWD: ".", Command: "x", Timeout: 30}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for a slot must honor the context: %v", err)
	}
	close(release)
	for range total {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if peak.Load() != limit || len(s.launches) != total {
		t.Errorf("peak %d, %d launches", peak.Load(), len(s.launches))
	}
}
