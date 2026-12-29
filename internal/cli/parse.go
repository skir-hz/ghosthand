package cli

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/pflag"

	"github.com/skir-hz/ghosthand/internal/pytext"
)

// command describes one node of the command tree. A node has either children or a run function.
type command struct {
	name        string // Full path without the program name, such as "job status".
	summary     string
	description string // Replaces summary in the command's own help.
	epilog      string
	// project commands accept -C/--project-dir and --env-file; others only --json.
	project bool
	// noGlobals removes even --json (init only).
	noGlobals   bool
	positionals []positional
	// remainder stops option parsing at the first word, which starts a remote command.
	remainder bool
	// literalValues lists text options whose value may start with "-" unless it names a known option.
	literalValues []string
	flags         func(*pflag.FlagSet)
	// exclusive groups allow at most one member; oneOf groups need exactly one.
	exclusive [][]string
	oneOf     [][]string
	required  []string
	run       func(words words) (int, error)
	children  []*command
}

type positional struct {
	name     string
	help     string
	optional bool
	repeated bool
	choices  []string
}

// words are the positional arguments of a command.
type words struct {
	list []string
	// dash is set when "--" was given, which counts as supplying command words even if none follow.
	dash bool
}

// usageError is a command-line syntax error, reported with the usage line and exit code 2.
type usageError struct {
	cmd     *command
	message string
}

func (e *usageError) Error() string { return e.message }

var errHelp = errors.New("help requested")

func (c *command) usagef(format string, args ...any) error {
	return &usageError{c, fmt.Sprintf(format, args...)}
}

// Values with Python int()/float() syntax, so "010" is ten and "0x10" is rejected.

type intValue int64

func (v *intValue) Set(text string) error {
	parsed, err := pytext.ParseInt(text)
	*v = intValue(parsed)
	return err
}
func (v *intValue) String() string { return strconv.FormatInt(int64(*v), 10) }
func (v *intValue) Type() string   { return "int" }

type optInt struct{ value *int64 }

func (v *optInt) Set(text string) error {
	parsed, err := pytext.ParseInt(text)
	v.value = &parsed
	return err
}
func (v *optInt) String() string { return "" }
func (v *optInt) Type() string   { return "int" }

type optFloat struct{ value *float64 }

func (v *optFloat) Set(text string) error {
	parsed, err := strconv.ParseFloat(pytext.Strip(text), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return fmt.Errorf("invalid float value: %s", pytext.Repr(text))
	}
	v.value = &parsed
	return nil
}
func (v *optFloat) String() string { return "" }
func (v *optFloat) Type() string   { return "float" }

type optString struct{ value *string }

func (v *optString) Set(text string) error { v.value = &text; return nil }
func (v *optString) String() string        { return "" }
func (v *optString) Type() string          { return "string" }

func (v *optString) isSet() bool { return v.value != nil }

type choiceValue struct {
	value   string
	allowed []string
}

func (v *choiceValue) Set(text string) error {
	if !slices.Contains(v.allowed, text) {
		return fmt.Errorf("invalid choice: %s (choose from %s)", pytext.Repr(text), strings.Join(v.allowed, ", "))
	}
	v.value = text
	return nil
}
func (v *choiceValue) String() string { return v.value }
func (v *choiceValue) Type() string   { return "string" }

