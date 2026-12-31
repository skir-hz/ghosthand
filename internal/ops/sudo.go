package ops

import (
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/sudoprompt"
)

// ProcessNotStarted means that the gate of a sudo command was never released, so nothing ran as root.
const ProcessNotStarted ProcessState = "not_started"

// SudoRequest describes one command to run as root.
type SudoRequest struct {
	Argv    []string // Argv[0] is an absolute path. No shell is involved.
	CWD     string   // As in ExecRequest.
	Timeout int      // Seconds, starting after the approval.
}

// SudoResult is the outcome of an approved command, even if sudo refused to run it. Unlike the output of
// Exec, that of a root command is never cached.
type SudoResult struct {
	ExitCode        *int         `json:"exit_code"` // See ExecResult.
	Stdout          string       `json:"stdout"`
	Stderr          string       `json:"stderr"`
	StdoutTruncated bool         `json:"stdout_truncated"`
	StderrTruncated bool         `json:"stderr_truncated"`
	DurationMS      int64        `json:"duration_ms"` // Without the approval.
	TimedOut        bool         `json:"timed_out"`
	ProcessState    ProcessState `json:"process_state"` // ProcessNotStarted, ProcessUnknown, or ProcessExited.
	RequestID       string       `json:"request_id"`
	Target          string       `json:"target"`
	CWD             string       `json:"cwd"`
	ErrorCode       string       `json:"error_code,omitempty"`
}

// sudoApprover shows a review to the user. It returns what the approval dialog has printed, which is the
// password if the review asks for one. The caller has to clear it.
type sudoApprover func(ctx context.Context, review []byte) ([]byte, error)

func approvalUnavailable() error {
	return errs.New(errs.ApprovalUnavailable, "Local password dialog unavailable or invalid")
}

// BuildSudoCommand returns the command line that runs argv as root in cwd. It prints readyMarker on stderr
// and waits for the line releaseToken on stdin before it runs argv, which gets an empty stdin itself. With
// requirePassword, sudo prints authMarker first and then reads the password from stdin. Without it, the
// login user must be root already.
func BuildSudoCommand(requirePassword bool, cwd, authMarker, readyMarker, releaseToken string, argv []string) string {
	words := []string{"/usr/bin/env", "-i", "PATH=/usr/sbin:/usr/bin:/sbin:/bin"}
	if requirePassword {
		// -k ignores cached credentials, so that every command needs its own approval.
		words = append(words, "/usr/bin/sudo", "-k", "-S", "-p", authMarker, "-u", "root", "--")
	}
	words = append(words, "/bin/sh", "-c", embedassets.MustScript("sudo_gate.sh"), "ghosthand", cwd, readyMarker, releaseToken)
	return "exec " + pytext.ShellJoin(append(words, argv...))
}

// Sudo runs a command as root after the user has approved it at the desktop. It is never run twice. A
// command that exceeds its time limit is no error, and neither is one that sudo refuses; see
// SudoResult.ErrorCode. The details of an error tell in process_state whether the command may have run.
func (p *Project) Sudo(ctx context.Context, req SudoRequest) (result *SudoResult, err error) {
	env := p.newSubject("cwd", req.CWD)
	setState := func(state ProcessState) { env.ids["process_state"] = string(state) }
	setState(ProcessNotStarted)
	defer p.explain(env, &err)
	if !p.sudoEnabled {
		return nil, errs.New(errs.SudoDisabled, "Desktop sudo approval is disabled")
	}
	cwd, err := parseWritePath(req.CWD, p.settings)
	if err != nil {
		return nil, err
	}
	if req.Timeout < 1 || len(req.Argv) == 0 || !strings.HasPrefix(req.Argv[0], "/") ||
		slices.ContainsFunc(req.Argv, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
		return nil, errs.New(errs.InvalidArgument, "Provide absolute executable argv and a positive timeout")
	}
	select {
	case p.sudoSlot <- struct{}{}:
		defer func() { <-p.sudoSlot }()
	default:
		return nil, errs.New(errs.SudoBusy, "Another sudo request is pending")
	}
	var lost *SudoResult // What is known about a command whose connection was lost.
	err = p.once(ctx, env, func(s backend.Session) error {
		dir, _, err := enterCWD(ctx, s, cwd, p.settings, func(cwd string) { env.ids["cwd"] = cwd })
		if err != nil {
			return err
		}
		review, requirePassword := p.sudoReview(s, dir, req)
		events.EmitSudoApprovalWaiting(ctx, int(sudoprompt.DefaultDialogTimeout.Seconds()))
		password, err := p.approveSudo(ctx, review)
		if err != nil {
			clear(password)
			return err
		}
		if requirePassword && !sudoprompt.ValidatePassword(password) || !requirePassword && len(password) != 0 {
			clear(password)
			return approvalUnavailable()
		}
		run := newSudoRun(password, requirePassword, p.settings.OutputLimit)
		defer run.wipePassword()
		events.EmitSudoApproved(ctx)
		got, err := run.run(ctx, s.Conn(), dir, req)
		setState(got.ProcessState)
		if err != nil {
			if backend.IsReconnectable(err) {
				lost = got
			}
			return err
		}
		result = got
		return nil
	})
	if lost != nil {
		public := backend.ToGhosthandError(err, p.transport())
		return nil, errs.WithDetails(errs.ConnectionFailed, public.Message, map[string]any{
			"exit_code": nil, "stdout": lost.Stdout, "stderr": lost.Stderr,
			"stdout_truncated": lost.StdoutTruncated, "stderr_truncated": lost.StderrTruncated,
		})
	}
	if err != nil {
		return nil, err
	}
	result.RequestID, result.Target, result.CWD = env.requestID, env.target, env.ids["cwd"]
	return result, nil
}

