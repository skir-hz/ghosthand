package config

import (
	"errors"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

// DotenvEntry is one parsed binding; Value is nil for a key written without "=".
type DotenvEntry struct {
	Key   string
	Value *string
}

// EnvUpdate is one ordered KEY=VALUE change applied by RenderEnvTemplate.
type EnvUpdate struct{ Key, Value string }

var errNotUTF8 = errors.New("file is not valid UTF-8")

// ParseDotenvFile parses a UTF-8 dotenv file. Like Python text mode, CRLF and CR line endings are
// normalized to LF first, so multi-line quoted values never contain "\r".
func ParseDotenvFile(path string) ([]DotenvEntry, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(data) {
		return nil, errNotUTF8
	}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	return ParseDotenv(strings.ReplaceAll(text, "\r", "\n")), nil
}

// ParseDotenv matches python-dotenv with interpolate=False: malformed lines are skipped, and a
// repeated key keeps its first position but takes the last value.
func ParseDotenv(text string) []DotenvEntry {
	p := dotenvParser{s: strings.TrimPrefix(text, "\ufeff")}
	var entries []DotenvEntry
	index := map[string]int{}
	for p.pos < len(p.s) {
		key, value, ok := p.binding()
		if !ok {
			p.restOfLine()
			continue
		}
		if key == "" {
			continue
		}
		if i, seen := index[key]; seen {
			entries[i].Value = value
			continue
		}
		index[key] = len(entries)
		entries = append(entries, DotenvEntry{key, value})
	}
	return entries
}

type dotenvParser struct {
	s   string
	pos int
}

func isInlineSpace(r rune) bool { return r != '\r' && r != '\n' && pytext.IsSpace(r) }

func isLineBreak(r rune) bool { return r == '\r' || r == '\n' }

// takeWhile consumes and returns the longest prefix whose runes satisfy keep.
func (p *dotenvParser) takeWhile(keep func(rune) bool) string {
	rest := p.s[p.pos:]
	end := strings.IndexFunc(rest, func(r rune) bool { return !keep(r) })
	if end < 0 {
		end = len(rest)
	}
	p.pos += end
	return rest[:end]
}

func (p *dotenvParser) at(c byte) bool { return p.pos < len(p.s) && p.s[p.pos] == c }

func (p *dotenvParser) restOfLine() {
	p.takeWhile(func(r rune) bool { return !isLineBreak(r) })
	if p.pos < len(p.s) {
		p.pos++
	}
}

// binding parses one statement. An empty key means a blank or comment line; ok=false means the
// rest of the current line must be discarded.
func (p *dotenvParser) binding() (key string, value *string, ok bool) {
	p.takeWhile(pytext.IsSpace)
	if p.pos == len(p.s) {
		return "", nil, true
	}
	if rest, found := strings.CutPrefix(p.s[p.pos:], "export"); found {
		if trimmed := strings.TrimLeftFunc(rest, isInlineSpace); len(trimmed) < len(rest) {
			p.pos = len(p.s) - len(trimmed)
		}
	}
	switch {
	case p.at('#'):
	case p.at('\''):
		end := strings.IndexByte(p.s[p.pos+1:], '\'')
		// A line break means the quote was never closed; do not swallow the following lines.
		if end <= 0 || strings.ContainsAny(p.s[p.pos+1:p.pos+1+end], "\r\n") {
			return "", nil, false
		}
		key = p.s[p.pos+1 : p.pos+1+end]
		p.pos += end + 2
	default:
		key = p.takeWhile(func(r rune) bool { return r != '=' && r != '#' && !pytext.IsSpace(r) })
		if key == "" {
			return "", nil, false
		}
	}
	p.takeWhile(isInlineSpace)
	if p.at('=') {
		p.pos++
		gap := p.takeWhile(isInlineSpace)
		var text string
		// "KEY= # note" is empty plus a comment, while "KEY=#text" keeps the literal '#'.
		if gap == "" || !p.at('#') {
			if text, ok = p.value(); !ok {
				return "", nil, false
			}
		}
		value = &text
	}
	mark := p.pos
	p.takeWhile(isInlineSpace)
	if p.at('#') {
		p.takeWhile(func(r rune) bool { return !isLineBreak(r) })
	} else {
		p.pos = mark
	}
	p.takeWhile(isInlineSpace)
	switch {
	case p.pos == len(p.s):
	case strings.HasPrefix(p.s[p.pos:], "\r\n"):
		p.pos += 2
	case p.at('\n'), p.at('\r'):
		p.pos++
	default:
		return "", nil, false
	}
	return key, value, true
}

func (p *dotenvParser) value() (string, bool) {
	switch {
	case p.at('\''):
		raw, ok := p.quoted('\'')
		return unescape(raw, `\'`), ok
	case p.at('"'):
		raw, ok := p.quoted('"')
		return unescape(raw, `\'"abfnrtv`), ok
	}
	return stripInlineComment(p.takeWhile(func(r rune) bool { return !isLineBreak(r) })), true
}

// quoted consumes a quoted literal in which a backslash always escapes the next character. The
// position is left untouched when the closing quote is missing.
func (p *dotenvParser) quoted(quote byte) (string, bool) {
	for i := p.pos + 1; i < len(p.s); i++ {
		switch p.s[i] {
		case '\\':
			i++
		case quote:
			raw := p.s[p.pos+1 : i]
			p.pos = i + 1
			return raw, true
		}
	}
	return "", false
}

var escapeValues = map[byte]byte{
	'\\': '\\', '\'': '\'', '"': '"', 'a': '\a', 'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v',
}

// unescape decodes only backslash sequences whose second byte is in allowed; others stay literal.
func unescape(raw, allowed string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '\\' && i+1 < len(raw) && strings.IndexByte(allowed, raw[i+1]) >= 0 {
			i++
			b.WriteByte(escapeValues[raw[i]])
			continue
		}
		b.WriteByte(raw[i])
	}
	return b.String()
}

