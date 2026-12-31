package wsl

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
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
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/wsltest"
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
		exitWith(code)
	case "exit-utf16":
		// args: stdout, encoded like wsl.exe does; stderr
		_, _ = io.WriteString(os.Stdout, utf16le(args[0]))
		_, _ = io.WriteString(os.Stderr, args[1])
		os.Exit(1)
	case "hang":
		time.Sleep(time.Minute)
	case "mute":
		_ = os.Stderr.Close() // The reader sees the end, although the process goes on.
		time.Sleep(time.Minute)
	case "noise":
		_, _ = io.WriteString(os.Stderr, strings.Repeat("x", diagnosticLimit+1000))
		time.Sleep(time.Minute)
	case "orphan":
		// args: file that keeps the child running, which holds the output of this process open
		child := helper("await", args[0])
		child.Stdout = os.Stdout
		if child.Start() != nil {
			os.Exit(1)
		}
	case "await":
		for range 2000 {
			if _, err := os.Stat(args[0]); err != nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	case "agent":
		// args: metadata of the first reply; metadata of all others
		runScriptedAgent(args[0], args[1])
	case "linux":
		runLinuxCommand(args)
	}
	os.Exit(0)
}

// exitWith ends this process with any code. Only Windows can report one outside of 0 to 255; elsewhere, a
// signal has the same effect on the parent.
func exitWith(code int) {
	if runtime.GOOS != "windows" && (code < 0 || code > 255) {
		self, _ := os.FindProcess(os.Getpid())
		_ = self.Kill()
		select {}
	}
	os.Exit(code)
}

// runScriptedAgent speaks the protocol of wsl_fs.py with fixed replies.
func runScriptedAgent(hello, reply string) {
	in := bufio.NewReader(os.Stdin)
	line, _ := in.ReadString('\n')
	size, _ := strconv.Atoi(strings.TrimSpace(line))
	_, _ = io.CopyN(io.Discard, in, int64(size))
	for {
		if _, _, err := readFrame(in); err != nil {
			return
		}
		_, _ = os.Stdout.Write(frame(hello, ""))
		hello = reply
	}
}

func frame(meta, payload string) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(len(meta)))
	out = binary.BigEndian.AppendUint32(append(out, meta...), uint32(len(payload)))
	return append(out, payload...)
}

// runLinuxCommand imitates the two command forms the backend runs, for hosts without /bin/sh. The
// command "exit N" copies stdin to stdout and exits with status N, and "hang" ignores stdin.
func runLinuxCommand(args []string) {
	command := args[len(args)-1]
	if args[0] == "/bin/sh" {
		_, _ = fmt.Fprintf(os.Stderr, "wsl: start-up warning\n\n%s\n", args[len(args)-2])
	}
	if command == "hang" {
		time.Sleep(time.Minute)
	}
	_, _ = io.Copy(os.Stdout, os.Stdin)
	_, _ = io.WriteString(os.Stderr, "linux stderr")
	code, _ := strconv.Atoi(command[strings.LastIndexByte(command, ' ')+1:])
	exitWith(code)
}

func helper(mode string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), helperEnv+"="+mode)
	return cmd
}

func findPython(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"python3", "python", "py"} {
		if exec.Command(name, "-c", "import sys; sys.exit(sys.version_info < (3, 8))").Run() == nil {
			return name
		}
	}
	t.Skip("needs Python 3.8 or newer to run wsl_fs.py")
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

// TestChangesAreNotRepeated covers the path of all operations that change something.
func TestChangesAreNotRepeated(t *testing.T) {
	m, root, launches := managed(t)
	calls := 0
	create := func(s backend.Session) error {
		if calls++; calls == 1 {
			killAgent(s)
		}
		return s.FS().Mkdir(t.Context(), root+"/new")
	}
	err := m.WithSession(t.Context(), create)
	wantCode(t, err, backend.ErrConnectionLost, errs.ConnectionFailed)
	if calls != 1 || launches.Load() != 1 {
		t.Errorf("%d calls and %d launches, want no second attempt", calls, launches.Load())
	}
	if err := m.WithSession(t.Context(), create); err != nil || calls != 2 || launches.Load() != 2 {
		t.Errorf("next operation: %v after %d calls and %d launches", err, calls, launches.Load())
	}
}

