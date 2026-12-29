package sshcfg

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/pytext"
)

// maxIncludeDepth matches READCONF_MAX_DEPTH in OpenSSH.
const maxIncludeDepth = 16

// parser collects the options that apply to one host name. A nil option was never set; a pointer to
// "" records an explicit "none", which still blocks later stanzas.
type parser struct {
	*resolver
	host     string
	matching bool
	active   []string // Canonical paths of the files being parsed, to detect Include cycles.

	hostName  *string
	user      *string
	port      *int
	proxyJump *string
	// proxyCommandNone is set by "ProxyCommand none"; any other value is an error.
	proxyCommandNone bool
	identities       []string
}

func (p *parser) parseFile(path string, depth int) error {
	if depth > maxIncludeDepth {
		return fmt.Errorf("%s: Include is nested deeper than %d levels", path, maxIncludeDepth)
	}
	file := canonical(path)
	if slices.Contains(p.active, file) {
		return fmt.Errorf("%s: Include cycle", path)
	}
	p.active = append(p.active, file)
	defer func() { p.active = p.active[:len(p.active)-1] }()
	if !slices.Contains(p.files, file) {
		p.files = append(p.files, file)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	p.matching = true
	number := 0
	// A UTF-8 BOM must not hide the first keyword, which could be a forbidden Match.
	for line := range strings.Lines(string(bytes.TrimPrefix(data, []byte("\ufeff")))) {
		number++
		if err := p.parseLine(strings.TrimSpace(line), depth); err != nil {
			if _, ok := errs.As(err); ok {
				return err
			}
			return fmt.Errorf("%s line %d: %w", path, number, err)
		}
	}
	return nil
}

// parseLine applies one line. Lines that cannot affect the result are dropped before their arguments
// are parsed, except that Match is always rejected.
func (p *parser) parseLine(line string, depth int) error {
	first, rest, err := nextArg(line)
	if err != nil {
		return err
	}
	if first == nil {
		return nil
	}
	// A single "=" may separate the keyword from its first argument, with or without spaces.
	keyword, value, assigned := strings.Cut(*first, "=")
	keyword = strings.ToLower(keyword)
	switch keyword {
	case "match":
		return errs.New(errs.ConfigInvalid, "OpenSSH Match is unsupported")
	case "host":
	case "include", "hostname", "user", "port", "identityfile", "proxyjump", "proxycommand":
		if !p.matching {
			return nil
		}
	default:
		return nil
	}
	if keyword == "proxycommand" {
		// OpenSSH passes the rest of the line to a shell unparsed, so quotes must not be interpreted.
		_, raw, _ := strings.Cut(line, "=")
		if !assigned {
			raw, _ = strings.CutPrefix(strings.TrimLeft(rest, " \t"), "=")
		}
		return p.setProxyCommand(strings.TrimSpace(raw))
	}
	args, err := splitArgs(rest)
	if err != nil {
		return err
	}
	if !assigned && len(args) > 0 && strings.HasPrefix(args[0], "=") {
		value, assigned = args[0][1:], true
		args = args[1:]
	}
	if assigned && value != "" {
		args = slices.Insert(args, 0, value)
	}
	if len(args) == 0 {
		return fmt.Errorf("missing %s value", keyword)
	}
	switch keyword {
	case "host":
		p.matching = MatchPatterns(strings.Join(args, ","), p.host)
		return nil
	case "include":
		return p.include(args, depth)
	}
	if len(args) > 1 {
		return fmt.Errorf("extra data after the %s value", keyword)
	}
	return p.setOption(keyword, args[0])
}

func (p *parser) setProxyCommand(value string) error {
	if value == "" {
		return errors.New("missing proxycommand value")
	}
	// Once "none" is seen, later stanzas are ignored like for every other first-match-wins option.
	if p.proxyCommandNone || strings.EqualFold(value, "none") {
		p.proxyCommandNone = true
		return nil
	}
	// ProxyCommand would run an arbitrary local shell command on every connect.
	return errs.New(errs.ConfigInvalid, "ProxyCommand is unsupported")
}

func (p *parser) setOption(keyword, value string) error {
	isNone := strings.EqualFold(value, "none")
	switch keyword {
	case "hostname":
		if p.hostName == nil {
			expanded, err := expand(value, map[byte]string{'%': "%", 'h': p.host})
			if err != nil {
				return err
			}
			p.hostName = &expanded
		}
	case "port":
		number, err := pytext.ParseInt(value)
		if err != nil {
			return fmt.Errorf("invalid port value: %s", value)
		}
		if p.port == nil {
			// Clamp instead of truncating; the range check happens on the resolved endpoint.
			port := int(min(max(number, 0), 1<<16))
			p.port = &port
		}
	case "user":
		setFirst(&p.user, value, isNone)
	case "proxyjump":
		setFirst(&p.proxyJump, value, isNone)
	case "identityfile":
		if !isNone {
			p.identities = append(p.identities, value)
		} else if p.identities == nil {
			p.identities = []string{}
		}
	}
	return nil
}

func setFirst(option **string, value string, isNone bool) {
	if *option != nil {
		return
	}
	if isNone {
		value = ""
	}
	*option = &value
}

// include parses matching files in sorted order. Relative patterns are based on ~/.ssh, not on the
// including file, and a pattern without matches is not an error.
func (p *parser) include(patterns []string, depth int) error {
	for _, raw := range patterns {
		pattern, err := p.includePattern(raw)
		if err != nil {
			return err
		}
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return fmt.Errorf("invalid Include pattern: %s", raw)
		}
		slices.Sort(matches)
		for _, match := range matches {
			if hiddenByWildcard(pattern, match) {
				continue
			}
			if info, err := os.Stat(match); err != nil || !info.Mode().IsRegular() {
				continue
			}
			if err := p.parseFile(match, depth+1); err != nil {
				return err
			}
		}
	}
	p.matching = true
	return nil
}

