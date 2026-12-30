package ops

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/errs"
)

const utf8BOM = "\ufeff"

// firstLine returns the length of the first line of text including its line break, which is "\n", "\r", or
// "\r\n". terminated is false for a last line without one.
func firstLine(text string) (size int, terminated bool) {
	end := strings.IndexAny(text, "\r\n")
	if end < 0 {
		return len(text), false
	}
	if strings.HasPrefix(text[end:], "\r\n") {
		return end + 2, true
	}
	return end + 1, true
}

func countLines(text string) (count int) {
	for text != "" {
		size, _ := firstLine(text)
		text = text[size:]
		count++
	}
	return count
}

// eolStyle collects which line breaks occur.
type eolStyle struct{ lf, crlf, cr bool }

func (e *eolStyle) add(line string) {
	switch {
	case strings.HasSuffix(line, "\r\n"):
		e.crlf = true
	case strings.HasSuffix(line, "\n"):
		e.lf = true
	case strings.HasSuffix(line, "\r"):
		e.cr = true
	}
}

func (e *eolStyle) String() string {
	switch *e {
	case eolStyle{}:
		return "none"
	case eolStyle{lf: true}:
		return "lf"
	case eolStyle{crlf: true}:
		return "crlf"
	}
	return "mixed"
}

// lineScanner extracts a range of lines from a stream while it counts all lines and hashes all bytes.
type lineScanner struct {
	start, end int
	left       int // Characters that still fit into content.

	content   strings.Builder
	truncated bool
	lastShown int // 0 if there is no content.
	complete  int // Lines with a line break.
	partial   bool
	eol       eolStyle
}

// scanLines reads r to the end in chunks of chunkSize bytes. It only accepts UTF-8 text.
func scanLines(r io.Reader, start, end, limit, chunkSize int) (*fileContent, error) {
	s := &lineScanner{start: start, end: end, left: limit}
	digest := sha256.New()
	buffer := make([]byte, chunkSize)
	var size int64
	var pending []byte // A character or "\r\n" that may continue in the next chunk.
	first := true
	for eof := false; !eof; {
		n, err := r.Read(buffer)
		if err != nil && err != io.EOF {
			return nil, err
		}
		eof = err == io.EOF
		chunk := buffer[:n]
		if size += int64(n); size > maxFileBytes {
			return nil, errTooLarge(size)
		}
		if bytes.IndexByte(chunk, 0) >= 0 {
			return nil, errBinary()
		}
		digest.Write(chunk)
		pending = append(pending, chunk...)
		ready := len(pending)
		if !eof {
			ready = completeText(pending)
		}
		text := string(pending[:ready])
		if !utf8.ValidString(text) {
			return nil, errs.New(errs.NonUTF8File, "File is not valid UTF-8")
		}
		pending = append(pending[:0], pending[ready:]...)
		if first && text != "" {
			first = false
			text = strings.TrimPrefix(text, utf8BOM)
		}
		s.add(text)
	}
	sum := hex.EncodeToString(digest.Sum(nil))
	result := &fileContent{
		Text{Content: s.content.String(), ContentTruncated: s.truncated, EOL: s.eol.String(), SHA256: &sum},
		LineRange{StartLine: start, EndLine: optional(s.lastShown, s.lastShown > 0), TotalLines: s.complete},
	}
	if s.partial {
		result.TotalLines++
	}
	return result, nil
}

// completeText returns how much of data can be processed before more follows. The rest is an incomplete
// character, or a "\r" that may turn out to be part of "\r\n".
func completeText(data []byte) int {
	if len(data) > 0 && data[len(data)-1] == '\r' {
		return len(data) - 1
	}
	for i := len(data) - 1; i >= max(0, len(data)-utf8.UTFMax); i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				return i
			}
			break
		}
	}
	return len(data)
}

// add processes text that does not end between "\r" and "\n".
func (s *lineScanner) add(text string) {
	for text != "" {
		size, terminated := firstLine(text)
		line := text[:size]
		text = text[size:]
		if current := s.complete + 1; s.start <= current && current <= s.end && !s.truncated {
			s.show(line, current)
		}
		s.eol.add(line)
		s.partial = !terminated
		if terminated {
			s.complete++
		}
	}
}

// show appends a line, or the start of it if the limit is reached.
func (s *lineScanner) show(line string, number int) {
	piece := firstRunes(line, s.left)
	s.truncated = len(piece) < len(line)
	if s.truncated && strings.HasPrefix(line[len(piece):], "\n") {
		piece = strings.TrimSuffix(piece, "\r") // Half a line break would look like a complete line.
	}
	if piece != "" {
		s.content.WriteString(piece)
		s.left -= utf8.RuneCountInString(piece)
		s.lastShown = number
	}
}

// alignBatchSlice cuts content to at most budget characters after a complete line. If not even the first
// line fits, it returns the start of that line if allowed, and nothing otherwise.
func alignBatchSlice(content string, budget int, allowPartialFirstLine bool) string {
	raw := firstRunes(content, budget)
	kept, last := 0, 0 // Ends of the last and the second to last line.
	for kept < len(raw) {
		size, _ := firstLine(raw[kept:])
		last, kept = kept, kept+size
	}
	cutsLineBreak := strings.HasSuffix(raw, "\r") && strings.HasPrefix(content[len(raw):], "\n")
	switch {
	case !cutsLineBreak && (strings.HasSuffix(raw, "\n") || strings.HasSuffix(raw, "\r")):
		return raw
	case last > 0:
		return raw[:last]
	case !allowPartialFirstLine:
		return ""
	case cutsLineBreak && len(raw) > 1:
		return raw[:len(raw)-1]
	}
	return raw
}
