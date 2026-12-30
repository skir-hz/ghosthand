// Package cli implements the ghosthand command line: it parses arguments, forwards project commands
// to the local daemon, and renders results as text or JSON. All output is UTF-8.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/version"
)

// Exit codes shared by all commands; exec and sudo also pass through the remote status 1-255.
const (
	exitOK          = 0
	exitFailure     = 1
	exitUsage       = 2
	exitInterrupted = 130
)

type globals struct {
	json       bool
	projectDir optString
	envFile    optString
}

type app struct {
	globals
	ctx    context.Context
	stdin  io.Reader
	out    *bufio.Writer
	errOut io.Writer
}

// Main runs one command and returns the process exit code. Cancelling ctx (Ctrl+C) aborts the
// request, which closes the daemon connection, and yields exit code 130.
func Main(ctx context.Context, args []string) int {
	return run(ctx, args, os.Stdin, os.Stdout, os.Stderr)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a := &app{ctx: ctx, stdin: stdin, out: bufio.NewWriter(stdout), errOut: stderr}
	defer func() { _ = a.out.Flush() }() // A closed stdout leaves nowhere to report the failure.

	rest := skipGlobals(args)
	if len(rest) > 0 && (rest[0] == "-V" || rest[0] == "--version") {
		return a.versionFlag(args[:len(args)-len(rest)], rest)
	}
	if len(rest) > 0 && rest[0] == "init" && len(rest) != len(args) {
		// init has its own target_dir; silently ignoring -C would write into the wrong directory.
		return a.fail(errs.New(errs.InvalidArgument,
			"Global options are not supported with init; use `ghosthand init <ssh|wsl> [target_dir]`"))
	}

	cmd, words, err := a.root().resolve(&a.globals, args)
	if errors.Is(err, errHelp) {
		a.printf("%s", cmd.help())
		return exitOK
	}
	if usage := (*usageError)(nil); errors.As(err, &usage) {
		name := strings.TrimSpace("ghosthand " + usage.cmd.name)
		a.eprintf("%s\n%s: error: %s\n", usage.cmd.usageLine(), name, usage.message)
		return exitUsage
	}
	if err := a.checkGlobals(cmd); err != nil {
		return a.fail(err)
	}
	code, err := cmd.run(words)
	if ctx.Err() != nil {
		return exitInterrupted
	}
	if err != nil {
		return a.fail(err)
	}
	return code
}

// skipGlobals drops leading global options, so -V and init are recognized behind them.
func skipGlobals(args []string) []string {
	for i := 0; i < len(args); i++ {
		token := args[i]
		switch {
		case token == "-C" || token == "--project-dir" || token == "--env-file":
			i++
		case token == "--json" || strings.HasPrefix(token, "--project-dir=") ||
			strings.HasPrefix(token, "--env-file=") || (strings.HasPrefix(token, "-C") && len(token) > 2):
		default:
			return args[i:]
		}
	}
	return nil
}

// versionFlag answers -V/--version without parsing commands or touching the daemon.
func (a *app) versionFlag(prefix, rest []string) int {
	var hasProject, hasEnv, unexpected bool
	var extras []string
	for i, token := range append(append([]string(nil), prefix...), rest[1:]...) {
		switch {
		case token == "--json":
			a.json = true
			continue
		case token == "-C" || token == "--project-dir" || strings.HasPrefix(token, "--project-dir=") ||
			(strings.HasPrefix(token, "-C") && len(token) > 2):
			hasProject = true
		case token == "--env-file" || strings.HasPrefix(token, "--env-file="):
			hasEnv = true
		}
		if i < len(prefix) {
			unexpected = true
		} else {
			extras = append(extras, token)
		}
	}
	switch {
	case hasProject || hasEnv || unexpected:
		label := "-C/--project-dir is"
		if hasProject && hasEnv {
			label = "-C/--project-dir and --env-file are"
		} else if hasEnv {
			label = "--env-file is"
		}
		return a.fail(errs.New(errs.InvalidArgument, label+" not supported with `-V/--version`"))
	case len(extras) > 0:
		return a.fail(errs.New(errs.InvalidArgument,
			fmt.Sprintf("Unexpected argument(s) after `%s`: %s", rest[0], strings.Join(extras, " "))))
	}
	if a.json {
		a.printValue(struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		}{"ghosthand", version.Version})
	} else {
		a.printf("ghosthand %s\n", version.Version)
	}
	return exitOK
}

func (a *app) checkGlobals(cmd *command) error {
	project, env := a.projectDir.isSet(), a.envFile.isSet()
	if !cmd.project {
		name, _, _ := strings.Cut(cmd.name, " ")
		switch {
		case project && env:
			return invalidf("-C/--project-dir and --env-file are not supported with `%s`", name)
		case project:
			return invalidf("-C/--project-dir is not supported with `%s`", name)
		case env:
			return invalidf("--env-file is not supported with `%s`", name)
		}
	}
	if project && env {
		return invalidf("-C/--project-dir and --env-file cannot be combined")
	}
	return nil
}

func invalidf(format string, args ...any) error {
	return errs.New(errs.InvalidArgument, fmt.Sprintf(format, args...))
}

