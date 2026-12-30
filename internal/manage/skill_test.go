package manage

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// names lists a directory, so tests notice leftover temporary files.
func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, entry := range entries {
		list = append(list, entry.Name())
	}
	return strings.Join(list, " ")
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks are not available: %v", err) // Windows without the privilege.
	}
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if !errs.IsCode(err, code) {
		t.Errorf("got error %v, want %s", err, code)
	}
}

func status(t *testing.T, dir string) SkillReport {
	t.Helper()
	report, err := SkillStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func TestSkillLifecycle(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	skill, reference := filepath.Join(dir, "ghosthand", skillFile), filepath.Join(dir, "ghosthand", referenceFile)
	if got := status(t, dir); got.Status != SkillNotInstalled || got.Path != skill || exists(dir) {
		t.Fatalf("initial status: %+v", got)
	}
	for _, want := range []SkillState{SkillInstalled, SkillUpToDate} {
		if got, err := SkillInstall(dir, dir, false); err != nil || got.Status != want || got.Files != nil || strings.Contains(got.Message, "Note") {
			t.Fatalf("install: %+v, %v, want %s", got, err, want)
		}
	}
	if got := names(t, filepath.Dir(skill)); got != "REFERENCE.md SKILL.md" {
		t.Errorf("files: %s", got)
	}
	body, digest := splitManaged(read(t, skill))
	if digest != sha256Text(body) || body != normalizeBody(skillTemplate(skillFile)) || !strings.HasPrefix(read(t, skill), "---\nname: ghosthand\n") {
		t.Errorf("the installed file has no valid marker: %q", digest)
	}
	if got := status(t, dir); got.Status != SkillUpToDate || *got.Files != (SkillFileStates{SkillUpToDate, SkillUpToDate}) {
		t.Errorf("status after installation: %+v", got)
	}

	// Another line ending or a byte order mark is not a modification.
	write(t, skill, "\ufeff"+strings.ReplaceAll(read(t, skill), "\n", "\r\n"))
	if got := status(t, dir); got.Status != SkillUpToDate {
		t.Errorf("status with CRLF: %+v", got)
	}

	write(t, reference, "changed\n"+read(t, reference))
	got := status(t, dir)
	if got.Status != SkillModified || got.Files.Reference != SkillModified || !strings.Contains(got.Message, reference) || strings.Contains(got.Message, skillFile) {
		t.Errorf("status after a change: %+v", got)
	}
	wantCode(t, SkillPreflightInstall(dir, false), errs.SkillConflict)
	_, err := SkillInstall(dir, dir, false)
	wantCode(t, err, errs.SkillConflict)
	if got, err := SkillInstall(dir, dir, true); err != nil || got.Status != SkillUpdated || status(t, dir).Status != SkillUpToDate {
		t.Errorf("forced installation: %+v, %v", got, err)
	}

	if got, err := SkillUninstall(dir); err != nil || got.Status != SkillRemoved || exists(filepath.Dir(skill)) || !exists(dir) {
		t.Errorf("uninstall: %+v, %v", got, err)
	}
	if got, err := SkillUninstall(dir); err != nil || got.Status != SkillNotInstalled {
		t.Errorf("second uninstall: %+v, %v", got, err)
	}
}

func TestSkillUpgradesOldCopies(t *testing.T) {
	skill := func(dir string) string { return filepath.Join(dir, "ghosthand", skillFile) }
	reference := func(dir string) string { return filepath.Join(dir, "ghosthand", referenceFile) }

	t.Run("marked", func(t *testing.T) {
		dir := t.TempDir()
		write(t, skill(dir), string(renderManaged("older release\n"))) // A release without REFERENCE.md.
		if got := status(t, dir); got.Status != SkillOutdated || *got.Files != (SkillFileStates{SkillOutdated, SkillNotInstalled}) {
			t.Errorf("status: %+v", got)
		}
		if got, err := SkillInstall(dir, dir, false); err != nil || got.Status != SkillUpdated || status(t, dir).Status != SkillUpToDate {
			t.Errorf("install: %+v, %v", got, err)
		}
	})
	t.Run("unmarked but current", func(t *testing.T) {
		dir := t.TempDir()
		write(t, skill(dir), skillTemplate(skillFile))
		write(t, reference(dir), string(renderManaged(skillTemplate(referenceFile))))
		if got, err := SkillInstall(dir, dir, false); err != nil || got.Status != SkillUpToDate {
			t.Errorf("install: %+v, %v", got, err)
		}
		if _, digest := splitManaged(read(t, skill(dir))); digest == "" {
			t.Error("the marker was not added")
		}
	})
	t.Run("official release before the marker", func(t *testing.T) {
		text := "official text"
		old := legacySkillSHA256s
		t.Cleanup(func() { legacySkillSHA256s = old })
		if len(old) != 6 {
			t.Errorf("the closed list has %d digests", len(old))
		}
		legacySkillSHA256s = []string{sha256Text(text)}
		if got := contentState(skillFile, text+"\r\n"); got != SkillOutdated {
			t.Errorf("SKILL.md: %s", got)
		}
		if got := contentState(referenceFile, text); got != SkillModified {
			t.Errorf("REFERENCE.md: %s", got)
		}
	})
}

func TestSkillLinksAndConflicts(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, dir string)
		code    string
		status  SkillState
		files   SkillFileStates
	}{
		"linked directory": {func(t *testing.T, dir string) { symlink(t, t.TempDir(), filepath.Join(dir, "ghosthand")) },
			errs.SkillSymlink, SkillSymlink, SkillFileStates{SkillSymlink, SkillSymlink}},
		"linked file": {func(t *testing.T, dir string) {
			write(t, filepath.Join(dir, "ghosthand", skillFile), "x")
			symlink(t, "elsewhere", filepath.Join(dir, "ghosthand", referenceFile))
		}, errs.SkillSymlink, SkillSymlink, SkillFileStates{SkillInstalled, SkillSymlink}},
		"file instead of directory": {func(t *testing.T, dir string) { write(t, filepath.Join(dir, "ghosthand"), "x") },
			errs.SkillConflict, SkillConflict, SkillFileStates{SkillConflict, SkillConflict}},
		"directory instead of file": {func(t *testing.T, dir string) { write(t, filepath.Join(dir, "ghosthand", skillFile, "x"), "") },
			errs.SkillConflict, SkillConflict, SkillFileStates{SkillConflict, SkillNotInstalled}},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			tc.prepare(t, dir)
			if got := status(t, dir); got.Status != tc.status || *got.Files != tc.files || got.Message == "" {
				t.Errorf("status: %+v %+v", got, got.Files)
			}
			_, err := SkillInstall(dir, dir, true)
			wantCode(t, err, tc.code)
			_, err = SkillUninstall(dir)
			wantCode(t, err, tc.code)
		})
	}
}

