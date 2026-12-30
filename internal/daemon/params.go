package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ops"
	"github.com/skir-hz/ghosthand/internal/unifieddiff"
)

// Args holds validated, defaulted action parameters. Values are string, bool, int, float64,
// []string, []FileRange, or []unifieddiff.Edit; an unset optional parameter is present as nil.
type Args map[string]any

// FileRange selects lines of one file in a read_files request; nil bounds use the read defaults.
type FileRange = ops.FileRange

// optionalInt returns nil for an integer parameter that is not set.
func (a Args) optionalInt(name string) *int {
	if value, ok := a[name].(int); ok {
		return &value
	}
	return nil
}

// optionalFloat64 returns nil for a number that is not set.
func (a Args) optionalFloat64(name string) *float64 {
	if value, ok := a[name].(float64); ok {
		return &value
	}
	return nil
}

// optionalString returns nil for a string parameter that is not set.
func (a Args) optionalString(name string) *string {
	if value, ok := a[name].(string); ok {
		return &value
	}
	return nil
}

type kind int

const (
	kindString kind = iota
	kindBool
	kindInt
	kindNumber
	kindStrings
	kindFiles
	kindEdits
)

type param struct {
	kind     kind
	required bool
	nullable bool
	fallback any
}

func required(k kind) param                { return param{kind: k, required: true} }
func optional(k kind) param                { return param{kind: k, nullable: true} }
func defaulted(k kind, fallback any) param { return param{kind: k, fallback: fallback} }

// projectActions lists every remote action with its accepted parameters.
var projectActions = map[string]map[string]param{
	"info": {},
	"ls":   {"rel_path": defaulted(kindString, "."), "max_entries": defaulted(kindInt, 100)},
	"stat": {"rel_path": required(kindString), "include_sha256": defaulted(kindBool, true)},
	"search": {
		"pattern":        required(kindString),
		"sub_path":       defaulted(kindString, "."),
		"max_results":    defaulted(kindInt, 50),
		"include_hidden": defaulted(kindBool, false),
		"regex":          defaulted(kindBool, false),
		"ignore_case":    defaulted(kindBool, false),
		"globs":          optional(kindStrings),
		"paths":          optional(kindStrings),
	},
	"read": {
		"rel_path":   required(kindString),
		"start_line": defaulted(kindInt, 1),
		"end_line":   optional(kindInt),
		"tail_lines": optional(kindInt),
		"tail_bytes": optional(kindInt),
		"max_chars":  optional(kindInt),
	},
	"read_files": {"files": required(kindFiles), "max_chars": optional(kindInt)},
	"write": {
		"rel_path":        required(kindString),
		"content":         required(kindString),
		"expected_sha256": optional(kindString),
		"create_only":     defaulted(kindBool, false),
	},
	"patch": {
		"rel_path":        required(kindString),
		"edits":           required(kindEdits),
		"expected_sha256": required(kindString),
	},
	"pull": {
		"rel_path":   required(kindString),
		"local_path": required(kindString),
		"force":      defaulted(kindBool, false),
	},
	"push": {
		"local_path":      required(kindString),
		"rel_path":        required(kindString),
		"expected_sha256": optional(kindString),
		"create_only":     defaulted(kindBool, false),
		"mode":            optional(kindInt),
	},
	"sync": {
		"local_dir":   required(kindString),
		"rel_path":    required(kindString),
		"delete":      defaulted(kindBool, false),
		"dry_run":     defaulted(kindBool, false),
		"excludes":    optional(kindStrings),
		"chown":       optional(kindString),
		"mode":        optional(kindInt),
		"concurrency": defaulted(kindInt, 4),
	},
	"exec": {
		"command":          required(kindString),
		"cwd":              defaulted(kindString, "."),
		"timeout":          defaulted(kindInt, 30),
		"max_output_chars": optional(kindInt),
		"merge_stderr":     defaulted(kindBool, false),
		"stdin":            optional(kindString),
	},
	"output": {
		"output_id":    required(kindString),
		"stream":       defaulted(kindString, "stdout"),
		"offset":       defaulted(kindInt, 0),
		"length":       optional(kindInt),
		"omitted_only": defaulted(kindBool, false),
	},
	"job_start": {"command": required(kindString), "cwd": defaulted(kindString, ".")},
	"job_status": {
		"job_id":     required(kindString),
		"offset":     defaulted(kindInt, 0),
		"length":     optional(kindInt),
		"tail_lines": optional(kindInt),
	},
	"job_kill": {"job_id": required(kindString)},
	"job_list": {"max_results": defaulted(kindInt, 50), "state": defaulted(kindString, "all")},
	"job_prune": {
		"keep":            optional(kindInt),
		"older_than_days": optional(kindNumber),
		"prune_all":       defaulted(kindBool, false),
	},
	"sudo": {
		"argv":    required(kindStrings),
		"cwd":     defaulted(kindString, "."),
		"timeout": defaulted(kindInt, 30),
	},
}

