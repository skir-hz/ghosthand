package manage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	envFile          = ".ghosthand.env"
	agentsFile       = "AGENTS.md"
	minimalGitignore = ".ghosthand.env\n.env\nAGENTS.local.md\n"
)

// InitOptions selects what Init generates. The string pointers are nil for options that were not given.
type InitOptions struct {
	Mode          string // "ssh" or "wsl".
	TargetDir     string
	WorkspaceMode string // "remote-workspace" or "ops-target".

	Host, Alias, KnownHosts *string // SSH only.
	Distro                  *string // WSL only.
	User, Root              *string

	Force        bool // Excludes SkipExisting.
	SkipExisting bool
	NoAgents     bool
	NoGitignore  bool
	EnvOnly      bool // Excludes WithSkill.
	WithSkill    bool

	GlobalSkillsDir string // As for SkillInstall.
}

// InitResult lists what Init did.
type InitResult struct {
	Mode             string
	TargetDir        string
	Created          []string
	Skipped          []string
	SkillMessage     string
	GitignoreWarning string
}

// Text renders the result for people.
func (r InitResult) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Initialized ghosthand (%s) in %s:\n", r.Mode, r.TargetDir)
	for _, path := range r.Created {
		fmt.Fprintf(&b, "  - %s\n", path)
	}
	if len(r.Skipped) > 0 {
		b.WriteString("Skipped existing:\n")
		for _, path := range r.Skipped {
			fmt.Fprintf(&b, "  - %s\n", path)
		}
	}
	if r.SkillMessage != "" {
		b.WriteString(r.SkillMessage + "\n")
	}
	if r.GitignoreWarning != "" {
		fmt.Fprintf(&b, "Note: %s\n", r.GitignoreWarning)
	}
	check := "ensure host keys are present in SSH_KNOWN_HOSTS"
	if r.Mode == "wsl" {
		check = "confirm WSL_DISTRO and REMOTE_PROJECT_ROOT"
	}
	fmt.Fprintf(&b, "Next: review .ghosthand.env, %s, then verify with `ghosthand ls`.\n", check)
	return b.String()
}

func invalidf(format string, args ...any) error {
	return errs.New(errs.InvalidArgument, fmt.Sprintf(format, args...))
}

// Init generates the project files in opts.TargetDir. It checks everything that can be refused before it
// creates the directory or writes a file.
func Init(opts InitOptions) (InitResult, error) {
	updates, commentOut, err := opts.envUpdates()
	if err != nil {
		return InitResult{}, err
	}
	if strings.TrimSpace(opts.TargetDir) == "" || strings.ContainsRune(opts.TargetDir, 0) {
		return InitResult{}, invalidf("target_dir must not be empty or contain NUL bytes")
	}
	target := filepath.Clean(opts.TargetDir)
	result := InitResult{Mode: opts.Mode, TargetDir: target}

	skillsDir := ProjectSkillsDir(target)
	installSkill := opts.WithSkill
	if opts.WithSkill {
		if opts.SkipExisting {
			status, err := SkillStatus(skillsDir)
			if err != nil {
				return InitResult{}, err
			}
			if status.Status != SkillNotInstalled {
				installSkill = false
				result.SkillMessage = "Skipped existing Skill: " + status.Path
			}
		} else if err := SkillPreflightInstall(skillsDir, opts.Force); err != nil {
			return InitResult{}, err
		}
	}

	pending, skipped, err := opts.selectFiles(target)
	if err != nil {
		return InitResult{}, err
	}
	result.Skipped = skipped

	if err := os.MkdirAll(target, 0o755); err != nil {
		return InitResult{}, errs.New(errs.IOError, fmt.Sprintf("Cannot create %s: %v", target, err))
	}
	for _, path := range pending {
		var content string
		if filepath.Base(path) == envFile {
			content = config.RenderEnvTemplate(initTemplate(opts.Mode, ".ghosthand.env.example"), updates, commentOut)
		} else if opts.WorkspaceMode == "ops-target" {
			content = initTemplate(opts.Mode, "AGENTS.ops-target.md")
		} else {
			content = initTemplate(opts.Mode, agentsFile)
		}
		write := createFile // Never replaces a file that appeared after the check.
		if opts.Force {
			write = writeFileAtomic
		}
		if err := write(path, []byte(content)); err != nil {
			return InitResult{}, errs.New(errs.IOError, fmt.Sprintf("Cannot write %s: %v", path, err))
		}
		result.Created = append(result.Created, path)
	}
	if !opts.NoGitignore {
		if err := result.gitignore(filepath.Join(target, ".gitignore"), !opts.EnvOnly); err != nil {
			return InitResult{}, err
		}
	}
	if installSkill {
		report, err := SkillInstall(skillsDir, opts.GlobalSkillsDir, opts.Force)
		if err != nil {
			return InitResult{}, err
		}
		result.SkillMessage = report.Message
	}
	return result, nil
}

func initTemplate(mode, name string) string {
	data, err := embedassets.Templates.ReadFile("templates/" + mode + "/" + name)
	if err != nil {
		panic(err) // As in skillTemplate.
	}
	return string(data)
}

