// Package errs defines the structured, machine-readable error shared by the CLI, daemon, and backends.
package errs

import (
	"bytes"
	"encoding/json"
	"errors"
)

// Error codes are part of the public CLI/JSON contract; never rename or reuse them.
const (
	// Local IPC and daemon lifecycle.
	AuthFailed           = "AUTH_FAILED"
	InvalidRequest       = "INVALID_REQUEST"
	InternalError        = "INTERNAL_ERROR"
	DaemonStopping       = "DAEMON_STOPPING"
	DaemonBusy           = "DAEMON_BUSY"
	DaemonNotRunning     = "DAEMON_NOT_RUNNING"
	DaemonStartFailed    = "DAEMON_START_FAILED"
	DaemonStopTimeout    = "DAEMON_STOP_TIMEOUT"
	DaemonConnectionLost = "DAEMON_CONNECTION_LOST"
	DaemonError          = "DAEMON_ERROR"

	// Configuration and arguments.
	ConfigMissing   = "CONFIG_MISSING"
	ConfigInvalid   = "CONFIG_INVALID"
	InvalidArgument = "INVALID_ARGUMENT"
	CommandBlocked  = "COMMAND_BLOCKED"

	// Remote connection.
	ConnectionFailed = "CONNECTION_FAILED"
	HostKeyFailed    = "HOST_KEY_FAILED"
	Timeout          = "TIMEOUT"

	// Files and transfers.
	PathNotFound      = "PATH_NOT_FOUND"
	PathOutsideRoot   = "PATH_OUTSIDE_ROOT"
	NotADirectory     = "NOT_A_DIRECTORY"
	IsADirectory      = "IS_A_DIRECTORY"
	PermissionDenied  = "PERMISSION_DENIED"
	TargetExists      = "TARGET_EXISTS"
	IOError           = "IO_ERROR"
	FileTooLarge      = "FILE_TOO_LARGE"
	BinaryFile        = "BINARY_FILE"
	NonUTF8File       = "NON_UTF8_FILE"
	SHA256Conflict    = "SHA256_CONFLICT"
	PatchMatchFailed  = "PATCH_MATCH_FAILED"
	AtomicUnsupported = "ATOMIC_UNSUPPORTED"

	// Command execution, search, and jobs.
	ExecStartFailed      = "EXEC_START_FAILED"
	OutputNotFound       = "OUTPUT_NOT_FOUND"
	SearchBackendMissing = "SEARCH_BACKEND_MISSING"
	SearchFailed         = "SEARCH_FAILED"
	JobNotFound          = "JOB_NOT_FOUND"
	JobUnavailable       = "JOB_UNAVAILABLE"

	// Desktop-approved sudo.
	SudoDisabled        = "SUDO_DISABLED"
	SudoBusy            = "SUDO_BUSY"
	SudoNotStarted      = "SUDO_NOT_STARTED"
	ApprovalUnavailable = "APPROVAL_UNAVAILABLE"
	ApprovalTimeout     = "APPROVAL_TIMEOUT"
	ApprovalCancelled   = "APPROVAL_CANCELLED"

	// Local maintenance commands.
	SkillConflict      = "SKILL_CONFLICT"
	SkillIOError       = "SKILL_IO_ERROR"
	SkillSymlink       = "SKILL_SYMLINK"
	InstallFailed      = "INSTALL_FAILED"
	ConfigOpenFailed   = "CONFIG_OPEN_FAILED"
	UpdateCheckFailed  = "UPDATE_CHECK_FAILED"
	UpdateFetchFailed  = "UPDATE_FETCH_FAILED"
	UpdateVerifyFailed = "UPDATE_VERIFY_FAILED"
	UpdateUnsupported  = "UPDATE_UNSUPPORTED"
	UpdateTimeout      = "UPDATE_TIMEOUT"
	UpdateFailed       = "UPDATE_FAILED"
	NotImplemented     = "NOT_IMPLEMENTED"
)

// Error is a structured failure carrying a stable code, a human message, and optional details.
type Error struct {
	ErrorCode string
	Message   string
	Details   map[string]any
}

// New returns an Error without details.
func New(code, message string) *Error {
	return &Error{ErrorCode: code, Message: message}
}

// WithDetails returns an Error carrying the given details map.
func WithDetails(code, message string, details map[string]any) *Error {
	return &Error{ErrorCode: code, Message: message, Details: details}
}

// Error implements the error interface with the human-readable message only.
func (e *Error) Error() string { return e.Message }

// MarshalJSON encodes the wire representation in contract order without HTML escaping; "details" is
// always an object.
func (e *Error) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(struct {
		ErrorCode string         `json:"error_code"`
		Message   string         `json:"message"`
		Details   map[string]any `json:"details"`
	}{e.ErrorCode, e.Message, e.details()})
	return buf.Bytes(), err
}

func (e *Error) details() map[string]any {
	if e.Details == nil {
		return map[string]any{}
	}
	return e.Details
}

// As extracts the structured Error from an error chain.
func As(err error) (*Error, bool) {
	var target *Error
	ok := errors.As(err, &target)
	return target, ok
}

// IsCode reports whether err carries a structured Error with the given code.
func IsCode(err error, code string) bool {
	target, ok := As(err)
	return ok && target.ErrorCode == code
}
