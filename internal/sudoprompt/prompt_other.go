//go:build !windows

package sudoprompt

import "io"

// Run denies every request, because the approval dialog only exists on Windows.
func Run(io.Reader, io.Writer) int { return ExitUnavailable }