// envUpdates validates the options and turns them into changes of the .ghosthand.env template.
func (o *InitOptions) envUpdates() (updates []config.EnvUpdate, commentOut []string, err error) {
	set := func(key, value string) { updates = append(updates, config.EnvUpdate{Key: key, Value: value}) }
	if o.WorkspaceMode == "ops-target" {
		set("GHOSTHAND_MODE", "ops-target")
	}
	for _, option := range []struct {
		name, key string
		value     *string
	}{
		{"root", "REMOTE_PROJECT_ROOT", o.Root},
		{"host", "SSH_HOST", o.Host},
		{"alias", "SSH_HOST_ALIAS", o.Alias},
		{"user", strings.ToUpper(o.Mode) + "_USER", o.User},
		{"known-hosts", "SSH_KNOWN_HOSTS", o.KnownHosts},
		{"distro", "WSL_DISTRO", o.Distro},
	} {
		if option.value == nil {
			continue
		}
		value, err := cleanOption(option.name, *option.value)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case option.name == "root" && !strings.HasPrefix(value, "/"):
			if o.Mode == "wsl" && config.IsWindowsPath(value) {
				return nil, nil, invalidf("--root must be a Linux POSIX path inside WSL " +
					`(e.g. /home/developer/project), not a Windows or \\wsl.localhost path`)
			}
			return nil, nil, invalidf("--root must be an absolute POSIX path (e.g. /srv/project)")
		case option.name == "distro" && !config.ValidWSLDistro(value):
			return nil, nil, invalidf("--distro must be '*' or a valid WSL distribution name")
		case option.name == "user" && o.Mode == "wsl" && !config.ValidWSLUser(value):
			return nil, nil, invalidf("--user must be a valid Linux username")
		}
		set(option.key, value)
	}
	if o.Alias != nil {
		commentOut = append(commentOut, "SSH_HOST")
		if o.User == nil { // Otherwise the placeholder would override User from ~/.ssh/config.
			commentOut = append(commentOut, "SSH_USER")
		}
	}
	return updates, commentOut, nil
}

func cleanOption(name, value string) (string, error) {
	// Check before trimming, which would silently drop control characters at the ends.
	if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", invalidf("--%s must not contain ASCII control characters", name)
	}
	if value = pytext.Strip(value); value == "" {
		return "", invalidf("--%s must not be empty", name)
	}
	return value, nil
}

// selectFiles returns the managed files to write and the existing ones to keep.
func (o *InitOptions) selectFiles(target string) (pending, skipped []string, err error) {
	switch info, err := os.Stat(target); {
	case err == nil && !info.IsDir():
		return nil, nil, errs.New(errs.NotADirectory, "Target path exists and is not a directory: "+target)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return nil, nil, errs.New(errs.IOError, fmt.Sprintf("Cannot inspect %s: %v", target, err))
	}
	names := []string{envFile, agentsFile}
	if o.NoAgents || o.EnvOnly {
		names = names[:1]
	}
	var existing []string
	for _, name := range names {
		path := filepath.Join(target, name)
		info, err := lstat(path)
		switch {
		case err != nil:
			return nil, nil, errs.New(errs.IOError, fmt.Sprintf("Cannot inspect %s: %v", path, err))
		case info == nil:
			pending = append(pending, path)
		case o.SkipExisting:
			skipped = append(skipped, path)
		case !o.Force:
			existing = append(existing, name)
		case IsLink(path, info):
			return nil, nil, errs.New(errs.TargetExists, "Refusing to overwrite symlink: "+path)
		case info.IsDir():
			return nil, nil, errs.New(errs.IsADirectory, "Cannot overwrite directory with file: "+path)
		default:
			pending = append(pending, path)
		}
	}
	if len(existing) > 0 {
		return nil, nil, errs.New(errs.TargetExists, fmt.Sprintf("Refusing to overwrite existing file(s) in %s: %s "+
			"(pass --force to overwrite or --skip-existing to keep them)", target, strings.Join(existing, ", ")))
	}
	return pending, skipped, nil
}

// gitignore creates a missing .gitignore if create is set. It never changes an existing one, but warns if
// that does not cover .ghosthand.env.
func (r *InitResult) gitignore(path string, create bool) error {
	info, err := lstat(path)
	if err == nil && info == nil {
		if !create {
			return nil
		}
		if err = createFile(path, []byte(minimalGitignore)); err == nil {
			r.Created = append(r.Created, path)
		}
	} else if err == nil {
		if info, statErr := os.Stat(path); statErr != nil || !info.Mode().IsRegular() {
			return nil
		}
		var data []byte
		if data, err = os.ReadFile(path); err == nil && !ignoresEnvFile(string(data)) {
			r.GitignoreWarning = fmt.Sprintf(
				"Existing %s does not ignore .ghosthand.env; add '.ghosthand.env' to it manually.", path)
		}
	}
	if err != nil {
		return errs.New(errs.IOError, fmt.Sprintf("Cannot access %s: %v", path, err))
	}
	return nil
}

// ignoresEnvFile recognizes the common rules for .ghosthand.env. As in git, the last match wins.
func ignoresEnvFile(content string) bool {
	ignored := false
	for _, line := range pytext.SplitLines(content) {
		rule, negated := strings.CutPrefix(pytext.Strip(line), "!")
		rule = strings.TrimPrefix(strings.TrimPrefix(rule, "**"), "/")
		switch rule {
		case envFile, ".ghosthand.*", "*.env":
			ignored = !negated
		}
	}
	return ignored
}
