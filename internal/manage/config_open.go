package manage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// DefaultConfigTemplate is the initial config.toml, which allows no sudo.
const DefaultConfigTemplate = `# Ghosthand user-level daemon policy.
# Never read from project dotenv files or CLI arguments; changes apply on the next
# request or via ` + "`ghosthand daemon reload`" + `.

# Enable ` + "`ghosthand sudo`" + ` for all projects (still requires Windows desktop approval).
enable_sudo = false

# Or allow ` + "`ghosthand sudo`" + ` only for specific local project root directories:
# sudo_projects = ["D:/work/my-app"]
sudo_projects = []

# Auto-exit the background daemon after this many idle seconds (must be >= 1).
idle_timeout_seconds = 1200
`

// EnsureDefaultConfig creates a missing config.toml and reports whether it did. It never changes an
// existing file. Failures use errCode, except that a directory at path is CONFIG_INVALID.
func EnsureDefaultConfig(path, errCode string, rejectSymlinkFile bool) (created bool, err error) {
	failed := func(err error) (bool, error) {
		return false, errs.New(errCode, fmt.Sprintf("Failed to create user config %s: %v", path, err))
	}
	parent := filepath.Dir(path)
	info, err := lstat(parent)
	if err != nil {
		return failed(err)
	}
	if IsLink(parent, info) {
		return false, errs.New(errCode, "Refusing to write through symlink: "+parent)
	}
	if info, err = lstat(path); err != nil {
		return failed(err)
	}
	if info != nil {
		linked := IsLink(path, info)
		if linked && rejectSymlinkFile {
			return false, errs.New(errCode, "Refusing to use symlinked config file: "+path)
		}
		if linked {
			info, err = os.Stat(path)
		}
		if err == nil && info.IsDir() {
			return false, errs.New(errs.ConfigInvalid, "User config path is a directory: "+path)
		}
		return false, nil
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return failed(err)
	}
	switch err := createFile(path, []byte(DefaultConfigTemplate)); {
	case errors.Is(err, fs.ErrExist): // Another process was faster.
		return false, nil
	case err != nil:
		return failed(err)
	}
	return true, nil
}

// ConfigOpenReport is the result of `config open`.
type ConfigOpenReport struct {
	Path        string `json:"path"`
	Created     bool   `json:"created"`
	Opened      bool   `json:"opened"`
	Opener      string `json:"opener"`
	LogicalPath string `json:"logical_path,omitempty"`
}

// Text renders the report for people.
func (r ConfigOpenReport) Text() string {
	text := fmt.Sprintf("Opened %s\n", r.Path)
	if r.Created {
		text = fmt.Sprintf("Created default config (sudo disabled): %s\n", r.Path) + text
	}
	return text
}

// ConfigOpener opens the user-level config.toml in an editor.
type ConfigOpener struct {
	Path   string // As configured, before links are resolved.
	Getenv func(string) string

	// Replaced by tests.
	run         func(cmd *exec.Cmd, wait bool) error
	openDefault func(o *ConfigOpener, path string) (opener string, err error)
}

// NewConfigOpener returns an opener for the current user and environment.
func NewConfigOpener() (*ConfigOpener, error) {
	path, err := ipc.UserConfigPath()
	if err != nil {
		return nil, errs.New(errs.ConfigOpenFailed, "Cannot locate the user config: "+err.Error())
	}
	return &ConfigOpener{Path: path, Getenv: os.Getenv, run: runEditor, openDefault: openDefault}, nil
}

func runEditor(cmd *exec.Cmd, wait bool) error {
	if wait {
		return cmd.Run()
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// Open creates a missing config.toml and opens it with VISUAL, EDITOR, or the default of the system.
func (o *ConfigOpener) Open() (ConfigOpenReport, error) {
	created, err := EnsureDefaultConfig(o.Path, errs.ConfigOpenFailed, true)
	if err != nil {
		return ConfigOpenReport{}, err
	}
	report := ConfigOpenReport{Path: o.Path, Created: created, Opened: true}
	if report.Path, err = config.ResolvePath(o.Path); err != nil {
		return ConfigOpenReport{}, errs.New(errs.ConfigInvalid,
			fmt.Sprintf("Cannot resolve user config path %s: %v", o.Path, err))
	}
	if report.Path != o.Path {
		report.LogicalPath = o.Path
	}
	editor := pytext.Strip(o.Getenv("VISUAL"))
	if editor == "" {
		editor = pytext.Strip(o.Getenv("EDITOR"))
	}
	if editor == "" {
		report.Opener, err = o.openDefault(o, report.Path)
	} else {
		var words []string
		if words, err = splitEditorCommand(editor, filepath.Separator == '\\'); err == nil {
			report.Opener = words[0]
			err = o.openWith(words, report.Path)
		}
	}
	if err != nil {
		if _, structured := errs.As(err); !structured {
			err = errs.New(errs.ConfigOpenFailed, fmt.Sprintf("Failed to open user config %s: %v", report.Path, err))
		}
		return ConfigOpenReport{}, err
	}
	return report, nil
}

// splitEditorCommand splits VISUAL or EDITOR into words like a shell, without expanding anything. On
// Windows, a backslash is a path separator, and a single quote only counts at the start of a word because
// file names may contain it.
func splitEditorCommand(text string, windows bool) ([]string, error) {
	invalid := func(why string) error {
		return errs.New(errs.ConfigOpenFailed, fmt.Sprintf("Invalid editor command %s: %s", pytext.Repr(text), why))
	}
	var words []string
	var word strings.Builder
	var quote rune
	inWord, escaped := false, false
	for _, r := range text {
		switch {
		case escaped:
			if quote == '"' && r != '"' && r != '\\' {
				word.WriteByte('\\')
			}
			word.WriteRune(r)
			escaped = false
		case r == '\\' && !windows && quote != '\'':
			escaped, inWord = true, true
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(r)
		case r == '"' || r == '\'' && !(windows && inWord):
			quote, inWord = r, true
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, invalid("No closing quotation")
	}
	if escaped {
		return nil, invalid("No escaped character")
	}
	if inWord {
		words = append(words, word.String())
	}
	if len(words) == 0 || words[0] == "" {
		return nil, errs.New(errs.ConfigOpenFailed, "Editor command is empty")
	}
	return words, nil
}
