package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/config"
	"github.com/skir-hz/ghosthand/internal/errs"
)

func noAgent(context.Context) (net.Conn, error) { return nil, errors.New("no agent") }

func open(t *testing.T, cfg *config.Settings, options ...Option) (backend.Session, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	session, err := NewOpener(cfg, append([]Option{WithAgentDialer(noAgent)}, options...)...).Open(ctx)
	if err == nil {
		t.Cleanup(func() { _ = session.Close() })
	}
	return session, err
}

func mustOpen(t *testing.T, cfg *config.Settings, options ...Option) backend.Session {
	t.Helper()
	session, err := open(t, cfg, options...)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return session
}

func wantCode(t *testing.T, err error, kind error, code string) {
	t.Helper()
	if kind != nil && !errors.Is(err, kind) {
		t.Errorf("got error %v, want kind %q", err, kind)
	}
	if err == nil {
		t.Errorf("got no error, want %s", code)
	} else if got := backend.ToGhosthandError(err, backend.TransportSSH).ErrorCode; got != code {
		t.Errorf("got code %s for %v, want %s", got, err, code)
	}
}

func TestKnownHosts(t *testing.T) {
	ed, _ := newSigner(t, "ed25519")
	ec, _ := newSigner(t, "ecdsa")
	rsaKey, _ := newSigner(t, "rsa")
	other, _ := newSigner(t, "ed25519")
	server := startServer(t, nil, ed, ec, rsaKey)
	name, port := server.name(), strconv.Itoa(server.port)
	for title, tc := range map[string]struct {
		lines []string
		code  string
	}{
		// The server offers three key types; the one in known_hosts must be negotiated.
		"ed25519 only": {[]string{name + " " + keyLine(ed.PublicKey())}, ""},
		"ecdsa only":   {[]string{name + " " + keyLine(ec.PublicKey())}, ""},
		"rsa only":     {[]string{name + " " + keyLine(rsaKey.PublicKey())}, ""},
		"comments and other entries": {[]string{
			"# comment", "", "other.example ssh-dss AAAA", "[127.0.0.1]:1 ssh-ed25519 !broken",
			name + "," + "alias.example " + keyLine(ed.PublicKey()) + " a comment"}, ""},
		"hashed":           {[]string{knownhosts.HashHostname(name) + " " + keyLine(ed.PublicKey())}, ""},
		"wildcard":         {[]string{"[127.0.*]:" + port + " " + keyLine(ed.PublicKey())}, ""},
		"negated":          {[]string{"[127.0.*]:" + port + ",!" + name + " " + keyLine(ed.PublicKey())}, errs.HostKeyFailed},
		"bare host":        {[]string{"127.0.0.1 " + keyLine(ed.PublicKey())}, errs.HostKeyFailed},
		"hashed bare host": {[]string{knownhosts.HashHostname("127.0.0.1") + " " + keyLine(ed.PublicKey())}, errs.HostKeyFailed},
		"other port":       {[]string{"[127.0.0.1]:22 " + keyLine(ed.PublicKey())}, errs.HostKeyFailed},
		"wrong key":        {[]string{name + " " + keyLine(other.PublicKey())}, errs.HostKeyFailed},
		"empty":            {nil, errs.HostKeyFailed},
		"revoked":          {[]string{name + " " + keyLine(ed.PublicKey()), "@revoked * " + keyLine(ed.PublicKey())}, errs.HostKeyFailed},
		"revoked, second key trusted": {[]string{name + " " + keyLine(ed.PublicKey()), name + " " + keyLine(rsaKey.PublicKey()),
			"@revoked " + name + " " + keyLine(ed.PublicKey())}, ""},
		"unknown marker":       {[]string{"@trusted " + name + " " + keyLine(ed.PublicKey())}, errs.ConfigInvalid},
		"incomplete":           {[]string{name}, errs.ConfigInvalid},
		"malformed applicable": {[]string{"@revoked * ssh-ed25519 !broken", name + " " + keyLine(ed.PublicKey())}, errs.ConfigInvalid},
	} {
		t.Run(title, func(t *testing.T) {
			_, err := open(t, server.settings(tc.lines...))
			if tc.code == "" && err != nil {
				t.Errorf("Open: %v", err)
			} else if tc.code != "" {
				wantCode(t, err, nil, tc.code)
			}
		})
	}
	t.Run("offered type unknown to the server", func(t *testing.T) {
		single := startServer(t, nil, rsaKey)
		_, err := open(t, single.settings(single.name()+" "+keyLine(ed.PublicKey())))
		wantCode(t, err, backend.ErrHostKeyFailed, errs.HostKeyFailed)
	})
	t.Run("missing file", func(t *testing.T) {
		cfg := server.settings()
		cfg.KnownHosts += ".missing"
		_, err := open(t, cfg)
		wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
		if !strings.Contains(err.Error(), "does not exist") {
			t.Errorf("got %q", err)
		}
	})
	t.Run("unreadable file", func(t *testing.T) {
		cfg := server.settings()
		cfg.KnownHosts = t.TempDir()
		_, err := open(t, cfg)
		wantCode(t, err, backend.ErrConfigInvalid, errs.ConfigInvalid)
		if !strings.Contains(err.Error(), "cannot be read") {
			t.Errorf("got %q", err)
		}
	})
}

