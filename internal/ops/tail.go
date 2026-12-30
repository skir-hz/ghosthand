package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	maxTailLines = 100_000
	maxTailBytes = 4 * 1024 * 1024
	// maxTailScan bounds how far back tail_lines looks for line breaks.
	maxTailScan = 4 * 1024 * 1024
)

// errShortTail means that the file became shorter after its size was determined, as in a log rotation.
var errShortTail = errors.New("remote file changed size during tail read")

// readTail reads the end of a file. If the file shrinks meanwhile, it starts over once.
func readTail(ctx context.Context, fs backend.FileSystem, resolved string, req ReadRequest, limit int) (*tailContent, error) {
	for attempt := 0; ; attempt++ {
		attrs, err := statRegular(ctx, fs, resolved)
		if err != nil {
			return nil, err
		}
		if !attrs.HasSize {
			return nil, errs.New(errs.IOError, "Unable to determine remote file size")
		}
		tail := &tailReader{size: attrs.Size, chunkSize: fileChunkSize}
		out, err := withFile(ctx, fs, resolved, func(file backend.File) (*tailContent, error) {
			tail.file = file
			return tail.read(req.TailLines, req.TailBytes, limit)
		})
		if !errors.Is(err, errShortTail) {
			return out, err
		}
		if attempt > 0 {
			return nil, errs.New(errs.IOError, "Remote file changed size during tail read")
		}
	}
}

// tailReader reads the end of a file of known size.
type tailReader struct {
	file      io.ReaderAt
	size      int64
	chunkSize int64
}

// read returns the last lines or, if that is nil, the last bytes. It keeps the newest limit characters.
func (t *tailReader) read(lines, size *int, limit int) (*tailContent, error) {
	out := &tailContent{Text{EOL: "none"}, TailRange{Mode: "tail", FileSize: t.size, TailLines: lines, TailBytes: size}}
	if t.size == 0 {
		return out, nil
	}
	var raw []byte
	var err error
	if lines != nil {
		raw, out.ByteOffset, out.ContentTruncated, err = t.lastLines(*lines)
	} else {
		raw, out.ByteOffset, err = t.lastBytes(int64(*size))
	}
	if err != nil {
		return nil, err
	}
	content := decodeLossy(raw)
	hidden := 0 // Characters at the start of raw that are not in content.
	if out.ByteOffset == 0 && strings.HasPrefix(content, utf8BOM) {
		content, hidden = content[len(utf8BOM):], 1
	}
	if excess := utf8.RuneCountInString(content) - limit; excess > 0 {
		out.ContentTruncated = true
		kept := alignTailSlice(content, len(firstRunes(content, excess)))
		hidden += utf8.RuneCountInString(content[:len(content)-len(kept)])
		out.ByteOffset += int64(lossyByteOffset(raw, hidden))
		content = kept
	}
	out.Content = content
	out.BytesRead = t.size - out.ByteOffset
	var eol eolStyle
	for rest := content; rest != ""; out.LinesReturned++ {
		length, _ := firstLine(rest)
		eol.add(rest[:length])
		rest = rest[length:]
	}
	out.EOL = eol.String()
	return out, nil
}

// readRange returns exactly the bytes from start to end.
func (t *tailReader) readRange(start, end int64) ([]byte, error) {
	data := make([]byte, 0, end-start)
	for start < end {
		n, err := t.file.ReadAt(data[len(data):len(data)+int(min(t.chunkSize, end-start))], start)
		data = data[:len(data)+n]
		if bytes.IndexByte(data[len(data)-n:], 0) >= 0 {
			return nil, errBinary()
		}
		start += int64(n)
		if err == io.EOF && start < end {
			return nil, errShortTail
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
	}
	return data, nil
}

func (t *tailReader) lastBytes(size int64) (raw []byte, offset int64, err error) {
	offset = max(0, t.size-size)
	raw, err = t.readRange(offset, t.size)
	if offset > 0 {
		skip := continuationBytes(raw)
		raw, offset = raw[skip:], offset+int64(skip)
	}
	return raw, offset, err
}

// lastLines reads backwards until it has found enough line breaks. capped tells that it gave up at the
// scan limit, so the lines are not complete.
func (t *tailReader) lastLines(needed int) (raw []byte, offset int64, capped bool, err error) {
	floor := max(0, t.size-maxTailScan)
	var chunks [][]byte // From the end of the file to the start.
	var next byte       // The byte after the current chunk.
	for end := t.size; end > floor; {
		start := max(floor, end-t.chunkSize)
		chunk, err := t.readRange(start, end)
		if err != nil {
			return nil, 0, false, err
		}
		// A line break at the end of the file ends the last line and does not start another one. If it is
		// "\r\n", dropping the "\n" is enough, because the "\r" before it does not count on its own.
		search := len(chunk)
		if last := chunk[search-1]; end == t.size && (last == '\n' || last == '\r') {
			search--
		}
		for ; needed > 0; needed-- {
			at := lastLineBreak(chunk, search, next)
			if at < 0 {
				break
			}
			search = at
		}
		if needed == 0 {
			chunks = append(chunks, chunk[search+1:])
			offset = start + int64(search) + 1
			slices.Reverse(chunks)
			return bytes.Join(chunks, nil), offset, false, nil
		}
		chunks = append(chunks, chunk)
		next = chunk[0]
		end = start
	}
	slices.Reverse(chunks)
	raw = bytes.Join(chunks, nil)
	if floor > 0 {
		skip := continuationBytes(raw)
		return raw[skip:], floor + int64(skip), true, nil
	}
	return raw, 0, false, nil
}

// lastLineBreak returns the position of the last "\n" or lone "\r" in chunk[:end], or -1. next is the byte
// that follows the chunk in the file.
func lastLineBreak(chunk []byte, end int, next byte) int {
	for end > 0 {
		at := bytes.LastIndexAny(chunk[:end], "\r\n")
		if at < 0 || chunk[at] == '\n' {
			return at
		}
		if at+1 < len(chunk) {
			next = chunk[at+1]
		}
		if next != '\n' {
			return at
		}
		end = at // The "\r" belongs to a "\r\n" that was counted before.
	}
	return -1
}

// continuationBytes returns how many bytes at the start of data belong to a character that began earlier.
func continuationBytes(data []byte) int {
	n := 0
	for n < min(utf8.UTFMax-1, len(data)) && !utf8.RuneStart(data[n]) {
		n++
	}
	return n
}

// alignTailSlice returns text from position cut on, or from the next line if cut is within a line and
// another line follows.
func alignTailSlice(text string, cut int) string {
	kept := text[cut:]
	if previous := text[cut-1]; previous == '\n' || previous == '\r' && kept[0] != '\n' {
		return kept
	}
	if size, terminated := firstLine(kept); terminated && size < len(kept) {
		return kept[size:]
	}
	return kept
}

// lossyByteOffset returns the length in bytes of the first count characters of decodeLossy(raw).
func lossyByteOffset(raw []byte, count int) int {
	at := 0
	for ; count > 0 && at < len(raw); count-- {
		r, size := utf8.DecodeRune(raw[at:])
		if r == utf8.RuneError && size == 1 {
			size, _ = malformedPrefix(raw[at:])
		}
		at += size
	}
	return at
}
