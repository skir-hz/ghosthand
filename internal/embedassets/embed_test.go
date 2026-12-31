package embedassets

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

const (
	goldenDir      = "../../testdata/golden"
	baselineCommit = "573afd5"
)

var wantTemplates = []string{
	"templates/skill/REFERENCE.md",
	"templates/skill/SKILL.md",
	"templates/ssh/.ghosthand.env.example",
	"templates/ssh/AGENTS.md",
	"templates/ssh/AGENTS.ops-target.md",
	"templates/wsl/.ghosthand.env.example",
	"templates/wsl/AGENTS.md",
	"templates/wsl/AGENTS.ops-target.md",
}

var wantScripts = []string{
	"scripts/cancel_group.sh",
	"scripts/exec_proc_pgid_check.sh",
	"scripts/exec_python_launcher.py",
	"scripts/job_bootstrap.sh",
	"scripts/linux_job.py",
	"scripts/linux_sync.py",
	"scripts/probe_git_grep_caps.sh",
	"scripts/probe_grep_caps.sh",
	"scripts/probe_rg_caps.sh",
	"scripts/remote_info_probe.sh",
	"scripts/remote_owner.sh",
	"scripts/remote_sha256.sh",
	"scripts/remote_stat_sha256_owner.sh",
	"scripts/search_grep_window.awk",
	"scripts/search_single_file.awk",
	"scripts/search_window.awk",
	"scripts/sudo_gate.sh",
	"scripts/sync_bundle_bootstrap.sh",
	"scripts/sync_chown.py",
	"scripts/sync_chown_bootstrap.sh",
	"scripts/sync_manifest.py",
	"scripts/sync_manifest_bootstrap.sh",
	"scripts/wsl_fs.py",
	"scripts/wsl_fs_bootstrap.sh",
	"scripts/wsl_process_wrapper.sh",
}

