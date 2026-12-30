package sshtest

import (
	"errors"
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

// Node is one entry of an FS.
type Node struct {
	Mode os.FileMode // Type and permissions.
	Data []byte      // Content of a regular file.
	Link string      // Target of a symlink.
	UID  uint32
	GID  uint32
	Time time.Time
	// Size replaces the reported size, as if the file changed after it was looked at.
	Size *int64
}

// Kinds of changes, as OnChange and Changes name them.
const (
	Create      = "create"
	Write       = "write"
	Chmod       = "chmod"
	Chown       = "chown"
	Mkdir       = "mkdir"
	Rmdir       = "rmdir"
	Remove      = "remove"
	Rename      = "rename"
	PosixRename = "posix-rename"
	Link        = "link"
)

// Unsupported is the error of a server that does not know a request. Denied and Failure are what it
// reports for anything it is not allowed to or cannot do.
var (
	Unsupported error = sftp.ErrSSHFxOpUnsupported
	Denied      error = sftp.ErrSSHFxPermissionDenied
	Failure     error = sftp.ErrSSHFxFailure
)

// FS is a POSIX file system in memory that resolves symlinks like OpenSSH, on any platform. pkg/sftp has
// one as well, but its Realpath keeps symlinks.
type FS struct {
	mu    sync.Mutex
	nodes map[string]*Node
	// opens lists all files that were opened for reading.
	opens []string
	// changes describes all successful changes by clients.
	changes []string

	// StrictRealpath makes Realpath fail for a missing last component, which OpenSSH allows.
	StrictRealpath bool
	// OnRead runs before each read from a file. An error is reported to the client.
	OnRead func(name string, offset int64) error
	// OnRealpath runs before each Realpath.
	OnRealpath func(name string) error
	// OnChange runs before each change that a client requests. An error is reported to the client, and
	// nothing is changed. For an operation with two names, name is the new one.
	OnChange func(kind, name string) error
}

// NewFS returns a file system with an empty root directory.
func NewFS() *FS { return &FS{nodes: map[string]*Node{"/": {Mode: os.ModeDir | 0o755}}} }

// Add creates an entry with an absolute path, along with missing parent directories.
func (f *FS) Add(name string, node Node) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if node.Time.IsZero() {
		node.Time = time.Unix(1_700_000_000, 0)
	}
	f.nodes[name] = &node
	for dir := path.Dir(name); f.nodes[dir] == nil; dir = path.Dir(dir) {
		f.nodes[dir] = &Node{Mode: os.ModeDir | 0o755, Time: node.Time}
	}
}

// File adds a regular file.
func (f *FS) File(name, content string) {
	f.Add(name, Node{Mode: 0o644, Data: []byte(content), UID: 1000, GID: 1000})
}

// Dir adds a directory.
func (f *FS) Dir(name string) { f.Add(name, Node{Mode: os.ModeDir | 0o755, UID: 1000, GID: 1000}) }

// Symlink adds a symlink.
func (f *FS) Symlink(name, target string) {
	f.Add(name, Node{Mode: os.ModeSymlink | 0o777, Link: target, UID: 1000, GID: 1000})
}

// Get returns a copy of the entry with an absolute path, or nil. It does not follow symlinks.
func (f *FS) Get(name string) *Node {
	f.mu.Lock()
	defer f.mu.Unlock()
	node := f.nodes[name]
	if node == nil {
		return nil
	}
	return node.clone()
}

func (n *Node) clone() *Node {
	out := *n
	out.Data = slices.Clone(n.Data)
	return &out
}

// Names returns the paths of all entries below a directory in alphabetical order.
func (f *FS) Names(dir string) (names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range f.nodes {
		if strings.HasPrefix(name, dir+"/") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

// Changes returns the successful changes by clients so far, such as "chmod /a/b 0644".
func (f *FS) Changes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.changes)
}

// Opened returns the files opened so far.
func (f *FS) Opened() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.opens)
}

var errLoop = errors.New("too many levels of symbolic links")

