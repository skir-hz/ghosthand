package ipc

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/version"
)

const holdLockEnv = "GHOSTHAND_TEST_HOLD_LOCK"

func TestMain(m *testing.M) {
	if path := os.Getenv(holdLockEnv); path != "" { // Child of TestLockIsReleasedByProcessDeath.
		if _, err := TryLock(path); err != nil {
			os.Exit(1)
		}
		_, _ = os.Stdout.WriteString("locked\n")
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func isolate(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	t.Setenv(StateDirEnv, dir)
	return dir
}

func wantCode(t *testing.T, err error, code string) *errs.Error {
	t.Helper()
	got, ok := errs.As(err)
	if !ok || got.ErrorCode != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
	return got
}

func running(t *testing.T) bool {
	t.Helper()
	held, err := DaemonRunning()
	if err != nil {
		t.Fatal(err)
	}
	return held
}

func TestLockContention(t *testing.T) {
	path := filepath.Join(isolate(t), LockFile)
	if running(t) {
		t.Fatal("running without a lock file")
	}
	lock, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TryLock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock: %v, want ErrLocked", err)
	}
	if !running(t) {
		t.Fatal("held lock is not reported as running")
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if running(t) {
		t.Fatal("released lock is reported as running")
	}
	if lock, err = TryLock(path); err != nil {
		t.Fatalf("relock: %v", err)
	}
	_ = lock.Release()
}

func TestLockIsReleasedByProcessDeath(t *testing.T) {
	path := filepath.Join(isolate(t), LockFile)
	child := exec.Command(os.Args[0])
	child.Env = append(os.Environ(), holdLockEnv+"="+path)
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("child: %q, %v", line, err)
	}
	if !running(t) {
		t.Error("lock of another process is not detected")
	}
	_ = child.Process.Kill()
	_ = child.Wait()
	for deadline := time.Now().Add(5 * time.Second); running(t); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("lock survived its process")
		}
	}
}

