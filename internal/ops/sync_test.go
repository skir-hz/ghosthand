package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// sync runs a sync to /srv/app/dist unless change says something else.
func (r *remote) sync(ctx context.Context, local string, change func(*SyncRequest)) (*SyncResult, error) {
	request := SyncRequest{LocalDir: local, Path: "dist", Concurrency: 4}
	if change != nil {
		change(&request)
	}
	return r.Sync(ctx, request)
}

// remoteFiles returns the content of all regular files below a remote directory.
func (r *remote) remoteFiles(dir string) map[string]string {
	files := map[string]string{}
	for _, name := range r.FS.Names(dir) {
		if node := r.FS.Get(name); node.Mode.IsRegular() {
			files[strings.TrimPrefix(name, dir+"/")] = string(node.Data)
		}
	}
	return files
}

func sameFiles(t *testing.T, name string, got, want map[string]string) {
	t.Helper()
	for file, content := range want {
		if data, ok := got[file]; !ok || data != content {
			t.Errorf("%s: %s has %d bytes (exists: %v), want %d", name, file, len(data), ok, len(content))
		}
	}
	for file := range got {
		if _, ok := want[file]; !ok {
			t.Errorf("%s: unexpected %s", name, file)
		}
	}
}

func wantLists(t *testing.T, name string, got *SyncResult, created, updated, deleted, deletedDirs string) {
	t.Helper()
	for _, list := range []struct {
		name string
		got  []string
		want string
	}{{"created", got.Created, created}, {"updated", got.Updated, updated}, {"deleted", got.Deleted, deleted}, {"deleted_dirs", got.DeletedDirs, deletedDirs}} {
		if list.got == nil || strings.Join(list.got, " ") != list.want {
			t.Errorf("%s: %s %q, want %q", name, list.name, list.got, list.want)
		}
	}
}

func TestSyncOverSFTP(t *testing.T) {
	r := newRemote(t, nil) // Without any command on the target.
	big := payload(3*fileChunkSize + 5)
	files := map[string]string{"new.txt": "new", "changed": "after", "same": "same", "empty": "", "sub/deep/big": big, "same size": "abc", "hollow/": ""}
	local := localDir(t, files)
	delete(files, "hollow/")
	r.FS.Add("/srv/app/dist/changed", sshtest.Node{Mode: 0o640 | os.ModeSetuid, Data: []byte("before"), UID: 3, GID: 4})
	r.FS.File("/srv/app/dist/same", "same")
	r.FS.File("/srv/app/dist/same size", "xyz")
	r.FS.File("/srv/app/dist/old/a/x", "x")
	r.FS.File("/srv/app/dist/old/b", "x")
	r.FS.Symlink("/srv/app/dist/old link", "/etc")
	r.FS.File("/srv/app/dist/sub/keep.log", "log")
	r.FS.File("/srv/app/dist/cache/data", "x")
	r.FS.Dir("/srv/app/dist/cache2")
	r.FS.Add("/srv/app/dist/run/socket", sshtest.Node{Mode: os.ModeSocket | 0o600})
	request := func(q *SyncRequest) { q.Delete, q.Excludes = true, []string{"*.log", "cache/", "/cache2"} }

	const created, updated = "empty new.txt sub/deep/big", "changed same size"
	const deleted, dirs = "old link old/a/x old/b", "old/a old"
	changes := r.changesOf(func() {
		got, err := r.sync(t.Context(), local, func(q *SyncRequest) { request(q); q.DryRun = true })
		if err != nil {
			t.Fatal(err)
		}
		wantLists(t, "dry run", got, created, updated, deleted, dirs)
		if !got.DryRun || got.UnchangedCount != 1 || got.TransferMode != "none" || got.BytesTransferred != 0 || got.FilesTransferred != 0 || got.Path != "/srv/app/dist" {
			t.Errorf("dry run: %s", toJSON(got))
		}
	})
	if len(changes) != 0 {
		t.Errorf("a dry run changed %q", changes)
	}
	if opened := r.FS.Opened(); !slices.Equal(opened, []string{"/srv/app/dist/same", "/srv/app/dist/same size"}) &&
		!slices.Equal(opened, []string{"/srv/app/dist/same size", "/srv/app/dist/same"}) {
		t.Errorf("only files of the same size need a digest, but %q were read", opened)
	}

	ctx, events := recordEvents(t)
	var got *SyncResult
	changes = r.changesOf(func() {
		var err error
		if got, err = r.sync(ctx, local, request); err != nil {
			t.Fatal(err)
		}
	})
	wantLists(t, "sync", got, created, updated, deleted, dirs)
	wantKeys(t, got, "local_dir", "dry_run", "delete", "created", "updated", "deleted", "deleted_dirs", "unchanged_count",
		"skipped_symlinks", "bytes_transferred", "files_transferred", "transfer_mode", "duration_ms")
	size := int64(len(big) + len("new"+"after"+"abc"))
	if got.TransferMode != "sftp" || got.FilesTransferred != 5 || got.BytesTransferred != size || got.LocalDir != local || !got.Delete || got.DryRun {
		t.Errorf("%s", toJSON(got))
	}
	want := map[string]string{"sub/keep.log": "log", "cache/data": "x"}
	for name, content := range files {
		want[name] = content
	}
	sameFiles(t, "sync", r.remoteFiles("/srv/app/dist"), want)
	for name, exists := range map[string]bool{"hollow": true, "cache2": true, "run/socket": true, "old": false, "old link": false} {
		if (r.FS.Get("/srv/app/dist/"+name) != nil) != exists {
			t.Errorf("%s exists: %v", name, !exists)
		}
	}
	if node := r.FS.Get("/srv/app/dist/changed"); node.Mode != 0o640|os.ModeSetuid || node.UID != 3 || node.GID != 4 {
		t.Errorf("owner and mode are lost: %+v", node)
	}
	if node := r.FS.Get("/srv/app/dist/new.txt"); node.Mode != 0o644 {
		t.Errorf("mode of a new file: %v", node.Mode)
	}
	wantPhases(t, changes, got)
	r.wantNoTemp(t, "sync")
	last := (*events)[len(*events)-1]
	if last["elapsed_ms"] = 0; toJSON(last) != fmt.Sprintf(`{"bytes_transferred":%d,"elapsed_ms":0,"event":"transfer_progress","files_done":5,"files_total":5,"final":true,"op":"sync","total_bytes":%d}`, size, size) {
		t.Errorf("last event: %s", toJSON(last))
	}

	ctx, events = recordEvents(t)
	changes = r.changesOf(func() {
		got, err := r.sync(ctx, local, request)
		if err != nil {
			t.Fatal(err)
		}
		wantLists(t, "nothing to do", got, "", "", "", "")
		if got.TransferMode != "none" || got.UnchangedCount != 6 {
			t.Errorf("nothing to do: %s", toJSON(got))
		}
	})
	if len(changes) != 0 || len(*events) != 0 {
		t.Errorf("nothing to do: %q, %v", changes, *events)
	}
}