func TestKnownHostsNames(t *testing.T) {
	key, _ := newSigner(t, "ed25519")
	for _, tc := range []struct {
		pattern, host, ip string
		port              int
		want              bool
	}{
		{"host.example", "Host.Example", "", 22, true},
		{"[host.example]:22", "host.example", "", 22, false},
		{"10.0.0.1", "host.example", "10.0.0.1", 22, true},
		{"[10.0.0.1]:2222", "host.example", "10.0.0.1", 2222, true},
		{"10.0.0.1", "host.example", "10.0.0.1", 2222, false},
		{"host.example", "host.example", "", 2222, false},
		{"*.example", "host.example", "", 2222, false},
		{"*", "host.example", "", 2222, true},
		{"[::1]:2222", "::1", "", 2222, true},
		{knownhosts.HashHostname("host.example"), "HOST.example", "", 22, true},
	} {
		line := knownHostsLine{patterns: tc.pattern, keyType: key.PublicKey().Type(), keyData: strings.Fields(keyLine(key.PublicKey()))[1]}
		got, err := knownHosts{line}.lookup(tc.host, tc.ip, tc.port)
		if err != nil || (len(got.trusted) == 1) != tc.want {
			t.Errorf("%s for %s/%s:%d: got %d keys, %v", tc.pattern, tc.host, tc.ip, tc.port, len(got.trusted), err)
		}
	}
}

func TestHostKeyAlgorithms(t *testing.T) {
	ed, _ := newSigner(t, "ed25519")
	rsaKey, _ := newSigner(t, "rsa")
	keys := func(signers ...xssh.Signer) (out []xssh.PublicKey) {
		for _, signer := range signers {
			out = append(out, signer.PublicKey())
		}
		return out
	}
	if got := (hostKeys{trusted: keys(rsaKey, ed)}).algorithms(); !slices.Equal(got,
		[]string{"ssh-ed25519", "rsa-sha2-512", "rsa-sha2-256", "ssh-rsa"}) {
		t.Errorf("plain keys: %v", got)
	}
	got := hostKeys{authorities: keys(ed)}.algorithms()
	for _, want := range []string{"ssh-ed25519-cert-v01@openssh.com", "rsa-sha2-512-cert-v01@openssh.com", "rsa-sha2-256-cert-v01@openssh.com"} {
		if !slices.Contains(got, want) {
			t.Errorf("authority: %v lacks %s", got, want)
		}
	}
	if got := (hostKeys{trusted: keys(ed), authorities: keys(ed), revoked: keys(ed)}).algorithms(); got != nil {
		t.Errorf("revoked keys must not enable algorithms: %v", got)
	}
}

