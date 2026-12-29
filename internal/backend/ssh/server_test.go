package ssh

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	xssh "golang.org/x/crypto/ssh"

	"github.com/skir-hz/ghosthand/internal/config"
)

const testUser = "dev"

// testServer is a real in-process SSH server with exec, SFTP, and optional direct-tcpip forwarding.
type testServer struct {
	t    *testing.T
	port int

	password    string                                                           // Accepted by password authentication.
	authorized  []xssh.PublicKey                                                 // Accepted by public-key authentication.
	interactive func(xssh.ConnMetadata, xssh.KeyboardInteractiveChallenge) error // Enables keyboard-interactive.
	forward     bool
	muted       bool // Never answers global requests, like a frozen peer.
	sftp        func(io.ReadWriteCloser) error
	refuse      atomic.Bool // Rejects new session channels.

	mu    sync.Mutex
	log   []string // Authentication attempts in order, see record.
	conns []net.Conn
	total int
}

func newSigner(t *testing.T, kind string) (xssh.Signer, []byte) {
	t.Helper()
	var key any
	var err error
	switch kind {
	case "ed25519":
		_, key, err = ed25519.GenerateKey(rand.Reader)
	case "ecdsa":
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case "rsa":
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	}
	if err != nil {
		t.Fatal(err)
	}
	return signerOf(t, key), marshalKey(t, key, "")
}

func signerOf(t *testing.T, key any) xssh.Signer {
	t.Helper()
	signer, err := xssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func marshalKey(t *testing.T, key any, passphrase string) []byte {
	t.Helper()
	var block *pem.Block
	var err error
	if passphrase == "" {
		block, err = xssh.MarshalPrivateKey(key, "")
	} else {
		block, err = xssh.MarshalPrivateKeyWithPassphrase(key, "", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block)
}

// startServer serves until the test ends. configure runs before the first connection is accepted.
func startServer(t *testing.T, configure func(*testServer), hostKeys ...xssh.Signer) *testServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &testServer{t: t, port: listener.Addr().(*net.TCPAddr).Port, sftp: serveMemory(sftp.InMemHandler())}
	if configure != nil {
		configure(s)
	}
	serverConfig := &xssh.ServerConfig{MaxAuthTries: 20}
	if s.password == "" && s.interactive == nil && s.authorized == nil {
		serverConfig.NoClientAuth = true
	}
	if s.password != "" {
		serverConfig.PasswordCallback = func(_ xssh.ConnMetadata, password []byte) (*xssh.Permissions, error) {
			s.record("password " + string(password))
			return nil, accept(string(password) == s.password)
		}
	}
	if s.authorized != nil {
		serverConfig.PublicKeyCallback = func(_ xssh.ConnMetadata, key xssh.PublicKey) (*xssh.Permissions, error) {
			s.record("key " + xssh.FingerprintSHA256(key))
			return nil, accept(containsKey(s.authorized, key))
		}
	}
	if s.interactive != nil {
		serverConfig.KeyboardInteractiveCallback = func(meta xssh.ConnMetadata, ask xssh.KeyboardInteractiveChallenge) (*xssh.Permissions, error) {
			s.record("interactive")
			return nil, s.interactive(meta, ask)
		}
	}
	for _, key := range hostKeys {
		serverConfig.AddHostKey(key)
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.total++
			s.mu.Unlock()
			wg.Go(func() { s.serve(conn, serverConfig) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		s.dropAll()
		wg.Wait()
	})
	return s
}

func accept(ok bool) error {
	if ok {
		return nil
	}
	return errors.New("denied")
}

func (s *testServer) record(attempt string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, attempt)
}

func (s *testServer) attempts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.log...)
}

func (s *testServer) accepted() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func (s *testServer) open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

// dropAll cuts every connection without any SSH-level goodbye.
func (s *testServer) dropAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		_ = conn.Close()
	}
}

