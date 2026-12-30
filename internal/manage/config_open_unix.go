//go:build !windows

package manage

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// openWith runs the editor in the terminal of the caller and waits for it.
func (o *ConfigOpener) openWith(words []string, path string) error {
	cmd := exec.Command(words[0], append(words[1:len(words):len(words)], path)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := o.run(cmd, true)
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		return errs.New(errs.ConfigOpenFailed, fmt.Sprintf("Editor '%s' failed: %v", words[0], exit))
	}
	return err
}

func openDefault(o *ConfigOpener, path string) (string, error) { return o.openOn(runtime.GOOS, path) }

func (o *ConfigOpener) openOn(goos, path string) (string, error) {
	if goos == "darwin" {
		return "open -t", o.run(exec.Command("open", "-t", path), false)
	}
	tool, err := exec.LookPath("xdg-open")
	if err != nil {
		return "", errs.New(errs.ConfigOpenFailed,
			fmt.Sprintf("No editor configured; set VISUAL or EDITOR, or edit %s manually", path))
	}
	return "xdg-open", o.run(exec.Command(tool, path), false)
}
