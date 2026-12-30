package manage

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
	"github.com/skir-hz/ghosthand/internal/version"
)

const (
	repositoryURL    = "https://github.com/skir-hz/ghosthand"
	latestReleaseURL = "https://api.github.com/repos/skir-hz/ghosthand/releases/latest"

	maxReleaseBytes   = 4 << 20
	maxChecksumsBytes = 1 << 20
	maxArchiveBytes   = 128 << 20

	metadataTimeout = 30 * time.Second
	downloadTimeout = 10 * time.Minute
	smokeTimeout    = 5 * time.Second
	skillTimeout    = 30 * time.Second
	lockTimeout     = 5 * time.Second
)

var trustedHosts = []string{
	"api.github.com", "github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com",
}

// checkReleaseURL allows only HTTPS on the hosts that GitHub serves releases from.
func checkReleaseURL(u *url.URL) error {
	if u.Scheme != "https" || !slices.Contains(trustedHosts, strings.ToLower(u.Host)) || u.User != nil {
		return fmt.Errorf("refusing untrusted update URL %s://%s", u.Scheme, u.Host)
	}
	return nil
}

// UpdateOptions are the flags of the update command.
type UpdateOptions struct {
	Check     bool // Only report. The CLI rejects it with Force; the Skill options have no effect.
	WithSkill bool // Install a missing global Skill.
	NoSkill   bool // Leave the global Skill alone.
	Force     bool // Overwrite a modified global Skill.
}

// UpdateCheckReport is the result of `update --check`.
type UpdateCheckReport struct {
	Check          bool   `json:"check"`
	Status         string `json:"status"` // "up_to_date" or "update_available".
	CurrentVersion string `json:"current_version"`
	LatestVersion  string `json:"latest_version"`
	Asset          string `json:"asset"`
	ReleaseURL     string `json:"release_url"`
}

// Text renders the report for people.
func (r UpdateCheckReport) Text() string {
	if r.Status == "up_to_date" {
		return fmt.Sprintf("ghosthand %s is already up to date (latest release: %s)\n", r.CurrentVersion, r.LatestVersion)
	}
	return fmt.Sprintf("Update available: ghosthand %s -> %s (%s)\n%s\nRun `ghosthand update` to install it.\n",
		r.CurrentVersion, r.LatestVersion, r.Asset, r.ReleaseURL)
}

// SkillSync tells what an update did with the global Skill. Besides the values of SkillState, Status can
// be "skipped", "modified_skipped", or "error".
type SkillSync struct {
	Path    string     `json:"path,omitempty"`
	Status  SkillState `json:"status"`
	Warning string     `json:"warning,omitempty"`
	Message string     `json:"message"`
}

// UpdateReport is the result of an applied update.
type UpdateReport struct {
	Status        string    `json:"status"` // "up_to_date" or "updated".
	OldVersion    string    `json:"old_version"`
	NewVersion    string    `json:"new_version"`
	LatestVersion string    `json:"latest_version"`
	Executable    string    `json:"executable"`
	DaemonStopped bool      `json:"daemon_stopped"`
	Skill         SkillSync `json:"skill"`
}

// Text renders the report for people.
func (r UpdateReport) Text() string {
	var b strings.Builder
	if r.Status == "up_to_date" {
		fmt.Fprintf(&b, "ghosthand %s is already up to date (latest release: %s)\n", r.NewVersion, r.LatestVersion)
	} else {
		fmt.Fprintf(&b, "Updated ghosthand: %s -> %s\n", r.OldVersion, r.NewVersion)
	}
	if r.DaemonStopped {
		b.WriteString("Stopped background daemon (it will restart automatically on the next command).\n")
	}
	if r.Skill.Warning != "" {
		fmt.Fprintf(&b, "WARNING: %s\n", r.Skill.Warning)
	} else if r.Skill.Status != SkillNotInstalled {
		b.WriteString(r.Skill.Message + "\n")
	}
	if r.Status == "updated" {
		b.WriteString("Note: project-level Skills are not updated; run `ghosthand skill install --project .` in each project directory.\n")
	}
	return b.String()
}

