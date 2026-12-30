package ops

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

func TestStat(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.Add("/srv/app/a.txt", sshtest.Node{Mode: 0o640, Data: []byte("hello"), UID: 1000, GID: 100, Time: time.Unix(1_700_000_123, 0)})
	r.FS.Dir("/srv/app/dir")
	r.FS.File("/srv/app/dir/f", "")
	r.FS.Symlink("/srv/app/link", "dir/f")
	r.FS.Symlink("/srv/app/dirlink", "/srv/app/dir")
	r.FS.Symlink("/srv/app/dangling", "gone")
	r.stat = reply("GH_USER=dev\nGH_GROUP=staff\n"+strings.Repeat("AB", 32)+"  -\n", 0)
	got, err := r.Stat(t.Context(), "a.txt", true)
	if err != nil {
		t.Fatal(err)
	}
	common := []string{"type", "size", "permissions", "mode", "uid", "gid", "user", "group", "mtime", "sha256"}
	wantKeys(t, got, common...)
	const want = `{"type":"file","size":5,"permissions":416,"mode":"0640","uid":1000,"gid":100,"user":"dev","group":"staff","mtime":1700000123,"sha256":"`
	if text := toJSON(got); !strings.HasPrefix(text, want+strings.Repeat("ab", 32)+`"`) || got.Path != "/srv/app/a.txt" {
		t.Errorf("got %s", text)
	}
	for _, tc := range []struct{ path, kind, resolved, target, targetType string }{
		{".", "directory", "/srv/app", "", ""}, {"dir", "directory", "/srv/app/dir", "", ""},
		{"dirlink/f", "file", "/srv/app/dir/f", "", ""},
		{"link", "symlink", "/srv/app/link", `"dir/f"`, `"file"`}, {"dirlink", "symlink", "/srv/app/dirlink", `"/srv/app/dir"`, `"directory"`},
		{"dangling", "symlink", "/srv/app/dangling", `"gone"`, "null"}, {"/srv/app/link", "symlink", "/srv/app/link", `"dir/f"`, `"file"`},
	} {
		got, err := r.Stat(t.Context(), tc.path, false)
		if err != nil {
			t.Errorf("%s: %v", tc.path, err)
			continue
		}
		if tc.target == "" {
			wantKeys(t, got, common...)
		} else {
			wantKeys(t, got, append([]string{"symlink_target", "target_type"}, common...)...)
			if toJSON(got.symlinkInfo.Target) != tc.target || toJSON(got.TargetType) != tc.targetType {
				t.Errorf("%s leads to %s, %s", tc.path, toJSON(got.symlinkInfo.Target), toJSON(got.TargetType))
			}
		}
		if got.Type != tc.kind || got.Path != tc.resolved || got.SHA256 != nil {
			t.Errorf("%s: got %s", tc.path, toJSON(got))
		}
	}
	_, err = r.Stat(t.Context(), "gone", false)
	wantError(t, "missing", err, errs.PathNotFound, "/srv/app/gone")
	before := len(r.Commands())
	if got, err = r.Stat(t.Context(), "dir", true); err != nil || got.SHA256 != nil || len(r.Commands()) != before {
		t.Errorf("digest of a directory: %v, %s", err, toJSON(got))
	}
}

func TestStatSymlinkEscape(t *testing.T) {
	for _, strict := range []bool{false, true} {
		r := newRemote(t, func(s *config.Settings) { s.ReadonlyRoots = []string{"/data"} })
		r.FS.StrictRealpath = strict
		r.FS.File("/etc/passwd", "x")
		r.FS.File("/data/in", "x")
		r.FS.File("/srv/app/a", "x")
		for link, target := range map[string]string{
			"/srv/app/abs": "/etc/passwd", "/srv/app/rel": "../../etc/passwd", "/srv/app/gone": "/etc/gone", "/srv/app/relgone": "../gone",
			"/srv/app/data": "/data/in", "/srv/app/prefix": "/srv/app2", "/data/out": "/etc/passwd", "/data/gone": "../etc/gone", "/data/ok": "in",
			"/srv/app/sub": "/etc", "/data/project": "/srv/app/a", "/data/okgone": "x/../gone2",
		} {
			r.FS.Symlink(link, target)
		}
		for path, ok := range map[string]bool{
			"abs": false, "rel": false, "gone": false, "relgone": false, "data": false, "prefix": false, "sub": false, "sub/passwd": false,
			"/data/out": false, "/data/gone": false, "/data/ok": true, "/data/project": false, "/data/okgone": true, "/data": true,
			"/etc/passwd": false, "/data/../etc/passwd": false,
		} {
			_, err := r.Stat(t.Context(), path, true)
			if ok && err != nil || !ok && !errs.IsCode(err, errs.PathOutsideRoot) {
				t.Errorf("%s (strict %v): got %v", path, strict, err)
			}
			if err != nil && strings.Contains(err.Error(), "etc") {
				t.Errorf("%s: the message reveals the target: %v", path, err)
			}
		}
		for _, command := range r.Commands() {
			if _, args, _ := strings.Cut(command, "' _ "); strings.Contains(args, "/etc") {
				t.Errorf("ran a command for %s", args)
			}
		}
	}
}

