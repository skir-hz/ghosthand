package ssh

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"

	xssh "golang.org/x/crypto/ssh"

	"github.com/skir-hz/ghosthand/internal/backend"
)

// SFTP v3 packet types and attribute flags used by dirScanner.
const (
	fxpInit    = 1
	fxpVersion = 2
	fxpClose   = 4
	fxpOpendir = 11
	fxpReaddir = 12
	fxpStatus  = 101
	fxpHandle  = 102
	fxpName    = 104

	fxEOF              = 1
	fxNoSuchFile       = 2
	fxPermissionDenied = 3
	fxOpUnsupported    = 8

	attrSize        = 0x00000001
	attrUIDGID      = 0x00000002
	attrPermissions = 0x00000004
	attrTimes       = 0x00000008
	attrExtended    = 0x80000000

	maxPacketLength = 256 * 1024 // Same limit as OpenSSH and pkg/sftp.
)

var errMalformed = errors.New("malformed SFTP packet")

// dirScanner lists directories on its own SFTP channel. pkg/sftp can only read whole directories into
// memory and rewrites names with path.Base; listing must be able to stop early and see the raw names.
// It issues one request at a time.
type dirScanner struct {
	session *xssh.Session
	in      io.Writer
	out     *bufio.Reader
	id      uint32
}

func openScanner(conn *connection) (*dirScanner, error) {
	session, err := conn.client().NewSession()
	if err != nil {
		return nil, conn.channelError(err)
	}
	s := &dirScanner{session: session}
	err = func() error {
		in, err := session.StdinPipe()
		if err != nil {
			return err
		}
		out, err := session.StdoutPipe()
		if err != nil {
			return err
		}
		s.in, s.out = in, bufio.NewReader(out)
		if err := session.RequestSubsystem("sftp"); err != nil {
			return err
		}
		if err := s.send(fxpInit, binary.BigEndian.AppendUint32(nil, 3)); err != nil {
			return err
		}
		kind, _, err := s.receive()
		if err == nil && kind != fxpVersion {
			err = errMalformed
		}
		return err
	}()
	if err != nil {
		_ = session.Close()
		return nil, conn.channelError(err)
	}
	return s, nil
}

func (s *dirScanner) send(kind byte, body []byte) error {
	packet := binary.BigEndian.AppendUint32(nil, uint32(1+len(body)))
	_, err := s.in.Write(append(append(packet, kind), body...))
	return err
}

func (s *dirScanner) receive() (kind byte, body []byte, err error) {
	var length uint32
	if err := binary.Read(s.out, binary.BigEndian, &length); err != nil {
		return 0, nil, err
	}
	if length == 0 || length > maxPacketLength {
		return 0, nil, errMalformed
	}
	packet := make([]byte, length)
	if _, err := io.ReadFull(s.out, packet); err != nil {
		return 0, nil, err
	}
	return packet[0], packet[1:], nil
}

// post sends a request whose only argument is one string.
func (s *dirScanner) post(kind byte, argument []byte) error {
	s.id++
	body := binary.BigEndian.AppendUint32(nil, s.id)
	body = binary.BigEndian.AppendUint32(body, uint32(len(argument)))
	return s.send(kind, append(body, argument...))
}

// request is post plus waiting for the reply; late replies to posted requests are skipped.
func (s *dirScanner) request(kind byte, argument []byte) (byte, *packetReader, error) {
	if err := s.post(kind, argument); err != nil {
		return 0, nil, err
	}
	for {
		kind, body, err := s.receive()
		if err != nil {
			return 0, nil, err
		}
		reply := &packetReader{data: body}
		if id := reply.uint32(); id == s.id && reply.err == nil {
			return kind, reply, nil
		}
	}
}

// statusError is a failure the server reported; the channel stays usable after it.
type statusError struct{ error }

func readStatus(reply *packetReader) error {
	switch reply.uint32() {
	case fxEOF:
		return io.EOF
	case fxNoSuchFile:
		return statusError{backend.Wrap(backend.ErrNotFound, nil)}
	case fxPermissionDenied:
		return statusError{backend.Wrap(backend.ErrPermission, nil)}
	case fxOpUnsupported:
		return statusError{backend.Wrap(backend.ErrUnsupported, nil)}
	}
	return statusError{backend.Wrap(backend.ErrIO, nil)}
}

type listing struct {
	entries []backend.DirEntry
	skipped int
}

func (s *dirScanner) scan(ctx context.Context, path []byte, maxEntries int) (out listing, err error) {
	kind, reply, err := s.request(fxpOpendir, path)
	if err != nil {
		return out, err
	}
	if kind == fxpStatus {
		if err := readStatus(reply); err != io.EOF {
			return out, err
		}
		return out, errMalformed
	}
	handle := reply.bytes()
	if kind != fxpHandle || reply.err != nil {
		return out, errMalformed
	}
	for ctx.Err() == nil {
		kind, reply, err := s.request(fxpReaddir, handle)
		if err != nil {
			return out, err
		}
		if kind == fxpStatus {
			err = readStatus(reply)
			if err == io.EOF {
				err = nil
			}
			// If the close cannot be sent the channel is broken, which must not be reported as a mere
			// statusError: that would keep the scanner in use.
			if closeErr := s.post(fxpClose, handle); closeErr != nil {
				return out, closeErr
			}
			return out, err
		}
		if kind != fxpName {
			return out, errMalformed
		}
		full, err := out.add(reply, maxEntries)
		if err != nil {
			return out, err
		}
		if full {
			break
		}
	}
	// Not waiting for the reply saves a round trip; the next request skips it.
	return out, s.post(fxpClose, handle)
}