// wantPhases checks that all new files are in place before any other is replaced, and those before anything
// is deleted.
func wantPhases(t *testing.T, changes []string, result *SyncResult) {
	t.Helper()
	first, last := map[string]int{}, map[string]int{}
	phaseOf := map[string]string{}
	for phase, names := range map[string][]string{"create": result.Created, "update": result.Updated, "delete": result.Deleted, "prune": result.DeletedDirs} {
		for _, name := range names {
			phaseOf[path.Join(result.Path, name)] = phase
		}
	}
	for i, change := range changes {
		kind, name, _ := strings.Cut(change, " ")
		phase := phaseOf[name]
		if phase == "" || kind == sshtest.Mkdir {
			continue
		}
		if _, seen := first[phase]; !seen {
			first[phase] = i
		}
		last[phase] = i
	}
	order := []string{"create", "update", "delete", "prune"}
	for i := 1; i < len(order); i++ {
		if len(phaseOf) > 0 && last[order[i-1]] > first[order[i]] {
			t.Errorf("%s and %s overlap: %q", order[i-1], order[i], changes)
		}
	}
}

func TestSyncValidation(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"a": "a"})
	for name, tc := range map[string]struct {
		change     func(*SyncRequest)
		code, path string
	}{
		"path outside":      {func(q *SyncRequest) { q.Path = "../x" }, errs.PathOutsideRoot, "../x"},
		"empty path":        {func(q *SyncRequest) { q.Path = "" }, errs.InvalidArgument, ""},
		"relative local":    {func(q *SyncRequest) { q.LocalDir = "x" }, errs.InvalidArgument, "/srv/app/dist"},
		"missing local":     {func(q *SyncRequest) { q.LocalDir += "/gone" }, errs.PathNotFound, "/srv/app/dist"},
		"local file":        {func(q *SyncRequest) { q.LocalDir += "/a" }, errs.InvalidArgument, "/srv/app/dist"},
		"empty exclude":     {func(q *SyncRequest) { q.Excludes = []string{"a", ""} }, errs.InvalidArgument, "/srv/app/dist"},
		"NUL in an exclude": {func(q *SyncRequest) { q.Excludes = []string{"a\x00"} }, errs.InvalidArgument, "/srv/app/dist"},
		"negative mode":     {func(q *SyncRequest) { q.Mode = intp(-1) }, errs.InvalidArgument, "/srv/app/dist"},
		"large mode":        {func(q *SyncRequest) { q.Mode = intp(0o10000) }, errs.InvalidArgument, "/srv/app/dist"},
		"no concurrency":    {func(q *SyncRequest) { q.Concurrency = 0 }, errs.InvalidArgument, "/srv/app/dist"},
		"much concurrency":  {func(q *SyncRequest) { q.Concurrency = 17 }, errs.InvalidArgument, "/srv/app/dist"},
	} {
		_, err := r.sync(t.Context(), local, tc.change)
		wantError(t, name, err, tc.code, tc.path)
	}
	for _, owner := range []string{"", "-root", "root:grp:extra", "bad user", "user;rm -rf /", ":", "a\n", "用户"} {
		_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Chown = &owner })
		wantError(t, owner, err, errs.InvalidArgument, "/srv/app/dist")
	}
	for _, owner := range []string{"root", "www-data:www-data", "1000:", ":33", "a.b_c:d-e"} {
		if err := (&SyncRequest{Concurrency: 1, Mode: intp(0o7777), Chown: &owner}).check(); err != nil {
			t.Errorf("%q: %v", owner, err)
		}
	}
	if r.Accepted() != 0 {
		t.Error("invalid requests must not connect")
	}
}

