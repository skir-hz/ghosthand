// Package prompttest replaces the sudo approval dialog in tests. The daemon runs the dialog as a process of
// its own executable, which is the test binary here. Only tests may import it.
package prompttest

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const dirEnv = "GHOSTHAND_TEST_PROMPT"

// exitUnexpected is the exit code of a dialog that no test has asked for.
const exitUnexpected = 99

// Answer is what the dialog does.
type Answer struct {
	Exit   int
	Output string
	Hang   bool // Wait until the process is killed.
}

// Call is what the dialog process has received.
type Call struct {
	PID   int
	Args  []string
	Env   []string
	Stdin string
}

// Main is the body of a TestMain function. Without it, a dialog process would run all tests again.
func Main(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "__sudo-prompt" {
		os.Exit(play())
	}
	os.Exit(m.Run())
}

func play() int {
	dir := os.Getenv(dirEnv)
	if dir == "" {
		return exitUnexpected
	}
	var answer Answer
	data, err := os.ReadFile(filepath.Join(dir, "answer"))
	if err != nil || json.Unmarshal(data, &answer) != nil {
		return exitUnexpected
	}
	stdin, _ := io.ReadAll(os.Stdin)
	data, _ = json.Marshal(Call{os.Getpid(), os.Args[1:], os.Environ(), string(stdin)})
	if os.WriteFile(filepath.Join(dir, "partial"), data, 0o600) != nil ||
		os.Rename(filepath.Join(dir, "partial"), filepath.Join(dir, "call")) != nil {
		return exitUnexpected
	}
	if answer.Hang {
		time.Sleep(5 * time.Minute)
	}
	_, _ = os.Stdout.WriteString(answer.Output)
	return answer.Exit
}

// Prompt is the dialog of one test.
type Prompt struct {
	t   *testing.T
	dir string
}

// New makes dialogs behave as answer until the test ends.
func New(t *testing.T, answer Answer) *Prompt {
	t.Helper()
	p := &Prompt{t, t.TempDir()}
	t.Setenv(dirEnv, p.dir)
	p.Set(answer)
	return p
}

// Set changes the answer and forgets the last call.
func (p *Prompt) Set(answer Answer) {
	p.t.Helper()
	_ = os.Remove(filepath.Join(p.dir, "call"))
	data, _ := json.Marshal(answer)
	if err := os.WriteFile(filepath.Join(p.dir, "answer"), data, 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// Called reports whether a dialog has received its request.
func (p *Prompt) Called() bool {
	_, err := os.Stat(filepath.Join(p.dir, "call"))
	return err == nil
}

// Wait returns the last call, and waits for it if there is none yet.
func (p *Prompt) Wait() (call Call) {
	p.t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !p.Called(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			p.t.Fatal("the approval dialog was not started")
		}
	}
	data, err := os.ReadFile(filepath.Join(p.dir, "call"))
	if err == nil {
		err = json.Unmarshal(data, &call)
	}
	if err != nil {
		p.t.Fatal(err)
	}
	return call
}

// WaitGone waits until the process of the call has ended. It only works on Windows, like the dialog.
func (p *Prompt) WaitGone(call Call) {
	p.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		process, err := os.FindProcess(call.PID)
		if err != nil {
			return
		}
		_ = process.Release()
		if time.Now().After(deadline) {
			p.t.Fatal("the approval dialog is still running")
		}
	}
}