// add appends the entries of one reply and reports whether maxEntries+1 have been collected.
func (l *listing) add(reply *packetReader, maxEntries int) (full bool, err error) {
	for count := reply.uint32(); count > 0 && reply.err == nil; count-- {
		name := reply.bytes()
		reply.bytes() // Human-readable "ls -l" line.
		attrs := reply.attrs()
		if reply.err != nil || backend.IsDotEntry(name) {
			continue
		}
		if !backend.ValidEntryName(name) {
			l.skipped++
			continue
		}
		l.entries = append(l.entries, backend.DirEntry{RawName: append([]byte(nil), name...), Attrs: attrs})
		if maxEntries > 0 && len(l.entries) > maxEntries {
			return true, nil
		}
	}
	return false, reply.err
}

func (f *fileSystem) ScanDir(ctx context.Context, rawPath []byte, maxEntries int) ([]backend.DirEntry, int, error) {
	var scanner *dirScanner
	select {
	case scanner = <-f.scanner:
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	// The slot is only refilled with a scanner that is known to be idle and in sync.
	var idle *dirScanner
	defer func() {
		f.scanner <- idle
		if f.closed.Load() { // Close found the slot empty, or is about to look again.
			f.closeIdleScanner()
		}
	}()
	if f.closed.Load() {
		idle = scanner
		return nil, 0, backend.Wrap(backend.ErrConnectionLost, errors.New("SFTP session is closed"))
	}

	if scanner == nil {
		var err error
		scanner, err = await(ctx, func() (*dirScanner, error) { return openScanner(f.conn) },
			func(s *dirScanner) { _ = s.session.Close() })
		if err != nil {
			return nil, 0, err
		}
	}
	out, err := await(ctx, func() (listing, error) { return scanner.scan(ctx, rawPath, maxEntries) }, nil)
	var status statusError
	switch {
	case ctx.Err() != nil:
		_ = scanner.session.Close() // Also ends an abandoned scan.
		return nil, 0, ctx.Err()
	case err == nil:
		idle = scanner
		return out.entries, out.skipped, nil
	case errors.As(err, &status):
		idle = scanner
		return nil, 0, status.error
	case errors.Is(err, errMalformed):
		_ = scanner.session.Close()
		return nil, 0, backend.Wrap(backend.ErrIO, err)
	}
	_ = scanner.session.Close()
	return nil, 0, backend.Wrap(backend.ErrConnectionLost, err)
}

// packetReader decodes SFTP fields; after the first error every further read returns zero values.
type packetReader struct {
	data []byte
	err  error
}

func (r *packetReader) take(n int) []byte {
	if r.err != nil || n > len(r.data) {
		r.err = errMalformed
		return make([]byte, min(n, 8))
	}
	out := r.data[:n]
	r.data = r.data[n:]
	return out
}

func (r *packetReader) uint32() uint32 { return binary.BigEndian.Uint32(r.take(4)) }

func (r *packetReader) bytes() []byte {
	n := r.uint32()
	if uint64(n) > uint64(len(r.data)) {
		r.err = errMalformed
		return nil
	}
	return r.take(int(n))
}

func (r *packetReader) attrs() (attrs backend.FileAttrs) {
	flags := r.uint32()
	if flags&attrSize != 0 {
		attrs.Size, attrs.HasSize = int64(binary.BigEndian.Uint64(r.take(8))), true
	}
	if flags&attrUIDGID != 0 {
		attrs.UID, attrs.HasUID = r.uint32(), true
		attrs.GID, attrs.HasGID = r.uint32(), true
	}
	attrs.Type = backend.Unknown
	if flags&attrPermissions != 0 {
		mode := r.uint32()
		attrs.Type, attrs.Mode, attrs.HasMode = fileType(mode), mode&modePermsMask, true
	}
	if flags&attrTimes != 0 {
		r.uint32() // Access time.
		attrs.MTime, attrs.HasMTime = float64(r.uint32()), true
	}
	if flags&attrExtended != 0 {
		for count := r.uint32(); count > 0 && r.err == nil; count-- {
			r.bytes()
			r.bytes()
		}
	}
	return attrs
}

func fileType(mode uint32) backend.FileType {
	switch mode & modeTypeMask {
	case 0o100000:
		return backend.Regular
	case 0o040000:
		return backend.Directory
	case 0o120000:
		return backend.Symlink
	case 0o140000:
		return backend.Socket
	case 0o020000:
		return backend.CharDevice
	case 0o060000:
		return backend.BlockDevice
	case 0o010000:
		return backend.FIFO
	}
	return backend.Unknown
}