func TestHostCertificates(t *testing.T) {
	ca, _ := newSigner(t, "ed25519")
	for _, kind := range []string{"ed25519", "rsa"} {
		host, _ := newSigner(t, kind)
		certify := func(principal string) xssh.Signer {
			cert := &xssh.Certificate{
				Key: host.PublicKey(), CertType: xssh.HostCert, ValidPrincipals: []string{principal},
				ValidBefore: xssh.CertTimeInfinity,
			}
			if err := cert.SignCert(rand.Reader, ca); err != nil {
				t.Fatal(err)
			}
			signer, err := xssh.NewCertSigner(cert, host)
			if err != nil {
				t.Fatal(err)
			}
			return signer
		}
		server := startServer(t, nil, certify("127.0.0.1"))
		trust := "@cert-authority " + server.name() + " " + keyLine(ca.PublicKey())
		mustOpen(t, server.settings(trust))
		for _, revoked := range []xssh.Signer{ca, host} {
			_, err := open(t, server.settings(trust, "@revoked * "+keyLine(revoked.PublicKey())))
			wantCode(t, err, backend.ErrHostKeyFailed, errs.HostKeyFailed)
		}
		// An entry for a CA must not be usable as a plain host key and the other way round.
		_, err := open(t, server.settings(server.name()+" "+keyLine(ca.PublicKey())))
		wantCode(t, err, backend.ErrHostKeyFailed, errs.HostKeyFailed)

		wrong := startServer(t, nil, certify("other.example"))
		_, err = open(t, wrong.settings("@cert-authority "+wrong.name()+" "+keyLine(ca.PublicKey())))
		wantCode(t, err, backend.ErrHostKeyFailed, errs.HostKeyFailed)
	}
}

// chain is jump1 -> jump2 -> target, each with its own host key and identity.
type chain struct {
	servers    [3]*testServer
	identities [3]xssh.Signer
	cfg        *config.Settings
	lines      []string
}

func newChain(t *testing.T, configure func(index int, s *testServer)) *chain {
	t.Helper()
	c := &chain{}
	var keys [3][]byte
	for i := range c.servers {
		hostKey, _ := newSigner(t, "ed25519")
		c.identities[i], keys[i] = newSigner(t, "ed25519")
		c.servers[i] = startServer(t, func(s *testServer) {
			s.forward = i < 2
			s.authorized = []xssh.PublicKey{c.identities[i].PublicKey()}
			if configure != nil {
				configure(i, s)
			}
		}, hostKey)
		c.lines = append(c.lines, c.servers[i].name()+" "+keyLine(hostKey.PublicKey()))
	}
	c.cfg = c.servers[2].settings(c.lines...)
	home := filepath.Dir(c.cfg.KnownHosts)
	for i, key := range keys {
		file := writeFile(t, filepath.Join(home, "key"+strconv.Itoa(i)), string(key))
		if i == 2 {
			c.cfg.Key = file
			break
		}
		c.cfg.Jumps = append(c.cfg.Jumps, config.Endpoint{Host: "127.0.0.1", User: testUser, Port: c.servers[i].port, Keys: []string{file}})
	}
	return c
}

func TestProxyJumpChain(t *testing.T) {
	c := newChain(t, nil)
	session := mustOpen(t, c.cfg)
	got, err := session.Conn().Run(t.Context(), "exit 3", nil)
	if err != nil || got.ExitStatus == nil || *got.ExitStatus != 3 {
		t.Errorf("Run through two jump hosts: %+v, %v", got, err)
	}
	for i, server := range c.servers {
		if server.accepted() != 1 {
			t.Errorf("server %d accepted %d connections", i, server.accepted())
		}
	}
	if err := session.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	for i, server := range c.servers {
		eventually(t, "server "+strconv.Itoa(i)+" to see the close", func() bool { return server.open() == 0 })
	}
}

// relay forwards one connection to a local port until frozen is set. From then on it neither reads nor
// answers, like a host that dropped off the network. closed is closed once the client has closed its socket, which
// after a freeze is only noticed when thaw is closed.
type relay struct {
	port   int
	frozen atomic.Bool
	thaw   chan struct{}
	closed chan struct{}
}

