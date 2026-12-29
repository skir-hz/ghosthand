// Package config loads and validates project dotenv settings, the user-level config.toml policy, and
// the path rules shared by the CLI and daemon.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/sshcfg"
)

// ProjectEnvFiles lists project dotenv files in precedence order; only the first marks a project root.
var ProjectEnvFiles = [2]string{".ghosthand.env", ".env"}

// Mode is the GHOSTHAND_MODE project workflow.
type Mode string

const (
	ModeRemoteWorkspace Mode = "remote-workspace"
	ModeOpsTarget       Mode = "ops-target"
)

// Endpoint is one resolved SSH hop.
type Endpoint = sshcfg.Endpoint

// AliasResolver resolves an ~/.ssh/config alias. An empty user or nil port means "not set in the
// project config", so the alias stanza applies.
type AliasResolver func(alias, user string, port *int) (*sshcfg.Resolution, error)

// LoadOptions selects where LoadSettings reads from.
type LoadOptions struct {
	// CWD is where the upward project search starts; ignored when EnvFile is set.
	CWD string
	// EnvFile loads exactly this dotenv file, without searching or merging .env.
	EnvFile string
	// ProcessEnv lets non-empty process variables override the files. The daemon must keep it false:
	// it is shared by all projects, so the environment it started with must never leak into them.
	ProcessEnv bool
	// AliasResolver replaces sshcfg.ResolveAlias in tests.
	AliasResolver AliasResolver
}

// Settings is the validated configuration of one SSH or WSL project.
type Settings struct {
	Host              string
	User              string
	Port              int
	Root              string
	KnownHosts        string
	Key               string
	KeyPassphrase     string
	Password          string
	KeepaliveInterval int
	MaxConcurrentExec int
	OutputLimit       int
	TargetName        string
	Jumps             []Endpoint
	// IdentityFiles comes from the SSH alias and keeps the nil/empty distinction of Endpoint.Keys.
	IdentityFiles []string
	// SSHConfigFiles lists the OpenSSH config files read to resolve the alias, for change detection.
	SSHConfigFiles   []string
	CommandBlacklist []*regexp.Regexp
	ReadonlyRoots    []string
	WritableRoots    []string
	RestrictToRoot   bool
	WSLDistro        string
	WSLUser          string
	Mode             Mode
	ModeExplicit     bool
	ProjectDir       string
	// EnvFile is the resolved explicit env file, or empty for a searched project.
	EnvFile string
}

// IsWSL reports whether the project targets a local WSL distribution.
func (s *Settings) IsWSL() bool { return s.WSLDistro != "" }

// EffectiveRestrictToRoot is true when any path allowlist is active.
func (s *Settings) EffectiveRestrictToRoot() bool {
	return s.RestrictToRoot || len(s.ReadonlyRoots) > 0 || len(s.WritableRoots) > 0
}

// AllReadRoots returns every extra root that may be read.
func (s *Settings) AllReadRoots() []string {
	return append(append([]string(nil), s.ReadonlyRoots...), s.WritableRoots...)
}

// Target is the display name of the configured target.
func (s *Settings) Target() string {
	switch {
	case s.TargetName != "":
		return s.TargetName
	case s.IsWSL() && s.WSLUser != "":
		return "wsl:" + s.WSLUser + "@" + s.WSLDistro
	case s.IsWSL():
		return "wsl:" + s.WSLDistro
	}
	return fmt.Sprintf("%s@%s:%d", s.User, s.Host, s.Port)
}

// CheckCommand rejects commands matching SSH_COMMAND_BLACKLIST. RE2 "$" only matches at the very end,
// so the command is checked again without its final line break, as Python's "$" would.
func (s *Settings) CheckCommand(command string) error {
	unixTrimmed := strings.TrimSuffix(command, "\n")
	variants := []string{command, unixTrimmed, strings.TrimSuffix(unixTrimmed, "\r")}
	for _, rule := range s.CommandBlacklist {
		for _, variant := range variants {
			if rule.MatchString(variant) {
				return errs.New(errs.CommandBlocked, "Command blocked by local policy")
			}
		}
	}
	return nil
}

func invalidf(format string, args ...any) error {
	return errs.New(errs.ConfigInvalid, fmt.Sprintf(format, args...))
}

// envSource merges dotenv files (first file wins) under optional process variables.
type envSource struct {
	files      map[string]string
	processEnv bool
}

