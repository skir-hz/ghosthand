package manage

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
)

// fakeGitHub serves one release. Requests keep their production URLs and are only rerouted below the
// check of trusted hosts, so the tests cover that check as well.
type fakeGitHub struct {
	server   *httptest.Server
	tag      string
	asset    string // Of this platform.
	files    map[string][]byte
	redirect string // Where archive downloads are redirected to.
	delay    time.Duration
	requests []string
	agents   []string
}

const downloadPath = "/skir-hz/ghosthand/releases/download/"

func (g *fakeGitHub) RoundTrip(request *http.Request) (*http.Response, error) {
	g.requests = append(g.requests, request.URL.Host+request.URL.Path)
	g.agents = append(g.agents, request.UserAgent())
	target, err := url.Parse(g.server.URL)
	if err != nil {
		return nil, err
	}
	rerouted := request.Clone(request.Context())
	rerouted.URL.Scheme, rerouted.URL.Host = target.Scheme, target.Host
	return http.DefaultTransport.RoundTrip(rerouted)
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.URL.Path)
	switch {
	case r.URL.Path == "/repos/skir-hz/ghosthand/releases/latest":
		select {
		case <-time.After(g.delay):
		case <-r.Context().Done():
			return
		}
		if g.tag == "" {
			http.NotFound(w, r)
			return
		}
		assets := []map[string]string{}
		for file := range g.files {
			assets = append(assets, map[string]string{
				"name": file, "browser_download_url": "https://github.com" + downloadPath + g.tag + "/" + file,
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": g.tag, "assets": assets})
	case name == g.asset && g.redirect != "" && strings.HasPrefix(r.URL.Path, downloadPath):
		http.Redirect(w, r, g.redirect, http.StatusFound)
	default:
		_, _ = w.Write(g.files[name])
	}
}

type updateTest struct {
	*Updater
	github *fakeGitHub
	runs   []string // The subcommands run with the binary, "smoke" for the test of the download.
	skill  SkillReport
}

// newUpdateTest prepares version 1.0.0 as an update for the executable "old binary".
func newUpdateTest(t *testing.T) *updateTest {
	t.Helper()
	t.Setenv(ipc.StateDirEnv, t.TempDir())
	asset, err := AssetName("1.0.0", runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Skip(err)
	}
	u := &updateTest{github: &fakeGitHub{tag: "v1.0.0", asset: asset}, skill: SkillReport{Path: "p", Status: SkillNotInstalled}}
	u.github.server = httptest.NewServer(u.github)
	t.Cleanup(u.github.server.Close)
	u.publish(makeArchive(t, asset, archiveEntry{name: ExecutableName(runtime.GOOS), body: "new binary", mode: 0o755}))
	u.Updater = &Updater{
		Executable: filepath.Join(t.TempDir(), "ghosthand.exe"), CurrentVersion: "0.10.0-dev", GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		GlobalSkillsDir: filepath.Join(t.TempDir(), "skills"), Transport: u.github, metaTimeout: 10 * time.Second, lockTimeout: 5 * time.Second,
	}
	u.RunBinary = func(_ context.Context, executable string, args ...string) (stdout, stderr []byte, err error) {
		if args[0] == "--version" {
			u.runs = append(u.runs, "smoke")
			if got := read(t, executable); got != "new binary" || executable == u.Executable {
				t.Errorf("smoke test of %s with content %q", executable, got)
			}
			return []byte("ghosthand 1.0.0\n"), nil, nil
		}
		u.runs = append(u.runs, strings.Join(args, " "))
		if executable != u.Executable {
			t.Errorf("ran %s for the Skill", executable)
		}
		report := u.skill
		if args[1] == "install" {
			report = SkillReport{Path: "p", Status: SkillUpdated, Message: "Skill updated: p"}
		}
		stdout, err = json.Marshal(report)
		return stdout, nil, err
	}
	write(t, u.Executable, "old binary")
	return u
}

func (u *updateTest) publish(archive []byte) {
	u.github.files = map[string][]byte{
		u.github.asset: archive,
		ChecksumsFile:  fmt.Appendf(nil, "%064d  other.zip\n%x  %s\n", 0, sha256.Sum256(archive), u.github.asset),
	}
}

// unchanged checks that a failed update left the old binary and no temporary files.
func (u *updateTest) unchanged(t *testing.T) {
	t.Helper()
	if got := read(t, u.Executable); got != "old binary" {
		t.Errorf("the executable was replaced by %q", got)
	}
	if got := names(t, filepath.Dir(u.Executable)); got != "ghosthand.exe" {
		t.Errorf("left: %s", got)
	}
}

func TestUpdateCheck(t *testing.T) {
	u := newUpdateTest(t)
	got, err := u.Check(t.Context())
	want := UpdateCheckReport{
		Check: true, Status: "update_available", CurrentVersion: "0.10.0-dev", LatestVersion: "1.0.0", Asset: u.github.asset,
		ReleaseURL: "https://github.com/skir-hz/ghosthand/releases/tag/v1.0.0",
	}
	if err != nil || got != want || !strings.HasPrefix(got.Text(), "Update available: ghosthand 0.10.0-dev -> 1.0.0 (") {
		t.Errorf("got %+v, %v", got, err)
	}
	if !slices.Equal(u.github.requests, []string{"api.github.com/repos/skir-hz/ghosthand/releases/latest"}) || u.github.agents[0] != "ghosthand/0.10.0-dev" {
		t.Errorf("requests: %v by %v", u.github.requests, u.github.agents)
	}
	if u.runs != nil {
		t.Errorf("ran %v", u.runs)
	}
	u.unchanged(t)

	u.CurrentVersion, u.github.files = "1.0.0", nil // An older release needs no assets.
	if got, err := u.Check(t.Context()); err != nil || got.Status != "up_to_date" {
		t.Errorf("same version: %+v, %v", got, err)
	}
}

func TestUpdateCheckFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(u *updateTest)
		code   string
	}{
		"no release":        {func(u *updateTest) { u.github.tag = "" }, errs.UpdateCheckFailed},
		"unexpected tag":    {func(u *updateTest) { u.github.tag = "nightly" }, errs.UpdateCheckFailed},
		"no archive":        {func(u *updateTest) { delete(u.github.files, u.github.asset) }, errs.UpdateCheckFailed},
		"no checksums":      {func(u *updateTest) { delete(u.github.files, ChecksumsFile) }, errs.UpdateVerifyFailed},
		"other platform":    {func(u *updateTest) { u.GOARCH = "riscv64" }, errs.UpdateUnsupported},
		"own version":       {func(u *updateTest) { u.CurrentVersion = "custom" }, errs.UpdateCheckFailed},
		"slow server":       {func(u *updateTest) { u.github.delay, u.metaTimeout = time.Minute, 50*time.Millisecond }, errs.UpdateTimeout},
		"connection failed": {func(u *updateTest) { u.github.server.Close() }, errs.UpdateCheckFailed},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdateTest(t)
			tc.change(u)
			_, err := u.Check(t.Context())
			wantCode(t, err, tc.code)
			_, err = u.Apply(t.Context(), UpdateOptions{})
			wantCode(t, err, tc.code)
			u.unchanged(t)
		})
	}
}

