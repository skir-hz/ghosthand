package ops

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/prompttest"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

func TestSudoPromptProcess(t *testing.T) {
	prompt := prompttest.New(t, prompttest.Answer{})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const review = `{"argv":["/bin/echo","review-only-marker"]}`
	for name, tc := range map[string]struct {
		answer prompttest.Answer
		want   string
		code   string
	}{
		"password":        {prompttest.Answer{Output: sudoSecret}, sudoSecret, ""},
		"no output":       {prompttest.Answer{}, "", ""},
		"endless output":  {prompttest.Answer{Output: strings.Repeat("x", 1<<20)}, strings.Repeat("x", promptOutputLimit), ""}, // Too long to be valid.
		"error":           {prompttest.Answer{Exit: 1, Output: "synthetic"}, "", errs.ApprovalUnavailable},
		"no desktop":      {prompttest.Answer{Exit: 2}, "", errs.ApprovalUnavailable},
		"timeout":         {prompttest.Answer{Exit: 3}, "", errs.ApprovalTimeout},
		"cancelled":       {prompttest.Answer{Exit: 4, Output: "synthetic"}, "", errs.ApprovalCancelled},
		"unknown failure": {prompttest.Answer{Exit: 5}, "", errs.ApprovalUnavailable},
	} {
		prompt.Set(tc.answer)
		got, err := runPrompt(t.Context(), executable, 30*time.Second, []byte(review))
		if string(got) != tc.want {
			t.Errorf("%s: got %.100q", name, got)
		}
		if tc.code != "" {
			wantErrorCode(t, name, err, tc.code)
		} else if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		call := prompt.Wait()
		if !slices.Equal(call.Args, []string{"__sudo-prompt"}) || call.Stdin != review ||
			strings.Contains(strings.Join(call.Env, "\n"), "review-only-marker") {
			t.Errorf("%s: the dialog got %q and %q", name, call.Args, call.Stdin)
		}
		if err != nil && strings.Contains(err.Error(), "synthetic") {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err = runPrompt(t.Context(), filepath.Join(t.TempDir(), "missing.exe"), time.Second, nil)
	wantErrorCode(t, "missing program", err, errs.ApprovalUnavailable)
}

func TestSudoPromptIsKilled(t *testing.T) {
	prompt := prompttest.New(t, prompttest.Answer{Hang: true, Output: sudoSecret})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	got, err := runPrompt(t.Context(), executable, 2*time.Second, nil)
	if wantErrorCode(t, "expired", err, errs.ApprovalTimeout); got != nil || time.Since(started) > 10*time.Second {
		t.Errorf("expired: %q after %v", got, time.Since(started))
	}
	if prompt.Called() { // The process may not get that far on a busy machine.
		prompt.WaitGone(prompt.Wait())
	}

	prompt.Set(prompttest.Answer{Hang: true})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := runPrompt(ctx, executable, time.Minute, nil)
		done <- err
	}()
	call := prompt.Wait()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceling did not end the dialog")
	}
	prompt.WaitGone(call)
	if _, err := runPrompt(ctx, executable, time.Minute, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled before: %v", err)
	}
}

// TestSudoAsksWithItsOwnExecutable covers the whole way from the request to the target and back.
func TestSudoAsksWithItsOwnExecutable(t *testing.T) {
	prompt := prompttest.New(t, prompttest.Answer{Output: sudoSecret})
	r := newSudoRemote(t, nil)
	r.approveSudo = approveOnDesktop
	r.sudo = started(func(cmd *sshtest.Command) int { _, _ = io.WriteString(cmd.Stdout, "ok"); return 3 })
	got, err := r.Sudo(t.Context(), root("/bin/echo", "发布\u202e"))
	if err != nil || *got.ExitCode != 3 || got.Stdout != "ok" {
		t.Errorf("%s, %v", toJSON(got), err)
	}
	call := prompt.Wait()
	if !strings.Contains(call.Stdin, `"\u53d1\u5e03\u202e"`) || strings.Contains(strings.Join(append(call.Env, call.Args...), "\n"), "GH-") {
		t.Errorf("the dialog got %q", call.Stdin)
	}
	prompt.Set(prompttest.Answer{Output: "bad\ninput"})
	_, err = r.Sudo(t.Context(), root("/bin/id"))
	wantDetails(t, "invalid password", err, errs.ApprovalUnavailable, notStarted("/srv/app"))
	prompt.Set(prompttest.Answer{Exit: 4})
	_, err = r.Sudo(t.Context(), root("/bin/id"))
	wantDetails(t, "cancelled", err, errs.ApprovalCancelled, notStarted("/srv/app"))
	if len(r.Commands()) != 1 {
		t.Errorf("commands %q", r.Commands())
	}
}
