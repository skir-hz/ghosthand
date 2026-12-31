package ops

import (
	"context"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/events"
)

// The tests of heartbeats run on the fake clock of synctest: they check the real schedule without waiting.
// synctest also fails if a goroutine is left behind.

// padding pushes the text before it out of the lookahead of the redactor.
var padding = strings.Repeat("x", keyLookahead)

// heartbeatRun is a Project whose sudo commands run in script, on a machine that never answers otherwise.
type heartbeatRun struct {
	*Project
	mu     sync.Mutex
	events []map[string]any
	at     []time.Time
	onBeat func() // Called for each sudo_progress, if set.

	terminated time.Time // When the end of the command was requested.
}

// terminableFake is a wslFake whose processes implement backend.Terminator.
type terminableFake struct {
	wslFake
	terminate func()
}

func (s terminableFake) Conn() backend.Connection { return s }
func (s terminableFake) CreateProcess(ctx context.Context, command string) (backend.Process, error) {
	p, err := s.wslFake.CreateProcess(ctx, command)
	return terminableProc{p, s.terminate}, err
}

type terminableProc struct {
	backend.Process
	terminate func()
}

func (p terminableProc) Terminate() error { p.terminate(); return nil }

func newHeartbeatRun(t *testing.T, script func(p *fakeProc, g *gated)) *heartbeatRun {
	s := wslFake{&fakeSession{proc: func(line string) (*fakeProc, error) {
		return newFakeProc(func(p *fakeProc) { script(p, newGated(line, p.in, p.err)) }), nil
	}}, backend.WSLInfo{Distro: "Ubuntu", User: "alice", UID: 1000}}
	settings := &config.Settings{WSLDistro: "*", Root: "/srv/app", OutputLimit: 12_000, MaxConcurrentExec: 4}
	r := &heartbeatRun{}
	sessions := backend.NewManager(fixedOpener{terminableFake{s, func() { r.terminated = time.Now() }}})
	r.Project = NewProject(settings, sessions, true, t.TempDir())
	r.approveSudo = func(context.Context, []byte) ([]byte, error) { return []byte(sudoSecret), nil }
	return r
}

func (r *heartbeatRun) sink(ctx context.Context) context.Context {
	return events.WithSink(ctx, func(event map[string]any) {
		r.mu.Lock()
		r.events, r.at = append(r.events, event), append(r.at, time.Now())
		r.mu.Unlock()
		if event["event"] == events.SudoProgress && r.onBeat != nil {
			r.onBeat()
		}
	})
}

// beats returns the sudo_progress events, which must follow the approval.
func (r *heartbeatRun) beats(t *testing.T) []map[string]any {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.events) < 2 || r.events[0]["event"] != events.SudoApprovalWaiting || r.events[1]["event"] != events.SudoApproved {
		t.Fatalf("events %v", r.events)
	}
	for _, event := range r.events[2:] {
		if event["event"] != events.SudoProgress {
			t.Errorf("unexpected %v", event)
		}
	}
	return r.events[2:]
}

// wantNoMore checks that nothing is sent after the result.
func (r *heartbeatRun) wantNoMore(t *testing.T, returned time.Time) {
	t.Helper()
	time.Sleep(time.Hour)
	r.mu.Lock()
	defer r.mu.Unlock()
	if last := r.at[len(r.at)-1]; last.After(returned) {
		t.Errorf("an event came %v after the result", last.Sub(returned))
	}
}

func beat(elapsed, idle time.Duration, bytes int, lastLine string) map[string]any {
	event := map[string]any{"event": events.SudoProgress, "elapsed_ms": elapsed.Milliseconds(), "idle_ms": idle.Milliseconds(), "output_bytes": int64(bytes)}
	if lastLine != "" {
		event["last_line"] = lastLine
	}
	return event
}

func sudoFor(seconds int) SudoRequest {
	return SudoRequest{Argv: []string{"/bin/x"}, CWD: ".", Timeout: seconds}
}