// Updater replaces the running binary with the latest GitHub release.
type Updater struct {
	Executable      string
	CurrentVersion  string
	GOOS, GOARCH    string
	GlobalSkillsDir string

	// Transport sends the requests, whose URLs have passed checkReleaseURL. RunBinary runs a ghosthand
	// binary and returns its output even if it fails. Only tests replace them.
	Transport http.RoundTripper
	RunBinary func(ctx context.Context, executable string, args ...string) (stdout, stderr []byte, err error)

	metaTimeout time.Duration
	lockTimeout time.Duration
}

// NewUpdater returns an updater for the running executable.
func NewUpdater() (*Updater, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, errs.New(errs.UpdateFailed, "Cannot locate the running executable: "+err.Error())
	}
	skillsDir, err := GlobalSkillsDir()
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true // The size limits and digests apply to the bytes as published.
	return &Updater{
		Executable: executable, CurrentVersion: version.Version, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH,
		GlobalSkillsDir: skillsDir, Transport: transport, RunBinary: runBinary, metaTimeout: metadataTimeout, lockTimeout: lockTimeout,
	}, nil
}

func runBinary(ctx context.Context, executable string, args ...string) (stdout, stderr []byte, err error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	hideWindow(cmd)
	cmd.WaitDelay = time.Second
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.Bytes(), errOut.Bytes(), err
}

type release struct {
	version               semver
	asset                 string
	archiveURL, checksums string
}

// latest fetches the latest release. Its assets are only required if it is newer than this binary.
func (u *Updater) latest(ctx context.Context) (r release, newer bool, err error) {
	failed := func(format string, args ...any) (release, bool, error) {
		return release{}, false, errs.New(errs.UpdateCheckFailed, fmt.Sprintf(format, args...))
	}
	current, err := parseSemver(u.CurrentVersion)
	if err != nil {
		return failed("Cannot compare versions: %v", err)
	}
	// Reports an unsupported platform before any network access.
	if _, err := AssetName(u.CurrentVersion, u.GOOS, u.GOARCH); err != nil {
		return release{}, false, err
	}
	var body bytes.Buffer
	if err := u.fetch(ctx, latestReleaseURL, maxReleaseBytes, u.metaTimeout, errs.UpdateCheckFailed, &body); err != nil {
		return release{}, false, err
	}
	var payload struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body.Bytes(), &payload); err != nil {
		return failed("GitHub returned an invalid release description: %v", err)
	}
	if r.version, err = parseSemver(payload.TagName); err != nil {
		return failed("The latest release has an unexpected tag: %v", err)
	}
	if r.asset, err = AssetName(r.version.String(), u.GOOS, u.GOARCH); err != nil {
		return release{}, false, err
	}
	for _, asset := range payload.Assets {
		switch asset.Name {
		case r.asset:
			r.archiveURL = asset.URL
		case ChecksumsFile:
			r.checksums = asset.URL
		}
	}
	if current.compare(r.version) >= 0 {
		return r, false, nil
	}
	if r.archiveURL == "" {
		return failed("Release %s has no %s yet; retry later", r.version, r.asset)
	}
	if r.checksums == "" {
		return release{}, false, errs.New(errs.UpdateVerifyFailed,
			fmt.Sprintf("Release %s has no %s, so the download cannot be verified", r.version, ChecksumsFile))
	}
	return r, true, nil
}

// fetch copies the body behind rawURL to dst. It fails with UPDATE_TIMEOUT, or else with errCode.
func (u *Updater) fetch(ctx context.Context, rawURL string, limit int64, timeout time.Duration, errCode string, dst io.Writer) error {
	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	err := u.get(ctx, rawURL, limit, dst)
	if err == nil || parent.Err() != nil {
		return errors.Join(err, parent.Err())
	}
	if _, structured := errs.As(err); structured {
		return err
	}
	if netErr := net.Error(nil); ctx.Err() != nil || errors.As(err, &netErr) && netErr.Timeout() {
		return errs.New(errs.UpdateTimeout, "Timed out while contacting GitHub; check the network and retry")
	}
	if wrapped := (*url.Error)(nil); errors.As(err, &wrapped) {
		err = wrapped.Err // Drops the URL, which contains a temporary signature after a redirect.
	}
	return errs.New(errCode, fmt.Sprintf("Cannot fetch the release from GitHub: %v", err))
}