func startRelay(t *testing.T, target int) *relay {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &relay{port: listener.Addr().(*net.TCPAddr).Port, thaw: make(chan struct{}), closed: make(chan struct{})}
	server, err := net.Dial("tcp", "127.0.0.1:"+strconv.Itoa(target))
	if err != nil {
		t.Fatal(err)
	}
	var client net.Conn
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		if client, err = listener.Accept(); err != nil {
			return
		}
		_ = client.(*net.TCPConn).SetReadBuffer(4096)
		go func() {
			buf := make([]byte, 4096)
			for {
				n, err := server.Read(buf)
				if err != nil || r.frozen.Load() {
					return
				}
				_, _ = client.Write(buf[:n])
			}
		}()
		go func() {
			defer close(r.closed)
			buf := make([]byte, 4096)
			for {
				n, err := client.Read(buf)
				if err != nil {
					return
				}
				if r.frozen.Load() {
					<-r.thaw
					// The end only arrives after everything still queued by the sender's kernel, which takes
					// Linux many seconds through the small buffer.
					_ = client.(*net.TCPConn).SetReadBuffer(1 << 20)
					_, _ = io.Copy(io.Discard, client)
					return
				}
				_, _ = server.Write(buf[:n])
			}
		}()
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		_ = server.Close()
		if <-accepted; client != nil {
			_ = client.Close()
		}
	})
	return r
}

func TestCloseWithDeadJumpHost(t *testing.T) {
	c := newChain(t, nil)
	r := startRelay(t, c.servers[0].port)
	c.lines[0] = strings.Replace(c.lines[0], c.servers[0].name(), "[127.0.0.1]:"+strconv.Itoa(r.port), 1)
	writeFile(t, c.cfg.KnownHosts, strings.Join(c.lines, "\n"))
	c.cfg.Jumps[0].Port = r.port
	session := mustOpen(t, c.cfg)
	if _, _, err := session.FS().ScanDir(t.Context(), []byte("/"), 0); err != nil {
		t.Fatal(err)
	}
	file, err := session.FS().Open(t.Context(), "/file", backend.OpenOptions{Mode: backend.OpenCreateExclusive})
	if err != nil {
		t.Fatal(err)
	}

	r.frozen.Store(true)
	written := make(chan error, 1)
	go func() {
		_, err := file.Write(make([]byte, 16<<20)) // Fills every buffer on the way, so later writes block.
		written <- err
	}()
	time.Sleep(200 * time.Millisecond)
	started := time.Now()
	if err := session.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	// Any step that waits for an answer of the dead host would take a full CloseTimeout.
	if elapsed := time.Since(started); elapsed > backend.CloseTimeout/2 {
		t.Errorf("Close took %v", elapsed)
	}
	if err := <-written; !errors.Is(err, backend.ErrConnectionLost) {
		t.Errorf("interrupted write: %v", err)
	}
	close(r.thaw)
	select {
	case <-r.closed:
	case <-time.After(backend.CloseTimeout):
		t.Error("the socket to the first jump host is still open")
	}
}

func TestEveryHopNeedsItsOwnPortEntry(t *testing.T) {
	for i := range 3 {
		c := newChain(t, nil)
		c.lines[i] = strings.Replace(c.lines[i], c.servers[i].name(), "127.0.0.1", 1)
		writeFile(t, c.cfg.KnownHosts, strings.Join(c.lines, "\n"))
		_, err := open(t, c.cfg)
		wantCode(t, err, backend.ErrHostKeyFailed, errs.HostKeyFailed)
		for _, server := range c.servers {
			eventually(t, "partial chain to close", func() bool { return server.open() == 0 })
		}
	}
}

func TestForwardingRefused(t *testing.T) {
	c := newChain(t, func(_ int, s *testServer) { s.forward = false })
	_, err := open(t, c.cfg)
	wantCode(t, err, backend.ErrChannelOpen, errs.ConnectionFailed)
	if backend.IsReconnectable(err) {
		t.Error("a refused tunnel must not be reconnectable")
	}
}