func TestSudoHeartbeatSchedule(t *testing.T) {
	const second = time.Second
	stdout := "\x1b[32mGet:1\x07 中\thttp://x\x1b[0m\r\n" + padding
	stderr := "password=hunter2\n \t\n" + padding
	for name, tc := range map[string]struct {
		script func(p *fakeProc)
		want   []map[string]any
	}{
		"output": {func(p *fakeProc) {
			time.Sleep(3 * second)
			_, _ = io.WriteString(p.out, stdout)
			time.Sleep(17 * second)
			_, _ = io.WriteString(p.err, stderr)
			time.Sleep(80 * second)
		}, []map[string]any{
			beat(5*second, 2*second, len(stdout), "Get:1 中 http://x"),
			beat(15*second, 12*second, len(stdout), "Get:1 中 http://x"),
			beat(35*second, 15*second, len(stdout)+len(stderr), "password=[REDACTED]"),
			beat(65*second, 45*second, len(stdout)+len(stderr), "password=[REDACTED]"),
			beat(95*second, 75*second, len(stdout)+len(stderr), "password=[REDACTED]"),
		}},
		"silence": {func(*fakeProc) { time.Sleep(40 * second) },
			[]map[string]any{beat(5*second, 5*second, 0, ""), beat(15*second, 15*second, 0, ""), beat(35*second, 35*second, 0, "")}},
		"incomplete line": {func(p *fakeProc) { _, _ = io.WriteString(p.out, "50%\r"); time.Sleep(6 * second) },
			[]map[string]any{beat(5*second, 5*second, 4, "")}},
		"short": {func(p *fakeProc) { _, _ = io.WriteString(p.out, stdout); time.Sleep(4900 * time.Millisecond) }, []map[string]any{}},
	} {
		synctest.Test(t, func(t *testing.T) {
			r := newHeartbeatRun(t, func(p *fakeProc, g *gated) {
				g.say(g.auth)
				g.hear()
				time.Sleep(20 * second) // As slow as an authentication can be. The command does not run yet.
				g.say(g.ready)
				g.hear()
				tc.script(p)
				p.finish(status(3), nil)
			})
			got, err := r.Sudo(r.sink(t.Context()), sudoFor(500))
			returned := time.Now()
			if err != nil || *got.ExitCode != 3 || got.ProcessState != ProcessExited {
				t.Fatalf("%s: %s, %v", name, toJSON(got), err)
			}
			if beats := r.beats(t); toJSON(beats) != toJSON(tc.want) {
				t.Errorf("%s:\n got %s\nwant %s", name, toJSON(beats), toJSON(tc.want))
			}
			r.wantNoMore(t, returned)
		})
	}
}

// TestSudoHeartbeatEnds covers all the ways in which a run can end.
func TestSudoHeartbeatEnds(t *testing.T) {
	const second = time.Second
	open := func(g *gated) { g.open(); time.Sleep(7 * second) }
	for name, tc := range map[string]struct {
		script func(p *fakeProc, g *gated)
		cancel time.Duration // After the start, if set.
		beats  int
		check  func(got *SudoResult, err error) bool
	}{
		"exit": {func(p *fakeProc, g *gated) { open(g); p.finish(status(0), nil) }, 0, 1,
			func(got *SudoResult, err error) bool { return err == nil && *got.ExitCode == 0 }},
		"no status": {func(p *fakeProc, g *gated) { open(g); p.finish(nil, nil) }, 0, 1,
			func(got *SudoResult, err error) bool { return err == nil && got.ErrorCode == errs.ConnectionFailed }},
		"connection lost": {func(p *fakeProc, g *gated) { open(g); p.finish(nil, backend.Wrap(backend.ErrConnectionLost, nil)) }, 0, 1,
			func(_ *SudoResult, err error) bool { return errs.IsCode(err, errs.ConnectionFailed) }},
		"timeout": {func(p *fakeProc, g *gated) { g.open(); <-p.exit }, 0, 1,
			func(got *SudoResult, err error) bool {
				return err == nil && got.TimedOut && got.ProcessState == ProcessUnknown
			}},
		"canceled": {func(p *fakeProc, g *gated) { g.open(); <-p.exit }, 7 * second, 1,
			func(_ *SudoResult, err error) bool { return errors.Is(err, context.Canceled) }},
		"never released": {func(p *fakeProc, g *gated) { g.say(g.auth); g.hear(); <-p.exit }, 0, 0,
			func(got *SudoResult, err error) bool {
				return err == nil && got.TimedOut && got.ProcessState == ProcessNotStarted
			}},
		"refused": {func(p *fakeProc, g *gated) { g.say("no\n" + padding); time.Sleep(8 * second); p.finish(status(1), nil) }, 0, 0,
			func(got *SudoResult, err error) bool { return err == nil && got.ErrorCode == errs.SudoNotStarted }},
	} {
		synctest.Test(t, func(t *testing.T) {
			r := newHeartbeatRun(t, tc.script)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel != 0 {
				time.AfterFunc(tc.cancel, cancel)
			}
			got, err := r.Sudo(r.sink(ctx), sudoFor(12))
			returned := time.Now()
			if !tc.check(got, err) {
				t.Errorf("%s: %s, %v", name, toJSON(got), err)
			}
			if beats := r.beats(t); len(beats) != tc.beats {
				t.Errorf("%s: %s, want %d", name, toJSON(beats), tc.beats)
			}
			r.wantNoMore(t, returned)
		})
	}
}

