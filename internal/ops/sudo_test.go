package ops

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
	"github.com/skir-hz/ghosthand/internal/prompttest"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/sshtest"
	"github.com/skir-hz/ghosthand/internal/sudoprompt"
)

func TestMain(m *testing.M) { prompttest.Main(m) }

const sudoSecret = "synthetic-秘密"

// sudoRemote is a remote where sudo is enabled and the test approves the requests.
type sudoRemote struct {
	*remote
	approve func(ctx context.Context, review []byte) ([]byte, error)

	mu        sync.Mutex
	reviews   []string
	passwords [][]byte // What approve has returned; to be cleared by the code under test.
	timeline  []string
}

func newSudoRemote(t *testing.T, change func(*config.Settings)) *sudoRemote {
	t.Helper()
	r := &sudoRemote{remote: newRemote(t, change)}
	r.approve = func(context.Context, []byte) ([]byte, error) { return []byte(sudoSecret), nil }
	r.sudoEnabled = true
	r.approveSudo = func(ctx context.Context, review []byte) ([]byte, error) {
		r.note("approve")
		password, err := r.approve(ctx, review)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.reviews, r.passwords = append(r.reviews, string(review)), append(r.passwords, password)
		return password, err
	}
	return r
}

func (r *sudoRemote) note(what string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.timeline = append(r.timeline, what)
}

// takeTimeline returns what has happened since the last call.
func (r *sudoRemote) takeTimeline() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer func() { r.timeline = nil }()
	return strings.Join(r.timeline, " ")
}

// observed returns a context whose events are added to the timeline.
func (r *sudoRemote) observed(ctx context.Context) context.Context {
	return events.WithSink(ctx, func(event map[string]any) { r.note(toJSON(event)) })
}

// wantWiped checks that no password is left in memory that was handed over.
func (r *sudoRemote) wantWiped(t *testing.T, name string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, password := range r.passwords {
		if len(bytes.Trim(password, "\x00")) != 0 {
			t.Errorf("%s: the password was not cleared", name)
		}
	}
}

const (
	waitingEvent  = `{"event":"sudo_approval_waiting","timeout_seconds":120}`
	approvedEvent = `{"event":"sudo_approved"}`
)

func root(argv ...string) SudoRequest { return SudoRequest{Argv: argv, CWD: ".", Timeout: 30} }

// notStarted is the part of the error details that is specific to sudo.
func notStarted(cwd string) map[string]any {
	return map[string]any{"cwd": cwd, "process_state": "not_started"}
}

var gateRE = regexp.MustCompile(`(GH-READY-[0-9a-f]{32}) ([0-9a-f]{32})`)

// gated is the remote side of a sudo command.
type gated struct {
	auth, ready, release string
	stdin                *bufio.Reader
	stderr               io.Writer
	received             []string // Lines from the client.
}

func newGated(line string, stdin io.Reader, stderr io.Writer) *gated {
	tokens := gateRE.FindStringSubmatch(line)
	return &gated{regexp.MustCompile(`GH-AUTH-[0-9a-f]{32}`).FindString(line), tokens[1], tokens[2], bufio.NewReader(stdin), stderr, nil}
}

// say writes to stderr in chunks of a single byte.
func (g *gated) say(text string) {
	for i := range len(text) {
		_, _ = io.WriteString(g.stderr, text[i:i+1])
	}
}

// hear returns the next line from the client, or false at the end.
func (g *gated) hear() (string, bool) {
	line, err := g.stdin.ReadString('\n')
	if line != "" {
		g.received = append(g.received, line)
	}
	return line, err == nil
}

// open plays a successful start with a password.
func (g *gated) open() bool {
	g.say(g.auth)
	if line, _ := g.hear(); line != sudoSecret+"\n" {
		return false
	}
	g.say(g.ready)
	line, _ := g.hear()
	return line == g.release+"\n"
}

// started is a sudo answer that runs command once the gate is open.
func started(command func(cmd *sshtest.Command) int) func(cmd *sshtest.Command) int {
	return func(cmd *sshtest.Command) int {
		if !newGated(cmd.Line, cmd.Stdin, cmd.Stderr).open() {
			return 125
		}
		return command(cmd)
	}
}

