package config

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/embedassets"
	"github.com/skir-hz/ghosthand/internal/errs"
)

type goldenError struct {
	ErrorCode string         `json:"error_code"`
	Message   string         `json:"message"`
	Details   map[string]any `json:"details"`
}

type goldenDotenv struct {
	Cases struct {
		Values []struct {
			Name    string
			Content string
			Values  []struct {
				Key   string
				Value *string
			}
		} `json:"dotenv_values"`
		Format []struct{ Value, Formatted string } `json:"format_dotenv_value"`
		Load   []struct {
			Name           string
			Files          map[string]string
			CWD            string
			EnvFile        *string           `json:"env_file"`
			ProcessEnv     bool              `json:"process_env"`
			ProcessEnviron map[string]string `json:"process_environ"`
			Settings       map[string]any
			Error          *goldenError
		} `json:"settings_from_env"`
		Render []struct {
			Name         string
			Template     string
			TemplateFile string `json:"template_file"`
			Updates      orderedUpdates
			CommentOut   []string `json:"comment_out"`
			Expected     string
		} `json:"render_env_template"`
	}
}

// orderedUpdates keeps JSON object order, which decides where missing keys are appended.
type orderedUpdates []EnvUpdate

func (u *orderedUpdates) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if _, err := dec.Token(); err != nil {
		return err
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		var value string
		if err := dec.Decode(&value); err != nil {
			return err
		}
		*u = append(*u, EnvUpdate{key.(string), value})
	}
	return nil
}

func loadGolden(t *testing.T) *goldenDotenv {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "dotenv.json"))
	if err != nil {
		t.Fatal(err)
	}
	var golden goldenDotenv
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	return &golden
}

func TestGoldenDotenvValues(t *testing.T) {
	for _, tc := range loadGolden(t).Cases.Values {
		t.Run(tc.Name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "x.env")
			writeFile(t, file, tc.Content)
			got, err := ParseDotenvFile(file)
			if err != nil {
				t.Fatal(err)
			}
			var want []DotenvEntry
			for _, entry := range tc.Values {
				want = append(want, DotenvEntry{entry.Key, entry.Value})
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %s\nwant %s", toJSON(got), toJSON(want))
			}
		})
	}
}

func TestGoldenFormatDotenvValue(t *testing.T) {
	for _, tc := range loadGolden(t).Cases.Format {
		if got := FormatDotenvValue(tc.Value); got != tc.Formatted {
			t.Errorf("FormatDotenvValue(%q) = %q, want %q", tc.Value, got, tc.Formatted)
		}
		if tc.Value == "" {
			continue
		}
		entries := ParseDotenv("K=" + tc.Formatted + "\n")
		if len(entries) != 1 || entries[0].Value == nil || *entries[0].Value != tc.Value {
			t.Errorf("round trip of %q failed: %s", tc.Value, toJSON(entries))
		}
	}
}

// The embedded .env templates have different comments than the Python ones the golden data was rendered from.
// The golden cases without updates hold those original texts, so rendering is still compared byte for byte, and
// the embedded templates must yield the same assignment lines.
func TestGoldenRenderEnvTemplate(t *testing.T) {
	cases := loadGolden(t).Cases.Render
	baseline := map[string]string{}
	for _, tc := range cases {
		if tc.TemplateFile != "" && len(tc.Updates) == 0 && len(tc.CommentOut) == 0 {
			baseline[tc.TemplateFile] = tc.Expected
		}
	}
	if len(baseline) != 2 {
		t.Fatalf("found %d baseline templates, want 2", len(baseline))
	}
	assignment := regexp.MustCompile(`(?m)^(?:# ?)?[A-Z_]+=.*$`)
	for _, tc := range cases {
		t.Run(tc.Name, func(t *testing.T) {
			template := tc.Template
			if tc.TemplateFile != "" {
				template = baseline[tc.TemplateFile]
				data, err := embedassets.Templates.ReadFile(tc.TemplateFile)
				if err != nil {
					t.Fatal(err)
				}
				got := assignment.FindAllString(RenderEnvTemplate(string(data), tc.Updates, tc.CommentOut), -1)
				want := assignment.FindAllString(tc.Expected, -1)
				if len(want) < 8 || !slices.Equal(got, want) {
					t.Errorf("embedded template assignments = %q\nwant %q", got, want)
				}
			}
			if got := RenderEnvTemplate(template, tc.Updates, tc.CommentOut); got != tc.Expected {
				t.Errorf("got:\n%s\nwant:\n%s", got, tc.Expected)
			}
		})
	}
}

