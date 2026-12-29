package ssh

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	xssh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
)

// agentListTimeout keeps a hung agent from using up the whole handshake time.
const agentListTimeout = 2 * time.Second

var defaultKeyNames = []string{"id_ed25519", "id_ecdsa", "id_rsa"}

// credentials are the secrets of the final target. Jump hops always get the zero value.
type credentials struct {
	password   string
	passphrase string
}

// authMethods builds the authentication methods for one hop. keys has the semantics of Endpoint.Keys.
// release closes the agent connection, which signing needs until the handshake is over.
func (o *Opener) authMethods(ctx context.Context, keys []string, creds credentials) (methods []xssh.AuthMethod, release func(), err error) {
	release = func() {}
	if keys == nil || len(keys) > 0 {
		var signers []xssh.Signer
		signers, release = o.agentSigners(ctx)
		fileSigners, err := loadKeys(keys, creds.passphrase)
		if err != nil {
			release()
			return nil, nil, err
		}
		for _, signer := range fileSigners {
			// Servers limit the number of attempts, so do not offer a key twice.
			if !containsSigner(signers, signer) {
				signers = append(signers, signer)
			}
		}
		if len(signers) > 0 {
			// x/crypto tries each method name once, so agent and file keys must share one callback.
			methods = append(methods, xssh.PublicKeysCallback(func() ([]xssh.Signer, error) { return signers, nil }))
		}
	}
	if creds.password != "" {
		methods = append(methods, xssh.KeyboardInteractive(answerPasswordPrompt(creds.password)), xssh.Password(creds.password))
	}
	return methods, release, nil
}

// agentSigners returns the agent identities, or none when no agent is reachable: an agent is optional.
func (o *Opener) agentSigners(ctx context.Context) (signers []xssh.Signer, release func()) {
	listCtx, cancel := context.WithTimeout(ctx, agentListTimeout)
	defer cancel()
	conn, err := o.dialAgent(listCtx)
	if err != nil {
		return nil, func() {}
	}
	release = func() { _ = conn.Close() }
	deadline, _ := listCtx.Deadline()
	_ = conn.SetDeadline(deadline)
	signers, err = agent.NewClient(conn).Signers()
	if err != nil {
		release()
		return nil, func() {}
	}
	// Signing may wait for the user to confirm, so it gets the rest of the handshake time.
	deadline, _ = ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	return signers, release
}

func containsSigner(signers []xssh.Signer, signer xssh.Signer) bool {
	keys := make([]xssh.PublicKey, len(signers))
	for i, other := range signers {
		keys[i] = other.PublicKey()
	}
	return containsKey(keys, signer.PublicKey())
}

// loadKeys loads explicitly configured key files, where every problem is an error, or for nil the
// default identities, where unusable files are skipped.
func loadKeys(paths []string, passphrase string) ([]xssh.Signer, error) {
	explicit := paths != nil
	if !explicit {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, nil
		}
		for _, name := range defaultKeyNames {
			paths = append(paths, filepath.Join(home, ".ssh", name))
		}
	}
	var signers []xssh.Signer
	for _, path := range paths {
		signer, err := loadKey(path, passphrase)
		switch {
		case err == nil:
			signers = append(signers, signer)
		case explicit:
			return nil, err
		}
	}
	return signers, nil
}

func loadKey(path, passphrase string) (xssh.Signer, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid,
			"SSH known_hosts or key file does not exist", err)
	}
	if err != nil {
		return nil, backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid, "SSH key file cannot be read", err)
	}
	signer, err := xssh.ParsePrivateKey(data)
	var encrypted *xssh.PassphraseMissingError
	if errors.As(err, &encrypted) && passphrase != "" {
		signer, err = xssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
	}
	if err != nil {
		return nil, backend.Wrap(backend.ErrAuthFailed, err)
	}
	return signer, nil
}

// answerPasswordPrompt covers servers that only offer passwords through keyboard-interactive. It answers
// one hidden password prompt once and leaves everything else, such as one-time codes, blank, so the
// password is never sent in reply to an unrelated question.
func answerPasswordPrompt(password string) xssh.KeyboardInteractiveChallenge {
	answered := false
	return func(_, _ string, questions []string, echos []bool) ([]string, error) {
		answers := make([]string, len(questions))
		if len(questions) == 1 && !echos[0] && !answered && isPasswordPrompt(questions[0]) {
			answered = true
			answers[0] = password
		}
		return answers, nil
	}
}

func isPasswordPrompt(prompt string) bool {
	prompt = strings.ToLower(prompt)
	return strings.Contains(prompt, "password") || strings.Contains(prompt, "passphrase")
}