func TestUpdateApply(t *testing.T) {
	u := newUpdateTest(t)
	u.github.redirect = "https://release-assets.githubusercontent.com/x/" + u.github.asset + "?signature=s"
	write(t, u.Executable+oldSuffix, "older binary")
	u.skill.Status = SkillOutdated
	got, err := u.Apply(t.Context(), UpdateOptions{})
	want := UpdateReport{
		Status: "updated", OldVersion: "0.10.0-dev", NewVersion: "1.0.0", LatestVersion: "1.0.0", Executable: u.Executable,
		Skill: SkillSync{Path: "p", Status: SkillUpdated, Message: "Skill updated: p"},
	}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v, want %+v", got, err, want)
	}
	if !strings.HasPrefix(got.Text(), "Updated ghosthand: 0.10.0-dev -> 1.0.0\nSkill updated: p\nNote: ") {
		t.Errorf("text: %q", got.Text())
	}
	if !slices.Equal(u.runs, []string{"smoke", "skill status --json", "skill install --json"}) {
		t.Errorf("ran %v", u.runs)
	}
	if read(t, u.Executable) != "new binary" {
		t.Error("the executable was not replaced")
	}
	if runtime.GOOS != "windows" { // Unix does not use the .old file.
		_ = os.Remove(u.Executable + oldSuffix)
		if info, err := os.Stat(u.Executable); err != nil || info.Mode().Perm() != 0o755 {
			t.Errorf("mode: %v, %v", info.Mode(), err)
		}
	}
	if left := names(t, filepath.Dir(u.Executable)); left != "ghosthand.exe" {
		t.Errorf("left: %s", left)
	}
	if running, err := ipc.DaemonRunning(); running || err != nil {
		t.Errorf("the daemon lock is still held: %v", err)
	}
}

