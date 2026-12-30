package manage

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
)

type testInstaller struct {
	*Installer
	registered []string
	stops      int
}

func newTestInstaller(t *testing.T) *testInstaller {
	t.Helper()
	root := t.TempDir()
	in := &testInstaller{}
	in.Installer = &Installer{
		BinDir: filepath.Join(root, "bin"), SourceExe: filepath.Join(root, "download", "source"),
		GlobalSkillsDir: filepath.Join(root, "skills"), ConfigPath: filepath.Join(root, "config", "config.toml"),
		RegisterPath: func(dir string) (bool, []string, error) {
			in.registered = append(in.registered, dir)
			return len(in.registered) == 1, []string{"path note"}, nil
		},
		stopDaemon: func(context.Context) bool { in.stops++; return false },
	}
	write(t, in.SourceExe, "v1")
	return in
}

func TestInstallAndUninstall(t *testing.T) {
	in := newTestInstaller(t)
	target := in.target()
	report, skill, err := in.Install(t.Context(), false, false)
	want := InstallReport{
		Launcher: target, Source: in.SourceExe, PathUpdated: true, Config: in.ConfigPath, ConfigCreated: true,
		Message: "Installed launcher: " + target + " (copied from " + in.SourceExe + ")\npath note\nCreated default config (sudo disabled): " + in.ConfigPath,
	}
	if err != nil || skill != nil || report != want {
		t.Fatalf("got %+v, %v, want %+v", report, err, want)
	}
	if read(t, target) != "v1" || names(t, in.BinDir) != filepath.Base(target) || in.registered[0] != in.BinDir || exists(in.GlobalSkillsDir) {
		t.Errorf("unexpected files: %s", names(t, in.BinDir))
	}
	if info, err := os.Stat(target); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o755 {
		t.Errorf("mode: %v, %v", info.Mode(), err)
	}

	write(t, target+oldSuffix, "leftover")
	report, skill, err = in.Install(t.Context(), true, false)
	if err != nil || skill == nil || skill.Status != SkillInstalled || report.PathUpdated || report.ConfigCreated ||
		!strings.HasPrefix(report.Message, "Launcher up to date: "+target) || exists(target+oldSuffix) {
		t.Errorf("same content: %+v, %+v, %v", report, skill, err)
	}
	write(t, in.SourceExe, "v2")
	if _, _, err := in.Install(t.Context(), false, false); err != nil || read(t, target) != "v2" || in.stops != 0 {
		t.Errorf("upgrade: %v, %d daemon stops", err, in.stops)
	}
	in.SourceExe = target
	if report, _, err := in.Install(t.Context(), false, false); err != nil || !strings.HasPrefix(report.Message, "Launcher up to date") {
		t.Errorf("installing the installed binary: %+v, %v", report, err)
	}

	write(t, target+oldSuffix, "leftover")
	removed, err := in.Uninstall(t.Context())
	if err != nil || !removed.Removed || removed.Launcher != target || names(t, in.BinDir) != "" || in.stops != 1 ||
		!strings.HasPrefix(removed.Message, "Removed launcher: "+target+"\nPATH, config.toml,") {
		t.Errorf("uninstall: %+v, %v", removed, err)
	}
	if !exists(in.ConfigPath) || status(t, in.GlobalSkillsDir).Status != SkillUpToDate {
		t.Error("uninstall touched config.toml or the Skill")
	}
	in.stopDaemon = func(context.Context) bool { return true }
	if again, err := in.Uninstall(t.Context()); err != nil || again.Removed ||
		!strings.HasPrefix(again.Message, "Stopped the ghosthand daemon.\nLauncher not installed: ") {
		t.Errorf("second uninstall: %+v, %v", again, err)
	}
}