// sudoReview returns what the user is asked to approve. It names the real target, not SSH_TARGET_NAME.
func (p *Project) sudoReview(s backend.Session, dir string, req SudoRequest) (review []byte, requirePassword bool) {
	command := []reviewField{{"run_as", "root"}, {"cwd", dir}, {"argv", req.Argv}, {"timeout_seconds", req.Timeout}}
	if wsl := s.Conn().EnvInfo().WSL; wsl != nil {
		requirePassword = wsl.UID != 0
		fields := append([]reviewField{{"wsl_distro", wsl.Distro}, {"user", wsl.User}}, command...)
		return encodeReviewJSON(append(fields, reviewField{"require_password", requirePassword})), requirePassword
	}
	return encodeReviewJSON(append([]reviewField{
		{"host", p.settings.Host}, {"port", p.settings.Port}, {"user", p.settings.User},
	}, command...)), true
}

// reviewField is a string, an int, a bool, or a []string with its JSON name.
type reviewField struct {
	name  string
	value any
}

// encodeReviewJSON is Python json.dumps(fields, indent=2). sudoprompt.ParsePayload only accepts ASCII, so
// that nothing can get lost or change on the way to the user.
func encodeReviewJSON(fields []reviewField) []byte {
	if len(fields) == 0 {
		return []byte("{}")
	}
	var out strings.Builder
	for i, field := range fields {
		out.WriteString([]string{"{", ","}[min(i, 1)] + "\n  " + pytext.ASCIIJSONString(field.name) + ": ")
		switch value := field.value.(type) {
		case string:
			out.WriteString(pytext.ASCIIJSONString(value))
		case int:
			out.WriteString(strconv.Itoa(value))
		case bool:
			out.WriteString(strconv.FormatBool(value))
		case []string:
			if len(value) == 0 {
				out.WriteString("[]")
				continue
			}
			for i, item := range value {
				out.WriteString([]string{"[", ","}[min(i, 1)] + "\n    " + pytext.ASCIIJSONString(item))
			}
			out.WriteString("\n  ]")
		}
	}
	out.WriteString("\n}")
	return []byte(out.String())
}

// sudoRun is one run of an approved command. The embedded mutex of execution guards password and state.
type sudoRun struct {
	execution
	requirePassword      bool
	auth, ready, release string // Random for each run, so that no other output can imitate them.
	out, err             *TerminalOutputBuffer
	activity             *sudoActivity

	password []byte // nil once it was sent or wiped.
	state    ProcessState
}

// newSudoRun takes over password.
func newSudoRun(password []byte, requirePassword bool, limit int) *sudoRun {
	x := &sudoRun{
		requirePassword: requirePassword, password: password, state: ProcessNotStarted,
		ready: "GH-READY-" + randomHex(16), release: randomHex(16),
	}
	if requirePassword {
		x.auth = "GH-AUTH-" + randomHex(16) // Otherwise empty, which passGate never matches.
	}
	x.activity = newSudoActivity(x.release)
	x.out, x.err = x.activity.newBuffer(limit), x.activity.newBuffer(limit)
	x.stdout.sink, x.stderr.sink = x.out.Append, x.err.Append
	return x
}