func TestUpdateRejectsDownloads(t *testing.T) {
	binary := ExecutableName(runtime.GOOS)
	for name, tc := range map[string]struct {
		change func(t *testing.T, u *updateTest)
		code   string
	}{
		"wrong digest": {func(_ *testing.T, u *updateTest) {
			u.github.files[u.github.asset] = append(u.github.files[u.github.asset], 0)
		}, errs.UpdateVerifyFailed},
		"digest not listed": {func(_ *testing.T, u *updateTest) {
			u.github.files[ChecksumsFile] = fmt.Appendf(nil, "%064d  other.zip\n", 0)
		}, errs.UpdateVerifyFailed},
		"malformed checksums": {func(_ *testing.T, u *updateTest) { u.github.files[ChecksumsFile] = []byte("x") }, errs.UpdateVerifyFailed},
		"oversized checksums": {func(_ *testing.T, u *updateTest) {
			u.github.files[ChecksumsFile] = make([]byte, maxChecksumsBytes+1)
		}, errs.UpdateFetchFailed},
		"path traversal": {func(t *testing.T, u *updateTest) {
			u.publish(makeArchive(t, u.github.asset, archiveEntry{name: "../" + binary, body: "x", mode: 0o755}))
		}, errs.UpdateVerifyFailed},
		"extra entry": {func(t *testing.T, u *updateTest) {
			u.publish(makeArchive(t, u.github.asset, archiveEntry{name: binary, body: "new binary", mode: 0o755}, archiveEntry{name: "x", body: "x"}))
		}, errs.UpdateVerifyFailed},
		"redirect to another host": {func(_ *testing.T, u *updateTest) { u.github.redirect = "https://example.com/" + u.github.asset }, errs.UpdateFetchFailed},
		"redirect without TLS":     {func(_ *testing.T, u *updateTest) { u.github.redirect = "http://github.com/" + u.github.asset }, errs.UpdateFetchFailed},
		"redirect loop": {func(_ *testing.T, u *updateTest) {
			u.github.redirect = "https://github.com" + downloadPath + "v1.0.0/" + u.github.asset
		}, errs.UpdateFetchFailed},
		"broken binary": {func(_ *testing.T, u *updateTest) {
			u.RunBinary = func(context.Context, string, ...string) (stdout, stderr []byte, err error) {
				return nil, []byte("bad format"), errors.New("exit status 1")
			}
		}, errs.UpdateVerifyFailed},
		"other program": {func(_ *testing.T, u *updateTest) {
			u.RunBinary = func(context.Context, string, ...string) (stdout, stderr []byte, err error) {
				return []byte("hello"), nil, nil
			}
		}, errs.UpdateVerifyFailed},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdateTest(t)
			tc.change(t, u)
			_, err := u.Apply(t.Context(), UpdateOptions{})
			wantCode(t, err, tc.code)
			u.unchanged(t)
			for _, request := range u.github.requests {
				if strings.HasPrefix(request, "example.com") {
					t.Error("the untrusted host was contacted")
				}
			}
			if err != nil && strings.Contains(err.Error(), "https://github.com/") {
				t.Errorf("the message contains a download URL: %v", err)
			}
		})
	}
}