func TestInstallChecksSkillFirst(t *testing.T) {
	in := newTestInstaller(t)
	write(t, filepath.Join(in.GlobalSkillsDir, "ghosthand", skillFile), "edited")
	_, _, err := in.Install(t.Context(), true, false)
	wantCode(t, err, errs.SkillConflict)
	if exists(in.BinDir) || exists(in.ConfigPath) || len(in.registered) != 0 {
		t.Error("the installation started despite a Skill conflict")
	}
	if _, skill, err := in.Install(t.Context(), true, true); err != nil || skill.Status != SkillUpdated {
		t.Errorf("force: %+v, %v", skill, err)
	}
}

func TestInstallRefusesOtherTargets(t *testing.T) {
	check := func(t *testing.T, in *testInstaller) {
		_, _, err := in.Install(t.Context(), false, true)
		wantCode(t, err, errs.InstallFailed)
		_, err = in.Uninstall(t.Context())
		wantCode(t, err, errs.InstallFailed)
		if !exists(in.target()) || in.stops != 0 || len(in.registered) != 0 {
			t.Error("a refused command changed something")
		}
	}
	t.Run("directory", func(t *testing.T) {
		in := newTestInstaller(t)
		write(t, filepath.Join(in.target(), "x"), "")
		check(t, in)
	})
	t.Run("symlink", func(t *testing.T) { // For example from the Python version on Linux.
		in := newTestInstaller(t)
		symlink(t, in.SourceExe, in.target())
		check(t, in)
	})
}

func TestInstallReportsFailures(t *testing.T) {
	in := newTestInstaller(t)
	in.RegisterPath = func(string) (bool, []string, error) { return false, nil, errors.New("registry is locked") }
	_, _, err := in.Install(t.Context(), false, false)
	wantCode(t, err, errs.InstallFailed)
	in.SourceExe += "-missing"
	_, _, err = in.Install(t.Context(), false, false)
	wantCode(t, err, errs.InstallFailed)
	if got := names(t, in.BinDir); got != ExecutableName(runtime.GOOS) {
		t.Errorf("left: %s", got)
	}
}

func TestReplaceExecutable(t *testing.T) {
	dir := t.TempDir()
	temp, target := filepath.Join(dir, "temp"), filepath.Join(dir, "target")
	write(t, temp, "new")
	write(t, target, "old")
	write(t, target+oldSuffix, "older")
	if err := replaceExecutable(temp, target); err != nil || read(t, target) != "new" {
		t.Errorf("replace: %v", err)
	}
	if err := replaceExecutable(temp, target); err == nil || read(t, target) != "new" {
		t.Errorf("a failed replacement must keep the target: %v", err)
	}
}

func TestStopDaemon(t *testing.T) {
	t.Setenv(ipc.StateDirEnv, t.TempDir())
	if stopDaemon(t.Context()) {
		t.Error("stopped a daemon that does not exist")
	}
	daemon := startFakeDaemon(t, `{"ok": true, "result": {}}`, true)
	if !stopDaemon(t.Context()) {
		t.Error("the running daemon was not stopped")
	}
	if got := <-daemon; !strings.Contains(got, `"action":"daemon.stop"`) {
		t.Errorf("request: %s", got)
	}
	if running, err := ipc.DaemonRunning(); running || err != nil {
		t.Errorf("returned while the daemon still holds its lock: %v", err)
	}
}

// startFakeDaemon holds the daemon lock in the isolated state directory and answers one request. With
// exits, it then releases the lock.
func startFakeDaemon(t *testing.T, response string, exits bool) <-chan string {
	t.Helper()
	path, err := ipc.LockPath()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := ipc.TryLock(path)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err := ipc.WriteState(ipc.State{Port: listener.Addr().(*net.TCPAddr).Port, Token: "test"}); err != nil {
		t.Fatal(err)
	}
	requests, done := make(chan string, 1), make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 4096)
		n, _ := conn.Read(buf)
		requests <- string(buf[:n])
		_, _ = conn.Write([]byte(response + "\n"))
		_ = conn.Close()
		if exits {
			_ = lock.Release()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		if !exits {
			_ = lock.Release()
		}
	})
	return requests
}
