package cli

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/pflag"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/ops"
	"github.com/skir-hz/ghosthand/internal/pytext"
	"github.com/skir-hz/ghosthand/internal/unifieddiff"
)

const (
	remotePathHelp = "relative to REMOTE_PROJECT_ROOT or an absolute POSIX path unless restricted by config"
	limitHelp      = "SSH_MAX_OUTPUT_CHARS, default 12000; explicit override up to max(SSH_MAX_OUTPUT_CHARS, 200000), clamped with notice if exceeded"
	pageLimitHelp  = "min(8000, SSH_MAX_OUTPUT_CHARS), default 8000; explicit override up to max(SSH_MAX_OUTPUT_CHARS, 200000), clamped with notice if exceeded"
)

func (a *app) root() *command {
	return &command{
		project: true,
		summary: "Operate a remote SSH / local WSL project configured by .ghosthand.env through a background session daemon.",
		epilog:  "Run `ghosthand <command> --help` for command options.",
		flags: func(fs *pflag.FlagSet) {
			// Handled before parsing; registered so it appears in --help.
			fs.BoolP("version", "V", false, "print ghosthand version and exit")
		},
		children: []*command{
			a.infoCommand(), a.lsCommand(), a.statCommand(), a.searchCommand(), a.readCommand(), a.writeCommand(),
			a.patchCommand(), a.pullCommand(), a.pushCommand(), a.syncCommand(), a.execCommand(), a.outputCommand(),
			a.jobCommand(), a.sudoCommand(),
			a.initCommand(), a.daemonCommand(), a.installCommand(), a.uninstallCommand(), a.skillCommand(),
			a.configCommand(), a.versionCommand(), a.updateCommand(),
		},
	}
}

// Nil-able parameter helpers: a nil interface is dropped from the request.

func (v *optInt) param() any {
	if v.value == nil {
		return nil
	}
	return *v.value
}

func (v *optInt) pointer() *int {
	if v.value == nil {
		return nil
	}
	n := int(*v.value)
	return &n
}

func (v *optString) param() any {
	if v.value == nil {
		return nil
	}
	return *v.value
}

func listParam(items []string) any {
	if items == nil {
		return nil
	}
	return items
}

func (a *app) infoCommand() *command {
	return &command{
		name: "info", project: true, summary: "Show remote host, user, root, and toolchain overview",
		run: func(words) (int, error) { return exitOK, a.call("info", nil, nil, a.renderInfo) },
	}
}

func (a *app) lsCommand() *command {
	maxEntries := intValue(100)
	return &command{
		name: "ls", project: true, summary: "List a remote directory",
		positionals: []positional{{name: "path", optional: true, help: "remote directory: " + remotePathHelp + " (default: .)"}},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&maxEntries, "max-entries", "return at most `N` entries, 1-500")
		},
		run: func(w words) (int, error) {
			path := "."
			if len(w.list) > 0 {
				path = w.list[0]
			}
			return exitOK, a.call("ls", map[string]any{"rel_path": path, "max_entries": maxEntries}, nil,
				func(r result) { a.renderList(r, int64(maxEntries)) })
		},
	}
}

func (a *app) statCommand() *command {
	var noSHA bool
	return &command{
		name: "stat", project: true, summary: "Show metadata (and optional SHA-256) for a remote path",
		positionals: []positional{{name: "path", help: "remote path: " + remotePathHelp}},
		flags: func(fs *pflag.FlagSet) {
			fs.BoolVar(&noSHA, "no-sha256", false, "skip computing SHA-256 for regular files")
		},
		run: func(w words) (int, error) {
			return exitOK, a.call("stat", map[string]any{"rel_path": w.list[0], "include_sha256": !noSHA}, nil, a.renderStat)
		},
	}
}