// run launches the command and waits for its end. If the connection is lost, or in case of another error,
// the result describes what has happened until then.
func (x *sudoRun) run(ctx context.Context, conn backend.Connection, dir string, req SudoRequest) (*SudoResult, error) {
	started := time.Now()
	runCtx, cancel := context.WithTimeout(ctx, secondsOf(req.Timeout))
	launch := BuildSudoCommand(x.requirePassword, dir, x.auth, x.ready, x.release, req.Argv)
	stopHeartbeat, waitHeartbeat := x.activity.startHeartbeat(ctx)
	exitCode, err := x.start(runCtx, conn, launch, x.interact)
	stopHeartbeat() // Does not wait: a client that stopped reading must not delay the cleanup.
	stopped := runCtx.Err() != nil && errors.Is(err, runCtx.Err()) && !backend.IsReconnectable(err)
	cancel()
	if err != nil {
		x.abort()
	}
	if stopped {
		x.finishOutput() // Messages about the termination are not output of the command.
		// The login user cannot kill root processes, so cancelGroup is of no use here. Only the server or sudo
		// itself may be able to end the command.
		if t, ok := x.proc.(backend.Terminator); ok {
			_ = backend.CloseBounded(t.Terminate)
		}
	}
	x.close()

	x.mu.Lock()
	state := x.state
	x.mu.Unlock()
	if exitCode != nil && state == ProcessUnknown {
		state = ProcessExited
	}
	result := &SudoResult{
		ExitCode: exitCode, Stdout: x.out.Display(), Stderr: x.err.Display(),
		StdoutTruncated: x.out.Truncated(), StderrTruncated: x.err.Truncated(),
		DurationMS: time.Since(started).Round(time.Millisecond).Milliseconds(),
		TimedOut:   stopped, ProcessState: state,
	}
	if stopped {
		// The caller may have given up as well, before or during the termination.
		err = ctx.Err()
	}
	switch {
	case stopped:
		result.ErrorCode = errs.Timeout
	case exitCode == nil:
		result.ErrorCode = errs.ConnectionFailed
	case state == ProcessNotStarted:
		result.ErrorCode = errs.SudoNotStarted
	}
	waitHeartbeat() // Nothing may follow the result.
	return result, err
}

// interact passes the gate, collects the output, and returns the exit code.
func (x *sudoRun) interact() (*int, error) {
	stdin, stderr := x.proc.Stdin(), x.proc.Stderr()
	x.passGate(stdin, stderr)
	x.wipePassword()
	_ = stdin.Close() // Wait reports a lost connection.

	results := make(chan error, 2)
	x.readers.Go(func() { results <- x.stdout.drain(activityReader{x.proc.Stdout(), x.activity}) })
	x.readers.Go(func() { results <- x.stderr.drain(activityReader{stderr, x.activity}) })
	for range 2 {
		if err := <-results; err != nil {
			return nil, err
		}
	}
	return x.proc.Wait()
}

// passGate sends the password and the release token when they are asked for. It reads stderr byte by byte,
// because the very first byte that is not part of an expected marker ends the exchange: from there on,
// stderr is output, and nothing in it may elicit the password. Failed writes are ignored, as the end of the
// streams and the exit status explain them better.
func (x *sudoRun) passGate(stdin io.Writer, stderr io.Reader) {
	expected := []string{x.ready}
	if x.requirePassword {
		expected = []string{x.auth, x.ready}
	}
	var prefix []byte
	next := make([]byte, 1)
	for {
		_, err := io.ReadFull(stderr, next)
		if err == nil {
			prefix = append(prefix, next[0])
		}
		if err != nil || !slices.ContainsFunc(expected, func(marker string) bool { return strings.HasPrefix(marker, string(prefix)) }) {
			x.stderr.add(prefix, false)
			return
		}
		switch string(prefix) {
		case x.ready:
			if x.markReleased() {
				_, _ = io.WriteString(stdin, x.release+"\n")
			}
			return
		case x.auth:
			x.sendPassword(stdin)
			expected, prefix = []string{x.ready}, nil // sudo gets a single attempt.
		}
	}
}

// markReleased records that the command may run from now on. It returns false if the run was aborted, which
// has been reported as not started.
func (x *sudoRun) markReleased() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.aborted {
		return false
	}
	x.state = ProcessUnknown
	x.activity.release()
	return true
}

func (x *sudoRun) sendPassword(stdin io.Writer) {
	x.mu.Lock()
	line := append(make([]byte, 0, len(x.password)+1), x.password...) // Never grows, which would leave a copy behind.
	defer clear(line)
	send := x.password != nil && !x.aborted
	clear(x.password)
	x.password = nil
	x.mu.Unlock()
	if send {
		_, _ = stdin.Write(append(line, '\n'))
	}
}

func (x *sudoRun) wipePassword() {
	x.mu.Lock()
	defer x.mu.Unlock()
	clear(x.password)
	x.password = nil
}
