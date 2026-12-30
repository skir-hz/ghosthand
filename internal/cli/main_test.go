package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/daemon"
	"github.com/skir-hz/ghosthand/internal/sudoprompt"
)

// reexecEnv makes the test binary act as the CLI, for hosts without a Go toolchain.
const reexecEnv = "GHOSTHAND_TEST_REEXEC"

// goCLI is the command under test: the real binary, or the test binary in reexec mode.
var goCLI string

func TestMain(m *testing.M) {
	if os.Getenv(reexecEnv) != "" {
		if len(os.Args) == 2 && os.Args[1] == "__sudo-prompt" {
			os.Exit(sudoprompt.Run(os.Stdin, os.Stdout))
		}
		if len(os.Args) > 1 && os.Args[1] == "__daemon" {
			if err := daemon.Run(context.Background()); err != nil {
				os.Exit(1)
			}
			os.Exit(0)
		}
		os.Exit(Main(context.Background(), os.Args[1:]))
	}
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	dir, err := os.MkdirTemp("", "ghosthand-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if goTool, err := exec.LookPath("go"); err == nil {
		goCLI = filepath.Join(dir, "ghosthand")
		if runtime.GOOS == "windows" {
			goCLI += ".exe"
		}
		build := exec.Command(goTool, "build", "-o", goCLI, "../../cmd/ghosthand")
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if output, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "cannot build the CLI: %v\n%s", err, output)
			return 1
		}
	} else if goCLI, err = os.Executable(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// isolatedEnv drops inherited ghosthand settings and points all per-user paths below root.
func isolatedEnv(root string, extra ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(strings.ToUpper(entry), "=")
		if !strings.HasPrefix(name, "GHOSTHAND_") && !strings.HasPrefix(name, "SSH_") && !strings.HasPrefix(name, "PYTHON") {
			env = append(env, entry)
		}
	}
	return append(append(env, reexecEnv+"=1", "GHOSTHAND_STATE_DIR="+filepath.Join(root, "state"),
		"APPDATA="+root, "XDG_CONFIG_HOME="+root), extra...)
}

type outcome struct {
	exit           int
	stdout, stderr string
}

func execute(t *testing.T, dir string, env []string, stdin string, name string, args ...string) outcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir, cmd.Env = dir, env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) || ctx.Err() != nil {
		t.Fatalf("%s %q: %v (%v)\n%s", name, args, err, ctx.Err(), stderr.String())
	}
	return outcome{cmd.ProcessState.ExitCode(), stdout.String(), stderr.String()}
}