// stripInlineComment drops everything from the first whitespace-preceded '#', then trailing spaces.
func stripInlineComment(raw string) string {
	for i := 0; i < len(raw); i++ {
		if raw[i] != '#' {
			continue
		}
		head := raw[:i]
		if trimmed := strings.TrimRightFunc(head, pytext.IsSpace); len(trimmed) < len(head) {
			return trimmed
		}
	}
	return strings.TrimRightFunc(raw, pytext.IsSpace)
}

// FormatDotenvValue quotes value only when a bare dotenv literal could not round-trip it.
func FormatDotenvValue(value string) string {
	if strings.ContainsFunc(value, func(r rune) bool {
		return pytext.IsSpace(r) || strings.ContainsRune(`#'"\`, r)
	}) {
		return pytext.JSONString(value)
	}
	return value
}

// RenderEnvTemplate applies updates to the first (possibly commented) line of each key, comments out
// the active lines listed in commentOut, and appends updates whose key is absent from the template.
func RenderEnvTemplate(template string, updates []EnvUpdate, commentOut []string) string {
	values := make(map[string]string, len(updates))
	for _, update := range updates {
		values[update.Key] = update.Value
	}
	disabled := make(map[string]bool, len(commentOut))
	for _, key := range commentOut {
		disabled[key] = true
	}
	applied := map[string]bool{}
	var b strings.Builder
	writeUpdate := func(key string) {
		b.WriteString(key + "=" + FormatDotenvValue(values[key]) + "\n")
		applied[key] = true
	}
	for _, line := range pytext.SplitLines(template) {
		stripped := strings.TrimLeftFunc(line, pytext.IsSpace)
		body, commented := strings.CutPrefix(stripped, "#")
		if commented {
			body = strings.TrimLeftFunc(body, pytext.IsSpace)
		}
		key, _, assigned := strings.Cut(body, "=")
		if !assigned {
			key = ""
		}
		_, updated := values[key]
		switch {
		case disabled[key] && !commented:
			b.WriteString("# " + line + "\n")
		case updated && !applied[key]:
			writeUpdate(key)
		default:
			b.WriteString(line + "\n")
		}
	}
	for _, update := range updates {
		if !applied[update.Key] {
			writeUpdate(update.Key)
		}
	}
	if b.Len() == 0 {
		return "\n"
	}
	return b.String()
}
