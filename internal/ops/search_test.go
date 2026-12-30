package ops

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

// matchLines prints matches as path:line:text.
func matchLines(matches []SearchMatch) (lines []string) {
	for _, match := range matches {
		lines = append(lines, fmt.Sprintf("%s:%d:%s", match.Path, match.Line, match.Text))
	}
	return lines
}

func TestMatchCollector(t *testing.T) {
	relative, dir, file := searchTarget{path: "/srv/app/in"}, searchTarget{path: "/data", isAbsolute: true},
		searchTarget{path: "/data/f", isAbsolute: true, isFile: true}
	for name, tc := range map[string]struct {
		output    string
		target    searchTarget
		truncated bool
		want      []string
	}{
		"rg":                 {"in/a\x001:x:y\nin/b\x0012:z\n", relative, false, []string{"in/a:1:x:y", "in/b:12:z"}},
		"git":                {"in/a\x001\x00x\x00:y\n", relative, false, []string{"in/a:1:x\x00:y"}},
		"grep":               {"./in/a__SEP__1:x\n./in/b__SEP__2:y\n", relative, false, []string{"in/a:1:x", "in/b:2:y"}},
		"separator in text":  {"in/a\x001:__SEP__\n", relative, false, []string{"in/a:1:__SEP__"}},
		"line break in name": {"in/a\nb\x001:x\nin/c\x002:y\n", relative, false, []string{"in/a\nb:1:x", "in/c:2:y"}},
		"CRLF":               {"in/a\x001:x\r\n", relative, false, []string{"in/a:1:x"}},
		"unusable names":     {"in/a\\b\x001:x\nin/\ufffd\x001:x\nin/c\x001:x\n", relative, false, []string{"in/c:1:x"}},
		"bad line numbers":   {"in/a\x00x:x\nin/b\x00:x\nin/c\x001\nin/d\x0099999999999999999999:x\nin/e\x001:ok\n", relative, false, []string{"in/e:1:ok"}},
		"duplicates":         {"in/a\x001:x\nin/a\x001:x\n./in/a\x001:x\n", relative, false, []string{"in/a:1:x"}},
		"cut off":            {"in/a\x001:x\nin/b\x002:yy", relative, true, []string{"in/a:1:x", "in/b:2:yy" + truncatedSuffix}},
		"cut off in name":    {"in/a\x001:x\nin/b", relative, true, []string{"in/a:1:x"}},
		"incomplete":         {"in/a\x001:x\nin/b\x002:yy", relative, false, []string{"in/a:1:x"}},
		"absolute":           {"./a\x001:x\n/data/b/c\x001:x\n/data2/c\x001:x\n../c\x001:x\n/data/../c\x001:x\n", dir, false, []string{"/data/a:1:x", "/data/b/c:1:x"}},
		"absolute file":      {"f\x003:x\n", file, false, []string{"/data/f:3:x"}},
	} {
		c := newMatchCollector("/srv/app", searchQuery{pattern: "x", frameSep: "__SEP__"}, 10)
		c.parse(tc.output, tc.target, tc.truncated)
		if got := matchLines(c.matches); !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", name, got, tc.want)
		}
	}
}

