package daemon

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/prompttest"
	"github.com/skir-hz/ghosthand/internal/sshtest"
)

func TestMain(m *testing.M) { prompttest.Main(m) }

const sudoSecret = "synthetic-密码"

var gateRE = regexp.MustCompile(`(GH-AUTH-[0-9a-f]{32}).* (GH-READY-[0-9a-f]{32}) ([0-9a-f]{32}) `)

// playSudo plays sudo and a command that prints "root".
func playSudo(cmd *sshtest.Command) int {
	tokens := gateRE.FindStringSubmatch(cmd.Line)
	if tokens == nil {
		return 127
	}
	stdin := bufio.NewReader(cmd.Stdin)
	for _, step := range []struct{ print, want string }{{tokens[1], sudoSecret}, {tokens[2], tokens[3]}} {
		_, _ = io.WriteString(cmd.Stderr, step.print)
		if line, _ := stdin.ReadString('\n'); line != step.want+"\n" {
			return 1
		}
	}
	_, _ = io.WriteString(cmd.Stdout, "root\n")
	return 0
}

// granted is the error code of a request that sudo is enabled for. There is no dialog outside of Windows.
func granted() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	return errs.ApprovalUnavailable
}

var sudoParams = obj{"argv": []string{"/usr/bin/id", "-un"}}

func (h *harness) allowSudo() { writeFile(h.t, h.configPath, "enable_sudo = true\n") }

func TestSudoOverIPC(t *testing.T) {
	prompt := prompttest.New(t, prompttest.Answer{Output: sudoSecret})
	h, server := newRemoteHarness(t, playSudo)
	params := obj{"argv": []string{"/usr/bin/id", "-un"}, "cwd": "sub", "timeout": 7}

	envFile := filepath.Join(h.project, "other.env")
	writeFile(t, envFile, server.DotEnv("/srv/app"))
	for name, extra := range map[string]obj{"project": nil, "env file": {"project_dir": nil, "env_file": envFile}} {
		got := h.request("sudo", params, extra)
		if got.code() != errs.SudoDisabled {
			t.Fatalf("%s: %+v", name, got.Error)
		}
		details := got.Error.Details
		id, _ := details["request_id"].(string)
		target, _ := details["target"].(string)
		want := 6
		if extra != nil {
			want++
			if details["env_file"] != envFile {
				t.Errorf("%s: %v", name, details)
			}
		}
		if len(details) != want || len(id) != 12 || !strings.HasPrefix(target, "dev@127.0.0.1") || details["cwd"] != "sub" || details["process_state"] != "not_started" ||
			details["config_path"] != h.configPath || details["project_dir"] != h.project {
			t.Errorf("%s: %v", name, details)
		}
	}
	if server.Accepted() != 0 || prompt.Called() {
		t.Error("a disabled request must neither connect nor ask")
	}

	h.allowSudo()
	c := h.start("sudo", params, obj{"events": true})
	if got := c.read(); got.Event != "sudo_approval_waiting" {
		t.Errorf("first frame: %+v", got)
	}
	if runtime.GOOS == "windows" {
		if got := c.read(); got.Event != "sudo_approved" {
			t.Errorf("second frame: %+v", got)
		}
	}
	for name, got := range map[string]frame{"with events": c.read(), "without events": h.request("sudo", params, nil)} {
		if got.OK == nil || got.code() != granted() {
			t.Errorf("%s: %+v", name, got)
		}
		if granted() != "" {
			continue
		}
		for _, want := range []string{`"exit_code":0,"stdout":"root\n"`, `"process_state":"exited"`, `"cwd":"/srv/app/sub"`, `"target":"dev@127.0.0.1`} {
			if !strings.Contains(string(got.Result), want) {
				t.Errorf("%s: no %s in %s", name, want, got.Result)
			}
		}
		if review := prompt.Wait().Stdin; !strings.Contains(review, `"timeout_seconds": 7`) || !strings.Contains(review, `"cwd": "/srv/app/sub"`) {
			t.Errorf("%s: review %s", name, review)
		}
	}
	if got := h.request("sudo", obj{"argv": []string{"id"}}, nil); got.code() != errs.InvalidArgument || got.Error.Details["process_state"] != "not_started" {
		t.Errorf("relative program: %+v", got.Error)
	}
}