// get requests rawURL and follows redirects, but only to trusted hosts.
func (u *Updater) get(ctx context.Context, rawURL string, limit int64, dst io.Writer) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	if err := checkReleaseURL(request.URL); err != nil {
		return err
	}
	request.Header.Set("User-Agent", "ghosthand/"+u.CurrentVersion)
	request.Header.Set("Accept", "application/octet-stream")
	if rawURL == latestReleaseURL {
		request.Header.Set("Accept", "application/vnd.github+json")
	}
	client := http.Client{Transport: u.Transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("too many redirects")
		}
		return checkReleaseURL(next.URL)
	}}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	switch {
	case response.StatusCode == http.StatusNotFound:
		return errors.New("no published release found (HTTP 404)")
	case response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("GitHub refused the request, probably because of its rate limit (HTTP %d); retry later", response.StatusCode)
	case response.StatusCode != http.StatusOK:
		return fmt.Errorf("unexpected HTTP status %d", response.StatusCode)
	}
	written, err := io.Copy(dst, io.LimitReader(response.Body, limit+1))
	if err == nil && written > limit {
		err = fmt.Errorf("the response exceeds the limit of %d bytes", limit)
	}
	return err
}

// Check compares this binary with the latest release and changes nothing.
func (u *Updater) Check(ctx context.Context) (UpdateCheckReport, error) {
	latest, newer, err := u.latest(ctx)
	if err != nil {
		return UpdateCheckReport{}, err
	}
	report := UpdateCheckReport{
		Check: true, Status: "up_to_date", CurrentVersion: u.CurrentVersion, LatestVersion: latest.version.String(),
		Asset: latest.asset, ReleaseURL: repositoryURL + "/releases/tag/v" + latest.version.String(),
	}
	if newer {
		report.Status = "update_available"
	}
	return report, nil
}

// Apply installs the latest release if it is newer and then synchronizes the global Skill. Problems with
// the Skill are only reported as a warning once the binary has been handled.
func (u *Updater) Apply(ctx context.Context, opts UpdateOptions) (UpdateReport, error) {
	if info, err := os.Lstat(u.Executable); err != nil {
		return UpdateReport{}, updateFailed("Cannot inspect the running executable", err)
	} else if IsLink(u.Executable, info) || !info.Mode().IsRegular() {
		return UpdateReport{}, errs.New(errs.UpdateFailed,
			"Refusing to replace an executable that is not a regular file: "+u.Executable+"; run `ghosthand update` from its real location")
	}
	if opts.WithSkill {
		bundle, err := inspectSkill(u.GlobalSkillsDir)
		if err == nil {
			err = bundle.writable()
		}
		if err != nil {
			return UpdateReport{}, err
		}
	}
	latest, newer, err := u.latest(ctx)
	if err != nil {
		return UpdateReport{}, err
	}
	report := UpdateReport{
		Status: "up_to_date", OldVersion: u.CurrentVersion, NewVersion: u.CurrentVersion,
		LatestVersion: latest.version.String(), Executable: u.Executable,
	}
	if newer {
		report.Status = "updated"
		if report.NewVersion, report.DaemonStopped, err = u.replace(ctx, latest); err != nil {
			return UpdateReport{}, err
		}
	}
	report.Skill = u.syncSkill(ctx, opts)
	return report, nil
}

func updateFailed(what string, err error) error {
	return errs.New(errs.UpdateFailed, fmt.Sprintf("%s: %v", what, err))
}

