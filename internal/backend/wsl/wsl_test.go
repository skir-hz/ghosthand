package wsl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const helperEnv = "GHOSTHAND_WSL_TEST_HELPER"

// TestMain doubles as a stand-in for wsl.exe in tests that need precise process behavior.
func TestMain(m *testing.M) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	args := os.Args[1:]
	switch mode {
	case "exit":
		// args: exit code, stdout, stderr
		_, _ = io.WriteString(os.Stdout, args[1])
		_, _ = io.WriteString(os.Stderr, args[2])
		code, _ := strconv.Atoi(args[0])
		os.Exit(code)
	case "exit-utf16":
		// args: stdout, encoded like wsl.exe does; stderr
		_, _ = io.WriteString(os.Stdout, utf16le(args[0]))
		_, _ = io.WriteString(os.Stderr, args[1])
		os.Exit(1)
	case "hang":
		time.Sleep(time.Minute)
	case "linux":
		runLinuxCommand(args)
	}
	os.Exit(0)
}

// runLinuxCommand imitates the two command forms the backend runs, for hosts without /bin/sh. The
// command "N" copies stdin to stdout and exits with status N.
func runLinuxCommand(args []string) {
	command := args[len(args)-1]
	if args[0] == "/bin/sh" {
		_, _ = fmt.Fprintf(os.Stderr, "wsl: start-up warning\n\n%s\n", args[len(args)-2])
	}
	_, _ = io.Copy(os.Stdout, os.Stdin)
	_, _ = io.WriteString(os.Stderr, "linux stderr")
	code, _ := strconv.Atoi(strings.TrimPrefix(command, "cat; printf 'linux stderr' >&2; exit "))
	os.Exit(code)
}

func helper(mode string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	return cmd
}

func findPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3", "python", "py"} {
		if exec.Command(name, "-c", "import sys; sys.exit(sys.version_info < (3, 9))").Run() == nil {
			return name
		}
	}
	t.Skip("needs Python 3.9 or newer to run wsl_fs.py")
	return ""
}

// localLauncher runs the real wsl_fs.py with the local Python instead of inside WSL, and other commands
// in the test helper or, where it exists, the real /bin/sh. prelude is Python code run before the agent.
func localLauncher(t *testing.T, dir, prelude string) Launcher {
	t.Helper()
	python := findPython(t)
	if runtime.GOOS == "windows" {
		// "/dir" is a valid Windows path on the current drive, so only results need converting.
		prelude = "import os\n_real = os.path.realpath\n" +
			"os.path.realpath = lambda p: _real(p)[2:].replace(chr(92), '/')\n" + prelude
	}
	loader := prelude + "\nimport sys\nn = int(sys.stdin.buffer.readline())\n" +
		"exec(compile(sys.stdin.buffer.read(n), 'wsl_fs.py', 'exec'), {'__name__': '__main__'})\n"
	return func(argv ...string) (*exec.Cmd, error) {
		if strings.Contains(argv[len(argv)-1], "sys.stdin.buffer.read(n)") {
			cmd := exec.Command(python, "-I", "-c", loader)
			cmd.Dir = dir
			return cmd, nil
		}
		if runtime.GOOS == "windows" {
			return helper("linux", argv...), nil
		}
		return exec.Command(argv[0], argv[1:]...), nil
	}
}

func localRoot(t *testing.T) (dir, posix string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir, strings.TrimPrefix(filepath.ToSlash(dir), filepath.VolumeName(dir))
}

func wantCode(t *testing.T, err error, kind error, code string) {
	t.Helper()
	if kind != nil && !errors.Is(err, kind) {
		t.Errorf("got error %v, want kind %q", err, kind)
	}
	if err == nil {
		t.Errorf("got no error, want %s", code)
	} else if got := backend.ToGhosthandError(err, backend.TransportWSL).ErrorCode; got != code {
		t.Errorf("got code %s for %v, want %s", got, err, code)
	}
}

