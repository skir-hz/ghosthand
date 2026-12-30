// Package sshtest provides a real SSH server with SFTP inside the test process, so that tests need
// neither a network nor any tools of the machine they run on. Only tests may import it.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// User is the account that all connections use. The server does not ask for credentials.
const User = "dev"

// NoStatus is an exit status that is never reported to the client.
const NoStatus = -1

// Command is a running remote command.
type Command struct {
	Line   string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Closed <-chan struct{} // Closed once the client has closed the channel.
	Script string          // The command of exec or search, once Handshake has received it.
}

// Server is a running SSH server.
type Server struct {
	Port       int
	KnownHosts string // Path of a known_hosts file with the key of this server.
	FS         *FS
	// Exec runs one command and returns its exit status. It must be set before the first command.
	Exec func(cmd *Command) int
	// RealFiles makes SFTP serve the files of this machine instead of FS. It must be set before the first
	// connection.
	RealFiles bool

	accepted atomic.Int32
	mu       sync.Mutex
	conns    []net.Conn
	commands []string
	signals  []string
}

// Start serves until the test ends. It also points the home directory of the process to an empty one, so
// that neither keys nor configuration of the user are read.
func Start(t *testing.T) *Server {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Port: listener.Addr().(*net.TCPAddr).Port, KnownHosts: filepath.Join(home, "known_hosts"), FS: NewFS()}
	line := fmt.Sprintf("[127.0.0.1]:%d %s", s.Port, ssh.MarshalAuthorizedKey(signer.PublicKey()))
	if err := os.WriteFile(s.KnownHosts, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{NoClientAuth: true}
	config.AddHostKey(signer)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			wg.Go(func() { s.serve(conn, config) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		s.Drop()
		wg.Wait()
	})
	return s
}

// Drop cuts all connections without any goodbye.
func (s *Server) Drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		_ = conn.Close()
	}
	s.conns = nil
}

// Accepted is the number of connections so far.
func (s *Server) Accepted() int { return int(s.accepted.Load()) }

// Commands returns the command lines received so far.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.commands)
}

// Signals returns the names of the signals received so far, such as "TERM". A signal that was sent before a
// channel was closed is included once Command.Closed is closed.
func (s *Server) Signals() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.signals)
}

// DotEnv returns the content of a .ghosthand.env that targets this server.
func (s *Server) DotEnv(root string) string {
	return fmt.Sprintf("SSH_HOST=127.0.0.1\nSSH_PORT=%d\nSSH_USER=%s\nSSH_KNOWN_HOSTS='%s'\nREMOTE_PROJECT_ROOT=%s\n",
		s.Port, User, filepath.ToSlash(s.KnownHosts), root)
}

func (s *Server) serve(raw net.Conn, config *ssh.ServerConfig) {
	defer func() { _ = raw.Close() }()
	_, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for channel := range channels {
		if channel.ChannelType() != "session" {
			_ = channel.Reject(ssh.UnknownChannelType, "")
			continue
		}
		go s.session(channel)
	}
}

func (s *Server) session(request ssh.NewChannel) {
	channel, requests, err := request.Accept()
	if err != nil {
		return
	}
	defer func() { _ = channel.Close() }()
	closed := make(chan struct{})
	defer close(closed)
	for request := range requests {
		var payload struct{ Value string }
		_ = ssh.Unmarshal(request.Payload, &payload)
		switch {
		case request.Type == "subsystem" && payload.Value == "sftp":
			_ = request.Reply(true, nil)
			go func() {
				s.serveFiles(channel)
				_ = channel.Close()
			}()
		case request.Type == "exec":
			s.mu.Lock()
			s.commands = append(s.commands, payload.Value)
			s.mu.Unlock()
			_ = request.Reply(true, nil)
			go s.run(channel, &Command{Line: payload.Value, Stdin: channel, Stdout: channel, Stderr: channel.Stderr(), Closed: closed})
		case request.Type == "signal":
			s.mu.Lock()
			s.signals = append(s.signals, payload.Value)
			s.mu.Unlock()
			_ = request.Reply(true, nil)
		default:
			_ = request.Reply(false, nil)
		}
	}
}

func (s *Server) serveFiles(channel ssh.Channel) {
	if !s.RealFiles {
		_ = sftp.NewRequestServer(channel, s.FS.Handlers()).Serve()
		return
	}
	if server, err := sftp.NewServer(channel); err == nil {
		_ = server.Serve()
	}
}

func (s *Server) run(channel ssh.Channel, cmd *Command) {
	status := 127
	if s.Exec != nil {
		status = s.Exec(cmd)
	}
	if status != NoStatus {
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
	}
	_ = channel.Close()
}

// Handshake plays the remote part of the launch protocol of exec and search. It returns once the command
// itself would run.
func (c *Command) Handshake() bool {
	_, _ = io.WriteString(c.Stderr, "4321\n")
	var ok bool
	c.Script, ok = ReadLaunchInput(c.Stdin)
	return ok
}

// ReadLaunchInput reads the start line and the command that follows it, and nothing beyond that.
func ReadLaunchInput(r io.Reader) (command string, ok bool) {
	readLine := func() (string, bool) {
		var line []byte
		for char := make([]byte, 1); ; line = append(line, char[0]) {
			if _, err := io.ReadFull(r, char); err != nil {
				return "", false
			}
			if char[0] == '\n' {
				return string(line), true
			}
		}
	}
	if start, ok := readLine(); !ok || start != "start" {
		return "", false
	}
	count, _ := readLine()
	n, err := strconv.Atoi(count)
	if err != nil || n < 1 {
		return "", false
	}
	lines := make([]string, n)
	for i := range lines {
		if lines[i], ok = readLine(); !ok {
			return "", false
		}
	}
	return strings.Join(lines, "\n"), true
}
