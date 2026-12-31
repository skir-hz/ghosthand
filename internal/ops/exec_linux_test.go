package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// localSession runs the real launch and cleanup commands on this machine, like a remote login shell.
type localSession struct {
	backend.Session
	backend.Connection
	backend.FileSystem
	root string
	path string // PATH of the login shell; it selects the launcher.
}

func (s *localSession) Conn() backend.Connection { return s }
func (s *localSession) FS() backend.FileSystem   { return s }
func (s *localSession) Root() string             { return s.root }
func (s *localSession) Close() error             { return nil }
func (s *localSession) IsClosed() bool           { return false }
func (s *localSession) EnvInfo() backend.EnvInfo { return backend.EnvInfo{Transport: "ssh"} }

func (s *localSession) Realpath(_ context.Context, p string) (string, error) {
	return filepath.EvalSymlinks(p)
}

func (s *localSession) IsDir(_ context.Context, p string) (bool, error) {
	info, err := os.Stat(p)
	return err == nil && info.IsDir(), nil
}

func (s *localSession) shell(command string) *exec.Cmd {
	cmd := exec.Command("/bin/sh", "-c", command)
	cmd.Env = append(os.Environ(), "PATH="+s.path)
	// sshd does this too. Without it, setsid needs no child, and the parent of a command would be this test.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return cmd
}

func (s *localSession) Run(ctx context.Context, command string, _ []byte) (backend.CompletedProcess, error) {
	cmd := s.shell(command)
	stop := context.AfterFunc(ctx, func() { _ = cmd.Process.Kill() })
	defer stop()
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return backend.CompletedProcess{}, err
	}
	code := cmd.ProcessState.ExitCode()
	return backend.CompletedProcess{ExitStatus: &code}, ctx.Err()
}

type localProcess struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	stdout, stderr *os.File
	wait           func() error
}

func (s *localSession) CreateProcess(_ context.Context, command string) (backend.Process, error) {
	p := &localProcess{cmd: s.shell(command)}
	var stdout, stderr *os.File
	var err error
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	if p.stdout, stdout, err = os.Pipe(); err != nil {
		return nil, err
	}
	if p.stderr, stderr, err = os.Pipe(); err != nil {
		return nil, err
	}
	p.cmd.Stdout, p.cmd.Stderr = stdout, stderr
	err = p.cmd.Start()
	_, _ = stdout.Close(), stderr.Close()
	if err != nil {
		_, _, _ = p.stdin.Close(), p.stdout.Close(), p.stderr.Close()
		return nil, err
	}
	p.wait = sync.OnceValue(p.cmd.Wait)
	return p, nil
}

func (p *localProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *localProcess) Stdout() io.Reader     { return p.stdout }
func (p *localProcess) Stderr() io.Reader     { return p.stderr }

func (p *localProcess) Wait() (*int, error) {
	_ = p.wait()
	code := p.cmd.ProcessState.ExitCode()
	if ws, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		code = 128 + int(ws.Signal()) // As the SSH backend reports it.
	}
	return &code, nil
}

// Close only lets go of the launcher, as closing an SSH channel does. It must not hide a failed cleanup.
func (p *localProcess) Close() error {
	_, _, _ = p.stdin.Close(), p.stdout.Close(), p.stderr.Close()
	go func() { _ = p.wait() }()
	return nil
}

// liveMembers lists the processes of a group that have not ended.
func liveMembers(t *testing.T, group int) (live []string) {
	t.Helper()
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil || len(stats) == 0 {
		t.Fatalf("cannot list processes: %v", err)
	}
	for _, name := range stats {
		data, err := os.ReadFile(name)
		if err != nil {
			continue // Ended meanwhile.
		}
		fields := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
		if fields[2] == strconv.Itoa(group) && fields[0] != "Z" && fields[0] != "X" {
			live = append(live, string(data))
		}
	}
	return live
}

