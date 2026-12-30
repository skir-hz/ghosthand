package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"

	"github.com/spf13/pflag"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/daemon"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/manage"
	"github.com/skir-hz/ghosthand/internal/ops"
	"github.com/skir-hz/ghosthand/internal/version"
)

// offlineOutput reads truncated output from the files of the output cache, because starting a daemon only
// for that would be slow. The result and the error details are the same as from a daemon.
func (a *app) offlineOutput(req ops.OutputRequest) error {
	envFile, projectDir, err := a.selectProject()
	if err != nil {
		return err // Never reaches a daemon either, so it has no details.
	}
	id := make([]byte, 6)
	_, _ = rand.Read(id) // Never fails.
	out := ops.OutputResult{RequestID: hex.EncodeToString(id), OutputID: req.OutputID}
	details := map[string]any{"request_id": out.RequestID, "target": nil, "output_id": out.OutputID}
	err = func() error {
		settings, err := config.LoadSettings(config.LoadOptions{CWD: projectDir, EnvFile: envFile, ProcessEnv: false})
		if err != nil {
			return err
		}
		out.Target = settings.Target()
		details["target"] = out.Target
		dir, err := ipc.OutputCacheDir(settings.ProjectDir, settings.EnvFile)
		if err != nil {
			return err
		}
		out.OutputPage, err = ops.NewOutputCache(dir).Page(req.OutputID, req.Stream, req.Offset, req.Length, settings.OutputLimit, req.OmittedOnly)
		return err
	}()
	if err != nil {
		structured, ok := errs.As(err)
		if !ok {
			return err
		}
		maps.Copy(details, structured.Details)
		return errs.WithDetails(structured.ErrorCode, structured.Message, details)
	}
	a.show(encodeJSON(out), func(r result) { a.renderOutput(r, req.OmittedOnly) })
	return nil
}

func (a *app) daemonCommand() *command {
	return &command{
		name: "daemon", summary: "Inspect or control the background daemon",
		positionals: []positional{{
			name: "action", choices: []string{"start", "status", "stop", "reload", "run"},
			help: "start: ensure background daemon is running; status: show daemon and sessions; stop: shut down daemon; " +
				"reload: reload config.toml and close sessions; run: run daemon in foreground",
		}},
		run: func(w words) (int, error) { return a.runDaemon(w.list[0]) },
	}
}

func (a *app) runDaemon(action string) (int, error) {
	if action == "run" {
		return exitOK, daemon.Run(a.ctx)
	}
	request := ipc.Request{Action: "daemon." + action}
	if action == "start" {
		request = ipc.Request{Action: "daemon.status", Start: true}
	}
	raw, err := request.Do(a.ctx)
	if errs.IsCode(err, errs.DaemonNotRunning) {
		if a.json {
			a.printValue(map[string]bool{"running": false})
		} else {
			a.printf("daemon not running\n")
		}
		return exitOK, nil
	}
	if err != nil {
		return 0, err
	}
	if a.json {
		a.printJSON(withRunning(raw))
		return exitOK, nil
	}
	switch r := result(ipc.DecodeObject(raw)); action {
	case "stop":
		a.printf("daemon stopped\n")
	case "reload":
		a.printf("daemon reloaded: closed %s session(s)\n", r.str("closed_sessions"))
	default:
		a.renderDaemonStatus(r)
	}
	return exitOK, nil
}

// withRunning prepends "running": true to a JSON object without disturbing its key order.
func withRunning(raw json.RawMessage) json.RawMessage {
	fields, isObject := bytes.CutPrefix(bytes.TrimSpace(raw), []byte("{"))
	if fields = bytes.TrimSpace(fields); !isObject || bytes.HasPrefix(fields, []byte("}")) {
		return json.RawMessage(`{"running":true}`)
	}
	return append(json.RawMessage(`{"running":true,`), fields...)
}

type daemonSummary struct {
	Running   bool    `json:"running"`
	PID       any     `json:"pid,omitempty"`
	Version   any     `json:"version,omitempty"`
	GitCommit *string `json:"git_commit,omitempty"`
	Mismatch  *bool   `json:"mismatch,omitempty"`
}