func (a *app) searchCommand() *command {
	var (
		pattern                   optString
		maxResults                = intValue(50)
		hidden, regex, ignoreCase bool
		globs                     []string
	)
	return &command{
		name: "search", project: true, summary: "Search text with rg / git grep",
		positionals: []positional{
			{name: "pattern", optional: true, help: "literal text (or regex with -E/--regex) to search for (omit when using -e/--pattern)"},
			{name: "sub_path", optional: true, repeated: true, help: "zero or more remote files or directories to search within (default: .)"},
		},
		literalValues: []string{"pattern", "glob"},
		flags: func(fs *pflag.FlagSet) {
			fs.VarP(&pattern, "pattern", "e", "literal text (or regex with -E/--regex) to search for; accepts a leading-dash `PATTERN`")
			fs.Var(&maxResults, "max-results", "return at most `N` matches")
			fs.BoolVar(&hidden, "include-hidden", false, "include hidden files and directories (auto-enabled when sub_path is hidden)")
			fs.BoolVarP(&regex, "regex", "E", false, "interpret pattern as a regular expression")
			fs.BoolVarP(&ignoreCase, "ignore-case", "i", false, "case-insensitive search")
			fs.StringArrayVarP(&globs, "glob", "g", nil, "filter files by `GLOB`; repeatable, prefix with ! to exclude")
		},
		run: func(w words) (int, error) {
			paths := w.list
			if !pattern.isSet() {
				if len(paths) == 0 {
					return 0, invalidf("Provide a search pattern (positional or via -e/--pattern)")
				}
				pattern.value, paths = &paths[0], paths[1:]
			}
			params := map[string]any{
				"pattern": *pattern.value, "max_results": maxResults, "include_hidden": hidden,
				"regex": regex, "ignore_case": ignoreCase, "globs": listParam(globs),
			}
			switch len(paths) {
			case 0:
				params["sub_path"] = "."
			case 1:
				params["sub_path"] = paths[0]
			default:
				params["paths"] = paths
			}
			raw, err := a.request("search", params, nil)
			if err != nil {
				return 0, err
			}
			r := result(ipc.DecodeObject(raw))
			if a.json {
				a.printJSON(raw)
			} else {
				a.renderSearch(r, int64(maxResults))
			}
			if !searchOK(r) {
				return exitFailure, nil
			}
			return exitOK, nil
		},
	}
}

func (a *app) readCommand() *command {
	var (
		start, end, maxChars, tailLines, tailBytes optInt
		lineNumbers                                bool
	)
	tooSmall := func(v optInt, limit int64) bool { return v.value != nil && *v.value < limit }
	return &command{
		name: "read", project: true,
		summary: "Read one or more UTF-8 files (line range with full-file sha256), or the tail of a single file",
		positionals: []positional{{name: "path", repeated: true,
			help: "remote file path(s): " + remotePathHelp + " (up to 20 files per batch)"}},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&start, "start-line", "1-based start line `N` inclusive (default: 1; not with --tail-lines/--tail-bytes)")
			fs.Var(&end, "end-line", "end line `N` inclusive, may exceed the file length (default: start_line + 199, regardless of --max-chars; not with --tail-lines/--tail-bytes)")
			fs.Var(&maxChars, "max-chars", "character budget `N` >= 100 for single-file or multi-file reads; does not widen the line range, see --end-line (default: "+limitHelp+")")
			fs.Var(&tailLines, "tail-lines", "read the last `N` lines of a single file (bypasses the 32 MiB limit; not with --tail-bytes/--start-line/--end-line/-n)")
			fs.Var(&tailBytes, "tail-bytes", "read the last `N` bytes of a single file, up to 4 MiB (bypasses the 32 MiB limit; not with --tail-lines/--start-line/--end-line/-n)")
			fs.BoolVarP(&lineNumbers, "line-numbers", "n", false, "prefix each line with its 1-based line number (text output; line-range mode only)")
		},
		run: func(w words) (int, error) {
			tail := tailLines.value != nil || tailBytes.value != nil
			if len(w.list) > 1 && tail {
				return 0, invalidf("--tail-lines/--tail-bytes only supports a single file path")
			}
			if tooSmall(maxChars, 100) {
				return 0, invalidf("--max-chars must be >= 100")
			}
			requested := lineRange{start: 1, end: end.value, lineNumbers: lineNumbers, batch: len(w.list) > 1}
			if start.value != nil {
				requested.start = *start.value
			}
			if len(w.list) > 1 {
				return a.readBatch(w.list, start, requested, maxChars)
			}
			params := map[string]any{"rel_path": w.list[0], "max_chars": maxChars.param()}
			if !tail {
				params["start_line"], params["end_line"] = requested.start, end.param()
				return exitOK, a.call("read", params, nil, func(r result) { a.renderRange(r, requested, budgetOf(r), true) })
			}
			switch {
			case tailLines.value != nil && tailBytes.value != nil:
				return 0, invalidf("--tail-lines and --tail-bytes are mutually exclusive")
			case start.value != nil || end.value != nil || lineNumbers:
				return 0, invalidf("--tail-lines/--tail-bytes cannot be combined with --start-line, --end-line, or -n/--line-numbers")
			case tooSmall(tailLines, 1):
				return 0, invalidf("--tail-lines must be >= 1")
			case tooSmall(tailBytes, 1):
				return 0, invalidf("--tail-bytes must be >= 1")
			}
			params["tail_lines"], params["tail_bytes"] = tailLines.param(), tailBytes.param()
			return exitOK, a.call("read", params, nil, a.renderTail)
		},
	}
}