// cancellableActions are read-only or safely abortable. Everything else (write, patch, push, real
// sync, job_start, job_kill, job_prune, daemon.*) must finish even after the client disconnects.
var cancellableActions = map[string]bool{
	"info": true, "ls": true, "stat": true, "search": true, "read": true, "read_files": true,
	"pull": true, "exec": true, "output": true, "job_status": true, "job_list": true, "sudo": true,
}

// isCancellable additionally allows sync, but only when dry_run is literally true.
func isCancellable(action string, rawParams json.RawMessage) bool {
	if action != "sync" {
		return cancellableActions[action]
	}
	var params map[string]json.RawMessage
	return json.Unmarshal(rawParams, &params) == nil && string(params["dry_run"]) == "true"
}

func argumentError(message string, fields ...string) error {
	return errs.WithDetails(errs.InvalidArgument, message, map[string]any{"fields": fields})
}

func decodeJSON(raw json.RawMessage) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber() // Keeps 5 (int) distinguishable from 5.0 (float).
	var value any
	err := decoder.Decode(&value)
	return value, err
}

// parseArgs validates raw request params for one project action and fills in defaults.
func parseArgs(action string, raw json.RawMessage) (Args, error) {
	params := map[string]any{}
	if raw != nil {
		value, err := decodeJSON(raw)
		object, ok := value.(map[string]any)
		if err != nil || !ok {
			return nil, errs.New(errs.InvalidArgument, "params must be an object")
		}
		params = object
	}
	spec := projectActions[action]
	var unknown []string
	for name := range params {
		if _, ok := spec[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return nil, argumentError("Unknown parameters", unknown...)
	}
	args := make(Args, len(spec))
	for _, name := range slices.Sorted(maps.Keys(spec)) { // Sorted so the reported error is deterministic.
		p := spec[name]
		value, given := params[name]
		switch {
		case !given && !p.required:
			args[name] = p.fallback
		case value == nil && p.nullable:
			args[name] = nil
		default:
			parsed, err := convert(value, p.kind)
			if err != nil {
				return nil, err
			}
			if parsed == nil {
				return nil, argumentError("Missing or invalid parameter: "+name, name)
			}
			args[name] = parsed
		}
	}
	return args, checkArgs(action, args, params)
}

// convert returns nil for a value of the wrong JSON type; element errors carry their own message.
func convert(value any, k kind) (any, error) {
	switch k {
	case kindString:
		if text, ok := value.(string); ok {
			return text, nil
		}
	case kindBool:
		if flag, ok := value.(bool); ok {
			return flag, nil
		}
	case kindInt:
		if number, ok := asInt(value); ok {
			return number, nil
		}
	case kindNumber:
		if number, ok := value.(json.Number); ok {
			parsed, err := number.Float64()
			if err != nil || math.IsInf(parsed, 0) || math.IsNaN(parsed) {
				return nil, argumentError("older_than_days must be finite", "older_than_days")
			}
			return parsed, nil
		}
	default:
		if items, ok := value.([]any); ok {
			return convertList(items, k)
		}
	}
	return nil, nil
}

// asInt accepts JSON integers only: booleans, 5.0, and values beyond the int range are rejected.
func asInt(value any) (int, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Int64()
	return int(parsed), err == nil && int64(int(parsed)) == parsed
}

// convertList returns the untyped list when a string element is invalid, so checkArgs can name the
// parameter in its message.
func convertList(items []any, k kind) (any, error) {
	switch k {
	case kindFiles:
		if len(items) < 1 || len(items) > ops.MaxReadFiles {
			return nil, argumentError(fmt.Sprintf("files must contain between 1 and %d items", ops.MaxReadFiles), "files")
		}
		files := make([]FileRange, 0, len(items))
		for _, item := range items {
			file, ok := asFileRange(item)
			if !ok {
				return nil, argumentError(`files must be a list of {"path": str, "start_line"?: int >= 1, "end_line"?: int >= 1 | null}`, "files")
			}
			files = append(files, file)
		}
		return files, nil
	case kindEdits:
		edits := make([]unifieddiff.Edit, 0, len(items))
		for _, item := range items {
			object, _ := item.(map[string]any)
			oldText, oldOK := object["old_text"].(string)
			newText, newOK := object["new_text"].(string)
			if !oldOK || !newOK || len(object) != 2 {
				return nil, argumentError(`edits must be a list of {"old_text": str, "new_text": str}`, "edits")
			}
			edits = append(edits, unifieddiff.Edit{OldText: oldText, NewText: newText})
		}
		return edits, nil
	}
	texts := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return items, nil
		}
		texts = append(texts, text)
	}
	return texts, nil
}

