package sshtest

import (
	"fmt"
	"io"
	"os"
	"path"
	"time"

	"github.com/pkg/sftp"
)

// change runs op while the file system is locked, unless OnChange has an error for it.
func (f *FS) change(kind, name string, op func() (detail string, err error)) error {
	if hook := f.OnChange; hook != nil {
		if err := hook(kind, name); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	detail, err := op()
	if err == nil {
		f.changes = append(f.changes, kind+" "+name+detail)
	}
	return err
}

// vacant returns the resolved form of a path where nothing exists yet. SFTP v3 has no error code for a
// path that is taken.
func (f *FS) vacant(name string) (string, error) {
	resolved, node, err := f.resolve(name, false)
	if err == nil && node != nil {
		err = Failure
	}
	return resolved, err
}

func (f *FS) existing(name string, follow bool) (string, *Node, error) {
	resolved, node, err := f.resolve(name, follow)
	if err == nil && node == nil {
		err = os.ErrNotExist
	}
	return resolved, node, err
}

// Filewrite implements sftp.FileWriter. Files can only be created, as nothing else is needed.
func (f *FS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if flags := r.Pflags(); !flags.Creat || !flags.Excl {
		return nil, Unsupported
	}
	node := &Node{Mode: 0o644, UID: 1000, GID: 1000, Time: time.Unix(1_700_000_000, 0)}
	err := f.change(Create, r.Filepath, func() (string, error) {
		name, err := f.vacant(r.Filepath)
		if err == nil {
			f.nodes[name] = node
		}
		return "", err
	})
	if err != nil {
		return nil, err
	}
	return &writer{f, r.Filepath, node}, nil
}

type writer struct {
	fs   *FS
	name string
	node *Node // Stays the same if the file is renamed or removed.
}

func (w *writer) WriteAt(p []byte, off int64) (int, error) {
	err := w.fs.change(Write, w.name, func() (string, error) {
		if missing := off + int64(len(p)) - int64(len(w.node.Data)); missing > 0 {
			w.node.Data = append(w.node.Data, make([]byte, missing)...)
		}
		copy(w.node.Data[off:], p)
		return fmt.Sprintf(" %d+%d", off, len(p)), nil
	})
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Filecmd implements sftp.FileCmder.
func (f *FS) Filecmd(r *sftp.Request) error {
	switch r.Method {
	case "Setstat":
		return f.setstat(r)
	case "Mkdir":
		return f.change(Mkdir, r.Filepath, func() (string, error) {
			name, err := f.vacant(r.Filepath)
			if err == nil {
				f.nodes[name] = &Node{Mode: os.ModeDir | 0o755, UID: 1000, GID: 1000}
			}
			return "", err
		})
	case "Remove":
		return f.change(Remove, r.Filepath, func() (string, error) {
			name, node, err := f.existing(r.Filepath, false)
			if err == nil && node.Mode.IsDir() {
				err = Failure
			}
			if err == nil {
				delete(f.nodes, name)
			}
			return "", err
		})
	case "Rmdir":
		return f.change(Rmdir, r.Filepath, func() (string, error) {
			name, node, err := f.existing(r.Filepath, false)
			if err != nil {
				return "", err
			}
			for child := range f.nodes {
				if path.Dir(child) == name && child != name || !node.Mode.IsDir() {
					return "", Failure // SFTP v3 has no code for a directory that is not empty.
				}
			}
			delete(f.nodes, name)
			return "", nil
		})
	case "Rename":
		return f.move(Rename, r, true, false)
	case "Link":
		return f.move(Link, r, false, false)
	}
	return Unsupported
}

// PosixRename implements sftp.PosixRenameFileCmder.
func (f *FS) PosixRename(r *sftp.Request) error { return f.move(PosixRename, r, true, true) }

// move gives a file a new name.
func (f *FS) move(kind string, r *sftp.Request, removeOld, replace bool) error {
	return f.change(kind, r.Target, func() (string, error) {
		source, node, err := f.existing(r.Filepath, false)
		if err != nil {
			return "", err
		}
		target, old, err := f.resolve(r.Target, false)
		if err != nil {
			return "", err
		}
		if node.Mode.IsDir() || old != nil && (!replace || old.Mode.IsDir()) {
			return "", Failure
		}
		f.nodes[target] = node
		if removeOld {
			delete(f.nodes, source)
		}
		return "", nil
	})
}

func (f *FS) setstat(r *sftp.Request) error {
	flags, attrs := r.AttrFlags(), r.Attributes()
	if flags.UidGid {
		return f.change(Chown, r.Filepath, func() (string, error) {
			_, node, err := f.existing(r.Filepath, true)
			if err == nil {
				node.UID, node.GID = attrs.UID, attrs.GID
				node.Mode &^= os.ModeSetuid | os.ModeSetgid // Like Linux.
			}
			return fmt.Sprintf(" %d:%d", attrs.UID, attrs.GID), err
		})
	}
	if flags.Permissions {
		return f.change(Chmod, r.Filepath, func() (string, error) {
			_, node, err := f.existing(r.Filepath, true)
			if err == nil {
				node.Mode = node.Mode.Type() | permissions(attrs.Mode)
			}
			return fmt.Sprintf(" %04o", attrs.Mode&0o7777), err
		})
	}
	return Unsupported
}

// permissions converts the permission bits of the protocol.
func permissions(bits uint32) os.FileMode {
	mode := os.FileMode(bits & 0o777)
	for bit, flag := range map[uint32]os.FileMode{0o4000: os.ModeSetuid, 0o2000: os.ModeSetgid, 0o1000: os.ModeSticky} {
		if bits&bit != 0 {
			mode |= flag
		}
	}
	return mode
}