func put(t *testing.T, fs backend.FileSystem, name, content string) {
	t.Helper()
	file, err := fs.Open(t.Context(), name, backend.OpenOptions{Mode: backend.OpenCreateExclusive})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := io.WriteString(file, content); err != nil || n != len(content) {
		t.Fatalf("wrote %d bytes: %v", n, err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, fs backend.FileSystem, name string) string {
	t.Helper()
	file, err := fs.Open(t.Context(), name, backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// exercise drives a session only through the backend interfaces; dir must be an empty directory.
// posix enables the checks that need Linux file semantics.
func exercise(t *testing.T, s backend.Session, dir string, posix bool) {
	t.Helper()
	fs, ctx := s.FS(), t.Context()
	source, target := path.Join(dir, "source 中文"), path.Join(dir, "target")
	content := strings.Repeat("0123456789abcdef", (ioChunk+ioChunk/2)/16) // Needs several frames.
	put(t, fs, target, "old")
	put(t, fs, source, content)

	attrs, err := fs.Stat(ctx, source)
	if err != nil || attrs.Type != backend.Regular || !attrs.HasSize || attrs.Size != int64(len(content)) || !attrs.HasMTime {
		t.Errorf("Stat: %+v, %v", attrs, err)
	}
	if posix && (!attrs.HasMode || attrs.Mode != 0o600 || !attrs.HasUID || !attrs.HasUser) {
		t.Errorf("Stat: %+v, want mode 600 and an owner", attrs)
	}
	if real, err := fs.Realpath(ctx, dir+"/./target"); err != nil || real != target {
		t.Errorf("Realpath: %q, %v", real, err)
	}
	if isFile, err := fs.IsFile(ctx, source); !isFile || err != nil {
		t.Errorf("IsFile: %v, %v", isFile, err)
	}

	file, err := fs.Open(ctx, source, backend.OpenOptions{})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	if n, err := file.Read(buf); n != 4 || err != nil || string(buf) != "0123" {
		t.Errorf("Read: %q, %v", buf[:n], err)
	}
	if n, err := file.ReadAt(buf, 10); n != 4 || err != nil || string(buf) != "abcd" {
		t.Errorf("ReadAt: %q, %v", buf[:n], err)
	}
	if n, err := file.Read(buf); n != 4 || err != nil || string(buf) != "4567" {
		t.Errorf("ReadAt must not move the read position: %q, %v", buf[:n], err)
	}
	if n, err := file.ReadAt(buf, int64(len(content)-2)); n != 2 || err != io.EOF {
		t.Errorf("ReadAt across the end: %d, %v", n, err)
	}
	if err := file.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}

	_, err = fs.Open(ctx, target, backend.OpenOptions{Mode: backend.OpenCreateExclusive})
	if !errors.Is(err, backend.ErrExists) {
		t.Errorf("exclusive create over a file: %v", err)
	}
	if err := fs.Rename(ctx, source, target); !errors.Is(err, backend.ErrExists) || get(t, fs, target) != "old" {
		t.Errorf("Rename must not overwrite: %v", err)
	}
	if err := fs.Link(ctx, source, target); !errors.Is(err, backend.ErrExists) {
		t.Errorf("Link must not overwrite: %v", err)
	}
	if err := fs.PosixRename(ctx, source, target); err != nil || get(t, fs, target) != content {
		t.Errorf("PosixRename: %v", err)
	}
	if err := fs.Link(ctx, target, source); err != nil {
		t.Errorf("Link: %v", err)
	}
	if err := fs.Rename(ctx, source, source+"2"); err != nil {
		t.Errorf("Rename: %v", err)
	}
	sub := path.Join(dir, "sub")
	if err := fs.Mkdir(ctx, sub); err != nil {
		t.Errorf("Mkdir: %v", err)
	}
	if posix {
		uid, gid := int(attrs.UID), int(attrs.GID)
		if err := errors.Join(fs.Chmod(ctx, target, 0o640), fs.Chown(ctx, target, &uid, nil), fs.Chown(ctx, target, nil, &gid)); err != nil {
			t.Error(err)
		}
		file, err := fs.Open(ctx, target, backend.OpenOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(file.Chown(ctx, &uid, &gid), file.Chmod(ctx, 0o2750), file.Close()); err != nil {
			t.Error(err)
		}
		if attrs, err := fs.Lstat(ctx, target); err != nil || attrs.Mode != 0o2750 {
			t.Errorf("mode %o, %v", attrs.Mode, err)
		}
		if err := fs.Remove(ctx, sub); err == nil {
			t.Error("Remove must refuse directories")
		}
		if _, err := fs.Readlink(ctx, target); !errors.Is(err, backend.ErrIO) {
			t.Errorf("Readlink of a regular file: %v", err)
		}
	}

	entries, skipped, err := fs.ScanDir(ctx, []byte(dir), 0)
	names := map[string]backend.FileType{}
	for _, entry := range entries {
		names[string(entry.RawName)] = entry.Attrs.Type
	}
	if err != nil || skipped != 0 || len(names) != 3 || names["source 中文2"] != backend.Regular || names["sub"] != backend.Directory {
		t.Errorf("ScanDir: %v, %d, %v", names, skipped, err)
	}
	if entries, _, err := fs.ScanDir(ctx, []byte(dir), 1); err != nil || len(entries) != 2 {
		t.Errorf("limited ScanDir: %d entries, %v", len(entries), err)
	}

	for _, name := range []string{target, source + "2"} {
		if err := fs.Remove(ctx, name); err != nil {
			t.Errorf("Remove: %v", err)
		}
	}
	if err := fs.Rmdir(ctx, sub); err != nil {
		t.Errorf("Rmdir: %v", err)
	}
	if isDir, err := fs.IsDir(ctx, sub); isDir || err != nil {
		t.Errorf("IsDir after Rmdir: %v, %v", isDir, err)
	}
	_, err = fs.Lstat(ctx, target)
	wantCode(t, err, backend.ErrNotFound, errs.PathNotFound)
	_, err = fs.Stat(ctx, "/bad\xff")
	wantCode(t, err, backend.ErrIO, errs.IOError)

	// Both command forms, with stdin, separated streams, and the exit status.
	const command = "cat; printf 'linux stderr' >&2; exit 9"
	result, err := s.Conn().Run(ctx, command, []byte("输入\x00"))
	if err != nil || result.ExitStatus == nil || *result.ExitStatus != 9 || string(result.Stdout) != "输入\x00" ||
		!strings.HasSuffix(string(result.Stderr), "linux stderr") {
		t.Errorf("Run: %+v, %v", result, err)
	}
	process, err := s.Conn().CreateProcess(ctx, command)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(process.Stdin(), "input")
	_ = process.Stdin().Close()
	stdout, outErr := io.ReadAll(process.Stdout())
	stderr, stderrErr := io.ReadAll(process.Stderr())
	status, waitErr := process.Wait()
	if err := errors.Join(outErr, stderrErr, waitErr); err != nil || string(stdout) != "input" ||
		string(stderr) != "linux stderr" || status == nil || *status != 9 {
		t.Errorf("process: stdout %q, stderr %q, status %v, %v", stdout, stderr, status, err)
	}
	if err := process.Close(); err != nil {
		t.Errorf("process Close: %v", err)
	}
	if s.Conn().IsClosed() {
		t.Error("the session must still be open")
	}
}

func TestSessionWithLocalAgent(t *testing.T) {
	dir, posix := localRoot(t)
	cfg := &config.Settings{WSLDistro: "Test", Root: posix}
	s, err := NewOpener(cfg, WithLauncher(localLauncher(t, dir, ""))).Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	info := s.Conn().EnvInfo()
	if s.Root() != posix || info.Transport != "wsl" || info.WSL == nil || info.WSL.User == "" || info.CleanPath == "" ||
		s.Target() != "wsl:"+info.WSL.User+"@"+info.WSL.Distro {
		t.Errorf("root %q, target %q, %+v", s.Root(), s.Target(), info)
	}
	exercise(t, s, posix, runtime.GOOS != "windows")
	if err := s.Close(); err != nil || !s.Conn().IsClosed() {
		t.Errorf("Close: %v", err)
	}
	_, err = s.FS().Stat(t.Context(), posix)
	wantCode(t, err, backend.ErrConnectionLost, errs.ConnectionFailed)
}

func TestTargetNameAndCanceledFile(t *testing.T) {
	dir, posix := localRoot(t)
	cfg := &config.Settings{WSLDistro: "Test", Root: posix, TargetName: "工作机"}
	s, err := NewOpener(cfg, WithLauncher(localLauncher(t, dir, ""))).Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s.Target() != cfg.TargetName {
		t.Errorf("SSH_TARGET_NAME must win: %q", s.Target())
	}

	ctx, cancel := context.WithCancel(t.Context())
	file, err := s.FS().Open(ctx, posix+"/f", backend.OpenOptions{Mode: backend.OpenCreateExclusive})
	if err != nil {
		t.Fatal(err)
	}
	empty := map[string]func() (int, error){
		"Read":   func() (int, error) { return file.Read(nil) },
		"ReadAt": func() (int, error) { return file.ReadAt(nil, 0) },
		"Write":  func() (int, error) { return file.Write(nil) },
	}
	for name, call := range empty {
		if n, err := call(); n != 0 || err != nil {
			t.Errorf("empty %s: %d, %v", name, n, err)
		}
	}
	cancel()
	for name, call := range empty {
		if _, err := call(); !errors.Is(err, context.Canceled) {
			t.Errorf("empty %s after cancel: %v", name, err)
		}
	}
	if err := file.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestRootMustBeDirectory(t *testing.T) {
	dir, posix := localRoot(t)
	cfg := &config.Settings{WSLDistro: "*", Root: posix + "/missing"}
	_, err := NewOpener(cfg, WithLauncher(localLauncher(t, dir, ""))).Open(t.Context())
	wantCode(t, err, backend.ErrNotFound, errs.PathNotFound)
}

// managed returns a Manager over the local agent that counts its processes. The agent blocks the first
// stat of a path ending in "/slow" for a minute.
func managed(t *testing.T) (m *backend.Manager, root string, launches *atomic.Int32) {
	t.Helper()
	dir, posix := localRoot(t)
	flag := filepath.ToSlash(filepath.Join(t.TempDir(), "flag"))
	launch := localLauncher(t, dir, fmt.Sprintf(`
import os, time
_stat = os.stat
def _slow_stat(path, *args, **kwargs):
    if str(path).endswith("/slow"):
        try:
            open(%q, "x").close()
            time.sleep(60)
        except FileExistsError:
            pass
    return _stat(path, *args, **kwargs)
os.stat = _slow_stat
`, flag))
	launches = new(atomic.Int32)
	m = backend.NewManager(NewOpener(&config.Settings{WSLDistro: "*", Root: posix}, WithLauncher(func(argv ...string) (*exec.Cmd, error) {
		launches.Add(1)
		return launch(argv...)
	})))
	t.Cleanup(func() { _ = m.Close() })
	return m, posix, launches
}

func TestCancelBreaksTheAgentAndReconnectsOnce(t *testing.T) {
	m, root, launches := managed(t)
	calls := 0
	err := m.RunIdempotent(t.Context(), func(s backend.Session) error {
		calls++
		if calls == 1 {
			put(t, s.FS(), root+"/slow", "content")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, err := s.FS().Stat(ctx, root+"/slow")
		if calls == 1 {
			if !errors.Is(err, backend.ErrConnectionLost) || !errors.Is(err, context.DeadlineExceeded) || !s.Conn().IsClosed() {
				t.Errorf("a request canceled midway must break the agent: %v", err)
			}
		}
		return err
	})
	if err != nil || calls != 2 || launches.Load() != 2 {
		t.Errorf("got %v after %d calls and %d launches", err, calls, launches.Load())
	}
}

func TestCancelWhileWaitingIsHarmless(t *testing.T) {
	m, root, launches := managed(t)
	err := m.WithSession(t.Context(), func(s backend.Session) error {
		put(t, s.FS(), root+"/slow", "")
		slow, stop := context.WithCancel(t.Context())
		done := make(chan error)
		go func() {
			_, err := s.FS().Stat(slow, root+"/slow")
			done <- err
		}()
		agent := s.FS().(*agent)
		for len(agent.turn) == 0 {
			time.Sleep(time.Millisecond)
		}
		waiting, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := s.FS().Stat(waiting, root)
		if !errors.Is(err, context.DeadlineExceeded) || backend.IsReconnectable(err) || s.Conn().IsClosed() {
			t.Errorf("a queued request must not break the agent: %v", err)
		}
		stop()
		<-done
		return nil
	})
	if err != nil || launches.Load() != 1 {
		t.Errorf("%v, %d launches", err, launches.Load())
	}
}

func killAgent(s backend.Session) {
	child := s.FS().(*agent).child
	child.kill()
	<-child.done
}

func TestKilledAgentReconnects(t *testing.T) {
	m, root, launches := managed(t)
	calls := 0
	err := m.RunIdempotent(t.Context(), func(s backend.Session) error {
		if calls++; calls == 1 {
			killAgent(s)
		}
		_, err := s.FS().Stat(t.Context(), root)
		return err
	})
	if err != nil || calls != 2 || launches.Load() != 2 {
		t.Errorf("got %v after %d calls and %d launches", err, calls, launches.Load())
	}
}

func TestReadFrame(t *testing.T) {
	frame := func(meta, payload string) []byte {
		out := binary.BigEndian.AppendUint32(nil, uint32(len(meta)))
		out = binary.BigEndian.AppendUint32(append(out, meta...), uint32(len(payload)))
		return append(out, payload...)
	}
	meta, payload, err := readFrame(bytes.NewReader(frame("{}", "data")))
	if err != nil || string(meta) != "{}" || string(payload) != "data" {
		t.Errorf("got %q %q %v", meta, payload, err)
	}
	whole := frame("{}", "data")
	for i := range len(whole) {
		_, _, err := readFrame(bytes.NewReader(whole[:i]))
		var broken *frameError
		if !errors.As(err, &broken) || i <= 4 && string(broken.received) != string(whole[:i]) {
			t.Errorf("cut at %d: %v", i, err)
		}
	}
	var broken *frameError
	if _, _, err := readFrame(strings.NewReader("Error: x")); !errors.As(err, &broken) || string(broken.received) != "Erro" {
		t.Errorf("text instead of a frame: %v", err)
	}
	oversized := binary.BigEndian.AppendUint32(frame("{}", "")[:6], maxFrame+1)
	if _, _, err := readFrame(bytes.NewReader(oversized)); err == nil {
		t.Error("an oversized payload must be rejected before it is read")
	}
}

func utf16le(text string) string {
	var out []byte
	for _, unit := range utf16.Encode([]rune("\ufeff" + text)) {
		out = binary.LittleEndian.AppendUint16(out, unit)
	}
	return string(out)
}

func TestLaunchDiagnostics(t *testing.T) {
	for title, tc := range map[string]struct {
		code           int
		stdout, stderr string
		user           string
		want, message  string
	}{
		"unknown distro": {1, "x\r\nError code: Wsl/Service/WSL_E_DISTRO_NOT_FOUND\r\n", "", "", errs.ConfigInvalid, "distribution not found"},
		"no default":     {1, "Wsl/WSL_E_DEFAULT_DISTRO_NOT_FOUND", "", "", errs.ConfigInvalid, "No default WSL"},
		"unknown user":   {1, "", "getpwnam(nobody2) failed", "nobody2", errs.ConfigInvalid, "user not found"},
		"no python":      {127, "", "", "", errs.ConnectionFailed, "python3"},
		"old python":     {126, "", "", "", errs.ConnectionFailed, "3.9"},
		"service down":   {1, "Wsl/Service/0x80040326", "", "", errs.ConnectionFailed, "service"},
		"other":          {1, "", "boom", "", errs.ConnectionFailed, "connection or process failed"},
	} {
		t.Run(title, func(t *testing.T) {
			launch := func(...string) (*exec.Cmd, error) {
				return helper("exit", strconv.Itoa(tc.code), tc.stdout, tc.stderr), nil
			}
			cfg := &config.Settings{WSLDistro: "Test", WSLUser: tc.user, Root: "/"}
			_, err := NewOpener(cfg, WithLauncher(launch)).Open(t.Context())
			wantCode(t, err, nil, tc.want)
			if err != nil && !strings.Contains(err.Error(), tc.message) {
				t.Errorf("got %q, want %q", err, tc.message)
			}
		})
	}
	if got := decodeOutput([]byte(utf16le("错误 x"))); got != "错误 x" {
		t.Errorf("UTF-16: %q", got)
	}
	wantCode(t, classifyExit(1, false, []byte(utf16le("WSL_E_DISTRO_NOT_FOUND")), nil), backend.ErrConfigInvalid, errs.ConfigInvalid)
	wantCode(t, classifyExit(0xFFFFFFFF, false, nil, nil), nil, errs.ConnectionFailed)
}

// TestMixedEncodings covers wsl.exe reporting UTF-16 on stdout after a warning of odd length on stderr.
func TestMixedEncodings(t *testing.T) {
	launch := func(...string) (*exec.Cmd, error) {
		return helper("exit-utf16", "错误: Wsl/Service/WSL_E_DISTRO_NOT_FOUND\r\n", "wsl: warning\n"), nil
	}
	_, err := (&connection{launch: launch}).CreateProcess(t.Context(), "true")
	wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
	_, err = NewOpener(&config.Settings{WSLDistro: "Test", Root: "/"}, WithLauncher(launch)).Open(t.Context())
	wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
}

func TestStartupDiagnosticsAreLimited(t *testing.T) {
	const cause = "WSL_E_DISTRO_NOT_FOUND"
	for _, tc := range []struct {
		filler int
		kept   bool
	}{{diagnosticLimit - len(cause), true}, {diagnosticLimit - len(cause) + 1, false}} {
		c := &connection{launch: func(...string) (*exec.Cmd, error) { return helper("exit", "1", "", ""), nil }}
		child, err := c.spawn("x")
		if err != nil {
			t.Fatal(err)
		}
		half := strings.Repeat("x", tc.filler/2-1) + "\n"
		text := half + strings.Repeat("y", tc.filler-len(half)) + cause
		err = c.awaitMarker(child, bufio.NewReaderSize(strings.NewReader(text), diagnosticLimit), "marker")
		child.terminate()
		if errors.Is(err, backend.ErrConfigInvalid) != tc.kept {
			t.Errorf("%d bytes: %v", len(text), err)
		}
	}
}

func TestHandshakeTimeout(t *testing.T) {
	launch := func(...string) (*exec.Cmd, error) { return helper("hang"), nil }
	cfg := &config.Settings{WSLDistro: "*", Root: "/"}
	started := time.Now()
	_, err := NewOpener(cfg, WithLauncher(launch), WithHandshakeTimeout(300*time.Millisecond)).Open(t.Context())
	wantCode(t, err, backend.ErrTimeout, errs.Timeout)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("gave up after %v", elapsed)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewOpener(cfg, WithLauncher(launch)).Open(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
}

func TestCommandLine(t *testing.T) {
	if got := wslArgs("Ubuntu", "dev", "/bin/sh", "-c", "x"); !slices.Equal(got,
		[]string{"--distribution", "Ubuntu", "--user", "dev", "--cd", "/", "--exec", "/bin/sh", "-c", "x"}) {
		t.Errorf("got %q", got)
	}
	if got := wslArgs("*", "", "id"); !slices.Equal(got, []string{"--cd", "/", "--exec", "id"}) {
		t.Errorf("default distro: %q", got)
	}
	if got := wslEnv([]string{"A=1", "WslEnv=X/u", "WSL_UTF8=0", "B=2"}); !slices.Equal(got, []string{"A=1", "B=2", "WSL_UTF8=1"}) {
		t.Errorf("environment: %q", got)
	}
}

func TestOnlyOnWindows(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("checks other hosts")
	}
	_, err := NewOpener(&config.Settings{WSLDistro: "*", Root: "/"}).Open(t.Context())
	wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
	if !strings.Contains(err.Error(), "only supported when running on Windows") {
		t.Errorf("got %q", err)
	}
}

// TestRealWSL runs the same checks through wsl.exe in the distribution named by GHOSTHAND_TEST_WSL.
func TestRealWSL(t *testing.T) {
	distro := os.Getenv("GHOSTHAND_TEST_WSL")
	if distro == "" || runtime.GOOS != "windows" {
		t.Skip("set GHOSTHAND_TEST_WSL to a WSL2 distribution on Windows")
	}
	m := backend.NewManager(NewOpener(&config.Settings{WSLDistro: distro, Root: "/tmp"}))
	t.Cleanup(func() { _ = m.Close() })
	dir := fmt.Sprintf("/tmp/ghosthand-go-test-%d", time.Now().UnixNano())
	err := m.WithSession(t.Context(), func(s backend.Session) error {
		info := s.Conn().EnvInfo()
		if info.WSL.Distro != distro || s.Target() != "wsl:"+info.WSL.User+"@"+distro || info.WSL.UID < 0 {
			t.Errorf("target %q, %+v", s.Target(), info.WSL)
		}
		if strings.Contains(info.CleanPath, "/mnt/c") {
			t.Error("CleanPath contains Windows directories")
		}
		if err := s.FS().Mkdir(t.Context(), dir); err != nil {
			return err
		}
		exercise(t, s, dir, true)
		result, err := s.Conn().Run(t.Context(), "printf %s \"$PATH\"", nil)
		if err != nil || string(result.Stdout) != info.CleanPath {
			t.Errorf("helper commands must use CleanPath: %v", err)
		}
		return s.FS().Rmdir(t.Context(), dir)
	})
	if err != nil {
		t.Fatal(err)
	}

	// Losing the agent is repaired once for read-only work.
	calls := 0
	err = m.RunIdempotent(t.Context(), func(s backend.Session) error {
		if calls++; calls == 1 {
			killAgent(s)
		}
		_, err := s.FS().Stat(t.Context(), "/tmp")
		return err
	})
	if err != nil || calls != 2 {
		t.Errorf("reconnect: %v after %d calls", err, calls)
	}

	_, err = NewOpener(&config.Settings{WSLDistro: "ghosthand-no-such-distro", Root: "/"}).Open(t.Context())
	wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
	_, err = NewOpener(&config.Settings{WSLDistro: distro, WSLUser: "ghosthand-no-such-user", Root: "/"}).Open(t.Context())
	wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
}
