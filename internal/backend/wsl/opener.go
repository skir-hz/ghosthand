// Package wsl implements the backend contract for local WSL distributions: file access goes through one
// long-lived wsl_fs.py agent, and every command is its own wsl.exe process.
package wsl

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	defaultHandshakeTimeout = 15 * time.Second
	defaultDistro           = "*"
	defaultCleanPath        = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	unknownUID              = -1
)

// Launcher builds the local command that executes a Linux argv in the target distribution.
type Launcher func(argv ...string) (*exec.Cmd, error)

// Opener opens sessions for one project that targets WSL.
type Opener struct {
	cfg              *config.Settings
	launch           Launcher
	handshakeTimeout time.Duration
}

// Option adjusts an Opener; production code uses the defaults.
type Option func(*Opener)

// WithLauncher replaces wsl.exe, which also lifts the restriction to Windows hosts.
func WithLauncher(launch Launcher) Option { return func(o *Opener) { o.launch = launch } }

// WithHandshakeTimeout bounds starting the distribution and the file agent.
func WithHandshakeTimeout(timeout time.Duration) Option {
	return func(o *Opener) { o.handshakeTimeout = timeout }
}

// NewOpener returns an Opener for a project with WSL_DISTRO set.
func NewOpener(cfg *config.Settings, options ...Option) *Opener {
	o := &Opener{cfg: cfg, handshakeTimeout: defaultHandshakeTimeout}
	for _, option := range options {
		option(o)
	}
	return o
}

type session struct {
	conn   *connection
	root   string
	target string
}

func (s *session) Conn() backend.Connection { return s.conn }
func (s *session) FS() backend.FileSystem   { return s.conn.agent }
func (s *session) Root() string             { return s.root }
func (s *session) Target() string           { return s.target }
func (s *session) Close() error             { return s.conn.Close() }

// Open starts the file agent and resolves the distribution, user, and project root.
func (o *Opener) Open(ctx context.Context) (backend.Session, error) {
	launch := o.launch
	if launch == nil {
		if runtime.GOOS != "windows" {
			return nil, backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid,
				"WSL targets are only supported when running on Windows", nil)
		}
		exe, err := findWSL()
		if err != nil {
			return nil, err
		}
		launch = wslLauncher(exe, o.cfg)
	}
	conn := &connection{launch: launch, explicitUser: o.cfg.WSLUser != ""}
	child, err := conn.spawn("/bin/sh", "-c", embedassets.MustScript("wsl_fs_bootstrap.sh"))
	if err != nil {
		return nil, err
	}
	conn.agent = newAgent(child)
	hello, err := o.handshake(ctx, conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if !path.IsAbs(hello.Root) || !hello.RootIsDir {
		_ = conn.Close()
		return nil, backend.Failure(backend.ErrNotFound, errs.PathNotFound,
			"REMOTE_PROJECT_ROOT must resolve to a directory", nil)
	}
	info := &backend.WSLInfo{Distro: hello.Distro, User: hello.User, UID: unknownUID}
	if hello.UID != nil {
		info.UID = *hello.UID
	}
	if info.Distro == "" {
		info.Distro = "default"
		if o.cfg.WSLDistro != defaultDistro {
			info.Distro = o.cfg.WSLDistro
		}
	}
	if info.User == "" {
		info.User = "unknown"
		if o.cfg.WSLUser != "" {
			info.User = o.cfg.WSLUser
		}
	}
	cleanPath := hello.CleanPath
	if cleanPath == "" {
		cleanPath = defaultCleanPath // Run would clear PATH otherwise.
	}
	conn.env = backend.EnvInfo{
		Transport: backend.TransportWSL, CleanPath: cleanPath, DrvFSMounts: hello.DrvFSMounts, WSL: info,
	}
	target := o.cfg.TargetName
	if target == "" {
		target = "wsl:" + info.User + "@" + info.Distro
	}
	return &session{conn: conn, root: hello.Root, target: target}, nil
}

// handshake sends the agent source and the first request. If wsl.exe fails before the agent runs, its
// diagnostics arrive instead of a reply and are turned into a precise error.
func (o *Opener) handshake(ctx context.Context, conn *connection) (*helloReply, error) {
	helloCtx, cancel := context.WithTimeout(ctx, o.handshakeTimeout)
	defer cancel()
	source := embedassets.MustScript("wsl_fs.py")
	child := conn.agent.child
	type result struct {
		reply *helloReply
		err   error
	}
	done := make(chan result, 1)
	go func() {
		// The bootstrap reads the length line and then exactly that many bytes of source. A write
		// error means it already exited, which reading the reply explains better.
		_, _ = child.stdin.Write([]byte(strconv.Itoa(len(source)) + "\n" + source))
		var reply helloReply
		_, err := conn.agent.exchange(map[string]any{"op": "hello", "root": o.cfg.Root}, nil, &reply)
		done <- result{&reply, err}
	}()
	select {
	case <-helloCtx.Done():
		conn.agent.fail()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, backend.Wrap(backend.ErrTimeout, helloCtx.Err())
	case r := <-done:
		var broken *frameError
		if errors.As(r.err, &broken) {
			return nil, conn.explainExit(child, broken.received, conn.agent.diagnostics.bytes)
		}
		return r.reply, r.err
	}
}

