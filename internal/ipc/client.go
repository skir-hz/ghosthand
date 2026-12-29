package ipc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/version"
)

const (
	connectTimeout = 2 * time.Second
	startTimeout   = 15 * time.Second
	startPoll      = 50 * time.Millisecond
)

// Request is one daemon call. Exactly one of ProjectDir and EnvFile is set for project actions.
type Request struct {
	Action     string
	Params     map[string]any
	ProjectDir string
	EnvFile    string
	// Start launches a background daemon when none is running.
	Start bool
	// OnEvent opts in to interleaved progress frames; it runs on the calling goroutine.
	OnEvent func(map[string]any)
}

type wireRequest struct {
	Action     string         `json:"action"`
	Params     map[string]any `json:"params"`
	ProjectDir string         `json:"project_dir,omitempty"`
	EnvFile    string         `json:"env_file,omitempty"`
	Events     bool           `json:"events,omitempty"`
	Protocol   int            `json:"protocol"`
	Token      string         `json:"token"`
}

// Do sends the request and returns the raw JSON result, preserving the daemon's key order. There is
// no overall deadline because the daemon enforces operation timeouts; cancelling ctx closes the
// connection, which makes the daemon abort cancellable actions.
func (r Request) Do(ctx context.Context) (json.RawMessage, error) {
	conn, state, err := connectRunning(ctx)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		if !r.Start {
			return nil, errs.New(errs.DaemonNotRunning, "Ghosthand daemon is not running")
		}
		if conn, state, err = startDaemon(ctx); err != nil {
			return nil, err
		}
	}
	defer func() { _ = conn.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	result, err := r.exchange(conn, state)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return result, err
}

// connectRunning returns a nil connection when no live daemon is reachable.
func connectRunning(ctx context.Context) (net.Conn, *State, error) {
	state := ReadState()
	if state == nil {
		return nil, nil, nil
	}
	// Check the lock first so a stale port reused by another program never receives the token.
	running, err := DaemonRunning()
	if err != nil || !running {
		return nil, nil, err
	}
	dialer := net.Dialer{Timeout: connectTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(state.Port)))
	if err != nil {
		return nil, nil, ctx.Err() // An unreachable port means the daemon is starting or stopping.
	}
	return conn, state, nil
}

// spawnDaemon is replaced by tests.
var spawnDaemon = spawn

func startDaemon(ctx context.Context) (net.Conn, *State, error) {
	failed := func(err error) error {
		return errs.New(errs.DaemonStartFailed, fmt.Sprintf("Failed to start ghosthand daemon: %v", err))
	}
	// exited is nil until this client spawned a daemon itself.
	var exited <-chan int
	exitCode := -1
	childGone := false
	for deadline := time.Now().Add(startTimeout); time.Now().Before(deadline); {
		conn, state, err := connectRunning(ctx)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			return nil, nil, failed(err)
		}
		if conn != nil {
			return conn, state, nil
		}
		running, err := DaemonRunning()
		if err != nil {
			return nil, nil, failed(err)
		}
		if !running && exited == nil {
			if exited, err = spawnDaemon(); err != nil {
				return nil, nil, failed(err)
			}
		} else if !running && childGone {
			return nil, nil, errs.New(errs.DaemonStartFailed,
				fmt.Sprintf("Ghosthand daemon exited during startup (exit code %d); "+
					"run `ghosthand daemon run` to see the error", exitCode))
		}
		wait := exited
		if childGone {
			wait = nil
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case exitCode = <-wait:
			childGone = true
		case <-time.After(startPoll):
		}
	}
	return nil, nil, errs.New(errs.DaemonStartFailed,
		fmt.Sprintf("Ghosthand daemon did not become ready within %.0fs", startTimeout.Seconds()))
}

