package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// DefaultIdleTimeoutSeconds is how long an unused daemon stays alive.
const DefaultIdleTimeoutSeconds = 1200

var userConfigKeys = []string{"enable_sudo", "sudo_projects", "idle_timeout_seconds"}

// UserConfig is the trusted user-level policy and the only place that can enable sudo.
type UserConfig struct {
	EnableSudo bool
	// SudoProjects holds absolute paths as configured; SudoAllowed canonicalizes them on every check
	// so a retargeted junction or symlink cannot keep an outdated grant.
	SudoProjects       []string
	IdleTimeoutSeconds int
}

// DefaultUserConfig is the policy used when config.toml does not exist.
func DefaultUserConfig() UserConfig {
	return UserConfig{IdleTimeoutSeconds: DefaultIdleTimeoutSeconds}
}

// SudoAllowed reports whether desktop-approved sudo is enabled for projectDir. It fails closed: a
// project or allowlist entry that cannot be canonicalized never matches.
func (c UserConfig) SudoAllowed(projectDir string) bool {
	if c.EnableSudo {
		return true
	}
	if len(c.SudoProjects) == 0 {
		return false
	}
	project, err := CanonicalPath(projectDir)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(c.SudoProjects, func(entry string) bool {
		allowed, err := CanonicalPath(entry)
		return err == nil && allowed == project
	})
}

// LoadUserConfig parses config.toml strictly. A missing file yields the defaults; anything unreadable,
// malformed, mistyped, or unknown is CONFIG_INVALID so a typo can never leave an unexpected policy.
func LoadUserConfig(path string) (UserConfig, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultUserConfig(), nil
	}
	if err == nil && !utf8.Valid(data) {
		err = errNotUTF8
	}
	if err != nil {
		return UserConfig{}, invalidf("Cannot read user config %s: %v", path, err)
	}
	var raw struct {
		EnableSudo         any `toml:"enable_sudo"`
		SudoProjects       any `toml:"sudo_projects"`
		IdleTimeoutSeconds any `toml:"idle_timeout_seconds"`
	}
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return UserConfig{}, invalidf("Cannot parse user config %s: %v", path, err)
	}
	// Field matching in the TOML library ignores case, so exact key names are checked as well.
	var unknown []string
	for _, key := range append(md.Undecoded(), md.Keys()...) {
		if !slices.Contains(userConfigKeys, key[0]) {
			unknown = append(unknown, key[0])
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		unknown = slices.Compact(unknown)
		return UserConfig{}, errs.WithDetails(errs.ConfigInvalid,
			fmt.Sprintf("Unknown key(s) in user config %s: %s; allowed keys are %s",
				path, strings.Join(unknown, ", "), strings.Join(userConfigKeys, ", ")),
			map[string]any{"fields": unknown})
	}
	invalid := func(key, expected string) (UserConfig, error) {
		return UserConfig{}, errs.WithDetails(errs.ConfigInvalid,
			fmt.Sprintf("Invalid %s in user config %s: expected %s", key, path, expected),
			map[string]any{"fields": []string{key}})
	}
	cfg := DefaultUserConfig()
	var ok bool
	if raw.EnableSudo != nil {
		if cfg.EnableSudo, ok = raw.EnableSudo.(bool); !ok {
			return invalid("enable_sudo", "bool")
		}
	}
	if raw.SudoProjects != nil {
		items, isList := raw.SudoProjects.([]any)
		for _, item := range items {
			text, isString := item.(string)
			expanded := ExpandUser(text)
			if !isString || !filepath.IsAbs(expanded) {
				isList = false
				break
			}
			cfg.SudoProjects = append(cfg.SudoProjects, expanded)
		}
		if !isList {
			return invalid("sudo_projects", "list of absolute paths")
		}
	}
	if raw.IdleTimeoutSeconds != nil {
		seconds, isInt := raw.IdleTimeoutSeconds.(int64)
		if !isInt || seconds < 1 {
			return invalid("idle_timeout_seconds", "int >= 1")
		}
		// Clamp absurd values so later time.Duration arithmetic cannot overflow.
		cfg.IdleTimeoutSeconds = int(min(seconds, 1<<31-1))
	}
	return cfg, nil
}
