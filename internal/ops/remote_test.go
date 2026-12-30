package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/ssh"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// remote is a project on an in-process SSH server with the root /srv/app.
type remote struct {
	*sshtest.Server
	*Project
	outputDir string
	// Answers of the commands; nil means that the command fails.
	info   func(cmd *sshtest.Command) int
	stat   func(cmd *sshtest.Command) int
	search func(cmd *sshtest.Command) int // Runs after the handshake.
	exec   func(cmd *sshtest.Command) int // Runs after the handshake.
	cancel func(cmd *sshtest.Command) int // Ends a process group.
	job    func(cmd *sshtest.Command) int // Runs the job helper.
	sudo   func(cmd *sshtest.Command) int // Plays sudo and the gate.
	// Steps of a sync.
	manifest, bundle, chown func(cmd *sshtest.Command) int
}

func newRemote(t *testing.T, change func(*config.Settings)) *remote {
	t.Helper()
	r := &remote{Server: sshtest.Start(t)}
	r.FS.Dir("/srv/app")
	r.Server.Exec = func(cmd *sshtest.Command) int {
		var answer func(*sshtest.Command) int
		switch {
		case strings.Contains(cmd.Line, "GH-READY-"):
			answer = r.sudo
		case strings.Contains(cmd.Line, "root_exists="):
			answer = r.info
		case strings.Contains(cmd.Line, "GHOSTHAND_PATTERN"):
			if !cmd.Handshake() {
				return 125
			}
			answer = r.search
		case strings.Contains(cmd.Line, "zlib.decompress("):
			answer = r.bundle
		case strings.Contains(cmd.Line, "xargs -0 chown"):
			answer = r.chown
		case strings.Contains(cmd.Line, "exec(base64.b64decode("):
			answer = r.manifest
		case strings.Contains(cmd.Line, "sha256sum"), strings.Contains(cmd.Line, "GH_USER="):
			answer = r.stat
		case cmd.Line == jobHelperCommand():
			answer = r.job
		case cmd.Line == BuildCancelGroupCommand(4321, ""):
			answer = r.cancel
		case strings.Contains(cmd.Line, "gh_run"):
			if !cmd.Handshake() {
				return 125
			}
			if marker := markerRE.FindString(cmd.Line); marker != "" {
				_, _ = io.WriteString(cmd.Stderr, marker+"\n")
			}
			answer = r.exec
		}
		if answer == nil {
			return 1
		}
		return answer(cmd)
	}
	settings := &config.Settings{
		Host: "127.0.0.1", User: sshtest.User, Port: r.Port, KnownHosts: r.KnownHosts, Root: "/srv/app",
		OutputLimit: 12_000, MaxConcurrentExec: 4, Mode: config.ModeRemoteWorkspace,
	}
	if change != nil {
		change(settings)
	}
	r.outputDir = newCacheDir(t)
	r.Project = NewProject(settings, backend.NewManager(ssh.NewOpener(settings)), false, r.outputDir)
	t.Cleanup(func() { _ = r.Project.Close() })
	return r
}

// reply returns an answer that prints fixed text.
func reply(stdout string, status int) func(*sshtest.Command) int {
	return func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, stdout)
		return status
	}
}

func infoOutput(change map[string]string) string {
	values := map[string]string{
		"hostname": "box", "user": "dev", "uid": "1000", "gid": "100", "os_pretty": `"Test \"OS\" 1"`, "kernel": "Linux 6.1 x86_64",
		"shell": "/bin/bash", "root_exists": "1", "root_writable": "1",
		"tool_rg": "1", "tool_git": "0", "tool_grep": "1", "tool_python3": "1", "tool_sudo": "0",
	}
	var out strings.Builder
	for _, key := range infoKeys {
		if value, ok := change[key]; ok {
			values[key] = value
		}
		fmt.Fprintf(&out, "%s=%s\x00", key, values[key])
	}
	return out.String()
}

// fields returns the JSON object that a client receives.
func fields(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantKeys(t *testing.T, value any, want ...string) {
	t.Helper()
	var got []string
	for key := range fields(t, value) {
		got = append(got, key)
	}
	want = append(want, "request_id", "target", "path")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("JSON fields:\n got %q\nwant %q", got, want)
	}
}

