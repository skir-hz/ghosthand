package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/wsl"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/wsltest"
)

// The tests in this file run against the real distribution named by GHOSTHAND_TEST_WSL.

// wslProject is a project in a directory of the distribution. It observes its sessions.
type wslProject struct {
	*Project
	distro, root string

	sessions atomic.Int32 // Opened sessions, and so started agents.
	// onOpen is called before a file is opened. It must be set before the first operation.
	onOpen func(fs backend.FileSystem, opts backend.OpenOptions)

	openFiles, maxOpenFiles atomic.Int32
}

func newWSLProject(t *testing.T, distro, root string) *wslProject {
	t.Helper()
	settings := &config.Settings{
		WSLDistro: distro, Root: root, RestrictToRoot: true, OutputLimit: 12_000, MaxConcurrentExec: 4,
		Mode: config.ModeRemoteWorkspace,
	}
	p := &wslProject{distro: distro, root: root}
	p.Project = NewProject(settings, backend.NewManager(wslOpener{wsl.NewOpener(settings), p}), false, newCacheDir(t))
	t.Cleanup(func() { _ = p.Close() })
	return p
}

type wslOpener struct {
	backend.Opener
	project *wslProject
}

func (o wslOpener) Open(ctx context.Context) (backend.Session, error) {
	s, err := o.Opener.Open(ctx)
	if err != nil {
		return nil, err
	}
	o.project.sessions.Add(1)
	return observedSession{s, observedFS{s.FS(), o.project}}, nil
}

type observedSession struct {
	backend.Session
	fs observedFS
}

func (s observedSession) FS() backend.FileSystem { return s.fs }

type observedFS struct {
	backend.FileSystem
	project *wslProject
}

func (f observedFS) Open(ctx context.Context, name string, opts backend.OpenOptions) (backend.File, error) {
	if f.project.onOpen != nil {
		f.project.onOpen(f.FileSystem, opts)
	}
	file, err := f.FileSystem.Open(ctx, name, opts)
	if err != nil {
		return nil, err
	}
	count := f.project.openFiles.Add(1)
	for {
		highest := f.project.maxOpenFiles.Load()
		if count <= highest || f.project.maxOpenFiles.CompareAndSwap(highest, count) {
			return &observedFile{File: file, project: f.project}, nil
		}
	}
}

type observedFile struct {
	backend.File
	project *wslProject
	once    sync.Once
}

func (f *observedFile) Close() error {
	err := f.File.Close()
	f.once.Do(func() { f.project.openFiles.Add(-1) })
	return err
}

func codeOf(err error) string {
	if public, ok := errs.As(err); ok {
		return public.ErrorCode
	}
	return fmt.Sprint(err)
}

func wantErrorCode(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || codeOf(err) != want {
		t.Errorf("%s: got %v, want %s", what, err, want)
	}
}

func (p *wslProject) mustWrite(t *testing.T, name, content string) *WriteResult {
	t.Helper()
	got, err := p.Write(t.Context(), WriteRequest{Path: name, Content: content})
	if err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return got
}

func (p *wslProject) wantContent(t *testing.T, name, want string) {
	t.Helper()
	if got, err := p.Read(t.Context(), ReadRequest{Path: name, StartLine: 1}); err != nil || got.Content != want {
		t.Errorf("%s: %+v, %v, want %q", name, got, err, want)
	}
}

