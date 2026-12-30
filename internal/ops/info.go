package ops

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	infoTimeout     = 10 * time.Second
	infoOutputLimit = 16_384
)

// InfoResult describes the target and the policy that applies to it.
type InfoResult struct {
	*Envelope
	Transport      string      `json:"transport"`
	Mode           config.Mode `json:"mode"`
	ModeExplicit   bool        `json:"mode_explicit"`
	ConfiguredRoot string      `json:"configured_root"`
	Root           string      `json:"root"`
	RootExists     bool        `json:"root_exists"`
	RootWritable   bool        `json:"root_writable"`
	RestrictToRoot bool        `json:"restrict_to_root"`
	ReadonlyRoots  []string    `json:"readonly_roots"`
	WritableRoots  []string    `json:"writable_roots"`
	SudoEnabled    bool        `json:"sudo_enabled"`
	OutputLimit    int         `json:"output_limit"`
	Hostname       string      `json:"hostname"`
	User           string      `json:"user"`
	UID            *int64      `json:"uid"`
	GID            *int64      `json:"gid"`
	IsRoot         bool        `json:"is_root"`
	OS             string      `json:"os"`
	Kernel         string      `json:"kernel"`
	Shell          string      `json:"shell"`
	Tools          InfoTools   `json:"tools"`
	WSLDistro      string      `json:"wsl_distro,omitempty"`
	// Hint suggests another GHOSTHAND_MODE if the local project does not look like a remote workspace.
	Hint string `json:"hint,omitempty"`
}

// InfoTools tells which optional tools the target has.
type InfoTools struct {
	RG      bool `json:"rg"`
	Git     bool `json:"git"`
	Grep    bool `json:"grep"`
	Python3 bool `json:"python3"`
	Sudo    bool `json:"sudo"`
}