// readBatch reads several files under one shared character budget; any failed file yields exit code 1.
func (a *app) readBatch(paths []string, start optInt, requested lineRange, maxChars optInt) (int, error) {
	files := make([]map[string]any, len(paths))
	for i, path := range paths {
		files[i] = map[string]any{"path": path}
		if start.value != nil {
			files[i]["start_line"] = *start.value
		}
		if requested.end != nil {
			files[i]["end_line"] = *requested.end
		}
	}
	raw, err := a.request("read_files", map[string]any{"files": files, "max_chars": maxChars.param()}, nil)
	if err != nil {
		return 0, err
	}
	r := result(ipc.DecodeObject(raw))
	if a.json {
		a.printJSON(raw)
	} else {
		a.renderBatchRead(r, requested)
	}
	if r.count("failed") != 0 {
		return exitFailure, nil
	}
	return exitOK, nil
}

func (a *app) writeCommand() *command {
	var (
		stdin, stdinB64, createOnly bool
		fromFile, content, sha256   optString
	)
	return &command{
		name: "write", project: true, summary: "Atomically write a whole UTF-8 file",
		positionals:   []positional{{name: "path", help: "remote file path: " + remotePathHelp}},
		literalValues: []string{"content"},
		oneOf:         [][]string{{"stdin", "stdin-b64", "from-file", "content"}},
		exclusive:     [][]string{{"sha256", "create-only"}},
		flags: func(fs *pflag.FlagSet) {
			fs.BoolVar(&stdin, "stdin", false, "read content from stdin")
			fs.BoolVar(&stdinB64, "stdin-b64", false, "read ASCII Base64-encoded UTF-8 content from stdin (exact bytes)")
			fs.Var(&fromFile, "from-file", "read content from a local file at `LOCAL_PATH`")
			fs.Var(&content, "content", "inline `TEXT` content (short text only)")
			fs.Var(&sha256, "sha256", "expected current `SHA256` (optimistic lock)")
			fs.BoolVar(&createOnly, "create-only", false, "fail if the file exists")
		},
		run: func(w words) (int, error) {
			var body string
			var err error
			switch {
			case stdin:
				body, err = a.stdinText()
			case stdinB64:
				body, err = a.stdinBase64(false)
			case fromFile.isSet():
				body, err = readLocalText(*fromFile.value, false)
			default:
				body = *content.value
			}
			if err != nil {
				return 0, err
			}
			return exitOK, a.call("write", map[string]any{
				"rel_path": w.list[0], "content": body, "expected_sha256": sha256.param(), "create_only": createOnly,
			}, nil, a.renderUpdate)
		},
	}
}

type patchOptions struct {
	sha256, editsFile, old, oldB64, new, newB64 optString
	stdin, stdinB64, remove, unified            bool
}

func (a *app) patchCommand() *command {
	var o patchOptions
	return &command{
		name: "patch", project: true, summary: "Apply exact unique text replacements",
		positionals:   []positional{{name: "path", help: "remote file path: " + remotePathHelp}},
		literalValues: []string{"old", "new"},
		required:      []string{"sha256"},
		oneOf:         [][]string{{"stdin", "stdin-b64", "edits-file", "old", "old-b64"}},
		exclusive:     [][]string{{"new", "new-b64", "delete"}},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&o.sha256, "sha256", "current `SHA256` from ghosthand read (required)")
			fs.BoolVar(&o.stdin, "stdin", false, "read a JSON edits array (or unified diff with --unified) from stdin")
			fs.BoolVar(&o.stdinB64, "stdin-b64", false, "read an ASCII Base64-encoded UTF-8 JSON edits array (or unified diff with --unified) from stdin")
			fs.Var(&o.editsFile, "edits-file", "read a JSON edits array (or unified diff with --unified) from a local file at `LOCAL_PATH`")
			fs.Var(&o.old, "old", "single edit: exact `TEXT` to replace (with --new, --new-b64, or --delete)")
			fs.Var(&o.oldB64, "old-b64", "single edit: inline ASCII `BASE64` of the exact UTF-8 text to replace (with --new, --new-b64, or --delete)")
			fs.Var(&o.new, "new", "single edit: replacement `TEXT`")
			fs.Var(&o.newB64, "new-b64", "single edit: inline ASCII `BASE64` of the UTF-8 replacement text")
			fs.BoolVar(&o.remove, "delete", false, "single edit: delete --old/--old-b64 text (equivalent to --new '')")
			fs.BoolVar(&o.unified, "unified", false, "parse --stdin/--stdin-b64/--edits-file input as a single-file unified diff instead of JSON "+
				"(normalizes input CRLF to LF and matches LF remote files; for remote CRLF files, use JSON edits or --old-b64/--new-b64)")
		},
		run: func(w words) (int, error) {
			edits, err := a.patchEdits(&o)
			if err != nil {
				return 0, err
			}
			return exitOK, a.call("patch", map[string]any{
				"rel_path": w.list[0], "edits": edits, "expected_sha256": *o.sha256.value,
			}, nil, func(r result) {
				a.renderUpdate(r)
				diff, _ := r["diff"].(string)
				a.writeText(diff)
				if truthy(r["diff_truncated"]) {
					a.printf("[diff truncated]\n")
				}
			})
		},
	}
}

