package ops

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	cancelGroupTimeout = 8 * time.Second
	// settleTimeout bounds the wait for a process that is already gone or closed to report its end.
	settleTimeout = 3 * time.Second
	// handshakeLineLimit is the longest line accepted before the command runs, in bytes.
	handshakeLineLimit = 4096
	stdinChunkChars    = 16_384
	readChunkBytes     = 32 * 1024
	minOutputChars     = 100
)

// ExecCommandOptions selects the variant of the remote launch command.
type ExecCommandOptions struct {
	// Search runs an internal search command with /bin/sh instead of the login shell of the user.
	Search bool
	// MergeStderr sends stderr of the command to stdout. It has no effect with Search.
	MergeStderr bool
	// ReadyMarker is printed on stderr once the launcher no longer reads stdin. It is needed if the
	// command gets input, and empty otherwise.
	ReadyMarker string
	// CleanPath is EnvInfo.CleanPath. It only affects the lookup of tools, never the PATH of the command.
	CleanPath string
}

// posixShellExec replaces the launcher with the login shell if that is a known POSIX shell, else /bin/sh.
// linux_job.py uses the same list, so exec and job start agree on the shell.
const posixShellExec = `sh_bin=/bin/sh; case "${SHELL:-}" in /*) case "${SHELL##*/}" in ` +
	`sh|dash|bash|zsh|ash|ksh|ksh93|mksh|pdksh|yash|oksh) ` +
	`[ -f "$SHELL" ] && [ -x "$SHELL" ] && sh_bin=$SHELL ;; esac ;; esac; exec "$sh_bin" -c ` + evalCommand

// readCommand reads the lines that launchInput sends after "start". A command that arrives incomplete
// must not run.
const readCommand = `IFS= read -r gh_left || exit 125; gh_nl=$(printf "\nx"); gh_nl=${gh_nl%x}; GHOSTHAND_COMMAND=; ` +
	`while IFS= read -r gh_line || exit 125; do GHOSTHAND_COMMAND=$GHOSTHAND_COMMAND$gh_line; ` +
	`gh_left=$((gh_left-1)); [ "$gh_left" -gt 0 ] || break; GHOSTHAND_COMMAND=$GHOSTHAND_COMMAND$gh_nl; done; ` +
	`export GHOSTHAND_COMMAND; `

// evalCommand is the quoted script that makes a shell run the command from its environment. As an argument,
// the command would show up in the process list, and "pkill -f" in a command would end its own shell.
// The command must not inherit the variable. Unsetting it on the same line keeps the line numbers right.
// linux_job.py does the same.
const evalCommand = `'eval "unset GHOSTHAND_COMMAND;$GHOSTHAND_COMMAND"'`

