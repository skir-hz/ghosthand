package ops

import (
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// newLinuxRemote is a project whose server runs commands on this machine and serves its files. It returns
// the project root. Commands get the environment variables env in addition.
func newLinuxRemote(t *testing.T, env ...string) (*remote, string) {
	t.Helper()
	if exec.Command("python3", "-c", "import sys; sys.exit(sys.version_info < (3, 9))").Run() != nil {
		t.Skip("python3 (3.9+) is not installed")
	}
	root := localDir(t, nil)
	r := newRemote(t, func(s *config.Settings) { s.Root = root })
	r.RealFiles = true
	r.Server.Exec = func(cmd *sshtest.Command) int {
		shell := exec.Command("/bin/sh", "-c", cmd.Line)
		shell.Env = append(os.Environ(), env...)
		shell.Stdout, shell.Stderr = cmd.Stdout, cmd.Stderr
		stdin, err := shell.StdinPipe() // Unlike with Stdin, Wait does not wait for the end of the input.
		if err != nil || shell.Start() != nil {
			return 255
		}
		go func() {
			_, _ = io.Copy(stdin, cmd.Stdin)
			_ = stdin.Close()
		}()
		_ = shell.Wait()
		return shell.ProcessState.ExitCode()
	}
	return r, root
}

func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(name)
		rel, _ := filepath.Rel(root, name)
		files[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func statOf(t *testing.T, name string) (mode fs.FileMode, uid, gid int) {
	t.Helper()
	info, err := os.Lstat(name)
	if err != nil {
		t.Fatal(err)
	}
	owner := info.Sys().(*syscall.Stat_t)
	return info.Mode(), int(owner.Uid), int(owner.Gid)
}

// binDir is a PATH with only the given tools.
func binDir(t *testing.T, tools ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, tool := range tools {
		full, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(full, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestLinuxSync runs the real scripts, and the same sync without them.
func TestLinuxSync(t *testing.T) {
	const awkward = "it's $HOME\n\"中 😀\""
	files := map[string]string{
		"new": "new", "empty": "", "run.sh": "#!", "sub/deep/big": payload(9*fileChunkSize + 5), awkward + "/" + awkward: "x",
		"changed": "after", "same": "same", "exact": payload(2 * fileChunkSize),
	}
	local := localDir(t, files)
	putLocal(t, local, "hollow/", "")
	if err := os.Chmod(filepath.Join(local, "run.sh"), 0o744); err != nil {
		t.Fatal(err)
	}
	for mode, env := range map[string][]string{"stream": nil, "sftp": {"PATH=" + binDir(t)}} {
		r, root := newLinuxRemote(t, env...)
		dist := filepath.Join(root, "dist")
		for name, content := range map[string]string{"changed": "before", "same": "same", "old/x": "x", "logs/keep.log": "x"} {
			putLocal(t, dist, name, content)
		}
		if err := os.Chmod(filepath.Join(dist, "changed"), 0o640|fs.ModeSetgid); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc", filepath.Join(dist, "old link")); err != nil {
			t.Fatal(err)
		}
		request := func(q *SyncRequest) { q.Delete, q.Excludes = true, []string{"logs/"} }
		for _, dryRun := range []bool{true, false} {
			got, err := r.sync(t.Context(), local, func(q *SyncRequest) { request(q); q.DryRun = dryRun })
			if err != nil {
				t.Fatalf("%s: %v", mode, err)
			}
			created := []string{"new", "empty", "run.sh", "sub/deep/big", awkward + "/" + awkward, "exact"}
			slices.Sort(created)
			wantLists(t, mode, got, strings.Join(created, " "), "changed", "old link old/x", "old")
			if want := map[bool]string{true: "none", false: mode}[dryRun]; got.UnchangedCount != 1 || got.TransferMode != want {
				t.Errorf("%s: %s", mode, toJSON(got))
			}
		}
		want := maps.Clone(files)
		want["logs/keep.log"] = "x"
		sameFiles(t, mode, readTree(t, dist), want)
		for name, want := range map[string]fs.FileMode{"new": 0o644, "run.sh": 0o755, "changed": 0o640 | fs.ModeSetgid} {
			if got, _, _ := statOf(t, filepath.Join(dist, name)); got != want {
				t.Errorf("%s: mode of %s is %v", mode, name, got)
			}
		}
		if info, err := os.Stat(filepath.Join(dist, "hollow")); err != nil || !info.IsDir() {
			t.Errorf("%s: %v", mode, err)
		}
		got, err := r.sync(t.Context(), local, request)
		if err != nil || got.UnchangedCount != len(files) || got.TransferMode != "none" {
			t.Errorf("%s, again: %v, %s", mode, err, toJSON(got))
		}
	}
}

// TestLinuxSyncOwner changes the owner in both ways. Only root can give files away.
func TestLinuxSyncOwner(t *testing.T) {
	groups, _ := os.Getgroups()
	groups = append(groups, os.Getgid())
	owner, uid, gid := ":"+strconv.Itoa(groups[0]), os.Getuid(), groups[0]
	if os.Getuid() == 0 {
		owner, uid, gid = "1234:2345", 1234, 2345
	}
	for mode, tc := range map[string]struct {
		env   []string
		files map[string]string
	}{
		"stream":     {nil, map[string]string{"sub/new": "x", "changed": "x"}},
		"python":     {nil, map[string]string{"sub/new": "x"}},
		"only xargs": {[]string{"PATH=" + binDir(t, "xargs", "chown")}, map[string]string{"sub/new": "x", "changed": "x"}},
	} {
		r, root := newLinuxRemote(t, tc.env...)
		dist := filepath.Join(root, "dist")
		putLocal(t, dist, "untouched", "x")
		putLocal(t, dist, "changed", "before")
		if err := os.Symlink("untouched", filepath.Join(dist, "link")); err != nil {
			t.Fatal(err)
		}
		if _, err := r.sync(t.Context(), localDir(t, tc.files), func(q *SyncRequest) { q.Chown, q.Mode = &owner, intp(0o4750) }); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		names := []string{"", "sub", "sub/new"}
		if _, ok := tc.files["changed"]; ok {
			names = append(names, "changed")
		}
		for _, name := range names {
			if _, u, g := statOf(t, filepath.Join(dist, name)); u != uid || g != gid {
				t.Errorf("%s: %q belongs to %d:%d", mode, name, u, g)
			}
		}
		if _, u, g := statOf(t, filepath.Join(dist, "untouched")); u != os.Getuid() || g != os.Getgid() {
			t.Errorf("%s: an unrelated file belongs to %d:%d", mode, u, g)
		}
		if got, _, _ := statOf(t, filepath.Join(dist, "sub/new")); mode == "stream" && got != 0o750|fs.ModeSetuid {
			t.Errorf("%s: mode %v", mode, got)
		}

		if os.Getuid() == 0 {
			continue
		}
		local := localDir(t, map[string]string{"a": "a", "b": "b"})
		if mode == "python" {
			local = localDir(t, map[string]string{"a": "a"})
		}
		root0 := "0:0"
		_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Path, q.Chown = "denied", &root0 })
		wantError(t, mode, err, errs.PermissionDenied, root+"/denied")
		r.wantNoLinuxTemp(t, root)
	}
}

func (r *remote) wantNoLinuxTemp(t *testing.T, root string) {
	t.Helper()
	for name := range readTree(t, root) {
		if strings.HasSuffix(name, ".tmp") {
			t.Errorf("%s is left", name)
		}
	}
}

// TestLinuxSyncStripsSetID checks that a file does not keep its setuid bit when it gets another owner.
func TestLinuxSyncStripsSetID(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	r, root := newLinuxRemote(t)
	local := localDir(t, map[string]string{"a": "new", "b": "new"})
	for name, tc := range map[string]struct {
		owner *string
		uid   int
		mode  fs.FileMode
	}{"kept owner": {nil, 77, 0o755 | fs.ModeSetuid}, "new owner": {strp("1234"), 1234, 0o755}} {
		file := filepath.Join(root, "dist", "a")
		putLocal(t, root, "dist/a", "old")
		if err := os.Chown(file, 77, 78); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(file, 0o755|fs.ModeSetuid); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(root, "dist", "b"))
		got, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Chown = tc.owner })
		if err != nil || got.TransferMode != "stream" {
			t.Fatalf("%s: %v", name, err)
		}
		if mode, uid, gid := statOf(t, file); mode != tc.mode || uid != tc.uid || gid != 78 {
			t.Errorf("%s: %v %d:%d", name, mode, uid, gid)
		}
	}
}