func (a *app) patchEdits(o *patchOptions) (any, error) {
	hasOld := o.old.isSet() || o.oldB64.isSet()
	hasNew := o.remove || o.new.isSet() || o.newB64.isSet()
	switch {
	case o.unified && (hasOld || hasNew):
		return nil, invalidf("--unified cannot be combined with --old, --old-b64, --new, --new-b64, or --delete")
	case hasOld && !hasNew:
		return nil, invalidf("--old/--old-b64 requires --new, --new-b64, or --delete")
	case hasOld:
		return singleEdit(o)
	case o.new.isSet():
		return nil, invalidf("--new requires --old or --old-b64")
	case o.newB64.isSet():
		return nil, invalidf("--new-b64 requires --old or --old-b64")
	case o.remove:
		return nil, invalidf("--delete requires --old or --old-b64")
	}
	var source string
	var err error
	switch {
	case o.stdin:
		source, err = a.stdinText()
	case o.stdinB64:
		source, err = a.stdinBase64(true)
	default:
		source, err = readLocalText(*o.editsFile.value, true)
	}
	if err != nil {
		return nil, err
	}
	if o.unified {
		return unifieddiff.Parse(source)
	}
	// The daemon validates the elements; keep them raw so nothing is lost on the way.
	var edits []json.RawMessage
	if json.Unmarshal([]byte(source), &edits) != nil || edits == nil {
		return nil, invalidf(`Edits must be a JSON array of {"old_text": ..., "new_text": ...} objects`)
	}
	return edits, nil
}

func singleEdit(o *patchOptions) (any, error) {
	decode := func(plain, encoded optString, source string) (string, error) {
		if encoded.isSet() {
			return decodeBase64Text(*encoded.value, source, false)
		}
		return *plain.value, nil
	}
	oldText, err := decode(o.old, o.oldB64, "--old-b64")
	if err != nil {
		return nil, err
	}
	newText := ""
	if !o.remove {
		if newText, err = decode(o.new, o.newB64, "--new-b64"); err != nil {
			return nil, err
		}
	}
	return []unifieddiff.Edit{{OldText: oldText, NewText: newText}}, nil
}

func (p *progressFlags) register(fs *pflag.FlagSet) {
	fs.BoolVar(&p.always, "progress", false, "always print periodic progress heartbeats to stderr (text mode)")
	fs.BoolVar(&p.never, "no-progress", false, "suppress progress heartbeats on stderr")
}

var progressGroup = []string{"progress", "no-progress"}

func (a *app) pullCommand() *command {
	var force bool
	var progress progressFlags
	return &command{
		name: "pull", project: true, summary: "Download a remote file atomically to local disk",
		positionals: []positional{
			{name: "remote_path", help: "remote file path: " + remotePathHelp},
			{name: "local_path", optional: true, help: "local file or directory destination (default: current directory)"},
		},
		exclusive: [][]string{progressGroup},
		flags: func(fs *pflag.FlagSet) {
			fs.BoolVar(&force, "force", false, "overwrite an existing local destination file")
			progress.register(fs)
		},
		run: func(w words) (int, error) {
			local := "."
			if len(w.list) > 1 {
				local = w.list[1]
			}
			destination, err := resolveDestination(local)
			if err != nil {
				return 0, err
			}
			return exitOK, a.call("pull", map[string]any{"rel_path": w.list[0], "local_path": destination, "force": force},
				a.transferEvents(&progress), func(r result) {
					a.printf("ok path=%s local_path=%s bytes_transferred=%s sha256=%s\n",
						r.str("path"), r.str("local_path"), r.str("bytes_transferred"), r.str("sha256"))
				})
		},
	}
}