// toJSON prints a value for comparison, including what pointers point to.
func toJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// wantError checks code, path, and the rest of the envelope of an error.
func wantError(t *testing.T, name string, err error, code, path string) {
	t.Helper()
	public, ok := errs.As(err)
	if !ok || public.ErrorCode != code || public.Details["path"] != path {
		t.Errorf("%s: got %v %+v, want %s for path %q", name, err, public, code, path)
		return
	}
	id, _ := public.Details["request_id"].(string)
	if target, _ := public.Details["target"].(string); !regexp.MustCompile(`^[0-9a-f]{12}$`).MatchString(id) || target == "" {
		t.Errorf("%s: incomplete envelope %v", name, public.Details)
	}
}

func intp(n int) *int { return &n }

// readOnlyCalls runs every operation on the file a.txt or the project root.
func (r *remote) readOnlyCalls() map[string]func(context.Context) (any, error) {
	return map[string]func(context.Context) (any, error){
		"info": func(ctx context.Context) (any, error) { return r.Info(ctx) },
		"ls":   func(ctx context.Context) (any, error) { return r.List(ctx, ".", 100) },
		"stat": func(ctx context.Context) (any, error) { return r.Stat(ctx, "a.txt", true) },
		"search": func(ctx context.Context) (any, error) {
			return r.Search(ctx, SearchRequest{Pattern: "x", SubPath: ".", MaxResults: 5})
		},
		"read": func(ctx context.Context) (any, error) { return r.Read(ctx, ReadRequest{Path: "a.txt", StartLine: 1}) },
		"tail": func(ctx context.Context) (any, error) {
			return r.Read(ctx, ReadRequest{Path: "a.txt", StartLine: 1, TailLines: intp(1)})
		},
		"read_files": func(ctx context.Context) (any, error) {
			return r.ReadFiles(ctx, []FileRange{{Path: "a.txt"}, {Path: "a.txt"}}, nil)
		},
	}
}

// intercept calls hook at a point in the middle of every operation.
func (r *remote) intercept(hook func()) {
	r.FS.File("/srv/app/a.txt", "x\n")
	r.FS.OnRead = func(string, int64) error { hook(); return nil }
	r.FS.OnRealpath = func(name string) error {
		if name == "/srv/app/a.txt" || name == "/srv/app" && r.sessions.Current() != nil {
			hook()
		}
		return nil
	}
	answer := func(output string, status int) func(*sshtest.Command) int {
		return func(cmd *sshtest.Command) int { hook(); return reply(output, status)(cmd) }
	}
	r.info, r.search = answer(infoOutput(nil), 0), answer("./a.txt\x001:x\n", 0)
	r.stat = answer("GH_USER=dev\nGH_GROUP=dev\n"+strings.Repeat("ab", 32)+"  -\n", 0)
}

func TestReadOnlyOperationsReconnectOnce(t *testing.T) {
	r := newRemote(t, nil)
	var drops atomic.Int32
	r.intercept(func() {
		if drops.Add(-1) >= 0 {
			r.Drop()
			time.Sleep(20 * time.Millisecond) // Nothing may arrive before the client notices.
		}
	})
	for name, call := range r.readOnlyCalls() {
		if _, err := r.List(t.Context(), ".", 1); err != nil { // Connects.
			t.Fatal(err)
		}
		before := r.Accepted()
		drops.Store(1)
		if _, err := call(t.Context()); err != nil || r.Accepted() != before+1 {
			t.Errorf("%s after a lost connection: %v, %d reconnects", name, err, r.Accepted()-before)
		}
		drops.Store(1000)
		_, err := call(t.Context())
		if !errs.IsCode(err, errs.ConnectionFailed) {
			t.Errorf("%s without a stable connection: %v", name, err)
		}
		drops.Store(0)
	}
}

