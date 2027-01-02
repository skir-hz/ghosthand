package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/manage"
	"github.com/skir-hz/ghosthand/internal/ops"
)

func runLocal(t *testing.T, ctx context.Context, stdin io.Reader, args ...string) outcome {
	t.Helper()
	t.Setenv("GHOSTHAND_STATE_DIR", filepath.Join(t.TempDir(), "state"))
	var stdout, stderr bytes.Buffer
	exit := run(ctx, args, stdin, &stdout, &stderr)
	return outcome{exit, stdout.String(), stderr.String()}
}

func TestHelpOfEveryCommand(t *testing.T) {
	var visit func(c *command)
	visit = func(c *command) {
		got := runLocal(t, t.Context(), nil, append(strings.Fields(c.name), "--help")...)
		if got.exit != exitOK || got.stderr != "" || !strings.HasPrefix(got.stdout, strings.TrimSpace("usage: ghosthand "+c.name)) {
			t.Errorf("%q --help: %+v", c.name, got)
		}
		if strings.Contains(got.stdout, "true|false") {
			t.Errorf("%q --help shows values for switches", c.name)
		}
		for _, child := range c.children {
			visit(child)
		}
	}
	visit((&app{}).root())
}

// Command lines where Go is deliberately stricter or more lenient than the argparse baseline.
func TestParsingBeyondBaseline(t *testing.T) {
	for _, tc := range []struct {
		args []string
		exit int
		want string
	}{
		// Python silently reorders these and searches with "a" as the glob or pattern.
		{[]string{"search", "a", "-g"}, exitUsage, "argument -g/--glob: expected one argument"},
		{[]string{"search", "a", "b", "-e"}, exitUsage, "argument -e/--pattern: expected one argument"},
		// Python rejects options between positionals; these reach the project check instead.
		{[]string{"-C", "missing-dir", "read", "a", "--start-line", "1", "b"}, exitFailure, "Project directory does not exist"},
		{[]string{"-C", "missing-dir", "pull", "a", "--force", "b"}, exitFailure, "Project directory does not exist"},
		{[]string{"info", "--json=true"}, exitUsage, "argument --json: does not take a value"},
		{[]string{"-1"}, exitUsage, "invalid choice: '-1'"},
		{[]string{"--", "info"}, exitUsage, "invalid choice: '--'"},
		{[]string{"search", "-E中", "a"}, exitUsage, "unrecognized option -中 in -E中"},
		{[]string{"ls", "-hfoo"}, exitUsage, "unrecognized option -f in -hfoo"},
		{[]string{"--js", "info"}, exitUsage, "unrecognized arguments: --js"},
		{[]string{"job", "prune", "--older-than-days", "nan"}, exitFailure, "older_than_days must be finite"},
		{[]string{"job", "prune", "--older-than-days", "1e999"}, exitFailure, "older_than_days must be finite"},
		// Python has no --max-chars here.
		{[]string{"output", "x", "--length", "5", "--max-chars", "5"}, exitUsage, "argument --max-chars: not allowed with argument --length"},
		{[]string{"job", "status", job, "--max-chars", "5", "--length", "5"}, exitUsage, "argument --max-chars: not allowed with argument --length"},
		{[]string{"job", "status", job, "--max-chars", "5", "--tail-lines", "5"}, exitFailure, "--tail-lines cannot be combined with --offset or --length"},
	} {
		got := runLocal(t, t.Context(), nil, tc.args...)
		if got.exit != tc.exit || !strings.Contains(got.stderr, tc.want) {
			t.Errorf("%q: %+v, want exit %d with %q", tc.args, got, tc.exit, tc.want)
		}
	}
}

// isolateUser points every per-user location of this process below a new directory and returns it.
func isolateUser(t *testing.T) string {
	t.Helper()
	home, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(name, home)
	}
	// Never start a real editor.
	noop := "true"
	if runtime.GOOS == "windows" {
		noop = "cmd.exe /d /c rem"
	}
	t.Setenv("VISUAL", noop)
	t.Setenv("EDITOR", noop)
	return home
}

// succeed runs a command in this process and returns its standard output.
func succeed(t *testing.T, args ...string) string {
	t.Helper()
	got := runLocal(t, t.Context(), nil, args...)
	if got.exit != exitOK || got.stderr != "" {
		t.Fatalf("%q: %+v", args, got)
	}
	return got.stdout
}

// refuse expects a structured error with the given code and nothing on standard output.
func refuse(t *testing.T, code string, args ...string) {
	t.Helper()
	got := runLocal(t, t.Context(), nil, args...)
	if got.exit != exitFailure || got.stdout != "" || !strings.Contains(got.stderr, code) {
		t.Errorf("%q: %+v, want %s", args, got, code)
	}
	if slices.Contains(args, "--json") {
		var payload map[string]any
		if err := json.Unmarshal([]byte(got.stderr), &payload); err != nil || payload["error_code"] != code {
			t.Errorf("%q: stderr is not the structured error %s: %v", args, code, err)
		}
	}
}

func decode[T any](t *testing.T, text string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v in %q", err, text)
	}
	return value
}