// wslLauncher runs commands through exe in the configured distribution.
func wslLauncher(exe string, cfg *config.Settings) Launcher {
	return func(argv ...string) (*exec.Cmd, error) {
		return exec.Command(exe, wslArgs(cfg.WSLDistro, cfg.WSLUser, argv...)...), nil
	}
}

func findWSL() (string, error) { return findWSLWith(exec.LookPath, os.Stat, os.Getenv("SystemRoot")) }

// findWSLWith is findWSL with replaceable access to the system, so that tests can cover all hosts.
func findWSLWith(lookPath func(string) (string, error), stat func(string) (os.FileInfo, error), systemRoot string) (string, error) {
	exe, err := lookPath("wsl.exe")
	if err == nil {
		return exe, nil
	}
	// A 32-bit process only sees the real System32 through the Sysnative alias.
	if systemRoot == "" {
		systemRoot = `C:\Windows`
	}
	exe = filepath.Join(systemRoot, "Sysnative", "wsl.exe")
	if info, statErr := stat(exe); statErr == nil && info.Mode().IsRegular() {
		return exe, nil
	}
	return "", backend.Failure(nil, errs.ConnectionFailed, "wsl.exe was not found on this Windows host", err)
}

// wslArgs builds the wsl.exe arguments. "--cd /" avoids translating the Windows working directory, and
// "--exec" bypasses the login shell with its startup files.
func wslArgs(distro, user string, argv ...string) []string {
	var args []string
	if distro != defaultDistro {
		args = append(args, "--distribution", distro)
	}
	if user != "" {
		args = append(args, "--user", user)
	}
	return append(append(args, "--cd", "/", "--exec"), argv...)
}

// wslEnv drops WSLENV, which would forward Windows variables into Linux, and asks wsl.exe for UTF-8.
func wslEnv(environ []string) []string {
	env := slices.DeleteFunc(slices.Clone(environ), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(name, "WSLENV") || strings.EqualFold(name, "WSL_UTF8")
	})
	return append(env, "WSL_UTF8=1")
}

// decodeOutput decodes wsl.exe diagnostics, which are UTF-16LE on some error paths despite WSL_UTF8.
func decodeOutput(data []byte) string {
	if !bytes.ContainsRune(data, 0) {
		return strings.ToValidUTF8(string(data), "\ufffd")
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = uint16(data[2*i]) | uint16(data[2*i+1])<<8
	}
	return strings.TrimPrefix(string(utf16.Decode(units)), "\ufeff")
}

// classifyExit explains why wsl.exe or the bootstrap ended. Linux exit codes are 0-255; anything else
// comes from wsl.exe itself. The streams are decoded separately, because only one of them may be UTF-16
// and its alignment must not depend on the length of the other.
func classifyExit(code int, explicitUser bool, stdout, stderr []byte) error {
	var parts []string
	for _, chunk := range [][]byte{stdout, stderr} {
		if text := strings.TrimSpace(decodeOutput(chunk)); text != "" {
			parts = append(parts, text)
		}
	}
	text := strings.Join(parts, "\n")
	lower := strings.ToLower(text)
	contains := func(text string, needles ...string) bool {
		return slices.ContainsFunc(needles, func(needle string) bool { return strings.Contains(text, needle) })
	}
	invalid := func(message string) error {
		return backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid, message, nil)
	}
	failed := func(message string) error {
		return backend.Failure(nil, errs.ConnectionFailed, message, nil)
	}
	switch {
	case contains(text, "WSL_E_DISTRO_NOT_FOUND"):
		return invalid("Configured WSL distribution not found")
	case contains(text, "WSL_E_DEFAULT_DISTRO_NOT_FOUND"):
		return invalid("No default WSL distribution is configured")
	case contains(text, "WSL_E_USER_NOT_FOUND"),
		explicitUser && contains(lower, "getpwnam(", "getuid", "no such user", "user not found"):
		return invalid("Configured WSL user not found")
	case code == 127:
		return failed("WSL distribution does not have python3 installed")
	case code == 126:
		return failed("WSL distribution requires Python 3.8 or newer")
	case contains(text, "WSL_E_WSL_OPTIONAL_COMPONENT_REQUIRED", "HCS_E_", "Wsl/Service/"):
		return failed("WSL service or optional component is unavailable")
	case code < 0 || code > 255:
		return failed("WSL runtime failed to start the target process")
	}
	return failed("WSL connection or process failed")
}