func TestSudoReviewSurvivesEncoding(t *testing.T) {
	argv := []string{"/opt/工具/run", "", "😀 é\u0301", "\u202eevil\u2066", "a\x00\x1b[2K\x7f\u0085\r\n\t\b", `\ud800 "q" <&>`, "bad\xff\xed\xa0\x80end"}
	encoded := encodeReviewJSON([]reviewField{
		{"host", "h"}, {"port", 2222}, {"user", "用户"}, {"run_as", "root"}, {"cwd", "/srv/发布 \u200b"}, {"argv", argv}, {"timeout_seconds", 45},
	})
	if i := bytes.IndexFunc(encoded, func(r rune) bool { return r >= 0x7f }); i >= 0 {
		t.Errorf("not printable ASCII at %d: %s", i, encoded)
	}
	got := sudoprompt.ParsePayload(encoded)
	// Text that is not valid UTF-8 cannot survive, but it must be visible.
	wantArgv := slices.Clone(argv)
	wantArgv[6] = `bad\udcff\udced\udca0\udc80end`
	if got.Raw == "" {
		t.Error("no raw text")
	}
	got.Raw = ""
	want := sudoprompt.Review{Target: "用户@h:2222", RunAs: "root", CWD: "/srv/发布 \u200b", ExecTimeout: "45s", Argv: wantArgv, RequirePassword: true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("\n got %+v\nwant %+v", got, want)
	}
	// The same text as from Python json.dumps(review, ensure_ascii=True, indent=2).
	const python = "{\n  \"user\": \"\\u7528\",\n  \"argv\": [\n    \"/x\",\n    \"\\ud83d\\ude00\"\n  ],\n  \"timeout_seconds\": 5,\n  \"require_password\": false\n}"
	if got := encodeReviewJSON([]reviewField{{"user", "用"}, {"argv", []string{"/x", "😀"}}, {"timeout_seconds", 5}, {"require_password", false}}); string(got) != python {
		t.Errorf("got %s", got)
	}
	for want, fields := range map[string][]reviewField{
		"{}":                                    nil,
		"{\n  \"argv\": [],\n  \"port\": 22\n}": {{"argv", []string{}}, {"port", 22}},
	} {
		if got := encodeReviewJSON(fields); string(got) != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	if got := sudoprompt.ParsePayload([]byte(python)); got.RequirePassword {
		t.Error("the review must be able to do without a password")
	}
}

func TestSudoRejectsBeforeConnecting(t *testing.T) {
	r := newSudoRemote(t, func(s *config.Settings) { s.RestrictToRoot = true })
	r.sudoEnabled = false
	_, err := r.Sudo(r.observed(t.Context()), SudoRequest{CWD: "../x"})
	wantDetails(t, "disabled", err, errs.SudoDisabled, notStarted("../x"))
	r.sudoEnabled = true
	for name, tc := range map[string]struct {
		req  SudoRequest
		code string
	}{
		"empty cwd":      {SudoRequest{Argv: []string{"/bin/id"}, Timeout: 1}, errs.InvalidArgument},
		"NUL in cwd":     {SudoRequest{Argv: []string{"/bin/id"}, CWD: "a\x00", Timeout: 1}, errs.InvalidArgument},
		"backslash":      {SudoRequest{Argv: []string{"/bin/id"}, CWD: `a\b`, Timeout: 1}, errs.InvalidArgument},
		"cwd first":      {SudoRequest{CWD: "a/../b"}, errs.PathOutsideRoot},
		"absolute cwd":   {SudoRequest{Argv: []string{"/bin/id"}, CWD: "/srv/app", Timeout: 1}, errs.PathOutsideRoot},
		"no argv":        {SudoRequest{CWD: ".", Timeout: 1}, errs.InvalidArgument},
		"relative":       {SudoRequest{Argv: []string{"id"}, CWD: ".", Timeout: 1}, errs.InvalidArgument},
		"empty program":  {SudoRequest{Argv: []string{""}, CWD: ".", Timeout: 1}, errs.InvalidArgument},
		"NUL in program": {SudoRequest{Argv: []string{"/bin/\x00id"}, CWD: ".", Timeout: 1}, errs.InvalidArgument},
		"NUL in args":    {SudoRequest{Argv: []string{"/bin/id", "a", "\x00"}, CWD: ".", Timeout: 1}, errs.InvalidArgument},
		"no time":        {SudoRequest{Argv: []string{"/bin/id"}, CWD: "."}, errs.InvalidArgument},
		"negative time":  {SudoRequest{Argv: []string{"/bin/id"}, CWD: ".", Timeout: -1}, errs.InvalidArgument},
	} {
		_, err := r.Sudo(r.observed(t.Context()), tc.req)
		wantDetails(t, name, err, tc.code, notStarted(tc.req.CWD))
	}
	if r.Accepted() != 0 {
		t.Error("a rejected request must not connect")
	}
	if got := r.takeTimeline(); got != "" {
		t.Errorf("unexpected %s", got)
	}
}

func TestSudoWorkingDirectory(t *testing.T) {
	var change func(*config.Settings)
	prepare := func() *sudoRemote {
		r := newSudoRemote(t, change)
		r.FS.File("/srv/app/file", "")
		r.FS.Dir("/srv/app/子")
		r.FS.Dir("/var/app/sub")
		r.FS.Dir("/var/log")
		r.FS.Dir("/etc")
		r.FS.Symlink("/srv/app/out", "/etc")
		r.FS.Symlink("/var/app/escape", "/etc")
		r.sudo = started(reply("ok", 0))
		return r
	}
	accept := func(r *sudoRemote, cwd, resolved string) {
		t.Helper()
		got, err := r.Sudo(t.Context(), SudoRequest{Argv: []string{"/bin/id"}, CWD: cwd, Timeout: 5})
		if err != nil || got.CWD != resolved || got.Stdout != "ok" || !strings.Contains(r.Commands()[len(r.Commands())-1], " ghosthand "+pytext.ShellQuote(resolved)+" ") {
			t.Errorf("%s: %+v, %v", cwd, got, err)
			return
		}
		if review := sudoprompt.ParsePayload([]byte(r.reviews[len(r.reviews)-1])); review.CWD != resolved {
			t.Errorf("%s: the user has seen %s", cwd, review.CWD)
		}
	}
	reject := func(r *sudoRemote, cwd, code, reported string) {
		t.Helper()
		commands := len(r.Commands())
		r.takeTimeline()
		_, err := r.Sudo(r.observed(t.Context()), SudoRequest{Argv: []string{"/bin/id"}, CWD: cwd, Timeout: 5})
		wantDetails(t, cwd, err, code, notStarted(reported))
		if got := r.takeTimeline(); got != "" || len(r.Commands()) != commands {
			t.Errorf("%s: unexpected %s, or a command", cwd, got)
		}
	}
	r := prepare()
	accept(r, "子", "/srv/app/子")
	accept(r, "/var/log", "/var/log") // Unrestricted.
	reject(r, "file", errs.PathNotFound, "/srv/app/file")
	reject(r, "gone", errs.PathNotFound, "/srv/app/gone")
	reject(r, "out", errs.PathOutsideRoot, "/srv/app/out")

	change = func(s *config.Settings) {
		s.ReadonlyRoots, s.WritableRoots = []string{"/var/log"}, []string{"/var/app"}
	}
	r = prepare()
	accept(r, "/var/app/sub", "/var/app/sub")
	accept(r, ".", "/srv/app")
	reject(r, "/var/log", errs.PathOutsideRoot, "/var/log")
	reject(r, "/etc", errs.PathOutsideRoot, "/etc")
	reject(r, "/var/app/escape", errs.PathOutsideRoot, "/var/app/escape")
}

func TestSudoProtocol(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	argv := []string{"/bin/printf", "quote';\n$HOME\x1b", "", "rm -rf /"}
	for name, tc := range map[string]struct {
		first    func(g *gated) string // The first output.
		answer   func(g *gated) string // The output after a password.
		password bool                  // Is sent.
		started  bool
		stderr   func(g *gated) string
	}{
		"password": {first: func(g *gated) string { return g.auth }, answer: func(g *gated) string { return g.ready }, password: true, started: true,
			stderr: func(g *gated) string { return g.auth + "Password:" }},
		"nopasswd": {first: func(g *gated) string { return g.ready }, started: true, stderr: func(g *gated) string { return g.auth + "Password:" }},
		"wrong": {first: func(g *gated) string { return g.auth }, answer: func(g *gated) string { return g.auth }, password: true,
			stderr: func(g *gated) string { return g.auth }},
		"wrong with a message": {first: func(g *gated) string { return g.auth }, answer: func(g *gated) string { return "\n密码错误\n" + g.auth }, password: true,
			stderr: func(g *gated) string { return "\n密码错误\n" + g.auth }},
		"pam":             {first: func(*gated) string { return "OTP: " }, stderr: func(*gated) string { return "OTP: " }},
		"forged":          {first: func(g *gated) string { return "diagnostic " + g.auth }, stderr: func(g *gated) string { return "diagnostic " + g.auth }},
		"forged ready":    {first: func(g *gated) string { return "\n" + g.ready }, stderr: func(g *gated) string { return "\n" + g.ready }},
		"partial":         {first: func(g *gated) string { return g.auth[:len(g.auth)-1] }, stderr: func(g *gated) string { return g.auth[:len(g.auth)-1] }},
		"nearly":          {first: func(g *gated) string { return g.auth[:len(g.auth)-1] + "!" }, stderr: func(g *gated) string { return g.auth[:len(g.auth)-1] + "!" }},
		"non-ASCII":       {first: func(*gated) string { return "密码：" }, stderr: func(*gated) string { return "密码：" }},
		"invalid UTF-8":   {first: func(*gated) string { return "\xe5\xafx\xff" }, stderr: func(*gated) string { return "\ufffdx\ufffd" }},
		"nothing":         {first: func(*gated) string { return "" }, stderr: func(*gated) string { return "" }},
		"non-ASCII later": {first: func(*gated) string { return "GH-密" }, stderr: func(*gated) string { return "GH-密" }},
	} {
		r := newSudoRemote(t, func(s *config.Settings) {
			s.CommandBlacklist = []*regexp.Regexp{regexp.MustCompile(`rm\s+-rf`)}
			s.TargetName = "alias"
		})
		var g *gated
		r.sudo = func(cmd *sshtest.Command) int {
			g = newGated(cmd.Line, cmd.Stdin, cmd.Stderr)
			_, _ = io.WriteString(cmd.Stdout, "out")
			g.say(tc.first(g))
			for name != "partial" && name != "nothing" { // These end without waiting for the client.
				line, ok := g.hear()
				switch {
				case !ok:
					if tc.started {
						return 0
					}
					return 1
				case line == sudoSecret+"\n":
					g.say(tc.answer(g))
				case line == g.release+"\n":
					g.say(g.auth + "Password:") // Now this is only output.
				}
			}
			return 1
		}
		got, err := r.Sudo(r.observed(t.Context()), root(argv...))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var received []string
		if tc.password {
			received = append(received, sudoSecret+"\n")
		}
		state, code, exitCode := ProcessNotStarted, errs.SudoNotStarted, 1
		keys := []string{"exit_code", "stdout", "stderr", "stdout_truncated", "stderr_truncated", "duration_ms", "timed_out",
			"process_state", "request_id", "target", "cwd"}
		if tc.started {
			received = append(received, g.release+"\n")
			state, code, exitCode = ProcessExited, "", 0
		} else {
			keys = append(keys, "error_code")
		}
		if !slices.Equal(g.received, received) {
			t.Errorf("%s: the target received %q", name, g.received)
		}
		wantOnlyKeys(t, name, got, keys...)
		if got.Stdout != "out" || got.Stderr != tc.stderr(g) || *got.ExitCode != exitCode || got.ProcessState != state || got.ErrorCode != code ||
			got.TimedOut || got.Target != "alias" || got.CWD != "/srv/app" || len(got.RequestID) != 12 {
			t.Errorf("%s: %s", name, toJSON(got))
		}
		command := r.Commands()[0]
		if command != BuildSudoCommand(true, "/srv/app", g.auth, g.ready, g.release, argv) || len(r.Commands()) != 1 {
			t.Errorf("%s: commands %q", name, r.Commands())
		}
		if strings.Contains(command+toJSON(got)+strings.Join(r.reviews, "")+logged.String(), "synthetic") || strings.Contains(r.reviews[0], g.release) {
			t.Errorf("%s: a secret has leaked", name)
		}
		if want := waitingEvent + " approve " + approvedEvent; r.takeTimeline() != want {
			t.Errorf("%s: wrong events", name)
		}
		if review := sudoprompt.ParsePayload([]byte(r.reviews[0])); !slices.Equal(review.Argv, argv) || review.RunAs != "root" ||
			!strings.HasPrefix(review.Target, "dev@127.0.0.1:") || review.ExecTimeout != "30s" || !review.RequirePassword ||
			strings.Contains(r.reviews[0], "require_password") {
			t.Errorf("%s: review %s", name, r.reviews[0])
		}
		if signals := r.Signals(); len(signals) != 0 {
			t.Errorf("%s: signals %q after a normal end", name, signals)
		}
		if files, err := os.ReadDir(r.outputDir); err == nil && len(files) != 0 {
			t.Errorf("%s: output of root was cached", name)
		}
		r.wantWiped(t, name)
	}
}

func TestSudoResults(t *testing.T) {
	r := newSudoRemote(t, func(s *config.Settings) { s.OutputLimit = 200 })
	r.sudo = started(func(cmd *sshtest.Command) int {
		if left, _ := io.ReadAll(cmd.Stdin); len(left) != 0 {
			return 99
		}
		_, _ = io.WriteString(cmd.Stdout, "1%\r\x1b[32m2%\n"+strings.Repeat("行\n", 1000)+"password=hunter2")
		_, _ = io.WriteString(cmd.Stderr, "-----BEGIN PRIVATE KEY-----\nabc")
		return 17
	})
	first, err := r.Sudo(t.Context(), root("/bin/x"))
	if err != nil || *first.ExitCode != 17 || first.ProcessState != ProcessExited || !first.StdoutTruncated || first.StderrTruncated ||
		!strings.HasPrefix(first.Stdout, "2%\n行\n") || !strings.HasSuffix(first.Stdout, "[REDACTED]") || strings.Contains(toJSON(first), "output_id") ||
		first.Stderr != "[REDACTED PRIVATE KEY]" || first.ErrorCode != "" {
		t.Errorf("%s, %v", toJSON(first), err)
	}
	if _, err := os.Stat(r.outputDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("output of root was cached: %v", err)
	}
	if _, err = r.Sudo(t.Context(), root("/bin/x")); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, line := range r.Commands() {
		g := newGated(line, nil, nil)
		for _, token := range []string{g.auth[len("GH-AUTH-"):], g.ready[len("GH-READY-"):], g.release} {
			if seen[token] {
				t.Error("a token was used twice")
			}
			seen[token] = true
		}
	}
	r.sudo = started(func(*sshtest.Command) int { return sshtest.NoStatus })
	got, err := r.Sudo(t.Context(), root("/bin/x"))
	if err != nil || got.ExitCode != nil || got.ProcessState != ProcessUnknown || got.ErrorCode != errs.ConnectionFailed || got.TimedOut {
		t.Errorf("without a status: %s, %v", toJSON(got), err)
	}
}

func TestSudoDenied(t *testing.T) {
	r := newSudoRemote(t, nil)
	answer := func(text string, err error) func(context.Context, []byte) ([]byte, error) {
		return func(context.Context, []byte) ([]byte, error) { return []byte(text), err }
	}
	for name, tc := range map[string]struct {
		approve func(context.Context, []byte) ([]byte, error)
		code    string
	}{
		"cancelled":     {answer("", errs.New(errs.ApprovalCancelled, "x")), errs.ApprovalCancelled},
		"timeout":       {answer("", errs.New(errs.ApprovalTimeout, "x")), errs.ApprovalTimeout},
		"unavailable":   {answer("left", errs.New(errs.ApprovalUnavailable, "x")), errs.ApprovalUnavailable},
		"no password":   {answer("", nil), errs.ApprovalUnavailable},
		"two lines":     {answer("bad\ninput", nil), errs.ApprovalUnavailable},
		"long password": {answer(strings.Repeat("x", 128), nil), errs.ApprovalUnavailable},
	} {
		r.approve = tc.approve
		_, err := r.Sudo(r.observed(t.Context()), root("/bin/id"))
		wantDetails(t, name, err, tc.code, notStarted("/srv/app"))
		if got := r.takeTimeline(); got != waitingEvent+" approve" {
			t.Errorf("%s: %s", name, got)
		}
	}
	if len(r.Commands()) != 0 {
		t.Errorf("commands %q", r.Commands())
	}
	r.wantWiped(t, "denied")
}

func TestPendingSudo(t *testing.T) {
	r := newSudoRemote(t, nil)
	r.exec, r.sudo = reply("ok", 0), started(reply("ok", 0))
	waiting := make(chan struct{})
	approve := r.approve
	r.approve = func(ctx context.Context, _ []byte) ([]byte, error) {
		close(waiting)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := r.Sudo(ctx, root("/bin/true"))
		first <- err
	}()
	<-waiting
	r.takeTimeline()
	_, err := r.Sudo(r.observed(t.Context()), root("/bin/true"))
	wantDetails(t, "second", err, errs.SudoBusy, notStarted("."))
	if got := r.takeTimeline(); got != "" {
		t.Errorf("second: %s", got)
	}
	if got, err := r.Project.Exec(t.Context(), command("true")); err != nil || got.Stdout != "ok" {
		t.Errorf("exec must not wait: %+v, %v", got, err)
	}
	if _, err := r.Write(t.Context(), WriteRequest{Path: "a", Content: "x"}); err != nil {
		t.Errorf("write must not wait: %v", err)
	}
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
	if n := r.launches(); n != 1 || len(r.Commands()) != 1 {
		t.Errorf("commands %q", r.Commands())
	}
	r.approve = approve
	if got, err := r.Sudo(t.Context(), root("/bin/true")); err != nil || got.Stdout != "ok" || r.Accepted() != 1 {
		t.Errorf("the slot was not released: %+v, %v", got, err)
	}
}

func TestSudoInterrupted(t *testing.T) {
	const partial = "working\rpartial Bea\x1b[0mrer synthetic\r"
	r := newSudoRemote(t, nil)
	signals := make(chan []string, 1) // Received before the channel was closed.
	hang := func(cmd *sshtest.Command) int {
		<-cmd.Closed
		signals <- r.Signals()
		return sshtest.NoStatus
	}
	running := make(chan struct{}, 1)
	afterRelease := started(func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, partial)
		_, _ = io.WriteString(cmd.Stderr, "-----BEGIN PRIVATE KEY-----synthetic")
		running <- struct{}{}
		return hang(cmd)
	})
	short := root("/bin/sleep", "9")
	short.Timeout = 1

	r.sudo = afterRelease
	got, err := r.Sudo(t.Context(), short)
	if err != nil || !got.TimedOut || got.ExitCode != nil || got.ErrorCode != errs.Timeout || got.ProcessState != ProcessUnknown ||
		got.Stdout != "partial Bearer [REDACTED]" || got.Stderr != "[REDACTED PRIVATE KEY]" || got.DurationMS < 1000 || got.CWD != "/srv/app" {
		t.Errorf("timeout: %s, %v", toJSON(got), err)
	}
	if got := <-signals; !slices.Equal(got, []string{"TERM"}) {
		t.Errorf("timeout: signals %q", got)
	}
	<-running

	for name, output := range map[string]func(g *gated) string{
		"silence":        func(*gated) string { return "" },
		"half a marker":  func(g *gated) string { return g.auth[:20] },
		"after password": func(g *gated) string { return g.auth },
	} {
		late := make(chan string, 1) // Everything that was sent.
		r.sudo = func(cmd *sshtest.Command) int {
			g := newGated(cmd.Line, cmd.Stdin, cmd.Stderr)
			g.say(output(g))
			status := hang(cmd)
			sent, _ := io.ReadAll(g.stdin)
			late <- string(sent)
			return status
		}
		before := len(r.Signals())
		got, err := r.Sudo(t.Context(), short)
		if err != nil || !got.TimedOut || got.ErrorCode != errs.Timeout || got.ProcessState != ProcessNotStarted {
			t.Errorf("%s: %s, %v", name, toJSON(got), err)
		}
		if got := <-signals; len(got) != before+1 {
			t.Errorf("%s: signals %q", name, got)
		}
		want := ""
		if name == "after password" {
			want = sudoSecret + "\n"
		}
		if sent := <-late; sent != want {
			t.Errorf("%s: %q was sent, want %q", name, sent, want)
		}
	}

	r.sudo = afterRelease
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-running; cancel() }()
	before := len(r.Signals())
	if got, err := r.Sudo(ctx, root("/bin/sleep", "9")); got != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %+v, %v", got, err)
	}
	if got := <-signals; len(got) != before+1 {
		t.Errorf("canceled: signals %q", got)
	}
	r.sudo = started(reply("ok", 0))
	if got, err := r.Sudo(t.Context(), short); err != nil || got.Stdout != "ok" || r.Accepted() != 1 || len(r.Signals()) != before+1 {
		t.Errorf("the slot and the connection must stay usable: %+v, %v", got, err)
	}
	r.wantWiped(t, "interrupted")
}

