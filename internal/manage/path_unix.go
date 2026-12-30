//go:build !windows

package manage

import (
	"fmt"
	"path/filepath"
)

// registerPath never edits shell profiles; it only explains what to add.
func registerPath(dir string) (bool, []string, error) {
	if onProcessPath(dir, filepath.Clean) {
		return false, nil, nil
	}
	return false, []string{fmt.Sprintf(
		"Note: %s is not on PATH; add `export PATH=\"$HOME/.local/bin:$PATH\"` to your shell profile.", dir)}, nil
}
