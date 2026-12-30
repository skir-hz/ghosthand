package ops

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// localDir creates files with the given content. A name that ends with a slash is a directory.
func localDir(t *testing.T, files map[string]string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		putLocal(t, root, name, content)
	}
	return root
}

func putLocal(t *testing.T, root, name, content string) {
	t.Helper()
	full := filepath.Join(root, name)
	if strings.HasSuffix(name, "/") {
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanLocalTree(t *testing.T) {
	big := payload(3*fileChunkSize + 7)
	files := map[string]string{
		"a.txt": "a", "empty": "", "big": big, "sub/deep/b.txt": "b", "中 文/c": "c", "none/": "",
		"skip/x": "x", "sub/skip/": "", "sub/x.map": "x", "keep.map/y": "y",
	}
	for i := range 200 {
		files[fmt.Sprintf("many/%d", i)] = fmt.Sprint(i)
	}
	root := localDir(t, files)
	outside := localDir(t, map[string]string{"secret": "x"})
	linkDir(t, outside, filepath.Join(root, "link"))
	linkDir(t, outside, filepath.Join(root, "sub", "link"))
	linkDir(t, outside, filepath.Join(root, "sub", "excluded"))
	linkDir(t, filepath.Join(root, "gone"), filepath.Join(root, "dangling"))
	links := 3
	if err := os.Symlink(filepath.Join(root, "a.txt"), filepath.Join(root, "file link")); err == nil {
		links++
	} else {
		t.Logf("no symlinks here: %v", err)
	}

	// "excluded/" only matches directories, and a link is none.
	tree, err := scanLocalTree(t.Context(), root, []string{"skip", "x.map", "sub/excluded", "link/"})
	if err != nil {
		t.Fatal(err)
	}
	if tree.skippedSymlinks != links {
		t.Errorf("%d links, want %d", tree.skippedSymlinks, links)
	}
	if got, want := slices.Sorted(maps.Keys(tree.dirs)), []string{"keep.map", "many", "none", "sub", "sub/deep", "中 文"}; !slices.Equal(got, want) {
		t.Errorf("directories %q, want %q", got, want)
	}
	for _, name := range []string{"skip/x", "sub/x.map"} {
		delete(files, name)
	}
	for name, content := range files {
		if strings.HasSuffix(name, "/") {
			continue
		}
		file := tree.files[name]
		if file == nil || file.size != int64(len(content)) || file.sha256 != digestOf(content) || file.executable || file.path != filepath.Join(root, name) {
			t.Errorf("%s: %+v", name, file)
		}
		delete(tree.files, name)
	}
	if len(tree.files) != 0 {
		t.Errorf("unexpected files %q", slices.Collect(maps.Keys(tree.files)))
	}
}

func TestScanExecutable(t *testing.T) {
	root := localDir(t, map[string]string{"run": "x", "data": "x"})
	if err := os.Chmod(filepath.Join(root, "run"), 0o710); err != nil {
		t.Fatal(err)
	}
	tree, err := scanLocalTree(t.Context(), root, nil)
	if err != nil || tree.files["run"].executable != (runtime.GOOS != "windows") || tree.files["data"].executable {
		t.Errorf("%v, %+v", err, tree)
	}
}

func TestScanFailures(t *testing.T) {
	root := localDir(t, map[string]string{"a": "a", "sub/b": "b"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := scanLocalTree(ctx, root, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
	if err := (&syncFile{path: filepath.Join(root, "a")}).computeDigest(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled digest: %v", err)
	}
	if _, err := scanLocalTree(t.Context(), filepath.Join(root, "gone"), nil); !errs.IsCode(err, errs.IOError) {
		t.Errorf("a missing directory must never look empty: %v", err)
	}
	if err := (&syncFile{path: filepath.Join(root, "gone")}).computeDigest(t.Context()); !errs.IsCode(err, errs.IOError) {
		t.Errorf("a missing file must never look deleted: %v", err)
	}
	if runtime.GOOS != "windows" && os.Getuid() != 0 {
		for _, name := range []string{"a", "sub"} {
			if err := os.Chmod(filepath.Join(root, name), 0); err != nil {
				t.Fatal(err)
			}
			if _, err := scanLocalTree(t.Context(), root, nil); !errs.IsCode(err, errs.PermissionDenied) {
				t.Errorf("%s: %v", name, err)
			}
			_ = os.Chmod(filepath.Join(root, name), 0o700)
		}
	}
	if runtime.GOOS == "linux" {
		putLocal(t, root, "bad\xff", "")
		if _, err := scanLocalTree(t.Context(), root, nil); !errs.IsCode(err, errs.InvalidArgument) {
			t.Errorf("invalid UTF-8: %v", err)
		}
	}
}

func TestResolveSyncSource(t *testing.T) {
	root := localDir(t, map[string]string{"dir/a": "a"})
	link := filepath.Join(root, "link")
	linkDir(t, filepath.Join(root, "dir"), link)
	for raw, want := range map[string]string{
		"": errs.InvalidArgument, "dir": errs.InvalidArgument, root + "\x00": errs.InvalidArgument, filepath.Join(root, "gone"): errs.PathNotFound,
		filepath.Join(root, "dir", "a"): errs.InvalidArgument, filepath.Join(root, "dir"): "", link: "",
	} {
		got, err := resolveSyncSource(raw)
		if want != "" && !errs.IsCode(err, want) || want == "" && (err != nil || got != filepath.Join(root, "dir")) {
			t.Errorf("%q: %q, %v", raw, got, err)
		}
	}
}

// TestSyncSourceDetectsChanges checks that a file that is not what was scanned never arrives completely.
func TestSyncSourceDetectsChanges(t *testing.T) {
	big := payload(2*fileChunkSize + 10)
	for name, tc := range map[string]struct{ scanned, now, code string }{
		"empty":            {"", "", ""},
		"small":            {"abc", "abc", ""},
		"big":              {big, big, ""},
		"no longer empty":  {"", "x", errs.IOError},
		"emptied":          {"abc", "", errs.IOError},
		"longer":           {"abc", "abcd", errs.IOError},
		"shorter":          {"abc", "ab", errs.IOError},
		"other content":    {"abc", "abd", errs.IOError},
		"big with an edit": {big, "x" + big[1:], errs.IOError},
	} {
		// The size is checked twice, as the file can also change after it was opened.
		for _, late := range []bool{false, true} {
			root := localDir(t, map[string]string{"f": tc.scanned})
			file := &syncFile{path: filepath.Join(root, "f")}
			if err := file.computeDigest(t.Context()); err != nil {
				t.Fatal(err)
			}
			if !late {
				putLocal(t, root, "f", tc.now)
			}
			source, err := file.open()
			var data []byte
			if err == nil {
				if late {
					putLocal(t, root, "f", tc.now)
				}
				data, err = io.ReadAll(source)
				_ = source.Close()
			}
			if tc.code == "" && (err != nil || string(data) != tc.scanned) || tc.code != "" && !errs.IsCode(err, tc.code) {
				t.Errorf("%s (late: %v): %v", name, late, err)
			}
			if err != nil && len(data) >= len(tc.scanned) && tc.scanned != "" {
				t.Errorf("%s (late: %v): all %d bytes were passed on", name, late, len(data))
			}
		}
	}
	file := &syncFile{path: filepath.Join(t.TempDir(), "gone")}
	if _, err := file.open(); !errs.IsCode(err, errs.PathNotFound) {
		t.Errorf("missing: %v", err)
	}
}

func TestRunBounded(t *testing.T) {
	items := make([]int, 100)
	for i := range items {
		items[i] = i
	}
	var running, most, calls atomic.Int32
	err := runBounded(t.Context(), 7, items, func(context.Context, int) error {
		now := running.Add(1)
		defer running.Add(-1)
		for {
			old := most.Load()
			if now <= old || most.CompareAndSwap(old, now) {
				break
			}
		}
		calls.Add(1)
		time.Sleep(time.Millisecond)
		return nil
	})
	if err != nil || calls.Load() != 100 || most.Load() > 7 || most.Load() < 2 {
		t.Errorf("%v, %d calls, %d at a time", err, calls.Load(), most.Load())
	}
	calls.Store(0)
	broken := errors.New("broken")
	err = runBounded(t.Context(), 4, items, func(ctx context.Context, i int) error {
		calls.Add(1)
		if i == 3 {
			return broken
		}
		<-ctx.Done() // The others only end because of the error.
		return ctx.Err()
	})
	if err != broken || calls.Load() != 4 {
		t.Errorf("%v after %d calls", err, calls.Load())
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runBounded(ctx, 4, items, func(context.Context, int) error { return broken }); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: %v", err)
	}
	if err := runBounded(t.Context(), 4, nil, func(context.Context, int) error { return broken }); err != nil {
		t.Errorf("nothing to do: %v", err)
	}
}
