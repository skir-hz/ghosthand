//go:build !windows

package ops

import (
	"context"

	"github.com/skir-hz/ghosthand/internal/errs"
)

// approveOnDesktop denies every request, because the approval dialog only exists on Windows.
func approveOnDesktop(context.Context, []byte) ([]byte, error) {
	return nil, errs.New(errs.ApprovalUnavailable, "An interactive Windows desktop is required")
}
