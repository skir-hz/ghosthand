package ops

import (
	"slices"
	"strings"
)

// The excludes of sync follow Python's fnmatch and not the ripgrep rules that search uses. There are no
// "{a,b}" groups and no escapes, and an unclosed "[" stands for itself.

// syncMatchesExclude reports whether one of the patterns matches a relative path or a directory on the way
// to it. A pattern without a slash matches names at any depth, and "dir/" only matches directories.
func syncMatchesExclude(relPosix string, isDir bool, patterns []string) bool {
	if len(patterns) == 0 {
		return false
	}
	parts := strings.Split(relPosix, "/")
	return slices.ContainsFunc(patterns, func(raw string) bool {
		pattern := strings.TrimPrefix(strings.TrimLeft(strings.ReplaceAll(raw, `\`, "/"), "/"), "./")
		// All proper prefixes of the path are directories, and the path itself may be one.
		candidates := len(parts)
		if strings.HasSuffix(pattern, "/") && !isDir {
			candidates--
		}
		pattern = strings.TrimRight(pattern, "/")
		if pattern == "" {
			return false
		}
		if !strings.Contains(pattern, "/") {
			return slices.ContainsFunc(parts[:candidates], func(name string) bool { return fnmatch(name, pattern) })
		}
		patParts := strings.Split(pattern, "/")
		for end := 1; end <= candidates; end++ {
			if syncGlobMatchParts(parts[:end], patParts) {
				return true
			}
		}
		return false
	})
}

// syncGlobMatchParts matches path segments. "**" stands for any number of segments, including none.
func syncGlobMatchParts(parts, patParts []string) bool {
	// matched[i] tells whether the first i segments match the part of the pattern seen so far.
	matched := make([]bool, len(parts)+1)
	matched[0] = true
	for _, pattern := range patParts {
		if pattern == "**" {
			for i := range parts {
				matched[i+1] = matched[i+1] || matched[i]
			}
			continue
		}
		for i := len(parts); i > 0; i-- {
			matched[i] = matched[i-1] && fnmatch(parts[i-1], pattern)
		}
		matched[0] = false
	}
	return matched[len(parts)]
}

// fnmatch is Python fnmatch.fnmatchcase.
func fnmatch(name, pattern string) bool {
	text, pat := []rune(name), []rune(pattern)
	i, j := 0, 0
	star, resume := -1, 0 // The last "*" and where the text after it starts.
	for i < len(text) {
		if j < len(pat) && pat[j] == '*' {
			star, resume = j, i
			j++
			continue
		}
		if j < len(pat) {
			if ok, width := matchOne(text[i], pat[j:]); ok {
				i++
				j += width
				continue
			}
		}
		if star < 0 {
			return false
		}
		resume++
		i, j = resume, star+1
	}
	for j < len(pat) && pat[j] == '*' {
		j++
	}
	return j == len(pat)
}

// matchOne matches a character with the first element of a pattern, which is width characters long.
func matchOne(r rune, pat []rune) (ok bool, width int) {
	switch pat[0] {
	case '?':
		return true, 1
	case '[':
		end := 1
		if end < len(pat) && pat[end] == '!' {
			end++
		}
		if end < len(pat) && pat[end] == ']' { // A first "]" is a member.
			end++
		}
		for end < len(pat) && pat[end] != ']' {
			end++
		}
		if end < len(pat) {
			return inClass(r, pat[1:end]), end + 1
		}
	}
	return r == pat[0], 1
}

// inClass reports whether r belongs to the class between "[" and "]". A "-" at either end is a member.
// Ranges that run backwards are left out before a "!" at the start negates the class.
func inClass(r rune, class []rune) bool {
	found, negated, first := false, false, true
	for i := 0; i < len(class); i++ {
		low, high := class[i], class[i]
		isRange := i+2 < len(class) && class[i+1] == '-' && (i > 0 || low != '!')
		if isRange {
			high = class[i+2]
			i += 2
		}
		switch {
		case low > high:
			continue
		case first && low == '!':
			negated = true
			found = isRange && (r == '-' || r == high) // What remains of a range.
		default:
			found = found || low <= r && r <= high
		}
		first = false
	}
	return found != negated
}