func TestSyncTargets(t *testing.T) {
	restricted := func(s *config.Settings) { s.WritableRoots = []string{"/web", "/alias", "/absent"} }
	for _, tc := range []struct {
		change func(*config.Settings)
		path   string
		want   string // Canonical path, with a "+" if it does not exist, or an error code.
	}{
		{nil, ".", "/srv/app"},
		{nil, "dir", "/srv/app/dir"},
		{nil, "dir/x/y", "+/srv/app/dir/x/y"},
		{nil, "inner/x", "+/srv/app/dir/x"},
		{nil, "inner", errs.InvalidArgument},
		{nil, "out", errs.InvalidArgument},
		{nil, "out/x", errs.PathOutsideRoot},
		{nil, "dangling/x", errs.PathOutsideRoot},
		{nil, "dangling inside/x", errs.NotADirectory},
		{nil, "file link/x", errs.NotADirectory},
		{nil, "file", errs.NotADirectory},
		{nil, "file/x", errs.NotADirectory},
		{nil, "/web", "/web"},
		{nil, "/web/x", "+/web/x"},
		{nil, "/web/x/y/z", "+/web/x/y/z"},
		{nil, "/alias/x", "+/web/x"},
		{nil, "/alias/x/y", "+/web/x/y"},
		{nil, "/alias", errs.InvalidArgument},
		{nil, "/srv/app/file", errs.NotADirectory},
		{nil, "/srv/app/file/x", errs.NotADirectory},
		{nil, "/new", "+/new"},
		{restricted, "dir", "/srv/app/dir"},
		{restricted, "/web", "/web"},
		{restricted, "/alias", "/web"}, // Configured as such.
		{restricted, "/alias/x", "+/web/x"},
		{restricted, "/web/site", "/web/site"},
		{restricted, "/web/x/y", "+/web/x/y"},
		{restricted, "/web/self", errs.InvalidArgument}, // A symlink to the writable root.
		{restricted, "/web/out/x", errs.PathOutsideRoot},
		{restricted, "/web/site/up/x", "+/web/x"},
		{restricted, "/web/index", errs.NotADirectory},
		{restricted, "/web/index/sub", errs.PathNotFound},
		{restricted, "/etc", errs.PathOutsideRoot},
		{restricted, "/etc/x", errs.PathOutsideRoot},
		{restricted, "/srv/app/dir", errs.PathOutsideRoot},
		{restricted, "/", errs.PathOutsideRoot},
		{func(s *config.Settings) { s.RestrictToRoot = true }, "/web", errs.PathOutsideRoot},
	} {
		for _, strict := range []bool{false, true} {
			r := newRemote(t, tc.change)
			r.FS.StrictRealpath = strict
			for _, dir := range []string{"/srv/app/dir", "/web/site", "/etc"} {
				r.FS.Dir(dir)
			}
			r.FS.File("/srv/app/file", "")
			r.FS.File("/web/index", "")
			for link, target := range map[string]string{
				"/srv/app/inner": "dir", "/srv/app/out": "/etc", "/srv/app/dangling": "/gone", "/srv/app/dangling inside": "gone",
				"/srv/app/file link": "file", "/alias": "/web", "/web/self": "/web", "/web/out": "/etc", "/web/site/up": "..",
			} {
				r.FS.Symlink(link, target)
			}
			var got string
			err := r.sessions.WithSession(t.Context(), func(s backend.Session) error {
				target, exists, err := resolveSyncTarget(t.Context(), s, tc.path, r.settings)
				if got = target; !exists {
					got = "+" + got
				}
				return err
			})
			if public, ok := errs.As(err); ok {
				got = public.ErrorCode
			} else if err != nil {
				got = err.Error()
			}
			if got != tc.want && !(strict && tc.path == "dangling/x" && got == errs.NotADirectory) {
				t.Errorf("%s (restricted: %v, strict: %v): got %s, want %s", tc.path, tc.change != nil, strict, got, tc.want)
			}
			if changes := r.FS.Changes(); len(changes) != 0 {
				t.Errorf("%s: %q", tc.path, changes)
			}
		}
	}
}

func TestSyncIntoMissingTarget(t *testing.T) {
	local := localDir(t, map[string]string{"sub/a": "a", "only/": ""})
	r := newRemote(t, nil)
	changes := r.changesOf(func() {
		got, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Path, q.DryRun = "x/y/dist", true })
		if err != nil || got.Path != "/srv/app/x/y/dist" {
			t.Fatalf("dry run: %v", err)
		}
		wantLists(t, "dry run", got, "sub/a", "", "", "")
	})
	if len(changes) != 0 || len(r.Commands()) != 0 {
		t.Errorf("a dry run changed %q and ran %d commands", changes, len(r.Commands()))
	}
	got, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Path = "x/y/dist" })
	if err != nil {
		t.Fatal(err)
	}
	wantLists(t, "sync", got, "sub/a", "", "", "")
	if r.FS.Get("/srv/app/x/y/dist/only") == nil || got.TransferMode != "sftp" {
		t.Errorf("%s", toJSON(got))
	}
}