func TestSkillUninstallKeepsForeignFiles(t *testing.T) {
	dir := t.TempDir()
	own, notes := filepath.Join(dir, "ghosthand", referenceFile), filepath.Join(dir, "ghosthand", "notes.md")
	write(t, own, "my own reference")
	if got, err := SkillUninstall(dir); err != nil || got.Status != SkillNotInstalled || !strings.Contains(got.Message, "kept unmanaged "+own) {
		t.Errorf("without SKILL.md: %+v, %v", got, err)
	}
	write(t, filepath.Join(dir, "ghosthand", skillFile), "edited by the user")
	write(t, notes, "")
	if got, err := SkillUninstall(dir); err != nil || got.Status != SkillRemoved || !strings.Contains(got.Message, "kept unmanaged "+own) {
		t.Errorf("with SKILL.md: %+v, %v", got, err)
	}
	if got := names(t, filepath.Dir(own)); got != "REFERENCE.md notes.md" {
		t.Errorf("left: %s", got)
	}
}

func TestSkillNotesOtherGlobalCopy(t *testing.T) {
	global, project := t.TempDir(), ProjectSkillsDir(t.TempDir())
	if _, err := SkillInstall(global, global, false); err != nil {
		t.Fatal(err)
	}
	got, err := SkillInstall(project, global, false)
	if want := "\nNote: a global ghosthand Skill also exists at " + filepath.Join(global, "ghosthand", skillFile) + "; agents may load both."; err != nil ||
		!strings.HasSuffix(got.Message, want) {
		t.Errorf("message %q, %v", got.Message, err)
	}
}

func TestSkillWriteRollsBack(t *testing.T) {
	// A directory in place of the second file makes its rename fail after the first file was written.
	prepare := func(t *testing.T) *skillBundle {
		b, err := inspectSkill(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(b.path(1), "x"), "")
		return b
	}
	t.Run("existing file", func(t *testing.T) {
		b := prepare(t)
		write(t, b.path(0), "previous")
		b.present[0], b.texts[0] = true, "previous"
		wantCode(t, b.write([]int{0, 1}), errs.SkillIOError)
		if got := read(t, b.path(0)); got != "previous" {
			t.Errorf("SKILL.md was not restored: %q", got)
		}
	})
	t.Run("new file", func(t *testing.T) {
		b := prepare(t)
		wantCode(t, b.write([]int{0, 1}), errs.SkillIOError)
		if got := names(t, b.dir); got != "REFERENCE.md" {
			t.Errorf("left: %s", got)
		}
	})
}

func TestSkillReportJSON(t *testing.T) {
	data, err := json.Marshal(SkillReport{"p", SkillOutdated, &SkillFileStates{SkillUpToDate, SkillNotInstalled}, "m"})
	const want = `{"path":"p","status":"outdated","files":{"SKILL.md":"up_to_date","REFERENCE.md":"not_installed"},"message":"m"}`
	if err != nil || string(data) != want {
		t.Errorf("got %s, %v", data, err)
	}
}

func TestCreateFileNeverReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	write(t, path, "old")
	if err := createFile(path, []byte("new")); !errors.Is(err, os.ErrExist) || read(t, path) != "old" {
		t.Errorf("got %v", err)
	}
}