func TestTrustedURLs(t *testing.T) {
	for raw, want := range map[string]bool{
		latestReleaseURL: true, "https://GitHub.com/x": true, "https://objects.githubusercontent.com/x": true,
		"http://github.com/x": false, "https://github.com.example.com/x": false, "https://github.com:8443/x": false,
		"https://user@github.com/x": false, "https://raw.githubusercontent.com/x": false, "file:///x": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := checkReleaseURL(u) == nil; got != want {
			t.Errorf("%s: trusted %v", raw, got)
		}
	}
}

func TestUpdateStopsIdleDaemon(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		u := newUpdateTest(t)
		requests := startFakeDaemon(t, `{"ok": true, "result": {}}`, true)
		got, err := u.Apply(t.Context(), UpdateOptions{NoSkill: true})
		if err != nil || !got.DaemonStopped || read(t, u.Executable) != "new binary" {
			t.Errorf("got %+v, %v", got, err)
		}
		if request := <-requests; !strings.Contains(request, `"action":"daemon.stop_if_idle"`) {
			t.Errorf("request: %s", request)
		}
	})
	t.Run("busy", func(t *testing.T) {
		u := newUpdateTest(t)
		startFakeDaemon(t, `{"ok": false, "error": {"error_code": "DAEMON_BUSY", "message": "busy", "details": {"active_requests": 2}}}`, false)
		_, err := u.Apply(t.Context(), UpdateOptions{})
		wantCode(t, err, errs.DaemonBusy)
		u.unchanged(t)
	})
	t.Run("does not exit", func(t *testing.T) {
		u := newUpdateTest(t)
		u.lockTimeout = 100 * time.Millisecond
		startFakeDaemon(t, `{"ok": true, "result": {}}`, false)
		_, err := u.Apply(t.Context(), UpdateOptions{})
		wantCode(t, err, errs.DaemonStopTimeout)
		u.unchanged(t)
	})
}

func TestUpdateSyncsSkill(t *testing.T) {
	for name, tc := range map[string]struct {
		installed SkillState
		opts      UpdateOptions
		runs      string
		status    SkillState
		warning   bool
	}{
		"missing":            {SkillNotInstalled, UpdateOptions{}, "skill status --json", SkillNotInstalled, false},
		"missing, requested": {SkillNotInstalled, UpdateOptions{WithSkill: true}, "skill status --json, skill install --json", SkillUpdated, false},
		"disabled":           {SkillOutdated, UpdateOptions{NoSkill: true}, "", "skipped", false},
		"current":            {SkillUpToDate, UpdateOptions{Force: true}, "skill status --json, skill install --json", SkillUpdated, false},
		"modified":           {SkillModified, UpdateOptions{WithSkill: true}, "skill status --json", "modified_skipped", true},
		"modified, forced":   {SkillModified, UpdateOptions{Force: true}, "skill status --json, skill install --force --json", SkillUpdated, false},
		"symlink":            {SkillSymlink, UpdateOptions{Force: true}, "skill status --json", SkillSymlink, true},
		"conflict":           {SkillConflict, UpdateOptions{}, "skill status --json", SkillConflict, true},
	} {
		t.Run(name, func(t *testing.T) {
			u := newUpdateTest(t)
			u.CurrentVersion = "1.0.0" // The Skill is synchronized even without a new release.
			u.skill = SkillReport{Path: filepath.Join("skills", "ghosthand", skillFile), Status: tc.installed, Message: "m"}
			got, err := u.Apply(t.Context(), tc.opts)
			if err != nil || got.Status != "up_to_date" || got.Skill.Status != tc.status || (got.Skill.Warning != "") != tc.warning {
				t.Errorf("got %+v, %v", got, err)
			}
			if runs := strings.Join(u.runs, ", "); runs != tc.runs {
				t.Errorf("ran %s, want %s", runs, tc.runs)
			}
			if strings.Contains(got.Text(), "WARNING") != tc.warning {
				t.Errorf("text: %q", got.Text())
			}
			u.unchanged(t)
		})
	}
	t.Run("failure", func(t *testing.T) {
		u := newUpdateTest(t)
		run := u.RunBinary
		u.RunBinary = func(ctx context.Context, executable string, args ...string) (stdout, stderr []byte, err error) {
			if args[0] == "skill" {
				return nil, []byte(`{"error_code": "SKILL_IO_ERROR", "message": "disk full", "details": {}}`), errors.New("exit status 1")
			}
			return run(ctx, executable, args...)
		}
		got, err := u.Apply(t.Context(), UpdateOptions{})
		if err != nil || got.Status != "updated" || got.Skill.Status != "error" || !strings.Contains(got.Skill.Warning, "disk full") {
			t.Errorf("a Skill error must not hide the update: %+v, %v", got, err)
		}
	})
	t.Run("checked first", func(t *testing.T) {
		u := newUpdateTest(t)
		write(t, filepath.Join(u.GlobalSkillsDir, "ghosthand"), "a file")
		_, err := u.Apply(t.Context(), UpdateOptions{WithSkill: true})
		wantCode(t, err, errs.SkillConflict)
		if u.github.requests != nil {
			t.Error("the update started despite a Skill conflict")
		}
	})
}

