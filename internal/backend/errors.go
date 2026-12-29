package backend

import (
	"context"
	"errors"
	"strings"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// Sentinel errors that every backend maps its failures to. Test for them with errors.Is.
var (
	ErrNotFound       = errors.New("no such file or directory")
	ErrNotDir         = errors.New("not a directory")
	ErrPermission     = errors.New("permission denied")
	ErrExists         = errors.New("file already exists")
	ErrNotEmpty       = errors.New("directory not empty")
	ErrUnsupported    = errors.New("operation not supported")
	ErrConnectionLost = errors.New("connection lost")
	// ErrChannelOpen means a healthy connection refused one more channel. It is not reconnectable.
	ErrChannelOpen   = errors.New("channel open failed")
	ErrHostKeyFailed = errors.New("host key verification failed")
	ErrAuthFailed    = errors.New("authentication failed")
	ErrTimeout       = errors.New("operation timed out")
	ErrIO            = errors.New("remote I/O error")
	ErrConfigInvalid = errors.New("invalid connection configuration")
)

// failure is a classified error. Its cause is only exposed as text: a dropped connection often
// surfaces as io.EOF, which must not pass errors.Is(err, io.EOF) as a normal end of file.
type failure struct {
	kind   error       // Sentinel, or nil when only the public error applies.
	public *errs.Error // Specific user-facing error, or nil for the default of kind.
	cause  error
}

// Wrap classifies cause as one of the sentinels.
func Wrap(kind, cause error) error { return &failure{kind: kind, cause: cause} }

// Failure is Wrap with a specific public error code and message. kind and cause may be nil.
func Failure(kind error, code, message string, cause error) error {
	return &failure{kind: kind, public: errs.New(code, message), cause: cause}
}

func (f *failure) Error() string {
	text := ""
	if f.public != nil {
		text = f.public.Message
	} else if f.kind != nil {
		text = f.kind.Error()
	}
	if f.cause != nil {
		text += ": " + f.cause.Error()
	}
	return text
}

func (f *failure) Unwrap() []error {
	var out []error
	if f.kind != nil {
		out = append(out, f.kind)
	}
	if f.public != nil {
		out = append(out, f.public)
	}
	for _, target := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(f.cause, target) {
			out = append(out, target)
		}
	}
	return out
}

// IsReconnectable reports whether a new session may succeed where this one failed. A refused channel
// does not count: the connection still works and other operations may be using it.
func IsReconnectable(err error) bool { return errors.Is(err, ErrConnectionLost) }

// ToGhosthandError converts a backend error to the structured public error. Causes are left out
// because they can contain host names and paths. transport is EnvInfo.Transport.
func ToGhosthandError(err error, transport string) *errs.Error {
	if err == nil {
		return nil
	}
	if structured, ok := errs.As(err); ok {
		return structured
	}
	label := strings.ToUpper(transport)
	for _, m := range []struct {
		kind          error
		code, message string
	}{
		{ErrTimeout, errs.Timeout, label + " operation timed out"},
		{context.DeadlineExceeded, errs.Timeout, label + " operation timed out"},
		{ErrNotFound, errs.PathNotFound, "File or directory does not exist"},
		{ErrNotDir, errs.NotADirectory, "Path is not a directory"},
		{ErrHostKeyFailed, errs.HostKeyFailed, "SSH host key verification failed"},
		{ErrAuthFailed, errs.AuthFailed, "SSH authentication or private key loading failed"},
		{ErrPermission, errs.PermissionDenied, "Remote file access denied"},
		{ErrConfigInvalid, errs.ConfigInvalid, label + " connection configuration is invalid"},
		{ErrConnectionLost, errs.ConnectionFailed, label + " connection or channel failed"},
		{ErrChannelOpen, errs.ConnectionFailed, label + " connection or channel failed"},
		// Operations that expect these handle them before they get here, as in the Python baseline.
		{ErrExists, errs.IOError, "Remote file operation failed"},
		{ErrNotEmpty, errs.IOError, "Remote file operation failed"},
		{ErrUnsupported, errs.IOError, "Remote file operation failed"},
		{ErrIO, errs.IOError, "Remote file operation failed"},
	} {
		if errors.Is(err, m.kind) {
			return errs.New(m.code, m.message)
		}
	}
	return errs.New(errs.InternalError, "Unexpected "+label+" backend error")
}
