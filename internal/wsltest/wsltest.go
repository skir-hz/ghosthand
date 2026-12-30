// Package wsltest helps tests that run against a real WSL2 distribution. It calls wsl.exe itself, so that
// what it reports does not depend on the code under test. Only tests may import it.
package wsltest

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// DistroEnv names the environment variable with the distribution to test.
const DistroEnv = "GHOSTHAND_TEST_WSL"

const commandTimeout = 60 * time.Second // Includes starting the distribution.

// Distro returns the distribution to test, or skips the test if there is none.
func Distro(t *testing.T) string {
	t.Helper()
	distro := os.Getenv(DistroEnv)
	if distro == "" || runtime.GOOS != "windows" {
		t.Skipf("set %s to a WSL2 distribution on Windows", DistroEnv)
	}
	return distro
}

// Output runs a /bin/sh script with positional parameters and returns its stdout without the final line
// break. The distribution "*" is the default one.
func Output(distro, script string, args ...string) (string, error) {
	return output(distro, "", script, args...)
}

// OutputAsRoot is Output for root instead of the default user.
func OutputAsRoot(distro, script string, args ...string) (string, error) {
	return output(distro, "root", script, args...)
}

func output(distro, user, script string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	argv := []string{"--cd", "/", "--exec", "/bin/sh", "-c", script, "sh"}
	if distro != "*" {
		argv = append([]string{"--distribution", distro}, argv...)
	}
	if user != "" {
		argv = append([]string{"--user", user}, argv...)
	}
	cmd := exec.CommandContext(ctx, "wsl.exe", append(argv, args...)...)
	cmd.Env = append(os.Environ(), "WSLENV=", "WSL_UTF8=1")
	out, err := cmd.Output()
	return strings.TrimSuffix(string(out), "\n"), err
}

// Run is Output for scripts that must succeed.
func Run(t *testing.T, distro, script string, args ...string) string {
	t.Helper()
	out, err := Output(distro, script, args...)
	if err != nil {
		var stderr []byte
		if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
			stderr = exit.Stderr
		}
		t.Fatalf("%v\nstdout: %s\nstderr: %s\nin %s", err, out, stderr, script)
	}
	return out
}

// Dir creates a directory in /tmp of the distribution. When the test ends, it is deleted, after killing all
// processes that a failed test has left running in it.
func Dir(t *testing.T, distro string) string {
	t.Helper()
	const prefix = "/tmp/ghosthand-go-e2e-"
	dir := Run(t, distro, `mktemp -d "$1XXXXXXXXXX"`, prefix)
	if !strings.HasPrefix(dir, prefix) {
		t.Fatalf("unexpected directory %q", dir)
	}
	t.Cleanup(func() {
		// Several rounds, as a process may start another one while it is being killed.
		if out, err := Output(distro, `for round in 1 2 3 4 5 6 7 8 9 10; do
	pids=$(find -L /proc/[0-9]*/cwd -maxdepth 0 -samefile "$1" 2>/dev/null | cut -d / -f 3)
	[ -n "$pids" ] || break
	kill -KILL $pids 2>/dev/null
	sleep 0.05
done
rm -rf -- "$1" && [ ! -e "$1" ]`, dir); err != nil {
			t.Errorf("%s is left behind: %v %s", dir, err, out)
		}
	})
	return dir
}

// WindowsDir creates a temporary directory on Windows and also returns its path in the distribution.
func WindowsDir(t *testing.T, distro string) (local, mounted string) {
	t.Helper()
	local, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return local, Run(t, distro, `wslpath -a -u "$1"`, filepath.ToSlash(local))
}

// KillAgent ends one file agent with SIGKILL and waits until it is gone. The agent is recognized by a file
// that it holds open, so that the agents of other sessions and programs are never hit.
func KillAgent(distro, openFile string) error {
	_, err := Output(distro, `fd=$(find -L /proc/[0-9]*/fd -maxdepth 1 -samefile "$1" 2>/dev/null | head -n 1)
pid=${fd#/proc/}; pid=${pid%%/*}
[ -n "$pid" ] && tr '\0' ' ' <"/proc/$pid/cmdline" | grep -q 'wsl_fs\.py' || exit 1
kill -KILL "$pid" || exit 1
while kill -0 "$pid" 2>/dev/null; do sleep 0.02; done`, openFile)
	return err
}
