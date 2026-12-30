package ops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// wantOnlyKeys checks the names in a JSON object.
func wantOnlyKeys(t *testing.T, name string, value any, want ...string) {
	t.Helper()
	got := slices.Sorted(maps.Keys(fields(t, value)))
	if slices.Sort(want); !slices.Equal(got, want) {
		t.Errorf("%s: JSON fields:\n got %q\nwant %q", name, got, want)
	}
}

// wantDetails checks the code of an error, and that its details are exactly the envelope and want.
func wantDetails(t *testing.T, name string, err error, code string, want map[string]any) {
	t.Helper()
	public, ok := errs.As(err)
	if !ok || public.ErrorCode != code {
		t.Errorf("%s: got %v, want %s", name, err, code)
		return
	}
	details := maps.Clone(public.Details)
	id, _ := details["request_id"].(string)
	if target, _ := details["target"].(string); len(id) != 12 || !strings.HasPrefix(target, "dev@127.0.0.1") {
		t.Errorf("%s: incomplete envelope %v", name, details)
	}
	delete(details, "request_id")
	delete(details, "target")
	if toJSON(details) != toJSON(want) {
		t.Errorf("%s: details %s, want %s", name, toJSON(details), toJSON(want))
	}
}

func command(line string) ExecRequest { return ExecRequest{Command: line, CWD: ".", Timeout: 30} }

// launches counts the commands that were started by Exec.
func (r *remote) launches() (n int) {
	for _, line := range r.Commands() {
		if strings.Contains(line, "gh_run") {
			n++
		}
	}
	return n
}

// readAll follows the pages of a stream.
func readAll(t *testing.T, p *Project, req OutputRequest) string {
	t.Helper()
	var text strings.Builder
	for {
		page, err := p.Output(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		text.WriteString(page.Content)
		if page.NextOffset == nil {
			return text.String()
		}
		if *page.NextOffset <= page.Offset {
			t.Fatalf("no progress at %d", page.Offset)
		}
		req.Offset = *page.NextOffset
	}
}

func TestExecOutputCanBeContinued(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.Dir("/srv/app/子")
	var visible strings.Builder
	r.exec = func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, "progress 1%\rprogress 100%\npassword=hun")
		_, _ = io.WriteString(cmd.Stdout, "ter2\r\x1b[2Kdone\n")
		for i := range 5000 {
			_, _ = fmt.Fprintf(cmd.Stdout, "行 %d\n", i)
		}
		_, _ = io.WriteString(cmd.Stderr, "note")
		return 3
	}
	visible.WriteString("progress 100%\ndone\n")
	for i := range 5000 {
		_, _ = fmt.Fprintf(&visible, "行 %d\n", i)
	}
	full := []rune(visible.String())

	req := command("make")
	req.CWD = "子"
	got, err := r.Project.Exec(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	wantOnlyKeys(t, "truncated", got, "exit_code", "stdout", "stderr", "stdout_truncated", "stderr_truncated", "duration_ms", "timed_out",
		"process_state", "output_limit", "output_id", "stdout_total_chars", "stdout_cached_chars", "stdout_omitted_offset", "stdout_omitted_end",
		"request_id", "target", "cwd")
	if *got.ExitCode != 3 || got.CWD != "/srv/app/子" || got.Stderr != "note" || !got.StdoutTruncated || got.StderrTruncated ||
		*got.StdoutTotalChars != len(full) || *got.StdoutCachedChars != len(full) || !hexIDRE.MatchString(got.OutputID) {
		t.Errorf("got %s", toJSON(got)[:300])
	}
	start, end := *got.StdoutOmittedOffset, *got.StdoutOmittedEnd
	if want := string(full[:start]) + omissionMarker(end-start) + string(full[end:]); got.Stdout != want {
		t.Error("the omitted range does not match what is displayed")
	}

	offline := NewProject(r.settings, backend.NewManager(nil), false, r.outputDir) // Another process that cannot connect.
	for name, p := range map[string]*Project{"memory": r.Project, "disk": offline} {
		if text := readAll(t, p, OutputRequest{OutputID: got.OutputID, Stream: "stdout"}); text != string(full) {
			t.Errorf("%s: %d bytes of output, want %d", name, len(text), len(string(full)))
		}
		if text := readAll(t, p, OutputRequest{OutputID: got.OutputID, Stream: "stdout", OmittedOnly: true}); text != string(full[start:end]) {
			t.Errorf("%s: %d bytes were omitted, want %d", name, len(text), len(string(full[start:end])))
		}
		page, err := p.Output(t.Context(), OutputRequest{OutputID: got.OutputID, Stream: "stderr"})
		if err != nil || page.Content != "note" {
			t.Errorf("%s: %v, %+v", name, err, page)
		}
		wantOnlyKeys(t, name, page, "request_id", "target", "output_id", "stream", "offset", "content", "next_offset", "cached_chars", "total_chars", "page_limit")
	}
	data, err := os.ReadFile(filepath.Join(r.outputDir, got.OutputID+".json"))
	if err != nil || strings.Contains(string(data), "hun") || strings.Contains(string(data), "1%") {
		t.Errorf("the file must only have the filtered output: %v", err)
	}

	r.exec = func(cmd *sshtest.Command) int { _, _ = io.WriteString(cmd.Stdout, "ok"); return 0 }
	if got, err = r.Project.Exec(t.Context(), command("true")); err != nil {
		t.Fatal(err)
	}
	wantOnlyKeys(t, "complete", got, "exit_code", "stdout", "stderr", "stdout_truncated", "stderr_truncated", "duration_ms", "timed_out",
		"process_state", "output_limit", "request_id", "target", "cwd")
}

