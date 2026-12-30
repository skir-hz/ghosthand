package manage

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/ipc"
)

// ExecutableName returns the file name of the ghosthand binary on goos.
func ExecutableName(goos string) string {
	if goos == "windows" {
		return "ghosthand.exe"
	}
	return "ghosthand"
}

// PathRegistrar puts dir on the PATH of the user. It reports whether it changed a setting and returns
// notes for the user.
type PathRegistrar func(dir string) (changed bool, notes []string, err error)

// Installer copies the running binary to a directory on the user PATH and removes it again.
type Installer struct {
	BinDir          string
	SourceExe       string
	GlobalSkillsDir string
	ConfigPath      string
	RegisterPath    PathRegistrar

	// stopDaemon stops a running daemon and waits briefly until it is gone. It reports whether one was
	// stopped. Replaced by tests.
	stopDaemon func(ctx context.Context) bool
}

// NewInstaller returns an installer for the current user and the running executable.
func NewInstaller() (*Installer, error) {
	failed := func(err error) (*Installer, error) {
		return nil, errs.New(errs.InstallFailed, "Install failed: "+err.Error())
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return failed(err)
	}
	source, err := os.Executable()
	if err != nil {
		return failed(err)
	}
	if source, err = config.ResolvePath(source); err != nil {
		return failed(err)
	}
	configPath, err := ipc.UserConfigPath()
	if err != nil {
		return failed(err)
	}
	return &Installer{
		BinDir: filepath.Join(home, ".local", "bin"), SourceExe: source, GlobalSkillsDir: ProjectSkillsDir(home),
		ConfigPath: configPath, RegisterPath: registerPath, stopDaemon: stopDaemon,
	}, nil
}

// InstallReport is the result of Install.
type InstallReport struct {
	Launcher      string `json:"launcher"`
	Source        string `json:"source"`
	PathUpdated   bool   `json:"path_updated"`
	Config        string `json:"config"`
	ConfigCreated bool   `json:"config_created"`
	Message       string `json:"message"`
}

// UninstallReport is the result of Uninstall.
type UninstallReport struct {
	Launcher string `json:"launcher"`
	Removed  bool   `json:"removed"`
	Message  string `json:"message"`
}

func (in *Installer) target() string { return filepath.Join(in.BinDir, ExecutableName(runtime.GOOS)) }

// checkTarget returns the file info of target, or nil if it does not exist. Only a regular file may be
// replaced or removed.
func checkTarget(target string) (fs.FileInfo, error) {
	info, err := lstat(target)
	switch {
	case err != nil:
		return nil, errs.New(errs.InstallFailed, fmt.Sprintf("Cannot inspect %s: %v", target, err))
	case IsLink(target, info):
		return nil, errs.New(errs.InstallFailed, fmt.Sprintf(
			"Refusing to replace or remove symlinked launcher: %s (delete the link yourself if it is no longer needed)", target))
	case info != nil && !info.Mode().IsRegular():
		return nil, errs.New(errs.InstallFailed, "Launcher path exists and is not a regular file: "+target)
	}
	return info, nil
}

// Install copies the binary, registers its directory, and creates a missing config.toml. withSkill also
// installs the global Skill, whose report is nil otherwise. Skill conflicts are found before any change.
func (in *Installer) Install(ctx context.Context, withSkill, force bool) (InstallReport, *SkillReport, error) {
	failed := func(err error) (InstallReport, *SkillReport, error) {
		if _, structured := errs.As(err); !structured {
			err = errs.New(errs.InstallFailed, "Install failed: "+err.Error())
		}
		return InstallReport{}, nil, err
	}
	if withSkill {
		if err := SkillPreflightInstall(in.GlobalSkillsDir, force); err != nil {
			return failed(err)
		}
	}
	report := InstallReport{Launcher: in.target(), Source: in.SourceExe, Config: in.ConfigPath}
	line, err := in.installBinary(ctx, report.Launcher)
	if err != nil {
		return failed(err)
	}
	lines := []string{line}
	changed, notes, err := in.RegisterPath(in.BinDir)
	if err != nil {
		return failed(err)
	}
	report.PathUpdated = changed
	lines = append(lines, notes...)
	if report.ConfigCreated, err = EnsureDefaultConfig(in.ConfigPath, errs.InstallFailed, false); err != nil {
		return failed(err)
	}
	if report.ConfigCreated {
		lines = append(lines, "Created default config (sudo disabled): "+in.ConfigPath)
	}
	report.Message = strings.Join(lines, "\n")
	if !withSkill {
		return report, nil, nil
	}
	skill, err := SkillInstall(in.GlobalSkillsDir, in.GlobalSkillsDir, force)
	if err != nil {
		return failed(err)
	}
	return report, &skill, nil
}