// resolve follows all symlinks, except one in the last component unless follow is set. A missing last
// component is not an error here: the node is nil then.
func (f *FS) resolve(name string, follow bool) (string, *Node, error) {
	current, rest := "/", strings.Split(name, "/")
	for links := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			current = path.Dir(current)
			continue
		}
		next := path.Join(current, part)
		node := f.nodes[next]
		last := strings.Trim(strings.Join(rest, "/"), "/.") == ""
		switch {
		case node == nil && last:
			return next, nil, nil
		case node == nil:
			return "", nil, os.ErrNotExist
		case node.Mode&os.ModeSymlink != 0 && (follow || !last):
			if links++; links > 40 {
				return "", nil, errLoop
			}
			if strings.HasPrefix(node.Link, "/") {
				current = "/"
			}
			rest = append(strings.Split(node.Link, "/"), rest...)
			continue
		case node.Mode&os.ModeDir == 0 && !last:
			return "", nil, os.ErrNotExist // What OpenSSH makes of ENOTDIR.
		}
		current = next
	}
	return current, f.nodes[current], nil
}

func (f *FS) lookup(name string, follow bool) (string, *Node, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	resolved, node, err := f.resolve(name, follow)
	if err == nil && node == nil {
		err = os.ErrNotExist
	}
	if err != nil {
		return resolved, nil, err
	}
	return resolved, node.clone(), nil // Requests run concurrently, and the entry may change.
}

// Handlers returns the SFTP request handlers for this file system.
func (f *FS) Handlers() sftp.Handlers {
	return sftp.Handlers{FileGet: f, FilePut: f, FileCmd: f, FileList: f}
}

// Fileread implements sftp.FileReader.
func (f *FS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	name, node, err := f.lookup(r.Filepath, true)
	if err != nil {
		return nil, err
	}
	if node.Mode.Perm()&0o444 == 0 {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens = append(f.opens, name)
	return &reader{f, name, strings.NewReader(string(node.Data))}, nil
}

type reader struct {
	fs   *FS
	name string
	data *strings.Reader
}

func (r *reader) ReadAt(p []byte, off int64) (int, error) {
	if hook := r.fs.OnRead; hook != nil {
		if err := hook(r.name, off); err != nil {
			return 0, err
		}
	}
	return r.data.ReadAt(p, off)
}

// Filelist implements sftp.FileLister.
func (f *FS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	name, node, err := f.lookup(r.Filepath, true)
	if err != nil {
		return nil, err
	}
	if r.Method != "List" {
		return entries{{path.Base(name), node}}, nil
	}
	if !node.Mode.IsDir() {
		return nil, errors.New("opendir failed") // A generic failure, as SFTP v3 has nothing better.
	}
	if node.Mode.Perm()&0o444 == 0 {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := entries{{".", node}, {"..", node}}
	for child, node := range f.nodes {
		if child != "/" && path.Dir(child) == name {
			out = append(out, info{path.Base(child), node.clone()})
		}
	}
	return out, nil // In random order, like a real server.
}

// Lstat implements sftp.LstatFileLister.
func (f *FS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	name, node, err := f.lookup(r.Filepath, false)
	if err != nil {
		return nil, err
	}
	return entries{{path.Base(name), node}}, nil
}

// RealPath implements sftp.RealPathFileLister.
func (f *FS) RealPath(name string) (string, error) {
	if hook := f.OnRealpath; hook != nil {
		if err := hook(name); err != nil {
			return "", err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	resolved, node, err := f.resolve(name, true)
	if err == nil && node == nil && f.StrictRealpath {
		err = os.ErrNotExist
	}
	return resolved, err
}

// Readlink implements sftp.ReadlinkFileLister.
func (f *FS) Readlink(name string) (string, error) {
	_, node, err := f.lookup(name, false)
	if err != nil {
		return "", err
	}
	if node.Mode&os.ModeSymlink == 0 {
		return "", errors.New("not a symlink")
	}
	return node.Link, nil
}

type entries []info

func (e entries) ListAt(out []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(e)) {
		return 0, io.EOF
	}
	n := 0
	for _, entry := range e[offset:] {
		if n == len(out) {
			return n, nil
		}
		out[n] = entry
		n++
	}
	return n, io.EOF
}

type info struct {
	name string
	node *Node
}

func (i info) Name() string       { return i.name }
func (i info) Mode() os.FileMode  { return i.node.Mode }
func (i info) ModTime() time.Time { return i.node.Time }
func (i info) IsDir() bool        { return i.node.Mode.IsDir() }
func (i info) Sys() any           { return nil }

func (i info) Size() int64 {
	switch {
	case i.node.Size != nil:
		return *i.node.Size
	case i.node.Mode&os.ModeSymlink != 0:
		return int64(len(i.node.Link))
	}
	return int64(len(i.node.Data))
}

// Uid implements sftp.FileInfoUidGid together with Gid.
func (i info) Uid() uint32 { return i.node.UID }

// Gid is the group of the entry.
func (i info) Gid() uint32 { return i.node.GID }
