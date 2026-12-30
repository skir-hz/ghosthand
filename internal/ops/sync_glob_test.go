package ops

import (
	"strings"
	"testing"
)

func TestGoldenSyncGlobs(t *testing.T) {
	var cases struct {
		Parts []struct {
			Path, Pattern string
			Expected      bool
		} `json:"sync_glob_match_parts"`
		Excludes []struct {
			Patterns []string
			Path     string
			IsDir    bool `json:"is_dir"`
			Expected bool
		} `json:"sync_matches_exclude"`
	}
	loadGolden(t, "glob.json", &cases)
	if len(cases.Parts) != 12 || len(cases.Excludes) != 126 {
		t.Fatalf("%d and %d golden cases", len(cases.Parts), len(cases.Excludes))
	}
	for _, tc := range cases.Parts {
		if got := syncGlobMatchParts(strings.Split(tc.Path, "/"), strings.Split(tc.Pattern, "/")); got != tc.Expected {
			t.Errorf("%q in %q: %v", tc.Path, tc.Pattern, got)
		}
	}
	for _, tc := range cases.Excludes {
		if got := syncMatchesExclude(tc.Path, tc.IsDir, tc.Patterns); got != tc.Expected {
			t.Errorf("%q (directory: %v) in %q: %v", tc.Path, tc.IsDir, tc.Patterns, got)
		}
	}
}

// TestFnmatch has results of Python fnmatch.fnmatchcase.
func TestFnmatch(t *testing.T) {
	for _, tc := range []struct {
		pattern, matches, others string // Names separated by spaces.
	}{
		{"*", "a .a a.b", ""},
		{"a*b*c", "abc axbxc abcbc aabbcc", "ab acb abcd"},
		{"?", "a 中 😀", "ab"},
		{"*.{js,ts}", "a.{js,ts}", "a.js"},
		{`a\*`, `a\b`, "a*"},
		{"[abc]", "a b c", "d A [abc]"},
		{"[!abc]", "d ! 中", "a b c"},
		{"[]]", "]", "[ a"},
		{"[]a]", "] a", "[ b"},
		{"[!]a]", "b !", "] a"},
		{"[a-c-e]", "a b c - e", "d"},
		{"[-a]", "- a", "b"},
		{"[a-]", "- a", "b"},
		{"[!-a]", "b !", "- a"},
		{"[c-a]", "", "a b c -"},
		{"[c-ax]", "x", "a b c -"},
		{"[!c-a]", "a b c -", "ab"},
		{"[^a]", "^ a", "b"},
		{"[[]", "[", "]"},
		{"[a", "[a", "a"},
		{"[!", "[!", "!"},
		{"[]", "[]", "[ ]"},
		{"[一-龥]*", "中文 中", "a中"},
	} {
		for want, names := range map[bool]string{true: tc.matches, false: tc.others} {
			for _, name := range strings.Fields(names) {
				if got := fnmatch(name, tc.pattern); got != want {
					t.Errorf("%q in %q: %v", name, tc.pattern, got)
				}
			}
		}
	}
	if !fnmatch("", "") || !fnmatch("", "**") || fnmatch("", "?") || fnmatch("a", "") {
		t.Error("empty names and patterns")
	}
	if fnmatch(strings.Repeat("a", 5000), strings.Repeat("*a", 50)+"b") {
		t.Error("a hard pattern matches")
	}
}