func asFileRange(item any) (FileRange, bool) {
	object, _ := item.(map[string]any)
	path, ok := object["path"].(string)
	file := FileRange{Path: path}
	for name, value := range object {
		switch name {
		case "path":
			continue
		case "end_line":
			if value == nil {
				continue
			}
		case "start_line":
		default:
			return file, false
		}
		line, isInt := asInt(value)
		if !isInt || line < 1 {
			return file, false
		}
		if name == "start_line" {
			file.StartLine = &line
		} else {
			file.EndLine = &line
		}
	}
	return file, ok
}

// checkArgs applies the rules that go beyond a single parameter's JSON type. given holds the raw
// request params, which distinguish an explicit start_line from its default.
func checkArgs(action string, args Args, given map[string]any) error {
	for _, name := range []string{"globs", "excludes", "argv"} {
		if _, mixed := args[name].([]any); mixed {
			return argumentError(name+" must be a list of strings", name)
		}
	}
	oneOf := func(name string, allowed ...string) bool {
		return slices.Contains(allowed, args[name].(string))
	}
	switch action {
	case "read":
		if (given["tail_lines"] != nil || given["tail_bytes"] != nil) &&
			(given["start_line"] != nil || given["end_line"] != nil) {
			return argumentError("tail_lines and tail_bytes cannot be combined with start_line or end_line",
				"start_line", "end_line", "tail_lines", "tail_bytes")
		}
		return checkMaxChars(args)
	case "read_files":
		return checkMaxChars(args)
	case "output":
		if !oneOf("stream", "stdout", "stderr") {
			return argumentError("stream must be stdout or stderr", "stream")
		}
	case "job_list":
		if !oneOf("state", "all", "running", "finished") {
			return argumentError("state must be all, running, or finished", "state")
		}
	case "search":
		if args["paths"] == nil {
			return nil
		}
		if paths, ok := args["paths"].([]string); !ok || len(paths) == 0 {
			return argumentError("paths must be a nonempty list of strings", "paths")
		}
		if args["sub_path"] != "." {
			return argumentError("Cannot combine paths with sub_path; pass either sub_path or paths", "sub_path", "paths")
		}
	case "sync":
		if n := args["concurrency"].(int); n < 1 || n > 16 {
			return argumentError("concurrency must be an integer between 1 and 16", "concurrency")
		}
	}
	return nil
}

func checkMaxChars(args Args) error {
	if maxChars, ok := args["max_chars"].(int); ok && maxChars < 100 {
		return argumentError("max_chars must be an integer >= 100", "max_chars")
	}
	return nil
}