func TestStateFile(t *testing.T) {
	dir := isolate(t)
	if ReadState() != nil {
		t.Fatal("state without a file")
	}
	commit := "abc"
	want := State{PID: 7, Port: 4000, Token: "t", StartedAt: 1.5, Version: "1", GitCommit: &commit, Protocol: 1, BuildFingerprint: "f"}
	if err := WriteState(want); err != nil {
		t.Fatal(err)
	}
	if got := ReadState(); got == nil || !reflect.DeepEqual(*got, want) {
		t.Fatalf("state = %+v, want %+v", got, want)
	}

	// Readers must see either the old or the new file, never a partial or missing one.
	done := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if data, err := os.ReadFile(filepath.Join(dir, StateFile)); err == nil && !json.Valid(data) {
					t.Errorf("torn state file: %q", data)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
	for port := 4001; port < 4051; port++ {
		want.Port = port
		if err := WriteState(want); err != nil {
			t.Errorf("replace: %v", err)
		}
	}
	close(done)
	readers.Wait()

	if err := RemoveState("other"); err != nil || ReadState() == nil {
		t.Fatalf("foreign token removed the state (err=%v)", err)
	}
	if err := RemoveState("t"); err != nil || ReadState() != nil {
		t.Fatalf("own token kept the state (err=%v)", err)
	}
	if err := RemoveState(""); err != nil {
		t.Fatalf("removing a missing file: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("leftover files: %v, %v", entries, err)
	}
}

func TestReadStateIsLenient(t *testing.T) {
	dir := isolate(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, content string
		ok            bool
	}{
		{"python", `{"pid": 1, "port": 5000, "token": "x", "started_at": 1.25, "version": "0.9.2", "git_commit": null}`, true},
		{"mistyped optional fields", `{"port": 5000, "token": "x", "pid": "one", "version": 3, "extra": []}`, true},
		{"no token", `{"port": 5000}`, false},
		{"empty token", `{"port": 5000, "token": ""}`, false},
		{"bad port", `{"port": 70000, "token": "x"}`, false},
		{"text port", `{"port": "5000", "token": "x"}`, false},
		{"torn", `{"port": 5000, "tok`, false},
		{"not an object", `[]`, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, StateFile), []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		state := ReadState()
		if (state != nil) != tc.ok {
			t.Errorf("%s: state = %+v, want ok=%v", tc.name, state, tc.ok)
		}
		if state != nil && state.IsOtherBuild() {
			t.Errorf("%s: a daemon without a fingerprint must not count as another build", tc.name)
		}
	}
}

// serve publishes a daemon that hands each request line to handle.
func serve(t *testing.T, state State, handle func(conn net.Conn, line []byte)) {
	t.Helper()
	path, err := LockPath()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	state.Port, state.Token = listener.Addr().(*net.TCPAddr).Port, "secret"
	if err := WriteState(state); err != nil {
		t.Fatal(err)
	}
	var handlers sync.WaitGroup
	handlers.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			handlers.Go(func() {
				defer func() { _ = conn.Close() }()
				if line, err := bufio.NewReader(conn).ReadBytes('\n'); err == nil {
					handle(conn, line)
				}
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		handlers.Wait()
		_ = lock.Release()
	})
}

func replyWith(text string) func(net.Conn, []byte) {
	return func(conn net.Conn, _ []byte) { _, _ = conn.Write([]byte(text)) }
}

func TestExchangeLargeFramesAndEvents(t *testing.T) {
	isolate(t)
	large := strings.Repeat("大<&>", 200_000) // Far above bufio.Scanner's 64 KiB default.
	serve(t, State{Version: version.Version}, func(conn net.Conn, line []byte) {
		var request map[string]any
		if err := json.Unmarshal(line, &request); err != nil {
			t.Error(err)
		}
		want := map[string]any{
			"action": "write", "params": map[string]any{"content": large}, "project_dir": "/p",
			"events": true, "protocol": 1.0, "token": "secret",
		}
		if !reflect.DeepEqual(request, want) {
			t.Errorf("unexpected request envelope with %d keys", len(request))
		}
		result, _ := json.Marshal(map[string]string{"b": large, "a": "x"})
		replyWith(`{"event": "one", "n": 1}`+"\n"+`{"event": "two"}`+"\n"+`{"ok": true, "result": `+string(result)+"}\n")(conn, nil)
	})
	var seen []string
	raw, err := Request{
		Action: "write", Params: map[string]any{"content": large}, ProjectDir: "/p",
		OnEvent: func(event map[string]any) { seen = append(seen, event["event"].(string)) },
	}.Do(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := DecodeObject(raw); got["b"] != large || got["a"] != "x" {
		t.Error("large result was altered")
	}
	if strings.Join(seen, ",") != "one,two" {
		t.Errorf("events = %v", seen)
	}
}

func TestResponseErrors(t *testing.T) {
	other := func(fingerprint, daemonVersion string) State {
		return State{Version: daemonVersion, BuildFingerprint: fingerprint}
	}
	const unknown = `{"ok": false, "error": {"error_code": "INVALID_ARGUMENT", "message": "Unknown action: x", "details": {"a": 1}}}` + "\n"
	for _, tc := range []struct {
		name, reply, code, message string
		state                      State
	}{
		{"structured", `{"ok": false, "error": {"error_code": "TIMEOUT", "message": "slow"}}` + "\n", errs.Timeout, "slow", other("", "0.1.0")},
		{"older version", unknown, errs.InvalidArgument, "Unknown action: x; running daemon is v0.1.0 while CLI is v" + version.Version +
			"; run 'ghosthand daemon stop' to restart it", other("", "0.1.0")},
		{"other build", unknown, errs.InvalidArgument, "Unknown action: x; running daemon is a different build of v" + version.Version +
			"; run 'ghosthand daemon stop' to restart it", other("elsewhere", version.Version)},
		{"same build", unknown, errs.InvalidArgument, "Unknown action: x", other("", version.Version)},
		{"empty error", `{"ok": false}` + "\n", errs.DaemonError, "Daemon request failed", State{}},
		{"garbage", "hello\n", errs.DaemonError, "Daemon returned an invalid response", State{}},
		{"closed", "", errs.DaemonConnectionLost, "Lost connection to the daemon; check remote state before retrying", State{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			serve(t, tc.state, replyWith(tc.reply))
			_, err := Request{Action: "x"}.Do(t.Context())
			if got := wantCode(t, err, tc.code); got.Message != tc.message {
				t.Errorf("message = %q, want %q", got.Message, tc.message)
			}
		})
	}
}

func TestCancelClosesConnection(t *testing.T) {
	isolate(t)
	closed := make(chan struct{})
	received := make(chan struct{})
	serve(t, State{}, func(conn net.Conn, _ []byte) {
		close(received)
		_, _ = conn.Read(make([]byte, 1)) // Returns once the client hangs up.
		close(closed)
	})
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-received; cancel() }()
	if _, err := (Request{Action: "exec"}).Do(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the daemon did not notice the disconnect")
	}
}

func TestOversizedRequestIsRejectedLocally(t *testing.T) {
	isolate(t)
	serve(t, State{}, func(_ net.Conn, line []byte) { t.Errorf("daemon received %d bytes", len(line)) })
	_, err := Request{Action: "write", Params: map[string]any{"content": strings.Repeat("x", MaxRequestBytes)}}.Do(t.Context())
	wantCode(t, err, errs.InvalidRequest)
}

func stubSpawn(t *testing.T, spawn func() (<-chan int, error)) *int {
	t.Helper()
	calls := 0
	original := spawnDaemon
	spawnDaemon = func() (<-chan int, error) { calls++; return spawn() }
	t.Cleanup(func() { spawnDaemon = original })
	return &calls
}

func TestStartDaemon(t *testing.T) {
	t.Run("not requested", func(t *testing.T) {
		isolate(t)
		calls := stubSpawn(t, func() (<-chan int, error) { return nil, errors.New("unexpected") })
		// The token must not reach a stale port, so an unlocked daemon.json counts as not running.
		if err := WriteState(State{Port: 1, Token: "stale"}); err != nil {
			t.Fatal(err)
		}
		_, err := Request{Action: "daemon.status"}.Do(t.Context())
		wantCode(t, err, errs.DaemonNotRunning)
		if *calls != 0 {
			t.Error("spawned a daemon without being asked to")
		}
	})
	t.Run("spawned once", func(t *testing.T) {
		isolate(t)
		calls := stubSpawn(t, func() (<-chan int, error) {
			serve(t, State{}, replyWith(`{"ok": true, "result": {"pid": 5}}`+"\n"))
			return make(chan int), nil
		})
		raw, err := Request{Action: "daemon.status", Start: true}.Do(t.Context())
		if err != nil || string(raw) != `{"pid": 5}` || *calls != 1 {
			t.Fatalf("result = %s, %v after %d spawns", raw, err, *calls)
		}
	})
	t.Run("lost race", func(t *testing.T) { // The child exits because another client's daemon won the lock.
		isolate(t)
		stubSpawn(t, func() (<-chan int, error) {
			serve(t, State{}, replyWith(`{"ok": true, "result": {}}`+"\n"))
			exited := make(chan int, 1)
			exited <- 0
			return exited, nil
		})
		if _, err := (Request{Action: "daemon.status", Start: true}).Do(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("spawn fails", func(t *testing.T) {
		isolate(t)
		stubSpawn(t, func() (<-chan int, error) { return nil, errors.New("no such file") })
		_, err := Request{Action: "info", Start: true}.Do(t.Context())
		if got := wantCode(t, err, errs.DaemonStartFailed); !strings.Contains(got.Message, "no such file") {
			t.Errorf("message = %q", got.Message)
		}
	})
	t.Run("child dies", func(t *testing.T) {
		isolate(t)
		calls := stubSpawn(t, func() (<-chan int, error) {
			exited := make(chan int, 1)
			exited <- 3
			return exited, nil
		})
		_, err := Request{Action: "info", Start: true}.Do(t.Context())
		if got := wantCode(t, err, errs.DaemonStartFailed); !strings.Contains(got.Message, "exit code 3") || *calls != 1 {
			t.Errorf("message = %q after %d spawns", got.Message, *calls)
		}
	})
	t.Run("interrupted", func(t *testing.T) {
		isolate(t)
		ctx, cancel := context.WithCancel(t.Context())
		stubSpawn(t, func() (<-chan int, error) { cancel(); return make(chan int), nil })
		if _, err := (Request{Action: "info", Start: true}).Do(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want context.Canceled", err)
		}
	})
}

func TestOutputCacheDir(t *testing.T) {
	state := isolate(t)
	project := t.TempDir()
	byProject, err := OutputCacheDir(project, "")
	if err != nil {
		t.Fatal(err)
	}
	byEnv, err := OutputCacheDir(project, filepath.Join(project, "my.env"))
	if err != nil {
		t.Fatal(err)
	}
	if byProject == byEnv || len(filepath.Base(byProject)) != 16 || filepath.Base(filepath.Dir(byProject)) != "outputs" {
		t.Errorf("cache dirs %q and %q below %q", byProject, byEnv, state)
	}
}

// TestRemoveStateDuringRead covers a client that reads the state of a crashed daemon while a new one starts.
func TestRemoveStateDuringRead(t *testing.T) {
	t.Setenv(StateDirEnv, t.TempDir())
	if err := WriteState(State{Port: 1, Token: "stale"}); err != nil {
		t.Fatal(err)
	}
	path, err := statePath()
	if err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(60*time.Millisecond, func() { _ = reader.Close() })
	if err := RemoveState(""); err != nil || ReadState() != nil {
		t.Errorf("%v, state %v", err, ReadState())
	}
}
