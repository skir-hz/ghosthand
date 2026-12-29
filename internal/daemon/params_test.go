package daemon

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/unifieddiff"
)

func TestParseArgsDefaultsAndTypes(t *testing.T) {
	two := 2
	for _, tc := range []struct {
		action, params string
		want           Args
	}{
		{"info", "", Args{}},
		{"info", "{}", Args{}},
		{"ls", "{}", Args{"rel_path": ".", "max_entries": 100}},
		{"read", `{"rel_path":"a","end_line":null}`, Args{"rel_path": "a", "start_line": 1, "end_line": nil, "tail_lines": nil, "tail_bytes": nil, "max_chars": nil}},
		{"read_files", `{"files":[{"path":"a"},{"path":"b","start_line":2,"end_line":null}]}`,
			Args{"files": []FileRange{{Path: "a"}, {Path: "b", StartLine: &two}}, "max_chars": nil}},
		{"patch", `{"rel_path":"a","expected_sha256":"x","edits":[{"old_text":"o","new_text":""}]}`,
			Args{"rel_path": "a", "expected_sha256": "x", "edits": []unifieddiff.Edit{{OldText: "o"}}}},
		{"sudo", `{"argv":["/bin/id"],"timeout":5}`, Args{"argv": []string{"/bin/id"}, "cwd": ".", "timeout": 5}},
		{"job_prune", `{"older_than_days":7}`, Args{"keep": nil, "older_than_days": 7.0, "prune_all": false}},
	} {
		var raw json.RawMessage // Nil when the request carries no params field.
		if tc.params != "" {
			raw = json.RawMessage(tc.params)
		}
		got, err := parseArgs(tc.action, raw)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s %s: got %#v, %v", tc.action, tc.params, got, err)
		}
	}
}

func TestParseArgsRejections(t *testing.T) {
	tooMany := `{"files":[` + strings.TrimSuffix(strings.Repeat(`{"path":"a"},`, 21), ",") + `]}`
	for _, tc := range []struct {
		action, params, field string
	}{
		{"info", `[]`, ""},
		{"info", `null`, ""},
		{"info", `{"b":1,"a":2}`, "a,b"},
		{"ls", `{"max_entries":true}`, "max_entries"},
		{"ls", `{"max_entries":5.0}`, "max_entries"},
		{"ls", `{"max_entries":null}`, "max_entries"},
		{"ls", `{"max_entries":99999999999999999999}`, "max_entries"},
		{"stat", `{}`, "rel_path"},
		{"stat", `{"rel_path":"a","include_sha256":1}`, "include_sha256"},
		{"search", `{"pattern":"p","globs":"x"}`, "globs"},
		{"search", `{"pattern":"p","globs":[1]}`, "globs"},
		{"search", `{"pattern":"p","paths":[]}`, "paths"},
		{"search", `{"pattern":"p","paths":[1]}`, "paths"},
		{"search", `{"pattern":"p","paths":["a"],"sub_path":"b"}`, "sub_path,paths"},
		{"read", `{"rel_path":"a","tail_lines":1,"start_line":1}`, "start_line,end_line,tail_lines,tail_bytes"},
		{"read", `{"rel_path":"a","max_chars":99}`, "max_chars"},
		{"read_files", `{"files":[]}`, "files"},
		{"read_files", tooMany, "files"},
		{"read_files", `{"files":["a"]}`, "files"},
		{"read_files", `{"files":[{}]}`, "files"},
		{"read_files", `{"files":[{"path":"a","x":1}]}`, "files"},
		{"read_files", `{"files":[{"path":"a","start_line":0}]}`, "files"},
		{"read_files", `{"files":[{"path":"a","start_line":null}]}`, "files"},
		{"read_files", `{"files":[{"path":"a","end_line":true}]}`, "files"},
		{"read_files", `{"files":[{"path":"a"}],"max_chars":1}`, "max_chars"},
		{"output", `{"output_id":"x","stream":"both"}`, "stream"},
		{"job_list", `{"state":"done"}`, "state"},
		{"job_prune", `{"older_than_days":1e999}`, "older_than_days"},
		{"job_prune", `{"older_than_days":true}`, "older_than_days"},
		{"sudo", `{"argv":[1]}`, "argv"},
		{"sudo", `{"argv":"id"}`, "argv"},
		{"sync", `{"local_dir":"a","rel_path":"b","excludes":[null]}`, "excludes"},
		{"sync", `{"local_dir":"a","rel_path":"b","concurrency":0}`, "concurrency"},
		{"sync", `{"local_dir":"a","rel_path":"b","concurrency":17}`, "concurrency"},
		{"patch", `{"rel_path":"a","expected_sha256":"x","edits":[{"old_text":"o"}]}`, "edits"},
		{"patch", `{"rel_path":"a","expected_sha256":"x","edits":[{"old_text":"o","new_text":"n","x":1}]}`, "edits"},
	} {
		_, err := parseArgs(tc.action, json.RawMessage(tc.params))
		got, ok := errs.As(err)
		if !ok || got.ErrorCode != errs.InvalidArgument {
			t.Errorf("%s %s: got %v", tc.action, tc.params, err)
			continue
		}
		fields, _ := got.Details["fields"].([]string)
		if want := strings.Split(tc.field, ","); tc.field != "" && !slices.Equal(fields, want) {
			t.Errorf("%s %s: fields %v, want %v", tc.action, tc.params, fields, want)
		}
	}
}

func TestIsCancellableNeedsLiteralDryRun(t *testing.T) {
	for params, want := range map[string]bool{
		`{"dry_run":true}`: true, `{"dry_run":false}`: false, `{"dry_run":1}`: false, `{"dry_run":"true"}`: false,
		`{}`: false, `[]`: false, "": false,
	} {
		if got := isCancellable("sync", json.RawMessage(params)); got != want {
			t.Errorf("sync %s: %v", params, got)
		}
	}
}