// Info probes host, user, project root, and tools in one round trip.
func (p *Project) Info(ctx context.Context) (result *InfoResult, err error) {
	env := p.newEnvelope(p.settings.Root)
	defer p.explain(env, &err)
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		env.Path = s.Root()
		remote := s.Conn().EnvInfo()
		output, err := runInfoProbe(ctx, s.Conn(), buildInfoCommand(s.Root(), remote.CleanPath))
		if err != nil {
			return err
		}
		probe, err := parseInfoProbe(output)
		if err != nil {
			return err
		}
		result = p.describe(env, probe, remote.WSL)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// describe combines the probe, which must have all infoKeys, with the settings.
func (p *Project) describe(env *Envelope, probe map[string]string, wsl *backend.WSLInfo) *InfoResult {
	cfg := p.settings
	yes := func(key string) bool { return probe[key] == "1" }
	result := &InfoResult{
		Envelope: env, Transport: backend.TransportSSH, Mode: cfg.Mode, ModeExplicit: cfg.ModeExplicit,
		ConfiguredRoot: cfg.Root, Root: env.Path, RootExists: yes("root_exists"), RootWritable: yes("root_writable"),
		RestrictToRoot: cfg.EffectiveRestrictToRoot(),
		// Never nil, because an absent list has to be [] in JSON.
		ReadonlyRoots: append([]string{}, cfg.ReadonlyRoots...), WritableRoots: append([]string{}, cfg.WritableRoots...),
		SudoEnabled: p.sudoEnabled, OutputLimit: cfg.OutputLimit,
		Hostname: probe["hostname"], User: probe["user"], UID: parseID(probe["uid"]), GID: parseID(probe["gid"]),
		OS: unquoteOSRelease(probe["os_pretty"]), Kernel: probe["kernel"], Shell: probe["shell"],
		Tools: InfoTools{yes("tool_rg"), yes("tool_git"), yes("tool_grep"), yes("tool_python3"), yes("tool_sudo")},
		Hint:  opsTargetHint(cfg, env.Path),
	}
	if cfg.IsWSL() {
		result.Transport = backend.TransportWSL
	}
	if wsl != nil {
		result.WSLDistro = wsl.Distro
		if result.User == "" {
			result.User = wsl.User
		}
		if result.UID == nil && wsl.UID >= 0 {
			id := int64(wsl.UID)
			result.UID = &id
		}
	}
	result.IsRoot = result.UID != nil && *result.UID == 0
	switch {
	case result.OS == "":
		result.OS = result.Kernel
	case result.Kernel != "":
		result.OS += " (" + result.Kernel + ")"
	}
	return result
}

// pathPrefix sets PATH for one command, so that on WSL a helper never resolves to a Windows executable.
func pathPrefix(cleanPath string) string {
	if cleanPath == "" {
		return ""
	}
	return "PATH=" + pytext.ShellQuote(cleanPath) + " "
}

func buildInfoCommand(root, cleanPath string) string {
	return pathPrefix(cleanPath) + "sh -c " + pytext.ShellQuote(embedassets.MustScript("remote_info_probe.sh")) +
		" sh " + pytext.ShellQuote(root)
}

func errInfoProbe() error { return errs.New(errs.IOError, "Remote info probe failed") }

// runInfoProbe returns the output of the probe. Unlike Connection.Run it bounds the output, since a login
// shell may print anything.
func runInfoProbe(ctx context.Context, conn backend.Connection, command string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	proc, err := conn.CreateProcess(ctx, command)
	if err != nil {
		return "", err
	}
	defer func() { _ = backend.CloseBounded(proc.Close) }()
	_ = proc.Stdin().Close() // Wait reports a lost connection.
	return interruptible(ctx, func() (string, error) {
		stdout, stderr := NewOutputBuffer(infoOutputLimit), NewOutputBuffer(infoOutputLimit)
		collect := func(buffer *OutputBuffer) *streamCollector {
			return &streamCollector{sink: func(text string, _ bool) { buffer.Append(text) }}
		}
		var readers sync.WaitGroup
		var stdoutErr, stderrErr error
		readers.Go(func() { stdoutErr = collect(stdout).drain(proc.Stdout()) })
		readers.Go(func() { stderrErr = collect(stderr).drain(proc.Stderr()) })
		readers.Wait()
		status, err := proc.Wait()
		for _, err := range []error{err, stdoutErr, stderrErr} {
			if err != nil {
				return "", err
			}
		}
		if status == nil || *status != 0 || stdout.Total() > infoOutputLimit {
			return "", errInfoProbe()
		}
		return stdout.Head(), nil
	})
}

var infoKeys = []string{
	"hostname", "user", "uid", "gid", "os_pretty", "kernel", "shell", "root_exists", "root_writable",
	"tool_rg", "tool_git", "tool_grep", "tool_python3", "tool_sudo",
}

// parseInfoProbe parses NUL-terminated key=value records and requires each of infoKeys exactly once.
func parseInfoProbe(output string) (map[string]string, error) {
	known := make(map[string]bool, len(infoKeys))
	for _, key := range infoKeys {
		known[key] = true
	}
	values := make(map[string]string, len(infoKeys))
	for record := range strings.SplitSeq(output, "\x00") {
		key, value, ok := strings.Cut(record, "=")
		if !ok {
			continue // The empty end, or text that a shell printed on exit.
		}
		if !known[key] {
			continue
		}
		if _, duplicate := values[key]; duplicate {
			return nil, errInfoProbe()
		}
		values[key] = pytext.Strip(value)
	}
	if len(values) != len(infoKeys) {
		return nil, errInfoProbe()
	}
	return values, nil
}

// parseID returns nil unless text is a plain decimal number.
func parseID(text string) *int64 {
	if text == "" || len(text) > 20 || strings.Trim(text, "0123456789") != "" {
		return nil
	}
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil {
		return nil
	}
	return &id
}

var osReleaseEscapeRE = regexp.MustCompile("\\\\([\\\\\"$`])")

// unquoteOSRelease decodes a value of /etc/os-release, which follows shell quoting rules.
func unquoteOSRelease(raw string) string {
	value := pytext.Strip(raw)
	if len(value) < 2 || value[0] != value[len(value)-1] || value[0] != '"' && value[0] != '\'' {
		return value
	}
	inner := value[1 : len(value)-1]
	if value[0] == '"' {
		inner = osReleaseEscapeRE.ReplaceAllString(inner, "$1")
	}
	return pytext.Strip(inner)
}

var (
	manifestMarkers = []string{
		"pyproject.toml", "package.json", "Cargo.toml", "go.mod", "pom.xml", "build.gradle", "build.gradle.kts",
		"composer.json", "Gemfile", "CMakeLists.txt", "Makefile", "setup.py",
	}
	sourceDirMarkers = []string{"src", "app", "pkg", "cmd", "lib", "web", "frontend", "backend"}
)

// opsTargetHint looks for signs that development happens in the local project directory, so that the
// target is probably only operated on.
func opsTargetHint(cfg *config.Settings, root string) string {
	if cfg.ModeExplicit || cfg.Mode != config.ModeRemoteWorkspace || cfg.ProjectDir == "" {
		return ""
	}
	anyMatch := func(names []string, match func(os.FileInfo) bool) bool {
		for _, name := range names {
			if info, err := os.Stat(filepath.Join(cfg.ProjectDir, name)); err == nil && match(info) {
				return true
			}
		}
		return false
	}
	envName := config.ProjectEnvFiles[0]
	if cfg.EnvFile != "" {
		envName = filepath.Base(cfg.EnvFile)
	}
	hasManifest := anyMatch(manifestMarkers, func(info os.FileInfo) bool { return info.Mode().IsRegular() })
	switch {
	case root != "/" && hasManifest:
		return "GHOSTHAND_MODE is unset (default: remote-workspace) in a directory with local project files; " +
			"if you develop locally and use the remote host only for deployment/ops, " +
			"set GHOSTHAND_MODE=ops-target in " + envName
	case root == "/" && (hasManifest || anyMatch([]string{".git"}, func(os.FileInfo) bool { return true }) ||
		anyMatch(sourceDirMarkers, os.FileInfo.IsDir)):
		return "GHOSTHAND_MODE is unset (default: remote-workspace) with root=/ in a local repository; " +
			"if you develop locally and use the remote host for deployment/ops, " +
			"set GHOSTHAND_MODE=ops-target in " + envName
	}
	return ""
}
