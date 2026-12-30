// Package pytext reproduces the few Python text semantics that ghosthand's file formats and CLI
// contract depend on (str.isspace, str.splitlines, int(), repr(), shlex.join, JSON string quoting).
package pytext

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// IsSpace matches Python str.isspace and Unicode regex \s, which also cover U+001C..U+001F.
func IsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// Strip is Python str.strip().
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// SplitLines is Python str.splitlines(): no trailing empty element, and all Unicode line boundaries.
func SplitLines(s string) []string { return splitLines(s, false) }

// SplitLinesKeepEnds is Python str.splitlines(keepends=True).
func SplitLinesKeepEnds(s string) []string { return splitLines(s, true) }

func splitLines(s string, keepEnds bool) []string {
	var lines []string
	start := 0
	for i, r := range s {
		if i < start {
			continue // The '\n' of a "\r\n" pair already consumed below.
		}
		next := i
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			next += len(string(r))
		case '\r':
			next++
			if strings.HasPrefix(s[next:], "\n") {
				next++
			}
		default:
			continue
		}
		end := i
		if keepEnds {
			end = next
		}
		lines = append(lines, s[start:end])
		start = next
	}
	if start < len(s) {
		lines = append(lines, s[start:])
	}
	return lines
}

var intRE = regexp.MustCompile(`^[+-]?[0-9]+(?:_[0-9]+)*$`)

// ParseInt is Python int(str) for base 10: surrounding whitespace, a sign, and single underscores
// are accepted, while "0x10" is rejected and "010" is ten. Values beyond int64 are an error.
func ParseInt(s string) (int64, error) {
	text := Strip(s)
	if !intRE.MatchString(text) {
		return 0, fmt.Errorf("invalid int value: %s", Repr(s))
	}
	value, err := strconv.ParseInt(strings.ReplaceAll(text, "_", ""), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("int value out of range: %s", Repr(s))
	}
	return value, nil
}

// Repr is Python repr(str).
func Repr(s string) string {
	quote := byte('\'')
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	var b strings.Builder
	b.WriteByte(quote)
	for _, r := range s {
		switch {
		case r == rune(quote) || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsPrint(r): // Like Python, only the ASCII space counts as printable whitespace.
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte(quote)
	return b.String()
}

// JSONString is Python json.dumps(str, ensure_ascii=False). Unlike encoding/json it never escapes
// U+2028/U+2029, so the result stays decodable by the dotenv double-quote rules.
func JSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// ASCIIJSONString is Python json.dumps(str), which escapes everything but printable ASCII. A byte that is
// not valid UTF-8 becomes a lone surrogate, as Python decodes it with errors="surrogateescape".
func ASCIIJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i, r := range s {
		if r == utf8.RuneError && !strings.HasPrefix(s[i:], string(utf8.RuneError)) {
			r = 0xdc00 + rune(s[i])
		}
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r >= ' ' && r <= '~':
			b.WriteRune(r)
		case r > 0xffff:
			high, low := utf16.EncodeRune(r)
			fmt.Fprintf(&b, `\u%04x\u%04x`, high, low)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

var shellUnsafeRE = regexp.MustCompile(`[^\w@%+=:,./-]`)

// ShellQuote is Python shlex.quote(str) for POSIX shells.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !shellUnsafeRE.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ShellJoin is Python shlex.join(words).
func ShellJoin(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = ShellQuote(word)
	}
	return strings.Join(quoted, " ")
}