// Output helpers. Stdout is buffered, so it is flushed before every stderr write to keep the order.

func (a *app) printf(format string, args ...any) { _, _ = fmt.Fprintf(a.out, format, args...) }

func (a *app) eprintf(format string, args ...any) {
	_ = a.out.Flush()
	_, _ = fmt.Fprintf(a.errOut, format, args...)
}

func withNewline(text string) string {
	if text == "" || strings.HasSuffix(text, "\n") {
		return text
	}
	return text + "\n"
}

// writeText prints remote text unchanged, only completing a missing final newline.
func (a *app) writeText(text string) { a.printf("%s", withNewline(text)) }

func indentJSON(raw []byte) string {
	var buf bytes.Buffer
	if json.Indent(&buf, raw, "", "  ") != nil {
		return string(raw)
	}
	return strings.TrimRight(buf.String(), "\n") + "\n"
}

func encodeJSON(value any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return []byte("null") // Only locally built plain values are encoded here.
	}
	return buf.Bytes()
}

// printJSON re-indents a daemon result, keeping its key order and number formatting.
func (a *app) printJSON(raw json.RawMessage) { a.printf("%s", indentJSON(raw)) }

func (a *app) printValue(value any) { a.printJSON(encodeJSON(value)) }

// fail reports a structured error on stderr and returns exit code 1.
func (a *app) fail(err error) int {
	structured, ok := errs.As(err)
	if !ok {
		structured = errs.New(errs.InternalError, err.Error())
	}
	if a.json {
		a.eprintf("%s", indentJSON(encodeJSON(structured)))
		return exitFailure
	}
	a.eprintf("ERROR [%s]: %s\n", structured.ErrorCode, structured.Message)
	for _, line := range errorDetails(structured) {
		a.eprintf("%s\n", line)
	}
	return exitFailure
}

// request resolves the selected project and sends one action, omitting nil parameters so the daemon
// applies its defaults.
func (a *app) request(action string, params map[string]any, onEvent func(map[string]any)) (json.RawMessage, error) {
	request := ipc.Request{Action: action, Params: map[string]any{}, Start: true, OnEvent: onEvent}
	for name, value := range params {
		if value != nil {
			request.Params[name] = value
		}
	}
	var err error
	if request.EnvFile, request.ProjectDir, err = a.selectProject(); err != nil {
		return nil, err
	}
	return request.Do(a.ctx)
}

// call sends an action and shows the result.
func (a *app) call(action string, params map[string]any, onEvent func(map[string]any), render func(result)) error {
	raw, err := a.request(action, params, onEvent)
	if err != nil {
		return err
	}
	a.show(raw, render)
	return nil
}

// show prints a result as JSON, or decodes it for text rendering.
func (a *app) show(raw json.RawMessage, render func(result)) {
	if a.json {
		a.printJSON(raw)
		return
	}
	render(ipc.DecodeObject(raw))
}

// selectProject returns either the env file or the project directory that the global options select.
func (a *app) selectProject() (envFile, projectDir string, err error) {
	if envFile, err = a.resolveEnvFile(); err == nil && envFile == "" {
		projectDir, err = a.resolveProjectDir()
	}
	return envFile, projectDir, err
}

func (a *app) resolveEnvFile() (string, error) {
	if !a.envFile.isSet() {
		return "", nil
	}
	raw := *a.envFile.value
	switch {
	case strings.ContainsRune(raw, 0):
		return "", invalidf("--env-file path must not contain NUL bytes")
	case pytext.Strip(raw) == "":
		return "", invalidf("--env-file path must not be empty")
	}
	resolved, err := config.ResolvePath(raw)
	if err != nil {
		return "", invalidf("Invalid --env-file path: %s", raw)
	}
	return resolved, nil
}

func (a *app) resolveProjectDir() (string, error) {
	raw := "."
	if a.projectDir.isSet() {
		raw = *a.projectDir.value
		switch {
		case strings.ContainsRune(raw, 0):
			return "", invalidf("-C/--project-dir must not contain NUL bytes")
		case pytext.Strip(raw) == "":
			return "", invalidf("-C/--project-dir must not be empty")
		}
	}
	resolved, err := config.ResolvePath(raw)
	if err != nil {
		return "", invalidf("Invalid -C/--project-dir path: %s", raw)
	}
	info, err := os.Stat(resolved)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", invalidf("Project directory does not exist: %s", resolved)
	case err != nil:
		return "", invalidf("Invalid -C/--project-dir path: %s", raw)
	case !info.IsDir():
		return "", invalidf("Project directory is not a directory: %s (use --env-file for an env file path)", resolved)
	}
	return resolved, nil
}

// resolveLocal turns a user-supplied local path argument into an absolute one.
func resolveLocal(name, raw string) (string, error) {
	switch {
	case strings.ContainsRune(raw, 0):
		return "", invalidf("%s must not contain NUL bytes", name)
	case pytext.Strip(raw) == "":
		return "", invalidf("%s must not be empty", name)
	}
	resolved, err := config.ResolvePath(raw)
	if err != nil {
		return "", invalidf("Invalid %s: %s", name, raw)
	}
	return resolved, nil
}

// now is a variable so rendering tests can fix job ages.
var now = time.Now