func (a *app) versionCommand() *command {
	return &command{
		name: "version", summary: "Show version, build details, and daemon status",
		run: func(words) (int, error) {
			raw, err := ipc.Request{Action: "daemon.status"}.Do(a.ctx)
			if err != nil && !errs.IsCode(err, errs.DaemonNotRunning) {
				return 0, err
			}
			executable, _ := os.Executable()
			info := struct {
				Name       string        `json:"name"`
				Version    string        `json:"version"`
				GitCommit  string        `json:"git_commit"`
				BuildDate  string        `json:"build_date"`
				Go         string        `json:"go"`
				Platform   string        `json:"platform"`
				Executable string        `json:"executable"`
				Daemon     daemonSummary `json:"daemon"`
			}{
				Name: "ghosthand", Version: version.Version, GitCommit: version.ResolvedCommit(),
				BuildDate: version.ResolvedBuildDate(), Go: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH,
				Executable: executable,
			}
			if err == nil {
				status := result(ipc.DecodeObject(raw))
				mismatch := daemonMismatch(status)
				info.Daemon = daemonSummary{Running: true, PID: status["pid"], Version: status["version"], Mismatch: &mismatch}
				if commit, ok := status["git_commit"].(string); ok {
					info.Daemon.GitCommit = &commit
				}
			}
			if a.json {
				a.printValue(info)
				return exitOK, nil
			}
			a.printf("%s %s\ngit_commit: %s\n", info.Name, info.Version, info.GitCommit)
			if info.BuildDate != "" {
				a.printf("build_date: %s\n", info.BuildDate)
			}
			a.printf("go: %s %s\nexecutable: %s\n", info.Go, info.Platform, info.Executable)
			if !info.Daemon.Running {
				a.printf("daemon: not running\n")
				return exitOK, nil
			}
			commit := ""
			if info.Daemon.GitCommit != nil {
				commit = ", git_commit=" + *info.Daemon.GitCommit
			}
			a.printf("daemon: running (pid=%s, version=%s%s)\n", text(info.Daemon.PID), dashIfNull(info.Daemon.Version), commit)
			if *info.Daemon.Mismatch {
				a.printf(staleDaemonWarning)
			}
			return exitOK, nil
		},
	}
}

func (a *app) configCommand() *command {
	return &command{
		name: "config", summary: "Locate or open user-level config.toml for manual editing",
		children: []*command{
			{
				name: "config path", summary: "Print the resolved path to user-level config.toml",
				run: func(words) (int, error) { return exitOK, a.printConfigPath() },
			},
			{
				name: "config open", summary: "Create default config.toml if missing and open it in an editor",
				run: func(words) (int, error) {
					opener, err := manage.NewConfigOpener()
					if err != nil {
						return 0, err
					}
					report, err := opener.Open()
					if err != nil {
						return 0, err
					}
					a.report(report, report.Text())
					return exitOK, nil
				},
			},
		},
	}
}

func (a *app) printConfigPath() error {
	logical, err := ipc.UserConfigPath()
	if err != nil {
		return err
	}
	info := struct {
		Path        string `json:"path"`
		Exists      bool   `json:"exists"`
		LogicalPath string `json:"logical_path,omitempty"`
	}{Path: logical}
	stat, err := os.Lstat(logical)
	switch {
	case err == nil && manage.IsLink(logical, stat): // Show the link itself; it is the policy location.
		_, err := os.Stat(logical)
		info.Exists = err == nil
	case err == nil:
		info.Exists = true
		info.Path, err = config.ResolvePath(logical)
	case errors.Is(err, fs.ErrNotExist):
		// Like an existing link itself, a linked parent directory is shown as configured.
		parent := filepath.Dir(logical)
		stat, statErr := os.Lstat(parent)
		if err = nil; statErr == nil && !manage.IsLink(parent, stat) {
			var dir string
			dir, err = config.ResolvePath(parent)
			info.Path = filepath.Join(dir, filepath.Base(logical))
		}
	}
	if err != nil {
		return errs.New(errs.ConfigInvalid, "Cannot resolve user config path "+logical+": "+err.Error())
	}
	if info.Path != logical {
		info.LogicalPath = logical
	}
	if a.json {
		a.printValue(info)
	} else {
		a.printf("%s\n", info.Path)
	}
	return nil
}

// report prints the result of a maintenance command as JSON or as the given text.
func (a *app) report(value any, text string) {
	if a.json {
		a.printValue(value)
	} else {
		a.printf("%s", text)
	}
}

// newInstaller and newUpdater are replaced by tests, which must not touch the real user environment.
var (
	newInstaller = manage.NewInstaller
	newUpdater   = manage.NewUpdater
)