func (e *envSource) merge(path, label string) error {
	entries, err := ParseDotenvFile(path)
	if err != nil {
		return invalidf("Cannot read %s as UTF-8", label)
	}
	for _, entry := range entries {
		if _, exists := e.files[entry.Key]; !exists && entry.Value != nil {
			e.files[entry.Key] = *entry.Value
		}
	}
	return nil
}

// get returns the raw value; an empty process variable falls back to the files, while an explicit
// empty KEY= in the first file already overrides later files.
func (e *envSource) get(name string) string {
	if e.processEnv {
		if value := os.Getenv(name); value != "" {
			return value
		}
	}
	return e.files[name]
}

func (e *envSource) getTrimmed(name string) string { return pytext.Strip(e.get(name)) }

func (e *envSource) getInt(name string, fallback, minValue int) (int, error) {
	value := int64(fallback)
	if raw := e.get(name); raw != "" {
		parsed, err := pytext.ParseInt(raw)
		if err != nil || int64(int(parsed)) != parsed {
			return 0, invalidf("%s must be an integer", name)
		}
		value = parsed
	}
	if value < int64(minValue) {
		return 0, invalidf("%s must be >= %d", name, minValue)
	}
	return int(value), nil
}

// getBool returns nil when the variable is unset or blank.
func (e *envSource) getBool(name string) (*bool, error) {
	var value bool
	switch strings.ToLower(e.getTrimmed(name)) {
	case "":
		return nil, nil
	case "1", "true", "yes", "on":
		value = true
	case "0", "false", "no", "off":
	default:
		return nil, invalidf("%s must be a boolean (1/0, true/false, yes/no, on/off)", name)
	}
	return &value, nil
}

// getStrings decodes a JSON array of strings; ok is false for any other JSON shape.
func (e *envSource) getStrings(name string) (items []string, ok bool) {
	raw := e.getTrimmed(name)
	if raw == "" {
		return nil, true
	}
	var decoded any
	if json.Unmarshal([]byte(raw), &decoded) != nil {
		return nil, false
	}
	list, ok := decoded.([]any)
	if !ok {
		return nil, false
	}
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			return nil, false
		}
		items = append(items, text)
	}
	return items, true
}

func (e *envSource) getRoots(name string) ([]string, error) {
	items, ok := e.getStrings(name)
	roots := make([]string, 0, len(items))
	for _, item := range items {
		if !strings.HasPrefix(item, "/") || strings.ContainsAny(item, "\x00\\") || hasDotDot(item) {
			ok = false
			break
		}
		roots = append(roots, NormalizePOSIX(item))
	}
	if !ok {
		return nil, invalidf("%s must be a JSON array of absolute POSIX paths without '..'", name)
	}
	return roots, nil
}

// Python re treats {,n} as a repetition, but RE2 silently matches it literally. Rejecting it keeps a
// blacklist rule from quietly never matching.
var openRepeatRE = regexp.MustCompile(`\{,[0-9]*\}`)