func (s *testServer) serve(raw net.Conn, serverConfig *xssh.ServerConfig) {
	defer func() {
		_ = raw.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for i, conn := range s.conns {
			if conn == raw {
				s.conns = append(s.conns[:i], s.conns[i+1:]...)
				break
			}
		}
	}()
	_, channels, requests, err := xssh.NewServerConn(raw, serverConfig)
	if err != nil {
		return
	}
	go func() {
		for request := range requests {
			if !s.muted {
				_ = request.Reply(false, nil)
			}
		}
	}()
	for channel := range channels {
		switch channel.ChannelType() {
		case "session":
			if s.refuse.Load() {
				_ = channel.Reject(xssh.ResourceShortage, "no more sessions")
				continue
			}
			go s.serveSession(channel)
		case "direct-tcpip":
			if !s.forward {
				_ = channel.Reject(xssh.Prohibited, "forwarding disabled")
				continue
			}
			go forwardTCP(channel)
		default:
			_ = channel.Reject(xssh.UnknownChannelType, "")
		}
	}
}

func forwardTCP(request xssh.NewChannel) {
	var target struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := xssh.Unmarshal(request.ExtraData(), &target); err != nil {
		_ = request.Reject(xssh.ConnectionFailed, "bad request")
		return
	}
	conn, err := net.Dial("tcp", net.JoinHostPort(target.Host, strconv.Itoa(int(target.Port))))
	if err != nil {
		_ = request.Reject(xssh.ConnectionFailed, "unreachable")
		return
	}
	channel, requests, err := request.Accept()
	if err != nil {
		_ = conn.Close()
		return
	}
	go xssh.DiscardRequests(requests)
	go func() {
		_, _ = io.Copy(conn, channel)
		_ = conn.Close()
	}()
	_, _ = io.Copy(channel, conn)
	_ = channel.Close()
}

func (s *testServer) serveSession(request xssh.NewChannel) {
	channel, requests, err := request.Accept()
	if err != nil {
		return
	}
	defer func() { _ = channel.Close() }()
	for request := range requests {
		var payload struct{ Value string }
		_ = xssh.Unmarshal(request.Payload, &payload)
		switch {
		case request.Type == "subsystem" && payload.Value == "sftp":
			_ = request.Reply(true, nil)
			go func() {
				_ = s.sftp(channel)
				_ = channel.Close()
			}()
		case request.Type == "exec":
			_ = request.Reply(payload.Value != "refused", nil)
			go s.exec(channel, payload.Value)
		default:
			_ = request.Reply(false, nil)
		}
	}
}

// exec understands "exit N", "cat", "no-status", "hang", and "drop".
func (s *testServer) exec(channel xssh.Channel, command string) {
	status := uint32(0)
	switch {
	case strings.HasPrefix(command, "exit "):
		code, _ := strconv.Atoi(strings.TrimPrefix(command, "exit "))
		status = uint32(code)
		_, _ = io.WriteString(channel, "out")
		_, _ = io.WriteString(channel.Stderr(), "err")
	case command == "cat":
		_, _ = io.Copy(channel, channel)
	case command == "no-status":
		_, _ = io.WriteString(channel, "partial")
		_ = channel.Close()
		return
	case command == "hang":
		_, _ = io.WriteString(channel, "started\n")
		return
	case command == "drop":
		s.dropAll()
		return
	}
	_, _ = channel.SendRequest("exit-status", false, xssh.Marshal(struct{ Status uint32 }{status}))
	_ = channel.Close()
}

func serveMemory(handlers sftp.Handlers) func(io.ReadWriteCloser) error {
	return func(channel io.ReadWriteCloser) error {
		return sftp.NewRequestServer(channel, handlers).Serve()
	}
}

func serveDisk(channel io.ReadWriteCloser) error {
	server, err := sftp.NewServer(channel)
	if err != nil {
		return err
	}
	return server.Serve()
}

func keyLine(key xssh.PublicKey) string {
	return strings.TrimSpace(string(xssh.MarshalAuthorizedKey(key)))
}

// name is the known_hosts name of the server, which never listens on port 22.
func (s *testServer) name() string { return "[127.0.0.1]:" + strconv.Itoa(s.port) }

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	return home
}

// settings targets the server with the given known_hosts lines and an empty home directory.
func (s *testServer) settings(knownHosts ...string) *config.Settings {
	home := isolateHome(s.t)
	return &config.Settings{
		Host: "127.0.0.1", User: testUser, Port: s.port, Root: "/",
		KnownHosts: writeFile(s.t, filepath.Join(home, "known_hosts"), strings.Join(knownHosts, "\n")+"\n"),
	}
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