// TestSudoIgnoresTheEnvironment makes sure that the switch of the MCP server does not work for the daemon.
func TestSudoIgnoresTheEnvironment(t *testing.T) {
	const name = "SSH_MCP_ENABLE_SUDO"
	t.Setenv(name, "1")
	prompt := prompttest.New(t, prompttest.Answer{Output: sudoSecret})
	h, server := newRemoteHarness(t, playSudo)
	writeFile(t, filepath.Join(h.project, ".ghosthand.env"), server.DotEnv("/srv/app")+name+"=1\n")
	expect := func(step string) {
		t.Helper()
		if got := h.request("sudo", sudoParams, nil); got.code() != errs.SudoDisabled {
			t.Errorf("%s: %+v", step, got.Error)
		}
	}
	expect("no policy file")
	writeFile(t, h.configPath, "enable_sudo = false\n")
	expect("disabled")
	if server.Accepted() != 0 || prompt.Called() {
		t.Error("a disabled request must neither connect nor ask")
	}
	if got := h.request("ls", obj{}, nil); got.code() != "" {
		t.Errorf("the project itself must work: %+v", got.Error)
	}
}

func TestSudoPolicyIsReloaded(t *testing.T) {
	prompt := prompttest.New(t, prompttest.Answer{Output: sudoSecret})
	h, _ := newRemoteHarness(t, playSudo)
	expect := func(step, code string) {
		t.Helper()
		for range 2 {
			if got := h.request("sudo", sudoParams, nil); got.code() != code {
				t.Errorf("%s: %+v, want %q", step, got.Error, code)
			}
		}
	}
	projects := func(dir string) string { return fmt.Sprintf("sudo_projects = ['%s']\n", dir) }
	expect("no file", errs.SudoDisabled)
	writeFile(t, h.configPath, projects(h.project))
	expect("project", granted())
	writeFile(t, h.configPath, projects(filepath.Dir(h.project)))
	expect("another project", errs.SudoDisabled)
	h.allowSudo()
	expect("everywhere", granted())
	for _, content := range []string{"enable_sudo = tru\n", "enable_sudo = true\nenable_sudo_ = true\n", "enable_sudo = 1\n"} {
		writeFile(t, h.configPath, content)
		prompt.Set(prompttest.Answer{Output: sudoSecret})
		expect(content, errs.ConfigInvalid)
		if got := h.request("ls", obj{}, nil); got.code() != errs.ConfigInvalid || prompt.Called() {
			t.Errorf("%q: %+v", content, got.Error)
		}
	}
	h.allowSudo()
	expect("repaired", granted())
	if err := os.Remove(h.configPath); err != nil {
		t.Fatal(err)
	}
	expect("deleted", errs.SudoDisabled)
}

func TestDisconnectEndsPendingApproval(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("the approval dialog only exists on Windows")
	}
	prompt := prompttest.New(t, prompttest.Answer{Hang: true})
	h, _ := newRemoteHarness(t, playSudo)
	h.allowSudo()
	c := h.start("sudo", sudoParams, nil)
	call := prompt.Wait()
	if got := h.request("sudo", sudoParams, nil); got.code() != errs.SudoBusy {
		t.Errorf("second request: %+v", got.Error)
	}
	if got := h.request("ls", obj{}, nil); got.code() != "" {
		t.Errorf("another action: %+v", got.Error)
	}
	_ = c.conn.Close()
	eventually(t, "the request to end", func() bool { return h.status().ActiveRequests == 0 })
	prompt.WaitGone(call)
	prompt.Set(prompttest.Answer{Output: sudoSecret})
	if got := h.request("sudo", sudoParams, nil); got.code() != "" {
		t.Errorf("the slot was not released: %+v", got.Error)
	}
}

// linkDir makes link lead to the directory target; on Windows as a junction, which needs no privileges.
func linkDir(t *testing.T, link, target string) {
	t.Helper()
	_ = os.Remove(link)
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	} else if output, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, output)
	}
}

func TestSessionFollowsLinksInPolicy(t *testing.T) {
	h := newHarness(t, nil)
	base := filepath.Dir(h.project)
	link, other := filepath.Join(base, "link"), filepath.Join(base, "other")
	h.writeEnv(other, "")
	linkDir(t, link, h.project)
	writeFile(t, h.configPath, fmt.Sprintf("sudo_projects = ['%s']\n", link))
	expect := func(step string, sessions int, enabled bool) {
		t.Helper()
		for range 2 {
			h.request("info", nil, nil)
		}
		if h.sessionCount() != sessions || h.session(sessions-1).options.SudoEnabled != enabled {
			t.Errorf("%s: %d sessions, want %d with sudo %v", step, h.sessionCount(), sessions, enabled)
		}
	}
	expect("granted", 1, true)
	linkDir(t, link, other)
	expect("link moved away", 2, false)
	if h.session(0).closes.Load() != 1 {
		t.Error("the session with the old grant is still open")
	}
	linkDir(t, link, h.project)
	expect("link moved back", 3, true)
}