// resolveDestination keeps a final symlink unresolved, even a looping one, so the daemon can refuse to
// write through it.
func resolveDestination(raw string) (string, error) {
	link := strings.TrimRight(raw, `/`+string(filepath.Separator)) // A trailing separator would follow the link.
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return resolveLocal("local_path", raw)
	}
	dir, name := filepath.Split(link)
	parent, err := config.ResolvePath(dir)
	if err != nil {
		return "", invalidf("Invalid local_path: %s", raw)
	}
	return filepath.Join(parent, name), nil
}

// parseMode parses an octal permission string such as 0644, 755, or 0o644.
func parseMode(mode optString) (any, error) {
	if !mode.isSet() {
		return nil, nil
	}
	raw := *mode.value
	digits := pytext.Strip(raw)
	if strings.HasPrefix(digits, "0o") || strings.HasPrefix(digits, "0O") {
		digits = digits[2:]
	}
	if digits == "" || strings.Trim(digits, "01234567") != "" {
		return nil, invalidf("Invalid octal mode %s (expected e.g. 0644 or 755)", pytext.Repr(raw))
	}
	value, err := strconv.ParseUint(digits, 8, 32)
	if err != nil || value > 0o7777 {
		return nil, invalidf("Mode %s is out of range (expected 0000..7777)", pytext.Repr(raw))
	}
	return value, nil
}

func (a *app) pushCommand() *command {
	var (
		sha256, mode      optString
		createOnly, force bool
		progress          progressFlags
	)
	return &command{
		name: "push", project: true, summary: "Upload a local file atomically to the remote project",
		positionals: []positional{
			{name: "local_path", help: "local source file path"},
			{name: "remote_path", help: "remote file path: " + remotePathHelp},
		},
		exclusive: [][]string{{"sha256", "create-only", "force"}, progressGroup},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&sha256, "sha256", "expected current `SHA256` (optimistic lock)")
			fs.BoolVar(&createOnly, "create-only", false, "fail if the file exists")
			fs.BoolVar(&force, "force", false, "explicitly overwrite an existing remote regular file (default behavior; "+
				"mutually exclusive with --sha256 and --create-only)")
			fs.Var(&mode, "mode", "explicit remote file permissions in `OCTAL`, e.g. 0644 or 755")
			progress.register(fs)
		},
		run: func(w words) (int, error) {
			local, err := resolveLocal("local_path", w.list[0])
			if err != nil {
				return 0, err
			}
			permissions, err := parseMode(mode)
			if err != nil {
				return 0, err
			}
			return exitOK, a.call("push", map[string]any{
				"local_path": local, "rel_path": w.list[1], "expected_sha256": sha256.param(),
				"create_only": createOnly, "mode": permissions,
			}, a.transferEvents(&progress), func(r result) {
				a.printf("ok local_path=%s path=%s bytes_transferred=%s sha256=%s atomic_method=%s\n",
					r.str("local_path"), r.str("path"), r.str("bytes_transferred"), r.str("sha256"), r.str("atomic_method"))
			})
		},
	}
}