func TestReadFrame(t *testing.T) {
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
		"old python":     {126, "", "", "", errs.ConnectionFailed, "3.8"},
		"service down":   {1, "Wsl/Service/0x80040326", "", "", errs.ConnectionFailed, "service"},
		"no component":   {1, "Wsl/WSL_E_WSL_OPTIONAL_COMPONENT_REQUIRED", "", "", errs.ConnectionFailed, "optional component"},
		"no hypervisor":  {1, "Wsl/HCS_E_HYPERV_NOT_INSTALLED", "", "", errs.ConnectionFailed, "optional component"},
		"default user":   {1, "", "getpwnam(nobody2) failed", "", errs.ConnectionFailed, "connection or process failed"},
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

func TestFindWSL(t *testing.T) {
	missing := errors.New("missing")
	regular, err := os.Stat(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	folder, err := os.Stat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sysnative := func(root string) string { return filepath.Join(root, "Sysnative", "wsl.exe") }
	for title, tc := range map[string]struct {
		inPath     bool
		info       os.FileInfo // nil if the alias does not exist.
		systemRoot string
		want       string // Empty if nothing is found.
	}{
		"in PATH":         {true, regular, `X:\Win`, "found.exe"},
		"32-bit process":  {false, regular, `X:\Win`, sysnative(`X:\Win`)},
		"no SystemRoot":   {false, regular, "", sysnative(`C:\Windows`)},
		"not a file":      {false, folder, `X:\Win`, ""},
		"WSL not present": {false, nil, `X:\Win`, ""},
	} {
		lookPath := func(name string) (string, error) {
			if name != "wsl.exe" || !tc.inPath {
				return "", missing
			}
			return "found.exe", nil
		}
		stat := func(name string) (os.FileInfo, error) {
			if tc.info == nil || tc.want != "" && name != tc.want {
				return nil, missing
			}
			return tc.info, nil
		}
		got, err := findWSLWith(lookPath, stat, tc.systemRoot)
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %q, %v", title, got, err)
		}
		if err != nil {
			wantCode(t, err, nil, errs.ConnectionFailed)
		}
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

// TestGoldenCommandLines compares the complete command lines and the environment with the Python baseline.
func TestGoldenCommandLines(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "golden", "remote_commands.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases struct {
			Args []struct {
				Distro, User  string
				Command, Args []string
			} `json:"wsl_args"`
			Env []struct{ Environ, Expected map[string]string } `json:"wsl_env"`
			// Kind is the function of the baseline.
			Launch []struct {
				Kind, Distro, User, Command, Sentinel string
				CleanPath                             string `json:"clean_path"`
				Args                                  []string
			} `json:"wsl_launch"`
		}
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	cases := golden.Cases
	if len(cases.Args) < 4 || len(cases.Env) < 3 || len(cases.Launch) < 6 {
		t.Fatal("golden cases are missing")
	}
	for _, tc := range cases.Args {
		if got := append([]string{"wsl.exe"}, wslArgs(tc.Distro, tc.User, tc.Command...)...); !slices.Equal(got, tc.Args) {
			t.Errorf("arguments:\n got %q\nwant %q", got, tc.Args)
		}
	}
	for _, tc := range cases.Env {
		var environ []string
		for name, value := range tc.Environ {
			environ = append(environ, name+"="+value)
		}
		got := map[string]string{}
		for _, entry := range wslEnv(environ) {
			name, value, _ := strings.Cut(entry, "=")
			got[name] = value
		}
		if !maps.Equal(got, tc.Expected) {
			t.Errorf("environment: got %v, want %v", got, tc.Expected)
		}
	}
	marker := regexp.MustCompile(`^GH-WSL-START-[0-9A-Za-z]{26,}$`)
	for _, tc := range cases.Launch {
		cfg := &config.Settings{WSLDistro: tc.Distro, WSLUser: tc.User, Root: "/home/dev/app"}
		var got []string
		launch := func(argv ...string) (*exec.Cmd, error) {
			cmd, err := wslLauncher("wsl.exe", cfg)(argv...)
			if err != nil {
				return nil, err
			}
			got = cmd.Args
			return nil, errors.New("not started")
		}
		conn := &connection{launch: launch, env: backend.EnvInfo{CleanPath: tc.CleanPath}}
		switch tc.Kind {
		case "create_process":
			_, err = conn.CreateProcess(t.Context(), tc.Command)
			if i := len(got) - 2; i < 0 || !marker.MatchString(got[i]) {
				t.Errorf("no random marker in %q", got)
			} else {
				got[i] = tc.Sentinel
			}
		case "run":
			_, err = conn.Run(t.Context(), tc.Command, nil)
		case "open_session":
			_, err = NewOpener(cfg, WithLauncher(launch)).Open(t.Context())
			tc.Args[len(tc.Args)-1] = embedassets.MustScript("wsl_fs_bootstrap.sh") // Changed since the baseline.
		default:
			t.Fatalf("unknown kind %q", tc.Kind)
		}
		wantCode(t, err, nil, errs.ConnectionFailed)
		if !slices.Equal(got, tc.Args) {
			t.Errorf("%s:\n got %q\nwant %q", tc.Kind, got, tc.Args)
		}
	}
}

// TestOnlyHelpersUseTheCleanPath checks that a user command keeps the PATH that WSL gives it.
func TestOnlyHelpersUseTheCleanPath(t *testing.T) {
	t.Setenv("PATH", "original"+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("WSLENV", "PATH/l")
	var cmd *exec.Cmd
	c := &connection{env: backend.EnvInfo{CleanPath: "/clean"}, launch: func(argv ...string) (*exec.Cmd, error) {
		cmd = helper("linux", argv...)
		return cmd, nil
	}}
	check := func(name string, want bool) {
		t.Helper()
		if slices.Contains(cmd.Args, "PATH=/clean") != want {
			t.Errorf("%s: arguments %q", name, cmd.Args)
		}
		if !slices.Contains(cmd.Env, "PATH="+os.Getenv("PATH")) || slices.Contains(cmd.Env, "WSLENV=PATH/l") {
			t.Errorf("%s: the environment of wsl.exe is wrong", name)
		}
	}
	if _, err := c.Run(t.Context(), "exit 0", nil); err != nil {
		t.Fatal(err)
	}
	check("Run", true)
	p, err := c.CreateProcess(t.Context(), "hang")
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Close()
	check("CreateProcess", false)
}

// linuxConnection runs all commands in runLinuxCommand, on every host.
func linuxConnection() *connection {
	return &connection{launch: func(argv ...string) (*exec.Cmd, error) { return helper("linux", argv...), nil }}
}

func helperConnection(mode string, args ...string) *connection {
	return &connection{launch: func(...string) (*exec.Cmd, error) { return helper(mode, args...), nil }}
}

func TestProcessExitStatus(t *testing.T) {
	start := func(command string) backend.Process {
		t.Helper()
		p, err := linuxConnection().CreateProcess(t.Context(), command)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}

	p := start("hang")
	waited := make(chan error, 1)
	go func() {
		status, err := p.Wait()
		if status != nil {
			err = fmt.Errorf("concurrent Wait: status %d, %v", *status, err)
		}
		waited <- err
	}()
	_ = p.Close()
	if status, err := p.Wait(); status != nil || err != nil {
		t.Errorf("killed by Close: status %v, %v, want an unknown status", status, err)
	}
	if err := <-waited; err != nil {
		t.Error(err)
	}
	if code := p.(*process).child.cmd.ProcessState.ExitCode(); runtime.GOOS == "windows" && code != 1 {
		t.Errorf("exit code %d, so this test does not cover TerminateProcess", code)
	}

	p = start("exit 7")
	_ = p.Stdin().Close()
	<-p.(*process).child.done
	_ = p.Close()
	if status, err := p.Wait(); err != nil || status == nil || *status != 7 {
		t.Errorf("ended before Close: status %v, %v, want 7", status, err)
	}

	for _, code := range []string{"256", "-1"} {
		p := start("exit " + code)
		_ = p.Stdin().Close()
		status, err := p.Wait()
		wantCode(t, err, nil, errs.ConnectionFailed)
		if status != nil {
			t.Errorf("exit code %s: status %d", code, *status)
		}
		result, err := linuxConnection().Run(t.Context(), "exit "+code, nil)
		wantCode(t, err, nil, errs.ConnectionFailed)
		if result.ExitStatus != nil || err != nil && !strings.Contains(err.Error(), "WSL runtime failed to start") {
			t.Errorf("Run, exit code %s: %+v, %v", code, result, err)
		}
	}
}

// TestCloseDuringWrite covers a command that does not read its input, so that a write to it is blocked.
func TestCloseDuringWrite(t *testing.T) {
	p, err := linuxConnection().CreateProcess(t.Context(), "hang")
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	go func() {
		_, err := p.Stdin().Write(make([]byte, 16<<20))
		written <- err
	}()
	time.Sleep(200 * time.Millisecond) // Until the pipe is full.
	closed := make(chan error, 1)
	go func() { closed <- p.Close() }()
	for name, done := range map[string]chan error{"Write": written, "Close": closed} {
		select {
		case err := <-done:
			if (err != nil) != (name == "Write") {
				t.Errorf("%s: %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s is blocked", name)
		}
	}
}

func TestRunEndsWithItsContext(t *testing.T) {
	input := make([]byte, 4<<20) // More than a pipe holds, so that writing it is interrupted as well.
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		if want == context.Canceled {
			ctx, cancel = context.WithCancel(t.Context())
			time.AfterFunc(300*time.Millisecond, cancel)
		}
		started := time.Now()
		result, err := linuxConnection().Run(ctx, "hang", input)
		if err != want || result.ExitStatus != nil {
			t.Errorf("got %+v, %v, want %v", result, err, want)
		}
		if elapsed := time.Since(started); elapsed > killGrace {
			t.Errorf("returned after %v", elapsed)
		}
		cancel()
	}
}

// TestRunReportsIncompleteOutput covers a child of wsl.exe that keeps the output open.
func TestRunReportsIncompleteOutput(t *testing.T) {
	running := filepath.Join(t.TempDir(), "running") // Its removal at the end of the test ends the child.
	if err := os.WriteFile(running, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := helperConnection("orphan", running).Run(t.Context(), "", nil)
	wantCode(t, err, nil, errs.ConnectionFailed)
	if err == nil || !strings.Contains(err.Error(), exec.ErrWaitDelay.Error()) || result.ExitStatus != nil {
		t.Errorf("got %+v, %v", result, err)
	}
}

// noStartGoroutines fails if anything of CreateProcess is still running.
func noStartGoroutines(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		if !bytes.Contains(stacks, []byte("wsl.(*connection).")) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines are left:\n%s", stacks)
		}
	}
}

func TestStartFailuresAreBounded(t *testing.T) {
	for title, tc := range map[string]struct {
		mode    string
		message string
		limit   time.Duration
	}{
		"oversized line": {"noise", "oversized pre-startup diagnostic line", 2 * time.Second},
		"hung wsl.exe":   {"mute", "WSL connection or process failed", 4 * time.Second},
	} {
		t.Run(title, func(t *testing.T) {
			c := helperConnection(tc.mode)
			started := time.Now()
			_, err := c.CreateProcess(t.Context(), "true")
			elapsed := time.Since(started)
			wantCode(t, err, nil, errs.ConnectionFailed)
			if err != nil && !strings.Contains(err.Error(), tc.message) || elapsed > tc.limit {
				t.Errorf("got %v after %v", err, elapsed)
			}
			noStartGoroutines(t)
		})
	}
	// The process hangs before the marker, with stderr open or closed.
	for _, mode := range []string{"hang", "mute"} {
		t.Run("canceled/"+mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			started := time.Now()
			_, err := helperConnection(mode).CreateProcess(ctx, "true")
			if elapsed := time.Since(started); err != context.DeadlineExceeded || elapsed > 2*time.Second {
				t.Errorf("got %v after %v", err, elapsed)
			}
			noStartGoroutines(t)
		})
	}
}

func scripted(cfg *config.Settings, hello, reply string) *Opener {
	return NewOpener(cfg, WithLauncher(func(...string) (*exec.Cmd, error) { return helper("agent", hello, reply), nil }))
}

func TestIncompleteHello(t *testing.T) {
	const root = `"root":"/srv","root_isdir":true`
	for title, tc := range map[string]struct {
		cfg   config.Settings
		hello string
		want  backend.WSLInfo
		path  string
	}{
		"no uid":         {config.Settings{WSLDistro: "*"}, `{` + root + `,"distro":"D","user":"u","clean_path":"/bin"}`, backend.WSLInfo{Distro: "D", User: "u", UID: -1}, "/bin"},
		"null uid":       {config.Settings{WSLDistro: "*"}, `{` + root + `,"distro":"D","user":"u","uid":null}`, backend.WSLInfo{Distro: "D", User: "u", UID: -1}, defaultCleanPath},
		"root":           {config.Settings{WSLDistro: "*"}, `{` + root + `,"distro":"D","user":"root","uid":0}`, backend.WSLInfo{Distro: "D", User: "root"}, defaultCleanPath},
		"default names":  {config.Settings{WSLDistro: "*"}, `{` + root + `,"distro":"","user":"","uid":5}`, backend.WSLInfo{Distro: "default", User: "unknown", UID: 5}, defaultCleanPath},
		"explicit names": {config.Settings{WSLDistro: "X", WSLUser: "me"}, `{` + root + `,"uid":5}`, backend.WSLInfo{Distro: "X", User: "me", UID: 5}, defaultCleanPath},
	} {
		s, err := scripted(&tc.cfg, tc.hello, "{}").Open(t.Context())
		if err != nil {
			t.Errorf("%s: %v", title, err)
			continue
		}
		info := s.Conn().EnvInfo()
		if *info.WSL != tc.want || info.CleanPath != tc.path || s.Target() != "wsl:"+tc.want.User+"@"+tc.want.Distro {
			t.Errorf("%s: %q, %+v, CleanPath %q", title, s.Target(), *info.WSL, info.CleanPath)
		}
		_ = s.Close()
	}
}

func TestRepliesMustBeObjects(t *testing.T) {
	const hello = `{"root":"/srv","root_isdir":true,"uid":1}`
	for _, reply := range []string{"null", "[]", " null ", "1", `"x"`, "", "{", "{}x"} {
		s, err := scripted(&config.Settings{WSLDistro: "*"}, hello, reply).Open(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.FS().Stat(t.Context(), "/srv")
		wantCode(t, err, backend.ErrConnectionLost, errs.ConnectionFailed)
		if !s.Conn().IsClosed() {
			t.Errorf("reply %q: the pipe must not be used anymore", reply)
		}
		_ = s.Close()

		_, err = scripted(&config.Settings{WSLDistro: "*"}, reply, "{}").Open(t.Context())
		wantCode(t, err, nil, errs.ConnectionFailed)
	}
	var broken *frameError
	s, err := scripted(&config.Settings{WSLDistro: "*"}, hello, "null").Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.FS().(*agent).exchange(map[string]any{"op": "x"}, nil, nil); !errors.As(err, &broken) || string(broken.received) != "null" {
		t.Errorf("got %v, want a frameError", err)
	}
}

// TestRealWSL runs the same checks through wsl.exe in the distribution named by GHOSTHAND_TEST_WSL.
func TestRealWSL(t *testing.T) {
	distro := wsltest.Distro(t)
	dir := wsltest.Dir(t, distro)
	m := backend.NewManager(NewOpener(&config.Settings{WSLDistro: distro, Root: "/tmp"}))
	t.Cleanup(func() { _ = m.Close() })
	err := m.WithSession(t.Context(), func(s backend.Session) error {
		info := s.Conn().EnvInfo()
		if info.WSL.Distro != distro || s.Target() != "wsl:"+info.WSL.User+"@"+distro || info.WSL.UID < 0 {
			t.Errorf("target %q, %+v", s.Target(), info.WSL)
		}
		if strings.Contains(info.CleanPath, "/mnt/c") {
			t.Error("CleanPath contains Windows directories")
		}
		exercise(t, s, dir, true)
		result, err := s.Conn().Run(t.Context(), "printf %s \"$PATH\"", nil)
		if err != nil || string(result.Stdout) != info.CleanPath {
			t.Errorf("helper commands must use CleanPath: %v", err)
		}
		return nil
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