func TestJumpHostsNeverSeeTargetCredentials(t *testing.T) {
	const password, passphrase = "target-password", "target-passphrase"
	interactive := func(_ xssh.ConnMetadata, ask xssh.KeyboardInteractiveChallenge) error {
		answers, err := ask("", "", []string{"Password: "}, []bool{false})
		if err == nil && len(answers) == 1 && answers[0] != "" {
			t.Error("a jump host received an interactive answer")
		}
		return errors.New("denied")
	}
	c := newChain(t, func(index int, s *testServer) {
		s.password = password
		if index < 2 {
			s.interactive = interactive
		}
	})
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encrypted := marshalKey(t, key, passphrase)
	c.cfg.Key = writeFile(t, c.cfg.Key, string(encrypted))
	c.cfg.KeyPassphrase, c.cfg.Password = passphrase, password
	mustOpen(t, c.cfg)

	targetKey := "key " + xssh.FingerprintSHA256(signerOf(t, key).PublicKey())
	if log := c.servers[2].attempts(); !slices.Equal(log, []string{targetKey, "password " + password}) {
		t.Errorf("target saw %q", log)
	}
	for i := range 2 {
		own := "key " + xssh.FingerprintSHA256(c.identities[i].PublicKey())
		if log := c.servers[i].attempts(); slices.ContainsFunc(log, func(entry string) bool { return entry != own }) {
			t.Errorf("jump %d saw %q", i, log)
		}
	}

	// Without a usable key the hop fails; it never falls back to the target password.
	other, _ := newSigner(t, "ed25519")
	c.servers[0].authorized = []xssh.PublicKey{other.PublicKey()}
	_, err = open(t, c.cfg)
	wantCode(t, err, backend.ErrAuthFailed, errs.AuthFailed)
	// Nor is the target passphrase tried on an encrypted jump key.
	writeFile(t, c.cfg.Jumps[0].Keys[0], string(encrypted))
	_, err = open(t, c.cfg)
	wantCode(t, err, backend.ErrAuthFailed, errs.AuthFailed)
	for _, entry := range c.servers[0].attempts() {
		if strings.HasPrefix(entry, "password") || entry == "interactive" || entry == targetKey {
			t.Errorf("jump host saw %q", entry)
		}
	}
}

// hungListener accepts connections and never answers.
func hungListener(t *testing.T) (port int, closed <-chan struct{}) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	done := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn) // Returns once the client closes the socket.
		_ = conn.Close()
		close(done)
	}()
	return listener.Addr().(*net.TCPAddr).Port, done
}

func TestHandshakeTimeout(t *testing.T) {
	key, _ := newSigner(t, "ed25519")
	for _, tunneled := range []bool{false, true} {
		t.Run("tunneled="+strconv.FormatBool(tunneled), func(t *testing.T) {
			jump := startServer(t, func(s *testServer) { s.forward = true }, key)
			port, closed := hungListener(t)
			cfg := jump.settings(jump.name()+" "+keyLine(key.PublicKey()), "[127.0.0.1]:"+strconv.Itoa(port)+" "+keyLine(key.PublicKey()))
			if tunneled {
				cfg.Jumps = []config.Endpoint{{Host: "127.0.0.1", User: testUser, Port: jump.port}}
			}
			cfg.Port = port
			started := time.Now()
			_, err := open(t, cfg, WithHandshakeTimeout(400*time.Millisecond))
			wantCode(t, err, backend.ErrTimeout, errs.Timeout)
			if elapsed := time.Since(started); elapsed > 4*time.Second {
				t.Errorf("gave up after %v", elapsed)
			}
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Error("the hung connection was not closed")
			}
			eventually(t, "the jump host to be released", func() bool { return jump.open() == 0 })
		})
	}
	t.Run("caller cancels", func(t *testing.T) {
		port, closed := hungListener(t)
		server := startServer(t, nil, key)
		cfg := server.settings("[127.0.0.1]:" + strconv.Itoa(port) + " " + keyLine(key.PublicKey()))
		cfg.Port = port
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := NewOpener(cfg, WithAgentDialer(noAgent)).Open(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("got %v", err)
		}
		<-closed
	})
}

func TestUnreachableHost(t *testing.T) {
	key, _ := newSigner(t, "ed25519")
	server := startServer(t, nil, key)
	cfg := server.settings(server.name() + " " + keyLine(key.PublicKey()))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Port = listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	_, err = open(t, cfg)
	wantCode(t, err, nil, errs.ConnectionFailed)
	if backend.IsReconnectable(err) {
		t.Error("a failed connect must not be retried")
	}
}