func (a *app) syncCommand() *command {
	var (
		remove, dryRun bool
		excludes       []string
		chown, mode    optString
		concurrency    = intValue(4)
		progress       progressFlags
	)
	return &command{
		name: "sync", project: true, summary: "Incrementally sync a local directory to a remote directory",
		description: "Incrementally sync a local directory to a remote directory in three guaranteed phases: " +
			"created -> updated -> deleted (new files are atomically committed before existing files are overwritten, " +
			"and obsolete files are deleted last, except case-colliding obsolete filenames removed pre-upload when --delete is enabled).",
		positionals: []positional{
			{name: "local_dir", help: "local source directory path"},
			{name: "remote_dir", help: "remote destination directory: " + remotePathHelp},
		},
		exclusive: [][]string{progressGroup},
		flags: func(fs *pflag.FlagSet) {
			fs.BoolVar(&remove, "delete", false, "delete remote files not present locally (excluded patterns are preserved)")
			fs.BoolVar(&dryRun, "dry-run", false, "preview planned changes without modifying remote files")
			fs.StringArrayVar(&excludes, "exclude", nil, "exclude files/directories matching `GLOB` (repeatable, e.g. '*.map', 'node_modules')")
			fs.Var(&chown, "chown", "change `OWNER` of synced files/directories (USER, USER:GROUP, USER:, or :GROUP; never follows symlinks)")
			fs.Var(&mode, "mode", "explicit remote permissions in `OCTAL` for uploaded files, e.g. 0644 or 755")
			fs.Var(&concurrency, "concurrency", "bounded SFTP fallback and delete concurrency `N`, range 1..16")
			progress.register(fs)
		},
		run: func(w words) (int, error) {
			local, err := resolveLocal("local_dir", w.list[0])
			if err != nil {
				return 0, err
			}
			if concurrency < 1 || concurrency > 16 {
				return 0, invalidf("concurrency must be an integer between 1 and 16")
			}
			permissions, err := parseMode(mode)
			if err != nil {
				return 0, err
			}
			return exitOK, a.call("sync", map[string]any{
				"local_dir": local, "rel_path": w.list[1], "delete": remove, "dry_run": dryRun,
				"excludes": listParam(excludes), "chown": chown.param(), "mode": permissions, "concurrency": concurrency,
			}, a.transferEvents(&progress), a.renderSync)
		},
	}
}

func (input *commandInput) register(fs *pflag.FlagSet) {
	fs.BoolVar(&input.stdin, "stdin", false, "read the shell command from stdin (pure ASCII or PowerShell 7 pwsh can pipe directly; "+
		"use --stdin-b64 for non-ASCII in Windows PowerShell 5.1)")
	fs.BoolVar(&input.stdinB64, "stdin-b64", false, "read an ASCII Base64-encoded UTF-8 shell command from stdin")
	fs.Var(&input.commandB64, "command-b64", "inline ASCII `BASE64`-encoded UTF-8 shell command")
	fs.Var(&input.fromFile, "from-file", "read the shell command/script from a local UTF-8 file at `LOCAL_PATH`")
	fs.BoolVar(&input.argv, "argv", false, "POSIX-quote trailing words as an argv vector (even a single word)")
	fs.BoolVar(&input.shell, "shell", false, "join trailing words with spaces for remote shell parsing")
	registerCWD(fs, &input.cwd)
}

func registerCWD(fs *pflag.FlagSet, cwd *string) {
	fs.StringVar(cwd, "cwd", ".", "remote working `DIR`: "+remotePathHelp)
}

var commandWord = positional{name: "command", optional: true, repeated: true,
	help: "command (put options before it; 1 word runs as a shell string, 2+ words are POSIX-quoted as argv unless --shell is set)"}

func (a *app) execCommand() *command {
	var (
		input                          commandInput
		timeout                        = intValue(30)
		maxOutput                      optInt
		mergeStderr, dataPipe, dataB64 bool
		data, dataFile                 optString
	)
	return &command{
		name: "exec", project: true, summary: "Run a non-interactive shell command",
		epilog: "PowerShell tip: pure ASCII commands (including $, {{...}}, quotes, pipes) and PowerShell 7 (pwsh) can pipe " +
			"directly via --stdin; use --stdin-b64 or --command-b64 for non-ASCII commands in Windows PowerShell 5.1. " +
			"To feed stdin data into a command (e.g. python3 -), use --input-stdin-b64, --input-stdin, --input-file, or --input.",
		positionals:   []positional{commandWord},
		remainder:     true,
		literalValues: []string{"input"},
		exclusive:     [][]string{{"input", "input-stdin", "input-stdin-b64", "input-file"}, commandInputModes},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&timeout, "timeout", "timeout in `SECONDS`")
			fs.Var(&maxOutput, "max-output-chars", "per-stream preview cap `N` >= 100 (default: "+limitHelp+")")
			fs.BoolVar(&mergeStderr, "merge-stderr", false, "merge remote stderr into stdout chronologically (2>&1)")
			fs.Var(&data, "input", "inline UTF-8 `TEXT` as stdin data for the remote command")
			fs.BoolVar(&dataPipe, "input-stdin", false, "read UTF-8 stdin data for the remote command from local stdin")
			fs.BoolVar(&dataB64, "input-stdin-b64", false, "read ASCII Base64-encoded UTF-8 stdin data for the remote command from local stdin (exact bytes)")
			fs.Var(&dataFile, "input-file", "read UTF-8 stdin data for the remote command from a local file at `LOCAL_PATH`")
			input.register(fs)
		},
		run: func(w words) (int, error) {
			if (input.stdin || input.stdinB64) && (dataPipe || dataB64) {
				return 0, invalidf("Cannot read both the command and --input-stdin/--input-stdin-b64 from local stdin")
			}
			line, err := a.commandText(&input, w, true)
			if err != nil {
				return 0, err
			}
			params := map[string]any{
				"command": line, "cwd": input.cwd, "timeout": timeout, "max_output_chars": maxOutput.param(),
			}
			if mergeStderr {
				params["merge_stderr"] = true
			}
			var stdin string
			switch {
			case data.isSet():
				stdin = *data.value
			case dataPipe:
				stdin, err = a.stdinText()
			case dataB64:
				stdin, err = a.stdinBase64(false)
			case dataFile.isSet():
				stdin, err = readLocalText(*dataFile.value, false)
			}
			if err != nil {
				return 0, err
			}
			if data.isSet() || dataPipe || dataB64 || dataFile.isSet() {
				params["stdin"] = stdin // Empty input still gives the command a closed pipe.
			}
			return a.runRemote("exec", params, nil)
		},
	}
}