func TestInitCommand(t *testing.T) {
	isolateUser(t)
	t.Chdir(t.TempDir())
	out := succeed(t, "init", "ssh", "--host", "h", "--user", "u", "--root", "/srv", "--known-hosts", "k", "--workspace-mode", "ops-target", "--with-skill")
	if !strings.HasPrefix(out, "Initialized ghosthand (ssh) in .:\n  - .ghosthand.env\n  - AGENTS.md\n  - .gitignore\nSkill installed: ") {
		t.Errorf("text: %q", out)
	}
	env, err := os.ReadFile(".ghosthand.env")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"\nSSH_HOST=h\n", "\nSSH_USER=u\n", "\nREMOTE_PROJECT_ROOT=/srv\n", "\nSSH_KNOWN_HOSTS=k\n", "\nGHOSTHAND_MODE=ops-target\n"} {
		if !strings.Contains(string(env), line) {
			t.Errorf(".ghosthand.env lacks %q", line)
		}
	}
	refuse(t, "TARGET_EXISTS", "init", "ssh")
	if out := succeed(t, "init", "ssh", "--skip-existing", "--no-gitignore", "--with-skill"); !strings.Contains(out, "Skipped existing:\n") {
		t.Errorf("skip: %q", out)
	}
	succeed(t, "init", "ssh", ".", "--alias", "a", "--force", "--no-agents")
	succeed(t, "init", "wsl", "dir", "--distro", "*", "--user", "u", "--root", "/r", "--env-only")
	if entries, err := os.ReadDir("dir"); err != nil || len(entries) != 1 {
		t.Errorf("--env-only created %v, %v", entries, err)
	}
	refuse(t, "INVALID_ARGUMENT", "init", "wsl", "other", "--root", `C:\p`)
}