// wantNoTemp checks that no temporary file of an atomic write is left.
func (p *wslProject) wantNoTemp(t *testing.T) {
	t.Helper()
	if left := wsltest.Run(t, p.distro, `find "$1" -name '.ssh-mcp-*'`, p.root); left != "" {
		t.Errorf("temporary files are left:\n%s", left)
	}
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !condition(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestRealWSLReadOnly(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	root := wsltest.Dir(t, distro)
	wsltest.Run(t, distro, `cd "$1" && mkdir sub && printf 'alpha needle line\nbeta\n' >sub/sample.txt && chmod 640 sub/sample.txt &&
printf '第一行\n第二行 needle\n第三行\n' >中文.txt && : >"$(printf 'bad-\377.txt')" && ln -s /etc/hosts escape && ln -s sub/sample.txt link`, root)
	p := newWSLProject(t, distro, root)
	ctx := t.Context()

	identity := strings.Fields(wsltest.Run(t, distro, "id -un; id -u; id -gn; id -g"))
	user, uid, group, gid := identity[0], identity[1], identity[2], identity[3]
	info, err := p.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Transport != "wsl" || info.WSLDistro != distro || info.Target != "wsl:"+user+"@"+distro || info.User != user ||
		info.UID == nil || strconv.FormatInt(*info.UID, 10) != uid || info.IsRoot != (uid == "0") ||
		info.Root != root || !info.RootExists || !info.RootWritable || !info.Tools.Python3 || !info.Tools.Grep {
		t.Errorf("info: %s", toJSON(info))
	}

	list, err := p.List(ctx, ".", 100)
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]string{}
	for _, entry := range list.Entries {
		types[entry.Path] = entry.Type
	}
	if want := map[string]string{"sub": "directory", "中文.txt": "file", "escape": "symlink", "link": "symlink"}; !maps.Equal(types, want) ||
		list.SkippedEntries != 1 || list.Truncated {
		t.Errorf("ls: %s", toJSON(list))
	}
	_, err = p.List(ctx, "sub/sample.txt", 100)
	wantErrorCode(t, "ls of a file", err, errs.NotADirectory)
	_, err = p.List(ctx, "escape", 100)
	wantErrorCode(t, "ls of an escaping symlink", err, errs.PathOutsideRoot)
	_, err = p.Read(ctx, ReadRequest{Path: "escape", StartLine: 1})
	wantErrorCode(t, "read of an escaping symlink", err, errs.PathOutsideRoot)
	_, err = p.Stat(ctx, "missing", false)
	wantErrorCode(t, "stat of a missing file", err, errs.PathNotFound)

	const sample = "alpha needle line\nbeta\n"
	stat, err := p.Stat(ctx, "sub/sample.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	if got := toJSON([]any{stat.Type, stat.Size, stat.Mode, stat.UID, stat.GID, stat.User, stat.Group, stat.SHA256}); got !=
		fmt.Sprintf(`["file",%d,"0640",%s,%s,%q,%q,%q]`, len(sample), uid, gid, user, group, digestOf(sample)) || stat.MTime == nil {
		t.Errorf("stat: %s", toJSON(stat))
	}
	if stat, err = p.Stat(ctx, "link", false); err != nil || stat.Type != "symlink" || stat.symlinkInfo == nil ||
		toJSON(stat.symlinkInfo) != `{"symlink_target":"sub/sample.txt","target_type":"file"}` {
		t.Errorf("stat of a symlink: %s, %v", toJSON(stat), err)
	}

	read, err := p.Read(ctx, ReadRequest{Path: "中文.txt", StartLine: 2, EndLine: intp(2)})
	if err != nil || read.Content != "第二行 needle\n" || read.LineRange == nil || read.TotalLines != 3 {
		t.Errorf("read: %s, %v", toJSON(read), err)
	}
	if read, err = p.Read(ctx, ReadRequest{Path: "中文.txt", StartLine: 1, TailLines: intp(1)}); err != nil || read.Content != "第三行\n" {
		t.Errorf("tail: %s, %v", toJSON(read), err)
	}
	batch, err := p.ReadFiles(ctx, []FileRange{{Path: "sub/sample.txt", StartLine: intp(2)}, {Path: "中文.txt"}, {Path: "missing"}}, nil)
	if err != nil || batch.Succeeded != 2 || batch.Failed != 1 || !strings.Contains(toJSON(batch), "第一行") {
		t.Errorf("read_files: %s, %v", toJSON(batch), err)
	}

	search, err := p.Search(ctx, SearchRequest{Pattern: "needle", SubPath: ".", MaxResults: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(slices.Values(matchLines(search.Matches))); len(got) != 2 || search.TimedOut {
		t.Errorf("search: %s", toJSON(search))
	}
	cleanPath := p.Project.sessions.Current().Conn().EnvInfo().CleanPath
	if cleanPath == "" || strings.Contains(cleanPath, "/mnt/") {
		t.Errorf("CleanPath %q", cleanPath)
	}
	if sessions := p.sessions.Load(); sessions != 1 {
		t.Errorf("%d sessions, want a shared one", sessions)
	}
}

func TestRealWSLFileChanges(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	root := wsltest.Dir(t, distro)
	p, other := newWSLProject(t, distro, root), newWSLProject(t, distro, root)
	ctx := t.Context()

	first := p.mustWrite(t, "new/dir/文件.txt", "一\n二\n")
	if first.SHA256 != digestOf("一\n二\n") {
		t.Errorf("write: %s", toJSON(first))
	}
	wsltest.Run(t, distro, `chmod 751 "$1/new/dir/文件.txt"`, root)
	patched, err := p.Patch(ctx, "new/dir/文件.txt", edits("二", "三"), first.SHA256)
	if err != nil || !strings.Contains(patched.Diff, "-二\n+三\n") || patched.AtomicMethod != atomicPosixRename {
		t.Fatalf("patch: %s, %v", toJSON(patched), err)
	}
	p.wantContent(t, "new/dir/文件.txt", "一\n三\n")
	if mode := wsltest.Run(t, distro, `stat -c %a "$1/new/dir/文件.txt"`, root); mode != "751" {
		t.Errorf("patch changed the mode to %s", mode)
	}
	_, err = p.Write(ctx, WriteRequest{Path: "new/dir/文件.txt", Content: "stale", ExpectedSHA256: &first.SHA256})
	wantErrorCode(t, "outdated digest", err, errs.SHA256Conflict)
	if public, ok := errs.As(err); ok && public.Details["current_sha256"] != patched.SHA256 {
		t.Errorf("details %v", public.Details)
	}

	// Two sessions, each with its own agent, create the same files.
	if err := errors.Join(p.connect(ctx), other.connect(ctx)); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		name := fmt.Sprintf("race-%d", i)
		results := make(chan error, 2)
		for content, project := range map[string]*wslProject{"one": p, "two": other} {
			go func() {
				_, err := project.Write(ctx, WriteRequest{Path: name, Content: content, CreateOnly: true})
				results <- err
			}()
		}
		a, b := <-results, <-results
		if a != nil {
			a, b = b, a
		}
		if a != nil || b == nil || codeOf(b) != errs.TargetExists {
			t.Errorf("%s: got %v and %v, want one TARGET_EXISTS", name, a, b)
		}
	}

	local := t.TempDir()
	source, dest := filepath.Join(local, "源"), filepath.Join(local, "dest")
	data := make([]byte, 2*ioChunkOfAgent+12345)
	for i := range data {
		data[i] = byte(i * i >> 8)
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	if err := os.WriteFile(source, data, 0o600); err != nil {
		t.Fatal(err)
	}
	pushed, err := p.Push(ctx, PushRequest{LocalPath: source, Path: "big.bin", Mode: intp(0o600)})
	if err != nil || pushed.BytesTransferred != int64(len(data)) || pushed.SHA256 != digest {
		t.Errorf("push: %s, %v", toJSON(pushed), err)
	}
	if got := wsltest.Run(t, distro, `cd "$1" && sha256sum <big.bin && stat -c %a big.bin`, root); got != digest+"  -\n600" {
		t.Errorf("pushed file: %q", got)
	}
	_, err = p.Push(ctx, PushRequest{LocalPath: source, Path: "big.bin", CreateOnly: true})
	wantErrorCode(t, "push with create_only", err, errs.TargetExists)
	pulled, err := p.Pull(ctx, "big.bin", dest, false)
	if err != nil || pulled.SHA256 != digest {
		t.Errorf("pull: %s, %v", toJSON(pulled), err)
	}
	_, err = p.Pull(ctx, "race-0", dest, false)
	wantErrorCode(t, "pull over a file", err, errs.TargetExists)
	if got, _ := os.ReadFile(dest); sha256.Sum256(got) != sum {
		t.Error("the pulled file is damaged")
	}
	if _, err = p.Pull(ctx, "race-0", dest, true); err != nil {
		t.Errorf("pull --force: %v", err)
	}
	if got, _ := os.ReadFile(dest); len(got) != 3 {
		t.Errorf("pull --force left %d bytes", len(got))
	}
	p.wantNoTemp(t)
}

// ioChunkOfAgent is the largest payload of one request to the agent.
const ioChunkOfAgent = 1 << 20

func (p *wslProject) connect(ctx context.Context) error {
	_, err := p.List(ctx, ".", 1)
	return err
}

func TestRealWSLExec(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	p := newWSLProject(t, distro, wsltest.Dir(t, distro))
	ctx := t.Context()

	// Commands of the user keep the PATH of WSL, including the Windows directories if interop adds any.
	original := wsltest.Run(t, distro, `printf %s "$PATH"`)
	got, err := p.Exec(ctx, command(`printf %s "$PATH"; echo "it's 中文" >&2; exit 3`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Stdout != original || got.Stderr != "it's 中文\n" || got.ExitCode == nil || *got.ExitCode != 3 || got.ProcessState != ProcessExited || got.CWD != p.root {
		t.Errorf("exec: %s\nwant PATH %q", toJSON(got), original)
	}
	if cleanPath := p.Project.sessions.Current().Conn().EnvInfo().CleanPath; strings.Contains(original, "/mnt/") && cleanPath == original {
		t.Error("CleanPath still has the Windows directories")
	}
	input := strings.Repeat("输入\n", 50_000)
	req := command("sha256sum")
	req.Stdin = &input
	if got, err = p.Exec(ctx, req); err != nil || got.Stdout != digestOf(input)+"  -\n" {
		t.Errorf("stdin: %s, %v", toJSON(got), err)
	}

	got, err = p.Exec(ctx, command(`python3 -c 'print("OPENAI_API_KEY=sk-secret\n" + "a" * 12050 + "TAIL")'`))
	if err != nil {
		t.Fatal(err)
	}
	if !got.StdoutTruncated || got.OutputID == "" || !strings.HasPrefix(got.Stdout, "OPENAI_API_KEY=[REDACTED]\n") {
		t.Fatalf("long output: %s", toJSON(got))
	}
	if all := readAll(t, p.Project, OutputRequest{OutputID: got.OutputID, Stream: "stdout"}); all != "OPENAI_API_KEY=[REDACTED]\n"+strings.Repeat("a", 12050)+"TAIL\n" {
		t.Errorf("output pages have %d characters, ending with %q", len(all), all[max(0, len(all)-10):])
	}
}

// TestRealWSLExecSurvivesPkill checks that a command can end processes by the path of its own project, and
// that a killed launcher is not taken for the end of the command.
func TestRealWSLExecSurvivesPkill(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	p := newWSLProject(t, distro, wsltest.Dir(t, distro))
	got, err := p.Exec(t.Context(), command(`pkill -f "$PWD"; echo "after $?"`))
	if err != nil || got.Stdout != "after 1\n" || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Errorf("pkill must not match anything: %s, %v", toJSON(got), err)
	}
	got, err = p.Exec(t.Context(), command(`kill $PPID; while [ ! -e stop ]; do sleep 0.05; done; : >done`))
	if err != nil || got.ExitCode != nil || got.ProcessState != ProcessStillRunning || got.TimedOut {
		t.Errorf("the command is still running: %s, %v", toJSON(got), err)
	}
	p.mustWrite(t, "stop", "")
	waitFor(t, "the command to go on", func() bool {
		_, err := p.Stat(t.Context(), "done", false)
		return err == nil
	})
	got, err = p.Exec(t.Context(), command(`exit 15`))
	if err != nil || got.ExitCode == nil || *got.ExitCode != 15 || got.ProcessState != ProcessExited {
		t.Errorf("the command has ended: %s, %v", toJSON(got), err)
	}
}

// TestRealWSLExecEndsTheProcessGroup checks that a timeout and a canceled request end all Linux processes,
// not just wsl.exe. One of them ignores SIGTERM.
func TestRealWSLExecEndsTheProcessGroup(t *testing.T) {
	const script = `echo $$ >group
(trap '' TERM; while :; do echo c >>child.log; sleep 0.05; done) &
while :; do echo p >>parent.log; sleep 0.05; done`
	for _, mode := range []string{"timeout", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			distro := wsltest.Distro(t)
			p := newWSLProject(t, distro, wsltest.Dir(t, distro))
			// Any process that is not a zombie, and the sizes of the logs.
			state := func() (live, logs string) {
				out := wsltest.Run(t, distro, `cd "$1" && group=$(cat group) && [ "$group" -gt 1 ] &&
ps -eo pgid=,pid=,stat=,args= | awk -v g="$group" '$1 == g && $3 !~ /^Z/' && echo --- && wc -c parent.log child.log`, p.root)
				live, logs, _ = strings.Cut(out, "---\n")
				return live, logs
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := command(script)
			req.Timeout = 2
			polled := make(chan struct{})
			if mode != "cancel" {
				close(polled)
			} else {
				req.Timeout = 60
				if err := p.connect(ctx); err != nil {
					t.Fatal(err)
				}
				go func() {
					defer close(polled)
					defer cancel()
					for range 500 {
						if _, err := p.Stat(ctx, "child.log", false); err == nil || ctx.Err() != nil {
							return
						}
						time.Sleep(20 * time.Millisecond)
					}
				}()
			}
			got, err := p.Exec(ctx, req)
			cancel() // Exec may have failed early.
			<-polled
			if mode == "cancel" {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("got %+v, %v", got, err)
				}
			} else if err != nil || !got.TimedOut || got.ProcessState != ProcessTerminated || got.ExitCode != nil || got.ErrorCode != errs.Timeout {
				t.Errorf("got %s, %v", toJSON(got), err)
			}
			live, logs := state()
			if live != "" {
				t.Errorf("still running:\n%s", live)
			}
			time.Sleep(300 * time.Millisecond)
			if _, later := state(); later != logs || logs == "" {
				t.Errorf("the logs changed from %q to %q", logs, later)
			}
			if err := p.connect(t.Context()); err != nil || p.sessions.Load() != 1 {
				t.Errorf("the session must stay usable: %v, %d sessions", err, p.sessions.Load())
			}
		})
	}
}

func TestRealWSLJobs(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	p := newWSLProject(t, distro, wsltest.Dir(t, distro))
	// Jobs are stored in the home directory, which has to look the same afterwards.
	store := `"$HOME/.ghosthand-jobs/$(printf %s "$1" | sha256sum | cut -d ' ' -f 1)"`
	existed := wsltest.Run(t, distro, `[ -e "$HOME/.ghosthand-jobs" ] && echo yes || echo no`)
	jobID := "" // Set while the job may be running.
	t.Cleanup(func() {
		if jobID != "" { // The job writes to the store until it has ended.
			if got, err := p.JobKill(context.Background(), jobID); err != nil || got.State == "running" {
				t.Errorf("the job is left behind: %s, %v", toJSON(got), err)
			}
		}
		if out, err := wsltest.Output(distro, `rm -rf -- `+store+` &&
{ [ "$2" = yes ] || [ ! -d "$HOME/.ghosthand-jobs" ] || rmdir -- "$HOME/.ghosthand-jobs"; }`, p.root, existed); err != nil {
			t.Errorf("the job store is left behind: %v %s", err, out)
		}
	})
	ctx := t.Context()

	job, err := p.JobStart(ctx, "echo job-line-1; echo $$ >pid; sleep 300", ".")
	if err != nil {
		t.Fatal(err)
	}
	jobID = job.JobID
	if job.State != "running" || job.CWD != p.root {
		t.Errorf("start: %s", toJSON(job))
	}
	var status *JobStatusResult
	waitFor(t, "the log of the job", func() bool {
		status, err = p.JobStatus(ctx, JobStatusRequest{JobID: job.JobID})
		return err != nil || status.Content != ""
	})
	if err != nil || status.State != "running" || status.Content != "job-line-1\n" {
		t.Errorf("status: %s, %v", toJSON(status), err)
	}
	// The job does not depend on the session that has started it.
	if err := p.Close(); err != nil {
		t.Error(err)
	}
	if status, err = p.JobStatus(ctx, JobStatusRequest{JobID: job.JobID}); err != nil || status.State != "running" {
		t.Errorf("status after a reconnect: %s, %v", toJSON(status), err)
	}
	killed, err := p.JobKill(ctx, job.JobID)
	if err != nil || killed.State != "killed" {
		t.Errorf("kill: %s, %v", toJSON(killed), err)
	} else {
		jobID = ""
	}
	if out := wsltest.Run(t, distro, `kill -0 "$(cat "$1/pid")" 2>/dev/null && echo alive || echo gone`, p.root); out != "gone" {
		t.Errorf("the process of the job is %s", out)
	}
	list, err := p.JobList(ctx, 10, "all")
	if err != nil || list.TotalJobs != 1 || len(list.Jobs) != 1 || list.Jobs[0].JobID != job.JobID || list.Jobs[0].State != "killed" {
		t.Errorf("list: %s, %v", toJSON(list), err)
	}
	pruned, err := p.JobPrune(ctx, JobPruneRequest{All: true})
	if err != nil || !slices.Equal(pruned.PrunedJobIDs, []string{job.JobID}) || pruned.KeptCount != 0 {
		t.Errorf("prune: %s, %v", toJSON(pruned), err)
	}
	if list, err = p.JobList(ctx, 10, "all"); err != nil || list.TotalJobs != 0 {
		t.Errorf("list after prune: %s, %v", toJSON(list), err)
	}
}

// TestRealWSLAgentKilled ends the file agent with SIGKILL while an operation is using it.
func TestRealWSLAgentKilled(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	p := newWSLProject(t, distro, wsltest.Dir(t, distro))
	ctx := t.Context()
	var armed atomic.Bool
	var attempts atomic.Int32
	kill := func(fs backend.FileSystem) error {
		// The agent is identified by a file that only it has open.
		marker := fmt.Sprintf("%s/.agent-%d", p.root, p.sessions.Load())
		file, err := fs.Open(ctx, marker, backend.OpenOptions{Mode: backend.OpenCreateExclusive})
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		return wsltest.KillAgent(distro, marker)
	}
	p.onOpen = func(fs backend.FileSystem, _ backend.OpenOptions) {
		attempts.Add(1)
		if armed.CompareAndSwap(true, false) {
			if err := kill(fs); err != nil {
				t.Errorf("cannot kill the agent: %v", err)
			}
		}
	}
	check := func(what string, wantAttempts, wantSessions int32) {
		t.Helper()
		if got := attempts.Swap(0); got != wantAttempts || p.sessions.Load() != wantSessions {
			t.Errorf("%s: %d attempts and %d sessions, want %d and %d", what, got, p.sessions.Load(), wantAttempts, wantSessions)
		}
	}
	p.mustWrite(t, "a.txt", "old\n")
	check("first write", 1, 1)

	armed.Store(true)
	p.wantContent(t, "a.txt", "old\n")
	check("read with a killed agent", 2, 2)

	armed.Store(true)
	_, err := p.Write(ctx, WriteRequest{Path: "a.txt", Content: "new\n"})
	wantErrorCode(t, "write with a killed agent", err, errs.ConnectionFailed)
	check("write with a killed agent", 1, 2)
	if got := wsltest.Run(t, distro, `cat "$1/a.txt"`, p.root); got != "old" {
		t.Errorf("the failed write left %q", got)
	}

	p.mustWrite(t, "a.txt", "newer\n")
	check("next write", 1, 3)
	p.wantContent(t, "a.txt", "newer\n")
	check("next read", 1, 3)

	// An agent that dies between two operations is noticed before the next one, or by its first request.
	if err := kill(p.Project.sessions.Current().(observedSession).fs.FileSystem); err != nil {
		t.Fatal(err)
	}
	if list, err := p.List(ctx, ".", 100); err != nil || len(list.Entries) == 0 {
		t.Errorf("ls after the agent died: %v", err)
	}
	check("ls after the agent died", 0, 4)
	p.wantNoTemp(t)
}

// TestRealWSLDrvFs works on a Windows directory. It has no owners by default, and depending on the version of
// WSL no hard links either.
func TestRealWSLDrvFs(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	dir, root := wsltest.WindowsDir(t, distro)
	p := newWSLProject(t, distro, root)
	ctx := t.Context()
	wantFile := func(name, want string) {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, want)
		}
	}
	created := p.mustWrite(t, "sub/中文.txt", "one\ntwo\n")
	wantFile("sub/中文.txt", "one\ntwo\n")
	if replaced := p.mustWrite(t, "sub/中文.txt", "1\ntwo\n"); replaced.AtomicMethod != atomicPosixRename {
		t.Errorf("overwrite: %s", toJSON(replaced))
	}
	_, err := p.Patch(ctx, "sub/中文.txt", edits("two", "2"), created.SHA256)
	wantErrorCode(t, "outdated digest", err, errs.SHA256Conflict)
	if _, err := p.Patch(ctx, "sub/中文.txt", edits("two", "2"), digestOf("1\ntwo\n")); err != nil {
		t.Errorf("patch: %v", err)
	}
	wantFile("sub/中文.txt", "1\n2\n")

	hasLinks := wsltest.Run(t, distro, `cd "$1" && : >probe && if ln probe probe2 2>/dev/null; then echo yes; else echo no; fi; rm -f probe probe2`, root)
	wantMethod := map[string]string{"yes": atomicHardlink, "no": atomicRename}[hasLinks]
	t.Logf("hard links on DrvFs: %s", hasLinks)
	exclusive, err := p.Write(ctx, WriteRequest{Path: "exclusive", Content: "mine", CreateOnly: true})
	if err != nil || exclusive.AtomicMethod != wantMethod {
		t.Errorf("create_only: %s, %v, want %s", toJSON(exclusive), err, wantMethod)
	}
	_, err = p.Write(ctx, WriteRequest{Path: "exclusive", Content: "yours", CreateOnly: true})
	wantErrorCode(t, "create_only over a file", err, errs.TargetExists)
	wantFile("exclusive", "mine")

	// The primitives behind that, including the race that the check above hides.
	fs := p.Project.sessions.Current().FS()
	if err := fs.Link(ctx, root+"/exclusive", root+"/linked"); (err == nil) != (hasLinks == "yes") || err != nil && !errors.Is(err, backend.ErrUnsupported) {
		t.Errorf("Link: %v", err)
	}
	if err := fs.Rename(ctx, root+"/sub/中文.txt", root+"/exclusive"); !errors.Is(err, backend.ErrExists) {
		t.Errorf("Rename over a file: %v", err)
	}
	wantFile("exclusive", "mine")
	if err := fs.Rename(ctx, root+"/exclusive", root+"/renamed"); err != nil {
		t.Errorf("Rename: %v", err)
	}
	wantFile("renamed", "mine")
	// A directory never has hard links. So on every version, this gets EPERM from link and has to go on with
	// renameat2.
	if err := errors.Join(fs.Mkdir(ctx, root+"/dir"), fs.Mkdir(ctx, root+"/taken")); err != nil {
		t.Fatal(err)
	}
	if err := fs.Link(ctx, root+"/dir", root+"/linked-dir"); !errors.Is(err, backend.ErrUnsupported) {
		t.Errorf("Link of a directory: %v", err)
	}
	if err := fs.Rename(ctx, root+"/dir", root+"/taken"); !errors.Is(err, backend.ErrExists) {
		t.Errorf("Rename with renameat2 over a directory: %v", err)
	}
	// Whether DrvFs supports the flag for that depends on the kernel. If not, nothing may change.
	left := "moved"
	if err := fs.Rename(ctx, root+"/dir", root+"/moved"); err != nil {
		left = "dir"
		if t.Logf("renameat2 on DrvFs: %v", err); !errors.Is(err, backend.ErrUnsupported) {
			t.Errorf("Rename with renameat2: %v", err)
		}
	}
	for _, name := range []string{"dir", "moved"} {
		if _, err := os.Stat(filepath.Join(dir, name)); (err == nil) != (name == left) {
			t.Errorf("%s after Rename with renameat2: %v", name, err)
		}
	}
	// Without metadata, this must not look like a missing permission.
	foreign := 12345
	if err := fs.Chown(ctx, root+"/renamed", &foreign, &foreign); err != nil && !errors.Is(err, backend.ErrUnsupported) {
		t.Errorf("Chown: %v", err)
	}
	if err := fs.Chmod(ctx, root+"/renamed", 0o600); err != nil && !errors.Is(err, backend.ErrUnsupported) {
		t.Errorf("Chmod: %v", err)
	}
	p.wantNoTemp(t)

	// On a case-insensitive file system, deleting Foo.txt after the upload would delete the new foo.txt.
	putLocal(t, dir, "site/Foo.txt", "old")
	putLocal(t, dir, "site/keep.txt", "same")
	source := localDir(t, map[string]string{"foo.txt": "new", "keep.txt": "same"})
	result, err := p.Sync(ctx, SyncRequest{LocalDir: source, Path: "site", Delete: true, Concurrency: 4})
	if err != nil || !slices.Equal(result.Created, []string{"foo.txt"}) || !slices.Equal(result.Deleted, []string{"Foo.txt"}) || result.UnchangedCount != 1 {
		t.Fatalf("sync: %s, %v", toJSON(result), err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "site"))
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if err != nil || !slices.Equal(names, []string{"foo.txt", "keep.txt"}) {
		t.Errorf("after the sync: %q, %v", names, err)
	}
	wantFile("site/foo.txt", "new")
}

func TestRealWSLSync(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	p := newWSLProject(t, distro, wsltest.Dir(t, distro))
	ctx := t.Context()
	wsltest.Run(t, distro, `cd "$1" && mkdir -p site/old/deep && echo x >site/old/deep/gone.txt && echo stale >site/a.txt && echo x >site/gone.txt`, p.root)
	files := map[string]string{"a.txt": "a\n", "子/b.txt": "乙\n", "子/deep/c.txt": "c\n", "big.bin": strings.Repeat("0123456789", 200_000)}
	for i := range 6 {
		files[fmt.Sprintf("many/%d.txt", i)] = strconv.Itoa(i)
	}
	req := SyncRequest{LocalDir: localDir(t, files), Path: "site", Delete: true, DryRun: true, Concurrency: 4}
	tree := func() string {
		return wsltest.Run(t, distro, `cd "$1/site" && find . -mindepth 1 -type d | LC_ALL=C sort && find . -type f -exec sha256sum {} + | LC_ALL=C sort -k 2`, p.root)
	}
	before := tree()
	check := func(what string, got *SyncResult, err error, mode string, transferred int) {
		t.Helper()
		if err != nil || len(got.Created) != len(files)-1 || !slices.Equal(got.Updated, []string{"a.txt"}) ||
			!slices.Equal(got.Deleted, []string{"gone.txt", "old/deep/gone.txt"}) || !slices.Equal(got.DeletedDirs, []string{"old/deep", "old"}) ||
			got.TransferMode != mode || got.FilesTransferred != transferred {
			t.Fatalf("%s: %s, %v", what, toJSON(got), err)
		}
	}
	got, err := p.Sync(ctx, req)
	check("dry run", got, err, transferNone, 0)
	if after := tree(); after != before || p.maxOpenFiles.Load() != 0 {
		t.Errorf("a dry run changed the target:\n%s", after)
	}

	req.DryRun = false
	got, err = p.Sync(ctx, req)
	check("sync", got, err, transferSFTP, len(files))
	if parallel := p.maxOpenFiles.Load(); parallel != 1 {
		t.Errorf("%d files were uploaded at once, want 1", parallel)
	}
	want := "./many\n./子\n./子/deep"
	for _, name := range slices.Sorted(maps.Keys(files)) {
		want += "\n" + digestOf(files[name]) + "  ./" + name
	}
	if after := tree(); after != want {
		t.Errorf("after the sync:\n%s\nwant:\n%s", after, want)
	}
	p.wantNoTemp(t)

	got, err = p.Sync(ctx, req)
	if err != nil || got.TransferMode != transferNone || got.UnchangedCount != len(files) || got.FilesTransferred != 0 ||
		len(got.Created)+len(got.Updated)+len(got.Deleted)+len(got.DeletedDirs) != 0 {
		t.Errorf("second sync: %s, %v", toJSON(got), err)
	}
}

func TestRealWSLTargets(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	want := strings.Split(wsltest.Run(t, "*", `echo "$WSL_DISTRO_NAME"; id -un`), "\n") // The name may have spaces.
	info, err := newWSLProject(t, "*", "/tmp").Info(t.Context())
	if err != nil || info.WSLDistro != want[0] || info.Target != "wsl:"+want[1]+"@"+want[0] {
		t.Errorf("default distribution: %s, %v, want %q", toJSON(info), err, want)
	}

	_, err = newWSLProject(t, "ghosthand-no-such-distro", "/tmp").Info(t.Context())
	wantErrorCode(t, "missing distribution", err, errs.ConfigInvalid)
	p := newWSLProject(t, distro, "/tmp")
	p.settings.WSLUser = "ghosthand-no-such-user"
	_, err = p.Info(t.Context())
	wantErrorCode(t, "missing user", err, errs.ConfigInvalid)
	_, err = newWSLProject(t, distro, "/tmp/ghosthand-no-such-dir").Info(t.Context())
	wantErrorCode(t, "missing root", err, errs.PathNotFound)
}
