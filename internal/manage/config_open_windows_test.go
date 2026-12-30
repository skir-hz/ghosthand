package manage

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func TestFindEditor(t *testing.T) {
	root := t.TempDir()
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	for _, path := range []string{filepath.Join(first, "code"), filepath.Join(first, "code.cmd"), filepath.Join(second, "code.exe"), filepath.Join(second, "ed.bat")} {
		write(t, path, "")
	}
	t.Setenv("GHOSTHAND_TEST_EDITORS", second)
	opener, _ := testOpener(t, map[string]string{"PATH": `relative;"` + first + `";%GHOSTHAND_TEST_EDITORS%`})
	for name, want := range map[string]string{
		"code": filepath.Join(first, "code.cmd"), "code.exe": filepath.Join(second, "code.exe"), "ed": filepath.Join(second, "ed.bat"),
		"missing": "missing", filepath.Join(first, "code"): filepath.Join(first, "code.cmd"),
	} {
		if got := opener.findEditor(name); !strings.EqualFold(got, want) {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}

// TestBatchEditor runs a real batch file, because only cmd.exe can tell whether the quoting is right.
func TestBatchEditor(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a & b (100%PATH%)^")
	script, out := filepath.Join(dir, "ed it.cmd"), filepath.Join(dir, "out.txt")
	write(t, script, "@echo off\r\n>\"%~dp0out.txt\" echo \"%~1\" \"%~2\"\r\n")
	opener, _ := testOpener(t, nil)
	opener.run = func(cmd *exec.Cmd, wait bool) error {
		if wait {
			t.Error("the editor must not block the command line")
		}
		return cmd.Run()
	}
	path := filepath.Join(dir, "x!y&whoami.toml")
	if err := opener.openWith([]string{script, "--wait"}, path); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(read(t, out)); got != `"--wait" "`+path+`"` {
		t.Errorf("the batch file received %q", got)
	}
	wantCode(t, opener.openWith([]string{script, `a"b`}, path), errs.ConfigOpenFailed)
}

func TestOpenAssociatedFallsBackToNotepad(t *testing.T) {
	opener, started := testOpener(t, nil)
	if got, err := opener.openAssociated("p", func(string) error { return nil }); got != "default" || err != nil || len(*started) != 0 {
		t.Errorf("associated: %q, %v", got, err)
	}
	if _, err := opener.openAssociated("p", func(string) error { return os.ErrPermission }); err == nil || len(*started) != 0 {
		t.Errorf("other failure: %v", err)
	}
	got, err := opener.openAssociated("p", func(string) error { return windows.ERROR_NO_ASSOCIATION })
	if got != "notepad.exe" || err != nil || len(*started) != 1 || (*started)[0].Args[1] != "p" {
		t.Errorf("fallback: %q, %v", got, err)
	}
}

func TestAppendPathEntry(t *testing.T) {
	t.Setenv("GHOSTHAND_TEST_HOME", `C:\Users\Me`)
	const dir = `C:\Users\Me\.local\bin`
	for value, want := range map[string]string{
		"":                                      dir,
		";":                                     dir,
		`C:\a;%SystemRoot%\b;`:                  `C:\a;%SystemRoot%\b;` + dir,
		`C:\a; "c:/users/ME/.local/bin/" ;C:\b`: "",
		`%GHOSTHAND_TEST_HOME%\.local\bin`:      "",
		dir + `2`:                               dir + `2;` + dir,
	} {
		got, changed := appendPathEntry(value, dir)
		if want == "" {
			want = value
		}
		if got != want || changed != (want != value) {
			t.Errorf("%q: got %q, %v", value, got, changed)
		}
	}
}