func TestSyncConflicts(t *testing.T) {
	local := localDir(t, map[string]string{"a": "a", "dir/b": "b", "zz": "z"})
	for name, tc := range map[string]struct {
		add     func(fs *sshtest.FS)
		message string
	}{
		"directory for a file": {func(fs *sshtest.FS) { fs.Dir("/srv/app/dist/a") }, "Remote directory conflicts with local file: a"},
		"symlink for a file":   {func(fs *sshtest.FS) { fs.Symlink("/srv/app/dist/a", "zz") }, "Remote symlink conflicts with local file: a"},
		"pipe for a file": {func(fs *sshtest.FS) {
			fs.Add("/srv/app/dist/a", sshtest.Node{Mode: os.ModeNamedPipe | 0o600})
		}, "Remote other conflicts with local file: a"},
		"file for a directory":    {func(fs *sshtest.FS) { fs.File("/srv/app/dist/dir", "") }, "Remote non-directory conflicts with local directory: dir"},
		"symlink for a directory": {func(fs *sshtest.FS) { fs.Symlink("/srv/app/dist/dir", "/etc") }, "Remote non-directory conflicts with local directory: dir"},
	} {
		for _, dryRun := range []bool{false, true} {
			r := newRemote(t, nil)
			r.FS.File("/srv/app/dist/obsolete", "x")
			tc.add(r.FS)
			_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete, q.DryRun = true, dryRun })
			wantError(t, name, err, errs.InvalidArgument, "/srv/app/dist")
			if err == nil || err.Error() != tc.message || len(r.FS.Changes()) != 0 {
				t.Errorf("%s: %v, %q", name, err, r.FS.Changes())
			}
		}
	}
}

func TestSyncManifest(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"a": "a", "b": "bb", "中": "c"})
	r.FS.File("/srv/app/dist/a", "?") // Must not matter.
	var input string
	answer := func(output string, status int) {
		r.manifest = func(cmd *sshtest.Command) int {
			data, _ := io.ReadAll(cmd.Stdin)
			input = string(data)
			return reply(output, status)(cmd)
		}
	}
	dryRun := func() *SyncResult {
		t.Helper()
		got, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.DryRun, q.Delete = true, true })
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	file := func(name, content string) string {
		return fmt.Sprintf(`"%s":{"type":"file","size":%d,"sha256":"%s"}`, name, len(content), strings.ToUpper(digestOf(content)))
	}
	answer(`{"files":{`+file("a", "a")+`,`+file("b", "xx")+`,`+file(`d/\u4e2d`, "x")+`,"l":{"type":"symlink","size":3,"sha256":null},"p":{"type":"other","size":0,"sha256":null}},"dirs":["d","e"]}`, 0)
	got := dryRun()
	wantLists(t, "manifest", got, "中", "b", "d/中 l", "d e")
	if input != `{"a":1,"b":2,"中":1}` && input != `{"a":1,"b":2,"\u4e2d":1}` || strings.Contains(input, "中") {
		t.Errorf("input %s", input)
	}
	if got.UnchangedCount != 1 || len(r.FS.Opened()) != 0 {
		t.Errorf("%s, read %q", toJSON(got), r.FS.Opened())
	}
	const valid = `{"files":{},"dirs":[]}`
	for name, tc := range map[string]struct {
		output string
		status int
	}{
		"failure": {valid, 1}, "no python": {"", 127}, "no status": {valid, sshtest.NoStatus}, "garbage": {"hello\n" + valid, 0}, "cut off": {valid[:9], 0},
		"no dirs": {`{"files":{}}`, 0}, "no files": {`{"dirs":[]}`, 0}, "bad entry": {`{"files":{"a":null},"dirs":[]}`, 0},
		"no type": {`{"files":{"a":{"size":1}},"dirs":[]}`, 0}, "traversal": {`{"files":{"../a":{"type":"file","size":1}},"dirs":[]}`, 0},
		"absolute": {`{"files":{},"dirs":["/etc"]}`, 0}, "undecodable name": {`{"files":{},"dirs":["\udcff"]}`, 0},
	} {
		answer(tc.output, tc.status)
		wantLists(t, name, dryRun(), "b 中", "a", "", "")
	}
	for name, safe := range map[string]bool{
		"a/b.txt": true, "..a/b..": true, "中 文": true, "": false, "../a": false, "a/..": false, "/a": false, `a\b`: false, ".": false, "a//b": false, "a/": false, "a\x00": false,
	} {
		if isSafeRelPath(name) != safe {
			t.Errorf("%q is safe: %v", name, !safe)
		}
	}
}