func (u *Updater) replace(ctx context.Context, latest release) (newVersion string, daemonStopped bool, err error) {
	temp, err := u.download(ctx, latest)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = retryBusy(func() error { return os.Remove(temp) }) }() // Gone after success.
	if newVersion, err = u.smokeTest(ctx, temp); err != nil {
		return "", false, err
	}
	// The lock keeps other commands from starting a daemon of the old version meanwhile.
	lock, daemonStopped, err := u.lockDaemon(ctx)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = lock.Release() }()
	if err := replaceExecutable(temp, u.Executable); err != nil {
		return "", false, updateFailed("Cannot replace "+u.Executable, err)
	}
	return newVersion, daemonStopped, nil
}

// download stores the verified binary of the release next to the executable and returns its path.
func (u *Updater) download(ctx context.Context, latest release) (string, error) {
	unverified := func(err error) error {
		return errs.New(errs.UpdateVerifyFailed, fmt.Sprintf("Cannot verify the release: %v", err))
	}
	var checksums bytes.Buffer
	if err := u.fetch(ctx, latest.checksums, maxChecksumsBytes, u.metaTimeout, errs.UpdateFetchFailed, &checksums); err != nil {
		return "", err
	}
	sums, err := ParseChecksums(checksums.Bytes())
	if err != nil {
		return "", unverified(err)
	}
	want, ok := sums[latest.asset]
	if !ok {
		return "", unverified(fmt.Errorf("%s does not list %s", ChecksumsFile, latest.asset))
	}

	archive, err := createSibling(u.Executable, ".download", 0o600)
	if err != nil {
		return "", updateFailed("Cannot write to "+filepath.Dir(u.Executable), err)
	}
	defer func() {
		_ = archive.Close()
		_ = retryBusy(func() error { return os.Remove(archive.Name()) })
	}()
	if err := u.fetch(ctx, latest.archiveURL, maxArchiveBytes, downloadTimeout, errs.UpdateFetchFailed, archive); err != nil {
		return "", err
	}
	size, err := archive.Seek(0, io.SeekCurrent)
	if err != nil {
		return "", updateFailed("Cannot read the download", err)
	}
	sum, err := sha256File(io.NewSectionReader(archive, 0, size))
	if err != nil {
		return "", updateFailed("Cannot read the download", err)
	}
	if got := hex.EncodeToString(sum[:]); got != want {
		return "", unverified(fmt.Errorf("SHA-256 mismatch for %s: got %s, want %s", latest.asset, got, want))
	}

	reader, writer := io.Pipe()
	unpacked := make(chan error, 1)
	go func() {
		err := extractBinary(archive, size, latest.asset, u.GOOS, writer)
		_ = writer.CloseWithError(err)
		unpacked <- err
	}()
	temp, err := copyExecutable(reader, u.Executable)
	_ = reader.Close() // Unblocks the goroutine if writing failed.
	if unpackErr := <-unpacked; unpackErr != nil && !errors.Is(unpackErr, io.ErrClosedPipe) {
		return "", unverified(unpackErr)
	}
	if err != nil {
		return "", updateFailed("Cannot write to "+filepath.Dir(u.Executable), err)
	}
	return temp, nil
}

// smokeTest makes sure that the downloaded binary runs on this machine and returns its version.
func (u *Updater) smokeTest(ctx context.Context, binary string) (string, error) {
	runCtx, cancel := context.WithTimeout(ctx, smokeTimeout)
	defer cancel()
	stdout, stderr, err := u.RunBinary(runCtx, binary, "--version")
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	newVersion, ok := strings.CutPrefix(strings.TrimSpace(string(stdout)), "ghosthand ")
	if err == nil && ok {
		return newVersion, nil
	}
	if err == nil {
		err = fmt.Errorf("unexpected output %q", stdout)
	}
	return "", errs.New(errs.UpdateVerifyFailed, strings.TrimSpace(
		fmt.Sprintf("The downloaded binary does not work, so nothing was replaced: %v %s", err, stderr)))
}

