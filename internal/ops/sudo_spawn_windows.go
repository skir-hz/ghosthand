package ops

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sudoprompt"
)

const (
	promptKillGrace = 3 * time.Second
	// promptOutputLimit is more than a valid password can have, so that a longer one is not cut to a valid one.
	promptOutputLimit = 512
)

// approveOnDesktop asks the user with the approval dialog of this program.
func approveOnDesktop(ctx context.Context, review []byte) ([]byte, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, errs.New(errs.ApprovalUnavailable, "Could not open the local password dialog")
	}
	return runPrompt(ctx, executable, sudoprompt.DefaultDialogTimeout, review)
}

// runPrompt runs the approval dialog as a process of its own and kills it after limit, or once ctx is done.
// The review and the password only go through private pipes.
func runPrompt(ctx context.Context, executable string, limit time.Duration, review []byte) ([]byte, error) {
	promptCtx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(promptCtx, executable, "__sudo-prompt")
	cmd.Stdin = bytes.NewReader(review)
	cmd.WaitDelay = promptKillGrace
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	stdout, err := cmd.StdoutPipe() // Read right here, because os/exec would leave copies of the password.
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errs.New(errs.ApprovalUnavailable, "Could not open the local password dialog")
	}
	output := make(chan []byte, 1)
	go func() {
		data := make([]byte, promptOutputLimit)
		n, _ := io.ReadFull(stdout, data)
		_, _ = io.Copy(io.Discard, stdout)
		output <- data[:n]
	}()
	var password []byte
	readOK := false // An answer that was never read must not pass for an empty one.
	select {
	case password = <-output:
		readOK = true
	case <-promptCtx.Done():
		select { // The end of the killed process ends the read.
		case password = <-output:
			readOK = true
		case <-time.After(promptKillGrace):
			go func() { clear(<-output) }()
		}
	}
	err = cmd.Wait()
	switch code := cmd.ProcessState.ExitCode(); {
	case ctx.Err() != nil:
		err = ctx.Err()
	case err == nil && promptCtx.Err() == nil && readOK && code == sudoprompt.ExitApproved:
		return password, nil
	case code == sudoprompt.ExitCancelled:
		err = errs.New(errs.ApprovalCancelled, "User cancelled sudo approval")
	case code == sudoprompt.ExitTimeout, errors.Is(promptCtx.Err(), context.DeadlineExceeded):
		err = errs.New(errs.ApprovalTimeout, "The 120-second approval period expired")
	default:
		err = approvalUnavailable()
	}
	clear(password)
	return nil, err
}