func TestSkillCommand(t *testing.T) {
	home := isolateUser(t)
	t.Chdir(t.TempDir())
	type report struct {
		Path, Status, Message string
		Files                 map[string]string
	}
	if got := decode[report](t, succeed(t, "skill", "status", "--json")); got.Status != "not_installed" || !strings.HasPrefix(got.Path, home) || len(got.Files) != 2 {
		t.Errorf("status: %+v", got)
	}
	for _, scope := range [][]string{{"-g"}, {"--project"}, {"--project", "sub"}, {"--dir", "custom"}} {
		if out := succeed(t, append([]string{"skill", "install"}, scope...)...); !strings.HasPrefix(out, "Skill installed: ") ||
			strings.Contains(out, "\nNote: a global") != (scope[0] != "-g") {
			t.Errorf("%v: %q", scope, out)
		}
	}
	for _, dir := range []string{filepath.Join(home, ".agents", "skills"), ".agents/skills", "sub/.agents/skills", "custom"} {
		if _, err := os.Stat(filepath.Join(dir, "ghosthand", "REFERENCE.md")); err != nil {
			t.Error(err)
		}
	}
	if err := os.WriteFile("custom/ghosthand/SKILL.md", []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuse(t, "SKILL_CONFLICT", "skill", "install", "--dir", "custom", "--json")
	if got := decode[report](t, succeed(t, "skill", "install", "--dir", "custom", "--force", "--json")); got.Status != "updated" || got.Files != nil {
		t.Errorf("force: %+v", got)
	}
	if got := decode[report](t, succeed(t, "skill", "uninstall", "--dir", "custom", "--json")); got.Status != "removed" {
		t.Errorf("uninstall: %+v", got)
	}
	refuse(t, "INVALID_ARGUMENT", "skill", "status", "--dir", "")
}

func TestConfigOpenCommand(t *testing.T) {
	home := isolateUser(t)
	path := filepath.Join(home, "ghosthand", "config.toml")
	if out := succeed(t, "config", "open"); out != "Created default config (sudo disabled): "+path+"\nOpened "+path+"\n" {
		t.Errorf("text: %q", out)
	}
	got := decode[map[string]any](t, succeed(t, "config", "open", "--json"))
	if len(got) != 4 || got["path"] != path || got["created"] != false || got["opened"] != true || got["opener"] == "" {
		t.Errorf("json: %v", got)
	}
	if _, err := config.LoadUserConfig(path); err != nil {
		t.Errorf("the daemon rejects the default file: %v", err)
	}
}

func TestInstallCommands(t *testing.T) {
	home := isolateUser(t)
	source := filepath.Join(home, "download")
	if err := os.WriteFile(source, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	original := newInstaller
	t.Cleanup(func() { newInstaller = original })
	newInstaller = func() (*manage.Installer, error) {
		installer, err := original()
		if err == nil && !strings.HasPrefix(installer.BinDir, home) {
			t.Fatalf("the installer is not isolated: %s", installer.BinDir)
		}
		installer.SourceExe = source
		installer.RegisterPath = func(string) (bool, []string, error) { return true, nil, nil }
		return installer, err
	}
	reports := decode[[]map[string]any](t, succeed(t, "install", "--with-skill", "--force", "--json"))
	if len(reports) != 2 || reports[0]["path_updated"] != true || reports[0]["config_created"] != true || reports[1]["status"] != "installed" {
		t.Errorf("install: %v", reports)
	}
	launcher, _ := reports[0]["launcher"].(string)
	if filepath.Dir(launcher) != filepath.Join(home, ".local", "bin") {
		t.Errorf("launcher: %s", launcher)
	}
	if out := succeed(t, "install"); out != "Launcher up to date: "+launcher+"\n" {
		t.Errorf("again: %q", out)
	}
	if got := decode[map[string]any](t, succeed(t, "uninstall", "--json")); got["removed"] != true || got["launcher"] != launcher {
		t.Errorf("uninstall: %v", got)
	}
	if out := succeed(t, "uninstall"); !strings.HasPrefix(out, "Launcher not installed: ") {
		t.Errorf("uninstall again: %q", out)
	}
}

// offlineRelease answers every request with a release of the given tag that has no assets.
type offlineRelease string

func (tag offlineRelease) RoundTrip(request *http.Request) (*http.Response, error) {
	body := io.NopCloser(strings.NewReader(`{"tag_name": "` + string(tag) + `", "assets": []}`))
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: request}, nil
}

func TestUpdateCommand(t *testing.T) {
	home := isolateUser(t)
	executable := filepath.Join(home, "ghosthand")
	if err := os.WriteFile(executable, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	original := newUpdater
	t.Cleanup(func() { newUpdater = original })
	tag := offlineRelease("v0.1.0")
	newUpdater = func() (*manage.Updater, error) {
		updater, err := original()
		updater.Executable, updater.Transport = executable, tag
		updater.GOOS, updater.GOARCH = "linux", "amd64"
		updater.RunBinary = func(ctx context.Context, _ string, args ...string) (stdout, stderr []byte, err error) {
			var out, errOut bytes.Buffer
			if run(ctx, args, nil, &out, &errOut) != exitOK {
				err = errors.New("failed")
			}
			return out.Bytes(), errOut.Bytes(), err
		}
		return updater, err
	}
	if got := decode[map[string]any](t, succeed(t, "update", "--check", "--json")); got["check"] != true || got["status"] != "up_to_date" || got["latest_version"] != "0.1.0" {
		t.Errorf("check: %v", got)
	}
	if out := succeed(t, "update", "--no-skill"); !strings.Contains(out, "is already up to date (latest release: 0.1.0)\nSkill sync skipped") {
		t.Errorf("without Skill: %q", out)
	}
	got := decode[map[string]any](t, succeed(t, "update", "--with-skill", "--force", "--json"))
	if skill, _ := got["skill"].(map[string]any); got["status"] != "up_to_date" || skill["status"] != "installed" {
		t.Errorf("with Skill: %v", got)
	}
	tag = "v99.0.0"
	refuse(t, "UPDATE_CHECK_FAILED", "update", "--check", "--json")
	refuse(t, "UPDATE_CHECK_FAILED", "update")
}

func TestInterruptWhileReadingStdin(t *testing.T) {
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got := runLocal(t, ctx, reader, "exec", "--stdin"); got != (outcome{exit: exitInterrupted}) {
		t.Errorf("got %+v, want a silent exit 130", got)
	}
}

// TestDaemonLifecycle drives the real binary: on-demand start, reuse, version report, and stop.
func TestDaemonLifecycle(t *testing.T) {
	root := t.TempDir()
	env := isolatedEnv(root)
	call := func(want int, args ...string) outcome {
		t.Helper()
		got := execute(t, root, env, "", goCLI, args...)
		if got.exit != want {
			t.Fatalf("%q: %+v, want exit %d", args, got, want)
		}
		return got
	}
	defer execute(t, root, env, "", goCLI, "daemon", "stop")
	if got := call(0, "daemon", "status"); got.stdout != "daemon not running\n" {
		t.Errorf("status before start: %q", got.stdout)
	}
	if got := call(0, "daemon", "stop", "--json"); !strings.Contains(got.stdout, `"running": false`) {
		t.Errorf("stop before start: %q", got.stdout)
	}
	pid := func(output string) any {
		t.Helper()
		var status map[string]any
		if err := json.Unmarshal([]byte(output), &status); err != nil || status["running"] != true || status["pid"] == nil {
			t.Fatalf("status = %q, %v", output, err)
		}
		return status["pid"]
	}
	started := pid(call(0, "daemon", "start", "--json").stdout)
	if again := pid(call(0, "daemon", "start", "--json").stdout); again != started {
		t.Errorf("second start replaced the daemon: %v, then %v", started, again)
	}
	if got := call(0, "version"); !strings.Contains(got.stdout, "daemon: running") || strings.Contains(got.stdout, "WARNING") {
		t.Errorf("version: %q", got.stdout)
	}
	if got := call(1, "info"); !strings.Contains(got.stderr, "CONFIG_MISSING") {
		t.Errorf("info without configuration: %q", got.stderr)
	}
	if got := call(0, "daemon", "reload"); got.stdout != "daemon reloaded: closed 0 session(s)\n" {
		t.Errorf("reload: %q", got.stdout)
	}
	call(0, "daemon", "stop")
	for deadline := time.Now().Add(10 * time.Second); call(0, "daemon", "status").stdout != "daemon not running\n"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("daemon kept running after stop")
		}
	}
}

func TestJSONKeepsHTMLCharactersVerbatim(t *testing.T) {
	const special = `<a> & "b"`
	encoded := `"<a> & \"b\""`
	for _, c := range []parityCase{
		run1("stat", "x", "--json").reply("", `{"path": `+encoded+`}`),
		run1("stat", "x", "--json").fails("", `{"error_code": "PATH_NOT_FOUND", "message": `+encoded+`, "details": {"path": `+encoded+`}}`),
		run1("-C", special, "stat", "x", "--json"), // A locally raised error.
	} {
		root := t.TempDir()
		startFakeDaemon(t, filepath.Join(root, "state"), c)
		got := execute(t, root, isolatedEnv(root), "", goCLI, c.args...)
		output, other := got.stdout, got.stderr
		if got.exit != exitOK {
			output, other = other, output
		}
		if !strings.Contains(output, "<a> & ") || strings.Contains(output, `\u00`) || !json.Valid([]byte(output)) || other != "" {
			t.Errorf("%q: %+v", c.args, got)
		}
	}
}

