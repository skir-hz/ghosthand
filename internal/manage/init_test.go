package manage

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

func ptr(text string) *string { return &text }

func initOptions(t *testing.T, mode string) InitOptions {
	return InitOptions{
		Mode: mode, TargetDir: filepath.Join(t.TempDir(), "new", "project"), WorkspaceMode: "remote-workspace",
		GlobalSkillsDir: filepath.Join(t.TempDir(), "global"),
	}
}

// envValues returns the active keys of a generated .ghosthand.env.
func envValues(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := config.ParseDotenvFile(filepath.Join(dir, envFile))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{}
	for _, entry := range entries {
		values[entry.Key] = *entry.Value
	}
	return values
}

func TestInitSSH(t *testing.T) {
	opts := initOptions(t, "ssh")
	opts.Host, opts.User, opts.Root, opts.KnownHosts = ptr(" h.example "), ptr("dev"), ptr("/srv/my app"), ptr("~/kh")
	opts.WithSkill = true
	result, err := Init(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, opts.TargetDir); got != ".agents .ghosthand.env .gitignore AGENTS.md" {
		t.Errorf("files: %s", got)
	}
	values := envValues(t, opts.TargetDir)
	for key, want := range map[string]string{
		"SSH_HOST": "h.example", "SSH_USER": "dev", "REMOTE_PROJECT_ROOT": "/srv/my app", "SSH_KNOWN_HOSTS": "~/kh",
	} {
		if values[key] != want {
			t.Errorf("%s = %q, want %q", key, values[key], want)
		}
	}
	if len(values) != 4 {
		t.Errorf("active settings: %v", values)
	}
	if read(t, filepath.Join(opts.TargetDir, agentsFile)) != initTemplate("ssh", agentsFile) ||
		read(t, filepath.Join(opts.TargetDir, ".gitignore")) != minimalGitignore {
		t.Error("AGENTS.md or .gitignore has unexpected content")
	}
	if status(t, ProjectSkillsDir(opts.TargetDir)).Status != SkillUpToDate {
		t.Error("the project Skill is not installed")
	}
	path := func(name string) string { return "  - " + filepath.Join(opts.TargetDir, name) + "\n" }
	want := "Initialized ghosthand (ssh) in " + opts.TargetDir + ":\n" + path(envFile) + path(agentsFile) + path(".gitignore") +
		"Skill installed: " + filepath.Join(ProjectSkillsDir(opts.TargetDir), "ghosthand", skillFile) + "\n" +
		"Next: review .ghosthand.env, ensure host keys are present in SSH_KNOWN_HOSTS, then verify with `ghosthand ls`.\n"
	if got := result.Text(); got != want {
		t.Errorf("text %q\nwant %q", got, want)
	}
}

func TestInitAliasAndOpsTarget(t *testing.T) {
	opts := initOptions(t, "ssh")
	opts.Alias, opts.WorkspaceMode = ptr("app"), "ops-target"
	if _, err := Init(opts); err != nil {
		t.Fatal(err)
	}
	values := envValues(t, opts.TargetDir)
	_, hasHost := values["SSH_HOST"]
	_, hasUser := values["SSH_USER"]
	if values["SSH_HOST_ALIAS"] != "app" || values["GHOSTHAND_MODE"] != "ops-target" || hasHost || hasUser {
		t.Errorf("settings: %v", values)
	}
	if read(t, filepath.Join(opts.TargetDir, agentsFile)) != initTemplate("ssh", "AGENTS.ops-target.md") {
		t.Error("AGENTS.md is not the ops-target version")
	}
	opts.User, opts.Force = ptr("deploy"), true
	if _, err := Init(opts); err != nil || envValues(t, opts.TargetDir)["SSH_USER"] != "deploy" {
		t.Errorf("explicit user with an alias: %v, %v", envValues(t, opts.TargetDir), err)
	}
}

func TestInitWSL(t *testing.T) {
	opts := initOptions(t, "wsl")
	opts.Distro, opts.User, opts.Root, opts.EnvOnly = ptr("Ubuntu-22.04"), ptr("dev"), ptr("/home/dev/p"), true
	result, err := Init(opts)
	if err != nil || names(t, opts.TargetDir) != envFile {
		t.Fatalf("%v, files: %s", err, names(t, opts.TargetDir))
	}
	values := envValues(t, opts.TargetDir)
	if values["WSL_DISTRO"] != "Ubuntu-22.04" || values["WSL_USER"] != "dev" || values["REMOTE_PROJECT_ROOT"] != "/home/dev/p" {
		t.Errorf("settings: %v", values)
	}
	if !strings.Contains(result.Text(), "confirm WSL_DISTRO and REMOTE_PROJECT_ROOT") {
		t.Errorf("text: %q", result.Text())
	}
}

func TestInitRejectsOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		mode    string
		change  func(*InitOptions)
		message string
	}{
		"newline at the end": {"ssh", func(o *InitOptions) { o.Host = ptr("h\n") }, "--host must not contain ASCII control characters"},
		"delete character":   {"wsl", func(o *InitOptions) { o.User = ptr("a\x7f") }, "--user must not contain ASCII control characters"},
		"blank":              {"ssh", func(o *InitOptions) { o.KnownHosts = ptr("  ") }, "--known-hosts must not be empty"},
		"relative root":      {"ssh", func(o *InitOptions) { o.Root = ptr("srv") }, "--root must be an absolute POSIX path"},
		"windows root":       {"wsl", func(o *InitOptions) { o.Root = ptr(`C:\p`) }, "--root must be a Linux POSIX path inside WSL"},
		"UNC root":           {"wsl", func(o *InitOptions) { o.Root = ptr(`\\wsl.localhost\U\p`) }, "--root must be a Linux POSIX path inside WSL"},
		"distro":             {"wsl", func(o *InitOptions) { o.Distro = ptr("-d") }, "--distro must be"},
		"WSL user":           {"wsl", func(o *InitOptions) { o.User = ptr("a b") }, "--user must be a valid Linux username"},
		"target":             {"ssh", func(o *InitOptions) { o.TargetDir = " " }, "target_dir must not be empty"},
	} {
		t.Run(name, func(t *testing.T) {
			opts := initOptions(t, tc.mode)
			target := opts.TargetDir
			tc.change(&opts)
			_, err := Init(opts)
			wantCode(t, err, errs.InvalidArgument)
			if err == nil || !strings.Contains(err.Error(), tc.message) || exists(target) {
				t.Errorf("got %v, want %q and no directory", err, tc.message)
			}
		})
	}
}

func TestInitExistingFiles(t *testing.T) {
	opts := initOptions(t, "ssh")
	agents := filepath.Join(opts.TargetDir, agentsFile)
	write(t, agents, "mine")
	_, err := Init(opts)
	wantCode(t, err, errs.TargetExists)
	if names(t, opts.TargetDir) != agentsFile {
		t.Errorf("a refused run wrote files: %s", names(t, opts.TargetDir))
	}

	opts.SkipExisting = true
	result, err := Init(opts)
	if err != nil || !slices.Equal(result.Skipped, []string{agents}) || read(t, agents) != "mine" ||
		!strings.Contains(result.Text(), "Skipped existing:\n  - "+agents+"\n") {
		t.Errorf("skip: %+v, %v", result, err)
	}
	opts.SkipExisting, opts.Force, opts.NoAgents = false, true, true
	if _, err := Init(opts); err != nil || read(t, agents) != "mine" {
		t.Errorf("--no-agents touched AGENTS.md: %v", err)
	}
	opts.NoAgents = false
	if _, err := Init(opts); err != nil || read(t, agents) == "mine" {
		t.Errorf("force: %v", err)
	}
	if got := names(t, opts.TargetDir); got != ".ghosthand.env .gitignore AGENTS.md" {
		t.Errorf("files: %s", got)
	}
}

func TestInitRefusesLinksAndDirectories(t *testing.T) {
	t.Run("target is a file", func(t *testing.T) {
		opts := initOptions(t, "ssh")
		write(t, opts.TargetDir, "")
		opts.Force = true
		_, err := Init(opts)
		wantCode(t, err, errs.NotADirectory)
	})
	t.Run("directory", func(t *testing.T) {
		opts := initOptions(t, "ssh")
		write(t, filepath.Join(opts.TargetDir, agentsFile, "x"), "")
		opts.Force = true
		_, err := Init(opts)
		wantCode(t, err, errs.IsADirectory)
		if exists(filepath.Join(opts.TargetDir, envFile)) {
			t.Error(".ghosthand.env was written before the check")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		opts := initOptions(t, "ssh")
		victim := filepath.Join(t.TempDir(), "victim")
		write(t, victim, "keep")
		symlink(t, victim, filepath.Join(opts.TargetDir, envFile))
		opts.Force = true
		_, err := Init(opts)
		wantCode(t, err, errs.TargetExists)
		if read(t, victim) != "keep" {
			t.Error("the link target was overwritten")
		}
	})
}

func TestInitWithExistingSkill(t *testing.T) {
	opts := initOptions(t, "ssh")
	opts.WithSkill = true
	skill := filepath.Join(ProjectSkillsDir(opts.TargetDir), "ghosthand", skillFile)
	write(t, skill, "edited")
	_, err := Init(opts)
	wantCode(t, err, errs.SkillConflict)
	if exists(filepath.Join(opts.TargetDir, envFile)) {
		t.Error("files were written before the Skill check")
	}
	opts.SkipExisting = true
	if result, err := Init(opts); err != nil || result.SkillMessage != "Skipped existing Skill: "+skill || read(t, skill) != "edited" {
		t.Errorf("skip: %+v, %v", result, err)
	}
	opts.SkipExisting, opts.Force = false, true
	if result, err := Init(opts); err != nil || !strings.HasPrefix(result.SkillMessage, "Skill updated: ") {
		t.Errorf("force: %+v, %v", result, err)
	}
}

func TestInitGitignoreCheck(t *testing.T) {
	for content, ignored := range map[string]bool{
		"": false, "# .ghosthand.env\n": false, "*.log\n .ghosthand.env \r\n": true, "/.ghosthand.*": true, "**/*.env\n": true,
		".ghosthand.env\n!.ghosthand.env\n": false, "!/.ghosthand.env\n*.env\n": true, "sub/.ghosthand.env\n": false, ".env\n": false,
	} {
		opts := initOptions(t, "ssh")
		opts.EnvOnly = true
		path := filepath.Join(opts.TargetDir, ".gitignore")
		write(t, path, content)
		result, err := Init(opts)
		if err != nil || (result.GitignoreWarning == "") != ignored || read(t, path) != content {
			t.Errorf("%q: warning %q, %v", content, result.GitignoreWarning, err)
		}
		opts.Force, opts.NoGitignore = true, true
		if result, err := Init(opts); err != nil || result.GitignoreWarning != "" {
			t.Errorf("%q with --no-gitignore: %+v, %v", content, result, err)
		}
	}
}
