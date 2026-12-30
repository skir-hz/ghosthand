// Package sudoprompt asks the user at the Windows desktop to approve one sudo command. It runs in a
// separate process (`ghosthand __sudo-prompt`): the review arrives as JSON on stdin, the decision is the
// exit code, and stdout carries nothing but an approved password.
package sudoprompt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

// DefaultDialogTimeout is how long the user has to decide.
const DefaultDialogTimeout = 120 * time.Second

// Exit codes. Only ExitApproved may ever let the command run.
const (
	ExitApproved    = 0
	ExitError       = 1
	ExitUnavailable = 2 // No interactive desktop.
	ExitTimeout     = 3
	ExitCancelled   = 4
)

const (
	missingField     = "—"
	maxPasswordBytes = 127 // Stays below the line buffer of sudo.
	passwordError    = "Enter 1–127 UTF-8 bytes without NUL or line breaks."
)

// Review is what the user decides about. Its text fields come from the request and can contain any
// character, so they must pass through VisibleLine before they are shown. Raw is already safe.
type Review struct {
	Target      string
	RunAs       string
	CWD         string
	ExecTimeout string
	Argv        []string // Empty if the request has no valid argument list; show Raw then.
	Raw         string
	// RequirePassword is false only if the request says so explicitly.
	RequirePassword bool
}

var positiveIntRE = regexp.MustCompile(`^[1-9][0-9]*$`)

// ParsePayload reads a review request. It never fails: whatever is missing or malformed is shown as such.
func ParsePayload(data []byte) Review {
	var ascii strings.Builder
	for _, b := range data {
		if b < utf8.RuneSelf {
			ascii.WriteByte(b)
		} else {
			fmt.Fprintf(&ascii, `\x%02x`, b)
		}
	}
	raw := ascii.String()
	object := decodeObject(raw)

	text := func(key string) string {
		value, _ := object[key].(string)
		return value
	}
	field := func(key string) string {
		if value := text(key); value != "" {
			return value
		}
		return missingField
	}
	review := Review{
		RunAs: field("run_as"), CWD: field("cwd"), ExecTimeout: missingField,
		Raw: visibleLines(raw), RequirePassword: object["require_password"] != false,
	}
	account := ""
	if user := text("user"); user != "" {
		account = user + "@"
	}
	if distro := text("wsl_distro"); distro != "" {
		review.Target = "wsl:" + account + distro
	} else {
		host := field("host")
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		review.Target = account + host
		// Atoi rejects 22.0, which is a number but not a port.
		number, _ := object["port"].(json.Number)
		if port, err := strconv.Atoi(string(number)); err == nil && port >= 1 && port <= 65535 {
			review.Target += ":" + strconv.Itoa(port)
		}
	}
	if seconds, _ := object["timeout_seconds"].(json.Number); positiveIntRE.MatchString(string(seconds)) {
		review.ExecTimeout = string(seconds) + "s"
	}
	if items, ok := object["argv"].([]any); ok {
		for _, item := range items {
			arg, ok := item.(string)
			if !ok {
				review.Argv = nil
				break
			}
			review.Argv = append(review.Argv, arg)
		}
	}
	if object != nil {
		var pretty bytes.Buffer
		if json.Indent(&pretty, []byte(strings.TrimSpace(raw)), "", "  ") == nil {
			review.Raw = visibleLines(pretty.String())
		}
	}
	return review
}

// decodeObject returns the JSON object in raw, or nil if raw is anything else.
func decodeObject(raw string) map[string]any {
	decoder := json.NewDecoder(strings.NewReader(keepLoneSurrogates(raw)))
	decoder.UseNumber()
	var object map[string]any
	if decoder.Decode(&object) != nil {
		return nil
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil // Trailing data.
	}
	return object
}

