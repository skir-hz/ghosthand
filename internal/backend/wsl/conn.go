package wsl

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	// killGrace bounds the wait for a killed wsl.exe and for output still held open by its children.
	killGrace = 3 * time.Second
	// explainLimit is how long a failed wsl.exe may take to exit on its own before it is killed.
	explainLimit = 2 * time.Second
	// drainLimit bounds the wait for the last output of a process that has ended.
	drainLimit      = time.Second
	diagnosticLimit = 64 * 1024
)

// child is a wsl.exe process. Its output pipes are independent of exec.Cmd, so the exit status can be
// collected in the background without cutting off unread output.
type child struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *os.File
	stderr *os.File
	done   chan struct{} // Closed once the process has been reaped.
}

func (c *connection) command(argv ...string) (*exec.Cmd, error) {
	cmd, err := c.launch(argv...)
	if err != nil {
		return nil, err
	}
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = wslEnv(cmd.Env)
	cmd.WaitDelay = killGrace
	hideWindow(cmd)
	return cmd, nil
}

func launchFailure(cause error) error {
	return backend.Failure(nil, errs.ConnectionFailed, "Failed to launch wsl.exe", cause)
}

func (c *connection) spawn(argv ...string) (*child, error) {
	cmd, err := c.command(argv...)
	if err != nil {
		return nil, launchFailure(err)
	}
	p := &child{cmd: cmd, done: make(chan struct{})}
	if p.stdin, err = cmd.StdinPipe(); err != nil {
		return nil, launchFailure(err)
	}
	var stdout, stderr *os.File
	if p.stdout, stdout, err = os.Pipe(); err == nil {
		if p.stderr, stderr, err = os.Pipe(); err == nil {
			cmd.Stdout, cmd.Stderr = stdout, stderr
			err = cmd.Start()
		}
	}
	// The process holds its own copies; ours would keep the pipes open after it exits.
	for _, file := range []*os.File{stdout, stderr} {
		if file != nil {
			_ = file.Close()
		}
	}
	if err != nil {
		p.closePipes()
		return nil, launchFailure(err)
	}
	go func() {
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *child) closePipes() {
	_ = p.stdin.Close()
	for _, file := range []*os.File{p.stdout, p.stderr} {
		if file != nil {
			_ = file.Close()
		}
	}
}

func (p *child) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *child) kill() { _ = p.cmd.Process.Kill() }

func (p *child) waitExit(limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-p.done:
		return true
	case <-timer.C:
		return false
	}
}

// terminate kills the process if needed and releases the pipes. Stdin goes first, so that a Linux command
// waiting for input sees its end. The output pipes are only closed after the exit, because it reliably
// ends a blocked read on Windows, unlike closing the file.
func (p *child) terminate() {
	_ = p.stdin.Close()
	if !p.exited() {
		p.kill()
	}
	if p.waitExit(killGrace) {
		p.closePipes()
	}
}

// connection launches processes in one distribution; the file agent decides whether it is alive.
type connection struct {
	launch       Launcher
	explicitUser bool
	agent        *agent
	env          backend.EnvInfo
}

func (c *connection) EnvInfo() backend.EnvInfo { return c.env }
func (c *connection) IsClosed() bool           { return c.agent.isClosed() }
func (c *connection) Close() error             { return c.agent.Close() }

// explainExit collects what a failed process still has to say and classifies the failure. stdout is what
// was already read from that stream; stderr is called after the process has ended, and must return when its
// context is done. A process that does not exit by itself is killed, and then its exit code means nothing.
func (c *connection) explainExit(p *child, stdout []byte, stderr func(context.Context) []byte) error {
	_ = p.stdin.Close()
	rest := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(io.LimitReader(p.stdout, diagnosticLimit))
		rest <- data
	}()
	code := 0
	if p.waitExit(explainLimit) {
		code = p.cmd.ProcessState.ExitCode()
	} else {
		p.kill()
	}
	ctx, cancel := context.WithTimeout(context.Background(), drainLimit)
	defer cancel()
	select {
	case data := <-rest:
		stdout = append(stdout, data...)
	case <-ctx.Done():
	}
	return classifyExit(code, c.explicitUser, stdout, stderr(ctx))
}