func TestSyncMode(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"new": "x", "old": "x"})
	for mode, want := range map[int]os.FileMode{0: 0, 0o600: 0o600, 0o4755: 0o755 | os.ModeSetuid} {
		r.FS.File("/srv/app/dist/old", fmt.Sprint(mode))
		if _, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Mode = &mode }); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"new", "old"} {
			if got := r.FS.Get("/srv/app/dist/" + name).Mode; got != want {
				t.Errorf("%o: %s has %v", mode, name, got)
			}
		}
		_, _ = r.sync(t.Context(), localDir(t, nil), func(q *SyncRequest) { q.Delete = true })
	}

	// If the owner cannot be kept, neither can the bits that grant its rights.
	r.FS.Add("/srv/app/dist/old", sshtest.Node{Mode: 0o755 | os.ModeSetuid | os.ModeSetgid, UID: 3, GID: 4})
	r.FS.OnChange = func(kind, _ string) error {
		if kind == sshtest.Chown {
			return sshtest.Denied
		}
		return nil
	}
	if _, err := r.sync(t.Context(), local, nil); err != nil || r.FS.Get("/srv/app/dist/old").Mode != 0o755 {
		t.Errorf("%v, mode %v", err, r.FS.Get("/srv/app/dist/old").Mode)
	}

	// Files that are executable here become executable there.
	upload := &syncUpload{
		local:  &localTree{files: map[string]*syncFile{"run": {path: filepath.Join(local, "new"), size: 1, sha256: digestOf("x"), executable: true}}},
		target: "/srv/app", progress: &syncProgress{ctx: t.Context(), started: time.Now(), reported: time.Now()},
	}
	err := r.sessions.WithSession(t.Context(), func(s backend.Session) error { return upload.uploadFile(t.Context(), s.FS(), "run", true) })
	if err != nil || r.FS.Get("/srv/app/run").Mode != 0o755 {
		t.Errorf("executable: %v", err)
	}
}

func TestSyncChownOverSFTP(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"new": "x", "same": "x", "sub/changed": "x", "sub/dir/": ""})
	var input, line string
	status, message := 0, ""
	r.chown = func(cmd *sshtest.Command) int {
		data, _ := io.ReadAll(cmd.Stdin)
		input, line = string(data), cmd.Line
		_, _ = io.WriteString(cmd.Stderr, message)
		return status
	}
	owner := func(q *SyncRequest) { q.Chown = strp("www:www") }
	prepare := func() {
		for _, name := range r.FS.Names("/srv/app") {
			if strings.HasPrefix(name, "/srv/app/x") {
				t.Fatal("unexpected")
			}
		}
		r.FS.File("/srv/app/dist/same", "x")
		r.FS.File("/srv/app/dist/sub/changed", "y")
	}
	prepare()
	if _, err := r.sync(t.Context(), local, owner); err != nil {
		t.Fatal(err)
	}
	const dist = "/srv/app/dist"
	if want := dist + "\x00" + dist + "/sub/dir\x00" + dist + "/new\x00" + dist + "/sub/changed\x00"; input != want || !strings.HasSuffix(line, " www:www") {
		t.Errorf("got %q, want %q", input, want)
	}
	if _, err := r.sync(t.Context(), local, func(q *SyncRequest) { owner(q); q.Path = "x/new" }); err != nil {
		t.Fatal(err)
	}
	const fresh = "/srv/app/x/new"
	if want := strings.Join([]string{fresh, "/srv/app/x", fresh + "/sub", fresh + "/sub/dir", fresh + "/new", fresh + "/same", fresh + "/sub/changed", ""}, "\x00"); input != want {
		t.Errorf("new target:\n got %q\nwant %q", input, want)
	}
	input = ""
	if _, err := r.sync(t.Context(), local, func(q *SyncRequest) { owner(q); q.DryRun = true }); err != nil || input != "" {
		t.Errorf("dry run: %v, %q", err, input)
	}
	for _, tc := range []struct {
		status        int
		message, code string
		want          string
	}{
		{1, "chown: changing ownership of 'x': Operation not permitted\n", errs.PermissionDenied, "chown www:www failed: chown: changing ownership of 'x': Operation not permitted"},
		{1, "Permission denied", errs.PermissionDenied, "chown www:www failed: Permission denied"},
		{1, "chown: invalid user: 'www'", errs.IOError, "chown www:www failed: chown: invalid user: 'www'"},
		{127, "", errs.IOError, "chown www:www failed: exit status 127"},
		{sshtest.NoStatus, "", errs.IOError, "chown www:www failed: unknown exit status"},
	} {
		status, message = tc.status, tc.message
		_, err := r.sync(t.Context(), local, owner)
		wantError(t, tc.message, err, tc.code, dist)
		if err == nil || err.Error() != tc.want {
			t.Errorf("got %v, want %s", err, tc.want)
		}
	}
}