func TestSudoLosesItsConnection(t *testing.T) {
	const partial = "working\rpartial Bea\x1b[0mrer synthetic\r"
	r := newSudoRemote(t, nil)
	drop := func(cmd *sshtest.Command) int {
		time.Sleep(100 * time.Millisecond) // The output has to arrive first.
		r.Drop()
		<-cmd.Closed
		return sshtest.NoStatus
	}
	details := func(state, stdout, stderr string) map[string]any {
		return map[string]any{"cwd": "/srv/app", "process_state": state, "exit_code": nil, "stdout": stdout, "stderr": stderr,
			"stdout_truncated": false, "stderr_truncated": false}
	}
	r.sudo = started(func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stdout, partial)
		_, _ = io.WriteString(cmd.Stderr, "err")
		return drop(cmd)
	})
	_, err := r.Sudo(t.Context(), root("/bin/deploy"))
	wantDetails(t, "running", err, errs.ConnectionFailed, details("unknown", "partial Bearer [REDACTED]", "err"))
	if len(r.Commands()) != 1 || r.Accepted() != 1 || r.sessions.Current() != nil {
		t.Errorf("%d commands on %d connections", len(r.Commands()), r.Accepted())
	}
	r.sudo = func(cmd *sshtest.Command) int {
		g := newGated(cmd.Line, cmd.Stdin, cmd.Stderr)
		g.say(g.auth)
		g.hear()
		return drop(cmd)
	}
	_, err = r.Sudo(t.Context(), root("/bin/deploy"))
	wantDetails(t, "not released", err, errs.ConnectionFailed, details("not_started", "", ""))

	// The connection can be lost while the user decides.
	approve := r.approve
	r.approve = func(ctx context.Context, review []byte) ([]byte, error) {
		r.Drop()
		for r.sessions.Current() != nil {
			time.Sleep(time.Millisecond)
		}
		return approve(ctx, review)
	}
	_, err = r.Sudo(t.Context(), root("/bin/deploy"))
	wantDetails(t, "during approval", err, errs.ConnectionFailed, details("not_started", "", ""))
	if len(r.Commands()) != 2 || len(r.Signals()) != 0 {
		t.Errorf("commands %q, signals %q", r.Commands(), r.Signals())
	}
	r.approve, r.sudo = approve, started(reply("ok", 0))
	if got, err := r.Sudo(t.Context(), root("/bin/x")); err != nil || got.Stdout != "ok" || r.Accepted() != 4 {
		t.Errorf("the next command needs a new connection: %+v, %v", got, err)
	}
	r.wantWiped(t, "lost")
}