// memoryAgent serves an in-memory keyring over a pipe.
func memoryAgent(t *testing.T, keys ...any) Option {
	t.Helper()
	keyring := agent.NewKeyring()
	for _, key := range keys {
		if err := keyring.Add(agent.AddedKey{PrivateKey: key}); err != nil {
			t.Fatal(err)
		}
	}
	return WithAgentDialer(func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			_ = agent.ServeAgent(keyring, server)
			_ = server.Close()
		}()
		return client, nil
	})
}

func TestAuthentication(t *testing.T) {
	const password = "secret"
	hostKey, _ := newSigner(t, "ed25519")
	_, agentKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fileSigner, fileKey := newSigner(t, "ecdsa")
	defaultSigner, defaultKey := newSigner(t, "rsa")
	_, lockedKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	offer := func(signer xssh.Signer) string { return "key " + xssh.FingerprintSHA256(signer.PublicKey()) }
	agentOffer, fileOffer, defaultOffer := offer(signerOf(t, agentKey)), offer(fileSigner), offer(defaultSigner)
	lockedOffer := offer(signerOf(t, lockedKey))
	askOnce := func(prompt string) func(xssh.ConnMetadata, xssh.KeyboardInteractiveChallenge) error {
		return func(_ xssh.ConnMetadata, ask xssh.KeyboardInteractiveChallenge) error {
			answers, err := ask("", "", []string{prompt}, []bool{false})
			return errors.Join(err, accept(err == nil && answers[0] == password))
		}
	}

	for title, tc := range map[string]struct {
		server  func(*testServer)
		client  func(cfg *config.Settings, home string)
		noAgent bool
		want    []string
		code    string
	}{
		"agent before key file": {
			server: func(s *testServer) { s.authorized = []xssh.PublicKey{fileSigner.PublicKey()} },
			client: func(cfg *config.Settings, home string) { cfg.Key = filepath.Join(home, "file") },
			want:   []string{agentOffer, fileOffer},
		},
		"SSH_KEY_PATH replaces IdentityFile": {
			server: func(s *testServer) { s.authorized = []xssh.PublicKey{fileSigner.PublicKey()} },
			client: func(cfg *config.Settings, home string) {
				cfg.Key, cfg.IdentityFiles = filepath.Join(home, "file"), []string{filepath.Join(home, "missing")}
			},
			want: []string{agentOffer, fileOffer},
		},
		"default keys skip the encrypted one": {
			server: func(s *testServer) { s.authorized = []xssh.PublicKey{defaultSigner.PublicKey()} },
			want:   []string{agentOffer, defaultOffer},
		},
		"passphrase unlocks a default key": {
			server:  func(s *testServer) { s.authorized = []xssh.PublicKey{signerOf(t, lockedKey).PublicKey()} },
			client:  func(cfg *config.Settings, _ string) { cfg.KeyPassphrase = "right" },
			noAgent: true,
			want:    []string{lockedOffer},
		},
		"IdentityFile none disables agent and files": {
			server: func(s *testServer) {
				s.authorized, s.password = []xssh.PublicKey{fileSigner.PublicKey()}, password
			},
			client: func(cfg *config.Settings, _ string) { cfg.IdentityFiles, cfg.Password = []string{}, password },
			want:   []string{"password " + password},
		},
		"missing explicit key": {
			client: func(cfg *config.Settings, home string) { cfg.Key = filepath.Join(home, "missing") },
			code:   errs.ConfigInvalid,
		},
		"locked explicit key": {
			client: func(cfg *config.Settings, home string) {
				cfg.Key, cfg.KeyPassphrase = filepath.Join(home, ".ssh", "id_ed25519"), "wrong"
			},
			code: errs.AuthFailed,
		},
		"malformed explicit key": {
			client: func(cfg *config.Settings, _ string) { cfg.Key = cfg.KnownHosts },
			code:   errs.AuthFailed,
		},
		"wrong password": {
			server: func(s *testServer) { s.password = password },
			client: func(cfg *config.Settings, _ string) { cfg.Password = "wrong" },
			want:   []string{"password wrong"},
			code:   errs.AuthFailed,
		},
		"interactive password": {
			server: func(s *testServer) { s.interactive = askOnce("dev@host's Password: ") },
			client: func(cfg *config.Settings, _ string) { cfg.Password = password },
			want:   []string{"interactive"},
		},
		"interactive one-time code gets no password": {
			server: func(s *testServer) { s.interactive = askOnce("Verification code: ") },
			client: func(cfg *config.Settings, _ string) { cfg.Password = password },
			want:   []string{"interactive"},
			code:   errs.AuthFailed,
		},
		"interactive two prompts get no password": {
			server: func(s *testServer) {
				s.interactive = func(_ xssh.ConnMetadata, ask xssh.KeyboardInteractiveChallenge) error {
					answers, err := ask("", "", []string{"Password: ", "New password: "}, []bool{false, false})
					if err == nil && strings.Join(answers, "") != "" {
						s.record("leaked")
					}
					return errors.New("denied")
				}
			},
			client: func(cfg *config.Settings, _ string) { cfg.Password = password },
			want:   []string{"interactive"},
			code:   errs.AuthFailed,
		},
		"interactive is not used without a password": {
			server: func(s *testServer) { s.interactive = askOnce("Password: ") },
			code:   errs.AuthFailed,
		},
	} {
		t.Run(title, func(t *testing.T) {
			server := startServer(t, tc.server, hostKey)
			cfg := server.settings(server.name() + " " + keyLine(hostKey.PublicKey()))
			home := filepath.Dir(cfg.KnownHosts)
			writeFile(t, filepath.Join(home, "file"), string(fileKey))
			writeFile(t, filepath.Join(home, ".ssh", "id_ed25519"), string(marshalKey(t, lockedKey, "right")))
			writeFile(t, filepath.Join(home, ".ssh", "id_rsa"), string(defaultKey))
			if tc.client != nil {
				tc.client(cfg, home)
			}
			withAgent := memoryAgent(t, agentKey)
			if tc.noAgent {
				withAgent = WithAgentDialer(noAgent)
			}
			_, err := open(t, cfg, withAgent)
			if tc.code != "" {
				wantCode(t, err, nil, tc.code)
			} else if err != nil {
				t.Errorf("Open: %v", err)
			}
			if got := slices.Compact(server.attempts()); !slices.Equal(got, tc.want) {
				t.Errorf("server saw %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHungAgentIsSkipped(t *testing.T) {
	hostKey, _ := newSigner(t, "ed25519")
	server := startServer(t, nil, hostKey)
	silent := func(context.Context) (net.Conn, error) {
		client, peer := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, peer) }()
		return client, nil
	}
	mustOpen(t, server.settings(server.name()+" "+keyLine(hostKey.PublicKey())), WithAgentDialer(silent))
}

// simple returns an unauthenticated server and settings that trust it.
func simple(t *testing.T, configure func(*testServer)) (*testServer, *config.Settings) {
	t.Helper()
	key, _ := newSigner(t, "ed25519")
	server := startServer(t, configure, key)
	return server, server.settings(server.name() + " " + keyLine(key.PublicKey()))
}

func TestRunAndProcess(t *testing.T) {
	_, cfg := simple(t, nil)
	conn := mustOpen(t, cfg).Conn()
	got, err := conn.Run(t.Context(), "exit 7", []byte(strings.Repeat("ignored", 1000)))
	if err != nil || got.ExitStatus == nil || *got.ExitStatus != 7 || string(got.Stdout) != "out" || string(got.Stderr) != "err" {
		t.Errorf("exit 7: %+v, %v", got, err)
	}
	input := strings.Repeat("中文\x00", 200_000)
	if got, err = conn.Run(t.Context(), "cat", []byte(input)); err != nil || string(got.Stdout) != input || *got.ExitStatus != 0 {
		t.Errorf("cat: %d bytes, %v", len(got.Stdout), err)
	}
	// A missing exit status is unknown, never zero.
	if got, err = conn.Run(t.Context(), "no-status", nil); err != nil || got.ExitStatus != nil || string(got.Stdout) != "partial" {
		t.Errorf("no-status: %+v, %v", got, err)
	}
	_, err = conn.Run(t.Context(), "refused", nil)
	wantCode(t, err, backend.ErrChannelOpen, errs.ConnectionFailed)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = conn.Run(ctx, "hang", nil)
	wantCode(t, err, context.DeadlineExceeded, errs.Timeout)

	process, err := conn.CreateProcess(t.Context(), "cat")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(process.Stdin(), "hello")
	_ = process.Stdin().Close()
	if out, err := io.ReadAll(process.Stdout()); err != nil || string(out) != "hello" {
		t.Errorf("process output %q, %v", out, err)
	}
	for range 2 {
		if status, err := process.Wait(); err != nil || status == nil || *status != 0 {
			t.Errorf("Wait: %v, %v", status, err)
		}
	}
	if err := process.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if conn.IsClosed() || conn.EnvInfo().Transport != "ssh" {
		t.Error("the connection must survive finished, refused, and canceled commands")
	}
}

func TestReconnectOnce(t *testing.T) {
	server, cfg := simple(t, nil)
	manager := backend.NewManager(NewOpener(cfg, WithAgentDialer(noAgent)))
	t.Cleanup(func() { _ = manager.Close() })

	calls := 0
	read := func(s backend.Session) error {
		calls++
		if calls == 1 {
			server.dropAll()
		}
		_, err := s.FS().Stat(t.Context(), "/")
		return err
	}
	if err := manager.RunIdempotent(t.Context(), read); err != nil || calls != 2 || server.accepted() != 2 {
		t.Errorf("idempotent: %v after %d calls and %d connections", err, calls, server.accepted())
	}

	calls = 0
	run := func(command string) func(backend.Session) error {
		return func(s backend.Session) error {
			calls++
			_, err := s.Conn().Run(t.Context(), command, nil)
			return err
		}
	}
	err := manager.WithSession(t.Context(), run("drop"))
	wantCode(t, err, backend.ErrConnectionLost, errs.ConnectionFailed)
	if calls != 1 || server.accepted() != 2 || manager.Current() != nil {
		t.Errorf("a non-idempotent call must not be retried: %d calls, %d connections", calls, server.accepted())
	}
	if err := manager.WithSession(t.Context(), run("exit 0")); err != nil || server.accepted() != 3 {
		t.Errorf("the next call must reconnect: %v", err)
	}

	calls = 0
	err = manager.RunIdempotent(t.Context(), run("drop"))
	if !backend.IsReconnectable(err) || calls != 2 {
		t.Errorf("a second loss must be reported: %v after %d calls", err, calls)
	}
}

func TestRefusedChannelKeepsTheSession(t *testing.T) {
	server, cfg := simple(t, nil)
	manager := backend.NewManager(NewOpener(cfg, WithAgentDialer(noAgent)))
	t.Cleanup(func() { _ = manager.Close() })
	calls := 0
	run := func(s backend.Session) error {
		calls++
		_, err := s.Conn().Run(t.Context(), "exit 0", nil)
		return err
	}
	if err := manager.WithSession(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	before := manager.Current()
	server.refuse.Store(true)
	calls = 0
	err := manager.RunIdempotent(t.Context(), run)
	wantCode(t, err, backend.ErrChannelOpen, errs.ConnectionFailed)
	if calls != 1 || manager.Current() != before {
		t.Errorf("a refused channel was retried (%d calls) or closed the session", calls)
	}
	server.refuse.Store(false)
	if err := manager.WithSession(t.Context(), run); err != nil || server.accepted() != 1 {
		t.Errorf("the session must stay usable: %v, %d connections", err, server.accepted())
	}
}

func TestKeepalive(t *testing.T) {
	server, cfg := simple(t, func(s *testServer) { s.muted = true })
	session := mustOpen(t, cfg, WithKeepaliveInterval(20*time.Millisecond))
	eventually(t, "keepalive to close the frozen connection", session.Conn().IsClosed)
	eventually(t, "the server to see the close", func() bool { return server.open() == 0 })

	_, cfg = simple(t, nil)
	healthy := mustOpen(t, cfg, WithKeepaliveInterval(10*time.Millisecond))
	_, cfg = simple(t, func(s *testServer) { s.muted = true })
	disabled := mustOpen(t, cfg, WithKeepaliveInterval(0))
	time.Sleep(300 * time.Millisecond)
	if healthy.Conn().IsClosed() || disabled.Conn().IsClosed() {
		t.Error("keepalive closed a healthy connection or ran while disabled")
	}
}