func (c *command) newFlagSet(g *globals) *pflag.FlagSet {
	fs := pflag.NewFlagSet(c.name, pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.SortFlags = false
	fs.BoolP("help", "h", false, "show this help message and exit")
	if !c.noGlobals {
		fs.BoolVar(&g.json, "json", g.json, "print the raw structured JSON result")
	}
	if c.project {
		fs.VarP(&g.projectDir, "project-dir", "C", "local project `DIR`; .ghosthand.env is searched upward from it "+
			"(default: .; mutually exclusive with --env-file)")
		fs.Var(&g.envFile, "env-file", "explicit dotenv config file `PATH` to load (reads only this file without .env merge; "+
			"mutually exclusive with -C/--project-dir)")
	}
	if c.flags != nil {
		c.flags(fs)
	}
	return fs
}

var negativeNumberRE = regexp.MustCompile(`^-(?:[0-9]+|[0-9]*\.[0-9]+)$`)

// isWord reports whether an unrecognized dash token is still a plain word: a negative number or a
// phrase containing a space, neither of which can be an option.
func isWord(token string) bool {
	return !strings.HasPrefix(token, "-") || token == "-" || negativeNumberRE.MatchString(token) || strings.Contains(token, " ")
}

// parsedFlag is a recognized option token. needsValue means its value must be the next token.
type parsedFlag struct {
	flag       *pflag.Flag
	inline     bool
	needsValue bool
}

func isBool(flag *pflag.Flag) bool { return flag.Value.Type() == "bool" }

// parseFlagToken recognizes "--name", "--name=value", and short clusters such as "-Ei" or "-Cdir".
// It returns a nil flag for anything that is not an option of fs.
func (c *command) parseFlagToken(fs *pflag.FlagSet, token string) (parsedFlag, error) {
	if name, ok := strings.CutPrefix(token, "--"); ok {
		name, _, inline := strings.Cut(name, "=")
		flag := fs.Lookup(name)
		if flag == nil {
			return parsedFlag{}, nil
		}
		if inline && isBool(flag) {
			return parsedFlag{}, c.usagef("argument --%s: does not take a value", name)
		}
		return parsedFlag{flag, inline, !inline && flag.NoOptDefVal == ""}, nil
	}
	if len(token) < 2 || token[0] != '-' {
		return parsedFlag{}, nil
	}
	for i, letter := range token[1:] {
		var flag *pflag.Flag
		if letter < utf8.RuneSelf { // ShorthandLookup panics on longer names.
			flag = fs.ShorthandLookup(string(letter))
		}
		if flag == nil {
			if i == 0 {
				return parsedFlag{}, nil
			}
			return parsedFlag{}, c.usagef("unrecognized option -%c in %s", letter, token)
		}
		if last := i == len(token)-2; last || !isBool(flag) {
			return parsedFlag{flag, !last, last && !isBool(flag)}, nil
		}
	}
	return parsedFlag{}, nil
}

// isKnownOption reports whether token spells an option of fs exactly (ignoring "=value"). Glued
// -Cdir counts too, because it is a common way to select a project.
func isKnownOption(fs *pflag.FlagSet, token string) bool {
	name, _, _ := strings.Cut(token, "=")
	if long, ok := strings.CutPrefix(name, "--"); ok {
		return fs.Lookup(long) != nil
	}
	if strings.HasPrefix(token, "-C") && len(token) > 2 && fs.ShorthandLookup("C") != nil {
		return true
	}
	return len(name) == 2 && fs.ShorthandLookup(name[1:]) != nil
}

// acceptsValue guards against a forgotten value: pflag would swallow the following option instead.
// Text options listed in literalValues take any unknown dash token literally, for example a patch
// line starting with "-"; use --old=--new to pass a known option name.
func (c *command) acceptsValue(fs *pflag.FlagSet, flag *pflag.Flag, next string) bool {
	switch {
	case next == "--":
		return false
	case !strings.HasPrefix(next, "-") || next == "-":
		return true
	case slices.Contains(c.literalValues, flag.Name):
		return !isKnownOption(fs, next)
	}
	parsed, err := c.parseFlagToken(fs, next)
	return err == nil && parsed.flag == nil && isWord(next)
}

func flagLabel(flag *pflag.Flag) string {
	if flag.Shorthand != "" {
		return "-" + flag.Shorthand + "/--" + flag.Name
	}
	return "--" + flag.Name
}

// split separates option tokens from positional words so options may appear anywhere. With remainder
// set, it stops at the first word or "--" and returns the untouched tail.
func (c *command) split(fs *pflag.FlagSet, args []string) (flags, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		token := args[i]
		if token == "--" {
			if c.stopsAtWord() {
				return flags, args[i:], nil
			}
			return flags, append(rest, args[i+1:]...), nil
		}
		parsed, err := c.parseFlagToken(fs, token)
		switch {
		case err != nil:
			return nil, nil, err
		case parsed.flag == nil && !isWord(token):
			return nil, nil, c.usagef("unrecognized arguments: %s", token)
		case parsed.flag == nil && c.stopsAtWord():
			return flags, args[i:], nil
		case parsed.flag == nil:
			rest = append(rest, token)
			continue
		case parsed.flag.Name == "help":
			return nil, nil, errHelp
		}
		hasNext := i+1 < len(args)
		if parsed.needsValue {
			if !hasNext || !c.acceptsValue(fs, parsed.flag, args[i+1]) {
				return nil, nil, c.usagef("argument %s: expected one argument", flagLabel(parsed.flag))
			}
			flags = append(flags, token, args[i+1])
			i++
			continue
		}
		if !parsed.inline && !isBool(parsed.flag) && hasNext && c.acceptsValue(fs, parsed.flag, args[i+1]) {
			token += "=" + args[i+1] // pflag only takes the value of an optional-value flag inline.
			i++
		}
		flags = append(flags, token)
	}
	return flags, rest, nil
}

func (c *command) stopsAtWord() bool { return c.remainder || c.children != nil }

