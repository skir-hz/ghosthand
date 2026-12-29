// Package ops implements the remote operations of ghosthand on top of the backend interfaces.
package ops

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// MaxOutputCaptureChars caps the output kept for paging, even when the display limit is larger.
	MaxOutputCaptureChars = 200_000
	// frameLimit is the longest line, in characters, that a later redraw can still replace.
	frameLimit = 65_536
)

// All limits, totals, and offsets in this package count Unicode code points, never bytes, and all text
// passed to a buffer must be valid UTF-8 (see UTF8Decoder).

// OutputBuffer collects a stream in bounded memory. Output beyond the limit is displayed as its first 40%
// and last 60%, cut at line breaks where possible, around a marker with the omitted character count.
type OutputBuffer struct {
	limit int
	total int
	head  []rune // First limit characters.
	tail  []rune // At least the last limit characters; trimmed lazily, so use lastRunes.
}

// NewOutputBuffer returns a buffer that displays at most limit characters.
func NewOutputBuffer(limit int) *OutputBuffer { return &OutputBuffer{limit: limit} }

// Append adds a chunk of the stream.
func (b *OutputBuffer) Append(chunk string) {
	if chunk == "" {
		return
	}
	runes := []rune(chunk)
	b.total += len(runes)
	b.head = append(b.head, runes[:min(len(runes), b.limit-len(b.head))]...)
	b.tail = append(b.tail, runes[max(0, len(runes)-b.limit):]...)
	// Trimming only once the excess equals the limit keeps appending linear for tiny chunks.
	if len(b.tail) >= 2*b.limit {
		b.tail = slices.Delete(b.tail, 0, len(b.tail)-b.limit)
	}
}

// Total is the number of characters appended so far.
func (b *OutputBuffer) Total() int { return b.total }

// Truncated reports whether Display omits part of the stream.
func (b *OutputBuffer) Truncated() bool { return b.total > b.limit }

// Head returns the first characters up to the limit, without a marker.
func (b *OutputBuffer) Head() string { return string(b.head) }

// lastRunes returns the kept end of the stream, at most limit characters.
func (b *OutputBuffer) lastRunes() []rune { return b.tail[max(0, len(b.tail)-b.limit):] }

// alignHead shrinks budget so that the head ends with a line break, if it contains one.
func (b *OutputBuffer) alignHead(budget int) int {
	if budget <= 0 {
		return 0
	}
	for i := min(budget, len(b.head)) - 1; i >= 0; i-- {
		if b.head[i] == '\n' {
			return i + 1
		}
	}
	return budget
}

// alignTail shrinks budget so that the tail starts right after a line break, if that leaves any text.
func (b *OutputBuffer) alignTail(budget int) int {
	if budget <= 0 {
		return 0
	}
	tail := b.lastRunes()
	start := max(0, len(tail)-budget)
	if start > 0 && tail[start-1] == '\n' {
		return budget
	}
	if i := slices.Index(tail[start:], '\n'); i >= 0 && start+i+1 < len(tail) {
		return len(tail) - (start + i + 1)
	}
	return budget
}

func omissionMarker(omitted int) string {
	return fmt.Sprintf("\n[... %d characters omitted ...]\n", omitted)
}

// split returns how many characters of the head and tail are displayed around marker.
func (b *OutputBuffer) split() (head int, marker string, tail int) {
	// The digits of the omitted count change the marker length, so iterate to a fixed point.
	kept := 0
	for omitted := b.total - b.limit; ; omitted = b.total - kept {
		kept = max(0, b.limit-len(omissionMarker(omitted)))
		if omitted == b.total-kept {
			break
		}
	}
	headBudget := kept * 2 / 5
	head, tail = b.alignHead(headBudget), b.alignTail(kept-headBudget)
	for {
		// Aligning omits more text, which can add a digit and make the marker too long again.
		marker = omissionMarker(b.total - head - tail)
		overflow := head + len(marker) + tail - b.limit
		switch {
		case overflow <= 0 || head == 0 && tail == 0:
			return head, marker, tail
		case tail >= overflow:
			tail = b.alignTail(tail - overflow)
		case head >= overflow:
			head = b.alignHead(head - overflow)
		default:
			head, tail = 0, 0
		}
	}
}

// OmittedRange returns the character offsets that Display leaves out; ok is false if it shows everything.
func (b *OutputBuffer) OmittedRange() (start, end int, ok bool) {
	if !b.Truncated() {
		return 0, 0, false
	}
	head, _, tail := b.split()
	return head, b.total - tail, true
}

// Display returns the stream, shortened to the limit if necessary.
func (b *OutputBuffer) Display() string {
	if !b.Truncated() {
		return string(b.head)
	}
	head, marker, tail := b.split()
	last := b.lastRunes()
	return string(b.head[:head]) + marker + string(last[len(last)-tail:])
}

