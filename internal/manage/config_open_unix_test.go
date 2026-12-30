//go:build !windows

package manage

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func TestEditorExitStatus(t *testing.T) {
	opener, _ := testOpener(t, map[string]string{"EDITOR": "sh -c 'exit 3'"})
	opener.run = func(cmd *exec.Cmd, wait bool) error {
		if !wait {
			t.Error("a terminal editor needs to be waited for")
		}
		return cmd.Run()
	}
	_, err := opener.Open()
	wantCode(t, err, errs.ConfigOpenFailed)
	if !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("got %v", err)
	}
}

func TestDefaultOpeners(t *testing.T) {
	opener, started := testOpener(t, nil)
	if got, err := opener.openOn("darwin", "p"); got != "open -t" || err != nil || !slices.Equal((*started)[0].Args, []string{"open", "-t", "p"}) {
		t.Errorf("macOS: %q, %v", got, err)
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	_, err := opener.openOn("linux", "p")
	wantCode(t, err, errs.ConfigOpenFailed)
	tool, err := copyExecutable(strings.NewReader("#!/bin/sh\n"), filepath.Join(dir, "x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("/bin/mv", tool, filepath.Join(dir, "xdg-open")).Run(); err != nil {
		t.Fatal(err)
	}
	if got, err := opener.openOn("linux", "p"); got != "xdg-open" || err != nil || !slices.Equal((*started)[1].Args[1:], []string{"p"}) {
		t.Errorf("Linux: %q, %v", got, err)
	}
}