// TestSudoProgress covers the heartbeats of a running command, which the Python CLI does not know.
func TestSudoProgress(t *testing.T) {
	run := func(t *testing.T, c parityCase) outcome {
		t.Helper()
		root := t.TempDir()
		startFakeDaemon(t, filepath.Join(root, "state"), c)
		return execute(t, root, isolatedEnv(root), "", goCLI, c.args...)
	}
	var sent []string
	var printed strings.Builder
	for _, tc := range []struct{ fields, want string }{
		{`"elapsed_ms": 5003, "idle_ms": 5003, "output_bytes": 0`, " 5s, no output yet"},
		{`"elapsed_ms": 15004, "idle_ms": 15004, "output_bytes": 0`, " 15s, no output yet"},
		{`"elapsed_ms": 35010, "idle_ms": 20, "output_bytes": 12595, "last_line": "Get:12 http://x"`, " 35s, 12.3 KiB output; last: Get:12 http://x"},
		{`"elapsed_ms": 35010, "idle_ms": 9999, "output_bytes": 12`, " 35s, 12 B output"},
		{`"elapsed_ms": 65010, "idle_ms": 22900, "output_bytes": 12, "last_line": "a"`, " 1m05s, 12 B output, no output for 22s; last: a"},
		{`"elapsed_ms": 3700000, "idle_ms": 95000, "output_bytes": 2097152`, " 1h01m, 2.0 MiB output, no output for 1m35s"},
		{`"elapsed_ms": 5000, "output_bytes": 1, "last_line": "a\n[ghosthand] b\r\u001b[2Kc\u0085"`, ` 5s, 1 B output; last: a\n[ghosthand] b\rc\x85`},
		// Whatever is missing or malformed is left out.
		{`"x": 1`, ""},
		{`"elapsed_ms": "5", "idle_ms": null, "output_bytes": [], "last_line": 7`, ""},
		{`"elapsed_ms": -1, "idle_ms": -1, "output_bytes": -1, "last_line": ""`, ""},
		{`"elapsed_ms": 1e99, "idle_ms": 1.5, "output_bytes": 0.5, "last_line": null`, ""},
		{`"idle_ms": 12000, "last_line": "a"`, ", no output for 12s; last: a"},
	} {
		sent = append(sent, `{"event": "sudo_progress", `+tc.fields+`}`)
		printed.WriteString("[ghosthand] sudo running" + tc.want + "\n")
	}
	const reply = `{"exit_code": 4, "stdout": "out\n", "stderr": "err\n", "duration_ms": 5, "process_state": "exited"}`
	quiet := run(t, run1("sudo", "--", "/bin/x").reply("", reply))
	if got := run(t, run1("sudo", "--", "/bin/x").reply("", reply).streams("", sent...)); got.exit != 4 || got.stdout != quiet.stdout || got.stderr != printed.String()+quiet.stderr {
		t.Errorf("exit %d, stdout %q, stderr\n%s\nwant\n%s", got.exit, got.stdout, got.stderr, printed.String()+quiet.stderr)
	}
	if got := run(t, run1("sudo", "--json", "--", "/bin/x").reply("", reply).streams("", sent...)); got.exit != 4 || got.stderr != "" || !json.Valid([]byte(got.stdout)) {
		t.Errorf("JSON: %+v", got)
	}
}

func TestJobTimeoutRecovery(t *testing.T) {
	const failure = `{"error_code": "TIMEOUT", "message": "WSL operation timed out", "details": {"job_id": "` + job + `", "target": "wsl:a@b", "recovery": "Try again later."}}`
	for _, args := range [][]string{{"job", "status", job}, {"job", "list"}} {
		root := t.TempDir()
		startFakeDaemon(t, filepath.Join(root, "state"), run1(args...).fails("", failure))
		got := execute(t, root, isolatedEnv(root), "", goCLI, args...)
		if got.exit != exitFailure || got.stdout != "" || got.stderr != "ERROR [TIMEOUT]: WSL operation timed out\n[target=wsl:a@b]\nRecovery: Try again later.\n" {
			t.Errorf("%q: %+v", args, got)
		}
		got = execute(t, root, isolatedEnv(root), "", goCLI, append(args, "--json")...)
		var public struct {
			Details map[string]any
		}
		if err := json.Unmarshal([]byte(got.stderr), &public); err != nil || got.exit != exitFailure || public.Details["recovery"] != "Try again later." {
			t.Errorf("%q --json: %v, %+v", args, err, got)
		}
	}
}

// TestMaxCharsEqualsLength checks that the daemon cannot tell the two spellings apart.
func TestMaxCharsEqualsLength(t *testing.T) {
	runner := cliRunner{files: t.TempDir()}
	if err := os.Mkdir(filepath.Join(runner.files, "work"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"output", "abc", "--omitted-only"}, {"job", "status", job, "--offset", "5"}} {
		want, wantOut := runner.run(t, run1(append(args, "--length", "30000")...), false)
		got, gotOut := runner.run(t, run1(append(args, "--max-chars", "30000")...), false)
		if !reflect.DeepEqual(got, want) || gotOut != wantOut {
			t.Errorf("%q: %+v %+v, want %+v %+v", args, got, gotOut, want, wantOut)
		}
		if got.Exit != exitOK || len(got.Requests) != 1 || got.Requests[0].Params["length"] != 30000.0 || got.Requests[0].Params["max_chars"] != nil {
			t.Errorf("%q: %+v", args, got)
		}
	}
}

