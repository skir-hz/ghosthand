// Package backend defines the transport-neutral contract between remote operations and the SSH and WSL
// implementations. No SSH or SFTP library type may appear here: anything only one transport can do is
// expressed as a capability or as ErrUnsupported.
package backend

import (
	"bytes"
	"context"
	"io"
	"unicode/utf8"
)

// FileType classifies a remote directory entry. The values equal the SFTP file type numbers.
type FileType int

const (
	Regular FileType = iota + 1
	Directory
	Symlink
	Special
	Unknown
	Socket
	CharDevice
	BlockDevice
	FIFO
)

// FileAttrs holds the attributes a server reported. Every optional field has a Has flag, because zero
// is a meaningful value for all of them.
type FileAttrs struct {
	Type     FileType
	Size     int64
	HasSize  bool
	Mode     uint32 // Permission, setuid, setgid, and sticky bits only.
	HasMode  bool
	UID      uint32
	HasUID   bool
	GID      uint32
	HasGID   bool
	User     string
	HasUser  bool
	Group    string
	HasGroup bool
	MTime    float64 // Seconds since the Unix epoch.
	HasMTime bool
}

// DirEntry is one directory entry with its unmodified file name bytes.
type DirEntry struct {
	RawName []byte
	Attrs   FileAttrs
}

// ValidEntryName reports whether a server-supplied name is a single UTF-8 path component that can be
// joined to a directory safely. "." and ".." are not: joining them stays in or leaves the directory.
func ValidEntryName(raw []byte) bool {
	return len(raw) > 0 && !IsDotEntry(raw) && !bytes.ContainsAny(raw, "/\\\x00") && utf8.Valid(raw)
}

// IsDotEntry reports whether raw is "." or "..", which ScanDir drops without counting them as skipped.
func IsDotEntry(raw []byte) bool { return string(raw) == "." || string(raw) == ".." }

// OpenMode selects how FileSystem.Open opens a file.
type OpenMode int

const (
	// OpenRead opens an existing file for reading.
	OpenRead OpenMode = iota
	// OpenCreateExclusive creates a file for writing and fails if the path already exists.
	OpenCreateExclusive
)

// DefaultPermissions keep new files private until the caller decides otherwise.
const DefaultPermissions = 0o600

// OpenOptions configures FileSystem.Open.
type OpenOptions struct {
	Mode OpenMode
	// Permissions applies to OpenCreateExclusive; zero means DefaultPermissions.
	Permissions uint32
}

// CreatePermissions returns the effective permissions of a new file.
func (o OpenOptions) CreatePermissions() uint32 {
	if o.Permissions == 0 {
		return DefaultPermissions
	}
	return o.Permissions
}

// Transport names reported in EnvInfo.
const (
	TransportSSH = "ssh"
	TransportWSL = "wsl"
)

// WSLInfo identifies the resolved WSL distribution and user.
type WSLInfo struct {
	Distro string
	User   string
	UID    int
}

// EnvInfo describes the environment behind a connection.
type EnvInfo struct {
	Transport string
	// CleanPath is a PATH without Windows interop directories; empty means the remote default is fine.
	CleanPath string
	// DrvFSMounts lists mount points that are backed by Windows file systems.
	DrvFSMounts []string
	WSL         *WSLInfo // nil for other transports.
}

// CompletedProcess is the result of Connection.Run.
type CompletedProcess struct {
	// ExitStatus is nil when the remote side never reported one; that must not be taken for success.
	ExitStatus *int
	Stdout     []byte
	Stderr     []byte
}

// File is an open remote file. It is bound to the context given to FileSystem.Open: once that context
// is done, reads and writes fail. Close always releases the remote handle.
type File interface {
	Read(p []byte) (int, error)
	ReadAt(p []byte, off int64) (int, error)
	Write(p []byte) (int, error)
	// WriteAt returns ErrUnsupported unless SupportsOffsetPipeline is true.
	WriteAt(p []byte, off int64) (int, error)
	Chmod(ctx context.Context, mode uint32) error
	// Chown leaves a nil ID unchanged.
	Chown(ctx context.Context, uid, gid *int) error
	// SupportsOffsetPipeline reports whether concurrent ReadAt and WriteAt calls overlap round trips.
	SupportsOffsetPipeline() bool
	Close() error
}

// FileSystem accesses remote files by absolute POSIX path. Errors match the sentinels of this package.
// Canceling ctx stops waiting, but a change that was already requested may still take effect.
type FileSystem interface {
	Realpath(ctx context.Context, path string) (string, error)
	Stat(ctx context.Context, path string) (FileAttrs, error)
	Lstat(ctx context.Context, path string) (FileAttrs, error)
	// IsDir and IsFile follow symlinks and report false for paths that are missing or inaccessible.
	IsDir(ctx context.Context, path string) (bool, error)
	IsFile(ctx context.Context, path string) (bool, error)
	Readlink(ctx context.Context, path string) (string, error)
	// ScanDir lists a directory without "." and "..", in server order. With maxEntries > 0 it stops
	// after maxEntries+1 entries, so one extra entry means the listing is truncated. Entries whose name
	// fails ValidEntryName are left out and counted in skipped.
	ScanDir(ctx context.Context, rawPath []byte, maxEntries int) (entries []DirEntry, skipped int, err error)
	Mkdir(ctx context.Context, path string) error
	Rmdir(ctx context.Context, path string) error
	// Remove deletes a file or symlink and never a directory.
	Remove(ctx context.Context, path string) error
	Open(ctx context.Context, path string, opts OpenOptions) (File, error)
	Chmod(ctx context.Context, path string, mode uint32) error
	// Chown leaves a nil ID unchanged.
	Chown(ctx context.Context, path string, uid, gid *int) error
	Link(ctx context.Context, oldPath, newPath string) error
	// Rename fails when newPath exists.
	Rename(ctx context.Context, oldPath, newPath string) error
	// PosixRename atomically replaces newPath, or returns ErrUnsupported without touching either path.
	PosixRename(ctx context.Context, oldPath, newPath string) error
	Close() error
}

// Process is a running remote command. The caller must keep reading Stdout and Stderr, since a full
// stream blocks the command, and must call Close.
type Process interface {
	Stdin() io.WriteCloser
	Stdout() io.Reader
	Stderr() io.Reader
	// Wait returns the exit status, or nil without an error when the remote side never reported one.
	Wait() (*int, error)
	Close() error
}

// Terminator is implemented by a Process that can ask the remote side to end its command. It sends SIGTERM
// and neither waits for the command to end nor closes the process.
type Terminator interface {
	Terminate() error
}

// Connection runs commands on the target.
type Connection interface {
	// Run executes a helper command to completion. stdin may be nil.
	Run(ctx context.Context, command string, stdin []byte) (CompletedProcess, error)
	// CreateProcess starts a user command; ctx only covers the start.
	CreateProcess(ctx context.Context, command string) (Process, error)
	EnvInfo() EnvInfo
	IsClosed() bool
	Close() error
}

// Session is one established connection with its file system and resolved project root.
type Session interface {
	Conn() Connection
	FS() FileSystem
	// Root is the canonical absolute path of the project root.
	Root() string
	// Target is the display name of the resolved target.
	Target() string
	Close() error
}

// Opener establishes sessions for one configured project.
type Opener interface {
	Open(ctx context.Context) (Session, error)
}
