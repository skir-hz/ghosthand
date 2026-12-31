package ops

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// jobSession is a localFiles that also passes input to commands and opens files.
type jobSession struct{ localFiles }

func (s jobSession) Conn() backend.Connection { return s }
func (s jobSession) FS() backend.FileSystem   { return s }

func (s jobSession) Run(ctx context.Context, command string, input []byte) (backend.CompletedProcess, error) {
	cmd := s.shell(command)
	var stdout, stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), &stdout, &stderr
	_ = cmd.Run()
	code := cmd.ProcessState.ExitCode()
	return backend.CompletedProcess{ExitStatus: &code, Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, ctx.Err()
}

type readableFile struct {
	backend.File // Only reading is possible.
	file         *os.File
}

func (f readableFile) ReadAt(p []byte, offset int64) (int, error) { return f.file.ReadAt(p, offset) }
func (f readableFile) Close() error                               { return f.file.Close() }

func (s jobSession) Open(_ context.Context, name string, _ backend.OpenOptions) (backend.File, error) {
	file, err := os.Open(name)
	return readableFile{file: file}, err
}

type jobSessionOpener struct{ session jobSession }

func (o jobSessionOpener) Open(context.Context) (backend.Session, error) { return o.session, nil }

// TestLinuxJobLifecycle runs the real job helper on this machine.
func TestLinuxJobLifecycle(t *testing.T) {
	if exec.Command("python3", "-c", "import sys; sys.exit(sys.version_info < (3, 8))").Run() != nil {
		t.Skip("python3 (3.8+) is not installed")
	}
	t.Setenv("HOME", t.TempDir())
	base := localProject(t, os.Getenv("PATH"), map[string]string{"子/x": ""})
	session := jobSession{localFiles{&localSession{root: base.settings.Root, path: os.Getenv("PATH")}}}
	p := NewProject(base.settings, backend.NewManager(jobSessionOpener{session}), false, "")
	ctx := t.Context()

	if got, err := p.JobList(ctx, 50, "all"); err != nil || len(got.Jobs) != 0 {
		t.Fatalf("no jobs yet: %v, %+v", err, got)
	}
	if _, err := p.JobStatus(ctx, JobStatusRequest{JobID: testJobID}); !errs.IsCode(err, errs.JobNotFound) {
		t.Errorf("unknown job: %v", err)
	}
	// The shell of the job must not match a "pkill -f" in the command, nor pass the command on.
	const command = `grep -qa GHOSTHAND_COMMAND /proc/$$/cmdline && ! grep -qa unfinished /proc/$$/cmdline &&
[ "${GHOSTHAND_COMMAND-unset}" = unset ] && pwd; printf 'password=hunter2\n中 😀\nunfinished'; exit 3`
	done, err := p.JobStart(ctx, command, "子")
	if err != nil || done.CWD != base.settings.Root+"/子" {
		t.Fatalf("%v, %+v", err, done)
	}
	waiting, err := p.JobStart(ctx, "echo ready; sleep 300", ".")
	if err != nil {
		t.Fatal(err)
	}
	poll := func(id string, ready func(*JobStatusResult) bool) *JobStatusResult {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			got, err := p.JobStatus(ctx, JobStatusRequest{JobID: id})
			if err != nil {
				t.Fatal(err)
			}
			if ready(got) {
				return got
			}
			if time.Now().After(deadline) {
				t.Fatalf("still %+v", got)
			}
		}
	}
	got := poll(done.JobID, func(s *JobStatusResult) bool { return s.State != "running" })
	if want := base.settings.Root + "/子\npassword=[REDACTED]\n中 😀\nunfinished"; got.State != "exited" || *got.ExitCode != 3 || got.DurationMS == nil || got.Content != want {
		t.Errorf("got %s, want %q", toJSON(got), want)
	}
	poll(waiting.JobID, func(s *JobStatusResult) bool { return s.State == "running" && s.Content == "ready\n" })

	list, err := p.JobList(ctx, 50, "all")
	if err != nil || len(list.Jobs) != 2 || list.Jobs[0].JobID != waiting.JobID || list.Jobs[1].FinishedAt == nil || list.Jobs[1].LogSize == 0 ||
		!strings.Contains(*list.Jobs[1].Command, "password=[REDACTED]") || strings.Contains(toJSON(list), "hunter2") {
		t.Errorf("%v, %s", err, toJSON(list))
	}
	killed, err := p.JobKill(ctx, waiting.JobID)
	if err != nil || killed.State != "killed" {
		t.Errorf("%v, %s", err, toJSON(killed))
	}
	pruned, err := p.JobPrune(ctx, JobPruneRequest{All: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{done.JobID, waiting.JobID}
	slices.Sort(want)
	if slices.Sort(pruned.PrunedJobIDs); !slices.Equal(pruned.PrunedJobIDs, want) || pruned.PrunedCount != 2 || pruned.FreedBytes == 0 || len(p.jobLogs.logs) != 0 {
		t.Errorf("got %+v, want %v", pruned, want)
	}
	if _, err := p.JobStatus(ctx, JobStatusRequest{JobID: done.JobID}); !errs.IsCode(err, errs.JobNotFound) {
		t.Errorf("a deleted job: %v", err)
	}
}