func (in *Installer) installBinary(ctx context.Context, target string) (message string, err error) {
	existing, err := checkTarget(target)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(in.BinDir, 0o755); err != nil {
		return "", err
	}
	_ = os.Remove(target + oldSuffix)
	source, err := os.Open(in.SourceExe)
	if err != nil {
		return "", err
	}
	defer func() { _ = source.Close() }()
	if existing != nil {
		same, err := sameContent(source, existing, target)
		if err != nil {
			return "", err
		}
		if same {
			return "Launcher up to date: " + target, nil
		}
	}
	temp, err := copyExecutable(source, target)
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(temp) }() // Already gone after a successful rename.
	if err := retryBusy(func() error { return os.Rename(temp, target) }); err != nil {
		if existing == nil || runtime.GOOS != "windows" {
			return "", err
		}
		// Windows cannot overwrite a running program. Usually that is the daemon.
		in.stopDaemon(ctx)
		if err := replaceExecutable(temp, target); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("Installed launcher: %s (copied from %s)", target, in.SourceExe), nil
}

// sameContent compares source with the file at target and leaves source at its start.
func sameContent(source *os.File, targetInfo fs.FileInfo, target string) (bool, error) {
	info, err := source.Stat()
	if err != nil {
		return false, err
	}
	if os.SameFile(info, targetInfo) {
		return true, nil
	}
	if info.Size() != targetInfo.Size() {
		return false, nil
	}
	file, err := os.Open(target)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	want, err := sha256File(source)
	if err != nil {
		return false, err
	}
	got, err := sha256File(file)
	if err != nil {
		return false, err
	}
	_, err = source.Seek(0, io.SeekStart)
	return want == got, err
}

func sha256File(file io.Reader) (sum [sha256.Size]byte, err error) {
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	return [sha256.Size]byte(hash.Sum(nil)), err
}

// Uninstall stops the daemon and removes the installed binary. PATH, config.toml, and Skills stay.
func (in *Installer) Uninstall(ctx context.Context) (UninstallReport, error) {
	target := in.target()
	existing, err := checkTarget(target)
	if err != nil {
		return UninstallReport{}, err
	}
	report := UninstallReport{Launcher: target, Removed: existing != nil}
	var lines []string
	if in.stopDaemon(ctx) {
		lines = append(lines, "Stopped the ghosthand daemon.")
	}
	_ = os.Remove(target + oldSuffix)
	if existing == nil {
		lines = append(lines, "Launcher not installed: "+target)
	} else {
		leftover, err := removeExecutable(target)
		if err != nil {
			return UninstallReport{}, errs.New(errs.InstallFailed, fmt.Sprintf("Cannot remove %s: %v", target, err))
		}
		lines = append(lines, "Removed launcher: "+target)
		if leftover != "" {
			lines = append(lines, fmt.Sprintf("Note: the program is still running from %s; delete that file after it exits.", leftover))
		}
	}
	lines = append(lines, "PATH, config.toml, and installed Skills were left unchanged (see `ghosthand skill uninstall`).")
	report.Message = strings.Join(lines, "\n")
	return report, nil
}

const daemonStopWait = 3 * time.Second

// stopDaemon ignores errors: the caller finds out by itself whether its files are still in use.
func stopDaemon(ctx context.Context) bool {
	if _, err := (ipc.Request{Action: "daemon.stop"}).Do(ctx); err != nil {
		return false
	}
	for deadline := time.Now().Add(daemonStopWait); time.Now().Before(deadline) && ctx.Err() == nil; {
		if running, err := ipc.DaemonRunning(); err != nil || !running {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	return true
}

// onProcessPath reports whether dir is on the PATH of this process.
func onProcessPath(dir string, normalize func(string) string) bool {
	want := normalize(dir)
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		if entry != "" && normalize(entry) == want {
			return true
		}
	}
	return false
}

// oldSuffix marks a replaced binary that Windows could not delete because it was still running.
const oldSuffix = ".old"
