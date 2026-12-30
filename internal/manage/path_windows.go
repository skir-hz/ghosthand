package manage

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// registerPath appends dir to the PATH of the user in HKCU\Environment unless it is there already.
func registerPath(dir string) (bool, []string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, nil, fmt.Errorf("cannot open the user environment: %w", err)
	}
	defer func() { _ = key.Close() }()
	value, kind, err := key.GetStringValue("Path")
	switch {
	case errors.Is(err, registry.ErrNotExist):
		value, kind = "", registry.EXPAND_SZ
	case errors.Is(err, registry.ErrUnexpectedType):
		return false, nil, errs.New(errs.InstallFailed,
			fmt.Sprintf("User PATH has an unexpected registry type; add %s manually", dir))
	case err != nil:
		return false, nil, fmt.Errorf("cannot read the user PATH: %w", err)
	}
	updated, changed := appendPathEntry(value, dir)
	if !changed {
		if onProcessPath(dir, normalizePathEntry) {
			return false, nil, nil
		}
		return false, []string{dir + " is already on the user PATH; open a new terminal to use `ghosthand`."}, nil
	}
	write := key.SetExpandStringValue // Keeps entries such as %USERPROFILE%\bin working.
	if kind == registry.SZ {
		write = key.SetStringValue
	}
	if err := write("Path", updated); err != nil {
		return false, nil, fmt.Errorf("cannot update the user PATH: %w", err)
	}
	broadcastEnvironmentChange()
	return true, []string{fmt.Sprintf("Added %s to the user PATH; open a new terminal to use `ghosthand`.", dir)}, nil
}

// normalizePathEntry returns the comparison key of one PATH entry.
func normalizePathEntry(entry string) string {
	entry = filepath.Clean(expandEnv(strings.Trim(strings.TrimSpace(entry), `"`)))
	return strings.ToLower(strings.TrimRight(entry, `\`))
}

// appendPathEntry adds dir to a PATH value and leaves the other entries untouched.
func appendPathEntry(value, dir string) (updated string, changed bool) {
	want := normalizePathEntry(dir)
	for entry := range strings.SplitSeq(value, ";") {
		if strings.TrimSpace(entry) != "" && normalizePathEntry(entry) == want {
			return value, false
		}
	}
	if value = strings.TrimRight(value, ";"); value == "" {
		return dir, true
	}
	return value + ";" + dir, true
}

var procSendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")

// broadcastEnvironmentChange lets Explorer pass the new PATH to terminals that it starts from now on. A
// failure only means that the user has to sign in again, so it is ignored.
func broadcastEnvironmentChange() {
	const (
		hwndBroadcast   = 0xffff
		wmSettingChange = 0x001a
		smtoAbortIfHung = 0x0002
		timeoutMS       = 5000
	)
	area, _ := windows.UTF16PtrFromString("Environment")
	_, _, _ = procSendMessageTimeout.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(area)),
		smtoAbortIfHung, timeoutMS, 0)
}