// TestSudoWaitsForHeartbeat checks that the result cannot overtake an event that is still being sent.
func TestSudoWaitsForHeartbeat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newHeartbeatRun(t, func(p *fakeProc, g *gated) {
			g.open()
			time.Sleep(6 * time.Second)
			p.finish(status(0), nil)
		})
		sent := false
		r.onBeat = func() { time.Sleep(3 * time.Second); sent = true }
		began := time.Now()
		if _, err := r.Sudo(r.sink(t.Context()), sudoFor(30)); err != nil || !sent || time.Since(began) != 8*time.Second {
			t.Errorf("%v, sent: %v, after %v", err, sent, time.Since(began))
		}
	})
}

// TestSudoCleanupIgnoresSlowClient checks that an event that cannot be delivered only delays the result, and
// not the end of a command that has exceeded its time limit.
func TestSudoCleanupIgnoresSlowClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var closed time.Time
		r := newHeartbeatRun(t, func(p *fakeProc, g *gated) {
			g.open()
			<-p.exit
			closed = time.Now()
		})
		sent := false
		r.onBeat = func() { time.Sleep(time.Minute); sent = true }
		began := time.Now()
		got, err := r.Sudo(r.sink(t.Context()), sudoFor(12))
		returned := time.Now()
		synctest.Wait()
		if err != nil || !got.TimedOut || got.DurationMS != 12_000 {
			t.Errorf("%s, %v", toJSON(got), err)
		}
		if terminated := r.terminated.Sub(began); terminated != 12*time.Second || closed.Sub(began) != 12*time.Second {
			t.Errorf("terminated after %v, closed after %v", terminated, closed.Sub(began))
		}
		if !sent || returned.Sub(began) != 65*time.Second || len(r.beats(t)) != 1 {
			t.Errorf("sent: %v, returned after %v, %d events", sent, returned.Sub(began), len(r.beats(t)))
		}
		r.wantNoMore(t, returned)
	})
}

// TestSudoHeartbeatNeedsSink never stops the heartbeat: synctest fails if there is a goroutine left.
func TestSudoHeartbeatNeedsSink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newSudoActivity("token")
		a.startHeartbeat(events.WithSink(t.Context(), nil))
		a.release()
		time.Sleep(10 * sudoLongestPause)
	})
}

