package ops

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Search globs follow ripgrep. The functions here decide the same questions locally, and translate globs
// to pathspecs for git grep.

// maxGlobBraceDepth limits nested alternatives; deeper braces are literal.
const maxGlobBraceDepth = 16

// globCompiler translates one glob to a regular expression.
type globCompiler struct {
	pattern  []rune
	brackets map[int]int        // Start of each complete character class to its end.
	braces   map[int]braceGroup // By the position of the opening brace.
}

type braceGroup struct {
	end    int
	commas []int // Commas that separate alternatives of this group, not of a nested one.
}

// compileGlob returns an expression that matches whole paths. It fails for an invalid character class.
func compileGlob(pattern string) (*regexp.Regexp, error) {
	c := &globCompiler{pattern: []rune(pattern), brackets: map[int]int{}, braces: map[int]braceGroup{}}
	c.scan()
	return regexp.Compile(`\A` + c.compile(0, len(c.pattern), 0) + `\z`)
}

// scan pairs brackets and braces in one pass, so that unmatched ones cannot cause quadratic work.
func (c *globCompiler) scan() {
	type openBrace struct {
		start  int
		commas []int
	}
	var stack []openBrace
	for i := 0; i < len(c.pattern); i++ {
		switch c.pattern[i] {
		case '\\':
			i++
		case '[':
			if end := c.classEnd(i); end < len(c.pattern) {
				c.brackets[i] = end
				i = end
			}
		case '{':
			stack = append(stack, openBrace{start: i})
		case ',':
			if len(stack) > 0 {
				top := &stack[len(stack)-1]
				top.commas = append(top.commas, i)
			}
		case '}':
			if len(stack) > 0 {
				top := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				c.braces[top.start] = braceGroup{i, top.commas}
			}
		}
	}
}

// classEnd returns the position of the bracket that closes the class at start, or a position beyond the
// pattern. A bracket right at the beginning of the class is one of its characters.
func (c *globCompiler) classEnd(start int) int {
	i := start + 1
	if i < len(c.pattern) && (c.pattern[i] == '!' || c.pattern[i] == '^') {
		i++
	}
	if i < len(c.pattern) && c.pattern[i] == ']' {
		i++
	}
	for i < len(c.pattern) && c.pattern[i] != ']' {
		if c.pattern[i] == '\\' {
			i++
		}
		i++
	}
	return i
}

func (c *globCompiler) compile(start, end, depth int) string {
	var out strings.Builder
	for i := start; i < end; i++ {
		ch := c.pattern[i]
		switch ch {
		case '\\':
			if i+1 < end {
				i++
				ch = c.pattern[i]
			}
		case '*':
			switch {
			case i+1 >= end || c.pattern[i+1] != '*':
				out.WriteString(`[^/]*`)
			case i+2 < end && c.pattern[i+2] == '/':
				out.WriteString(`(?:.*/)?`)
				i += 2
			default:
				out.WriteString(`.*`)
				i++
			}
			continue
		case '?':
			out.WriteString(`[^/]`)
			continue
		case '[':
			if last, ok := c.brackets[i]; ok && last < end {
				out.WriteString(classExpression(c.pattern[i+1 : last]))
				i = last
				continue
			}
		case '{':
			if group, ok := c.braces[i]; ok && group.end < end && depth < maxGlobBraceDepth {
				out.WriteString(c.alternatives(i, group, depth))
				i = group.end
				continue
			}
		}
		out.WriteString(regexp.QuoteMeta(string(ch)))
	}
	return out.String()
}

// alternatives ignores empty ones, as ripgrep does: "{2,}" only matches "2".
func (c *globCompiler) alternatives(start int, group braceGroup, depth int) string {
	var branches []string
	from := start + 1
	for _, to := range append(slices.Clone(group.commas), group.end) {
		if from < to {
			branches = append(branches, c.compile(from, to, depth+1))
		}
		from = to + 1
	}
	if branches == nil {
		return ""
	}
	return "(?:" + strings.Join(branches, "|") + ")"
}

// classExpression translates the inside of a character class. A negated class never matches a slash.
func classExpression(body []rune) string {
	var out strings.Builder
	out.WriteByte('[')
	negated := len(body) > 0 && (body[0] == '!' || body[0] == '^')
	if negated {
		out.WriteByte('^')
		body = body[1:]
	}
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '[': // Go would take "[:" for the start of a named class.
			out.WriteByte('\\')
		case '\\':
			// classEnd made sure that another character follows.
			i++
			if body[i] < utf8.RuneSelf { // Go rejects needless escapes of other characters.
				out.WriteByte('\\')
			}
		}
		out.WriteRune(body[i])
	}
	if negated {
		out.WriteByte('/')
	}
	out.WriteByte(']')
	return out.String()
}

// globMatch reports whether a glob matches a whole path. An invalid glob matches nothing.
func globMatch(pattern, text string) bool {
	expression, err := compileGlob(pattern)
	return err == nil && expression.MatchString(text)
}