func (p *parser) includePattern(raw string) (string, error) {
	// The home directory itself is a literal path, even if its name contains glob characters.
	home := globEscaper.Replace(p.home)
	pattern := filepath.FromSlash(expandHome(raw, home))
	if filepath.IsAbs(pattern) {
		return filepath.Clean(pattern), nil
	}
	if filepath.VolumeName(pattern) != "" || strings.HasPrefix(pattern, string(filepath.Separator)) {
		return filepath.Abs(pattern) // Windows path relative to a drive or its root.
	}
	return filepath.Join(home, ".ssh", pattern), nil
}

var globEscaper = strings.NewReplacer("[", "[[]", "*", "[*]", "?", "[?]")

// hiddenByWildcard reports whether a dotfile was only reached through a wildcard. Shell and OpenSSH
// globbing skip those (editor swap files, for example), but filepath.Glob does not.
func hiddenByWildcard(pattern, match string) bool {
	separator := string(filepath.Separator)
	patterns, names := strings.Split(pattern, separator), strings.Split(match, separator)
	if len(patterns) != len(names) {
		return false
	}
	for i, name := range names {
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(patterns[i], ".") {
			return true
		}
	}
	return false
}

func splitArgs(line string) ([]string, error) {
	var args []string
	for {
		arg, rest, err := nextArg(line)
		if err != nil || arg == nil {
			return args, err
		}
		args, line = append(args, *arg), rest
	}
}

// nextArg reads one argument with the OpenSSH quoting rules; it returns nil at the end of the line or
// at a comment. A backslash only escapes quotes, a backslash, or an unquoted space and is otherwise
// literal, so Windows paths need no quoting.
func nextArg(line string) (arg *string, rest string, err error) {
	line = strings.TrimLeft(line, " \t")
	if line == "" || line[0] == '#' {
		return nil, "", nil
	}
	var out strings.Builder
	quote := byte(0)
	i := 0
scan:
	for ; i < len(line); i++ {
		ch := line[i]
		switch {
		case ch == '\\':
			if i+1 < len(line) && (strings.IndexByte(`"'\`, line[i+1]) >= 0 || line[i+1] == ' ' && quote == 0) {
				i++
			}
			out.WriteByte(line[i])
		case quote == 0 && (ch == ' ' || ch == '\t'):
			break scan
		case quote == 0 && (ch == '"' || ch == '\''):
			quote = ch
		case quote != 0 && ch == quote:
			quote = 0
		default:
			out.WriteByte(ch)
		}
	}
	if quote != 0 {
		return nil, "", errors.New("unbalanced quotes")
	}
	text := out.String()
	return &text, line[i:], nil
}

var expandRE = regexp.MustCompile(`%.|\$\{.*?\}`)

// expand replaces %X tokens and ${VAR} references in a single pass, so substituted text is never
// expanded again.
func expand(value string, tokens map[byte]string) (string, error) {
	var failure error
	out := expandRE.ReplaceAllStringFunc(value, func(ref string) string {
		if name, ok := strings.CutPrefix(ref, "${"); ok {
			name = strings.TrimSuffix(name, "}")
			text, ok := os.LookupEnv(name)
			if !ok {
				failure = fmt.Errorf("environment variable %s is not set", name)
			}
			return text
		}
		text, ok := tokens[ref[1]]
		if !ok || len(ref) != 2 {
			failure = fmt.Errorf("unsupported token %s", ref)
		}
		return text
	})
	return out, failure
}

func (r *resolver) identityTokens(original string, endpoint Endpoint) map[byte]string {
	localHost, _ := os.Hostname() // Like OpenSSH, only %l, %L, and %C depend on it.
	host, port := strings.ToLower(endpoint.Host), strconv.Itoa(endpoint.Port)
	shortHost, _, _ := strings.Cut(localHost, ".")
	digest := sha1.Sum([]byte(localHost + host + port + endpoint.User))
	tokens := map[byte]string{
		'%': "%", 'h': host, 'n': original, 'p': port, 'r': endpoint.User, 'u': r.localUser,
		'l': localHost, 'L': shortHost, 'C': hex.EncodeToString(digest[:]), 'd': r.home,
	}
	if uid := os.Getuid(); uid >= 0 { // Windows has no numeric user ID.
		tokens['i'] = strconv.Itoa(uid)
	}
	return tokens
}
