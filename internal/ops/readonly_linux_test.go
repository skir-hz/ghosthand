package ops

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
)

// localFiles is a localSession for the operations that need metadata or the output of Run.
type localFiles struct{ *localSession }

func (s localFiles) Conn() backend.Connection { return s }
func (s localFiles) FS() backend.FileSystem   { return s }
func (s localFiles) Target() string           { return "local" }

func (s localFiles) Run(_ context.Context, command string, _ []byte) (backend.CompletedProcess, error) {
	cmd := s.shell(command)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	_ = cmd.Run()
	code := cmd.ProcessState.ExitCode()
	return backend.CompletedProcess{ExitStatus: &code, Stdout: stdout.Bytes()}, nil
}

func (s localFiles) Lstat(_ context.Context, name string) (backend.FileAttrs, error) {
	info, err := os.Lstat(name)
	if err != nil {
		return backend.FileAttrs{}, backend.Wrap(backend.ErrNotFound, err)
	}
	kind := backend.Regular
	if info.IsDir() {
		kind = backend.Directory
	}
	return backend.FileAttrs{Type: kind, UID: uint32(os.Getuid()), HasUID: true, GID: 4_000_000_000, HasGID: true}, nil
}

func (s localFiles) Stat(ctx context.Context, name string) (backend.FileAttrs, error) {
	return s.Lstat(ctx, name)
}

type localFilesOpener struct{ session localFiles }

func (o localFilesOpener) Open(context.Context) (backend.Session, error) { return o.session, nil }

// localProject has a project directory with the given files.
func localProject(t *testing.T, searchPath string, files map[string]string) *Project {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		name = filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	settings := &config.Settings{Root: root, OutputLimit: 100_000, MaxConcurrentExec: 4, Mode: config.ModeRemoteWorkspace}
	return NewProject(settings, backend.NewManager(localFilesOpener{localFiles{&localSession{root: root, path: searchPath}}}), false, "")
}

func TestLinuxInfoAndStat(t *testing.T) {
	const awkward = "it's $HOME \\ 中\n文"
	p := localProject(t, os.Getenv("PATH"), map[string]string{"a b": "hello", "sub/" + awkward: "hello"})
	info, err := p.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	if info.UID == nil || *info.UID != int64(os.Getuid()) || info.GID == nil || *info.GID != int64(os.Getgid()) || info.User == "" || info.Hostname != host || !info.RootExists ||
		!info.RootWritable || !info.Tools.Grep || !strings.Contains(info.OS, "(Linux ") || strings.Contains(info.OS, `"`) {
		t.Errorf("got %s", toJSON(info))
	}
	got, err := p.Stat(t.Context(), "a b", true)
	if err != nil || *got.SHA256 != digestOf("hello") || *got.User != info.User || got.Group != nil {
		t.Errorf("%v, %s", err, toJSON(got))
	}
	// Names that requests do not accept can still show up as the target of a symlink.
	name := filepath.Join(p.settings.Root, "sub", awkward)
	done, _ := localFiles{&localSession{path: os.Getenv("PATH")}}.Run(t.Context(), buildStatProbe(name, "", true, nil, nil), nil)
	if answer := parseStatProbe(string(done.Stdout), true); answer.sha256 == nil || *answer.sha256 != digestOf("hello") {
		t.Errorf("got %q", done.Stdout)
	}
}

func TestLinuxSearch(t *testing.T) {
	long := strings.Repeat("中", 2000)
	files := map[string]string{
		"a.go": "one Needle\ntwo\nit's $x needle\n", "sub/b.txt": "needle\r\n", "sub/line\nbreak.go": "needle\n", ".hidden/c.go": "needle\n",
		"bin": "needle\x00\n", "long.md": long + "needle" + long + "\n", "sub/deep/d.go": "x\n",
	}
	tools := func(names ...string) string {
		dir := t.TempDir()
		for _, name := range append(names, "awk", "sh", "setsid", "cat", "tr", "wc", "find") {
			if target, err := exec.LookPath(name); err == nil {
				if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
					t.Fatal(err)
				}
			}
		}
		return dir
	}
	for _, tool := range []string{"rg", "git", "grep"} {
		t.Run(tool, func(t *testing.T) {
			if _, err := exec.LookPath(tool); err != nil {
				t.Skip("not installed")
			}
			p := localProject(t, tools(tool), files)
			for name, tc := range map[string]struct {
				req  SearchRequest
				want []string
				exit int
			}{
				"literal": {SearchRequest{Pattern: "needle"}, []string{
					"a.go:3:it's $x needle", "long.md:1:" + truncatedPrefix + strings.Repeat("中", 247) + "needle" + strings.Repeat("中", 247) + truncatedSuffix,
					"sub/b.txt:1:needle", "sub/line\nbreak.go:1:needle",
				}, 0},
				"quote":        {SearchRequest{Pattern: "it's $x"}, []string{"a.go:3:it's $x needle"}, 0},
				"ignore case":  {SearchRequest{Pattern: "NEEDLE", IgnoreCase: true, SubPath: "a.go"}, []string{"a.go:1:one Needle", "a.go:3:it's $x needle"}, 0},
				"regex":        {SearchRequest{Pattern: "^(one|two)", Regex: true}, []string{"a.go:1:one Needle", "a.go:2:two"}, 0},
				"hidden":       {SearchRequest{Pattern: "needle", SubPath: ".hidden"}, []string{".hidden/c.go:1:needle"}, 0},
				"nothing":      {SearchRequest{Pattern: "absent"}, nil, 1},
				"bad regex":    {SearchRequest{Pattern: "(", Regex: true}, nil, 2},
				"option":       {SearchRequest{Pattern: "--help"}, nil, 1},
				"absolute":     {SearchRequest{Pattern: "needle", SubPath: p.settings.Root + "/sub/b.txt"}, []string{p.settings.Root + "/sub/b.txt:1:needle"}, 0},
				"several":      {SearchRequest{Pattern: "needle", Paths: []string{"sub/b.txt", "sub", "a.go"}}, []string{"a.go:3:it's $x needle", "sub/b.txt:1:needle", "sub/line\nbreak.go:1:needle"}, 0},
				"glob":         {SearchRequest{Pattern: "needle", Globs: []string{"*.txt"}}, []string{"sub/b.txt:1:needle"}, 0},
				"negated glob": {SearchRequest{Pattern: "needle", SubPath: "sub", Globs: []string{"!*.txt"}}, []string{"sub/line\nbreak.go:1:needle"}, 0},
			} {
				if tc.req.SubPath == "" {
					tc.req.SubPath = "."
				}
				tc.req.MaxResults = 100
				got, err := p.Search(t.Context(), tc.req)
				if tool == "grep" && tc.req.Globs != nil {
					if err == nil || !strings.Contains(err.Error(), "does not support globs") {
						t.Errorf("%s: got %v", name, err)
					}
					continue
				}
				if err != nil {
					t.Errorf("%s: %v", name, err)
					continue
				}
				lines := matchLines(got.Matches)
				slices.Sort(lines)
				failed := tc.exit > 1 && *got.ExitCode > 1 // git exits with 128.
				if !slices.Equal(lines, tc.want) || *got.ExitCode != tc.exit && !failed {
					t.Errorf("%s:\n got %q\nwant %q\nexit code %d, stderr %s", name, lines, tc.want, *got.ExitCode, got.Stderr)
				}
			}
		})
	}
}