// wslFake is a fakeSession that looks like WSL.
type wslFake struct {
	*fakeSession
	info backend.WSLInfo
}

func (s wslFake) Conn() backend.Connection { return s }
func (s wslFake) EnvInfo() backend.EnvInfo {
	return backend.EnvInfo{Transport: backend.TransportWSL, CleanPath: "/usr/bin:/bin", WSL: &s.info}
}
func (s wslFake) Target() string { return "friendly-alias" }

type fixedOpener struct{ session backend.Session }

func (o fixedOpener) Open(context.Context) (backend.Session, error) { return o.session, nil }

func TestSudoInWSL(t *testing.T) {
	for _, tc := range []struct {
		info     backend.WSLInfo
		answer   string
		received int // Lines.
		code     string
	}{
		{backend.WSLInfo{Distro: "Ubuntu-22.04", User: "alice", UID: 1000}, sudoSecret, 2, ""},
		{backend.WSLInfo{Distro: "Ubuntu-22.04", User: "alice", UID: 1000}, "", 0, errs.ApprovalUnavailable},
		{backend.WSLInfo{Distro: "Ubuntu-22.04", User: "unknown", UID: -1}, sudoSecret, 2, ""},
		{backend.WSLInfo{Distro: "Ubuntu-22.04", User: "root"}, "", 1, ""},
		{backend.WSLInfo{Distro: "Ubuntu-22.04", User: "root"}, "unexpected", 0, errs.ApprovalUnavailable},
	} {
		requirePassword := tc.info.UID != 0
		var g *gated
		s := wslFake{&fakeSession{proc: func(line string) (*fakeProc, error) {
			return newFakeProc(func(p *fakeProc) {
				g = newGated(line, p.in, p.err)
				if requirePassword {
					g.open()
				} else {
					g.say(g.ready)
					g.hear()
				}
				_, _ = io.Copy(io.Discard, g.stdin)
				_, _ = io.WriteString(p.out, "0\n")
				p.finish(status(0), nil)
			}), nil
		}}, tc.info}
		settings := &config.Settings{WSLDistro: "*", Root: "/srv/app", OutputLimit: 12_000, MaxConcurrentExec: 4}
		p := NewProject(settings, backend.NewManager(fixedOpener{s}), true, newCacheDir(t))
		var review string
		p.approveSudo = func(_ context.Context, data []byte) ([]byte, error) {
			review = string(data)
			return []byte(tc.answer), nil
		}
		got, err := p.Sudo(t.Context(), root("/usr/bin/id", "-u"))
		want := string(encodeReviewJSON([]reviewField{{"wsl_distro", tc.info.Distro}, {"user", tc.info.User}, {"run_as", "root"},
			{"cwd", "/srv/app"}, {"argv", []string{"/usr/bin/id", "-u"}}, {"timeout_seconds", 30}, {"require_password", requirePassword}}))
		if review != want {
			t.Errorf("%+v: review %s", tc.info, review)
		}
		if tc.code != "" {
			if wantErrorCode(t, tc.info.User, err, tc.code); len(s.launches) != 0 {
				t.Errorf("launched %q", s.launches)
			}
			continue
		}
		if err != nil || *got.ExitCode != 0 || got.Stdout != "0\n" || got.Target != "friendly-alias" || got.ProcessState != ProcessExited || len(g.received) != tc.received {
			t.Errorf("%+v: %s, %v, received %q", tc.info, toJSON(got), err, g.received)
		}
		if launch := s.launches[0]; launch != BuildSudoCommand(requirePassword, "/srv/app", g.auth, g.ready, g.release, []string{"/usr/bin/id", "-u"}) ||
			strings.Contains(launch, "/usr/bin/sudo") != requirePassword || len(s.cancels) != 0 {
			t.Errorf("%+v: launched %s, canceled %q", tc.info, launch, s.cancels)
		}
	}
}