func TestGoldenLoadSettings(t *testing.T) {
	for _, tc := range loadGolden(t).Cases.Load {
		t.Run(tc.Name, func(t *testing.T) {
			root := resolvedTempDir(t)
			home, project := filepath.Join(root, "home"), filepath.Join(root, "project")
			for _, dir := range []string{home, filepath.Join(project, tc.CWD)} {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for rel, content := range tc.Files {
				writeFile(t, filepath.Join(project, rel), content)
			}
			clearConfigEnv(t)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			for name, value := range tc.ProcessEnviron {
				t.Setenv(name, value)
			}
			opts := LoadOptions{CWD: filepath.Join(project, tc.CWD), ProcessEnv: tc.ProcessEnv}
			if tc.EnvFile != nil {
				opts.EnvFile = filepath.Join(project, *tc.EnvFile)
			}
			normalize := func(text string) string {
				for path, token := range map[string]string{project: "<PROJECT>", home: "<HOME>"} {
					text = strings.ReplaceAll(text, path, token)
				}
				return strings.ReplaceAll(text, `\`, "/")
			}
			settings, err := LoadSettings(opts)
			if tc.Error != nil {
				got, ok := errs.As(err)
				if !ok {
					t.Fatalf("got error %v, want %+v", err, tc.Error)
				}
				message, want := normalize(got.Message), normalize(tc.Error.Message)
				// Unlike the Python version, an uncompilable rule is reported with the rule itself appended.
				if strings.Contains(tc.Files[".ghosthand.env"], `["("]`) {
					if !strings.HasPrefix(message, want) || !strings.Contains(message, "'('") {
						t.Errorf("message %q must extend %q and name the rule", message, want)
					}
					message = want
				}
				if got.ErrorCode != tc.Error.ErrorCode || message != want || len(got.Details) != len(tc.Error.Details) {
					t.Errorf("got %s %q %v\nwant %s %q %v", got.ErrorCode, message, got.Details,
						tc.Error.ErrorCode, want, tc.Error.Details)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := settingsView(t, settings, normalize)
			// SSH_MCP_COMPAT_FULL_CONTENT only affected the removed MCP server.
			delete(tc.Settings, "compat_full_content")
			for key, want := range tc.Settings {
				if !reflect.DeepEqual(got[key], want) {
					t.Errorf("%s = %#v, want %#v", key, got[key], want)
				}
			}
			if len(got) != len(tc.Settings) {
				t.Errorf("compared %d fields, golden has %d", len(got), len(tc.Settings))
			}
		})
	}
}

// settingsView renders Settings with the golden field names and JSON value types.
func settingsView(t *testing.T, s *Settings, normalize func(string) string) map[string]any {
	t.Helper()
	optional := func(text string) any {
		if text == "" {
			return nil
		}
		return text
	}
	patterns := []string{}
	for _, rule := range s.CommandBlacklist {
		patterns = append(patterns, rule.String())
	}
	var knownHosts any = normalize(s.KnownHosts)
	view := map[string]any{
		"target": s.Target(), "host": s.Host, "user": s.User, "port": s.Port, "root": s.Root,
		"known_hosts": knownHosts, "key": optional(normalize(s.Key)),
		"key_passphrase": optional(s.KeyPassphrase), "password": optional(s.Password),
		"keepalive_interval": s.KeepaliveInterval, "max_concurrent_exec": s.MaxConcurrentExec,
		"output_limit": s.OutputLimit, "target_name": optional(s.TargetName),
		"command_blacklist": patterns, "readonly_roots": s.ReadonlyRoots, "writable_roots": s.WritableRoots,
		"restrict_to_root": s.RestrictToRoot, "effective_restrict_to_root": s.EffectiveRestrictToRoot(),
		"wsl_distro": optional(s.WSLDistro), "wsl_user": optional(s.WSLUser),
		"mode": s.Mode, "mode_explicit": s.ModeExplicit,
		"project_dir": normalize(s.ProjectDir), "env_file": optional(normalize(s.EnvFile)),
	}
	if s.IsWSL() { // The baseline keeps SSH-only defaults that carry no meaning for WSL.
		view["port"], view["keepalive_interval"] = 22, 30
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(toJSON(view)), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func toJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir, err := ResolvePath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// clearConfigEnv hides any real ghosthand configuration of the developer's shell.
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		for _, prefix := range []string{"SSH_", "WSL_", "GHOSTHAND_", "REMOTE_PROJECT_ROOT"} {
			if strings.HasPrefix(name, prefix) {
				t.Setenv(name, "")
			}
		}
	}
}