// Run executes a helper command with the PATH reduced to Linux directories, so tools such as python3
// can never resolve to a Windows executable. Stderr may start with warnings of wsl.exe itself.
func (c *connection) Run(ctx context.Context, command string, stdin []byte) (backend.CompletedProcess, error) {
	var none backend.CompletedProcess
	if err := ctx.Err(); err != nil {
		return none, err
	}
	cmd, err := c.command("/usr/bin/env", "PATH="+c.env.CleanPath, "/bin/sh", "-c", command)
	if err != nil {
		return none, launchFailure(err)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(stdin), &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return none, launchFailure(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		<-done // WaitDelay bounds this.
		return none, ctx.Err()
	}
	// The exit code covers an ExitError. Anything else, such as ErrWaitDelay, means incomplete output.
	if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
		return none, backend.Failure(nil, errs.ConnectionFailed, "WSL connection or process failed", err)
	}
	code := cmd.ProcessState.ExitCode()
	if code < 0 || code > 255 {
		return none, classifyExit(code, c.explicitUser, stdout.Bytes(), stderr.Bytes())
	}
	return backend.CompletedProcess{ExitStatus: &code, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, nil
}

// CreateProcess starts a user command with its normal PATH. The wrapper script prints a random marker
// first, which separates start-up warnings of wsl.exe from the stderr of the command.
//
// Closing the process ends wsl.exe but not the Linux processes behind it, as closing an SSH channel does.
// Whoever starts something that can outlive wsl.exe has to end it first: ops/exec_core.go runs each command
// in its own process group, which it ends with cancelGroup before it calls Close.
func (c *connection) CreateProcess(ctx context.Context, command string) (backend.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	marker := "GH-WSL-START-" + rand.Text()
	p, err := c.spawn("/bin/sh", "-c", embedassets.MustScript("wsl_process_wrapper.sh"), "_", marker, command)
	if err != nil {
		return nil, err
	}
	stderr := bufio.NewReaderSize(p.stderr, diagnosticLimit)
	started := make(chan error, 1)
	go func() { started <- c.awaitMarker(p, stderr, marker) }()
	select {
	case err = <-started:
	case <-ctx.Done():
		p.terminate()
		select { // The exit ends all reads of awaitMarker, so nothing stays behind.
		case <-started:
		case <-time.After(killGrace):
		}
		return nil, ctx.Err()
	}
	if err != nil {
		p.terminate()
		return nil, err
	}
	return &process{child: p, stderr: stderr, explicitUser: c.explicitUser}, nil
}

func (c *connection) awaitMarker(p *child, stderr *bufio.Reader, marker string) error {
	var before []byte
	for {
		line, err := stderr.ReadSlice('\n')
		if string(bytes.TrimRight(line, "\r\n")) == marker {
			return nil
		}
		before = append(before, line[:min(len(line), diagnosticLimit-len(before))]...)
		if errors.Is(err, bufio.ErrBufferFull) {
			return backend.Failure(nil, errs.ConnectionFailed,
				"WSL process emitted an oversized pre-startup diagnostic line", nil)
		}
		if err != nil {
			return c.explainExit(p, nil, func(context.Context) []byte { return before })
		}
	}
}

type process struct {
	child        *child
	stderr       io.Reader
	explicitUser bool
	closed       atomic.Bool
	closeOnce    sync.Once
}

func (p *process) Stdin() io.WriteCloser { return p.child.stdin }
func (p *process) Stdout() io.Reader     { return p.child.stdout }
func (p *process) Stderr() io.Reader     { return p.stderr }

func (p *process) Wait() (*int, error) {
	<-p.child.done
	if p.closed.Load() {
		// Killed by Close, so there is no Linux exit status. On Windows, the code of a killed process is 1
		// and looks like a real one.
		return nil, nil
	}
	code := p.child.cmd.ProcessState.ExitCode() // -1 if waiting failed and there is no state.
	if code >= 0 && code <= 255 {
		return &code, nil
	}
	return nil, classifyExit(code, p.explicitUser, nil, nil)
}

func (p *process) Close() error {
	p.closeOnce.Do(func() {
		p.closed.Store(!p.child.exited())
		p.child.terminate()
	})
	return nil
}
