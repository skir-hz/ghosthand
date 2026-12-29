// Package unifieddiff converts a single-file unified diff into exact-match patch edits.
package unifieddiff

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// Edit replaces one unique occurrence of OldText with NewText.
type Edit struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

const noNewlineMarker = `\ No newline at end of file`

var (
	stdHunkRE        = regexp.MustCompile(`^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@`)
	rangeStartRE     = regexp.MustCompile(`^[-+][0-9]`)
	preamblePrefixes = []string{"diff --git ", "index ", "old mode ", "new mode ", "--- ", "+++ "}
)

type hunk struct {
	// counted hunks declare their line counts; bare "@@" hunks do not.
	counted          bool
	wantOld, wantNew int
	old, new         []string
	lastTag          byte
}

func (h *hunk) complete() bool {
	return h.counted && len(h.old) == h.wantOld && len(h.new) == h.wantNew
}

func parseHeader(line string) *hunk {
	if m := stdHunkRE.FindStringSubmatch(line); m != nil {
		oldCount, oldOK := parseCount(m[2])
		newCount, newOK := parseCount(m[4])
		if !oldOK || !newOK {
			return nil
		}
		return &hunk{counted: true, wantOld: oldCount, wantNew: newCount}
	}
	if isBareHeader(line) {
		return &hunk{}
	}
	return nil
}

func parseCount(text string) (int, bool) {
	if text == "" {
		return 1, true
	}
	count, err := strconv.Atoi(text)
	return count, err == nil
}

// isBareHeader accepts "@@" and "@@ section @@". A section starting like a line range is rejected so
// a malformed "@@ -1,2 @@" header is reported instead of being applied without count checks.
func isBareHeader(line string) bool {
	rest, ok := strings.CutPrefix(line, "@@")
	if !ok {
		return false
	}
	if pytext.Strip(rest) == "" {
		return true
	}
	first, size := utf8.DecodeRuneInString(rest)
	section := rest[size:]
	return pytext.IsSpace(first) && strings.Contains(section, "@@") && !rangeStartRE.MatchString(section)
}

func hasAnyPrefix(line string, prefixes []string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func invalidf(format string, args ...any) error {
	return errs.New(errs.InvalidArgument, fmt.Sprintf(format, args...))
}

func errMultiFile() error { return invalidf("Unified diff must target a single file") }

// Parse returns one edit per hunk. CRLF input is normalized to LF, and every hunk must contain at
// least one context or removed line because edits are located by their old text.
func Parse(text string) ([]Edit, error) {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var edits []Edit
	seen := map[string]bool{}
	var current *hunk
	for _, line := range lines {
		next := parseHeader(line)
		if current == nil {
			if next != nil {
				current = next
			} else if err := checkPreamble(line, seen); err != nil {
				return nil, err
			}
			continue
		}
		// A counted hunk may contain body lines that look like headers, but those always start with
		// a tag character, so an unprefixed "@@" is a new hunk here.
		if next != nil {
			edit, err := current.finish(len(edits) + 1)
			if err != nil {
				return nil, err
			}
			edits = append(edits, edit)
			current = next
			continue
		}
		if err := current.add(line, len(edits)+1); err != nil {
			return nil, err
		}
	}
	if current == nil {
		return nil, invalidf("Unified diff contains no @@ hunks")
	}
	edit, err := current.finish(len(edits) + 1)
	if err != nil {
		return nil, err
	}
	return append(edits, edit), nil
}

// checkPreamble accepts file headers before the first hunk and rejects a second file.
func checkPreamble(line string, seen map[string]bool) error {
	if line == "" {
		return nil
	}
	for _, header := range []string{"diff --git ", "--- ", "+++ "} {
		if !strings.HasPrefix(line, header) {
			continue
		}
		if seen[header] || (header == "diff --git " && len(seen) > 0) {
			return errMultiFile()
		}
		seen[header] = true
		return nil
	}
	if hasAnyPrefix(line, preamblePrefixes) {
		return nil
	}
	return invalidf("Unexpected line before first @@ hunk: %s", pytext.Repr(line))
}

func (h *hunk) add(line string, number int) error {
	if strings.HasPrefix(line, "diff --git ") {
		return errMultiFile()
	}
	if line == "" {
		return invalidf("Unexpected empty line in unified diff hunk %d (empty context lines must start with a space)", number)
	}
	tag := line[0]
	if tag == '\\' {
		return h.stripNewline(line, number)
	}
	if h.complete() {
		if hasAnyPrefix(line, preamblePrefixes) {
			return errMultiFile()
		}
		return invalidf("Unified diff hunk %d exceeds declared line count (-%d +%d)", number, h.wantOld, h.wantNew)
	}
	body := line[1:] + "\n"
	switch tag {
	case ' ':
		h.old = append(h.old, body)
		h.new = append(h.new, body)
	case '-':
		h.old = append(h.old, body)
	case '+':
		h.new = append(h.new, body)
	default:
		return invalidf("Invalid line in unified diff hunk %d: %s", number, pytext.Repr(line))
	}
	h.lastTag = tag
	return nil
}

// stripNewline applies the "\ No newline at end of file" marker to the preceding line.
func (h *hunk) stripNewline(line string, number int) error {
	if line != noNewlineMarker {
		return invalidf("Invalid line in unified diff hunk %d: %s", number, pytext.Repr(line))
	}
	if h.lastTag == 0 {
		return invalidf("Unexpected no-newline marker in unified diff hunk %d", number)
	}
	if h.lastTag != '+' {
		h.old[len(h.old)-1] = strings.TrimSuffix(h.old[len(h.old)-1], "\n")
	}
	if h.lastTag != '-' {
		h.new[len(h.new)-1] = strings.TrimSuffix(h.new[len(h.new)-1], "\n")
	}
	h.lastTag = 0
	return nil
}

func (h *hunk) finish(number int) (Edit, error) {
	if h.counted && !h.complete() {
		return Edit{}, invalidf("Unified diff hunk %d line count mismatch (expected -%d +%d, got -%d +%d)",
			number, h.wantOld, h.wantNew, len(h.old), len(h.new))
	}
	oldText := strings.Join(h.old, "")
	if oldText == "" {
		return Edit{}, invalidf("Unified diff hunk %d has no context or removed lines (old_text cannot be empty)", number)
	}
	return Edit{OldText: oldText, NewText: strings.Join(h.new, "")}, nil
}
