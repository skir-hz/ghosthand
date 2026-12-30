package ops

import (
	"context"
	"errors"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/ssh"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

var tempRE = regexp.MustCompile(`/\.ssh-mcp-[0-9a-f]{32}\.tmp`)

// changesOf returns what op changed on the server, with TEMP for a temporary name.
func (r *remote) changesOf(op func()) []string {
	before := len(r.FS.Changes())
	op()
	changes := r.FS.Changes()[before:]
	for i, change := range changes {
		changes[i] = tempRE.ReplaceAllString(change, "/TEMP")
	}
	return changes
}

// wantNoTemp checks that no temporary file is left on the server.
func (r *remote) wantNoTemp(t *testing.T, name string) {
	t.Helper()
	for _, file := range r.FS.Names("") {
		if tempRE.MatchString(file) {
			t.Errorf("%s: %s is left", name, file)
		}
	}
}

func (r *remote) write(t *testing.T, name, content string) (*WriteResult, error) {
	t.Helper()
	return r.Write(t.Context(), WriteRequest{Path: name, Content: content})
}

func strp(s string) *string { return &s }

// wrapped replaces the file system of the sessions of a project.
type wrapped struct {
	backend.Opener
	wrap func(backend.FileSystem) backend.FileSystem
}

type wrappedSession struct {
	backend.Session
	fs backend.FileSystem
}

func (s wrappedSession) FS() backend.FileSystem { return s.fs }

func (o wrapped) Open(ctx context.Context) (backend.Session, error) {
	session, err := o.Opener.Open(ctx)
	if err != nil {
		return nil, err
	}
	return wrappedSession{session, o.wrap(session.FS())}, nil
}

func (r *remote) wrapFS(t *testing.T, wrap func(backend.FileSystem) backend.FileSystem) {
	_ = r.Project.Close()
	r.Project = NewProject(r.settings, backend.NewManager(wrapped{ssh.NewOpener(r.settings), wrap}), false, "")
	t.Cleanup(func() { _ = r.Project.Close() })
}

// fileHooks changes how open files behave.
type fileHooks struct {
	backend.FileSystem
	sequential bool
	readAt     func(file backend.File, p []byte, off int64) (int, error)
	writeAt    func(file backend.File, p []byte, off int64) (int, error)
	write      func(file backend.File, p []byte) (int, error)
	onClose    func()
	closeErr   error
}

type hookedFile struct {
	backend.File
	hooks fileHooks
}

func (h fileHooks) Open(ctx context.Context, name string, opts backend.OpenOptions) (backend.File, error) {
	file, err := h.FileSystem.Open(ctx, name, opts)
	if err != nil {
		return nil, err
	}
	return hookedFile{file, h}, nil
}

func (f hookedFile) SupportsOffsetPipeline() bool {
	return !f.hooks.sequential && f.File.SupportsOffsetPipeline()
}

func (f hookedFile) ReadAt(p []byte, off int64) (int, error) {
	if f.hooks.readAt != nil {
		return f.hooks.readAt(f.File, p, off)
	}
	return f.File.ReadAt(p, off)
}

func (f hookedFile) WriteAt(p []byte, off int64) (int, error) {
	if f.hooks.writeAt != nil {
		return f.hooks.writeAt(f.File, p, off)
	}
	return f.File.WriteAt(p, off)
}

func (f hookedFile) Write(p []byte) (int, error) {
	if f.hooks.write != nil {
		return f.hooks.write(f.File, p)
	}
	return f.File.Write(p)
}

func (f hookedFile) Close() error {
	if f.hooks.onClose != nil {
		f.hooks.onClose()
	}
	if err := f.File.Close(); err != nil {
		return err
	}
	return f.hooks.closeErr
}

func TestWriteNewFile(t *testing.T) {
	r := newRemote(t, nil)
	var got *WriteResult
	var err error
	changes := r.changesOf(func() { got, err = r.write(t, "new/sub/a.txt", "中\n") })
	if err != nil {
		t.Fatal(err)
	}
	wantKeys(t, got, "bytes_written", "sha256", "atomic_method")
	if !strings.HasPrefix(toJSON(got), `{"bytes_written":4,"sha256":"`+digestOf("中\n")+`","atomic_method":"rename","request_id":"`) || got.Path != "/srv/app/new/sub/a.txt" {
		t.Errorf("%s", toJSON(got))
	}
	want := []string{
		"mkdir /srv/app/new", "mkdir /srv/app/new/sub", "create /srv/app/new/sub/TEMP", "chmod /srv/app/new/sub/TEMP 0600",
		"write /srv/app/new/sub/TEMP 0+4", "chmod /srv/app/new/sub/TEMP 0644", "rename /srv/app/new/sub/a.txt",
	}
	if !slices.Equal(changes, want) {
		t.Errorf("got  %q\nwant %q", changes, want)
	}
	if node := r.FS.Get("/srv/app/new/sub/a.txt"); string(node.Data) != "中\n" || node.Mode != 0o644 {
		t.Errorf("%+v", node)
	}
	if got, err = r.write(t, "empty", ""); err != nil || got.SHA256 != digestOf("") || r.FS.Get("/srv/app/empty") == nil {
		t.Errorf("empty file: %v, %s", err, toJSON(got))
	}
	big := strings.Repeat("0123456789abcdef", 100_000) // More than all slots of the pipeline.
	if got, err = r.write(t, "big", big); err != nil || got.BytesWritten != len(big) || string(r.FS.Get("/srv/app/big").Data) != big {
		t.Errorf("big file: %v", err)
	}
	r.wantNoTemp(t, "success")
}

func TestWriteReplacesFile(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.Add("/srv/app/a", sshtest.Node{Mode: 0o755 | os.ModeSetuid | os.ModeSticky, Data: []byte("old"), UID: 5, GID: 6})
	changes := r.changesOf(func() {
		if got, err := r.write(t, "a", "new"); err != nil || got.AtomicMethod != "posix_rename" {
			t.Errorf("%v, %s", err, toJSON(got))
		}
	})
	want := []string{
		"create /srv/app/TEMP", "chmod /srv/app/TEMP 0600", "write /srv/app/TEMP 0+3",
		"chown /srv/app/TEMP 5:6", "chmod /srv/app/TEMP 5755", "posix-rename /srv/app/a",
	}
	if !slices.Equal(changes, want) {
		t.Errorf("got  %q\nwant %q", changes, want)
	}
	if node := r.FS.Get("/srv/app/a"); string(node.Data) != "new" || node.Mode != 0o755|os.ModeSetuid|os.ModeSticky || node.UID != 5 || node.GID != 6 {
		t.Errorf("%+v", node)
	}
}

// TestMetadataThatCannotBeKept lets the server refuse single changes.
func TestMetadataThatCannotBeKept(t *testing.T) {
	all := 0o755 | os.ModeSetuid | os.ModeSetgid | os.ModeSticky
	for name, tc := range map[string]struct {
		kind string
		err  error
		mode os.FileMode // 0 if the write has to fail.
	}{
		"chown denied":      {sshtest.Chown, sshtest.Denied, 0o755 | os.ModeSticky},
		"chown fails":       {sshtest.Chown, sshtest.Failure, 0o755 | os.ModeSticky},
		"chown unsupported": {sshtest.Chown, sshtest.Unsupported, 0o755 | os.ModeSticky},
		"chmod unsupported": {sshtest.Chmod, sshtest.Unsupported, 0o644}, // As the server created it.
		"chmod denied":      {sshtest.Chmod, sshtest.Denied, 0},
	} {
		r := newRemote(t, nil)
		r.FS.Add("/srv/app/a", sshtest.Node{Mode: all, Data: []byte("old"), UID: 5, GID: 6})
		r.FS.OnChange = func(kind, _ string) error {
			if kind == tc.kind {
				return tc.err
			}
			return nil
		}
		_, err := r.write(t, "a", "new")
		node := r.FS.Get("/srv/app/a")
		if tc.mode == 0 {
			if !errs.IsCode(err, errs.PermissionDenied) || string(node.Data) != "old" {
				t.Errorf("%s: %v, %+v", name, err, node)
			}
		} else if err != nil || node.Mode != tc.mode || string(node.Data) != "new" {
			t.Errorf("%s: %v, %v", name, err, node.Mode)
		}
		r.wantNoTemp(t, name)
	}
}

func TestCommitGradient(t *testing.T) {
	const create, replace = "createOnly", "replace"
	for name, tc := range map[string]struct {
		kind   string // createOnly, replace, or a plain new file.
		fail   map[string]error
		race   bool // Somebody else creates the file right before the commit.
		method string
		code   string
	}{
		"hardlink":             {kind: create, method: "hardlink"},
		"no hardlink":          {kind: create, fail: map[string]error{sshtest.Link: sshtest.Unsupported}, method: "rename"},
		"no way to create":     {kind: create, fail: map[string]error{sshtest.Link: sshtest.Unsupported, sshtest.Rename: sshtest.Unsupported}, code: errs.AtomicUnsupported},
		"hardlink denied":      {kind: create, fail: map[string]error{sshtest.Link: sshtest.Denied}, code: errs.PermissionDenied},
		"hardlink fails":       {kind: create, fail: map[string]error{sshtest.Link: sshtest.Failure}, code: errs.IOError},
		"hardlink race":        {kind: create, race: true, code: errs.TargetExists},
		"race with rename":     {kind: create, race: true, fail: map[string]error{sshtest.Link: sshtest.Unsupported}, code: errs.TargetExists},
		"new":                  {method: "rename"},
		"new, race":            {race: true, code: errs.TargetExists},
		"new, no rename":       {fail: map[string]error{sshtest.Rename: sshtest.Unsupported}, code: errs.AtomicUnsupported},
		"replace":              {kind: replace, method: "posix_rename"},
		"no posix rename":      {kind: replace, fail: map[string]error{sshtest.PosixRename: sshtest.Unsupported}, code: errs.AtomicUnsupported},
		"posix rename fails":   {kind: replace, fail: map[string]error{sshtest.PosixRename: sshtest.Failure}, code: errs.IOError},
		"cleanup is not vital": {kind: create, fail: map[string]error{sshtest.Remove: sshtest.Denied}, method: "hardlink"},
	} {
		r := newRemote(t, nil)
		if tc.kind == replace {
			r.FS.File("/srv/app/a", "old")
		}
		r.FS.OnChange = func(kind, file string) error {
			if tc.race && (kind == sshtest.Link || kind == sshtest.Rename) {
				r.FS.File("/srv/app/a", "theirs")
			}
			if kind == sshtest.Remove && file == "/srv/app/a" {
				t.Errorf("%s: the target was removed", name)
			}
			return tc.fail[kind]
		}
		got, err := r.Write(t.Context(), WriteRequest{Path: "a", Content: "new", CreateOnly: tc.kind == create})
		if tc.code != "" {
			wantError(t, name, err, tc.code, "/srv/app/a")
		} else if err != nil || got.AtomicMethod != tc.method {
			t.Errorf("%s: %v, %s", name, err, toJSON(got))
		}
		want := "new"
		switch {
		case tc.race:
			want = "theirs"
		case tc.code != "" && tc.kind == replace:
			want = "old"
		case tc.code != "":
			want = ""
		}
		if node := r.FS.Get("/srv/app/a"); node == nil && want != "" || node != nil && string(node.Data) != want {
			t.Errorf("%s: %+v, want content %q", name, node, want)
		}
		if tc.fail[sshtest.Remove] == nil {
			r.wantNoTemp(t, name)
		}
	}
}

func TestWriteGuards(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "old")
	r.FS.Dir("/srv/app/dir")
	r.FS.File("/srv/secret", "old")
	r.FS.Symlink("/srv/app/link", "a")
	r.FS.Symlink("/srv/app/out", "/srv/secret")
	r.FS.Symlink("/srv/app/dangling", "gone")
	other := digestOf("other")
	changes := r.changesOf(func() {
		for _, tc := range []struct {
			name       string
			expected   *string
			createOnly bool
			code       string
			current    string
		}{
			{"a", nil, true, errs.TargetExists, ""},
			{"dir", nil, true, errs.TargetExists, ""},
			{"link", nil, true, errs.TargetExists, ""},
			{"dangling", nil, true, errs.TargetExists, ""},
			{"dir", nil, false, errs.InvalidArgument, ""},
			{"link", nil, false, errs.InvalidArgument, ""},
			{"out", nil, false, errs.InvalidArgument, ""},
			{"dangling", nil, false, errs.InvalidArgument, ""},
			{"a", &other, false, errs.SHA256Conflict, `"` + digestOf("old") + `"`},
			{"gone", &other, false, errs.SHA256Conflict, "null"},
			{"gone/a", &other, false, errs.SHA256Conflict, "null"},
			{"gone/sub/a", &other, false, errs.SHA256Conflict, "null"},
		} {
			_, err := r.Write(t.Context(), WriteRequest{Path: tc.name, Content: "new", ExpectedSHA256: tc.expected, CreateOnly: tc.createOnly})
			wantError(t, tc.name, err, tc.code, "/srv/app/"+tc.name)
			if public, _ := errs.As(err); tc.current != "" && toJSON(public.Details["current_sha256"]) != tc.current {
				t.Errorf("%s: %s", tc.name, toJSON(err))
			}
		}
	})
	if len(changes) != 0 {
		t.Errorf("changes: %q", changes)
	}
	got, err := r.Write(t.Context(), WriteRequest{Path: "a", Content: "new", ExpectedSHA256: strp(strings.ToUpper(digestOf("old")))})
	if err != nil || got.AtomicMethod != "posix_rename" || string(r.FS.Get("/srv/app/a").Data) != "new" {
		t.Errorf("matching digest: %v", err)
	}
	if len(r.Commands()) != 0 {
		t.Errorf("write ran commands: %q", r.Commands())
	}
}