// BuildExecCommand returns the command line that runs a command in cwd as the leader of a new process group.
// It prints the group ID on stderr and then waits for launchInput, which contains the command, on stdin.
//
// The process group is created with the first of these that works, without extra round trips:
// util-linux "setsid --wait", python3, or a plain setsid in the foreground.
//
// Every shell on the way ends in an exec. One that stayed would show cwd in its arguments, and a command
// such as "pkill -f <name of the project>" would end it.
func BuildExecCommand(cwd string, opts ExecCommandOptions) string {
	wrapper := embedassets.MustScript("exec_proc_pgid_check.sh") +
		`printf "%s\n" "$$" >&2; IFS= read -r start && [ "$start" = start ] || exit 125; ` + readCommand
	if opts.ReadyMarker != "" {
		wrapper += `printf "%s\n" "` + opts.ReadyMarker + `" >&2; `
	}
	switch {
	case opts.Search:
		wrapper += "exec /bin/sh -c " + evalCommand
	case opts.MergeStderr:
		wrapper += posixShellExec + " 2>&1"
	default:
		wrapper += posixShellExec
	}

	// On WSL a tool such as python3 must not resolve to a Windows executable.
	lookupPath := ""
	if opts.CleanPath != "" {
		lookupPath = "PATH=" + pytext.ShellQuote(opts.CleanPath) + "; "
	}
	// No newline and no "!" here: the login shell that parses this may be csh.
	dir := pytext.ShellQuote(cwd)
	prelude := `cd -P ` + dir + ` && [ "$PWD" = ` + dir + ` ] || exit 125; gh_run() { ` +
		`gh_setsid=$(` + lookupPath + `command -v setsid 2>/dev/null); ` +
		`if [ -n "$gh_setsid" ] && "$gh_setsid" --wait /bin/sh -c : </dev/null >/dev/null 2>&1; then ` +
		`exec "$gh_setsid" --wait /bin/sh -c "$1"; ` +
		`elif gh_py=$(` + lookupPath + `command -v python3 2>/dev/null) && [ -n "$gh_py" ]; then ` +
		`exec "$gh_py" -I -c ` + pytext.ShellQuote(embedassets.MustScript("exec_python_launcher.py")) + ` "$1" ""; ` +
		`elif [ -n "$gh_setsid" ]; then ` +
		`exec /bin/sh -c ` + pytext.ShellQuote(`set +m; gh_rc=0; "$1" /bin/sh -c "$2" || gh_rc=$?; exit "$gh_rc"`) + ` sh "$gh_setsid" "$1"; ` +
		`else exit 125; fi; }; gh_run ` + pytext.ShellQuote(wrapper)
	return "exec /bin/sh -c " + pytext.ShellQuote(prelude)
}

// launchInput returns what the launch command reads before it runs command: "start", the number of lines
// of the command, and these lines.
func launchInput(command string) string {
	return "start\n" + strconv.Itoa(strings.Count(command, "\n")+1) + "\n" + command + "\n"
}

// BuildCancelGroupCommand returns the command line that ends a process group with SIGTERM and then SIGKILL.
// It exits with 0 if the group is gone, 1 if it is still running, and 2 if that is unknown.
func BuildCancelGroupCommand(group int, cleanPath string) string {
	script := embedassets.MustScript("cancel_group.sh")
	if cleanPath != "" {
		script = "PATH=" + pytext.ShellQuote(cleanPath) + "; export PATH; " + script
	}
	return "/bin/sh -c " + pytext.ShellQuote(script) + " sh " + strconv.Itoa(group)
}

// leaderScript exits with 0 if the leader of process group $1 has ended, 1 if it is still running, and 2 if
// that is unknown. The process name in the stat file can contain line breaks and parentheses. A process that
// does not lead a group and a session of its own has only reused the ID.
const leaderScript = `[ -r /proc/self/stat ] || exit 2; ` +
	`st=; while IFS= read -r sl || [ -n "$sl" ]; do st="$st $sl"; done <"/proc/$1/stat"; ` +
	`case "$st" in *") "*) ;; *) [ -e "/proc/$1" ] && exit 2; exit 0 ;; esac; ` +
	`set -- "$1" ${st##*) }; [ "$4" = "$1" ] && [ "$5" = "$1" ] || exit 0; case "$2" in [ZX]) exit 0 ;; esac; exit 1`

// ProcessState tells what became of the remote process group.
type ProcessState string

const (
	ProcessExited       ProcessState = "exited"
	ProcessTerminated   ProcessState = "terminated"
	ProcessStillRunning ProcessState = "still_running"
	ProcessUnknown      ProcessState = "unknown"
)

// ExecRequest describes one command.
type ExecRequest struct {
	Command string
	// CWD is relative to the project root, or absolute where the path policy allows that.
	CWD            string
	Timeout        int  // Seconds.
	MaxOutputChars *int // Display limit per stream; nil means the configured default.
	MergeStderr    bool
	Stdin          *string // nil closes stdin right away.
}

