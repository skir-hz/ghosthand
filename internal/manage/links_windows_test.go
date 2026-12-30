package manage

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// junction creates a directory link, which needs no privilege, unlike a symlink.
func junction(t *testing.T, target, link string) {
	t.Helper()
	if output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v\n%s", err, output)
	}
}

func TestEnsureDefaultConfigJunctions(t *testing.T) {
	root, real := t.TempDir(), t.TempDir()
	parent := filepath.Join(root, "ghosthand")
	junction(t, real, parent)
	path := filepath.Join(parent, "config.toml")
	created, err := EnsureDefaultConfig(path, errs.InstallFailed, false)
	wantCode(t, err, errs.InstallFailed)
	if created || !strings.Contains(err.Error(), "Refusing to write through symlink: "+parent) {
		t.Errorf("linked parent: created %v, %v", created, err)
	}
	if got := names(t, real); got != "" {
		t.Errorf("wrote through the junction: %s", got)
	}

	path = filepath.Join(root, "config.toml")
	junction(t, real, path)
	_, err = EnsureDefaultConfig(path, errs.ConfigOpenFailed, true)
	wantCode(t, err, errs.ConfigOpenFailed)
	_, err = EnsureDefaultConfig(path, errs.InstallFailed, false)
	wantCode(t, err, errs.ConfigInvalid)
}

func TestSkillRefusesJunction(t *testing.T) {
	dir, real := t.TempDir(), t.TempDir()
	junction(t, real, filepath.Join(dir, "ghosthand"))
	if got := status(t, dir); got.Status != SkillSymlink {
		t.Errorf("status: %+v", got)
	}
	_, err := SkillInstall(dir, dir, true)
	wantCode(t, err, errs.SkillSymlink)
	_, err = SkillUninstall(dir)
	wantCode(t, err, errs.SkillSymlink)
	if got := names(t, real); got != "" {
		t.Errorf("wrote through the junction: %s", got)
	}
}

// TestRunningLauncher replaces and removes a launcher that is still running.
func TestRunningLauncher(t *testing.T) {
	in := newTestInstaller(t)
	write(t, in.target(), read(t, filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")))
	start := func() func() {
		cmd := exec.Command(in.target(), "/d", "/c", "set /p wait=")
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return func() { _ = stdin.Close(); _ = cmd.Wait() }
	}
	stop := start()
	defer func() { stop() }()

	removed, err := in.Uninstall(t.Context())
	if err != nil || !removed.Removed || exists(in.target()) || !strings.Contains(removed.Message, "still running from "+in.target()+oldSuffix) {
		t.Errorf("uninstall: %+v, %v", removed, err)
	}
	stop()
	if err := os.Rename(in.target()+oldSuffix, in.target()); err != nil {
		t.Fatal(err)
	}

	stop = start()
	if _, _, err := in.Install(t.Context(), false, false); err != nil || read(t, in.target()) != "v1" || !exists(in.target()+oldSuffix) || in.stops != 2 {
		t.Errorf("install: %v, %d daemon stops, files: %s", err, in.stops, names(t, in.BinDir))
	}
	stop()

	// If the daemon was the one that kept the file open, nothing is left behind.
	write(t, in.target(), read(t, in.target()+oldSuffix))
	stop = start()
	in.stopDaemon = func(context.Context) bool { stop(); return true }
	if _, _, err := in.Install(t.Context(), false, false); err != nil || read(t, in.target()) != "v1" || exists(in.target()+oldSuffix) {
		t.Errorf("install after stopping: %v, files: %s", err, names(t, in.BinDir))
	}
}