// spawn starts `<this executable> __daemon` detached from the caller's console, session, and pipes.
// The returned channel yields the exit code if the child ends while this client is still waiting.
func spawn() (<-chan int, error) {
	dir, err := StateDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	env := os.Environ()
	if os.Getenv(StateDirEnv) != "" {
		// Pin a relative override before the working directory changes; the last duplicate wins.
		env = append(env, StateDirEnv+"="+dir)
	}
	// The working directory is the state directory, so the daemon never blocks deleting a project.
	cmd, err := startDetached(executable, []string{"__daemon"}, dir, env)
	if err != nil {
		return nil, err
	}
	exited := make(chan int, 1)
	go func() {
		_ = cmd.Wait()
		exited <- cmd.ProcessState.ExitCode()
	}()
	return exited, nil
}

func connectionLost() error {
	return errs.New(errs.DaemonConnectionLost, "Lost connection to the daemon; check remote state before retrying")
}

func (r Request) exchange(conn net.Conn, state *State) (json.RawMessage, error) {
	params := r.Params
	if params == nil {
		params = map[string]any{}
	}
	var payload bytes.Buffer
	encoder := json.NewEncoder(&payload)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(wireRequest{
		Action: r.Action, Params: params, ProjectDir: r.ProjectDir, EnvFile: r.EnvFile,
		Events: r.OnEvent != nil, Protocol: ProtocolVersion, Token: state.Token,
	}); err != nil {
		return nil, errs.New(errs.InvalidRequest, fmt.Sprintf("Cannot encode request: %v", err))
	}
	if payload.Len() > MaxRequestBytes {
		return nil, errs.New(errs.InvalidRequest,
			fmt.Sprintf("Request exceeds maximum size (%d bytes)", MaxRequestBytes))
	}
	if _, err := conn.Write(payload.Bytes()); err != nil {
		return nil, connectionLost()
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && (err != io.EOF || len(line) == 0) {
			return nil, connectionLost()
		}
		var frame map[string]json.RawMessage
		if json.Unmarshal(line, &frame) != nil || frame == nil {
			return nil, errs.New(errs.DaemonError, "Daemon returned an invalid response")
		}
		ok, final := frame["ok"]
		if event := asString(frame["event"]); !final && event != "" {
			if r.OnEvent != nil {
				r.OnEvent(DecodeObject(line))
			}
			continue
		}
		if string(ok) == "true" {
			return frame["result"], nil
		}
		return nil, r.responseError(frame["error"], state)
	}
}

func (r Request) responseError(raw json.RawMessage, state *State) error {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	code, message := asString(fields["error_code"]), asString(fields["message"])
	if code == "" {
		code = errs.DaemonError
	}
	if message == "" {
		message = "Daemon request failed"
	}
	if code == errs.InvalidArgument && r.looksOutdated(message) {
		message += staleDaemonHint(state)
	}
	return errs.WithDetails(code, message, DecodeObject(fields["details"]))
}

// looksOutdated reports argument errors that a daemon of another version raises for newer requests.
func (r Request) looksOutdated(message string) bool {
	return strings.Contains(message, "Unknown action") || strings.Contains(message, "Unknown parameters") ||
		(r.EnvFile != "" && strings.Contains(message, "project_dir must be"))
}

func staleDaemonHint(state *State) string {
	const restart = "; run 'ghosthand daemon stop' to restart it"
	switch {
	case state.Version == "":
		return ""
	case state.Version != version.Version:
		return fmt.Sprintf("; running daemon is v%s while CLI is v%s%s", state.Version, version.Version, restart)
	case state.IsOtherBuild():
		return "; running daemon is a different build of v" + version.Version + restart
	}
	return ""
}

func asString(raw json.RawMessage) string {
	var text string
	_ = json.Unmarshal(raw, &text)
	return text
}

// DecodeObject decodes a JSON object keeping numbers as json.Number; it returns nil for other values.
func DecodeObject(raw []byte) map[string]any {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var object map[string]any
	if decoder.Decode(&object) != nil {
		return nil
	}
	return object
}

// LockPath is the daemon lock file inside StateDir.
func LockPath() (string, error) {
	dir, err := StateDir()
	return filepath.Join(dir, LockFile), err
}
