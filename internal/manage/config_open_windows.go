package manage

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// openWith starts the editor and does not wait, because most Windows editors have their own window.
func (o *ConfigOpener) openWith(words []string, path string) error {
	argv := slices.Concat([]string{o.findEditor(words[0])}, words[1:], []string{path})
	if ext := strings.ToLower(filepath.Ext(argv[0])); ext == ".cmd" || ext == ".bat" {
		cmd, err := o.batchCommand(argv)
		if err != nil {
			return err
		}
		return o.run(cmd, false)
	}
	return o.run(exec.Command(argv[0], argv[1:]...), false)
}

var editorExts = []string{".exe", ".com", ".cmd", ".bat"}

// findEditor locates a program like Windows does, but only with an executable extension: editors such as
// VS Code put an extensionless shell script next to their .cmd launcher.
func (o *ConfigOpener) findEditor(name string) string {
	exts := editorExts
	if slices.Contains(editorExts, strings.ToLower(filepath.Ext(name))) {
		exts = []string{""}
	}
	bases := []string{config.ExpandUser(name)}
	if !strings.ContainsAny(name, `/\:`) {
		bases = nil
		for _, dir := range filepath.SplitList(o.Getenv("PATH")) {
			// A relative entry would run whatever the current directory contains.
			if dir = expandEnv(strings.Trim(strings.TrimSpace(dir), `"`)); filepath.IsAbs(dir) {
				bases = append(bases, filepath.Join(dir, name))
			}
		}
	}
	for _, base := range bases {
		for _, ext := range exts {
			if info, err := os.Stat(base + ext); err == nil && !info.IsDir() {
				return base + ext
			}
		}
	}
	return name
}

func expandEnv(text string) string {
	if expanded, err := registry.ExpandString(text); err == nil {
		return expanded
	}
	return text
}

// batchCommand runs a batch file through cmd.exe. The arguments travel in environment variables: cmd.exe
// expands those once and inside quotes, so it cannot interpret "&" or "%" in a path.
func (o *ConfigOpener) batchCommand(argv []string) (*exec.Cmd, error) {
	shell := o.Getenv("COMSPEC")
	if shell == "" {
		system, err := windows.GetSystemDirectory()
		if err != nil {
			return nil, err
		}
		shell = filepath.Join(system, "cmd.exe")
	}
	cmd := exec.Command(shell)
	cmd.Env = os.Environ()
	words := make([]string, len(argv))
	for i, value := range append([]string{shell}, argv...) {
		if strings.ContainsAny(value, "\"\r\n\x00") {
			return nil, errs.New(errs.ConfigOpenFailed,
				"Invalid character in Windows batch editor command: "+pytext.Repr(value))
		}
		if i > 0 {
			name := "_GHOSTHAND_EDITOR_ARG_" + strconv.Itoa(i-1)
			cmd.Env = append(cmd.Env, name+"="+value)
			words[i-1] = `"%` + name + `%"`
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: fmt.Sprintf(`"%s" /d /v:off /s /c "%s"`, shell, strings.Join(words, " ")),
	}
	return cmd, nil
}

func openDefault(o *ConfigOpener, path string) (string, error) {
	return o.openAssociated(path, shellOpen)
}

func (o *ConfigOpener) openAssociated(path string, open func(string) error) (string, error) {
	err := open(path)
	if errors.Is(err, windows.ERROR_NO_ASSOCIATION) {
		return "notepad.exe", o.run(exec.Command("notepad.exe", path), false)
	}
	return "default", err
}

var procShellExecute = windows.NewLazySystemDLL("shell32.dll").NewProc("ShellExecuteW")

// shellOpen opens path with the associated program. windows.ShellExecute is not used because it drops the
// return value, the only place where a missing association is always reported.
func shellOpen(path string) error {
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("open")
	code, _, lastErr := procShellExecute.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(file)), 0, 0,
		windows.SW_SHOWNORMAL)
	const noAssociation = 31 // SE_ERR_NOASSOC
	switch {
	case code > 32:
		return nil
	case code == noAssociation:
		return windows.ERROR_NO_ASSOCIATION
	case errors.Is(lastErr, windows.ERROR_SUCCESS):
		return fmt.Errorf("ShellExecute failed with code %d", code)
	}
	return lastErr
}
