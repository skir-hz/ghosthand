package ops

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	_ "embed"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/backend/ssh"
	"github.com/skir-hz/ghosthand/internal/backend/wsl"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sudoprompt"
	"github.com/skir-hz/ghosthand/internal/wsltest"
)

// The tests in this file use the real sudo of the distribution named by GHOSTHAND_TEST_WSL. The password
// comes from the test instead of the dialog.

func newRealSudo(t *testing.T, settings *config.Settings, opener backend.Opener, password *string, review *string) *Project {
	t.Helper()
	settings.OutputLimit, settings.MaxConcurrentExec, settings.Mode = 100_000, 4, config.ModeRemoteWorkspace
	p := NewProject(settings, backend.NewManager(opener), true, newCacheDir(t))
	p.approveSudo = func(_ context.Context, data []byte) ([]byte, error) {
		*review = string(data)
		return []byte(*password), nil
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func TestRealWSLSudoAsRoot(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	dir := wsltest.Dir(t, distro)
	var password, review string
	settings := &config.Settings{WSLDistro: distro, WSLUser: "root", Root: dir, RestrictToRoot: true}
	p := newRealSudo(t, settings, wsl.NewOpener(settings), &password, &review)
	got, err := p.Sudo(t.Context(), root("/bin/sh", "-c",
		`printf 'uid=%s cwd=%s args=%s\n' "$(id -u)" "$PWD" "$*"; env; echo "错误" >&2; cat; exit 17`, "sh", "a b", "$HOME\n中文"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ExitCode == nil || *got.ExitCode != 17 || !strings.HasPrefix(got.Stdout, "uid=0 cwd="+dir+" args=a b $HOME\n中文\n") ||
		got.Stderr != "错误\n" || got.ProcessState != ProcessExited || got.ErrorCode != "" || got.CWD != dir || got.Target != "wsl:root@"+distro {
		t.Errorf("%s", toJSON(got))
	}
	if strings.Contains(got.Stdout, "SUDO_") || !strings.Contains(got.Stdout, "PATH=/usr/sbin:/usr/bin:/sbin:/bin\n") {
		t.Errorf("the command must start directly in a clean environment: %s", got.Stdout)
	}
	if shown := sudoprompt.ParsePayload([]byte(review)); shown.RequirePassword || shown.Target != "wsl:root@"+distro || shown.CWD != dir {
		t.Errorf("review %s", review)
	}
	got, err = p.Sudo(t.Context(), root("/nonexistent/program"))
	if err != nil || got.ExitCode == nil || *got.ExitCode != 127 || got.ProcessState != ProcessExited {
		t.Errorf("missing program: %s, %v", toJSON(got), err)
	}
	password = "unexpected"
	_, err = p.Sudo(t.Context(), root("/bin/touch", dir+"/ran"))
	wantErrorCode(t, "unexpected password", err, errs.ApprovalUnavailable)
	if left := wsltest.Run(t, distro, `ls -A "$1"`, dir); left != "" {
		t.Errorf("%q is left", left)
	}
}

func TestRealWSLSudoWrongPassword(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	if wsltest.Run(t, distro, "id -u") == "0" {
		t.Skip("the default user of the distribution is root")
	}
	if _, err := wsltest.Output(distro, "sudo -k -n true"); err == nil {
		t.Skip("the default user of the distribution may use sudo without a password")
	}
	dir := wsltest.Dir(t, distro)
	password, review := "incorrect-synthetic", ""
	settings := &config.Settings{WSLDistro: distro, Root: dir}
	p := newRealSudo(t, settings, wsl.NewOpener(settings), &password, &review)
	got, err := p.Sudo(t.Context(), root("/bin/touch", dir+"/ran"))
	if err != nil {
		t.Fatal(err)
	}
	if got.ErrorCode != errs.SudoNotStarted || got.ProcessState != ProcessNotStarted || got.ExitCode == nil || *got.ExitCode == 0 || got.TimedOut ||
		strings.Contains(toJSON(got)+review, password) || !sudoprompt.ParsePayload([]byte(review)).RequirePassword {
		t.Errorf("%s, review %s", toJSON(got), review)
	}
	if left := wsltest.Run(t, distro, `ls -A "$1"`, dir); left != "" {
		t.Errorf("%q is left", left)
	}
}

// sudoSSHDStart is enough for starting the distribution and several disposable systems at once.
const sudoSSHDStart = 60 * time.Second

//go:embed testdata/sudo_sshd.sh
var sudoSSHD string

// startSudoSSHD makes a disposable system with sshd, PAM, and sudo reachable on a port of this machine. It
// exists as long as the connection, of which there may only be one. stopped is closed when it is gone.
func startSudoSSHD(t *testing.T, distro, policy, chroot string) (settings *config.Settings, stopped chan struct{}) {
	t.Helper()
	missing, err := wsltest.OutputAsRoot(distro, `for tool in unshare sshd sudo nc openssl ip chroot mount; do command -v "$tool" >/dev/null || echo "$tool"; done
unshare --mount --net --pid --fork --kill-child --mount-proc --propagation private true || echo namespaces`)
	if err != nil {
		t.Fatal(err)
	}
	if missing != "" {
		t.Skipf("the distribution %s lacks: %s", distro, strings.Join(strings.Fields(missing), ", "))
	}
	local, mounted := wsltest.WindowsDir(t, distro)
	write := func(name string, data []byte) string {
		t.Helper()
		file := filepath.Join(local, name)
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	var hostKey []byte
	for _, name := range []string{"client", "host"} {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		block, err := xssh.MarshalPrivateKey(private, "")
		if err != nil {
			t.Fatal(err)
		}
		sshPublic, err := xssh.NewPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		hostKey = xssh.MarshalAuthorizedKey(sshPublic)
		write(name, pem.EncodeToMemory(block))
		write(name+".pub", hostKey)
	}
	write("sshd.sh", []byte(sudoSSHD))

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	argv := []string{"--user", "root", "--cd", "/", "--exec",
		"unshare", "--mount", "--net", "--pid", "--fork", "--kill-child", "--mount-proc", "--propagation", "private",
		"sh", mounted + "/sshd.sh", mounted, policy, chroot}
	if distro != "*" {
		argv = append([]string{"--distribution", distro}, argv...)
	}
	stopped = make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	var ended error
	var stderr strings.Builder
	go func() {
		defer close(stopped)
		conn, err := listener.Accept()
		_ = listener.Close()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		cmd := exec.CommandContext(ctx, "wsl.exe", argv...)
		cmd.Env = append(os.Environ(), "WSLENV=", "WSL_UTF8=1")
		// Without its connection, the system stops by itself and prints its log. It is killed after WaitDelay.
		cmd.Cancel = conn.Close
		cmd.Stdout, cmd.Stderr = conn, &stderr
		cmd.WaitDelay = 5 * time.Second
		stdin, err := cmd.StdinPipe() // With cmd.Stdin, Run would wait for the client after an early end.
		if err == nil {
			go func() { _, _ = io.Copy(stdin, conn); _ = stdin.Close() }()
			err = cmd.Run()
		}
		ended = err
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		cancel()
		<-stopped
		if t.Failed() {
			t.Logf("sshd: %v, %s", ended, stderr.String())
		}
	})
	port := listener.Addr().(*net.TCPAddr).Port
	return &config.Settings{
		Host: "127.0.0.1", Port: port, User: "review", Key: filepath.Join(local, "client"), Root: "/work",
		KnownHosts: write("known_hosts", fmt.Appendf(nil, "[127.0.0.1]:%d %s", port, hostKey)),
	}, stopped
}

func TestRealSudoOverSSH(t *testing.T) {
	t.Parallel()
	distro := wsltest.Distro(t)
	for _, policy := range []string{"PASSWD", "NOPASSWD"} {
		t.Run(policy, func(t *testing.T) {
			t.Parallel()
			testRealSudoOverSSH(t, distro, policy)
		})
	}
}

func testRealSudoOverSSH(t *testing.T, distro, policy string) {
	const correct, wrong = "synthetic-pam-test", "incorrect-synthetic"
	chroot := "/tmp/ghosthand-go-e2e-" + randomHex(8)
	settings, stopped := startSudoSSHD(t, distro, policy, chroot)
	noAgent := ssh.WithAgentDialer(func(context.Context) (net.Conn, error) { return nil, errors.New("no agent") })
	password, review := correct, ""
	p := newRealSudo(t, settings, ssh.NewOpener(settings, noAgent, ssh.WithHandshakeTimeout(sudoSSHDStart)), &password, &review)
	var seen strings.Builder // Everything that has come back.
	sudo := func(req SudoRequest) *SudoResult {
		t.Helper()
		got, err := p.Sudo(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		seen.WriteString(toJSON(got) + review)
		return got
	}

	reviewed := root("/bin/sh", "-c", `printf 'uid=%s cwd=%s\n' "$(id -u)" "$PWD"; printf 'fake Password:' >&2; cat; exit 17`)
	got := sudo(reviewed)
	if got.ExitCode == nil || *got.ExitCode != 17 || got.Stdout != "uid=0 cwd=/work\n" || got.Stderr != "fake Password:" ||
		got.ProcessState != ProcessExited || got.ErrorCode != "" {
		t.Fatalf("%s", toJSON(got))
	}
	processes := sudo(root("/bin/sh", "-c", `cat /proc/[0-9]*/cmdline /proc/[0-9]*/environ | tr '\0' ' '`))
	if !strings.Contains(processes.Stdout, "GH-READY-") || strings.Contains(processes.Stdout, correct) {
		t.Errorf("processes: %s", processes.Stdout)
	}
	namespace := strings.TrimSpace(sudo(root("/usr/bin/readlink", "/proc/self/ns/pid")).Stdout)
	if !strings.HasPrefix(namespace, "pid:[") {
		t.Fatalf("namespace %q", namespace)
	}

	if policy == "PASSWD" {
		after, err := p.Exec(t.Context(), command("/usr/bin/sudo -n /usr/bin/true"))
		if err != nil || *after.ExitCode == 0 || !strings.Contains(after.Stderr, "password") {
			t.Errorf("the approval must not be cached: %s, %v", toJSON(after), err)
		}
		err = p.sessions.WithSession(t.Context(), func(s backend.Session) error {
			for _, step := range []struct{ command, stdin string }{{"/usr/bin/sudo -S -v", correct + "\n"}, {"/usr/bin/sudo -n /usr/bin/true", ""}} {
				done, err := s.Conn().Run(t.Context(), step.command, []byte(step.stdin))
				if err != nil {
					return err
				}
				if done.ExitStatus == nil || *done.ExitStatus != 0 {
					return fmt.Errorf("%s: %s", step.command, done.Stderr)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		password = wrong
		if got := sudo(reviewed); got.ErrorCode != errs.SudoNotStarted || got.ProcessState != ProcessNotStarted || *got.ExitCode == 0 || got.Stdout != "" {
			t.Errorf("wrong password with cached credentials: %s", toJSON(got))
		}
		password = correct
	}

	slow := root("/bin/sh", "-c", "echo begun; sleep 20")
	slow.Timeout = 2
	if got := sudo(slow); !got.TimedOut || got.ErrorCode != errs.Timeout || got.ProcessState != ProcessUnknown || got.ExitCode != nil || got.Stdout != "begun\n" {
		t.Errorf("timeout: %s", toJSON(got))
	}

	// sudo records everything that the commands read and write. The line breaks keep the files apart.
	logs, err := p.Exec(t.Context(), command(`find logs -type f -exec cat {} \; -printf '\n'`))
	if err != nil || *logs.ExitCode != 0 || logs.StdoutTruncated || !strings.Contains(logs.Stdout, "uid=0") {
		t.Errorf("logs: %s, %v", toJSON(logs), err)
	}
	for _, secret := range []string{correct, wrong} {
		if strings.Contains(seen.String()+toJSON(logs), secret) {
			t.Errorf("%s has leaked", secret)
		}
	}

	if err := p.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("the disposable system does not stop")
	}
	waitFor(t, "all processes to end", func() bool {
		left, err := wsltest.OutputAsRoot(distro, `for ns in /proc/[0-9]*/ns/pid; do [ "$(readlink "$ns" 2>/dev/null)" = "$1" ] && echo "$ns"; done; ls -d "$2" 2>/dev/null; true`,
			namespace, chroot)
		if err != nil {
			t.Fatal(err)
		}
		return left == ""
	})
}