// ExecResult is the outcome of a command that was started, including one that timed out.
type ExecResult struct {
	// ExitCode is nil after a timeout, if the remote side never reported a status, or if the command goes on
	// without its launcher. In the last case ProcessState is ProcessStillRunning although TimedOut is false.
	ExitCode        *int         `json:"exit_code"`
	Stdout          string       `json:"stdout"`
	Stderr          string       `json:"stderr"`
	StdoutTruncated bool         `json:"stdout_truncated"`
	StderrTruncated bool         `json:"stderr_truncated"`
	DurationMS      int64        `json:"duration_ms"`
	TimedOut        bool         `json:"timed_out"`
	ProcessState    ProcessState `json:"process_state"`
	OutputLimit     int          `json:"output_limit,omitempty"`
	// OutputLimitClampedFrom is the requested limit if it was too large.
	OutputLimitClampedFrom *int `json:"output_limit_clamped_from,omitempty"`
	// OutputID gives access to the captured output if any stream is truncated. The other fields only
	// describe the truncated streams, in characters: everything the command printed, how much of it is
	// cached, and the range that is left out of Stdout or Stderr.
	OutputID            string `json:"output_id,omitempty"`
	StdoutTotalChars    *int   `json:"stdout_total_chars,omitempty"`
	StdoutCachedChars   *int   `json:"stdout_cached_chars,omitempty"`
	StdoutOmittedOffset *int   `json:"stdout_omitted_offset,omitempty"`
	StdoutOmittedEnd    *int   `json:"stdout_omitted_end,omitempty"`
	StderrTotalChars    *int   `json:"stderr_total_chars,omitempty"`
	StderrCachedChars   *int   `json:"stderr_cached_chars,omitempty"`
	StderrOmittedOffset *int   `json:"stderr_omitted_offset,omitempty"`
	StderrOmittedEnd    *int   `json:"stderr_omitted_end,omitempty"`
	RequestID           string `json:"request_id,omitempty"` // Set by Project.Exec, like Target.
	Target              string `json:"target,omitempty"`
	CWD                 string `json:"cwd,omitempty"`
	ErrorCode           string `json:"error_code,omitempty"` // TIMEOUT if TimedOut.
}

// Executor runs commands on the target of one project. It is safe for concurrent use.
type Executor struct {
	settings *config.Settings
	sessions *backend.Manager
	slots    chan struct{} // Limits how many commands run at once.
	outputs  *OutputCache  // Receives truncated output.
}

// NewExecutor returns an Executor that takes its connections from sessions.
func NewExecutor(settings *config.Settings, sessions *backend.Manager) *Executor {
	return &Executor{settings, sessions, make(chan struct{}, max(1, settings.MaxConcurrentExec)), NewOutputCache("")}
}

// Exec runs a command and collects its output. The command is never run twice, not even if the connection
// is lost. If ctx is canceled, the remote process group is ended before Exec returns the error. Errors of
// the backend are returned as they are; see backend.ToGhosthandError.
func (e *Executor) Exec(ctx context.Context, req ExecRequest) (*ExecResult, error) {
	return e.exec(ctx, req, func(backend.Session, string) {})
}