func TestUpdateRefusesLinkedExecutable(t *testing.T) {
	u := newUpdateTest(t)
	link := filepath.Join(t.TempDir(), "ghosthand.exe")
	symlink(t, u.Executable, link)
	real := u.Executable
	u.Executable = link
	_, err := u.Apply(t.Context(), UpdateOptions{})
	wantCode(t, err, errs.UpdateFailed)
	u.Executable = real
	u.unchanged(t)
}

// TestUpdateRealBinary updates to a freshly built binary, which then runs the Skill commands itself, and
// finally lets that binary uninstall itself while it is running.
func TestUpdateRealBinary(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("needs the Go toolchain")
	}
	u := newUpdateTest(t)
	built := filepath.Join(t.TempDir(), ExecutableName(runtime.GOOS))
	build := exec.Command(goTool, "build", "-ldflags", "-s -w -X github.com/skir-hz/ghosthand/internal/version.Version=1.0.0",
		"-o", built, "../../cmd/ghosthand")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	// Only now, because the build needs the real module and build caches.
	home := t.TempDir()
	for _, name := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME"} {
		t.Setenv(name, home)
	}
	u.publish(makeArchive(t, u.github.asset, archiveEntry{name: ExecutableName(runtime.GOOS), body: read(t, built), mode: 0o755}))
	u.RunBinary = runBinary
	u.Executable = filepath.Join(home, ".local", "bin", ExecutableName(runtime.GOOS))
	write(t, u.Executable, "old binary")

	got, err := u.Apply(t.Context(), UpdateOptions{WithSkill: true})
	if err != nil || got.NewVersion != "1.0.0" || got.Skill.Status != SkillInstalled {
		t.Fatalf("got %+v, %v", got, err)
	}
	if status(t, ProjectSkillsDir(home)).Status != SkillUpToDate {
		t.Error("the new binary did not install its Skill")
	}
	stdout, stderr, err := runBinary(t.Context(), u.Executable, "uninstall", "--json")
	var report UninstallReport
	if json.Unmarshal(stdout, &report) != nil || err != nil || !report.Removed || exists(u.Executable) {
		t.Errorf("self-removal: %s%s, %v", stdout, stderr, err)
	}
	if exists(u.Executable+oldSuffix) != (runtime.GOOS == "windows") {
		t.Errorf("left: %s", names(t, filepath.Dir(u.Executable)))
	}
}