// TestOnePageHint covers the length that exec suggests for reading the omitted part at once.
func TestOnePageHint(t *testing.T) {
	for _, tc := range []struct{ name, stream, fields, want string }{
		{"long", "stdout", `"stdout_cached_chars": 90000, "stdout_total_chars": 90000, "stdout_omitted_offset": 6000, "stdout_omitted_end": 84000`,
			"cached=90000/90000; omitted=6000..84000; read omitted: ghosthand output ID --omitted-only; one page: add --length 78000"},
		{"just above a page", "stdout", `"stdout_omitted_offset": 6000, "stdout_omitted_end": 14001`,
			"omitted=6000..14001; read omitted: ghosthand output ID --omitted-only; one page: add --length 8001"},
		{"exactly a page", "stdout", `"stdout_cached_chars": 20000, "stdout_total_chars": 20000, "stdout_omitted_offset": 6000, "stdout_omitted_end": 14000`,
			"cached=20000/20000; omitted=6000..14000; read omitted: ghosthand output ID --omitted-only"},
		{"partly cached", "stdout", `"stdout_cached_chars": 200000, "stdout_total_chars": 300000, "stdout_omitted_offset": 6000, "stdout_omitted_end": 294000`,
			"cached=200000/300000; omitted=6000..294000; read omitted: ghosthand output ID --omitted-only; one page: add --length 194000"},
		{"nothing cached", "stdout", `"stdout_cached_chars": 200000, "stdout_total_chars": 900000, "stdout_omitted_offset": 200000, "stdout_omitted_end": 700000`,
			"cached=200000/900000; omitted=200000..700000; read omitted: ghosthand output ID --omitted-only"},
		{"stderr", "stderr", `"stderr_cached_chars": 50000, "stderr_total_chars": 50000, "stderr_omitted_offset": 6000, "stderr_omitted_end": 44000`,
			"stderr cached=50000/50000; omitted=6000..44000; read omitted: ghosthand output ID --stream stderr --omitted-only; one page: add --length 38000"},
	} {
		r := ipc.DecodeObject([]byte(`{"output_id": "ID", "` + tc.stream + `_truncated": true, ` + tc.fields + `}`))
		want := []string{tc.stream + "_truncated=true", "output_id=ID (" + tc.want + ")"}
		if got := (&app{}).truncationNotes(r); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, want)
		}
	}
}