// launchers returns a PATH for each way the launch command can create a process group.
func launchers(t *testing.T) map[string]string {
	t.Helper()
	setsid, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid is not installed")
	}
	tools := func(names ...string) string {
		dir := t.TempDir()
		for _, name := range names {
			target, err := exec.LookPath(name)
			if err != nil {
				t.Skipf("%s is not installed", name)
			}
			if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	plain := tools("sleep", "cat", "head")
	script := "#!/bin/sh\n[ \"$1\" = --wait ] && exit 1\nexec " + setsid + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(plain, "setsid"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"setsid --wait": tools("sleep", "cat", "head", "setsid"),
		"python3":       tools("sleep", "cat", "head", "python3"),
		"plain setsid":  plain,
	}
}

func localExecutor(t *testing.T, searchPath string) *Executor {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := &localSession{root: root, path: searchPath}
	settings := &config.Settings{Root: root, OutputLimit: 12_000, MaxConcurrentExec: 4}
	return NewExecutor(settings, backend.NewManager(localOpener{session}))
}

type localOpener struct{ session *localSession }

func (o localOpener) Open(context.Context) (backend.Session, error) { return o.session, nil }

func TestLinuxExecRoundTrip(t *testing.T) {
	for name, searchPath := range launchers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := localExecutor(t, searchPath)
			got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: `echo "it's 中文"; pwd >&2; exit 3`, Timeout: 20})
			if err != nil || got.ExitCode == nil || *got.ExitCode != 3 || got.Stdout != "it's 中文\n" || got.Stderr != got.CWD+"\n" {
				t.Errorf("%v, %+v", err, got)
			}
			input := strings.Repeat("start\n中文\n", 40_000)
			limit := 200_000
			got, err = e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "cat; echo end >&2", Timeout: 20, Stdin: &input, MaxOutputChars: &limit, MergeStderr: true})
			if err != nil || !strings.HasPrefix(got.Stdout, "start\n中文\nstart\n") || !strings.HasSuffix(got.Stdout, "中文\nend\n") || got.Stderr != "" {
				t.Errorf("%v, stdout ends with %q, stderr %q", err, got.Stdout[max(0, len(got.Stdout)-30):], got.Stderr)
			}
			const text = "\n  a\\\n\tb \\n $x 'q' \"\r\n\n中 "
			got, err = e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "\ncat <<'EOF'\n" + text + "\nEOF\ncat\n\n", Timeout: 20, Stdin: new("in\\put")})
			if err != nil || got.Stdout != text+"\nin\\put" || got.Stderr != "" {
				t.Errorf("the command must arrive unchanged: %v, %+v", err, got)
			}
			got, err = e.Exec(t.Context(), ExecRequest{CWD: ".", Command: "head -n 1", Timeout: 20, Stdin: &input})
			if err != nil || *got.ExitCode != 0 || got.Stdout != "start\n" {
				t.Errorf("a command that ignores most of its input must succeed: %v, %+v", err, got)
			}
		})
	}
}

// TestLinuxExecHidesTheCommand checks that a "pkill -f" with a word of the command or with the path of the
// project cannot match the launcher.
func TestLinuxExecHidesTheCommand(t *testing.T) {
	for name, searchPath := range launchers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := localExecutor(t, searchPath)
			const command = `# needle-in-the-command
cat /proc/[0-9]*/cmdline 2>/dev/null
echo "[${GHOSTHAND_COMMAND-unset}] $#"
`
			limit := 1_000_000
			for _, req := range []ExecRequest{{}, {Stdin: new(string)}, {MergeStderr: true}} {
				req.CWD, req.Command, req.Timeout, req.MaxOutputChars = ".", command, 20, &limit
				got, err := e.Exec(t.Context(), req)
				if err != nil || !strings.HasSuffix(got.Stdout, "[unset] 0\n") || !strings.Contains(got.Stdout, "/bin/sh") {
					t.Fatalf("%v, %+v", err, got)
				}
				if strings.Contains(got.Stdout, "needle-in-the-command") {
					t.Error("the command is visible in the process list")
				}
				if strings.Contains(got.Stdout, got.CWD) {
					t.Error("the working directory is visible in the process list")
				}
			}
		})
	}
}

// TestLinuxExecOutlivesItsLauncher kills the launcher of a command that no longer holds the output streams.
func TestLinuxExecOutlivesItsLauncher(t *testing.T) {
	for name, searchPath := range launchers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := localExecutor(t, searchPath)
			run := func(command string) *ExecResult {
				t.Helper()
				got, err := e.Exec(t.Context(), ExecRequest{CWD: ".", Command: command, Timeout: 20})
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			got := run(`echo begun; exec >/dev/null 2>&1; kill $PPID; i=0; while [ ! -e stop ] && [ $i -lt 200 ]; do sleep 0.05; i=$((i+1)); done; echo > done`)
			if got.ExitCode != nil || got.ProcessState != ProcessStillRunning || got.TimedOut || got.Stdout != "begun\n" {
				t.Errorf("the command is still running: %+v", got)
			}
			got = run(`: > stop; for i in 1 2 3 4 5 6 7 8 9 10; do [ -e done ] && exit; sleep 0.2; done; exit 1`)
			if got.ExitCode == nil || *got.ExitCode != 0 {
				t.Errorf("the command did not go on: %+v", got)
			}
			// A command may use the same exit code, even if it leaves a background process in its group.
			got = run(`sleep 1 >/dev/null 2>&1 & exit 143`)
			if got.ExitCode == nil || *got.ExitCode != 143 || got.ProcessState != ProcessExited {
				t.Errorf("the command has ended: %+v", got)
			}
		})
	}
}