func TestStatOwnerCache(t *testing.T) {
	r := newRemote(t, nil)
	add := func(name string, uid, gid uint32) {
		r.FS.Add("/srv/app/"+name, sshtest.Node{Mode: 0o644, Data: []byte("x"), UID: uid, GID: gid})
	}
	add("a", 1, 1)
	add("b", 1, 2)
	add("c", 3, 3)
	stat := func(name string, digest bool, wantOwner, wantArgs string) {
		t.Helper()
		before := len(r.Commands())
		got, err := r.Stat(t.Context(), name, digest)
		if err != nil {
			t.Fatal(err)
		}
		if owner := toJSON(got.User) + toJSON(got.Group); owner != wantOwner {
			t.Errorf("%s: owner %s, want %s", name, owner, wantOwner)
		}
		commands := r.Commands()[before:]
		if (wantArgs == "") != (len(commands) == 0) || len(commands) > 1 || len(commands) == 1 && !strings.HasSuffix(commands[0], " _ "+wantArgs) {
			t.Errorf("%s: commands %q", name, commands)
		}
	}
	stat("a", false, "nullnull", "1 1") // The command fails, so nothing is cached.
	r.stat = reply("GH_USER=one\nGH_GROUP=\n", 0)
	stat("a", false, `"one"null`, "1 1")
	stat("a", false, `"one"null`, "") // Unknown names are cached as well.
	r.stat = reply("GH_USER=\nGH_GROUP=two\n", 0)
	stat("b", false, `"one""two"`, "'' 2")
	stat("b", true, `"one""two"`, "/srv/app/b")
	// More lines than the probe prints cannot be trusted.
	for _, output := range []string{"GH_USER=root\nGH_USER=x\nGH_GROUP=y\n", "GH_USER=x\n" + strings.Repeat("0", 64) + "  -\nGH_GROUP=root\n"} {
		r.stat = reply(output, 0)
		stat("c", true, "nullnull", "/srv/app/c 3 3")
	}
	// Without include_sha256, an unrelated 64-hex line does not invalidate owner names.
	r.stat = reply("GH_USER=three\n"+strings.Repeat("0", 64)+"\nGH_GROUP=tri\n", 0)
	stat("c", false, `"three""tri"`, "3 3")
	r.Drop() // A new connection may lead to another host.
	r.stat = reply("GH_USER=uno\r\nGH_GROUP=uno\r\n", 0)
	stat("a", false, `"uno""uno"`, "1 1")
}

func TestStatDigestFallback(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a", "hello")
	r.FS.File(`/srv/app/it's`, "hello")
	remote := strings.Repeat("0", 64)
	for name, tc := range map[string]struct {
		output string
		status int
		want   string
	}{
		"remote": {remote + "  -\n", 0, remote}, "escaped": {`\` + remote + "  x\n", 0, remote}, "after noise": {"note\n" + remote + "\n", 0, remote},
		"failed": {remote + "\n", 1, digestOf("hello")}, "no status": {remote + "\n", sshtest.NoStatus, digestOf("hello")},
		"garbage": {"zz\n", 0, digestOf("hello")}, "short": {remote[1:] + "\n", 0, digestOf("hello")}, "nothing": {"", 0, digestOf("hello")},
	} {
		r.stat = reply(tc.output, tc.status)
		got, err := r.Stat(t.Context(), "a", true)
		if err != nil || *got.SHA256 != tc.want {
			t.Errorf("%s: %v, %s", name, err, toJSON(got))
		}
	}
	r.stat = nil
	r.FS.Add("/srv/app/secret", sshtest.Node{})
	_, err := r.Stat(t.Context(), "secret", true)
	wantError(t, "unreadable", err, errs.PermissionDenied, "/srv/app/secret")
}

func TestNameCacheForgetsOldest(t *testing.T) {
	var cache nameCache
	name := func(id uint32) *string { return new(fmt.Sprint(id)) }
	for id := range uint32(ownerCacheLimit) {
		cache.put(id, name(id))
	}
	cache.put(0, name(0)) // Now the newest.
	cache.put(1000, nil)
	var asked []uint32
	for id := range uint32(ownerCacheLimit) {
		if _, ask := cache.lookup(&id, nil); ask != nil {
			asked = append(asked, id)
		}
	}
	if !slices.Equal(asked, []uint32{1}) || len(cache.names) != ownerCacheLimit || len(cache.order) != ownerCacheLimit {
		t.Errorf("forgot %d, %d names", asked, len(cache.names))
	}
}