// embeddedFiles returns every regular file in fsys keyed by its slash-separated path.
func embeddedFiles(t *testing.T, fsys embed.FS) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := fs.WalkDir(fsys, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fsys.ReadFile(path)
		files[path] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func readTemplate(t *testing.T, name string) string {
	t.Helper()
	data, err := Templates.ReadFile("templates/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestEmbeddedFileManifest(t *testing.T) {
	for _, tc := range []struct {
		name string
		fsys embed.FS
		want []string
	}{
		{"Templates", Templates, wantTemplates},
		{"Scripts", Scripts, wantScripts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for path, data := range embeddedFiles(t, tc.fsys) {
				got = append(got, path)
				if len(data) == 0 {
					t.Errorf("%s is empty", path)
				}
				if bytes.Contains(data, []byte{'\r'}) {
					t.Errorf("%s contains a carriage return", path)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) {
				t.Errorf("embedded files = %q, want %q", got, tc.want)
			}
		})
	}

	// Files the embed patterns skip (caches, editor backups, stray tests) must not pile up on disk.
	entries, err := os.ReadDir("scripts")
	if err != nil {
		t.Fatal(err)
	}
	var onDisk []string
	for _, entry := range entries {
		onDisk = append(onDisk, "scripts/"+entry.Name())
	}
	if !slices.Equal(onDisk, wantScripts) {
		t.Errorf("files on disk = %q, want %q", onDisk, wantScripts)
	}
}

func TestMustScript(t *testing.T) {
	if got := MustScript("sudo_gate.sh"); !strings.HasPrefix(got, `cd -P "$1"`) {
		t.Errorf("unexpected sudo gate: %q", got)
	}
	defer func() {
		if recover() == nil {
			t.Error("MustScript must panic on an unknown script")
		}
	}()
	MustScript("missing.sh")
}

func TestSkillTemplateBudgetAndFrontmatter(t *testing.T) {
	skill := readTemplate(t, "skill/SKILL.md")
	if n := utf8.RuneCountInString(skill); n >= 4800 {
		t.Errorf("SKILL.md has %d characters, want < 4800", n)
	}

	match := regexp.MustCompile(`(?s)\A---\n(.*?)\n---\n`).FindStringSubmatch(skill)
	if match == nil {
		t.Fatal("SKILL.md has no YAML frontmatter")
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(match[1], "\n") {
		key, value, ok := strings.Cut(line, ": ")
		if !ok {
			t.Fatalf("frontmatter line is not a `key: value` pair: %q", line)
		}
		fields[key] = value
	}
	if fields["name"] != "ghosthand" {
		t.Errorf("frontmatter name = %q, want ghosthand", fields["name"])
	}
	if !strings.Contains(fields["description"], ".ghosthand.env") {
		t.Errorf("frontmatter description does not mention .ghosthand.env: %q", fields["description"])
	}

	for _, name := range []string{"skill/SKILL.md", "skill/REFERENCE.md"} {
		text := readTemplate(t, name)
		for _, removed := range []string{"--script-file", "--overwrite", "--content-b64", "--edits-b64", "--input-b64"} {
			if strings.Contains(text, removed) {
				t.Errorf("%s mentions removed flag %s", name, removed)
			}
		}
	}
}

// The Go version has no MCP server, Python launcher, or Tk dialog, so no template may mention them.
func TestTemplatesOmitRemovedFeatures(t *testing.T) {
	for path, data := range embeddedFiles(t, Templates) {
		for _, removed := range []string{
			"MCP", "ssh_info", "ssh_exec", "ssh_stat", "argparse", "tkinter", "AsyncSSH", "SSH_MCP_",
			"SSH_MCP_COMPAT_FULL_CONTENT", "SSH_MCP_ENABLE_SUDO", "CLI 与 MCP",
		} {
			if bytes.Contains(data, []byte(removed)) {
				t.Errorf("%s mentions %s", path, removed)
			}
		}
	}
}

// lineCount matches len(s.splitlines()) in Python for LF-only text.
func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}

func TestAgentsTemplateLineBudget(t *testing.T) {
	for _, name := range []string{
		"ssh/AGENTS.md",
		"ssh/AGENTS.ops-target.md",
		"wsl/AGENTS.md",
		"wsl/AGENTS.ops-target.md",
	} {
		if n := lineCount(readTemplate(t, name)); n > 20 {
			t.Errorf("%s has %d lines, want <= 20", name, n)
		}
	}
}

// Login shells parse these scripts as one single-quoted word. csh/tcsh expand '!' even inside single
// quotes and reject multi-line words, and a single quote would need shell-specific escaping.
func TestCshSafeScripts(t *testing.T) {
	for _, name := range []string{
		"cancel_group.sh",
		"exec_proc_pgid_check.sh",
		"exec_python_launcher.py",
		"job_bootstrap.sh",
		"remote_info_probe.sh",
		"remote_owner.sh",
		"remote_sha256.sh",
		"remote_stat_sha256_owner.sh",
		"search_grep_window.awk",
		"sudo_gate.sh",
		"sync_bundle_bootstrap.sh",
		"sync_chown_bootstrap.sh",
		"sync_manifest_bootstrap.sh",
	} {
		if script := MustScript(name); strings.ContainsAny(script, "\n!'") {
			t.Errorf("%s must be a single line without '!' or single quotes", name)
		}
	}
	// Unlike POSIX shells, fish unescapes \\ and \' inside single quotes.
	if strings.Contains(MustScript("job_bootstrap.sh"), `\`) {
		t.Error("job_bootstrap.sh must not contain backslashes")
	}
}

type goldenFile struct {
	SourceCommit string                       `json:"source_commit"`
	Generator    string                       `json:"generator"`
	Cases        map[string][]json.RawMessage `json:"cases"`
}

func loadGolden(t *testing.T, name string) goldenFile {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte{'\r'}) {
		t.Errorf("%s contains a raw carriage return", name)
	}
	var golden goldenFile
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return golden
}

func TestGoldenFiles(t *testing.T) {
	want := map[string][]string{
		"dotenv.json": {
			"dotenv_values", "format_dotenv_value", "render_env_template", "settings_from_env",
		},
		"glob.json": {
			"dir_scope_excluded", "escape_git_glob", "git_grep_pathspecs", "glob_match",
			"glob_matches_file", "normalize_glob", "sync_glob_match_parts", "sync_matches_exclude",
		},
		"pagination.json": {
			"align_log_page_end", "output_buffer", "output_cache_page", "paged_output_buffer",
			"resolve_output_limit", "terminal_output_buffer", "truncate_match_text",
		},
		"redaction.json": {"buffers"},
		"remote_commands.json": {
			"cancel_group", "cli_command_text", "info", "job", "search", "stat_probe", "sudo",
			"sync_bundle", "sync_chown", "sync_manifest", "wsl_args", "wsl_env", "wsl_launch",
		},
		"scripts.json":      {"scripts"},
		"unified_diff.json": {"apply_patch", "parse_unified_diff"},
	}

	entries, err := os.ReadDir(goldenDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(want) {
		t.Errorf("found %d golden files, want %d", len(entries), len(want))
	}
	for name, groups := range want {
		t.Run(name, func(t *testing.T) {
			golden := loadGolden(t, name)
			if golden.SourceCommit != baselineCommit {
				t.Errorf("source_commit = %q, want %q", golden.SourceCommit, baselineCommit)
			}
			if golden.Generator != "scripts/export_golden.py" {
				t.Errorf("generator = %q", golden.Generator)
			}
			var got []string
			for group, cases := range golden.Cases {
				got = append(got, group)
				if len(cases) == 0 {
					t.Errorf("group %q has no cases", group)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, groups) {
				t.Errorf("case groups = %q, want %q", got, groups)
			}
		})
	}
}

// changedScripts have been changed on purpose since the Python baseline.
var changedScripts = []string{"job_bootstrap.sh", "linux_job.py", "linux_sync.py", "wsl_fs.py", "wsl_fs_bootstrap.sh"}

func TestScriptsMatchPythonBaseline(t *testing.T) {
	scripts := embeddedFiles(t, Scripts)
	golden := loadGolden(t, "scripts.json").Cases["scripts"]
	if len(golden) != len(scripts) {
		t.Errorf("golden has %d scripts, embedded %d", len(golden), len(scripts))
	}
	seen := map[string]bool{}
	for _, raw := range golden {
		var want struct {
			Name   string `json:"name"`
			Bytes  int    `json:"bytes"`
			SHA256 string `json:"sha256"`
			Text   string `json:"text"`
		}
		if err := json.Unmarshal(raw, &want); err != nil {
			t.Fatal(err)
		}
		if seen[want.Name] {
			t.Errorf("golden lists %s twice", want.Name)
		}
		seen[want.Name] = true
		got, ok := scripts["scripts/"+want.Name]
		if !ok {
			t.Errorf("%s is not embedded", want.Name)
			continue
		}
		if slices.Contains(changedScripts, want.Name) {
			continue
		}
		sum := sha256.Sum256(got)
		digest := hex.EncodeToString(sum[:])
		if string(got) != want.Text || len(got) != want.Bytes || digest != want.SHA256 {
			t.Errorf("%s differs from the Python baseline: got %d bytes (sha256 %s), want %d bytes (sha256 %s)",
				want.Name, len(got), digest, want.Bytes, want.SHA256)
		}
	}
}