// TestReadWindowHint covers reads that the default line window ends, as opposed to the character limit.
func TestReadWindowHint(t *testing.T) {
	const complete, truncated = false, true
	fields := func(content string, start, end, total int, truncated bool) string {
		return fmt.Sprintf(`"path": "/srv/a.txt", "content": %q, "start_line": %d, "end_line": %d, "total_lines": %d, "sha256": "x",
			"eol": "lf", "content_truncated": %t`, content, start, end, total, truncated)
	}
	single := func(content string, start, end, total int, truncated bool) string {
		return "{" + fields(content, start, end, total, truncated) + `, "max_chars": 50000}`
	}
	file := func(name, content string, start, end, total int, truncated bool) string {
		return fmt.Sprintf(`{"ok": true, "requested_path": %q, "budget_exhausted": %t, %s}`, name, truncated, fields(content, start, end, total, truncated))
	}
	batch := func(files ...string) string {
		return `{"files": [` + strings.Join(files, ", ") + `], "failed": 0, "max_chars": 50000}`
	}
	lines := strings.Repeat("x\n", 200)
	numbered := ""
	for i := range 200 {
		numbered += fmt.Sprintf("%3d | x\n", i+1)
	}
	header := func(label string, total int) string {
		return fmt.Sprintf("# path=/srv/a.txt lines=%s total_lines=%d sha256=x\n", label, total)
	}
	twoFiles := batch(file("a.txt", lines, 1, 200, 466, complete), file("b c.txt", lines, 1, 200, 300, complete))
	run := func(t *testing.T, c parityCase) string {
		t.Helper()
		root := t.TempDir()
		startFakeDaemon(t, filepath.Join(root, "state"), c)
		got := execute(t, root, isolatedEnv(root), "", goCLI, c.args...)
		if got.exit != exitOK || got.stderr != "" {
			t.Errorf("%s: exit %d, stderr %q", c.name(), got.exit, got.stderr)
		}
		return got.stdout
	}
	for _, c := range []struct {
		parityCase
		want string
	}{
		{run1("read", "a.txt").reply("default window", single(lines, 1, 200, 466, complete)),
			header("1-200", 466) + lines + "[default 200-line window; widen with --end-line 466 or continue with --start-line 201]\n"},
		{run1("read", "a.txt", "--start-line", "201").reply("later window", single(lines, 201, 400, 466, complete)),
			header("201-400", 466) + lines + "[default 200-line window; widen with --end-line 466 or continue with --start-line 401]\n"},
		{run1("read", "a.txt", "-n", "--max-chars", "50000").reply("numbered", single(lines, 1, 200, 466, complete)),
			header("1-200", 466) + numbered + "[default 200-line window; widen with --end-line 466 or continue with --start-line 201]\n"},
		{run1("read", "a.txt", "b c.txt", "-n").reply("batch", twoFiles),
			header("1-200", 466) + numbered +
				"[default 200-line window; widen the batch with --end-line 466 or read individually with ghosthand read a.txt --start-line 201]\n\n" +
				header("1-200", 300) + numbered +
				"[default 200-line window; widen the batch with --end-line 300 or read individually with ghosthand read 'b c.txt' --start-line 201]\n"},
		{run1("-C", ".", "read", "a.txt", "b.txt").reply("batch with options", batch(file("a.txt", lines, 1, 200, 201, complete), file("b.txt", "x\n", 1, 1, 1, complete))),
			header("1-200", 201) + lines +
				"[default 200-line window; widen the batch with --end-line 201 or read individually with ghosthand -C . read a.txt --start-line 201]\n\n" +
				header("1-1", 1) + "x\n"},
		{run1("read", "a.txt", "--end-line", "200").reply("explicit end", single(lines, 1, 200, 466, complete)), header("1-200", 466) + lines},
		{run1("read", "a.txt", "b.txt", "--end-line", "200").reply("explicit end of a batch", batch(file("a.txt", lines, 1, 200, 466, complete))),
			header("1-200", 466) + lines},
		{run1("read", "a.txt").reply("end of file", single(lines, 1, 200, 200, complete)), header("1-200", 200) + lines},
		{run1("read", "a.txt").reply("truncated", single("x\nx\n", 1, 2, 466, truncated)),
			header("1-2 (truncated)", 466) + "x\nx\n[content truncated at output limit; raise --max-chars, continue with --start-line 3, or read a narrower range]\n"},
		{run1("read", "a.txt", "b.txt").reply("truncated batch", batch(file("a.txt", "x\n", 1, 1, 466, truncated))),
			"# path=/srv/a.txt lines=1-1 (truncated) total_lines=466 sha256=x budget_exhausted=true\nx\n" +
				"[content truncated at batch character budget; raise --max-chars or read individually with ghosthand read a.txt --start-line 2]\n"},
		{run1("read", "--", "-foo.txt", "b.txt").reply("path like an option", batch(file("-foo.txt", lines, 1, 200, 466, complete), file("b.txt", "x\n", 1, 1, 1, complete))),
			header("1-200", 466) + lines +
				"[default 200-line window; widen the batch with --end-line 466 or read individually with ghosthand read ./-foo.txt --start-line 201]\n\n" +
				header("1-1", 1) + "x\n"},
		{run1("read", "--", "-foo.txt", "b.txt").reply("truncated path like an option", batch(file("-foo.txt", "x\n", 1, 1, 466, truncated))),
			"# path=/srv/a.txt lines=1-1 (truncated) total_lines=466 sha256=x budget_exhausted=true\nx\n" +
				"[content truncated at batch character budget; raise --max-chars or read individually with ghosthand read ./-foo.txt --start-line 2]\n"},
		{run1("read", "a.txt").reply("CR line breaks", single(strings.Repeat("x\r", 200), 1, 200, 466, complete)),
			header("1-200", 466) + strings.Repeat("x\r", 200) + "\n[default 200-line window; widen with --end-line 466 or continue with --start-line 201]\n"},
		{run1("read", "a.txt").reply("empty file", `{"path": "/srv/a.txt", "content": "", "start_line": 1, "end_line": null, "total_lines": 0, "sha256": "x", "content_truncated": false}`),
			header("empty", 0)},
		{run1("read", "a.txt", "--tail-lines", "1").reply("tail", `{"path": "/srv/a.txt", "mode": "tail", "lines_returned": 1, "byte_offset": 930, "file_size": 932, "content": "x\n", "eol": "lf", "content_truncated": false}`),
			"# path=/srv/a.txt mode=tail lines=1 byte_offset=930/932 sha256=none\nx\n"},
	} {
		if got := run(t, c.parityCase); got != c.want {
			t.Errorf("%s\n got: %q\nwant: %q", c.name(), got, c.want)
		}
	}
	for _, c := range []parityCase{
		run1("read", "a.txt", "--json").reply("", single(lines, 1, 200, 466, complete)), run1("read", "a.txt", "b c.txt", "--json").reply("", twoFiles),
	} {
		if got := run(t, c); !reflect.DeepEqual(decode[any](t, got), decode[any](t, c.result)) {
			t.Errorf("%q: %s", c.args, got)
		}
	}
}

func TestWithRunning(t *testing.T) {
	for raw, want := range map[string]string{
		` {"b": 1, "a": 2}`: `{"running":true,"b": 1, "a": 2}`, "{ }": `{"running":true}`, "{}": `{"running":true}`,
		"null": `{"running":true}`, "": `{"running":true}`, "\n{\n\"a\": 1}\n": `{"running":true,"a": 1}`,
	} {
		if got := string(withRunning(json.RawMessage(raw))); got != want {
			t.Errorf("%q: got %q, want %q", raw, got, want)
		}
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are not available: %v", err) // Windows without the privilege.
	}
}

func TestPullKeepsLinkedDestination(t *testing.T) {
	dir, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	symlink(t, "loop", "loop")
	symlink(t, "elsewhere", "dangling")
	for raw, want := range map[string]string{
		"loop": "loop", "dangling": "dangling", "loop/": "loop", filepath.Join(dir, "dangling"): "dangling", "plain": "plain",
	} {
		if got, err := resolveDestination(raw); err != nil || got != filepath.Join(dir, want) {
			t.Errorf("%q: got %q, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", " ", "a\x00b", filepath.Join("loop", "x")} {
		if got, err := resolveDestination(raw); err == nil {
			t.Errorf("%q: got %q, want an error", raw, got)
		}
	}
}

func TestConfigPathWithLinkedParent(t *testing.T) {
	t.Run("symlink", func(t *testing.T) { testConfigPathWithLinkedParent(t, symlink) })
	t.Run("junction", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("only Windows has junctions")
		}
		testConfigPathWithLinkedParent(t, func(t *testing.T, target, link string) {
			if output, err := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
				t.Fatalf("mklink: %v\n%s", err, output)
			}
		})
	})
}