// lockDaemon stops an idle daemon and takes its lock. It never interrupts requests.
func (u *Updater) lockDaemon(ctx context.Context) (lock *ipc.Lock, stopped bool, err error) {
	path, err := ipc.LockPath()
	if err != nil {
		return nil, false, updateFailed("Cannot locate the daemon lock", err)
	}
	lock, err = ipc.TryLock(path)
	if err == nil {
		return lock, false, nil
	}
	if !errors.Is(err, ipc.ErrLocked) {
		return nil, false, updateFailed("Cannot lock "+path, err)
	}
	_, err = ipc.Request{Action: "daemon.stop_if_idle"}.Do(ctx)
	switch structured, _ := errs.As(err); {
	case err == nil:
		stopped = true
	case structured == nil:
		return nil, false, err
	case structured.ErrorCode == errs.DaemonBusy:
		return nil, false, errs.WithDetails(errs.DaemonBusy, "Cannot update while the daemon has active in-flight requests; "+
			"wait for them to finish and retry", structured.Details)
	case structured.ErrorCode != errs.DaemonNotRunning && structured.ErrorCode != errs.DaemonStopping:
		return nil, false, structured
	}
	for deadline := time.Now().Add(u.lockTimeout); time.Now().Before(deadline); {
		if lock, err = ipc.TryLock(path); err == nil {
			return lock, stopped, nil
		}
		if !errors.Is(err, ipc.ErrLocked) {
			return nil, false, updateFailed("Cannot lock "+path, err)
		}
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, false, errs.New(errs.DaemonStopTimeout, "Timed out waiting for the ghosthand daemon to exit; "+
		"run `ghosthand daemon stop` and retry")
}

// syncSkill lets the installed binary update the global Skill, because only that binary contains the
// templates of the new version.
func (u *Updater) syncSkill(ctx context.Context, opts UpdateOptions) SkillSync {
	if opts.NoSkill {
		return SkillSync{Status: "skipped", Message: "Skill sync skipped (--no-skill)"}
	}
	current, err := u.runSkill(ctx, "status")
	if err != nil {
		return SkillSync{Status: "error", Warning: fmt.Sprintf("Could not inspect global Skill: %v", err),
			Message: fmt.Sprintf("Skill check failed: %v", err)}
	}
	sync := SkillSync{Path: current.Path, Status: current.Status, Message: current.Message}
	args := []string{"install"}
	switch {
	case current.Status == SkillSymlink || current.Status == SkillConflict:
		sync.Warning = current.Message
		return sync
	case current.Status == SkillNotInstalled && !opts.WithSkill:
		return sync
	case current.Status == SkillModified && !opts.Force:
		sync.Status = "modified_skipped"
		sync.Warning = fmt.Sprintf("Global Skill at %s was modified locally and was kept unchanged; "+
			"run `ghosthand skill install --force` to overwrite it.", filepath.Dir(current.Path))
		sync.Message = "Skill modified (skipped): " + filepath.Dir(current.Path)
		return sync
	case current.Status == SkillModified:
		args = append(args, "--force")
	}
	installed, err := u.runSkill(ctx, args...)
	if err != nil {
		sync.Status = "error"
		sync.Warning = fmt.Sprintf("Could not update global Skill: %v", err)
		sync.Message = fmt.Sprintf("Skill update failed: %v", err)
		return sync
	}
	return SkillSync{Path: installed.Path, Status: installed.Status, Message: installed.Message}
}

func (u *Updater) runSkill(ctx context.Context, args ...string) (SkillReport, error) {
	ctx, cancel := context.WithTimeout(ctx, skillTimeout)
	defer cancel()
	stdout, stderr, err := u.RunBinary(ctx, u.Executable, append(append([]string{"skill"}, args...), "--json")...)
	var failure struct {
		Message string `json:"message"`
	}
	if err != nil {
		if json.Unmarshal(stderr, &failure) == nil && failure.Message != "" {
			err = errors.New(failure.Message)
		}
		return SkillReport{}, err
	}
	var report SkillReport
	if err := json.Unmarshal(stdout, &report); err != nil || report.Status == "" {
		return SkillReport{}, errors.New("the ghosthand binary printed an unexpected Skill report")
	}
	return report, nil
}
