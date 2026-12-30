package ops

import (
	"slices"
	"testing"
)

func TestGoldenGlobs(t *testing.T) {
	var cases struct {
		GlobMatch []struct {
			Pattern, Text string
			Expected      bool
		} `json:"glob_match"`
		NormalizeGlob []struct {
			Raw, Pattern string
			Anchored     bool
			DirOnly      bool `json:"dir_only"`
		} `json:"normalize_glob"`
		GlobMatchesFile []struct {
			Path, Glob string
			Expected   bool
		} `json:"glob_matches_file"`
		DirScopeExcluded []struct {
			Path     string
			IsFile   bool `json:"is_file"`
			Globs    []string
			Expected bool
		} `json:"dir_scope_excluded"`
		EscapeGitGlob []struct{ Text, Expected string } `json:"escape_git_glob"`
		Pathspecs     []struct {
			Path     string
			IsFile   bool `json:"is_file"`
			Hidden   bool `json:"effective_hidden"`
			Globs    []string
			Expected []string
		} `json:"git_grep_pathspecs"`
	}
	loadGolden(t, "glob.json", &cases)
	if len(cases.GlobMatch) < 115 || len(cases.NormalizeGlob) < 9 || len(cases.GlobMatchesFile) < 13 ||
		len(cases.DirScopeExcluded) < 18 || len(cases.EscapeGitGlob) < 6 || len(cases.Pathspecs) < 12 {
		t.Fatal("golden cases are missing")
	}
	for _, tc := range cases.GlobMatch {
		if got := globMatch(tc.Pattern, tc.Text); got != tc.Expected {
			t.Errorf("globMatch(%q, %q) = %v", tc.Pattern, tc.Text, got)
		}
	}
	for _, tc := range cases.NormalizeGlob {
		if got := normalizeGlob(tc.Raw); got != (searchGlob{tc.Pattern, tc.Anchored, tc.DirOnly}) {
			t.Errorf("normalizeGlob(%q) = %+v", tc.Raw, got)
		}
	}
	for _, tc := range cases.GlobMatchesFile {
		if got := globMatchesFile(tc.Path, tc.Glob); got != tc.Expected {
			t.Errorf("globMatchesFile(%q, %q) = %v", tc.Path, tc.Glob, got)
		}
	}
	for _, tc := range cases.DirScopeExcluded {
		if got := dirScopeExcluded(tc.Path, tc.IsFile, tc.Globs); got != tc.Expected {
			t.Errorf("dirScopeExcluded(%q, %v, %q) = %v", tc.Path, tc.IsFile, tc.Globs, got)
		}
	}
	for _, tc := range cases.EscapeGitGlob {
		if got := escapeGitGlob(tc.Text); got != tc.Expected {
			t.Errorf("escapeGitGlob(%q) = %q", tc.Text, got)
		}
	}
	for _, tc := range cases.Pathspecs {
		if got := gitGrepPathspecs(tc.Path, tc.IsFile, tc.Hidden, tc.Globs); !slices.Equal(got, tc.Expected) {
			t.Errorf("gitGrepPathspecs(%q, %v, %v, %q)\n got %q\nwant %q", tc.Path, tc.IsFile, tc.Hidden, tc.Globs, got, tc.Expected)
		}
	}
}

func TestGlobCharacterClasses(t *testing.T) {
	for _, tc := range []struct {
		pattern, text string
		want          bool
	}{
		{"[[:alpha:]", ":", true}, // Python has no named classes: this is a set that contains "[".
		{"[[:alpha:]", "z", false},
		{"[[]x", "[x", true},
		{"[a-]x", "-x", true},
		{`[a\]`, `[a\]`, false}, // An unclosed class is literal text, and the backslash escapes.
		{`[a\]`, `[a]`, true},
		{"[é-ü]", "ö", true},
		{`[\中\]]`, "中", true},
		{`[\中\]]`, "]", true},
		{"?", "中", true},
		{"[^a", "[^a", true},
	} {
		if got := globMatch(tc.pattern, tc.text); got != tc.want {
			t.Errorf("globMatch(%q, %q) = %v", tc.pattern, tc.text, got)
		}
	}
}
