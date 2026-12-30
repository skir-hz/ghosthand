package manage

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

func TestEnsureDefaultConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ghosthand", "config.toml")
	if created, err := EnsureDefaultConfig(path, errs.InstallFailed, false); err != nil || !created || read(t, path) != DefaultConfigTemplate {
		t.Fatalf("created %v, %v", created, err)
	}
	for _, want := range []string{"\nenable_sudo = false\n", "\nsudo_projects = []\n", "\nidle_timeout_seconds = 1200\n"} {
		if !strings.Contains(DefaultConfigTemplate, want) {
			t.Errorf("the template lacks %q", want)
		}
	}
	write(t, path, "mine")
	if created, err := EnsureDefaultConfig(path, errs.InstallFailed, false); err != nil || created || read(t, path) != "mine" {
		t.Errorf("existing file: created %v, %v", created, err)
	}

	directory := filepath.Join(t.TempDir(), "config.toml")
	write(t, filepath.Join(directory, "x"), "")
	_, err := EnsureDefaultConfig(directory, errs.InstallFailed, false)
	wantCode(t, err, errs.ConfigInvalid)
	write(t, filepath.Join(filepath.Dir(directory), "file"), "")
	_, err = EnsureDefaultConfig(filepath.Join(filepath.Dir(directory), "file", "config.toml"), errs.InstallFailed, false)
	wantCode(t, err, errs.InstallFailed)
}

func TestEnsureDefaultConfigLinks(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real", "config.toml")
	write(t, real, "mine")
	symlink(t, real, filepath.Join(root, "file", "config.toml"))
	symlink(t, filepath.Dir(real), filepath.Join(root, "dir"))

	linked := filepath.Join(root, "file", "config.toml")
	if created, err := EnsureDefaultConfig(linked, errs.InstallFailed, false); created || err != nil {
		t.Errorf("linked file during installation: %v, %v", created, err)
	}
	_, err := EnsureDefaultConfig(linked, errs.ConfigOpenFailed, true)
	wantCode(t, err, errs.ConfigOpenFailed)
	_, err = EnsureDefaultConfig(filepath.Join(root, "dir", "config.toml"), errs.InstallFailed, false)
	wantCode(t, err, errs.InstallFailed)
}

// testOpener records the started command instead of running it.
func testOpener(t *testing.T, env map[string]string) (*ConfigOpener, *[]*exec.Cmd) {
	t.Helper()
	root, err := config.ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var started []*exec.Cmd
	return &ConfigOpener{
		Path:   filepath.Join(root, "ghosthand", "config.toml"),
		Getenv: func(name string) string { return env[name] },
		run: func(cmd *exec.Cmd, _ bool) error {
			started = append(started, cmd)
			return nil
		},
		openDefault: func(*ConfigOpener, string) (string, error) { return "default", nil },
	}, &started
}

func TestConfigOpenChoosesEditor(t *testing.T) {
	for _, tc := range []struct {
		visual, editor, opener string
		args                   []string
	}{
		{"", " ", "default", nil},
		{`first.exe --wait "a b"`, "second", "first.exe", []string{"--wait", "a b"}},
		{"", "second.exe", "second.exe", nil},
		{"   ", " second.exe ", "second.exe", nil},
	} {
		opener, started := testOpener(t, map[string]string{"VISUAL": tc.visual, "EDITOR": tc.editor})
		got, err := opener.Open()
		if err != nil || got != (ConfigOpenReport{Path: opener.Path, Created: true, Opened: true, Opener: tc.opener}) {
			t.Errorf("%+v: got %+v, %v", tc, got, err)
		}
		if want := "Created default config (sudo disabled): " + opener.Path + "\nOpened " + opener.Path + "\n"; got.Text() != want {
			t.Errorf("text: %q", got.Text())
		}
		if tc.opener == "default" {
			if len(*started) != 0 {
				t.Errorf("%+v: started an editor", tc)
			}
		} else if want := append(append([]string{tc.opener}, tc.args...), opener.Path); len(*started) != 1 || !slices.Equal((*started)[0].Args, want) {
			t.Errorf("%+v: started %v", tc, *started)
		}
		if again, err := opener.Open(); err != nil || again.Created || again.Text() != "Opened "+opener.Path+"\n" {
			t.Errorf("second time: %+v, %v", again, err)
		}
	}
}

func TestConfigOpenFailures(t *testing.T) {
	opener, _ := testOpener(t, map[string]string{"EDITOR": `"unclosed`})
	_, err := opener.Open()
	wantCode(t, err, errs.ConfigOpenFailed)

	opener, _ = testOpener(t, map[string]string{"EDITOR": "x"})
	opener.run = func(*exec.Cmd, bool) error { return os.ErrPermission }
	_, err = opener.Open()
	wantCode(t, err, errs.ConfigOpenFailed)
	opener, _ = testOpener(t, nil)
	opener.openDefault = func(*ConfigOpener, string) (string, error) { return "", errors.New("no display") }
	_, err = opener.Open()
	wantCode(t, err, errs.ConfigOpenFailed)
}

func TestSplitEditorCommand(t *testing.T) {
	for _, tc := range []struct {
		text    string
		windows bool
		want    []string
	}{
		{"vi", false, []string{"vi"}},
		{`"/opt/my editor/ed" -w '' a\ b "x\"y\z"`, false, []string{"/opt/my editor/ed", "-w", "", "a b", `x"y\z`}},
		{"a'b c'd", false, []string{"ab cd"}},
		{`"C:\Program Files\Ed\ed.exe"  --wait`, true, []string{`C:\Program Files\Ed\ed.exe`, "--wait"}},
		{`C:\O'Brien\ed.exe 'x y'`, true, []string{`C:\O'Brien\ed.exe`, "x y"}},
		{"'", false, nil}, {`a\`, false, nil}, {`"" x`, false, nil}, {`"a`, true, nil},
	} {
		got, err := splitEditorCommand(tc.text, tc.windows)
		if !slices.Equal(got, tc.want) || (err == nil) != (tc.want != nil) {
			t.Errorf("%q: got %q, %v", tc.text, got, err)
		}
	}
}