func TestExecDescribesEachTruncatedStream(t *testing.T) {
	r := newRemote(t, nil)
	r.exec = func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, "small")
		_, _ = io.WriteString(cmd.Stderr, "password=hunter2"+strings.Repeat("\n一二三四五六七八九", 25_000))
		return 0
	}
	req := command("x")
	req.MaxOutputChars = intp(100)
	got, err := r.Project.Exec(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	const total = len("password=[REDACTED]") + 250_000
	if got.StdoutTotalChars != nil || *got.StderrTotalChars != total || *got.StderrCachedChars != MaxOutputCaptureChars || got.OutputLimit != 100 {
		t.Errorf("got %s", toJSON(got))
	}
	// A zero offset is a value, not a missing one.
	req.MaxOutputChars = intp(100)
	r.exec = func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, "\n"+strings.Repeat("x", 500)+"\nend")
		return 0
	}
	if got, err = r.Project.Exec(t.Context(), req); err != nil || !strings.Contains(toJSON(got), `"stdout_omitted_offset":1,`) {
		t.Errorf("%v, %s", err, toJSON(got))
	}
}

func TestOutputErrors(t *testing.T) {
	r := newRemote(t, nil)
	id := storeText(r.outputs, "x")
	for name, tc := range map[string]struct {
		req    OutputRequest
		code   string
		fields []string
	}{
		"unknown":            {OutputRequest{OutputID: strings.Repeat("0", 32)}, errs.OutputNotFound, nil},
		"malformed":          {OutputRequest{OutputID: "../x"}, errs.OutputNotFound, nil},
		"negative offset":    {OutputRequest{OutputID: "bad", Offset: -1, Length: intp(0)}, errs.InvalidArgument, []string{"offset"}},
		"stream":             {OutputRequest{OutputID: id, Stream: "stdin"}, errs.InvalidArgument, []string{"stream"}},
		"length before ID":   {OutputRequest{OutputID: "bad", Length: intp(0)}, errs.InvalidArgument, []string{"length"}},
		"offset past output": {OutputRequest{OutputID: id, Offset: 1 << 62}, "", nil},
	} {
		tc.req.Stream = cmp.Or(tc.req.Stream, "stdout")
		page, err := r.Output(t.Context(), tc.req)
		if tc.code == "" {
			if err != nil || page.Content != "" || page.NextOffset != nil {
				t.Errorf("%s: %v, %+v", name, err, page)
			}
			continue
		}
		want := map[string]any{"output_id": tc.req.OutputID}
		if tc.fields != nil {
			want["fields"] = tc.fields
		}
		wantDetails(t, name, err, tc.code, want)
	}
	if r.Accepted() != 0 {
		t.Error("reading cached output must not connect")
	}
}