func (a *app) installCommand() *command {
	var withSkill, force bool
	return &command{
		name: "install", summary: "Copy this binary to ~/.local/bin and put it on the user PATH",
		flags: func(fs *pflag.FlagSet) {
			fs.BoolVar(&withSkill, "with-skill", false, "also install the global Skill")
			fs.BoolVar(&force, "force", false, "overwrite a modified global Skill")
		},
		run: func(words) (int, error) {
			installer, err := newInstaller()
			if err != nil {
				return 0, err
			}
			report, skill, err := installer.Install(a.ctx, withSkill, force)
			switch {
			case err != nil:
				return 0, err
			case skill != nil:
				a.report([]any{report, skill}, report.Message+"\n"+skill.Message+"\n")
			default:
				a.report(report, report.Message+"\n")
			}
			return exitOK, nil
		},
	}
}

func (a *app) uninstallCommand() *command {
	return &command{
		name: "uninstall", summary: "Stop the daemon and remove the installed binary",
		run: func(words) (int, error) {
			installer, err := newInstaller()
			if err != nil {
				return 0, err
			}
			report, err := installer.Uninstall(a.ctx)
			if err != nil {
				return 0, err
			}
			a.report(report, report.Message+"\n")
			return exitOK, nil
		},
	}
}

// skillsDir returns the skills directory selected by --project or --dir, or else the global one.
func skillsDir(project, dir optString) (string, error) {
	switch {
	case dir.isSet():
		return resolveLocal("--dir", *dir.value)
	case project.isSet():
		path, err := resolveLocal("--project", *project.value)
		return manage.ProjectSkillsDir(path), err
	}
	return manage.GlobalSkillsDir()
}

func (a *app) skillCommand() *command {
	var force bool
	action := func(name, summary string, extra func(*pflag.FlagSet), run func(dir string) (manage.SkillReport, error)) *command {
		var project, custom optString
		return &command{
			name: "skill " + name, summary: summary,
			exclusive: [][]string{{"global", "project", "dir"}},
			flags: func(fs *pflag.FlagSet) {
				fs.BoolP("global", "g", false, "~/.agents/skills (default)")
				fs.Var(&project, "project", "`DIR`/.agents/skills (default DIR: .)")
				fs.Lookup("project").NoOptDefVal = "."
				fs.Var(&custom, "dir", "custom skills directory: `PATH`/ghosthand/ (SKILL.md + REFERENCE.md)")
				if extra != nil {
					extra(fs)
				}
			},
			run: func(words) (int, error) {
				dir, err := skillsDir(project, custom)
				if err != nil {
					return 0, err
				}
				report, err := run(dir)
				if err != nil {
					return 0, err
				}
				a.report(report, report.Message+"\n")
				return exitOK, nil
			},
		}
	}
	return &command{
		name: "skill", summary: "Manage the ghosthand Agent Skill",
		children: []*command{
			action("install", "Install or update the ghosthand Skill", func(fs *pflag.FlagSet) {
				fs.BoolVar(&force, "force", false, "overwrite a modified Skill on install")
			}, func(dir string) (manage.SkillReport, error) {
				global, err := manage.GlobalSkillsDir()
				if err != nil {
					return manage.SkillReport{}, err
				}
				return manage.SkillInstall(dir, global, force)
			}),
			action("status", "Check whether the ghosthand Skill is installed and up to date", nil, manage.SkillStatus),
			action("uninstall", "Remove the installed ghosthand Skill", nil, manage.SkillUninstall),
		},
	}
}

func (a *app) updateCommand() *command {
	var opts manage.UpdateOptions
	return &command{
		name: "update", summary: "Check for or install the latest GitHub release",
		exclusive: [][]string{{"with-skill", "no-skill"}},
		flags: func(fs *pflag.FlagSet) {
			fs.BoolVar(&opts.Check, "check", false, "read-only check without modifying files")
			fs.BoolVar(&opts.WithSkill, "with-skill", false, "install the global Skill if missing (and sync if already installed)")
			fs.BoolVar(&opts.NoSkill, "no-skill", false, "skip global Skill synchronization after update")
			fs.BoolVar(&opts.Force, "force", false, "overwrite a locally modified global Skill (cannot combine with --check or --no-skill)")
		},
		run: func(words) (int, error) {
			if opts.Force && (opts.Check || opts.NoSkill) {
				return 0, invalidf("--force cannot be combined with --check or --no-skill")
			}
			updater, err := newUpdater()
			if err != nil {
				return 0, err
			}
			if opts.Check {
				report, err := updater.Check(a.ctx)
				if err != nil {
					return 0, err
				}
				a.report(report, report.Text())
				return exitOK, nil
			}
			report, err := updater.Apply(a.ctx, opts)
			if err != nil {
				return 0, err
			}
			a.report(report, report.Text())
			return exitOK, nil
		},
	}
}