func TestSearch(t *testing.T) {
	r := newRemote(t, nil)
	r.FS.File("/srv/app/a.txt", "")
	r.FS.File("/data/b.txt", "")
	r.search = func(cmd *sshtest.Command) int {
		_, _ = io.WriteString(cmd.Stderr, "note\n")
		return reply("a.txt\x001:one <x>\na.txt\x002:two\na.txt\x003:three\n", 0)(cmd)
	}
	search := func(change func(*SearchRequest)) *SearchResult {
		t.Helper()
		req := SearchRequest{Pattern: "o", SubPath: ".", MaxResults: 10}
		change(&req)
		got, err := r.Search(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	common := []string{"exit_code", "stderr", "stderr_truncated", "duration_ms", "timed_out", "process_state", "matches", "output_truncated", "truncated"}
	got := search(func(*SearchRequest) {})
	wantKeys(t, got, common...)
	if want := []string{"a.txt:1:one <x>", "a.txt:2:two", "a.txt:3:three"}; !slices.Equal(matchLines(got.Matches), want) ||
		*got.ExitCode != 0 || got.Stderr != "note\n" || got.Truncated || got.ProcessState != "exited" || got.Path != "/srv/app" {
		t.Errorf("got %s", toJSON(got))
	}
	if got = search(func(req *SearchRequest) { req.MaxResults = 3 }); len(got.Matches) != 3 || got.Truncated {
		t.Errorf("exact limit: %s", toJSON(got))
	}
	if got = search(func(req *SearchRequest) { req.MaxResults = 2 }); len(got.Matches) != 2 || !got.Truncated || got.OutputTruncated {
		t.Errorf("limit: %s", toJSON(got))
	}
	if got = search(func(req *SearchRequest) { req.SubPath = "/data/b.txt" }); got.Matches[0].Path != "/data/b.txt" || got.Path != "/data/b.txt" {
		t.Errorf("absolute file: %s", toJSON(got))
	}

	r.search = reply("", 1)
	if got = search(func(*SearchRequest) {}); *got.ExitCode != 1 || !strings.Contains(toJSON(got), `"matches":[]`) {
		t.Errorf("no match: %s", toJSON(got))
	}
	r.search = reply("bad\\name\x001:x\n", 0)
	if got = search(func(*SearchRequest) {}); *got.ExitCode != 1 || len(got.Matches) != 0 {
		t.Errorf("only unusable names: %s", toJSON(got))
	}
	r.search = reply("a.txt\x001:x\n", 2)
	if got = search(func(*SearchRequest) {}); *got.ExitCode != 2 || len(got.Matches) != 1 {
		t.Errorf("partial failure: %s", toJSON(got))
	}
	r.search = reply("a.txt\x001:x\n"+strings.Repeat("a.txt\x002:"+strings.Repeat("y", 100)+"\n", 200), 0)
	if got = search(func(*SearchRequest) {}); !got.OutputTruncated || !got.Truncated || *got.ExitCode != 0 {
		t.Errorf("too much output: %s", toJSON(got))
	}
	r.search = reply("", sshtest.NoStatus)
	if got = search(func(*SearchRequest) {}); got.ExitCode != nil || len(got.Matches) != 0 {
		t.Errorf("killed: %s", toJSON(got))
	}
	for status, message := range map[int]string{69: "Remote search requires ripgrep (rg), Git, or grep", 70: "does not support globs"} {
		r.search = reply("", status)
		_, err := r.Search(t.Context(), SearchRequest{Pattern: "o", SubPath: ".", MaxResults: 1})
		wantError(t, message, err, errs.SearchBackendMissing, "/srv/app")
		if err != nil && !strings.Contains(err.Error(), message) {
			t.Errorf("exit %d: %v", status, err)
		}
	}
	r.FS.Add("/srv/app/pipe", sshtest.Node{Mode: os.ModeNamedPipe | 0o600})
	_, err := r.Search(t.Context(), SearchRequest{Pattern: "o", SubPath: "pipe", MaxResults: 1})
	wantError(t, "pipe", err, errs.InvalidArgument, "/srv/app/pipe")
}

func TestSearchPaths(t *testing.T) {
	r := newRemote(t, func(s *config.Settings) { s.RestrictToRoot = false })
	for _, name := range []string{"/srv/app/dir1/a", "/srv/app/dir2/b", "/srv/app/dir3/c", "/etc/x"} {
		r.FS.File(name, "")
	}
	r.FS.Symlink("/srv/app/uno", "dir1")
	r.FS.Symlink("/srv/app/out", "/etc")
	answers := map[string]func(*sshtest.Command) int{}
	r.search = func(cmd *sshtest.Command) int {
		for key, answer := range answers {
			if strings.Contains(cmd.Line+cmd.Script, key) {
				return answer(cmd)
			}
		}
		return 1
	}
	search := func(limit int, paths ...string) (*SearchResult, int, error) {
		before := len(r.Commands())
		got, err := r.Search(t.Context(), SearchRequest{Pattern: "x", SubPath: ".", Paths: paths, MaxResults: limit})
		return got, len(r.Commands()) - before, err
	}
	noisy := func(stderr, stdout string, status int) func(*sshtest.Command) int {
		return func(cmd *sshtest.Command) int {
			_, _ = io.WriteString(cmd.Stderr, stderr)
			return reply(stdout, status)(cmd)
		}
	}
	answers["dir1"], answers["dir2"] = noisy("first", "dir1/a\x001:x\n", 0), noisy("second", "dir2/b\x001:x\ndir1/a\x001:x\n", 0)
	got, commands, err := search(10, "dir1", "./uno", "dir2", "dir3")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"dir1/a:1:x", "dir2/b:1:x"}; !slices.Equal(matchLines(got.Matches), want) || commands != 3 || *got.ExitCode != 0 ||
		got.Stderr != "first\nsecond" || got.Path != "/srv/app/dir1" || !slices.Equal(got.Paths, []string{"/srv/app/dir1", "/srv/app/dir2", "/srv/app/dir3"}) {
		t.Errorf("%d commands, %s", commands, toJSON(got))
	}
	// One match more than requested is enough to know that there are more.
	if got, commands, err = search(1, "dir1", "dir2", "dir3"); err != nil || len(got.Matches) != 1 || !got.Truncated || commands != 2 {
		t.Errorf("early stop: %v, %d commands, %s", err, commands, toJSON(got))
	}
	if got, _, err = search(1, "dir3"); err != nil || *got.ExitCode != 1 || toJSON(got.Paths) != `["/srv/app/dir3"]` {
		t.Errorf("no match: %v, %s", err, toJSON(got))
	}
	answers["dir2"] = noisy("broken", "", 2)
	if got, commands, err = search(10, "dir1", "dir2", "dir3"); err != nil || *got.ExitCode != 2 || commands != 2 || len(got.Matches) != 1 || got.Path != "/srv/app/dir2" {
		t.Errorf("failure: %v, %d commands, %s", err, commands, toJSON(got))
	}
	for path, code := range map[string]string{"gone": errs.PathNotFound, "out": errs.PathOutsideRoot} {
		if _, commands, err = search(10, "dir1", path); !errs.IsCode(err, code) || commands != 0 {
			t.Errorf("%s: %v after %d commands", path, err, commands)
		}
	}
}