func TestLinuxLeaderScript(t *testing.T) {
	probe := func(pid int) int {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", leaderScript, "sh", strconv.Itoa(pid))
		_ = cmd.Run()
		return cmd.ProcessState.ExitCode()
	}
	for _, name := range []string{"plain", "a) Z\nb", "a\nb) S 1 "} {
		program := filepath.Join(t.TempDir(), name)
		// Not a tool such as sleep: some systems have one program for all of them, which goes by its name.
		if err := os.Symlink("/bin/sh", program); err != nil {
			t.Fatal(err)
		}
		for _, leader := range []bool{true, false} {
			cmd := exec.Command(program, "-c", "read line")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: leader}
			if _, err := cmd.StdinPipe(); err != nil { // Keeps it waiting; Wait closes the pipe.
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			want := 0 // Not a leader: the ID now belongs to another process.
			if leader {
				want = 1
			}
			running := probe(cmd.Process.Pid)
			_ = cmd.Process.Kill()
			// Not reaped yet, so it becomes a zombie.
			zombie := -1
			for deadline := time.Now().Add(5 * time.Second); zombie != 0 && time.Now().Before(deadline); {
				zombie = probe(cmd.Process.Pid)
			}
			_ = cmd.Wait()
			if gone := probe(cmd.Process.Pid); running != want || zombie != 0 || gone != 0 {
				t.Errorf("%q, leader %v: running %d, want %d; zombie %d, gone %d", name, leader, running, want, zombie, gone)
			}
		}
	}
}

// TestLinuxExecNeedsTheWholeCommand cuts the connection at every point while the command is being sent.
func TestLinuxExecNeedsTheWholeCommand(t *testing.T) {
	for name, searchPath := range launchers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			input := launchInput("echo > a\necho > b")
			for end := range len(input) {
				cmd := (&localSession{path: searchPath}).shell(BuildExecCommand(root, ExecCommandOptions{}))
				cmd.Stdin = strings.NewReader(input[:end])
				_ = cmd.Run()
				if files, err := os.ReadDir(root); cmd.ProcessState.ExitCode() != 125 || err != nil || len(files) != 0 {
					t.Errorf("after %q: %v, %v, %v", input[:end], cmd.ProcessState, files, err)
				}
			}
		})
	}
}

// TestLinuxExecEndsTheProcessGroup starts a background process in a nested shell and one that ignores
// SIGTERM, and checks that neither a timeout nor a canceled request leaves any of them behind.
func TestLinuxExecEndsTheProcessGroup(t *testing.T) {
	const command = `echo $$ > group
/bin/sh -c 'sleep 300 & echo $! > grandchild; wait' &
/bin/sh -c 'trap "" TERM; echo $$ > stubborn; while :; do sleep 1; done' &
while [ ! -s grandchild ] || [ ! -s stubborn ]; do sleep 0.05; done
echo ready
wait`
	for name, searchPath := range launchers(t) {
		for _, mode := range []string{"timeout", "cancel"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				e := localExecutor(t, searchPath)
				readPID := func(name string) int {
					data, _ := os.ReadFile(filepath.Join(e.settings.Root, name))
					pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
					return pid
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				req := ExecRequest{CWD: ".", Command: command, Timeout: 3}
				before := make(chan int, 1)
				go func() {
					for ctx.Err() == nil && (readPID("stubborn") == 0 || readPID("grandchild") == 0) {
						time.Sleep(10 * time.Millisecond)
					}
					before <- len(liveMembers(t, readPID("group")))
					if mode == "cancel" {
						cancel()
					}
				}()
				if mode == "cancel" {
					req.Timeout = 20
				}
				got, err := e.Exec(ctx, req)
				group := readPID("group")
				if group <= 1 || readPID("grandchild") == 0 || readPID("stubborn") == 0 {
					t.Fatalf("the command did not start its processes: %v, %+v", err, got)
				}
				if live := liveMembers(t, group); len(live) != 0 {
					_ = syscall.Kill(-group, syscall.SIGKILL)
					t.Errorf("%d processes are left: %q", len(live), live)
				}
				for _, member := range []string{"grandchild", "stubborn"} {
					pid := readPID(member)
					deadline := time.Now().Add(2 * time.Second) // init may still have to reap it.
					for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
					}
					if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
						t.Errorf("%s %d still exists: %v", member, pid, err)
					}
				}
				if n := <-before; n < 4 {
					t.Errorf("only %d processes were running before", n)
				}
				if mode == "cancel" {
					if got != nil || !errors.Is(err, context.Canceled) {
						t.Errorf("got %v, %+v", err, got)
					}
				} else if err != nil || !got.TimedOut || got.ProcessState != ProcessTerminated || got.ErrorCode != errs.Timeout ||
					got.ExitCode != nil || got.Stdout != "ready\n" || got.Stderr != "" {
					t.Errorf("got %v, %+v", err, got)
				}
				// A canceled request reports no state, so ask again for the same group.
				if state := cancelGroup(t.Context(), &localSession{path: searchPath}, group, ""); state != ProcessTerminated {
					t.Errorf("state %s", state)
				}
			})
		}
	}
}