func TestInvalidWritesDoNotConnect(t *testing.T) {
	local := t.TempDir()
	file := path.Join(strings.ReplaceAll(local, `\`, "/"), "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := digestOf("x")
	const outside, invalid = errs.PathOutsideRoot, errs.InvalidArgument
	for policy, change := range map[string]func(*config.Settings){
		"root only": func(s *config.Settings) { s.RestrictToRoot = true },
		"read-only": func(s *config.Settings) { s.ReadonlyRoots = []string{"/data"} },
	} {
		r := newRemote(t, change)
		for name, code := range map[string]string{
			"/data/a": outside, "/srv/app/a": outside, "../a": outside, "a/../b": outside, "": invalid, "a\x00": invalid, `a\b`: invalid, ".": invalid, "./": invalid,
		} {
			_, writeErr := r.write(t, name, "x")
			_, patchErr := r.Patch(t.Context(), name, edits("a", "b"), digest)
			_, pushErr := r.Push(t.Context(), PushRequest{LocalPath: file, Path: name})
			for op, err := range map[string]error{"write": writeErr, "patch": patchErr, "push": pushErr} {
				wantError(t, policy+" "+op+" "+name, err, code, name)
			}
		}
		if r.Accepted() != 0 {
			t.Errorf("%s: %d connections", policy, r.Accepted())
		}
	}

	r := newRemote(t, nil)
	for name, err := range map[string]error{
		"root":  func() error { _, err := r.write(t, "/", "x"); return err }(),
		"utf-8": func() error { _, err := r.write(t, "a", "\xff"); return err }(),
		"write, both guards": func() error {
			_, err := r.Write(t.Context(), WriteRequest{Path: "a", ExpectedSHA256: &digest, CreateOnly: true})
			return err
		}(),
		"write, digest": func() error {
			_, err := r.Write(t.Context(), WriteRequest{Path: "a", ExpectedSHA256: strp(digest[1:])})
			return err
		}(),
		"patch, digest":   func() error { _, err := r.Patch(t.Context(), "a", edits("a", "b"), ""); return err }(),
		"patch, no edits": func() error { _, err := r.Patch(t.Context(), "a", nil, digest); return err }(),
		"patch, no text":  func() error { _, err := r.Patch(t.Context(), "a", edits("a", "b", "", "b"), digest); return err }(),
	} {
		if !errs.IsCode(err, invalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, tc := range map[string]struct {
		change func(*PushRequest)
		code   string
	}{
		"mode < 0":     {func(q *PushRequest) { q.Mode = intp(-1) }, invalid},
		"mode > 7777":  {func(q *PushRequest) { q.Mode = intp(0o10000) }, invalid},
		"both guards":  {func(q *PushRequest) { q.ExpectedSHA256, q.CreateOnly = &digest, true }, invalid},
		"digest":       {func(q *PushRequest) { q.ExpectedSHA256 = strp("") }, invalid},
		"empty":        {func(q *PushRequest) { q.LocalPath = "" }, invalid},
		"NUL":          {func(q *PushRequest) { q.LocalPath += "\x00" }, invalid},
		"relative":     {func(q *PushRequest) { q.LocalPath = "f" }, invalid},
		"directory":    {func(q *PushRequest) { q.LocalPath = local }, invalid},
		"missing file": {func(q *PushRequest) { q.LocalPath += "x" }, errs.PathNotFound},
	} {
		request := PushRequest{LocalPath: file, Path: "./x//a"}
		tc.change(&request)
		_, err := r.Push(t.Context(), request)
		wantError(t, name, err, tc.code, "/srv/app/x/a")
	}
	if r.Accepted() != 0 {
		t.Errorf("%d connections", r.Accepted())
	}
}

func TestWritePathPolicy(t *testing.T) {
	build := func(t *testing.T, strict bool, change func(*config.Settings)) *remote {
		r := newRemote(t, change)
		r.FS.StrictRealpath = strict
		r.FS.File("/srv/app/regular", "x")
		r.FS.Dir("/srv/app/real")
		r.FS.Symlink("/srv/app/inner", "real")
		r.FS.Symlink("/srv/app/file_link", "regular")
		r.FS.Symlink("/srv/app/broken", "nothing")
		r.FS.Symlink("/srv/app/escape", "/etc")
		r.FS.Dir("/etc")
		r.FS.Dir("/var/log")
		r.FS.Dir("/mnt/app/real/nested")
		r.FS.File("/mnt/app/regular", "x")
		r.FS.Dir("/mnt/app-other")
		r.FS.Symlink("/var/app", "/mnt/app")
		r.FS.Symlink("/mnt/app/escape", "/etc")
		r.FS.Symlink("/mnt/app/inner", "real")
		return r
	}
	const outside, missing = errs.PathOutsideRoot, errs.PathNotFound
	type testCase struct {
		path   string
		create string // The canonical path of a new file, or an error code.
		locked string // The error code if no directory may be created.
	}
	// Whether the server resolves a path with a missing last component decides which error comes first.
	const conflict, either = errs.SHA256Conflict, "either"
	const notDir = "not a directory" // Found while looking for the writable root, so it is no conflict.
	relative := []testCase{
		{"real/a", "/srv/app/real/a", conflict}, {"inner/a", "/srv/app/real/a", conflict}, {"inner/x/y/a", "/srv/app/real/x/y/a", missing},
		{"escape/a", outside, outside}, {"escape/x/a", outside, either}, {"escape/x/y/a", outside, missing},
		{"regular/x/a", missing, missing}, {"file_link/x/a", missing, missing}, {"broken/x/a", missing, missing}, {"broken/a", missing, missing},
	}
	for name, group := range map[string]struct {
		change func(*config.Settings)
		cases  []testCase
	}{
		"unrestricted": {nil, append([]testCase{
			{"/etc/a", "/etc/a", conflict}, {"/var/app/a", "/mnt/app/a", conflict}, {"/var/app/x/y/a", "/mnt/app/x/y/a", missing}, {"/x/y/a", "/x/y/a", missing},
			{"/mnt/app/regular/a", missing, conflict}, {"/mnt/app/regular/x/a", missing, missing}, {"/a", "/a", conflict},
		}, relative...)},
		"writable roots": {func(s *config.Settings) {
			s.ReadonlyRoots = []string{"/var/log"}
			s.WritableRoots = []string{"/absent/root", "/var/app", "/mnt/app/real/nested"}
		}, append([]testCase{
			{"/var/app/a", "/mnt/app/a", conflict}, {"/mnt/app/x/y/a", "/mnt/app/x/y/a", missing}, {"/var/app/inner/x/a", "/mnt/app/real/x/a", missing},
			{"/var/app/inner/nested/x/a", "/mnt/app/real/nested/x/a", missing}, {"/var/app/regular/x/a", missing, notDir},
			{"/var/app", outside, outside}, {"/mnt/app", outside, outside}, {"/mnt/app-other/a", outside, outside}, {"/mnt/app-other/x/a", outside, outside},
			{"/var/log/a", outside, outside}, {"/var/log/x/y/a", outside, outside}, {"/etc/passwd", outside, outside}, {"/etc/x/a", outside, outside},
			{"/etc/x/y/a", outside, outside}, {"/var/app/escape/a", outside, outside}, {"/var/app/escape/x/a", outside, outside},
			{"/var/app/escape/x/y/a", outside, outside}, {"/srv/app/real/a", outside, outside}, {"/nowhere/x/y/a", outside, outside},
		}, relative...)},
	} {
		for _, strict := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				for _, tc := range group.cases {
					r := build(t, strict, group.change)
					// Patch never creates a directory. A missing parent is not reported as a conflict.
					_, err := r.Patch(t.Context(), tc.path, edits("a", "b"), digestOf("a"))
					want := tc.locked
					switch {
					case want == either && !strict:
						want = outside
					case want == either, want == notDir:
						want = missing
					}
					if !errs.IsCode(err, want) {
						t.Errorf("patch %s: %v, want %s", tc.path, err, want)
					}
					// Write reports it as a conflict, unless the path is not allowed anyway.
					_, err = r.Write(t.Context(), WriteRequest{Path: tc.path, ExpectedSHA256: strp(digestOf("a"))})
					if want == missing && tc.locked != notDir {
						want = conflict
					}
					if !errs.IsCode(err, want) {
						t.Errorf("write with a digest %s: %v, want %s", tc.path, err, want)
					}
					if changes := r.FS.Changes(); len(changes) != 0 {
						t.Errorf("%s: %q", tc.path, changes)
					}
					got, err := r.write(t, tc.path, "x")
					if err != nil {
						if !errs.IsCode(err, tc.create) {
							t.Errorf("write %s: %v, want %s", tc.path, err, tc.create)
						}
						if changes := r.FS.Changes(); len(changes) != 0 {
							t.Errorf("write %s failed, but changed %q", tc.path, changes)
						}
					} else if got.Path != tc.create || r.FS.Get(tc.create) == nil {
						t.Errorf("write %s: got %s, want %s", tc.path, got.Path, tc.create)
					}
					_ = r.Project.Close()
				}
			})
		}
	}
}

// TestInnermostWritableRootDecides puts a symlink on the way right after the writable root was chosen. It
// leads out of the inner root, but not out of the outer one.
func TestInnermostWritableRootDecides(t *testing.T) {
	for _, roots := range [][]string{{"/outer", "/outer/nested"}, {"/outer/nested", "/outer"}} {
		r := newRemote(t, func(s *config.Settings) { s.WritableRoots = roots })
		r.FS.Dir("/outer/nested")
		r.FS.Dir("/outer/other")
		var seen atomic.Int32
		r.FS.OnRealpath = func(name string) error {
			if name == "/outer/nested/x/y" && seen.Add(1) == 2 {
				r.FS.Symlink("/outer/nested/x", "/outer/other")
			}
			return nil
		}
		_, err := r.write(t, "/outer/nested/x/y/a", "1")
		if !errs.IsCode(err, errs.PathOutsideRoot) || seen.Load() != 2 || len(r.FS.Changes()) != 0 {
			t.Errorf("%q: %v, resolved %d times, changes %q", roots, err, seen.Load(), r.FS.Changes())
		}
		// If the symlink was there from the start, the path is simply one in the outer root.
		if got, err := r.write(t, "/outer/nested/x/y/a", "1"); err != nil || got.Path != "/outer/other/y/a" {
			t.Errorf("%q: %v", roots, err)
		}
	}
}

func TestMissingParentWithDigest(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.WritableRoots = []string{"/data"} })
	r.FS.Dir("/data")
	for _, name := range []string{"/data/x/a", "/data/x/y/a", "x/a", "x/y/a"} {
		_, err := r.Write(t.Context(), WriteRequest{Path: name, ExpectedSHA256: strp(digestOf("a"))})
		if public, _ := errs.As(err); !errs.IsCode(err, errs.SHA256Conflict) || toJSON(public.Details["current_sha256"]) != "null" {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := r.Patch(t.Context(), name, edits("a", "b"), digestOf("a")); !errs.IsCode(err, errs.PathNotFound) {
			t.Errorf("patch %s: %v", name, err)
		}
	}
}

func TestConcurrentMkdir(t *testing.T) {
	r := newRemote(t, nil)
	var other sshtest.Node
	r.FS.OnChange = func(kind, name string) error {
		if kind == sshtest.Mkdir {
			r.FS.Add(name, other)
		}
		return nil
	}
	other = sshtest.Node{Mode: os.ModeDir | 0o755}
	if got, err := r.write(t, "x/a", "1"); err != nil || got.Path != "/srv/app/x/a" {
		t.Errorf("directory: %v", err)
	}
	other = sshtest.Node{Mode: os.ModeSymlink, Link: "/etc"}
	r.FS.Dir("/etc")
	if _, err := r.write(t, "y/a", "1"); !errs.IsCode(err, errs.IOError) || r.FS.Get("/etc/a") != nil {
		t.Errorf("symlink: %v", err)
	}
}

// notDirFS reports ENOTDIR like the WSL backend does.
type notDirFS struct{ backend.FileSystem }

func (f notDirFS) Realpath(ctx context.Context, name string) (string, error) {
	if strings.Contains(name, "/regular/") {
		return "", backend.Wrap(backend.ErrNotDir, nil)
	}
	return f.FileSystem.Realpath(ctx, name)
}

func TestParentBelowFileWithPreciseErrors(t *testing.T) {
	for _, restricted := range []bool{false, true} {
		r := newRemote(t, func(s *config.Settings) {
			if restricted {
				s.WritableRoots = []string{"/data"}
			}
		})
		r.FS.File("/data/regular", "x")
		r.FS.File("/etc/regular", "x")
		r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem { return notDirFS{fs} })
		_, inside := r.write(t, "/data/regular/x/a", "1")
		_, other := r.write(t, "/etc/regular/x/a", "1")
		want := errs.PathNotFound
		if restricted {
			want = errs.PathOutsideRoot
		}
		if !errs.IsCode(inside, errs.PathNotFound) || !errs.IsCode(other, want) {
			t.Errorf("restricted %v: %v, %v", restricted, inside, other)
		}

		// Without creating directories, the precise error only shows if nothing is restricted.
		insideCode, otherCode := errs.NotADirectory, errs.NotADirectory
		if restricted {
			insideCode, otherCode = errs.PathNotFound, errs.PathOutsideRoot
		}
		for name, want := range map[string]string{"/data/regular/x/a": insideCode, "/etc/regular/x/a": otherCode} {
			_, writeErr := r.Write(t.Context(), WriteRequest{Path: name, Content: "1", ExpectedSHA256: strp(digestOf("x"))})
			_, patchErr := r.Patch(t.Context(), name, edits("x", "1"), digestOf("x"))
			if !errs.IsCode(writeErr, want) || !errs.IsCode(patchErr, want) {
				t.Errorf("restricted %v, %s: write %v, patch %v, want %s", restricted, name, writeErr, patchErr, want)
			}
		}
	}
}

func TestFailedWritesCleanUp(t *testing.T) {
	big := strings.Repeat("x", 10*fileChunkSize)
	short := func(_ backend.File, p []byte) (int, error) { return len(p) - 1, nil }
	for name, tc := range map[string]struct {
		content string
		hooks   fileHooks
		fail    string // Kind of change that fails on the server.
		message string
	}{
		"short write":           {content: "x", hooks: fileHooks{write: short}, message: "Incomplete SFTP write"},
		"short pipelined write": {content: big, hooks: fileHooks{writeAt: func(f backend.File, p []byte, _ int64) (int, error) { return short(f, p) }}, message: "Incomplete SFTP write"},
		"write fails":           {content: "x", fail: sshtest.Write},
		"pipelined write fails": {content: big, fail: sshtest.Write},
		"sequential fails":      {content: big, hooks: fileHooks{sequential: true}, fail: sshtest.Write},
		"close fails":           {content: "x", hooks: fileHooks{closeErr: backend.Wrap(backend.ErrIO, nil)}},
		"create fails":          {content: "x", fail: sshtest.Create},
	} {
		r := newRemote(t, nil)
		r.FS.File("/srv/app/a", "old")
		r.wrapFS(t, func(fs backend.FileSystem) backend.FileSystem {
			hooks := tc.hooks
			hooks.FileSystem = fs
			return hooks
		})
		r.FS.OnChange = func(kind, _ string) error {
			if kind == tc.fail {
				return sshtest.Failure
			}
			return nil
		}
		_, err := r.write(t, "a", tc.content)
		wantError(t, name, err, errs.IOError, "/srv/app/a")
		if tc.message != "" && (err == nil || err.Error() != tc.message) {
			t.Errorf("%s: %v", name, err)
		}
		if string(r.FS.Get("/srv/app/a").Data) != "old" {
			t.Errorf("%s: the file was replaced", name)
		}
		r.wantNoTemp(t, name)
	}
}

// writeCalls runs every operation that changes files. All of them replace a, whose content is "old".
func (r *remote) writeCalls(t *testing.T) map[string]func(context.Context) error {
	local := localFile(t, "new")
	return map[string]func(context.Context) error{
		"write": func(ctx context.Context) error {
			_, err := r.Write(ctx, WriteRequest{Path: "a", Content: "new"})
			return err
		},
		"patch": func(ctx context.Context) error {
			_, err := r.Patch(ctx, "a", edits("old", "new"), digestOf("old"))
			return err
		},
		"push": func(ctx context.Context) error {
			_, err := r.Push(ctx, PushRequest{LocalPath: local, Path: "a"})
			return err
		},
	}
}

func TestChangesAreNeverRepeated(t *testing.T) {
	r := newRemote(t, nil)
	var dropAt atomic.Value
	dropAt.Store("")
	var created atomic.Int32
	r.FS.OnChange = func(kind, _ string) error {
		if kind == sshtest.Create {
			created.Add(1)
		}
		if kind == dropAt.Load() {
			r.Drop()
			time.Sleep(20 * time.Millisecond) // Nothing may arrive before the client notices.
			return sshtest.Failure            // Or the change could happen during the next call.
		}
		return nil
	}
	for name, call := range r.writeCalls(t) {
		for _, kind := range []string{sshtest.Create, sshtest.Write, sshtest.Chown, sshtest.PosixRename} {
			dropAt.Store("")
			r.FS.File("/srv/app/a", "old")
			if _, err := r.List(t.Context(), ".", 1); err != nil { // Connects.
				t.Fatal(err)
			}
			connections := r.Accepted()
			created.Store(0)
			dropAt.Store(kind)
			err := call(t.Context())
			if !errs.IsCode(err, errs.ConnectionFailed) || r.Accepted() != connections || created.Load() != 1 {
				t.Errorf("%s, lost at %s: %v, %d new connections, %d attempts", name, kind, err, r.Accepted()-connections, created.Load())
			}
		}
		dropAt.Store("")
		r.FS.File("/srv/app/a", "old")
		if err := call(t.Context()); err != nil {
			t.Errorf("%s after a lost connection: %v", name, err)
		}
	}
}

func TestCanceledChangesCleanUp(t *testing.T) {
	for _, content := range []string{"new", strings.Repeat("x", 10*fileChunkSize)} {
		r := newRemote(t, nil)
		r.FS.File("/srv/app/a", "old")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r.FS.OnChange = func(kind, _ string) error {
			if kind == sshtest.Write {
				cancel()
				time.Sleep(20 * time.Millisecond)
			}
			return nil
		}
		_, err := r.Write(ctx, WriteRequest{Path: "a", Content: content})
		if _, structured := errs.As(err); structured || !errors.Is(err, context.Canceled) {
			t.Errorf("%d bytes: %v", len(content), err)
		}
		if string(r.FS.Get("/srv/app/a").Data) != "old" {
			t.Errorf("%d bytes: the file was replaced", len(content))
		}
		r.wantNoTemp(t, "canceled")
	}
}

func TestWritesAreSerialized(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "0")
	var group sync.WaitGroup
	var won atomic.Int32
	for range 8 {
		group.Go(func() {
			_, err := r.Write(t.Context(), WriteRequest{Path: "a", Content: "1", ExpectedSHA256: strp(digestOf("0"))})
			if err == nil {
				won.Add(1)
			} else if !errs.IsCode(err, errs.SHA256Conflict) {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if won.Load() != 1 {
		t.Errorf("%d writes had the same digest", won.Load())
	}
}
