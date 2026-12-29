// Package sshcfg resolves ~/.ssh/config host aliases with a deliberately small allowlist of directives.
//
// Only routing and identity directives are read, so the file can neither weaken host-key checks nor
// enable forwarding. Match and ProxyCommand are rejected because OpenSSH runs local commands for them.
package sshcfg

import (
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/skir-hz/ghosthand/internal/errs"
)

const defaultPort = 22

// Endpoint is one resolved SSH hop.
type Endpoint struct {
	Host string
	User string
	Port int
	// Keys lists the configured identity files. nil means none were configured, so the default keys and
	// the agent apply; empty but non-nil ("IdentityFile none") disables public-key authentication.
	Keys []string
}

// Resolution is a resolved alias with its explicit ProxyJump chain in connection order.
type Resolution struct {
	Target Endpoint
	Jumps  []Endpoint
	// ConfigFiles lists ~/.ssh/config and every Include file that was read, canonicalized and
	// deduplicated in read order, so callers can detect edits.
	ConfigFiles []string
}

var jumpRE = regexp.MustCompile(`^(?:([^@,:\s]+)@)?([\p{L}\p{N}_.-]+)(?::([0-9]+))?$`)

// ResolveAlias resolves alias through ~/.ssh/config. A non-empty user or non-nil port overrides the
// stanza. All failures are CONFIG_INVALID.
func ResolveAlias(alias, user string, port *int) (*Resolution, error) {
	resolution, err := resolveAlias(alias, user, port)
	if err != nil {
		if _, ok := errs.As(err); ok {
			return nil, err
		}
		return nil, errs.WithDetails(errs.ConfigInvalid, "Cannot load OpenSSH alias configuration",
			map[string]any{"reason": err.Error()})
	}
	return resolution, nil
}

func resolveAlias(alias, user string, port *int) (*Resolution, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	login, err := localUser()
	if err != nil {
		return nil, err
	}
	r := &resolver{home: home, localUser: login}
	target, chain, err := r.resolve(alias, user, port)
	if err != nil {
		return nil, err
	}
	out := &Resolution{Target: target}
	if chain != "" {
		for spec := range strings.SplitSeq(chain, ",") {
			match := jumpRE.FindStringSubmatch(spec)
			if match == nil {
				return nil, errs.New(errs.ConfigInvalid, "Expected ProxyJump [user@]alias[:port]")
			}
			var hopPort *int
			if match[3] != "" {
				number, err := strconv.Atoi(match[3])
				if err != nil {
					return nil, errPort()
				}
				hopPort = &number
			}
			hop, nested, err := r.resolve(match[2], match[1], hopPort)
			if err != nil {
				return nil, err
			}
			// Keeping the whole topology on the target prevents cycles and surprising extra hops.
			if nested != "" {
				return nil, errs.New(errs.ConfigInvalid, "List all ProxyJump hops on the target")
			}
			out.Jumps = append(out.Jumps, hop)
		}
	}
	out.ConfigFiles = r.files
	return out, nil
}

func errPort() error {
	return errs.New(errs.ConfigInvalid, "OpenSSH port must be between 1 and 65535")
}

// resolver carries the state shared by the target and its jump hops.
type resolver struct {
	home      string
	localUser string
	files     []string
}

// resolve reads the configuration for one host and returns its endpoint and raw ProxyJump value.
func (r *resolver) resolve(name, user string, port *int) (Endpoint, string, error) {
	p := &parser{resolver: r, host: name}
	if user != "" {
		p.user = &user
	}
	if port != nil {
		p.port = port
	}
	if err := p.parseFile(filepath.Join(r.home, ".ssh", "config"), 0); err != nil {
		return Endpoint{}, "", err
	}
	endpoint := Endpoint{Host: name, User: r.localUser, Port: defaultPort}
	if p.hostName != nil {
		endpoint.Host = *p.hostName
	}
	if p.user != nil && *p.user != "" {
		endpoint.User = *p.user
	}
	if p.port != nil {
		endpoint.Port = *p.port
	}
	if endpoint.Port < 1 || endpoint.Port > 65535 {
		return Endpoint{}, "", errPort()
	}
	if p.identities != nil {
		endpoint.Keys = make([]string, 0, len(p.identities))
		tokens := r.identityTokens(name, endpoint)
		for _, raw := range p.identities {
			key, err := expand(raw, tokens)
			if err != nil {
				return Endpoint{}, "", err
			}
			endpoint.Keys = append(endpoint.Keys, filepath.FromSlash(expandHome(key, r.home)))
		}
	}
	chain := ""
	if p.proxyJump != nil {
		chain = *p.proxyJump
	}
	return endpoint, chain, nil
}

// localUser follows Python getpass.getuser, which the baseline used for the default login name.
func localUser() (string, error) {
	for _, name := range []string{"LOGNAME", "USER", "LNAME", "USERNAME"} {
		if value := os.Getenv(name); value != "" {
			return value, nil
		}
	}
	current, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("cannot determine the local user name: %w", err)
	}
	// Windows reports DOMAIN\name.
	return current.Username[strings.LastIndexByte(current.Username, '\\')+1:], nil
}

func expandHome(p, home string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~"+string(filepath.Separator)) {
		return home + p[1:]
	}
	return p
}

// MatchPatterns reports whether a comma-separated OpenSSH pattern list matches any of the names: at
// least one positive pattern must match and no "!" pattern may. Matching ignores case; "*" and "?" are
// the only wildcards, so "[" and "]" are literal.
func MatchPatterns(list string, names ...string) bool {
	matched := false
	for pattern := range strings.SplitSeq(strings.ToLower(list), ",") {
		pattern, negated := strings.CutPrefix(pattern, "!")
		for _, name := range names {
			if !matchWildcard([]rune(pattern), []rune(strings.ToLower(name))) {
				continue
			}
			if negated {
				return false
			}
			matched = true
		}
	}
	return matched
}

// matchWildcard backtracks only to the last "*", so it needs at most len(pattern)*len(name) steps.
func matchWildcard(pattern, name []rune) bool {
	p, n, star, mark := 0, 0, -1, 0
	for n < len(name) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, n
			p++
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == name[n]):
			p++
			n++
		case star >= 0:
			mark++
			p, n = star+1, mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// canonical is best effort: a path that cannot be resolved stays usable as it is.
func canonical(p string) string {
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		resolved = p
	}
	return filepath.Clean(resolved)
}