func testConfigPathWithLinkedParent(t *testing.T, link func(t *testing.T, target, link string)) {
	root, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, logical := filepath.Join(root, "real"), filepath.Join(root, "ghosthand", "config.toml")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link(t, real, filepath.Dir(logical))
	t.Setenv("APPDATA", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	if got := runLocal(t, t.Context(), nil, "config", "path"); got.stdout != logical+"\n" {
		t.Errorf("missing file: %+v, want the configured path", got)
	}
	if err := os.WriteFile(filepath.Join(real, "config.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := runLocal(t, t.Context(), nil, "config", "path"); got.stdout != filepath.Join(real, "config.toml")+"\n" {
		t.Errorf("existing file: %+v, want the resolved path", got)
	}
}

func TestQuoteArg(t *testing.T) {
	for _, tc := range []struct {
		value, windows, posix string
	}{
		{`D:\src\app`, `D:\src\app`, `D:\src\app`}, {"/srv/a b", "'/srv/a b'", "'/srv/a b'"}, {"it's", "'it''s'", `'it'"'"'s'`},
		{"@x", "'@x'", "'@x'"}, {"中文", "'中文'", "'中文'"}, {`a"b`, "", `'a"b'`}, {`a b\`, "", `'a b\'`}, {"a\nb", "", ""}, {"", "", ""},
	} {
		if got, ok := quoteArgFor(true, tc.value); got != tc.windows || ok != (tc.windows != "") {
			t.Errorf("windows %q: %q, %v", tc.value, got, ok)
		}
		if got, ok := quoteArgFor(false, tc.value); got != tc.posix || ok != (tc.posix != "") {
			t.Errorf("posix %q: %q, %v", tc.value, got, ok)
		}
	}
}

func TestHumanFormats(t *testing.T) {
	check := func(name, got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for value, want := range map[string]string{
		"0": "0B", "1023": "1023B", "1024": "1KiB", "1048575": "1.0MiB", "1572864": "1.5MiB", "1073741823": "1.0GiB", "3221225472": "3.0GiB", "-1": "-",
	} {
		check("bytes "+value, formatBytes(json.Number(value)), want)
	}
	for value, want := range map[string]string{"999": "999ms", "1500": "1.5s", "61500": "1m01s", "3700000": "1h01m", "-5": "0ms"} {
		check("duration "+value, formatDuration(json.Number(value)), want)
	}
	at := time.Unix(1_000_000, 0)
	for value, want := range map[string]string{"999990": "10s ago", "999000": "16m ago", "990000": "2h ago", "0": "11d ago", "1000100": "0s ago"} {
		check("age "+value, formatAge(json.Number(value), at), want)
	}
	check("missing age", formatAge(nil, at), "-")
	check("sanitized", sanitize("a\x1b[31mb\n\x07\u0085"), `ab\n\x07\x85`)
}

// TestOutputWithoutDaemon reads persisted output directly from the files of the project.
func TestOutputWithoutDaemon(t *testing.T) {
	root := t.TempDir()
	// Like a daemon, reading offline must ignore settings in the environment.
	env := isolatedEnv(root, "SSH_HOST=wrong", "SSH_USER=wrong", "REMOTE_PROJECT_ROOT=/wrong", "SSH_MAX_OUTPUT_CHARS=100")
	state := filepath.Join(root, "state")
	t.Setenv("GHOSTHAND_STATE_DIR", state)
	const settings = "SSH_HOST=box\nSSH_USER=dev\nREMOTE_PROJECT_ROOT=/srv/app\nSSH_KNOWN_HOSTS=/dev/null\n"
	project, other, broken := filepath.Join(root, "p"), filepath.Join(root, "other"), filepath.Join(root, "broken")
	named, empty := filepath.Join(root, "named.env"), filepath.Join(root, "empty")
	for name, content := range map[string]string{
		filepath.Join(project, ".ghosthand.env"): settings, filepath.Join(other, ".ghosthand.env"): settings, named: settings,
		filepath.Join(broken, ".ghosthand.env"): settings + "SSH_PORT=x\n", filepath.Join(project, "a", "b", "x"): "", filepath.Join(empty, "x"): "",
	} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(name), 0o700), os.WriteFile(name, []byte(content), 0o600)); err != nil {
			t.Fatal(err)
		}
	}
	store := func(projectDir, envFile, text string) (id, file string) {
		t.Helper()
		dir, err := ipc.OutputCacheDir(projectDir, envFile)
		if err != nil {
			t.Fatal(err)
		}
		stdout, stderr := ops.NewPagedOutputBuffer(100), ops.NewPagedOutputBuffer(100)
		stdout.Append(text, true)
		stderr.Append("warning", true)
		id = ops.NewOutputCache(dir).Store(stdout, stderr)
		return id, filepath.Join(dir, id+".json")
	}
	text := strings.Repeat("中<&>\n", 100)
	id, _ := store(project, "", text)
	namedID, _ := store("", named, "from named\n")
	corruptID, corrupt := store(project, "", "x")
	expiredID, expired := store(project, "", "x")
	if err := os.WriteFile(corrupt, []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(expired)
	if err != nil {
		t.Fatal(err)
	}
	data = regexp.MustCompile(`"created_at": ?[0-9.e+]+`).ReplaceAll(data, []byte(`"created_at":1000.5`))
	if err := os.WriteFile(expired, data, 0o600); err != nil {
		t.Fatal(err)
	}

	nested := filepath.Join(project, "a", "b")
	got := execute(t, nested, env, "", goCLI, "output", id, "--json", "--offset", "5", "--length", "10")
	var page map[string]any
	if err := json.Unmarshal([]byte(got.stdout), &page); err != nil || got.exit != exitOK || got.stderr != "" {
		t.Fatalf("%v, %+v", err, got)
	}
	requestID, _ := page["request_id"].(string)
	if len(requestID) != 12 || page["target"] != "dev@box:22" || page["output_id"] != id || page["content"] != "中<&>\n中<&>\n" ||
		page["offset"] != 5.0 || page["next_offset"] != 15.0 || page["total_chars"] != 500.0 {
		t.Errorf("got %v", page)
	}
	if got := execute(t, project, env, "", goCLI, "output", id, "--json"); got.exit != exitOK || !strings.Contains(got.stdout, `"page_limit": 8000`) {
		t.Errorf("the default page size: %+v", got)
	}
	if got := execute(t, project, env, "", goCLI, "output", id); got.exit != exitOK || !strings.Contains(got.stdout, text) {
		t.Errorf("as text: %+v", got)
	}
	byLength := execute(t, project, env, "", goCLI, "output", id, "--length", "10")
	if got := execute(t, project, env, "", goCLI, "output", id, "--max-chars", "10"); got != byLength || got.exit != exitOK || !strings.Contains(got.stdout, "next_offset=10 ") {
		t.Errorf("--max-chars: %+v, but --length: %+v", got, byLength)
	}
	omitted := execute(t, project, env, "", goCLI, "output", id, "--omitted-only")
	if omitted.exit != exitOK || strings.Contains(omitted.stdout, text) || !strings.Contains(omitted.stdout, "offset=25 ") || !strings.Contains(omitted.stdout, " omitted_only=true]") {
		t.Errorf("omitted part: %+v", omitted)
	}
	if got := execute(t, project, env, "", goCLI, "output", id, "--stream", "stderr"); got.exit != exitOK || !strings.Contains(got.stdout, "\nwarning\n") {
		t.Errorf("stderr: %+v", got)
	}
	if got := execute(t, empty, env, "", goCLI, "--env-file", named, "output", namedID); got.exit != exitOK || !strings.Contains(got.stdout, "\nfrom named\n") {
		t.Errorf("--env-file: %+v", got)
	}

	for name, tc := range map[string]struct {
		dir, id, code string
		target        any
		args          []string
	}{
		"another project": {other, id, errs.OutputNotFound, "dev@box:22", nil},
		"named file only": {project, namedID, errs.OutputNotFound, "dev@box:22", nil},
		"missing":         {project, strings.Repeat("0", 32), errs.OutputNotFound, "dev@box:22", nil},
		"malformed":       {project, "../x", errs.OutputNotFound, "dev@box:22", nil},
		"corrupt":         {project, corruptID, errs.OutputNotFound, "dev@box:22", nil},
		"expired":         {project, expiredID, errs.OutputNotFound, "dev@box:22", nil},
		"range":           {project, id, errs.InvalidArgument, "dev@box:22", []string{"--length", "0"}},
		"no settings":     {empty, id, errs.ConfigMissing, nil, nil},
		"bad settings":    {broken, id, errs.ConfigInvalid, nil, nil},
		"no env file":     {project, id, errs.ConfigMissing, nil, []string{"--env-file", filepath.Join(root, "gone.env")}},
	} {
		got := execute(t, tc.dir, env, "", goCLI, append([]string{"output", tc.id, "--json"}, tc.args...)...)
		var failure struct {
			Code    string `json:"error_code"`
			Details map[string]any
		}
		if err := json.Unmarshal([]byte(got.stderr), &failure); err != nil || got.exit != exitFailure || got.stdout != "" || failure.Code != tc.code {
			t.Errorf("%s: %+v, want %s", name, got, tc.code)
			continue
		}
		target, ok := failure.Details["target"]
		if requestID, _ := failure.Details["request_id"].(string); !ok || target != tc.target || len(requestID) != 12 || failure.Details["output_id"] != tc.id {
			t.Errorf("%s: details %v", name, failure.Details)
		}
	}
	// A selection that is invalid by itself fails before there is a request, like it does for all commands.
	for _, tc := range [][2]string{
		{"-C", filepath.Join(root, "gone")}, {"-C", named}, {"-C", " "}, {"--env-file", " "},
	} {
		got := execute(t, project, env, "", goCLI, tc[0], tc[1], "output", id, "--json")
		online := execute(t, project, env, "", goCLI, tc[0], tc[1], "ls", "--json")
		if got != online || got.exit != exitFailure || !strings.Contains(got.stderr, `"INVALID_ARGUMENT"`) || !strings.Contains(got.stderr, `"details": {}`) {
			t.Errorf("%q: %+v, but ls: %+v", tc, got, online)
		}
	}
	if _, err := os.Stat(expired); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the expired file still exists: %v", err)
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 1 {
		t.Errorf("only the outputs may be in the state directory: %v, %v", entries, err)
	}
}