func TestExecErrors(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.CommandBlacklist = []*regexp.Regexp{regexp.MustCompile(`rm\s+-rf`)} })
	r.FS.File("/srv/app/file", "")
	r.FS.Symlink("/srv/app/out", "/etc")
	r.FS.Dir("/etc")
	for name, tc := range map[string]struct {
		req  ExecRequest
		code string
		want map[string]any
	}{
		"cwd first":   {ExecRequest{CWD: "../x"}, errs.PathOutsideRoot, map[string]any{"cwd": "../x"}},
		"timeout":     {ExecRequest{CWD: ".", Command: "ls"}, errs.InvalidArgument, map[string]any{"cwd": "."}},
		"small limit": {ExecRequest{CWD: ".", Command: "rm -rf /", Timeout: 1, MaxOutputChars: intp(99)}, errs.InvalidArgument, map[string]any{"cwd": ".", "fields": []string{"max_output_chars"}}},
		"blocked":     {ExecRequest{CWD: "sub", Command: "rm -rf /", Timeout: 1}, errs.CommandBlocked, map[string]any{"cwd": "sub"}},
	} {
		_, err := r.Project.Exec(t.Context(), tc.req)
		wantDetails(t, name, err, tc.code, tc.want)
	}
	if r.Accepted() != 0 {
		t.Error("a rejected request must not connect")
	}
	for name, tc := range map[string]struct{ cwd, code, want string }{
		"missing":  {"gone", errs.PathNotFound, "/srv/app/gone"},
		"file":     {"./file", errs.PathNotFound, "/srv/app/file"},
		"escaping": {"out", errs.PathOutsideRoot, "/srv/app/out"},
	} {
		_, err := r.Project.Exec(t.Context(), ExecRequest{CWD: tc.cwd, Command: "ls", Timeout: 1})
		wantDetails(t, name, err, tc.code, map[string]any{"cwd": tc.want})
	}
	if r.launches() != 0 {
		t.Error("nothing may run without a valid directory")
	}

	r.exec = func(cmd *sshtest.Command) int { _, _ = io.Copy(cmd.Stdout, cmd.Stdin); return 0 }
	req := command("cat")
	req.Stdin = strp("rm -rf /")
	if got, err := r.Project.Exec(t.Context(), req); err != nil || got.Stdout != "rm -rf /" {
		t.Errorf("input is no command: %v, %+v", err, got)
	}
}

func TestExecIsNotRepeatedAfterConnectionLoss(t *testing.T) {
	r := newRemote(t, nil)
	r.exec = func(cmd *sshtest.Command) int { r.Drop(); <-cmd.Closed; return sshtest.NoStatus }
	_, err := r.Project.Exec(t.Context(), command("make deploy"))
	wantDetails(t, "lost", err, errs.ConnectionFailed, map[string]any{"cwd": "/srv/app"})
	if r.launches() != 1 || r.Accepted() != 1 {
		t.Errorf("%d launches on %d connections", r.launches(), r.Accepted())
	}
	r.exec = reply("ok", 0)
	if got, err := r.Project.Exec(t.Context(), command("x")); err != nil || got.Stdout != "ok" || r.Accepted() != 2 {
		t.Errorf("the next command needs a new connection: %v, %+v", err, got)
	}
}

func TestExecTimeoutKeepsPartialOutput(t *testing.T) {
	r := newRemote(t, nil)
	partial := strings.Repeat("line\n", 5000)
	r.exec = func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, partial+"unfinished")
		<-cmd.Closed
		return sshtest.NoStatus
	}
	for status, state := range map[int]ProcessState{0: ProcessTerminated, 1: ProcessStillRunning, 2: ProcessUnknown, sshtest.NoStatus: ProcessUnknown} {
		r.cancel = reply("", status)
		req := command("sleep 100")
		req.Timeout = 1
		got, err := r.Project.Exec(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if !got.TimedOut || got.ProcessState != state || got.ErrorCode != errs.Timeout || !strings.Contains(toJSON(got), `"exit_code":null`) || got.RequestID == "" {
			t.Errorf("status %d: %+v", status, got)
		}
		if text := readAll(t, r.Project, OutputRequest{OutputID: got.OutputID, Stream: "stdout"}); text != partial+"unfinished" {
			t.Errorf("status %d: %d bytes of output are cached", status, len(text))
		}
	}
}

func TestExecCancellationEndsRemoteProcesses(t *testing.T) {
	r := newRemote(t, nil)
	running, ended := make(chan struct{}), make(chan bool, 1)
	var closed <-chan struct{}
	r.exec = func(cmd *sshtest.Command) int {
		closed = cmd.Closed
		close(running)
		<-cmd.Closed
		return sshtest.NoStatus
	}
	r.cancel = func(*sshtest.Command) int {
		select {
		case <-closed:
			ended <- false
		default:
			ended <- true
		}
		return 0
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-running; cancel() }()
	if got, err := r.Project.Exec(ctx, command("sleep 100")); got != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("got %v, %+v", err, got)
	}
	select {
	case first := <-ended:
		if !first {
			t.Error("the channel was closed before the process group was ended")
		}
	case <-time.After(5 * time.Second):
		t.Error("the process group was not ended")
	}
	r.exec = reply("ok", 0)
	if got, err := r.Project.Exec(t.Context(), command("x")); err != nil || got.Stdout != "ok" || r.Accepted() != 1 {
		t.Errorf("the connection must stay usable: %v, %+v", err, got)
	}
}
