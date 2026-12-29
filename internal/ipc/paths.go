// Package ipc discovers, starts, and talks to the local daemon: per-user state paths, the
// single-instance lock, daemon.json, and the NDJSON client. State paths, lock bytes, and the wire
// format stay compatible with the Python baseline so both versions can coexist.
package ipc

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"

	"github.com/skir-hz/ghosthand/internal/config"
)

const (
	// StateFile holds the running daemon's port and token inside StateDir.
	StateFile = "daemon.json"
	// LockFile is held for the whole daemon lifetime inside StateDir.
	LockFile = "daemon.lock"
	// StateDirEnv overrides StateDir, for example to isolate a development daemon.
	StateDirEnv = "GHOSTHAND_STATE_DIR"
	// MaxRequestBytes bounds one NDJSON request line; it is generous so whole-file writes fit.
	MaxRequestBytes = 64 * 1024 * 1024
	// ProtocolVersion is the optional "protocol" field of requests and daemon.json.
	ProtocolVersion = 1
)

// userDir joins parts below the directory named by env, or below the home-relative fallback.
func userDir(env string, fallback ...string) (string, error) {
	if base := os.Getenv(env); base != "" {
		return base, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(append([]string{home}, fallback...)...), nil
}

// StateDir is the per-user runtime directory for the daemon lock, state file, and output cache.
func StateDir() (string, error) {
	if override := os.Getenv(StateDirEnv); override != "" {
		return config.ResolvePath(override)
	}
	base, err := "", error(nil)
	if runtime.GOOS == "windows" {
		base, err = userDir("LOCALAPPDATA", "AppData", "Local")
	} else {
		base, err = userDir("XDG_RUNTIME_DIR", ".cache")
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "ghosthand"), nil
}

// UserConfigPath is the user-level policy file. It never follows a project setting or CLI flag.
func UserConfigPath() (string, error) {
	base, err := "", error(nil)
	if runtime.GOOS == "windows" {
		base, err = userDir("APPDATA", "AppData", "Roaming")
	} else {
		base, err = userDir("XDG_CONFIG_HOME", ".config")
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "ghosthand", "config.toml"), nil
}

// OutputCacheDir is the persisted-output directory of one project, or of one explicit env file when
// envFile is non-empty.
func OutputCacheDir(projectRoot, envFile string) (string, error) {
	prefix, path := "", projectRoot
	if envFile != "" {
		prefix, path = "env_file:", envFile
	}
	key, err := config.CacheKeyPath(path)
	if err != nil {
		return "", err
	}
	state, err := StateDir()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(prefix + key))
	return filepath.Join(state, "outputs", hex.EncodeToString(digest[:])[:16]), nil
}