func TestSyncDeletesCaseVariantsFirst(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"README.md": "new", "Σ": "x"})
	for _, name := range []string{"Readme.md", "ς", "zzz"} {
		r.FS.File("/srv/app/dist/"+name, "old")
	}
	var got *SyncResult
	changes := r.changesOf(func() {
		var err error
		if got, err = r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete = true }); err != nil {
			t.Fatal(err)
		}
	})
	wantLists(t, "sync", got, "README.md Σ", "", "Readme.md zzz ς", "")
	first := slices.IndexFunc(changes, func(change string) bool { return strings.HasPrefix(change, sshtest.Create) })
	early := slices.Sorted(slices.Values(changes[:first]))
	if !slices.Equal(early, []string{"remove /srv/app/dist/Readme.md", "remove /srv/app/dist/ς"}) || changes[len(changes)-1] != "remove /srv/app/dist/zzz" {
		t.Errorf("changes %q", changes)
	}
	sameFiles(t, "sync", r.remoteFiles("/srv/app/dist"), map[string]string{"README.md": "new", "Σ": "x"})
}

// TestSyncRefusesSwappedDirectories replaces directories with symlinks after they were listed.
func TestSyncRefusesSwappedDirectories(t *testing.T) {
	for name, tc := range map[string]struct {
		local   map[string]string
		swap    string
		content string
	}{
		"upload":       {map[string]string{"dir/a": "new"}, "dir", ""},
		"early delete": {map[string]string{"dir/A": "new", "DIR2/x": "new"}, "dir2", ""},
		"late delete":  {map[string]string{"b": "new"}, "dir", ""},
	} {
		r := newRemote(t, nil)
		r.FS.File("/etc/a", "precious")
		r.FS.File("/etc/x", "precious")
		r.FS.File("/srv/app/dist/dir/a", "old")
		r.FS.File("/srv/app/dist/dir2/x", "old")
		r.manifest = func(cmd *sshtest.Command) int {
			entry := func(name string) string { return `"` + name + `":{"type":"file","size":3,"sha256":null}` }
			_, _ = io.WriteString(cmd.Stdout, `{"files":{`+entry("dir/a")+`,`+entry("dir2/x")+`},"dirs":["dir","dir2"]}`)
			r.FS.Symlink("/srv/app/dist/"+tc.swap, "/etc")
			return 0
		}
		_, err := r.sync(t.Context(), localDir(t, tc.local), func(q *SyncRequest) { q.Delete = true })
		wantError(t, name, err, errs.InvalidArgument, "/srv/app/dist")
		if err == nil || err.Error() != "Remote path segment is a symlink, not a directory: /srv/app/dist/"+tc.swap {
			t.Errorf("%s: %v", name, err)
		}
		sameFiles(t, name, r.remoteFiles("/etc"), map[string]string{"a": "precious", "x": "precious"})
		r.wantNoTemp(t, name)
	}
}

// lstatRecorder records what is looked at, and has directories that nobody may enter.
type lstatRecorder struct {
	backend.FileSystem
	closed []string

	mu   sync.Mutex
	seen []string
}

func (l *lstatRecorder) Lstat(ctx context.Context, name string) (backend.FileAttrs, error) {
	l.mu.Lock()
	l.seen = append(l.seen, name)
	l.mu.Unlock()
	for _, dir := range l.closed {
		if strings.HasPrefix(name, dir+"/") {
			return backend.FileAttrs{}, backend.Wrap(backend.ErrPermission, nil)
		}
	}
	return l.FileSystem.Lstat(ctx, name)
}

// TestSyncDeleteChecksOuterDirectoriesFirst checks that nothing is looked at through a swapped directory.
func TestSyncDeleteChecksOuterDirectoriesFirst(t *testing.T) {
	const target = "/srv/app/dist"
	for name, files := range map[string]map[string]string{
		"early": {"A/B/C/x": "new"},
		"late":  {"new": "new"},
	} {
		local := localDir(t, files)
		for range 10 { // The order must not depend on luck.
			r := newRemote(t, nil)
			seen := &lstatRecorder{closed: []string{target + "/a"}}
			r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem { seen.FileSystem = fs; return seen })
			r.FS.File("/root/b/c/x", "precious")
			r.manifest = func(cmd *sshtest.Command) int {
				r.FS.Symlink(target+"/a", "/root")
				return reply(`{"files":{"a/b/c/x":{"type":"file","size":3,"sha256":null}},"dirs":["a","a/b","a/b/c"]}`, 0)(cmd)
			}
			r.FS.Dir(target)
			_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete, q.Concurrency = true, 8 })
			wantError(t, name, err, errs.InvalidArgument, target)
			if err == nil || err.Error() != "Remote path segment is a symlink, not a directory: "+target+"/a" {
				t.Errorf("%s: %v", name, err)
			}
			if !slices.Contains(seen.seen, target+"/a") {
				t.Errorf("%s: the outer directory was not checked: %q", name, seen.seen)
			}
			for _, looked := range seen.seen {
				if strings.HasPrefix(looked, target+"/a/") {
					t.Errorf("%s: %s leads out of the target", name, looked)
				}
			}
			sameFiles(t, name, r.remoteFiles("/root"), map[string]string{"b/c/x": "precious"})
		}
	}
}

