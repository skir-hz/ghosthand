package ops

import (
	"testing"
)

func TestGoldenReadOnlyCommands(t *testing.T) {
	var cases struct {
		Info []struct {
			Root      string
			CleanPath string `json:"clean_path"`
			Command   string
		}
		StatProbe []struct {
			Path          string
			CleanPath     string `json:"clean_path"`
			IncludeSHA256 bool   `json:"include_sha256"`
			UID, GID      *uint32
			Command       string
		} `json:"stat_probe"`
		Search []struct {
			Name, Root, Resolved string
			IsAbsolute           bool `json:"is_absolute"`
			IsFile               bool `json:"is_file"`
			Pattern              string
			IncludeHidden        bool `json:"include_hidden"`
			Regex                bool
			IgnoreCase           bool `json:"ignore_case"`
			Globs                []string
			CleanPath            string `json:"clean_path"`
			FrameSep             string `json:"frame_sep"`
			Command              string
			SearchCWD            string `json:"search_cwd"`
		}
	}
	loadGolden(t, "remote_commands.json", &cases)
	if len(cases.Info) < 2 || len(cases.StatProbe) < 6 || len(cases.Search) < 18 {
		t.Fatal("golden cases are missing")
	}
	check := func(name, got, want string) {
		t.Helper()
		if got != want {
			i := 0
			for i < min(len(got), len(want)) && got[i] == want[i] {
				i++
			}
			from := max(0, i-60)
			t.Errorf("%s differs at byte %d:\n got ...%.200s\nwant ...%.200s", name, i, got[from:], want[from:])
		}
	}
	for _, tc := range cases.Info {
		check("info", buildInfoCommand(tc.Root, tc.CleanPath), tc.Command)
	}
	for _, tc := range cases.StatProbe {
		check("stat", buildStatProbe(tc.Path, tc.CleanPath, tc.IncludeSHA256, tc.UID, tc.GID), tc.Command)
	}
	for _, tc := range cases.Search {
		command, cwd := buildSearchCommand(tc.Root, searchTarget{tc.Resolved, tc.IsAbsolute, tc.IsFile}, searchQuery{
			pattern: tc.Pattern, regex: tc.Regex, ignoreCase: tc.IgnoreCase, includeHidden: tc.IncludeHidden,
			globs: tc.Globs, frameSep: tc.FrameSep,
		}, tc.CleanPath)
		check(tc.Name, command, tc.Command)
		check(tc.Name+" cwd", cwd, tc.SearchCWD)
	}
}

func TestGoldenTruncateMatchText(t *testing.T) {
	var cases struct {
		Truncate []struct {
			Name, Text, Pattern string
			PartialEOF          bool `json:"partial_eof"`
			Regex               bool
			IgnoreCase          bool `json:"ignore_case"`
			Expected            string
		} `json:"truncate_match_text"`
	}
	loadGolden(t, "pagination.json", &cases)
	if len(cases.Truncate) < 27 {
		t.Fatal("golden cases are missing")
	}
	for _, tc := range cases.Truncate {
		if got := newMatchWindow(tc.Pattern, tc.Regex, tc.IgnoreCase).truncate(tc.Text, tc.PartialEOF); got != tc.Expected {
			t.Errorf("%s:\n got %q\nwant %q", tc.Name, got, tc.Expected)
		}
	}
}
