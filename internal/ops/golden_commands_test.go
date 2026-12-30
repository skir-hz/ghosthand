package ops

import (
	"compress/zlib"
	"encoding/base64"
	"io"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/embedassets"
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

func TestGoldenSudoCommands(t *testing.T) {
	var cases struct {
		Sudo []struct {
			RequirePassword bool `json:"require_password"`
			CWD             string
			Argv            []string
			Auth            string `json:"auth_marker"`
			Ready           string `json:"ready_marker"`
			Release         string `json:"release_token"`
			Command         string
		}
	}
	loadGolden(t, "remote_commands.json", &cases)
	if len(cases.Sudo) != 4 {
		t.Fatal("golden cases are missing")
	}
	for _, tc := range cases.Sudo {
		if got := BuildSudoCommand(tc.RequirePassword, tc.CWD, tc.Auth, tc.Ready, tc.Release, tc.Argv); got != tc.Command {
			t.Errorf("\n got %s\nwant %s", got, tc.Command)
		}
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

func TestGoldenSyncCommands(t *testing.T) {
	var cases struct {
		Manifest []struct {
			TargetDir string `json:"target_dir"`
			CleanPath string `json:"clean_path"`
			Files     map[string]int64
			Command   string
			Stdin     string
		} `json:"sync_manifest"`
		Chown []struct {
			Owner     string
			CleanPath string `json:"clean_path"`
			Paths     []string
			Command   string
			Stdin     string
		} `json:"sync_chown"`
		Bundle []struct {
			TargetDir string `json:"target_dir"`
			CleanPath string `json:"clean_path"`
			Chown     *string
			Mode      *int
			Payload   string
			Command   string
		} `json:"sync_bundle"`
	}
	loadGolden(t, "remote_commands.json", &cases)
	if len(cases.Manifest) != 2 || len(cases.Chown) != 2 || len(cases.Bundle) != 3 {
		t.Fatal("golden cases are missing")
	}
	check := func(got, want string) {
		t.Helper()
		if got != want {
			t.Errorf("\n got %s\nwant %s", got, want)
		}
	}
	for _, tc := range cases.Manifest {
		files := map[string]*syncFile{}
		for name, size := range tc.Files {
			files[name] = &syncFile{size: size}
		}
		stdin, err := syncManifestInput(files)
		if err != nil {
			t.Fatal(err)
		}
		check(buildSyncManifestCommand(tc.TargetDir, tc.CleanPath), tc.Command)
		check(stdin, tc.Stdin)
	}
	for _, tc := range cases.Chown {
		check(buildSyncChownCommand(tc.Owner, tc.CleanPath), tc.Command)
		check(string(syncChownInput(tc.Paths)), tc.Stdin)
	}
	for _, tc := range cases.Bundle {
		check(buildSyncStreamCommand(tc.Payload, tc.TargetDir, tc.CleanPath, tc.Chown, tc.Mode), tc.Command)
	}

	unpacked, err := zlib.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(syncReceiver())))
	if err != nil {
		t.Fatal(err)
	}
	source, err := io.ReadAll(unpacked)
	if err != nil || string(source) != embedassets.MustScript("linux_sync.py") {
		t.Errorf("the receiver does not survive packing: %v", err)
	}
}