func (a *app) initCommand() *command {
	mode := func(name, summary string, exclusive [][]string, target func(*pflag.FlagSet, *initFlags)) *command {
		workspace := choiceValue{"remote-workspace", []string{"remote-workspace", "ops-target"}}
		opts := manage.InitOptions{Mode: name, TargetDir: "."}
		var texts initFlags
		return &command{
			name: "init " + name, summary: summary, noGlobals: true,
			positionals: []positional{{name: "target_dir", optional: true, help: "target project directory (default: .)"}},
			exclusive:   append(exclusive, []string{"force", "skip-existing"}, []string{"env-only", "with-skill"}),
			flags: func(fs *pflag.FlagSet) {
				target(fs, &texts)
				fs.Var(&workspace, "workspace-mode", "project workflow `MODE`: remote-workspace (source lives on remote/WSL) "+
					"or ops-target (local source repo, remote/WSL used for deployment & ops)")
				fs.BoolVar(&opts.Force, "force", false, "overwrite existing selected target files (and a modified project Skill when --with-skill is set)")
				fs.BoolVar(&opts.SkipExisting, "skip-existing", false, "keep existing selected target files (or project Skill) and create only missing ones")
				fs.BoolVar(&opts.NoAgents, "no-agents", false, "skip generating or managing AGENTS.md")
				fs.BoolVar(&opts.NoGitignore, "no-gitignore", false, "do not create or check .gitignore (also disables the read-only check under --env-only)")
				fs.BoolVar(&opts.EnvOnly, "env-only", false, "only generate/manage .ghosthand.env (mutually exclusive with --with-skill)")
				fs.BoolVar(&opts.WithSkill, "with-skill", false, "also install the project-level Skill (mutually exclusive with --env-only)")
			},
			run: func(w words) (int, error) {
				if len(w.list) > 0 {
					opts.TargetDir = w.list[0]
				}
				opts.WorkspaceMode = workspace.value
				opts.Host, opts.Alias, opts.KnownHosts = texts.host.value, texts.alias.value, texts.knownHosts.value
				opts.Distro, opts.User, opts.Root = texts.distro.value, texts.user.value, texts.root.value
				var err error
				if opts.GlobalSkillsDir, err = manage.GlobalSkillsDir(); err != nil {
					return 0, err
				}
				result, err := manage.Init(opts)
				if err != nil {
					return 0, err
				}
				a.printf("%s", result.Text())
				return exitOK, nil
			},
		}
	}
	return &command{
		name: "init", summary: "Initialize .ghosthand.env (and optional AGENTS.md/.gitignore)", noGlobals: true,
		children: []*command{
			mode("ssh", "Initialize an SSH target project", [][]string{{"host", "alias"}}, func(fs *pflag.FlagSet, texts *initFlags) {
				fs.Var(&texts.host, "host", "SSH `HOST` or IP (mutually exclusive with --alias)")
				fs.Var(&texts.alias, "alias", "host `ALIAS` from ~/.ssh/config (mutually exclusive with --host)")
				fs.Var(&texts.user, "user", "SSH login `USER`")
				fs.Var(&texts.root, "root", "remote Linux project root as an absolute POSIX `PATH`")
				fs.Var(&texts.knownHosts, "known-hosts", "`PATH` to OpenSSH known_hosts file")
			}),
			mode("wsl", "Initialize a local WSL project", nil, func(fs *pflag.FlagSet, texts *initFlags) {
				fs.Var(&texts.distro, "distro", "WSL `DISTRO` name or '*' for the default distro")
				fs.Var(&texts.user, "user", "WSL Linux `USER` (omit to follow the distro default)")
				fs.Var(&texts.root, "root", "WSL Linux project root as an absolute POSIX `PATH`")
			}),
		},
	}
}

// initFlags holds the optional texts of the init commands.
type initFlags struct{ host, alias, user, root, knownHosts, distro optString }