func TestReadOnlyOperationsCancel(t *testing.T) {
	r := newRemote(t, nil)
	started, release := make(chan struct{}, 100), make(chan struct{})
	var blocking atomic.Bool
	r.intercept(func() {
		if blocking.Load() {
			started <- struct{}{}
			<-release
		}
	})
	defer close(release)
	for name, call := range r.readOnlyCalls() {
		blocking.Store(false)
		_ = r.Project.Close() // The previous SFTP channel may still be blocked.
		if _, err := r.List(t.Context(), ".", 1); err != nil {
			t.Fatal(err)
		}
		for len(started) > 0 {
			<-started
		}
		blocking.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := call(ctx)
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("%s finished without blocking: %v", name, err)
		}
		cancel()
		select {
		case err := <-done:
			if _, structured := errs.As(err); structured || !errors.Is(err, context.Canceled) {
				t.Errorf("%s: a cancellation became %v", name, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s ignores the cancellation", name)
		}
	}
}

func TestCanceledFileReadStopsWaiting(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a.txt", "x\n")
	started, release := make(chan struct{}, 10), make(chan struct{})
	defer close(release)
	r.FS.OnRead = func(string, int64) error { started <- struct{}{}; <-release; return nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { <-started; cancel() }()
	if _, err := r.Read(ctx, ReadRequest{Path: "a.txt", StartLine: 1}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestReadPathPolicy(t *testing.T) {
	build := func(change func(*config.Settings)) *remote {
		r := newRemote(t, change)
		r.FS.File("/srv/app/in/a.txt", "x\n")
		r.FS.File("/data/b.txt", "x\n")
		r.FS.File("/data2/c.txt", "x\n")
		r.FS.File("/srv/app2/d.txt", "x\n")
		r.FS.Symlink("/srv/app/out", "/data")
		r.FS.Symlink("/srv/app/sibling", "../app2")
		r.FS.Symlink("/srv/app/inner", "in")
		r.FS.Symlink("/mnt/data", "/data")
		r.FS.Symlink("/data/escape", "/data2")
		r.stat = reply("GH_USER=dev\nGH_GROUP=dev\n"+strings.Repeat("ab", 32)+"  -\n", 0)
		r.search = reply("", 1)
		return r
	}
	const outside, invalid = errs.PathOutsideRoot, errs.InvalidArgument
	type testCase struct{ path, want string } // A canonical path or an error code.
	for name, group := range map[string]struct {
		change func(*config.Settings)
		cases  []testCase
	}{
		"unrestricted": {nil, []testCase{
			{"in/a.txt", "/srv/app/in/a.txt"}, {"./in//a.txt", "/srv/app/in/a.txt"}, {"inner/a.txt", "/srv/app/in/a.txt"},
			{"/data/b.txt", "/data/b.txt"}, {"/mnt/data/b.txt", "/data/b.txt"}, {"/data/escape/c.txt", "/data2/c.txt"},
			{"out/b.txt", outside}, {"sibling/d.txt", outside}, {"../app2/d.txt", outside}, {"in/../in/a.txt", outside},
			{"/data/../data2/c.txt", outside}, {"", invalid}, {"a\x00", invalid}, {`in\a.txt`, invalid}, {"gone.txt", errs.PathNotFound},
		}},
		"root only": {func(s *config.Settings) { s.RestrictToRoot = true }, []testCase{
			{"in/a.txt", "/srv/app/in/a.txt"}, {"/srv/app/in/a.txt", outside}, {"/data/b.txt", outside}, {"out/b.txt", outside},
		}},
		"extra roots": {func(s *config.Settings) {
			s.ReadonlyRoots, s.WritableRoots = []string{"/absent/x", "/mnt/data"}, []string{"/srv/app2"}
		}, []testCase{
			{"in/a.txt", "/srv/app/in/a.txt"}, {"/data/b.txt", "/data/b.txt"}, {"/mnt/data/b.txt", "/data/b.txt"},
			{"/srv/app2/d.txt", "/srv/app2/d.txt"}, {"/data2/c.txt", outside}, {"/data/escape/c.txt", outside},
			{"/srv/app/in/a.txt", outside}, {"out/b.txt", outside},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := build(group.change)
			for _, tc := range group.cases {
				check := func(op string, env *Envelope, err error) {
					t.Helper()
					if err != nil {
						if !errs.IsCode(err, tc.want) {
							t.Errorf("%s %q: got %v, want %s", op, tc.path, err, tc.want)
						}
					} else if env.Path != tc.want {
						t.Errorf("%s %q: got %s, want %s", op, tc.path, env.Path, tc.want)
					}
				}
				if got, err := r.Read(t.Context(), ReadRequest{Path: tc.path, StartLine: 1}); err != nil {
					check("read", nil, err)
				} else {
					check("read", got.Envelope, nil)
				}
				if got, err := r.Stat(t.Context(), tc.path, true); err != nil {
					check("stat", nil, err)
				} else {
					check("stat", got.Envelope, nil)
				}
				if got, err := r.Search(t.Context(), SearchRequest{Pattern: "x", SubPath: tc.path, MaxResults: 1}); err != nil {
					check("search", nil, err)
				} else {
					check("search", got.Envelope, nil)
				}
				if _, err := r.List(t.Context(), tc.path, 10); err != nil {
					wantList := tc.want
					if strings.HasPrefix(tc.want, "/") {
						wantList = errs.NotADirectory
					}
					if !errs.IsCode(err, wantList) {
						t.Errorf("ls %q: got %v, want %s", tc.path, err, wantList)
					}
				} else {
					t.Errorf("ls %q unexpectedly succeeded on file", tc.path)
				}
				files, err := r.ReadFiles(t.Context(), []FileRange{{Path: "in/a.txt"}, {Path: tc.path}}, nil)
				if err != nil { // Rejected before anything was read.
					check("read_files", nil, err)
				} else if failure, ok := files.Files[1].(*fileFailure); ok {
					check("read_files", nil, errs.New(failure.ErrorCode, ""))
				} else {
					check("read_files", &Envelope{Path: files.Files[1].(*fileSuccess).Path}, nil)
				}
			}
			for _, opened := range r.FS.Opened() {
				if !slices.ContainsFunc(group.cases, func(tc testCase) bool { return tc.want == opened }) {
					t.Errorf("%s was opened", opened)
				}
			}
			if name == "unrestricted" {
				if got, err := r.List(t.Context(), "/", 10); err != nil || got.Path != "/" {
					t.Errorf(`ls "/": %v, %+v`, err, got)
				}
				if got, err := r.Stat(t.Context(), "/", false); err != nil || got.Path != "/" || got.Type != "directory" {
					t.Errorf(`stat "/": %v, %+v`, err, got)
				}
				if got, err := r.Search(t.Context(), SearchRequest{Pattern: "x", SubPath: "/", MaxResults: 1}); err != nil || got.Path != "/" {
					t.Errorf(`search "/": %v, %+v`, err, got)
				}
			}
		})
	}
}

func TestInvalidRequestsDoNotConnect(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.RestrictToRoot = true })
	read := func(req ReadRequest) error { _, err := r.Read(t.Context(), req); return err }
	list := func(path string, n int) error { _, err := r.List(t.Context(), path, n); return err }
	files := func(maxChars *int, items ...FileRange) error {
		_, err := r.ReadFiles(t.Context(), items, maxChars)
		return err
	}
	search := func(req SearchRequest) error { _, err := r.Search(t.Context(), req); return err }
	for name, tc := range map[string]struct {
		err        error
		code, path string
		fields     string
	}{
		"ls 0":             {list(".", 0), errs.InvalidArgument, ".", ""},
		"ls 501":           {list(".", 501), errs.InvalidArgument, ".", ""},
		"ls absolute":      {list("/etc", 1), errs.PathOutsideRoot, "/etc", ""},
		"start 0":          {read(ReadRequest{Path: "a"}), errs.InvalidArgument, "a", ""},
		"end before start": {read(ReadRequest{Path: "a", StartLine: 5, EndLine: intp(4)}), errs.InvalidArgument, "a", ""},
		"max_chars":        {read(ReadRequest{Path: "a", StartLine: 1, MaxChars: intp(99)}), errs.InvalidArgument, "a", "[max_chars]"},
		"both tails":       {read(ReadRequest{Path: "a", StartLine: 1, TailLines: intp(1), TailBytes: intp(1)}), errs.InvalidArgument, "a", ""},
		"tail and start":   {read(ReadRequest{Path: "a", StartLine: 2, TailLines: intp(1)}), errs.InvalidArgument, "a", ""},
		"tail and end":     {read(ReadRequest{Path: "a", StartLine: 1, EndLine: intp(3), TailBytes: intp(1)}), errs.InvalidArgument, "a", ""},
		"tail_lines 0":     {read(ReadRequest{Path: "a", StartLine: 1, TailLines: intp(0)}), errs.InvalidArgument, "a", ""},
		"tail_lines max":   {read(ReadRequest{Path: "a", StartLine: 1, TailLines: intp(maxTailLines + 1)}), errs.InvalidArgument, "a", ""},
		"tail_bytes 0":     {read(ReadRequest{Path: "a", StartLine: 1, TailBytes: intp(0)}), errs.InvalidArgument, "a", ""},
		"tail_bytes max":   {read(ReadRequest{Path: "a", StartLine: 1, TailBytes: intp(maxTailBytes + 1)}), errs.InvalidArgument, "a", ""},
		"no files":         {files(nil), errs.InvalidArgument, ".", "[files]"},
		"21 files":         {files(nil, make([]FileRange, 21)...), errs.InvalidArgument, "", "[files]"},
		"second file":      {files(nil, FileRange{Path: "a"}, FileRange{Path: "../b"}), errs.PathOutsideRoot, "../b", ""},
		"second range":     {files(nil, FileRange{Path: "a"}, FileRange{Path: "b", StartLine: intp(3), EndLine: intp(2)}), errs.InvalidArgument, "b", "[files]"},
		"files max_chars":  {files(intp(1), FileRange{Path: "a"}), errs.InvalidArgument, "a", "[max_chars]"},
		"empty pattern":    {search(SearchRequest{SubPath: ".", MaxResults: 1}), errs.InvalidArgument, ".", ""},
		"two lines":        {search(SearchRequest{SubPath: ".", Pattern: "a\nb", MaxResults: 1}), errs.InvalidArgument, ".", ""},
		"no results":       {search(SearchRequest{SubPath: ".", Pattern: "a"}), errs.InvalidArgument, ".", ""},
		"empty paths":      {search(SearchRequest{SubPath: ".", Paths: []string{}, Pattern: "a", MaxResults: 1}), errs.InvalidArgument, ".", "[paths]"},
		"paths, sub_path":  {search(SearchRequest{SubPath: "x", Paths: []string{"a"}, Pattern: "a", MaxResults: 1}), errs.InvalidArgument, "a", "[sub_path paths]"},
		"second path":      {search(SearchRequest{SubPath: ".", Paths: []string{"a", ""}, Pattern: "a", MaxResults: 1}), errs.InvalidArgument, "", ""},
		"glob !":           {search(SearchRequest{SubPath: ".", Pattern: "a", MaxResults: 1, Globs: []string{"!"}}), errs.InvalidArgument, ".", "[globs]"},
		"glob ..":          {search(SearchRequest{SubPath: ".", Pattern: "a", MaxResults: 1, Globs: []string{"!/../x"}}), errs.InvalidArgument, ".", "[globs]"},
	} {
		wantError(t, name, tc.err, tc.code, tc.path)
		if public, ok := errs.As(tc.err); ok && tc.fields != "" && fmt.Sprint(public.Details["fields"]) != tc.fields {
			t.Errorf("%s: fields %v", name, public.Details["fields"])
		}
	}
	if r.Accepted() != 0 {
		t.Errorf("%d connections", r.Accepted())
	}
}

func TestList(t *testing.T) {
	r := newRemote(t, nil)
	for _, name := range []string{"b.txt", "A.txt", "a.txt", "Zeta/x", "alpha/x", "sub/中 文.txt", ".hidden", "<&>"} {
		r.FS.File("/srv/app/"+name, "12345")
	}
	r.FS.Symlink("/srv/app/link", "sub")
	r.FS.Add("/srv/app/pipe", sshtest.Node{Mode: os.ModeNamedPipe | 0o600})
	r.FS.File("/srv/app/bad\xff", "")
	r.FS.File(`/srv/app/back\slash`, "")
	got, err := r.List(t.Context(), ".", 100)
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "entries", "truncated", "skipped_entries")
	var lines []string
	for _, entry := range got.Entries {
		lines = append(lines, entry.Type+" "+entry.Path)
	}
	want := []string{"directory alpha", "directory sub", "directory Zeta", "file .hidden", "file <&>", "file A.txt", "file a.txt",
		"file b.txt", "symlink link", "other pipe"}
	if !slices.Equal(lines, want) || got.Truncated || got.SkippedEntries != 2 || got.Path != "/srv/app" || *got.Entries[5].Size != 5 {
		t.Errorf("got %q, %+v", lines, got)
	}
	if got, err = r.List(t.Context(), "sub", 1); err != nil || got.Entries[0].Path != "sub/中 文.txt" || got.Truncated {
		t.Errorf("subdirectory: %v, %+v", err, got)
	}
	if got, err = r.List(t.Context(), "/srv/app/sub", 1); err != nil || got.Entries[0].Path != "/srv/app/sub/中 文.txt" {
		t.Errorf("absolute: %v, %+v", err, got)
	}
	if got, err = r.List(t.Context(), ".", 3); err != nil || len(got.Entries) != 3 || !got.Truncated || got.Entries[2].Path != "Zeta" {
		t.Errorf("limited: %v, %+v", err, got)
	}
	r.FS.Dir("/srv/app/empty")
	if got, err = r.List(t.Context(), "empty", 3); err != nil || !strings.HasPrefix(toJSON(got), `{"entries":[],"truncated":false,`) {
		t.Errorf("empty: %v, %s", err, toJSON(got))
	}
	r.FS.Add("/srv/app/secret", sshtest.Node{Mode: os.ModeDir})
	for path, code := range map[string]string{
		"a.txt": errs.NotADirectory, "gone": errs.PathNotFound, "gone/x": errs.PathNotFound, "secret": errs.PermissionDenied,
	} {
		_, err := r.List(t.Context(), path, 10)
		wantError(t, path, err, code, "/srv/app/"+path)
	}
}

func TestListScansBeyondTheLimit(t *testing.T) {
	r := newRemote(t, nil)
	for i := range listScanMin {
		r.FS.File(fmt.Sprintf("/srv/app/d/%04d", i), "")
	}
	got, err := r.List(t.Context(), "d", 2)
	if err != nil || !got.Truncated || got.Entries[0].Path != "d/0000" || got.Entries[1].Path != "d/0001" {
		t.Errorf("%v, %+v", err, got)
	}
	r.FS.File("/srv/app/d/one more", "")
	if got, err = r.List(t.Context(), "d", 500); err != nil || !got.Truncated || len(got.Entries) != 500 {
		t.Errorf("%v, %+v", err, got)
	}
}

func TestInfo(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.TargetName = "box one" })
	r.info = func(cmd *sshtest.Command) int {
		if input, _ := io.ReadAll(cmd.Stdin); len(input) != 0 {
			return 1
		}
		return reply(infoOutput(nil), 0)(cmd)
	}
	got, err := r.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "transport", "mode", "mode_explicit", "configured_root", "root", "root_exists", "root_writable",
		"restrict_to_root", "readonly_roots", "writable_roots", "sudo_enabled", "output_limit", "hostname", "user", "uid", "gid",
		"is_root", "os", "kernel", "shell", "tools")
	text := toJSON(got)
	for _, want := range []string{
		`"target":"box one","path":"/srv/app"`, `"transport":"ssh"`, `"readonly_roots":[],"writable_roots":[]`, `"uid":1000,"gid":100,"is_root":false`,
		`"os":"Test \"OS\" 1 (Linux 6.1 x86_64)"`, `"tools":{"rg":true,"git":false,"grep":true,"python3":true,"sudo":false}`,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s is missing in %s", want, text)
		}
	}
	if commands := r.Commands(); len(commands) != 1 || commands[0] != buildInfoCommand("/srv/app", "") {
		t.Errorf("commands %q", commands)
	}
	r.info = reply(infoOutput(map[string]string{"uid": "0", "gid": "x", "os_pretty": "", "root_writable": "0"}), 0)
	if got, err = r.Info(t.Context()); err != nil || !got.IsRoot || got.GID != nil || got.OS != "Linux 6.1 x86_64" || got.RootWritable {
		t.Errorf("%v, %s", err, toJSON(got))
	}

	valid := infoOutput(nil)
	r.info = reply(valid+"extra=1\x00", 0)
	if got, err = r.Info(t.Context()); err != nil || got.Hostname != "box" {
		t.Errorf("unknown key should be ignored: %v, %s", err, toJSON(got))
	}
	for name, answer := range map[string]func(*sshtest.Command) int{
		"exit code":     reply(valid, 1),
		"no status":     reply(valid, sshtest.NoStatus),
		"missing key":   reply(strings.Replace(valid, "tool_sudo=0\x00", "", 1), 0),
		"duplicate key": reply(valid+"user=root\x00", 0),
		"banner":        reply("Welcome!\n"+valid, 0),
		"too long":      reply(valid+strings.Repeat(" ", infoOutputLimit), 0),
		"nothing":       reply("", 0),
	} {
		r.info = answer
		_, err := r.Info(t.Context())
		wantError(t, name, err, errs.IOError, "/srv/app")
	}
}