// parse applies options and returns the positional words after arity and group checks.
func (c *command) parse(g *globals, args []string) (words, error) {
	fs := c.newFlagSet(g)
	flags, rest, err := c.split(fs, args)
	if err != nil {
		return words{}, err
	}
	fs.SetInterspersed(!c.stopsAtWord())
	// Words such as "-1" need a "--" of our own, or pflag would parse them as options.
	guarded := !c.stopsAtWord() || len(rest) > 0 && rest[0] != "--" && strings.HasPrefix(rest[0], "-")
	if guarded {
		flags = append(flags, "--")
	}
	if err := fs.Parse(append(flags, rest...)); err != nil {
		return words{}, c.usagef("%v", err)
	}
	if fs.Changed("help") { // Inside a cluster such as "-hE".
		return words{}, errHelp
	}
	for _, group := range c.exclusive {
		if used := changed(fs, group); len(used) > 1 {
			return words{}, c.usagef("argument --%s: not allowed with argument --%s", used[1], used[0])
		}
	}
	for _, group := range c.oneOf {
		if used := changed(fs, group); len(used) > 1 {
			return words{}, c.usagef("argument --%s: not allowed with argument --%s", used[1], used[0])
		} else if len(used) == 0 {
			return words{}, c.usagef("one of the arguments --%s is required", strings.Join(group, " --"))
		}
	}
	for _, name := range c.required {
		if !fs.Changed(name) {
			return words{}, c.usagef("the following arguments are required: --%s", name)
		}
	}
	list := fs.Args()
	if c.stopsAtWord() {
		return words{list, !guarded && fs.ArgsLenAtDash() >= 0}, nil
	}
	return words{list, false}, c.checkPositionals(list)
}

func changed(fs *pflag.FlagSet, names []string) []string {
	var used []string
	for _, name := range names {
		if fs.Changed(name) {
			used = append(used, name)
		}
	}
	return used
}

func (c *command) checkPositionals(list []string) error {
	for i, p := range c.positionals {
		if i >= len(list) {
			if p.optional {
				return nil
			}
			return c.usagef("the following arguments are required: %s", p.name)
		}
		if p.choices != nil && !slices.Contains(p.choices, list[i]) {
			return c.usagef("argument %s: invalid choice: %s (choose from %s)",
				p.name, pytext.Repr(list[i]), strings.Join(p.choices, ", "))
		}
		if p.repeated {
			return nil
		}
	}
	if extra := list[len(c.positionals):]; len(extra) > 0 {
		return c.usagef("unrecognized arguments: %s", strings.Join(extra, " "))
	}
	return nil
}

// resolve walks from c to the selected leaf command and parses its arguments.
func (c *command) resolve(g *globals, args []string) (*command, words, error) {
	parsed, err := c.parse(g, args)
	if err != nil {
		if errors.Is(err, errHelp) {
			return c, words{}, errHelp
		}
		return nil, words{}, err
	}
	if c.children == nil {
		return c, parsed, nil
	}
	if len(parsed.list) == 0 && !parsed.dash {
		return nil, words{}, c.usagef("the following arguments are required: <command>")
	}
	if !parsed.dash {
		for _, child := range c.children {
			if child.name == strings.TrimSpace(c.name+" "+parsed.list[0]) {
				return child.resolve(g, parsed.list[1:])
			}
		}
	}
	names := make([]string, len(c.children))
	for i, child := range c.children {
		names[i] = child.shortName()
	}
	choice := "--"
	if !parsed.dash {
		choice = parsed.list[0]
	}
	return nil, words{}, c.usagef("argument <command>: invalid choice: %s (choose from %s)",
		pytext.Repr(choice), strings.Join(names, ", "))
}

func (c *command) shortName() string { return c.name[strings.LastIndexByte(c.name, ' ')+1:] }

func (c *command) usageLine() string {
	parts := []string{"usage: ghosthand"}
	if c.name != "" {
		parts = append(parts, c.name)
	}
	parts = append(parts, "[options]")
	if c.children != nil {
		parts = append(parts, "<command> ...")
	}
	for _, p := range c.positionals {
		label := p.name
		if p.choices != nil {
			label = "{" + strings.Join(p.choices, ",") + "}"
		}
		if p.repeated {
			label += " ..."
		}
		if p.optional {
			label = "[" + label + "]"
		}
		parts = append(parts, label)
	}
	return strings.Join(parts, " ")
}

func (c *command) help() string {
	var b strings.Builder
	b.WriteString(c.usageLine() + "\n\n")
	if c.description != "" {
		b.WriteString(c.description + "\n")
	} else {
		b.WriteString(c.summary + "\n")
	}
	if c.children != nil {
		b.WriteString("\ncommands:\n")
		for _, child := range c.children {
			fmt.Fprintf(&b, "  %-10s %s\n", child.shortName(), child.summary)
		}
	}
	if len(c.positionals) > 0 {
		b.WriteString("\npositional arguments:\n")
		for _, p := range c.positionals {
			fmt.Fprintf(&b, "  %-12s %s\n", p.name, p.help)
		}
	}
	// Switches take no value here, so blank out the placeholder pflag adds, keeping the columns aligned.
	const placeholder = "[=true|false]"
	usages := strings.ReplaceAll(c.newFlagSet(&globals{}).FlagUsages(), placeholder, strings.Repeat(" ", len(placeholder)))
	b.WriteString("\noptions:\n" + usages)
	if c.epilog != "" {
		b.WriteString("\n" + c.epilog + "\n")
	}
	return b.String()
}