// runRemote sends exec or sudo and passes the remote exit status through.
func (a *app) runRemote(action string, params map[string]any, onEvent func(map[string]any)) (int, error) {
	raw, err := a.request(action, params, onEvent)
	if err != nil {
		return 0, err
	}
	r := result(ipc.DecodeObject(raw))
	if a.json {
		a.printJSON(raw)
	} else {
		a.renderExec(r)
	}
	return remoteExit(r), nil
}

func (a *app) sudoCommand() *command {
	var cwd string
	timeout := intValue(30)
	return &command{
		name: "sudo", project: true, summary: "Run one command as root after desktop approval",
		positionals: []positional{{name: "argv", repeated: true, help: "-- /abs/path [args...]"}},
		remainder:   true,
		flags: func(fs *pflag.FlagSet) {
			registerCWD(fs, &cwd)
			fs.Var(&timeout, "timeout", "timeout in `SECONDS`")
		},
		run: func(w words) (int, error) {
			if len(w.list) == 0 {
				return 0, invalidf("Usage: ghosthand sudo [--cwd .] -- /abs/path [args...]")
			}
			// Approval notices would corrupt a JSON-only consumer, so --json does not subscribe to them.
			var onEvent func(map[string]any)
			if !a.json {
				onEvent = a.printSudoEvent
			}
			return a.runRemote("sudo", map[string]any{"argv": w.list, "cwd": cwd, "timeout": timeout}, onEvent)
		},
	}
}

func (a *app) outputCommand() *command {
	var (
		stream      = choiceValue{"stdout", []string{"stdout", "stderr"}}
		offset      intValue
		length      optInt
		omittedOnly bool
	)
	return &command{
		name: "output", project: true, summary: "Page through truncated exec output",
		positionals: []positional{{name: "output_id", help: "output_id returned by a truncated exec call"}},
		exclusive:   [][]string{{"length", "max-chars"}},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&stream, "stream", "`STREAM` to read: stdout or stderr")
			fs.Var(&offset, "offset", "character offset `N` into cached output (default: 0)")
			fs.Var(&length, "length", "return at most `N` characters per page (default: "+pageLimitHelp+")")
			fs.Var(&length, "max-chars", "same as --length `N`")
			fs.BoolVar(&omittedOnly, "omitted-only", false, "read only the omitted middle range without repeating the displayed head/tail")
		},
		run: func(w words) (int, error) {
			running, err := ipc.DaemonRunning()
			if err != nil {
				return 0, err
			}
			if !running {
				return exitOK, a.offlineOutput(ops.OutputRequest{
					OutputID: w.list[0], Stream: stream.value, Offset: int(offset), Length: length.pointer(), OmittedOnly: omittedOnly,
				})
			}
			return exitOK, a.call("output", map[string]any{
				"output_id": w.list[0], "stream": stream.value, "offset": offset, "length": length.param(), "omitted_only": omittedOnly,
			}, nil, func(r result) { a.renderOutput(r, omittedOnly) })
		},
	}
}

func (a *app) jobCommand() *command {
	return &command{
		name: "job", project: true, summary: "Manage persistent background jobs",
		children: []*command{
			a.jobStartCommand(), a.jobStatusCommand(), a.jobKillCommand(), a.jobListCommand(), a.jobPruneCommand(),
		},
	}
}