func TestInfoForWSL(t *testing.T) {
	probe, err := parseInfoProbe(infoOutput(map[string]string{"user": "", "uid": ""}))
	if err != nil {
		t.Fatal(err)
	}
	p := NewProject(&config.Settings{WSLDistro: "*", Root: "/w", ReadonlyRoots: []string{"/r"}}, nil, true, "")
	got := p.describe(&Envelope{Path: "/w"}, probe, &backend.WSLInfo{Distro: "Debian", User: "root", UID: 0})
	if got.Transport != "wsl" || got.WSLDistro != "Debian" || got.User != "root" || *got.UID != 0 || !got.IsRoot || !got.SudoEnabled ||
		!got.RestrictToRoot || !slices.Equal(got.ReadonlyRoots, []string{"/r"}) {
		t.Errorf("%s", toJSON(got))
	}
	if got = p.describe(&Envelope{}, probe, &backend.WSLInfo{UID: -1}); got.UID != nil || got.IsRoot {
		t.Errorf("unknown user: %s", toJSON(got))
	}
}

func TestInfoValues(t *testing.T) {
	for text, want := range map[string]string{
		"": "null", "0": "0", "4294967295": "4294967295", "-1": "null", "1a": "null", "１": "null", strings.Repeat("9", 21): "null",
	} {
		if got := toJSON(parseID(text)); got != want {
			t.Errorf("parseID(%q) = %s", text, got)
		}
	}
	for text, want := range map[string]string{
		`"a \"b\" \$c \\ \d"`: `a "b" $c \ \d`, `'a \"b'`: `a \"b`, `plain `: "plain", `"`: `"`, `" x "`: "x", `"a'`: `"a'`,
	} {
		if got := unquoteOSRelease(text); got != want {
			t.Errorf("unquoteOSRelease(%q) = %q", text, got)
		}
	}
}