func TestSyncPartialFailure(t *testing.T) {
	files := map[string]string{"obsolete": ""}
	for i := range 20 {
		files[fmt.Sprintf("f%02d", i)] = payload(2*fileChunkSize + i)
	}
	delete(files, "obsolete")
	local := localDir(t, files)
	for name, tc := range map[string]struct {
		fail func(kind, name string) error
		code string
	}{
		"write": {func(kind, name string) error {
			if kind == sshtest.Rename && strings.HasSuffix(name, "f05") {
				return sshtest.Denied
			}
			return nil
		}, errs.PermissionDenied},
		"race": {func(kind, name string) error {
			if kind == sshtest.Rename && strings.HasSuffix(name, "f03") {
				return errRace
			}
			return nil
		}, errs.TargetExists},
	} {
		r := newRemote(t, nil)
		r.FS.File("/srv/app/dist/changed", "old")
		r.FS.File("/srv/app/dist/obsolete", "old")
		putLocal(t, local, "changed", "new")
		r.FS.OnChange = func(kind, name string) error {
			err := tc.fail(kind, name)
			if err == errRace {
				r.FS.File(name, "theirs")
				return nil
			}
			return err
		}
		_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete = true })
		wantError(t, name, err, tc.code, "/srv/app/dist")
		r.wantNoTemp(t, name)
		left := r.remoteFiles("/srv/app/dist")
		if left["changed"] != "old" || left["obsolete"] != "old" {
			t.Errorf("%s: later phases have run", name)
		}
		for file, content := range left {
			if want, ok := files[file]; ok && content != want && content != "theirs" {
				t.Errorf("%s: %s is incomplete", name, file)
			}
		}
	}
}

var errRace = errors.New("somebody else was faster")

func TestSyncDetectsLocalChangesOverSFTP(t *testing.T) {
	for name, now := range map[string]string{"longer": "12345", "shorter": "1", "other content": "xyz"} {
		r := newRemote(t, nil)
		local := localDir(t, map[string]string{"a": "123"})
		r.FS.File("/srv/app/dist/a", "old")
		r.FS.File("/srv/app/dist/obsolete", "old")
		r.FS.OnRealpath = func(string) error { putLocal(t, local, "a", now); return nil } // After the scan.
		_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Delete = true })
		wantError(t, name, err, errs.IOError, "/srv/app/dist")
		sameFiles(t, name, r.remoteFiles("/srv/app/dist"), map[string]string{"a": "old", "obsolete": "old"})
		r.wantNoTemp(t, name)
	}
}

func TestSyncKeepsDirectoriesInUse(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/dist/a/b/x", "x")
	r.FS.OnChange = func(kind, name string) error {
		if kind == sshtest.Rmdir && name == "/srv/app/dist/a/b" {
			r.FS.File("/srv/app/dist/a/new", "x") // Since the directory was listed.
		}
		return nil
	}
	got, err := r.sync(t.Context(), localDir(t, nil), func(q *SyncRequest) { q.Delete = true })
	if err != nil {
		t.Fatal(err)
	}
	wantLists(t, "sync", got, "", "", "a/b/x", "a/b")
	r.FS.OnChange = func(kind, _ string) error {
		if kind == sshtest.Rmdir {
			return sshtest.Denied
		}
		return nil
	}
	r.FS.Dir("/srv/app/dist/c")
	_, err = r.sync(t.Context(), localDir(t, nil), func(q *SyncRequest) { q.Delete = true })
	wantError(t, "denied", err, errs.PermissionDenied, "/srv/app/dist")
}

// callCounter counts how many calls run at the same time. It holds them back until there are as many as
// wanted, so that the result does not depend on how fast they are.
type callCounter struct {
	backend.FileSystem
	want          int32
	reached       chan struct{} // Closed once want calls run.
	once          sync.Once
	running, most atomic.Int32
}

func (c *callCounter) enter() func() {
	now := c.running.Add(1)
	for most := c.most.Load(); now > most && !c.most.CompareAndSwap(most, now); most = c.most.Load() {
	}
	if now >= c.want {
		c.once.Do(func() { close(c.reached) })
	}
	select {
	case <-c.reached:
	case <-time.After(5 * time.Second): // There are too few; the test fails.
	}
	time.Sleep(5 * time.Millisecond) // Only gives calls beyond the limit a chance to show up.
	return func() { c.running.Add(-1) }
}

func (c *callCounter) Mkdir(ctx context.Context, name string) error {
	defer c.enter()()
	return c.FileSystem.Mkdir(ctx, name)
}

func (c *callCounter) Open(ctx context.Context, name string, opts backend.OpenOptions) (backend.File, error) {
	defer c.enter()()
	return c.FileSystem.Open(ctx, name, opts)
}

