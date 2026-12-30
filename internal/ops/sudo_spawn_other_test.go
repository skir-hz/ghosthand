//go:build !windows

package ops

import (
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
)

func TestSudoNeedsAWindowsDesktop(t *testing.T) {
	r := newSudoRemote(t, nil)
	r.approveSudo = approveOnDesktop
	_, err := r.Sudo(r.observed(t.Context()), root("/bin/id"))
	wantDetails(t, "approval", err, errs.ApprovalUnavailable, notStarted("/srv/app"))
	if got := r.takeTimeline(); got != waitingEvent || len(r.Commands()) != 0 {
		t.Errorf("%s, commands %q", got, r.Commands())
	}
}