// searchGlob is a glob without its leading "!".
type searchGlob struct {
	pattern  string // Without leading and trailing slashes; empty if nothing else is left.
	anchored bool   // It only matches from the top, because it contains a slash.
	dirOnly  bool   // It ends with a slash.
}

func normalizeGlob(raw string) searchGlob {
	trimmed := strings.TrimLeft(raw, "/")
	g := searchGlob{pattern: strings.TrimRight(trimmed, "/"), dirOnly: strings.HasSuffix(trimmed, "/")}
	g.anchored = strings.HasPrefix(raw, "/") || strings.Contains(g.pattern, "/")
	return g
}

// base returns a pattern that matches full paths.
func (g searchGlob) base() string {
	if g.anchored {
		return g.pattern
	}
	return "**/" + g.pattern
}

// files returns the pattern for the files that the glob selects.
func (g searchGlob) files() string {
	if g.dirOnly {
		return g.base() + "/**"
	}
	return g.base()
}

func globMatchesFile(rel, raw string) bool {
	g := normalizeGlob(raw)
	return g.pattern != "" && globMatch(g.files(), rel)
}

func pathParts(rel string) []string {
	if rel == "." {
		return nil
	}
	return strings.Split(rel, "/")
}

// dirScopeExcluded reports whether a "!" glob excludes a directory on the way to rel, or rel itself if it
// is a directory. ripgrep does not apply globs to the path it is started with, so this has to be checked
// before. As in ripgrep, the last matching glob decides.
func dirScopeExcluded(rel string, isFile bool, globs []string) bool {
	parts := pathParts(rel)
	if isFile && len(parts) > 0 {
		parts = parts[:len(parts)-1]
	}
	for i := range parts {
		directory := strings.Join(parts[:i+1], "/")
		excluded := false
		for _, raw := range globs {
			body, negative := strings.CutPrefix(raw, "!")
			if g := normalizeGlob(body); g.pattern != "" && globMatch(g.base(), directory) {
				excluded = negative
			}
		}
		if excluded {
			return true
		}
	}
	return false
}

func escapeGitGlob(text string) string {
	var out strings.Builder
	for _, ch := range text {
		if strings.ContainsRune(`\*?[]`, ch) {
			out.WriteByte('\\')
		}
		out.WriteRune(ch)
	}
	return out.String()
}

// gitGrepPathspecs returns the pathspecs that make git grep select the same files below rel as ripgrep
// does with the given globs.
func gitGrepPathspecs(rel string, isFile, hidden bool, globs []string) []string {
	var positive []string
	var excludes []string
	if !hidden {
		excludes = append(excludes, ":(glob,exclude)**/.*", ":(glob,exclude)**/.*/**")
	}
	for _, raw := range globs {
		body, negative := strings.CutPrefix(raw, "!")
		if !negative {
			positive = append(positive, raw)
			continue
		}
		g := normalizeGlob(body)
		if g.pattern == "" {
			continue
		}
		excludes = append(excludes, ":(glob,exclude)"+g.files())
		if !g.dirOnly && !strings.HasSuffix(g.base(), "/**") {
			excludes = append(excludes, ":(glob,exclude)"+g.base()+"/**")
		}
	}
	// Without the literal magic, special characters in the path itself would act as a glob.
	everything := append([]string{":(literal)" + rel}, excludes...)
	if positive == nil {
		return everything
	}
	if isFile && rel != "." {
		if slices.ContainsFunc(positive, func(raw string) bool { return globMatchesFile(rel, raw) }) {
			return everything
		}
		return []string{":(literal)" + rel, ":(literal,exclude)" + rel}
	}
	var includes []string
	for _, raw := range positive {
		if spec := gitPathspec(rel, raw); spec != "" {
			includes = append(includes, ":(glob)"+spec)
		}
	}
	if includes == nil {
		return []string{":(literal)" + rel, ":(literal,exclude)" + rel}
	}
	return append(includes, excludes...)
}

// gitPathspec restricts a positive glob to the directory rel. It returns "" if the glob cannot match there.
func gitPathspec(rel, raw string) string {
	g := normalizeGlob(raw)
	if g.pattern == "" {
		return ""
	}
	if rel == "." {
		return g.files()
	}
	dir := escapeGitGlob(rel)
	if !g.anchored {
		// A directory glob that already matches a part of rel covers everything below.
		if g.dirOnly && slices.ContainsFunc(pathParts(rel), func(part string) bool { return globMatch(g.pattern, part) }) {
			return dir + "/**"
		}
		return dir + "/" + g.files()
	}
	if g.pattern == rel {
		return dir + "/**"
	}
	inside, below := strings.CutPrefix(g.files(), rel+"/")
	if !below && strings.HasPrefix(raw, "/") {
		return "" // Anchored to the root, but elsewhere.
	}
	return dir + "/" + inside
}
