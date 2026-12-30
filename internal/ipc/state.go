package ipc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
)

// State is the content of daemon.json. Token authenticates local requests and must never be logged.
type State struct {
	PID       int     `json:"pid"`
	Port      int     `json:"port"`
	Token     string  `json:"token"`
	StartedAt float64 `json:"started_at"`
	Version   string  `json:"version"`
	// GitCommit is nil when the build carries no VCS information.
	GitCommit *string `json:"git_commit"`
	// Protocol and BuildFingerprint are absent in daemon.json files written by the Python version.
	Protocol         int    `json:"protocol,omitempty"`
	BuildFingerprint string `json:"build_fingerprint,omitempty"`
}

// BuildFingerprint identifies the running executable file (path, size, mtime). It tells rebuilt
// development binaries apart, which all share one version string. It is empty when unavailable.
func BuildFingerprint() string {
	executable, err := os.Executable()
	if err != nil {
		return ""
	}
	// The raw path keeps the letter case it was launched with, so compare the canonical one.
	path, err := config.CanonicalPath(executable)
	if err != nil {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d|%d", path, info.Size(), info.ModTime().UnixNano())
}

// IsOtherBuild reports whether the daemon that wrote s runs a different executable than this process.
// It is false for daemons that do not publish a fingerprint.
func (s *State) IsOtherBuild() bool {
	return s.BuildFingerprint != "" && s.BuildFingerprint != BuildFingerprint()
}

func statePath() (string, error) {
	dir, err := StateDir()
	return filepath.Join(dir, StateFile), err
}

// ReadState loads daemon.json, or returns nil when it is missing or lacks a usable port and token.
// Other fields are optional and ignored when mistyped, because another version may have written them.
func ReadState() *State {
	path, err := statePath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil
	}
	var state State
	if json.Unmarshal(raw["port"], &state.Port) != nil || json.Unmarshal(raw["token"], &state.Token) != nil ||
		state.Port < 1 || state.Port > 65535 || state.Token == "" {
		return nil
	}
	for name, target := range map[string]any{
		"pid": &state.PID, "started_at": &state.StartedAt, "version": &state.Version, "git_commit": &state.GitCommit,
		"protocol": &state.Protocol, "build_fingerprint": &state.BuildFingerprint,
	} {
		_ = json.Unmarshal(raw[name], target)
	}
	return &state
}

// WriteState atomically replaces daemon.json with an owner-only file.
func WriteState(state State) error {
	path, err := statePath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), StateFile+".*.tmp") // Created with mode 0600.
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(temp)
	encoder.SetEscapeHTML(false)
	err = encoder.Encode(state)
	if err = errors.Join(err, temp.Close()); err == nil {
		err = retryFileOp(func() error { return os.Rename(temp.Name(), path) })
	}
	if err != nil {
		_ = os.Remove(temp.Name())
	}
	return err
}

// retryFileOp repeats an operation for a short time on Windows, where a concurrent reader briefly blocks
// replacing and deleting a file.
func retryFileOp(op func() error) error {
	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 25
	}
	for {
		err := op()
		attempts--
		if err == nil || errors.Is(err, fs.ErrNotExist) || attempts == 0 {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// RemoveState deletes daemon.json. A non-empty token restricts this to the file written by that
// daemon, so a dying daemon never unpublishes its successor.
func RemoveState(token string) error {
	if token != "" {
		if state := ReadState(); state == nil || state.Token != token {
			return nil
		}
	}
	path, err := statePath()
	if err != nil {
		return err
	}
	if err := retryFileOp(func() error { return os.Remove(path) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