func (e *envSource) getBlacklist() ([]*regexp.Regexp, error) {
	const name = "SSH_COMMAND_BLACKLIST"
	const usage = name + " must be a JSON array of nonempty valid regex strings"
	items, ok := e.getStrings(name)
	if !ok {
		return nil, invalidf(usage)
	}
	rules := make([]*regexp.Regexp, 0, len(items))
	for index, item := range items {
		if pytext.Strip(item) == "" {
			return nil, invalidf(usage)
		}
		rule, err := regexp.Compile(item)
		if err == nil && openRepeatRE.MatchString(item) {
			err = errors.New("write {0,n} instead of {,n}")
		}
		if err != nil {
			return nil, invalidf("%s; rule %d %s is not supported by Go RE2 syntax: %v",
				usage, index+1, pytext.Repr(item), err)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

// loadSource locates and reads the dotenv files, returning the project directory and resolved env file.
func loadSource(opts LoadOptions) (src *envSource, projectDir, envFile string, err error) {
	src = &envSource{files: map[string]string{}, processEnv: opts.ProcessEnv}
	if opts.EnvFile == "" {
		cwd := opts.CWD
		if cwd == "" {
			cwd = "."
		}
		if projectDir, err = FindProjectDir(cwd); err != nil {
			return nil, "", "", invalidf("Invalid project directory: %s", cwd)
		}
		for _, name := range ProjectEnvFiles {
			path := filepath.Join(projectDir, name)
			if info, statErr := os.Stat(path); statErr != nil || !info.Mode().IsRegular() {
				continue
			}
			if err = src.merge(path, name); err != nil {
				return nil, "", "", err
			}
		}
		return src, projectDir, "", nil
	}
	envFile, err = ResolvePath(opts.EnvFile)
	if err != nil {
		return nil, "", "", invalidf("Invalid env file path: %s", opts.EnvFile)
	}
	info, err := os.Stat(envFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, "", "", errs.New(errs.ConfigMissing, "Env file not found: "+envFile)
	case err != nil:
		return nil, "", "", invalidf("Invalid env file path: %s", opts.EnvFile)
	case !info.Mode().IsRegular():
		return nil, "", "", invalidf("Env file path is not a regular file: %s", envFile)
	}
	if err = src.merge(envFile, filepath.Base(envFile)); err != nil {
		return nil, "", "", err
	}
	return src, filepath.Dir(envFile), envFile, nil
}

func missingHint(pronoun, envFile string, processEnv bool) string {
	switch {
	case envFile != "" && processEnv:
		return fmt.Sprintf("Set %s via environment variables or in %s", pronoun, envFile)
	case envFile != "":
		return fmt.Sprintf("Set %s in %s (CLI daemon ignores process environment variables)", pronoun, envFile)
	case processEnv:
		return fmt.Sprintf("Set %s via environment variables or .ghosthand.env / .env "+
			"in the current project directory", pronoun)
	}
	return fmt.Sprintf("Set %s in .ghosthand.env or .env in the project directory "+
		"(or pass --env-file <path>; CLI daemon ignores process environment variables)", pronoun)
}

// LoadSettings reads, merges, and validates one project configuration.
func LoadSettings(opts LoadOptions) (*Settings, error) {
	src, projectDir, envFile, err := loadSource(opts)
	if err != nil {
		return nil, err
	}
	s := &Settings{
		Host:       src.getTrimmed("SSH_HOST"),
		User:       src.getTrimmed("SSH_USER"),
		Root:       src.getTrimmed("REMOTE_PROJECT_ROOT"),
		WSLDistro:  src.getTrimmed("WSL_DISTRO"),
		WSLUser:    src.getTrimmed("WSL_USER"),
		ProjectDir: projectDir,
		EnvFile:    envFile,
	}
	alias := src.getTrimmed("SSH_HOST_ALIAS")
	if err := s.checkTarget(alias, envFile, opts.ProcessEnv); err != nil {
		return nil, err
	}
	s.Root = NormalizePOSIX(s.Root)
	if err := s.loadCommon(src); err != nil {
		return nil, err
	}
	if s.IsWSL() {
		s.User = s.WSLUser
		return s, nil
	}
	if err := s.loadSSH(src, alias, opts.AliasResolver); err != nil {
		return nil, err
	}
	return s, nil
}

// checkTarget enforces the required fields and the SSH/WSL mutual exclusions.
func (s *Settings) checkTarget(alias, envFile string, processEnv bool) error {
	if s.WSLUser != "" && !s.IsWSL() {
		return invalidf("WSL_USER requires WSL_DISTRO")
	}
	type field struct{ name, value string }
	if s.IsWSL() {
		var conflicts []string
		for _, f := range []field{{"SSH_HOST", s.Host}, {"SSH_HOST_ALIAS", alias}, {"SSH_USER", s.User}} {
			if f.value != "" {
				conflicts = append(conflicts, f.name)
			}
		}
		if len(conflicts) > 0 {
			hint := ""
			if s.User != "" {
				hint = "; use WSL_USER instead of SSH_USER"
			}
			return invalidf("WSL_DISTRO is mutually exclusive with %s%s", strings.Join(conflicts, ", "), hint)
		}
		if !ValidWSLDistro(s.WSLDistro) {
			return invalidf("WSL_DISTRO must be '*' or a valid WSL distribution name")
		}
		if s.WSLUser != "" && !ValidWSLUser(s.WSLUser) {
			return invalidf("WSL_USER must be a valid Linux username")
		}
		if s.Root == "" {
			return errs.New(errs.ConfigMissing, "Missing required configuration: REMOTE_PROJECT_ROOT. "+
				missingHint("it", envFile, processEnv))
		}
	} else {
		if s.Host != "" && alias != "" {
			return invalidf("SSH_HOST and SSH_HOST_ALIAS are mutually exclusive")
		}
		var missing []string
		for _, f := range []field{
			{"SSH_HOST, SSH_HOST_ALIAS, or WSL_DISTRO", s.Host + alias},
			{"SSH_USER", s.User + alias},
			{"REMOTE_PROJECT_ROOT", s.Root},
		} {
			if f.value == "" {
				missing = append(missing, f.name)
			}
		}
		if len(missing) > 0 {
			return errs.New(errs.ConfigMissing, fmt.Sprintf("Missing required SSH configuration: %s. %s",
				strings.Join(missing, ", "), missingHint("them", envFile, processEnv)))
		}
	}
	if !strings.HasPrefix(s.Root, "/") || strings.ContainsRune(s.Root, 0) {
		if s.IsWSL() && windowsPathRE.MatchString(s.Root) {
			return invalidf(`REMOTE_PROJECT_ROOT must be a Linux POSIX path inside WSL ` +
				`(e.g. /home/user/project), not a Windows or \\wsl.localhost path`)
		}
		return invalidf("REMOTE_PROJECT_ROOT must be an absolute POSIX path (e.g. /srv/project)")
	}
	return nil
}

// loadCommon reads the options shared by SSH and WSL targets.
func (s *Settings) loadCommon(src *envSource) (err error) {
	if s.MaxConcurrentExec, err = src.getInt("SSH_MAX_CONCURRENT_EXEC", 4, 1); err != nil {
		return err
	}
	if s.OutputLimit, err = src.getInt("SSH_MAX_OUTPUT_CHARS", DefaultOutputLimit, 100); err != nil {
		return err
	}
	if s.CommandBlacklist, err = src.getBlacklist(); err != nil {
		return err
	}
	if s.ReadonlyRoots, err = src.getRoots("SSH_READONLY_ROOTS"); err != nil {
		return err
	}
	if s.WritableRoots, err = src.getRoots("SSH_WRITABLE_ROOTS"); err != nil {
		return err
	}
	restrict, err := src.getBool("SSH_RESTRICT_TO_ROOT")
	if err != nil {
		return err
	}
	if restrict != nil && !*restrict && len(s.ReadonlyRoots)+len(s.WritableRoots) > 0 {
		return invalidf("SSH_RESTRICT_TO_ROOT=0 cannot be combined with SSH_READONLY_ROOTS or SSH_WRITABLE_ROOTS")
	}
	s.RestrictToRoot = restrict != nil && *restrict
	s.TargetName = src.getTrimmed("SSH_TARGET_NAME")

	mode := Mode(strings.ToLower(src.getTrimmed("GHOSTHAND_MODE")))
	s.ModeExplicit = mode != ""
	switch mode {
	case "", ModeRemoteWorkspace:
		s.Mode = ModeRemoteWorkspace
	case ModeOpsTarget:
		s.Mode = ModeOpsTarget
	default:
		return invalidf("GHOSTHAND_MODE must be 'remote-workspace' or 'ops-target'")
	}
	return nil
}

// loadSSH reads SSH-only options and resolves the optional ~/.ssh/config alias.
func (s *Settings) loadSSH(src *envSource, alias string, resolve AliasResolver) (err error) {
	if raw := src.get("SSH_PORT"); raw != "" {
		port, err := pytext.ParseInt(raw)
		if err != nil {
			return invalidf("SSH_PORT must be an integer")
		}
		if port < 1 || port > 65535 {
			return invalidf("SSH_PORT must be between 1 and 65535")
		}
		s.Port = int(port)
	}
	if s.KeepaliveInterval, err = src.getInt("SSH_KEEPALIVE_INTERVAL", 30, 0); err != nil {
		return err
	}
	knownHosts := src.getTrimmed("SSH_KNOWN_HOSTS")
	if knownHosts == "" {
		knownHosts = "~/.ssh/known_hosts"
	}
	s.KnownHosts = ExpandUser(knownHosts)
	if key := src.getTrimmed("SSH_KEY_PATH"); key != "" {
		s.Key = ExpandUser(key)
	}
	s.KeyPassphrase = src.get("SSH_KEY_PASSPHRASE")
	s.Password = src.get("SSH_PASSWORD")

	if alias != "" {
		if resolve == nil {
			resolve = sshcfg.ResolveAlias
		}
		// Pass a nil port when SSH_PORT is unset so the alias Port is not masked by the default 22.
		var port *int
		if s.Port != 0 {
			port = &s.Port
		}
		resolved, err := resolve(alias, s.User, port)
		if err != nil {
			return err
		}
		target := resolved.Target
		s.Host, s.User, s.Port = target.Host, target.User, target.Port
		s.IdentityFiles, s.Jumps, s.SSHConfigFiles = target.Keys, resolved.Jumps, resolved.ConfigFiles
	}
	if s.Port == 0 {
		s.Port = 22
	}
	return nil
}
