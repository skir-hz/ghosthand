package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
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
	} {
		got := runLocal(t, t.Context(), nil, tc.args...)
		if got.exit != tc.exit || !strings.Contains(got.stderr, tc.want) {
			t.Errorf("%q: %+v, want exit %d with %q", tc.args, got, tc.exit, tc.want)
		}
	}
}

func TestUnimplementedCommandsParseFully(t *testing.T) {
	for _, line := range []string{
		"init ssh . --host h --user u --root /srv --known-hosts k --workspace-mode ops-target --force --no-agents --no-gitignore --env-only",
		"init ssh --alias a --skip-existing --with-skill", "init wsl dir --distro * --user u --root /r --workspace-mode remote-workspace",
		"install --with-skill --force --json", "uninstall --json", "skill install --force -g", "skill install --project --force",
		"skill status --project dir --json", "skill uninstall --dir d", "config open", "update --check", "update --with-skill --force", "update --no-skill",
	} {
		got := runLocal(t, t.Context(), nil, strings.Fields(line)...)
		if got.exit != exitFailure || got.stdout != "" || !strings.Contains(got.stderr, "NOT_IMPLEMENTED") {
			t.Errorf("%s: %+v", line, got)
		}
		if strings.Contains(line, "--json") {
			var payload map[string]any
			if err := json.Unmarshal([]byte(got.stderr), &payload); err != nil || payload["error_code"] != "NOT_IMPLEMENTED" {
				t.Errorf("%s: stderr is not a structured error: %v", line, err)
			}
		}
	}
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
	root, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real, logical := filepath.Join(root, "real"), filepath.Join(root, "ghosthand", "config.toml")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	symlink(t, real, filepath.Dir(logical))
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