// RedactedOutputBuffer is an OutputBuffer that hides credentials and private keys.
type RedactedOutputBuffer struct {
	OutputBuffer
	redact redactor
}

// NewRedactedOutputBuffer returns a redacting buffer that displays at most limit characters.
func NewRedactedOutputBuffer(limit int) *RedactedOutputBuffer {
	b := &RedactedOutputBuffer{OutputBuffer: OutputBuffer{limit: limit}}
	b.redact = newRedactor(b.OutputBuffer.Append)
	return b
}

// Append adds a chunk; final marks the end of the stream and releases text that was held back.
func (b *RedactedOutputBuffer) Append(chunk string, final bool) { b.redact.append(chunk, final) }

// TerminalOutputBuffer is a RedactedOutputBuffer that shows only the last state of lines redrawn with a
// carriage return, such as progress bars. Redaction comes first, so a discarded frame cannot hide the
// header of a private key.
type TerminalOutputBuffer struct {
	OutputBuffer
	redact redactor
	redraw redrawFilter
}

// NewTerminalOutputBuffer returns a terminal buffer that displays at most limit characters.
func NewTerminalOutputBuffer(limit int) *TerminalOutputBuffer {
	b := &TerminalOutputBuffer{}
	b.init(limit, b.OutputBuffer.Append)
	return b
}

func (b *TerminalOutputBuffer) init(limit int, emit func(string)) {
	b.limit = limit
	b.redact = newRedactor(b.redraw.append)
	b.redraw.emit = emit
}

// Append adds a chunk; final marks the end of the stream and releases text that was held back.
func (b *TerminalOutputBuffer) Append(chunk string, final bool) {
	b.redact.append(chunk, final)
	if final {
		b.redraw.flush()
	}
}

// PagedOutputBuffer is a TerminalOutputBuffer that also keeps the start of the filtered output, up to
// MaxOutputCaptureChars, so that omitted parts can be read later.
type PagedOutputBuffer struct {
	TerminalOutputBuffer
	capture  strings.Builder
	captured int
}

// NewPagedOutputBuffer returns a paged buffer that displays at most limit characters.
func NewPagedOutputBuffer(limit int) *PagedOutputBuffer {
	b := &PagedOutputBuffer{}
	b.init(limit, func(text string) {
		b.OutputBuffer.Append(text)
		text = firstRunes(text, MaxOutputCaptureChars-b.captured)
		b.captured += utf8.RuneCountInString(text)
		b.capture.WriteString(text)
	})
	return b
}

// Capture returns the captured output.
func (b *PagedOutputBuffer) Capture() string { return b.capture.String() }

// Captured is the number of characters in Capture.
func (b *PagedOutputBuffer) Captured() int { return b.captured }

// firstRunes returns the first n characters of s.
func firstRunes(s string, n int) string {
	if n >= len(s) {
		return s
	}
	for i := range s {
		if n <= 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// redrawFilter holds each line back until its line break and drops it if a lone '\r' starts a redraw.
type redrawFilter struct {
	emit      func(string)
	frame     strings.Builder // Pending line.
	frameLen  int             // Characters in frame.
	cr        bool            // The last character was '\r'; only the next one tells a redraw from "\r\n".
	streaming bool            // The line exceeded frameLimit and is passed through, so it cannot be dropped.
}

func (f *redrawFilter) resetFrame() {
	f.frame.Reset()
	f.frameLen = 0
}

func (f *redrawFilter) append(text string) {
	var out strings.Builder
	for text != "" {
		end := strings.IndexAny(text, "\r\n")
		switch end {
		case 0:
			if text[0] == '\r' {
				f.cr = true
			} else {
				out.WriteString(f.frame.String())
				if f.cr {
					out.WriteByte('\r')
				}
				out.WriteByte('\n')
				f.resetFrame()
				f.streaming, f.cr = false, false
			}
			text = text[1:]
			continue
		case -1:
			end = len(text)
		}
		part := text[:end]
		text = text[end:]
		if f.cr {
			if f.streaming {
				out.WriteByte('\n')
			}
			f.resetFrame()
			f.streaming, f.cr = false, false
		}
		size := utf8.RuneCountInString(part)
		// shortcut: an oversized line stays visible after a redraw; raise frameLimit if that ever matters.
		if !f.streaming && f.frameLen+size > frameLimit {
			out.WriteString(f.frame.String())
			f.resetFrame()
			f.streaming = true
		}
		if f.streaming {
			out.WriteString(part)
		} else {
			f.frame.WriteString(part)
			f.frameLen += size
		}
	}
	f.emit(out.String())
}

// flush releases the last line at the end of the stream; a '\r' without a following redraw is dropped.
func (f *redrawFilter) flush() {
	f.emit(f.frame.String())
	f.resetFrame()
}