func (a *app) jobStartCommand() *command {
	var input commandInput
	return &command{
		name: "job start", project: true, summary: "Start a background job (never retried)",
		positionals: []positional{commandWord},
		remainder:   true,
		exclusive:   [][]string{commandInputModes},
		flags:       input.register,
		run: func(w words) (int, error) {
			line, err := a.commandText(&input, w, false)
			if err != nil {
				return 0, err
			}
			return exitOK, a.call("job_start", map[string]any{"command": line, "cwd": input.cwd}, nil, a.renderJobStart)
		},
	}
}

func (a *app) jobStatusCommand() *command {
	var offset, length, tailLines optInt
	return &command{
		name: "job status", project: true, summary: "Show job state and log page",
		positionals: []positional{{name: "job_id", help: "32-hex job ID returned by job start/list"}},
		exclusive:   [][]string{{"length", "max-chars"}},
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&offset, "offset", "character offset `N` into the redacted log (default: 0; mutually exclusive with --tail-lines)")
			fs.Var(&length, "length", "return at most `N` characters per page (default: "+pageLimitHelp+"; mutually exclusive with --tail-lines)")
			fs.Var(&length, "max-chars", "same as --length `N`")
			fs.Var(&tailLines, "tail-lines", "show only the last `N` log lines (mutually exclusive with --offset/--length/--max-chars)")
		},
		run: func(w words) (int, error) {
			params := map[string]any{"job_id": w.list[0]}
			if tailLines.value != nil {
				if offset.value != nil || length.value != nil {
					return 0, invalidf("--tail-lines cannot be combined with --offset or --length")
				}
				if *tailLines.value < 0 {
					return 0, invalidf("--tail-lines must be >= 0")
				}
				params["tail_lines"] = *tailLines.value
			} else {
				params["offset"], params["length"] = 0, length.param()
				if offset.value != nil {
					params["offset"] = *offset.value
				}
			}
			return exitOK, a.call("job_status", params, nil, a.renderJobStatus)
		},
	}
}

func (a *app) jobKillCommand() *command {
	return &command{
		name: "job kill", project: true, summary: "Terminate a job's process group",
		positionals: []positional{{name: "job_id", help: "32-hex job ID to terminate"}},
		run: func(w words) (int, error) {
			return exitOK, a.call("job_kill", map[string]any{"job_id": w.list[0]}, nil, func(r result) {
				a.printf("job_id=%s state=%s exit_code=%s\n", r.str("job_id"), r.str("state"), dashIfNull(r["exit_code"]))
			})
		},
	}
}

func (a *app) jobListCommand() *command {
	state := choiceValue{"all", []string{"all", "running", "finished"}}
	maxResults := intValue(50)
	return &command{
		name: "job list", project: true, summary: "List background jobs for the current project",
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&state, "state", "filter by job `STATE`: all, running, or finished")
			fs.Var(&maxResults, "max-results", "return at most `N` jobs, 1-500")
		},
		run: func(words) (int, error) {
			return exitOK, a.call("job_list", map[string]any{"max_results": maxResults, "state": state.value}, nil, a.renderJobList)
		},
	}
}

func (a *app) jobPruneCommand() *command {
	var keep optInt
	var days optFloat
	var all bool
	return &command{
		name: "job prune", project: true,
		summary: "Remove finished background job records (default: keep newest 20; running jobs are never deleted)",
		flags: func(fs *pflag.FlagSet) {
			fs.Var(&keep, "keep", "keep at most the newest `N` finished jobs (default: 20 when --older-than-days is unset)")
			fs.Var(&days, "older-than-days", "remove finished jobs older than `DAYS` days")
			fs.BoolVar(&all, "all", false, "remove all finished jobs (mutually exclusive with --keep/--older-than-days; running jobs are never deleted)")
		},
		run: func(words) (int, error) {
			if all && (keep.value != nil || days.value != nil) {
				return 0, invalidf("--all cannot be combined with --keep or --older-than-days")
			}
			params := map[string]any{"keep": keep.param(), "prune_all": all}
			if days.value != nil {
				if math.IsInf(*days.value, 0) || math.IsNaN(*days.value) { // JSON cannot carry these to the daemon.
					return 0, invalidf("older_than_days must be finite")
				}
				params["older_than_days"] = *days.value
			}
			return exitOK, a.call("job_prune", params, nil, func(r result) {
				a.printf("pruned=%s kept=%s running=%s freed_bytes=%s\n",
					r.str("pruned_count"), r.str("kept_count"), r.str("running_count"), r.str("freed_bytes"))
			})
		},
	}
}
