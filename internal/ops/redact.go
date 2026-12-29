package ops

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

const (
	redactedValue = "[REDACTED]"
	redactedKey   = "[REDACTED PRIVATE KEY]"

	keyBegin = "-----BEGIN "
	keyLabel = "PRIVATE KEY"
	keyDash  = "-----"
	// keyLabelPrefix is the longest algorithm name accepted before keyLabel, as in "OPENSSH PRIVATE KEY".
	keyLabelPrefix = 64
	// keyLookahead characters are held back; the longest BEGIN banner has 97 and the longest END banner 95.
	keyLookahead = 100
	// credentialContext characters of a line are remembered; with runs of blanks reduced to one, the
	// longest credential prefix and the character before it need 25.
	credentialContext = 32
)

type escapeState uint8

const (
	escNone escapeState = iota
	escStart
	escIntermediate
	escCSI
	escOSC
	escOSCEnd // ESC inside an OSC sequence, which a backslash terminates.
)

// redactor replaces private keys and credential values in a text stream. The result does not depend on
// how the stream is split into chunks. Stages: strip escape sequences, so they cannot break up a keyword;
// drop private key blocks; hide the rest of a line after a credential prefix.
//
// Use newRedactor to create one.
type redactor struct {
	emit   func(string)
	escape escapeState

	pending string // End of the visible text, held back because it may start a key banner.
	keyEnd  string // Banner that ends the current private key block; empty outside of one.

	// context is the compacted end of the current line, led by the line break before it as the boundary in
	// front of the first word. Once that is trimmed off, the first character is only a boundary for the next.
	context     []rune
	needValue   bool // A credential prefix was seen, but only blanks since.
	hidingValue bool // The rest of the line is dropped.
}

func newRedactor(emit func(string)) redactor {
	return redactor{emit: emit, context: []rune{'\n'}}
}

func (r *redactor) append(chunk string, final bool) {
	data := r.pending + r.stripEscapes(chunk)
	for data != "" {
		if r.keyEnd != "" {
			end := strings.Index(data, r.keyEnd)
			if end < 0 {
				break
			}
			data = data[end+len(r.keyEnd):]
			r.keyEnd = ""
			continue
		}
		start, end, label := findKeyBegin(data)
		if label == "" {
			break
		}
		r.filterCredentials(data[:start] + redactedKey)
		data = data[end:]
		r.keyEnd = "-----END " + label + keyDash
	}
	keep := len(data)
	if !final {
		keep = lastRunesIndex(data, keyLookahead)
	}
	if r.keyEnd == "" {
		r.filterCredentials(data[:keep])
	}
	r.pending = data[keep:]
}

// stripEscapes removes ANSI escape sequences, bells, and backspaces. A line break always ends a sequence,
// so an unterminated one hides at most its own line.
func (r *redactor) stripEscapes(chunk string) string {
	if r.escape == escNone && !strings.ContainsAny(chunk, "\x1b\a\b\u009b\u009d") {
		return chunk
	}
	var out strings.Builder
	out.Grow(len(chunk))
	for _, c := range chunk {
		if r.visible(c) {
			out.WriteRune(c)
		}
	}
	return out.String()
}

// visible advances the escape sequence state and reports whether c is ordinary text.
func (r *redactor) visible(c rune) bool {
	printable := c >= ' ' && c <= '~'
	switch {
	case c == '\r' || c == '\n':
		r.escape = escNone
		return true
	case r.escape == escOSC || r.escape == escOSCEnd:
		switch {
		case c == '\a' || c == '\u009c' || r.escape == escOSCEnd && c == '\\':
			r.escape = escNone
		case c == '\x1b':
			r.escape = escOSCEnd
		default:
			r.escape = escOSC
		}
		return false
	case c == '\x1b':
		r.escape = escStart
		return false
	case c == '\u009b' || r.escape == escStart && c == '[':
		r.escape = escCSI
		return false
	case c == '\u009d' || r.escape == escStart && c == ']':
		r.escape = escOSC
		return false
	case (r.escape == escStart || r.escape == escIntermediate) && printable:
		r.escape = escNone
		if c <= '/' {
			r.escape = escIntermediate
		}
		return false
	case r.escape == escCSI && printable:
		if c >= '@' {
			r.escape = escNone
		}
		return false
	}
	r.escape = escNone
	return c != '\a' && c != '\b'
}

// findKeyBegin locates the first complete private key banner,
// -----BEGIN ([A-Z0-9 -]{0,64}PRIVATE KEY(?: BLOCK)?)-----, and returns its label, or "" if there is none.
//
// A label can itself contain dashes, so a banner has several possible ends. Taking the first one is what
// makes the result independent of the chunk size: a greedy regexp takes the last end that happens to be
// in the same chunk, and then waits for an END banner that never comes.
func findKeyBegin(data string) (start, end int, label string) {
	for from := 0; ; {
		i := strings.Index(data[from:], keyLabel)
		if i < 0 {
			return 0, 0, ""
		}
		name := from + i // Start of "PRIVATE KEY".
		from = name + len(keyLabel)
		labelEnd := from
		if strings.HasPrefix(data[labelEnd:], " BLOCK") {
			labelEnd += len(" BLOCK")
		}
		if !strings.HasPrefix(data[labelEnd:], keyDash) {
			continue
		}
		first := name
		for first > 0 && name-first < keyLabelPrefix+len(keyBegin) && isKeyLabelByte(data[first-1]) {
			first--
		}
		if i := strings.Index(data[first:name], keyBegin); i >= 0 {
			start = first + i
			return start, labelEnd + len(keyDash), data[start+len(keyBegin) : labelEnd]
		}
	}
}

func isKeyLabelByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == ' ' || c == '-'
}

// filterCredentials passes text on without the values that follow a credential prefix on the same line. A
// prefix without a value, such as a password prompt, stays visible.
func (r *redactor) filterCredentials(text string) {
	var out strings.Builder
	out.Grow(len(text))
	for text != "" {
		end := strings.IndexAny(text, "\r\n")
		if end == 0 {
			out.WriteByte(text[0])
			text = text[1:]
			r.context = append(r.context[:0], '\n')
			r.needValue, r.hidingValue = false, false
			continue
		}
		if end < 0 {
			end = len(text)
		}
		segment := text[:end]
		text = text[end:]
		if r.hidingValue {
			continue
		}
		if !r.needValue {
			context := string(r.context)
			prefixEnd := findCredentialPrefix(context + segment)
			if prefixEnd < 0 {
				out.WriteString(segment)
				r.remember(segment)
				continue
			}
			prefixEnd -= len(context)
			out.WriteString(segment[:prefixEnd])
			segment = segment[prefixEnd:]
			r.needValue = true
		}
		value := strings.TrimLeftFunc(segment, pytext.IsSpace)
		out.WriteString(segment[:len(segment)-len(value)])
		if value != "" {
			out.WriteString(redactedValue)
			r.hidingValue = true
		}
	}
	r.emit(out.String())
}

// remember appends segment to the context, reducing runs of blanks to a single space.
func (r *redactor) remember(segment string) {
	for _, c := range segment {
		if isBlank(c) {
			if n := len(r.context); n > 0 && r.context[n-1] == ' ' {
				continue
			}
			c = ' '
		}
		r.context = append(r.context, c)
		if len(r.context) >= 4*credentialContext { // Trim rarely instead of for every character.
			r.context = slices.Delete(r.context, 0, len(r.context)-credentialContext)
		}
	}
	r.context = slices.Delete(r.context, 0, max(0, len(r.context)-credentialContext))
}

func isBlank[T byte | rune](c T) bool { return c == ' ' || c == '\t' }

// Field names whose value is a secret when they are followed by an optional quote, blanks, and ':' or '='.
var credentialFields = []string{
	"aws_secret_access_key", "openai_api_key", "anthropic_api_key", "github_token", "api_token",
	"access_token", "password", "secret_key", "secret",
}

// findCredentialPrefix returns the end of the first credential prefix in data, or -1. It implements the
// case-insensitive ASCII pattern
//
//	(?<=[^a-z0-9])(?:bearer[ \t]|authorization['"]?[ \t]*:[ \t]*basic[ \t]|(?:FIELDS)['"]?[ \t]*[:=])
func findCredentialPrefix(data string) int {
	for i := 1; i < len(data); i++ {
		if isASCIIAlnum(data[i-1]) {
			continue
		}
		if end := matchCredentialPrefix(data[i:]); end >= 0 {
			return i + end
		}
	}
	return -1
}

func matchCredentialPrefix(s string) int {
	switch s[0] | 0x20 {
	case 'a', 'b', 'g', 'o', 'p', 's': // Initials of all prefixes.
	default:
		return -1
	}
	if n := skipWord(s, 0, "bearer"); n >= 0 {
		return skipBlank(s, n)
	}
	if n := skipWord(s, 0, "authorization"); n >= 0 {
		n = skipBlanks(s, skipQuote(s, n))
		if n == len(s) || s[n] != ':' {
			return -1
		}
		if n = skipWord(s, skipBlanks(s, n+1), "basic"); n < 0 {
			return -1
		}
		return skipBlank(s, n)
	}
	for _, field := range credentialFields {
		if n := skipWord(s, 0, field); n >= 0 {
			n = skipBlanks(s, skipQuote(s, n))
			if n < len(s) && (s[n] == ':' || s[n] == '=') {
				return n + 1
			}
		}
	}
	return -1
}

// skipWord returns the index after word at s[at:], ignoring ASCII case, or -1.
func skipWord(s string, at int, word string) int {
	if len(s)-at < len(word) {
		return -1
	}
	for i := range len(word) {
		c := s[at+i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != word[i] {
			return -1
		}
	}
	return at + len(word)
}

// skipBlank returns the index after the blank at s[at], or -1.
func skipBlank(s string, at int) int {
	if at < len(s) && isBlank(s[at]) {
		return at + 1
	}
	return -1
}

func skipBlanks(s string, at int) int {
	for at < len(s) && isBlank(s[at]) {
		at++
	}
	return at
}

func skipQuote(s string, at int) int {
	if at < len(s) && (s[at] == '\'' || s[at] == '"') {
		at++
	}
	return at
}

func isASCIIAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// lastRunesIndex returns the byte index where the last n characters of s start.
func lastRunesIndex(s string, n int) int {
	at := len(s)
	for ; n > 0 && at > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:at])
		at -= size
	}
	return at
}
