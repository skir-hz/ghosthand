package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

const (
	searchTimeout = 30 * time.Second // Per target.

	// The awk scripts use the same window and markers.
	maxMatchText    = 500
	truncatedPrefix = "...[truncated] "
	truncatedSuffix = " ...[truncated]"
)

// SearchRequest describes one search.
type SearchRequest struct {
	Pattern string // A single line; literal unless Regex is set.
	SubPath string // File or directory to search.
	// Paths replaces SubPath, which must be "." then. nil means that it is not used.
	Paths         []string
	MaxResults    int
	IncludeHidden bool
	Regex         bool
	IgnoreCase    bool
	Globs         []string // As for rg -g.
}

// SearchMatch is one matching line.
type SearchMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// SearchResult has the exit code of grep: 0 for matches, 1 for none, and anything else for a failure.
type SearchResult struct {
	ExitCode        *int          `json:"exit_code"`
	Stderr          string        `json:"stderr"`
	StderrTruncated bool          `json:"stderr_truncated"`
	DurationMS      int64         `json:"duration_ms"`
	TimedOut        bool          `json:"timed_out"`
	ProcessState    ProcessState  `json:"process_state"`
	Matches         []SearchMatch `json:"matches"`
	// OutputTruncated means that the output limit was reached, so matches are missing.
	OutputTruncated bool `json:"output_truncated"`
	// Truncated means that there are more matches, for whatever reason.
	Truncated bool `json:"truncated"`
	*Envelope
	ErrorCode string `json:"error_code,omitempty"` // TIMEOUT if TimedOut.
}