// exec is Exec that reports the session and the working directory it is about to use. It does that again
// when the directory has been resolved.
func (e *Executor) exec(ctx context.Context, req ExecRequest, progress func(s backend.Session, cwd string)) (*ExecResult, error) {
	cwd, err := parseWritePath(req.CWD, e.settings)
	if err != nil {
		return nil, err
	}
	if req.Timeout < 1 || pytext.Strip(req.Command) == "" || strings.ContainsRune(req.Command, 0) {
		return nil, errs.New(errs.InvalidArgument, "Provide a nonempty command and a positive timeout")
	}
	limit, clampedFrom, err := config.ResolveOutputLimit(e.settings.OutputLimit, req.MaxOutputChars, minOutputChars, "max_output_chars")
	if err != nil {
		return nil, err
	}
	if err := e.settings.CheckCommand(req.Command); err != nil {
		return nil, err
	}
	var result *ExecResult
	err = e.sessions.WithSession(ctx, func(s backend.Session) error {
		dir, _, err := enterCWD(ctx, s, cwd, e.settings, func(cwd string) { progress(s, cwd) })
		if err != nil {
			return err
		}
		result, err = e.runCommand(ctx, s.Conn(), dir, req.Command, runOptions{
			timeout: secondsOf(req.Timeout),
			limit:   limit, mergeStderr: req.MergeStderr, stdin: req.Stdin,
		})
		if err != nil {
			return err
		}
		result.CWD = dir
		result.OutputLimit, result.OutputLimitClampedFrom = limit, clampedFrom
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// secondsOf converts a time limit. It must not overflow, or a huge limit would expire at once.
func secondsOf(seconds int) time.Duration {
	return min(time.Duration(seconds), math.MaxInt64/time.Second) * time.Second
}

// parseWritePath validates a path before a connection is needed.
func parseWritePath(raw string, s *config.Settings) (string, error) {
	return config.CleanRemotePath(raw, s.EffectiveRestrictToRoot() && len(s.WritableRoots) == 0)
}

// resolveCWD resolves symlinks of a parsed path and checks the result against the path policy. Read-only
// roots never qualify, because a command can write to its working directory. canonicalWritable holds the
// roots that an absolute path was checked against.
func resolveCWD(ctx context.Context, s backend.Session, parsed string, settings *config.Settings) (resolvedDir string, canonicalWritable []string, err error) {
	return resolveWithin(ctx, s, parsed, settings, settings.WritableRoots, outsideWritable)
}

// enterCWD is resolveCWD for a path that must be a directory. It passes the path to progress, first as
// requested and then resolved, so that an error can tell which one is meant.
func enterCWD(ctx context.Context, s backend.Session, parsed string, settings *config.Settings, progress func(cwd string)) (dir string, canonicalWritable []string, err error) {
	progress(absolutePath(s, parsed))
	dir, canonicalWritable, err = resolveCWD(ctx, s, parsed, settings)
	if err != nil {
		return "", nil, err
	}
	progress(dir)
	isDir, err := s.FS().IsDir(ctx, dir)
	if err != nil {
		return "", nil, err
	}
	if !isDir {
		return "", nil, errs.New(errs.PathNotFound, "cwd must be a directory")
	}
	return dir, canonicalWritable, nil
}

type runOptions struct {
	timeout     time.Duration
	limit       int
	search      bool // Return the raw start of stdout, for a parser.
	mergeStderr bool
	stdin       *string
}

// runCommand runs command in the canonical directory cwd once a slot is free.
func (e *Executor) runCommand(ctx context.Context, conn backend.Connection, cwd, command string, opts runOptions) (*ExecResult, error) {
	select {
	case e.slots <- struct{}{}:
		defer func() { <-e.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	started := time.Now()
	var stdout, stderr *OutputBuffer
	var pagedOut, pagedErr *PagedOutputBuffer // nil for a search.
	run := &execution{command: command, stdin: opts.stdin}
	if opts.search {
		stdout, stderr = NewOutputBuffer(opts.limit), NewOutputBuffer(opts.limit)
		run.stdout.sink = func(text string, _ bool) { stdout.Append(text) }
		run.stderr.sink = func(text string, _ bool) { stderr.Append(text) }
	} else {
		pagedOut, pagedErr = NewPagedOutputBuffer(opts.limit), NewPagedOutputBuffer(opts.limit)
		stdout, stderr = &pagedOut.OutputBuffer, &pagedErr.OutputBuffer
		run.stdout.sink, run.stderr.sink = pagedOut.Append, pagedErr.Append
	}
	cleanPath := conn.EnvInfo().CleanPath
	launch := ExecCommandOptions{Search: opts.search, MergeStderr: opts.mergeStderr, CleanPath: cleanPath}
	if opts.stdin != nil {
		run.readyMarker = newReadyMarker()
		launch.ReadyMarker = run.readyMarker
	}

	runCtx, cancel := context.WithTimeout(ctx, opts.timeout)
	exitCode, err := run.start(runCtx, conn, BuildExecCommand(cwd, launch), run.interact)
	// The time limit covers the command only; it must not expire during the cleanup and hide another error.
	expired := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	cancel()
	state := ProcessExited
	if exitCode == nil {
		state = ProcessUnknown
	}
	if err != nil {
		// Messages about the cleanup, as from a killed shell, are not output of the command.
		run.finishOutput()
		// End the process group before the local process: without its wsl.exe or channel, the Linux side
		// would simply keep running.
		if group := run.abort(); group != 0 {
			state = cancelGroup(ctx, conn, group, cleanPath)
		}
	}
	run.close()
	if err == nil && !opts.search && launcherMayBeKilled(exitCode, conn.EnvInfo().Transport) {
		// The leader of the group is the command itself. Background processes that it left behind do not count.
		command := "/bin/sh -c " + pytext.ShellQuote(leaderScript) + " sh " + strconv.Itoa(run.group)
		if state = probeGroup(ctx, conn, command, ProcessExited); state == ProcessStillRunning {
			exitCode = nil // It was the status of the launcher.
		}
	}
	timedOut := false
	if err != nil {
		if !expired || !errors.Is(err, context.DeadlineExceeded) || backend.IsReconnectable(err) {
			return nil, err
		}
		// The caller may have given up as well, before or while the group was being ended.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		timedOut = true
	}

	result := &ExecResult{
		ExitCode: exitCode, Stdout: stdout.Display(), Stderr: stderr.Display(),
		StdoutTruncated: stdout.Truncated(), StderrTruncated: stderr.Truncated(),
		DurationMS: time.Since(started).Round(time.Millisecond).Milliseconds(),
		TimedOut:   timedOut, ProcessState: state,
	}
	if opts.search {
		result.Stdout = stdout.Head()
	} else if stdout.Truncated() || stderr.Truncated() {
		result.OutputID = e.outputs.Store(pagedOut, pagedErr)
		result.StdoutTotalChars, result.StdoutCachedChars, result.StdoutOmittedOffset, result.StdoutOmittedEnd = describeTruncation(pagedOut)
		result.StderrTotalChars, result.StderrCachedChars, result.StderrOmittedOffset, result.StderrOmittedEnd = describeTruncation(pagedErr)
	}
	if timedOut {
		result.ErrorCode = errs.Timeout
	}
	return result, nil
}

// describeTruncation returns nil values for a stream that is displayed completely.
func describeTruncation(b *PagedOutputBuffer) (total, cached, omittedStart, omittedEnd *int) {
	start, end, ok := b.OmittedRange()
	if !ok {
		return nil, nil, nil, nil
	}
	all, captured := b.Total(), b.Captured()
	return &all, &captured, &start, &end
}

func newReadyMarker() string {
	var id [16]byte
	_, _ = rand.Read(id[:]) // Never fails.
	return "GH-STDIN-" + hex.EncodeToString(id[:])
}

// launcherMayBeKilled reports whether exitCode can mean that SIGKILL or SIGTERM ended the launcher, while
// the command is still running. A command can exit with the same code, so this needs a closer look. That
// costs a round trip, which other signals are too unlikely to justify.
func launcherMayBeKilled(exitCode *int, transport string) bool {
	if exitCode == nil {
		return false
	}
	signal := *exitCode - 128
	if transport == backend.TransportWSL {
		signal = *exitCode // wsl.exe returns the plain signal number.
	}
	return signal == 9 || signal == 15
}

// cancelGroup ends a remote process group. It ignores that ctx is done, since that is why it is called.
func cancelGroup(ctx context.Context, conn backend.Connection, group int, cleanPath string) ProcessState {
	return probeGroup(context.WithoutCancel(ctx), conn, BuildCancelGroupCommand(group, cleanPath), ProcessTerminated)
}

// probeGroup runs a command that exits with 0 if a process group is gone, 1 if it is still running, and 2
// if that is unknown. It returns gone in the first case.
func probeGroup(ctx context.Context, conn backend.Connection, command string, gone ProcessState) ProcessState {
	ctx, cancel := context.WithTimeout(ctx, cancelGroupTimeout)
	defer cancel()
	done, err := conn.Run(ctx, command, nil)
	if err != nil || done.ExitStatus == nil {
		return ProcessUnknown
	}
	switch *done.ExitStatus {
	case 0:
		return gone
	case 1:
		return ProcessStillRunning
	}
	return ProcessUnknown
}

// streamCollector decodes one output stream into its buffer.
type streamCollector struct {
	sink func(text string, final bool)

	mu     sync.Mutex
	dec    UTF8Decoder
	closed bool
}

func (c *streamCollector) drain(r io.Reader) error {
	buf := make([]byte, readChunkBytes)
	for {
		n, err := r.Read(buf)
		c.add(buf[:n], err == io.EOF)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return backend.Wrap(backend.ErrIO, err)
		}
	}
}

func (c *streamCollector) add(data []byte, eof bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	text := c.dec.Decode(data)
	if eof {
		text += c.dec.Flush()
	}
	c.sink(text, false)
}

// finish makes the buffer final. Whatever drain reads after that is discarded.
func (c *streamCollector) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		c.sink("", true)
	}
}

// execution is one run of a launch command.
type execution struct {
	command        string
	stdin          *string
	readyMarker    string
	stdout, stderr streamCollector

	proc    backend.Process // nil if it could not be created.
	readers sync.WaitGroup  // Only used by the goroutine that runs interact.
	settled chan struct{}   // Closed once interact and the readers are done.

	mu      sync.Mutex
	group   int // Process group ID, or 0 before the handshake.
	aborted bool
}

// start launches the process, lets interact control it, and waits for the result, or until ctx is done.
func (x *execution) start(ctx context.Context, conn backend.Connection, launch string, interact func() (*int, error)) (*int, error) {
	proc, err := conn.CreateProcess(ctx, launch)
	if err != nil {
		return nil, err
	}
	x.proc = proc
	type outcome struct {
		exitCode *int
		err      error
	}
	// Reads and writes cannot be canceled, so they run separately until close ends them.
	done := make(chan outcome, 1)
	x.settled = make(chan struct{})
	go func() {
		defer close(x.settled)
		exitCode, err := interact()
		done <- outcome{exitCode, err}
		x.readers.Wait()
	}()
	select {
	case out := <-done:
		return out.exitCode, out.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// begin records the process group, unless the execution was aborted and nobody would end the group.
func (x *execution) begin(group int) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.aborted {
		return false
	}
	x.group = group
	return true
}

// abort keeps the command from starting if it has not been started yet, and returns the group to end.
func (x *execution) abort() (group int) {
	x.mu.Lock()
	defer x.mu.Unlock()
	x.aborted = true
	return x.group
}

// close releases the process and completes the output buffers.
func (x *execution) close() {
	if x.proc != nil {
		_ = backend.CloseBounded(x.proc.Close)
		// Usually immediate; only a dead connection keeps the readers waiting.
		select {
		case <-x.settled:
		case <-time.After(settleTimeout):
		}
	}
	x.finishOutput()
}

func (x *execution) finishOutput() {
	x.stdout.finish()
	x.stderr.finish()
}

// interact performs the handshake, transfers all streams, and returns the exit code.
func (x *execution) interact() (*int, error) {
	stdin := x.proc.Stdin()
	stderr := bufio.NewReaderSize(x.proc.Stderr(), handshakeLineLimit)
	const noGroup = "Could not start an isolated remote process group"
	line, err := readLine(stderr)
	group := parseGroup(line)
	// The number on an incomplete line may be cut off, and so be the ID of an unrelated group.
	if err != nil || group == 0 {
		return nil, x.startFailure(noGroup, err)
	}
	if !x.begin(group) {
		return nil, context.Canceled // Nobody is waiting for the result anymore.
	}
	if _, err := io.WriteString(stdin, launchInput(x.command)); err != nil {
		return nil, x.startFailure(noGroup, err)
	}
	if x.stdin == nil {
		_ = stdin.Close() // Wait reports a lost connection.
	} else if line, err := readLine(stderr); err != nil || line != x.readyMarker {
		// Input sent now could be taken for the command, or be lost in the buffer of the launcher.
		return nil, x.startFailure("Could not initialize remote process stdin", err)
	}

	// All streams must move at the same time, or a full one would block the command.
	tasks := 2
	results := make(chan error, 3)
	x.readers.Go(func() { results <- x.stdout.drain(x.proc.Stdout()) })
	x.readers.Go(func() { results <- x.stderr.drain(stderr) })
	if x.stdin != nil {
		tasks++
		go func() { results <- feed(stdin, *x.stdin) }()
	}
	for range tasks {
		if err := <-results; err != nil {
			return nil, err
		}
	}
	return x.proc.Wait()
}

// startFailure explains why the handshake failed. After an I/O error the process has usually ended, and
// its status can reveal a more specific reason, such as a lost connection.
func (x *execution) startFailure(message string, ioErr error) error {
	if ioErr != nil && !errors.Is(ioErr, bufio.ErrBufferFull) {
		ended := make(chan error, 1)
		go func() {
			_, err := x.proc.Wait()
			ended <- err
		}()
		select {
		case err := <-ended:
			if err != nil {
				return err
			}
		case <-time.After(settleTimeout):
		}
	}
	return errs.New(errs.ExecStartFailed, message)
}

// readLine returns the next line without its line break. If the stream ends first or the line exceeds the
// buffer, it returns an error along with the incomplete line, which must not be used.
func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	return strings.TrimRight(string(line), "\r\n"), err
}

// parseGroup returns the process group ID on the first handshake line, or 0 if it is not a plain decimal
// number above 1. Signaling group 0 or 1 would hit the wrong processes.
func parseGroup(line string) int {
	for _, c := range line {
		if c < '0' || c > '9' {
			return 0
		}
	}
	group, err := strconv.Atoi(line)
	if err != nil || group <= 1 {
		return 0
	}
	return group
}

// feed writes data and closes the stream. A command may end without reading all of its input.
func feed(w io.WriteCloser, data string) error {
	for data != "" {
		chunk := firstRunes(data, stdinChunkChars)
		data = data[len(chunk):]
		if _, err := io.WriteString(w, chunk); err != nil {
			if isPeerClosed(err) {
				_ = w.Close()
				return nil
			}
			return backend.Wrap(backend.ErrIO, err)
		}
	}
	if err := w.Close(); err != nil && !isPeerClosed(err) {
		return backend.Wrap(backend.ErrIO, err)
	}
	return nil
}

// isPeerClosed reports whether a write failed only because the command no longer reads its input. An SSH
// channel reports io.EOF, and os/exec closes our end once a local process has exited.
func isPeerClosed(err error) bool {
	const (
		errorBrokenPipe = syscall.Errno(109) // Windows ERROR_BROKEN_PIPE.
		errorNoData     = syscall.Errno(232) // Windows ERROR_NO_DATA.
	)
	for _, target := range []error{io.EOF, io.ErrClosedPipe, fs.ErrClosed, syscall.EPIPE, syscall.ECONNRESET} {
		if errors.Is(err, target) {
			return true
		}
	}
	return runtime.GOOS == "windows" && (errors.Is(err, errorBrokenPipe) || errors.Is(err, errorNoData))
}