func TestOpsTargetHint(t *testing.T) {
	project := func(files ...string) *config.Settings {
		dir := t.TempDir()
		for _, name := range files {
			var err error
			if file, isFile := strings.CutSuffix(name, "!"); isFile {
				err = os.WriteFile(dir+"/"+file, nil, 0o600)
			} else {
				err = os.Mkdir(dir+"/"+name, 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		return &config.Settings{Mode: config.ModeRemoteWorkspace, ProjectDir: dir}
	}
	const inRoot, elsewhere = "with root=/ in a local repository", "in a directory with local project files"
	explicit, ops, custom := project("go.mod!"), project("go.mod!"), project("go.mod!")
	explicit.ModeExplicit, ops.Mode, custom.EnvFile = true, config.ModeOpsTarget, "/x/prod.env"
	for name, tc := range map[string]struct {
		cfg        *config.Settings
		root, want string
	}{
		"empty": {project(), "/", ""}, "git": {project(".git"), "/", inRoot}, "worktree": {project(".git!"), "/", inRoot},
		"src": {project("src"), "/", inRoot}, "src file": {project("src!"), "/", ""}, "manifest": {project("go.mod!"), "/", inRoot},
		"manifest dir": {project("go.mod"), "/", ""}, "git below": {project(".git", "src"), "/srv", ""},
		"manifest below": {project("package.json!"), "/srv", elsewhere}, "explicit": {explicit, "/", ""}, "ops": {ops, "/", ""},
		"env file": {custom, "/", "GHOSTHAND_MODE=ops-target in prod.env"}, "no dir": {&config.Settings{Mode: config.ModeRemoteWorkspace}, "/", ""},
	} {
		got := opsTargetHint(tc.cfg, tc.root)
		if !strings.Contains(got, tc.want) || (got == "") != (tc.want == "") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestTargetInEnvelope(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.Port = 1 }) // Nothing listens there.
	if target, connected := r.Target(); connected || target != "dev@127.0.0.1:1" {
		t.Errorf("%s, %v", target, connected)
	}
	_, err := r.List(t.Context(), "x", 10)
	wantError(t, "refused", err, errs.ConnectionFailed, "x")
}

func TestErrorDetailsTakePrecedence(t *testing.T) {
	p := NewProject(&config.Settings{Host: "h", User: "u", Port: 22}, nil, false, "")
	env := &Envelope{RequestID: "id", Target: "t", Path: "p", Paths: []string{"q"}}
	original := errs.WithDetails("CODE", "text", map[string]any{"path": "special", "more": 1})
	err := error(original)
	p.explain(env, &err)
	if got := toJSON(err); got != `{"error_code":"CODE","message":"text","details":{"more":1,"path":"special","paths":["q"],"request_id":"id","target":"t"}}` {
		t.Errorf("%s", got)
	}
	if len(original.Details) != 2 {
		t.Error("the original error was changed")
	}
	err = backend.Wrap(backend.ErrConnectionLost, context.Canceled)
	if p.explain(env, &err); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}