// Search looks for a pattern in files, honoring ignore files where the tools on the target do.
func (p *Project) Search(ctx context.Context, req SearchRequest) (result *SearchResult, err error) {
	targets := req.Paths
	if len(targets) == 0 {
		targets = []string{req.SubPath}
	}
	env := p.newEnvelope(targets[0])
	defer p.explain(env, &err)
	parsed, err := p.checkSearch(env, req, targets)
	if err != nil {
		return nil, err
	}
	var id [6]byte
	_, _ = rand.Read(id[:]) // Never fails.
	query := searchQuery{
		pattern: req.Pattern, regex: req.Regex, ignoreCase: req.IgnoreCase, includeHidden: req.IncludeHidden,
		globs: req.Globs, frameSep: "__GHSEP_" + hex.EncodeToString(id[:]) + "__",
	}
	err = p.readOnly(ctx, env, func(s backend.Session) error {
		env.Paths = nil
		resolved, err := p.resolveSearchTargets(ctx, s, env, parsed, req.Paths != nil)
		if err != nil {
			return err
		}
		env.Path = resolved[0].path
		if req.Paths != nil {
			for _, target := range resolved {
				env.Paths = append(env.Paths, target.path)
			}
		}
		result, err = p.runSearch(ctx, s, env, resolved, query, req.MaxResults)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// checkSearch validates a request before a connection is needed, and returns the parsed targets.
func (p *Project) checkSearch(env *Envelope, req SearchRequest, targets []string) ([]string, error) {
	if req.Paths != nil && len(req.Paths) == 0 {
		return nil, invalidArgument("paths must be a nonempty list of path strings", "paths")
	}
	if req.Paths != nil && req.SubPath != "." {
		return nil, invalidArgument("Cannot combine paths with sub_path; pass either sub_path or paths", "sub_path", "paths")
	}
	parsed := make([]string, 0, len(targets))
	for _, raw := range targets {
		env.Path = raw
		target, err := parseReadPath(raw, p.settings)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, target)
	}
	env.Path = targets[0]
	if req.Pattern == "" || strings.ContainsAny(req.Pattern, "\x00\n") || req.MaxResults < 1 {
		return nil, invalidArgument("Provide a nonempty single-line pattern and a positive max_results")
	}
	for _, glob := range req.Globs {
		if glob == "" || glob == "!" || strings.ContainsAny(glob, "\x00\n") {
			return nil, invalidArgument("Each glob must be a nonempty single-line pattern and not '!' alone", "globs")
		}
		if slices.Contains(strings.Split(strings.TrimPrefix(glob, "!"), "/"), "..") {
			return nil, invalidArgument("Each glob must not contain '..' path segments", "globs")
		}
	}
	return parsed, nil
}

// resolveSearchTargets resolves all targets, without duplicates, before anything is searched.
func (p *Project) resolveSearchTargets(ctx context.Context, s backend.Session, env *Envelope, parsed []string, several bool) ([]searchTarget, error) {
	var targets []searchTarget
	for _, raw := range parsed {
		env.Path = absolutePath(s, raw)
		resolved, err := resolveReadPath(ctx, s, raw, p.settings)
		if err != nil {
			return nil, err
		}
		env.Path = resolved
		attrs, err := s.FS().Stat(ctx, resolved)
		if err != nil {
			return nil, err
		}
		if attrs.Type != backend.Regular && attrs.Type != backend.Directory {
			if several {
				return nil, invalidArgument("Search target must be a regular file or directory")
			}
			return nil, invalidArgument("sub_path must be a regular file or directory")
		}
		if !slices.ContainsFunc(targets, func(other searchTarget) bool { return other.path == resolved }) {
			targets = append(targets, searchTarget{resolved, path.IsAbs(raw), attrs.Type == backend.Regular})
		}
	}
	return targets, nil
}

// runSearch searches the targets one after the other and stops early at the first failure, or once there
// are enough matches.
func (p *Project) runSearch(ctx context.Context, s backend.Session, env *Envelope, targets []searchTarget, query searchQuery, maxResults int) (*SearchResult, error) {
	collector := newMatchCollector(s.Root(), query, maxResults)
	stderr := NewOutputBuffer(p.settings.OutputLimit)
	stderrOpen := false // The last line has no line break yet.
	result := &SearchResult{Matches: []SearchMatch{}, Envelope: env}
	for _, target := range targets {
		env.Path = target.path
		command, cwd := buildSearchCommand(s.Root(), target, query, s.Conn().EnvInfo().CleanPath)
		done, err := p.executor.runCommand(ctx, s.Conn(), cwd, command,
			runOptions{timeout: searchTimeout, limit: p.settings.OutputLimit, search: true})
		if err != nil {
			return nil, err
		}
		if err := checkSearchTools(done.ExitCode); err != nil {
			return nil, err
		}
		result.ExitCode, result.TimedOut, result.ErrorCode = done.ExitCode, done.TimedOut, done.ErrorCode
		result.ProcessState = done.ProcessState
		result.DurationMS += done.DurationMS
		result.OutputTruncated = result.OutputTruncated || done.StdoutTruncated
		result.StderrTruncated = result.StderrTruncated || done.StderrTruncated
		if done.Stderr != "" {
			if stderrOpen {
				stderr.Append("\n")
			}
			stderr.Append(done.Stderr)
			stderrOpen = !strings.HasSuffix(done.Stderr, "\n")
		}
		collector.parse(done.Stdout, target, done.StdoutTruncated)
		if done.ExitCode == nil || *done.ExitCode > 1 || *done.ExitCode < 0 || len(collector.matches) > maxResults {
			break
		}
	}
	result.Stderr = stderr.Display()
	result.StderrTruncated = result.StderrTruncated || stderr.Truncated()
	result.Truncated = result.OutputTruncated || len(collector.matches) > maxResults
	if code := result.ExitCode; code != nil && (*code == 0 || *code == 1) {
		env.Path = targets[0].path
		if env.Paths != nil || *code == 0 {
			// The exit code belongs to the last target only, and matches may have been dropped because
			// their file names are unusable.
			combined := 1
			if len(collector.matches) > 0 || result.Truncated {
				combined = 0
			}
			result.ExitCode = &combined
		}
	}
	result.Matches = append(result.Matches, collector.matches[:min(len(collector.matches), maxResults)]...)
	return result, nil
}

func checkSearchTools(exitCode *int) error {
	switch {
	case exitCode == nil:
	case *exitCode == exitNoSearchTool:
		return errs.New(errs.SearchBackendMissing, "Remote search requires ripgrep (rg), Git, or grep")
	case *exitCode == exitGlobsUnsupported:
		return errs.New(errs.SearchBackendMissing,
			"Remote search with globs requires ripgrep (rg) or Git (grep fallback does not support globs)")
	}
	return nil
}

// matchCollector parses the output of the search tools. It keeps one match more than requested, which
// tells that there are more.
type matchCollector struct {
	root       string
	frameSep   string
	maxResults int
	window     matchWindow
	matches    []SearchMatch
	seen       map[matchLocation]bool
}

// matchLocation identifies a match across overlapping targets, which may report relative or absolute paths.
type matchLocation struct {
	path string // Absolute.
	line int
}

func newMatchCollector(root string, q searchQuery, maxResults int) *matchCollector {
	return &matchCollector{
		root: root, frameSep: q.frameSep, maxResults: maxResults, seen: map[matchLocation]bool{},
		window: newMatchWindow(q.pattern, q.regex, q.ignoreCase),
	}
}

// parse reads records of the forms path NUL line:text (rg), path NUL line NUL text (git grep), and path
// frameSep line:text (grep). truncated tells that the end of the output is missing.
func (c *matchCollector) parse(output string, target searchTarget, truncated bool) {
	separator := "\x00"
	if !strings.Contains(output, separator) && strings.Contains(output, c.frameSep) {
		separator = c.frameSep
	}
	for output != "" && len(c.matches) <= c.maxResults {
		// A file name can contain a line break, so its end has to be found first.
		name, record, ok := strings.Cut(output, separator)
		if !ok {
			return
		}
		row, rest, complete := strings.Cut(record, "\n")
		if !complete && !truncated {
			return
		}
		output = rest
		number, text, ok := strings.Cut(strings.Replace(row, "\x00", ":", 1), ":")
		if !ok {
			continue
		}
		line, valid := parseLineNumber(number)
		file := c.matchPath(name, target)
		if !valid || file == "" {
			continue
		}
		key := matchLocation{file, line}
		if !path.IsAbs(file) {
			key.path = path.Join(c.root, file)
		}
		if c.seen[key] {
			continue
		}
		c.seen[key] = true
		c.matches = append(c.matches, SearchMatch{Path: file, Line: line, Text: c.window.truncate(text, !complete)})
	}
}

func parseLineNumber(text string) (int, bool) {
	if text == "" || strings.Trim(text, "0123456789") != "" {
		return 0, false
	}
	line, err := strconv.Atoi(text)
	return line, err == nil
}

// matchPath returns the path to report for a file name in the output, or "" if it cannot be used. Names
// that are not valid UTF-8 were changed by decoding, and a backslash is not accepted in requests.
func (c *matchCollector) matchPath(name string, target searchTarget) string {
	if strings.Contains(name, `\`) || strings.ContainsRune(name, utf8.RuneError) {
		return ""
	}
	name = config.NormalizePOSIX(name)
	switch {
	case !target.isAbsolute:
		return name
	case target.isFile:
		return target.path
	case slices.Contains(strings.Split(name, "/"), ".."), path.IsAbs(name) && !isWithin(name, target.path):
		return ""
	case path.IsAbs(name):
		return name
	}
	return path.Join(target.path, name)
}

// matchWindow cuts long lines to the part around the match.
type matchWindow struct {
	pattern    string
	ignoreCase bool
	regex      bool
	compiled   *regexp.Regexp // nil if Go cannot compile the pattern, which the tools may still accept.
}

func newMatchWindow(pattern string, regex, ignoreCase bool) matchWindow {
	w := matchWindow{pattern: pattern, regex: regex, ignoreCase: ignoreCase}
	if regex {
		flags := ""
		if ignoreCase {
			flags = "(?i)"
		}
		w.compiled, _ = regexp.Compile(flags + pattern)
	}
	return w
}

// find returns the position and length of the first match in characters; the position is -1 without one.
func (w matchWindow) find(text string) (start, length int) {
	runes := utf8.RuneCountInString
	if w.regex {
		if w.compiled != nil {
			if at := w.compiled.FindStringIndex(text); at != nil {
				return runes(text[:at[0]]), runes(text[at[0]:at[1]])
			}
		}
		return -1, 0
	}
	pattern := w.pattern
	if w.ignoreCase { // ToLower maps single characters, so positions stay the same.
		text, pattern = strings.ToLower(text), strings.ToLower(pattern)
	}
	at := strings.Index(text, pattern)
	if at < 0 || pattern == "" {
		return -1, 0
	}
	return runes(text[:at]), runes(pattern)
}

// truncate limits the text of a match. The target usually did that already, and marked where. partial
// tells that the output ended within the text.
func (w matchWindow) truncate(text string, partial bool) string {
	text = strings.TrimSuffix(text, "\r")
	text, left := strings.CutPrefix(text, truncatedPrefix)
	text, right := strings.CutSuffix(text, truncatedSuffix)
	if len(text) > maxMatchText { // Bytes are a cheap upper bound for characters.
		if runes := []rune(text); len(runes) > maxMatchText {
			start, length := w.find(text)
			if start < 0 {
				start = 0
			} else if length < maxMatchText { // Center the match, and use the whole window at the ends.
				start = max(0, min(start-(maxMatchText-length)/2, len(runes)-maxMatchText))
			}
			end := min(start+maxMatchText, len(runes))
			left, right = left || start > 0, right || end < len(runes)
			text = string(runes[start:end])
		}
	}
	if left {
		text = truncatedPrefix + text
	}
	if right || partial {
		text += truncatedSuffix
	}
	return text
}