// keepLoneSurrogates turns \ud800 without its other half into the text "\ud800". encoding/json would
// decode it as U+FFFD, and the user would not see what was really requested.
func keepLoneSurrogates(raw string) string {
	unit := func(at int) (rune, bool) {
		if at+6 > len(raw) || raw[at:at+2] != `\u` {
			return 0, false
		}
		value, err := strconv.ParseUint(raw[at+2:at+6], 16, 16)
		return rune(value), err == nil
	}
	var out strings.Builder
	for i := 0; i < len(raw); {
		size := 1
		if raw[i] == '\\' {
			size = min(2, len(raw)-i)
			if first, ok := unit(i); ok {
				size = 6
				if utf16.IsSurrogate(first) {
					if second, ok := unit(i + 6); ok && utf16.DecodeRune(first, second) != unicode.ReplacementChar {
						size = 12
					} else {
						out.WriteByte('\\')
					}
				}
			}
		}
		out.WriteString(raw[i : i+size])
		i += size
	}
	return out.String()
}

func visibleLines(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = VisibleLine(line)
	}
	return strings.Join(lines, "\n")
}

// VisibleLine escapes everything that is not printable, so that control characters, invisible characters,
// and changes of the writing direction can neither hide nor reorder what the user is asked to approve.
func VisibleLine(s string) string {
	var out strings.Builder
	for i, r := range s {
		switch {
		case r == utf8.RuneError && !strings.HasPrefix(s[i:], string(utf8.RuneError)):
			fmt.Fprintf(&out, `\x%02x`, s[i]) // Not valid UTF-8.
		case unicode.IsPrint(r):
			out.WriteRune(r)
		case r == '\t':
			out.WriteString(`\t`)
		case r == '\n':
			out.WriteString(`\n`)
		case r == '\r':
			out.WriteString(`\r`)
		case r < 0x100:
			fmt.Fprintf(&out, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&out, `\u%04x`, r)
		default:
			fmt.Fprintf(&out, `\U%08x`, r)
		}
	}
	return out.String()
}

// FormatCommand returns the executable and its arguments quoted for a POSIX shell and made visible. args
// starts with a space unless it is empty.
func FormatCommand(argv []string) (head, args string) {
	if len(argv) == 0 {
		return "", ""
	}
	var rest strings.Builder
	for _, arg := range argv[1:] {
		rest.WriteString(" " + VisibleLine(pytext.ShellQuote(arg)))
	}
	return VisibleLine(pytext.ShellQuote(argv[0])), rest.String()
}

// ValidatePassword accepts passwords that sudo reads completely as a single line.
func ValidatePassword(utf8Bytes []byte) bool {
	return len(utf8Bytes) >= 1 && len(utf8Bytes) <= maxPasswordBytes &&
		!bytes.ContainsAny(utf8Bytes, "\x00\n\r") && utf8.Valid(utf8Bytes)
}

// DecodeUTF16Strict converts UTF-16 to UTF-8 and fails for unpaired surrogates, which utf16.Decode would
// replace with U+FFFD and so change the password. The result is a fresh slice for the caller to clear;
// no other copy is made.
func DecodeUTF16Strict(u16 []uint16) ([]byte, bool) {
	out := make([]byte, 0, len(u16)*utf8.UTFMax) // Never grows, which would leave a copy behind.
	for i := 0; i < len(u16); i++ {
		r := rune(u16[i])
		if utf16.IsSurrogate(r) {
			if i+1 < len(u16) {
				r = utf16.DecodeRune(r, rune(u16[i+1]))
			} else {
				r = unicode.ReplacementChar
			}
			if r == unicode.ReplacementChar {
				clear(out)
				return nil, false
			}
			i++
		}
		out = utf8.AppendRune(out, r)
	}
	return out, true
}

// commandText is what the dialog shows as the command: the executable and the rest, or the request as it
// came in if raw is set or there is no valid argument list.
func (r Review) commandText(raw bool) (head, rest string) {
	if head, args := FormatCommand(r.Argv); head != "" && !raw {
		return head, args
	}
	if r.Raw != "" {
		return "", r.Raw
	}
	return "", missingField
}