// TestLinuxSyncStreamFailures lets things change between the manifest and the stream.
func TestLinuxSyncStreamFailures(t *testing.T) {
	big := payload(3 * fileChunkSize)
	for name, tc := range map[string]struct {
		change     func(local, dist string) error
		owner      *string
		code, text string
		arrives    []string
	}{
		"unknown user":  {owner: strp("no-such-user"), code: errs.InvalidArgument, text: "unknown user"},
		"unknown group": {owner: strp(":no-such-group"), code: errs.InvalidArgument, text: "unknown group"},
		"target became a symlink": {change: func(_, dist string) error {
			if err := os.RemoveAll(dist); err != nil {
				return err
			}
			return os.Symlink("/etc", dist)
		}, code: errs.InvalidArgument, text: "must not be a symlink"},
		"directory became a symlink": {change: func(_, dist string) error { return os.Symlink(os.TempDir(), filepath.Join(dist, "sub")) },
			code: errs.InvalidArgument, text: "is a symlink, not a directory"},
		"file exists meanwhile": {change: func(_, dist string) error { return os.WriteFile(filepath.Join(dist, "b"), []byte("theirs"), 0o600) },
			code: errs.TargetExists, text: "already exists: b", arrives: []string{"a"}},
		"local file changes": {change: func(local, _ string) error {
			return os.WriteFile(filepath.Join(local, "b"), []byte("x"+big[1:]), 0o600)
		},
			code: errs.IOError, text: "changed content", arrives: []string{"a"}},
		"local file grows": {change: func(local, _ string) error { return os.WriteFile(filepath.Join(local, "b"), []byte(big+"x"), 0o600) },
			code: errs.IOError, text: "changed size", arrives: []string{"a"}},
	} {
		r, root := newLinuxRemote(t)
		dist := filepath.Join(root, "dist")
		putLocal(t, dist, "obsolete", "x")
		local := localDir(t, map[string]string{"a": "a", "b": big, "sub/c": "c"})
		run := r.Server.Exec
		r.Server.Exec = func(cmd *sshtest.Command) int {
			status := run(cmd)
			if tc.change != nil && !strings.Contains(cmd.Line, "zlib") {
				if err := tc.change(local, dist); err != nil {
					t.Error(err)
				}
			}
			return status
		}
		_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete, q.Chown = true, tc.owner })
		wantError(t, name, err, tc.code, dist)
		if err != nil && !strings.Contains(err.Error(), tc.text) {
			t.Errorf("%s: %v", name, err)
		}
		if name == "target became a symlink" {
			continue
		}
		left := readTree(t, dist)
		if left["b"] == big || left["obsolete"] != "x" || (left["a"] == "a") != slices.Contains(tc.arrives, "a") {
			t.Errorf("%s: %q is left", name, slices.Collect(maps.Keys(left)))
		}
		r.wantNoLinuxTemp(t, root)
	}
}