// TestSudoLastLine feeds output in chunks of every size, and looks at the last line after each of them.
func TestSudoLastLine(t *testing.T) {
	const key = "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1r\nZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n"
	run := newSudoRun(nil, true, 12_000) // Only for its tokens.
	processList := "root 1 sudo -p " + run.auth + " /bin/sh -c x ghosthand / " + run.ready + " " + run.release + " /bin/x\n"
	for name, tc := range map[string]struct {
		output string
		want   []string // All last lines, in order.
	}{
		"credentials": {"start\npassword=hunter2\nAuthorization: Bearer hunter2\nexport GITHUB_TOKEN='hunter2'\nend\n" + padding,
			[]string{"start", "password=[REDACTED]", "Authorization: Bearer [REDACTED]", "export GITHUB_TOKEN=[REDACTED]", "end"}},
		"escape in a keyword": {"pass\x1b[1mword=hunter2\n" + padding, []string{"password=[REDACTED]"}},
		"private key":         {"start\n" + key + "end\n" + padding, []string{"start", "[REDACTED PRIVATE KEY]", "end"}},
		"unfinished key":      {"start\n-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("b3BlbnNzaC1r\n", 30), []string{"start"}},
		"redraws":             {"1%\r2%\r3%\nend\r\n" + padding, []string{"3%", "end"}},
		"blank lines":         {"start\n\n \t\r\n" + padding, []string{"start"}},
		"control characters": {"  a\x00b\x7f\tc\u0085d\u2028e\u2029f\u202eg\u200bh\v\fi \n" + padding,
			[]string{"ab c d e fgh  i"}},
		"invalid UTF-8": {"a\xffb\n" + padding, []string{"a\uFFFDb"}},
		"long line":     {strings.Repeat("长", 1000) + "\n" + padding, []string{strings.Repeat("长", lastLineChars)}},
		"cut at a blank": {strings.Repeat("a", lastLineChars-1) + " b\n" + padding,
			[]string{strings.Repeat("a", lastLineChars-1)}},
		"tokens": {"start\n" + processList + run.auth + "\n" + run.ready + "\n" + run.release + "\n" + run.auth[:20] + "\n" +
			strings.Repeat("a", lastLineChars-5) + run.release + "\nend\n" + padding, []string{"start", "end"}},
	} {
		for size := 1; size <= len(tc.output); size++ {
			x := newSudoRun(nil, true, 12_000)
			x.activity.hidden = run.activity.hidden
			var got []string
			for chunk := range slices.Chunk([]byte(tc.output), size) {
				x.stdout.add(chunk, false)
				if last := x.activity.lastLine; last != "" && (len(got) == 0 || got[len(got)-1] != last) {
					got = append(got, last)
				}
			}
			// A chunk can complete several lines, so some may be missing, but the last one may not.
			next := 0
			for _, line := range got {
				i := slices.Index(tc.want[next:], line)
				if i < 0 {
					t.Fatalf("%s in chunks of %d: unexpected %q", name, size, line)
				}
				next += i + 1
			}
			if size == 1 && !slices.Equal(got, tc.want) || len(got) == 0 || got[len(got)-1] != tc.want[len(tc.want)-1] {
				t.Fatalf("%s in chunks of %d: got %q, want %q", name, size, got, tc.want)
			}
		}
	}
}

// TestSudoHeartbeatHidesSecrets checks whole events rather than the last line on its own.
func TestSudoHeartbeatHidesSecrets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g *gated
		r := newHeartbeatRun(t, func(p *fakeProc, gate *gated) {
			g = gate
			g.open()
			_, _ = io.WriteString(p.out, "ok\nps "+g.auth+" "+g.ready+" "+g.release+"\ntoken "+g.release+"\n"+padding)
			_, _ = io.WriteString(p.err, "-----BEGIN PRIVATE KEY-----\nhunter2\n")
			time.Sleep(20 * time.Second)
			p.finish(status(0), nil)
		})
		if _, err := r.Sudo(r.sink(t.Context()), sudoFor(30)); err != nil {
			t.Fatal(err)
		}
		beats := r.beats(t)
		if len(beats) != 2 || beats[1]["last_line"] != "ok" {
			t.Errorf("got %s", toJSON(beats))
		}
		for _, secret := range []string{"GH-AUTH", "GH-READY", g.release, "hunter2", sudoSecret} {
			if strings.Contains(toJSON(r.events), secret) {
				t.Errorf("%q in %s", secret, toJSON(r.events))
			}
		}
		if keys := slices.Sorted(maps.Keys(beats[0])); !slices.Equal(keys, []string{"elapsed_ms", "event", "idle_ms", "last_line", "output_bytes"}) {
			t.Errorf("keys %q", keys)
		}
	})
}