func TestSyncConcurrency(t *testing.T) {
	files := map[string]string{}
	for i := range 12 {
		files[fmt.Sprintf("d%d/f", i)] = fmt.Sprint(i)
	}
	local := localDir(t, files)
	for name, tc := range map[string]struct {
		change func(*config.Settings)
		most   int32
	}{
		"ssh": {nil, 5},
		"wsl": {func(s *config.Settings) { s.WSLDistro = "Test" }, 1},
	} {
		r := newRemote(t, tc.change)
		r.FS.Dir("/srv/app/dist") // Creating it would be a single call.
		calls := &callCounter{want: tc.most, reached: make(chan struct{})}
		r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem { calls.FileSystem = fs; return calls })
		// WSL must not even try to use the stream.
		r.bundle = func(*sshtest.Command) int { t.Errorf("%s: a stream was started", name); return 1 }
		if name == "ssh" {
			r.bundle = nil
		}
		got, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.Concurrency = 5 })
		if err != nil || got.TransferMode != "sftp" || got.FilesTransferred != 12 {
			t.Fatalf("%s: %v", name, err)
		}
		if calls.most.Load() != tc.most {
			t.Errorf("%s: %d at a time, want %d", name, calls.most.Load(), tc.most)
		}
	}
}

func TestSyncDryRunReconnectsOnce(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"a": "a", "b": "b"})
	r.FS.File("/srv/app/dist/a", "a")
	var drops, manifests atomic.Int32
	r.manifest = func(cmd *sshtest.Command) int {
		manifests.Add(1)
		if drops.Add(-1) >= 0 {
			r.Drop()
			return sshtest.NoStatus
		}
		return 1
	}
	for _, dryRun := range []bool{true, false} {
		if _, err := r.List(t.Context(), ".", 1); err != nil { // Connects.
			t.Fatal(err)
		}
		before := r.Accepted()
		drops.Store(1)
		manifests.Store(0)
		got, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.DryRun = dryRun })
		if dryRun {
			if err != nil || r.Accepted() != before+1 || manifests.Load() != 2 || r.FS.Opened()[0] != "/srv/app/dist/a" {
				t.Errorf("dry run: %v, %d reconnects", err, r.Accepted()-before)
			} else {
				wantLists(t, "dry run", got, "b", "", "", "")
			}
			continue
		}
		// It must not fall back to SFTP either.
		wantError(t, "sync", err, errs.ConnectionFailed, "/srv/app/dist")
		if r.Accepted() != before || manifests.Load() != 1 || len(r.FS.Changes()) != 0 {
			t.Errorf("sync: %d reconnects, %d attempts, %q", r.Accepted()-before, manifests.Load(), r.FS.Changes())
		}
	}
}

func TestSyncIsNeverRepeated(t *testing.T) {
	for _, kind := range []string{sshtest.Mkdir, sshtest.Create, sshtest.Write, sshtest.Rename, sshtest.Remove, sshtest.Rmdir} {
		r := newRemote(t, nil)
		r.FS.File("/srv/app/dist/old/x", "x")
		var attempts atomic.Int32
		r.FS.OnChange = func(got, _ string) error {
			if got != kind {
				return nil
			}
			attempts.Add(1)
			r.Drop()
			time.Sleep(20 * time.Millisecond) // Nothing may arrive before the client notices.
			return sshtest.Failure
		}
		_, err := r.sync(t.Context(), localDir(t, map[string]string{"dir/a": "a"}), func(q *SyncRequest) { q.Delete, q.Concurrency = true, 1 })
		wantError(t, kind, err, errs.ConnectionFailed, "/srv/app/dist")
		if r.Accepted() != 1 || attempts.Load() != 1 {
			t.Errorf("%s: %d connections, %d attempts", kind, r.Accepted(), attempts.Load())
		}
	}
}

func TestSyncDryRunCancel(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"a": "a"})
	r.FS.File("/srv/app/dist/a", "a")
	started, closed := make(chan struct{}, 1), make(chan struct{})
	r.manifest = func(cmd *sshtest.Command) int {
		started <- struct{}{}
		<-cmd.Closed
		close(closed)
		return sshtest.NoStatus
	}
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-started; cancel() }()
	begin := time.Now()
	_, err := r.sync(ctx, local, func(q *SyncRequest) { q.DryRun = true })
	if _, structured := errs.As(err); structured || !errors.Is(err, context.Canceled) || time.Since(begin) > 3*time.Second {
		t.Errorf("%v after %v", err, time.Since(begin))
	}
	select {
	case <-closed: // The channel was closed without waiting for the command.
	case <-time.After(3 * time.Second):
		t.Error("the helper is still running")
	}
	if len(r.FS.Opened()) != 0 {
		t.Error("a canceled helper must not be replaced by SFTP")
	}
	r.manifest = nil
	if _, err := r.sync(t.Context(), local, nil); err != nil || r.Accepted() != 1 {
		t.Errorf("the connection must stay usable: %v", err)
	}
}

func TestSyncSkipsWaitingWriters(t *testing.T) {
	r := newRemote(t, nil)
	local := localDir(t, map[string]string{"a": "a"})
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := r.sync(t.Context(), local, func(q *SyncRequest) { q.DryRun = true })
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("a dry run must not wait for changes by others")
	}
}

func TestSyncResultIsJSON(t *testing.T) {
	r := newRemote(t, nil)
	got, err := r.sync(t.Context(), localDir(t, nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(got)
	for _, want := range []string{`"created":[],"updated":[],"deleted":[],"deleted_dirs":[],"unchanged_count":0,"skipped_symlinks":0,`, `"transfer_mode":"none"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("no %s in %s", want, data)
		}
	}
}
