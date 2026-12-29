package ssh

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"

	xssh "golang.org/x/crypto/ssh"

	"github.com/skir-hz/ghosthand/internal/backend"
	"github.com/skir-hz/ghosthand/internal/errs"
	"github.com/skir-hz/ghosthand/internal/sshcfg"
)

const defaultPort = 22

const (
	markerAuthority = "@cert-authority"
	markerRevoked   = "@revoked"
)

// plainKeyTypes lists the known_hosts key types that can be verified, most preferred first. Entries of
// other types are skipped like OpenSSH does.
var plainKeyTypes = []string{
	xssh.KeyAlgoED25519, xssh.KeyAlgoECDSA256, xssh.KeyAlgoECDSA384, xssh.KeyAlgoECDSA521,
	xssh.KeyAlgoSKED25519, xssh.KeyAlgoSKECDSA256, xssh.KeyAlgoRSA,
}

// certAlgorithms lists the host certificate algorithms, most preferred first. The type of a CA key says
// nothing about the type of the host keys it signed, so any trusted CA enables all of them.
var certAlgorithms = []string{
	xssh.CertAlgoED25519v01, xssh.CertAlgoECDSA256v01, xssh.CertAlgoECDSA384v01, xssh.CertAlgoECDSA521v01,
	xssh.CertAlgoSKED25519v01, xssh.CertAlgoSKECDSA256v01,
	xssh.CertAlgoRSASHA512v01, xssh.CertAlgoRSASHA256v01, xssh.CertAlgoRSAv01,
}

// knownHostsLine is one entry whose key is decoded only if the entry applies to a host.
type knownHostsLine struct {
	number   int
	marker   string
	patterns string
	keyType  string
	keyData  string
}

type knownHosts []knownHostsLine

// loadKnownHosts reads the file strictly: without it no host can be verified, so any problem is a
// configuration error and never an implicit "unknown host".
func loadKnownHosts(path string) (knownHosts, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid,
			"SSH known_hosts or key file does not exist", err)
	}
	if err != nil {
		return nil, backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid,
			"SSH known_hosts file cannot be read", err)
	}
	var out knownHosts
	number := 0
	for line := range strings.Lines(string(data)) {
		number++
		fields := strings.Fields(line)
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") {
			continue
		}
		entry := knownHostsLine{number: number}
		if strings.HasPrefix(fields[0], "@") {
			entry.marker, fields = fields[0], fields[1:]
			if entry.marker != markerAuthority && entry.marker != markerRevoked {
				return nil, invalidKnownHosts(number, errors.New("unknown marker"))
			}
		}
		if len(fields) < 2 {
			return nil, invalidKnownHosts(number, errors.New("incomplete entry"))
		}
		entry.patterns, entry.keyType = fields[0], fields[1]
		if len(fields) > 2 {
			entry.keyData = fields[2]
		}
		out = append(out, entry)
	}
	return out, nil
}

func invalidKnownHosts(line int, cause error) error {
	return backend.Failure(backend.ErrConfigInvalid, errs.ConfigInvalid,
		fmt.Sprintf("SSH known_hosts line %d is invalid", line), cause)
}

// hostKeys is what known_hosts says about one host.
type hostKeys struct {
	trusted, authorities, revoked []xssh.PublicKey
}

// lookup collects the entries for host and, when known, its IP address. For any port other than 22 only
// "[host]:port" names are looked up; an entry for the bare host belongs to port 22 and must not vouch
// for another service on the same machine.
func (k knownHosts) lookup(host, ip string, port int) (hostKeys, error) {
	var names []string
	for _, name := range []string{host, ip} {
		if name == "" || slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
	}
	if port != defaultPort {
		for i, name := range names {
			names[i] = "[" + name + "]:" + strconv.Itoa(port)
		}
	}
	var out hostKeys
	for _, line := range k {
		matched, err := line.matches(names)
		if err != nil {
			return hostKeys{}, invalidKnownHosts(line.number, err)
		}
		if !matched || !slices.Contains(plainKeyTypes, line.keyType) {
			continue
		}
		key, err := line.key()
		if err != nil {
			return hostKeys{}, invalidKnownHosts(line.number, err)
		}
		switch line.marker {
		case markerRevoked:
			out.revoked = append(out.revoked, key)
		case markerAuthority:
			out.authorities = append(out.authorities, key)
		default:
			out.trusted = append(out.trusted, key)
		}
	}
	return out, nil
}

func (l knownHostsLine) key() (xssh.PublicKey, error) {
	blob, err := base64.StdEncoding.DecodeString(l.keyData)
	if err != nil {
		return nil, err
	}
	key, err := xssh.ParsePublicKey(blob)
	if err != nil {
		return nil, err
	}
	if key.Type() != l.keyType {
		return nil, errors.New("key type does not match the key")
	}
	return key, nil
}

func (l knownHostsLine) matches(names []string) (bool, error) {
	hashed, ok := strings.CutPrefix(l.patterns, "|")
	if !ok {
		return sshcfg.MatchPatterns(l.patterns, names...), nil
	}
	parts := strings.Split(hashed, "|")
	if len(parts) != 3 || parts[0] != "1" {
		return false, errors.New("unsupported host name hash")
	}
	salt, saltErr := base64.StdEncoding.DecodeString(parts[1])
	want, hashErr := base64.StdEncoding.DecodeString(parts[2])
	if err := errors.Join(saltErr, hashErr); err != nil {
		return false, err
	}
	return slices.ContainsFunc(names, func(name string) bool {
		// OpenSSH lowercases names before hashing them; other tools may not.
		return hashEquals(salt, want, name) || hashEquals(salt, want, strings.ToLower(name))
	}), nil
}

func hashEquals(salt, want []byte, name string) bool {
	mac := hmac.New(sha1.New, salt)
	mac.Write([]byte(name))
	return hmac.Equal(mac.Sum(nil), want)
}

// algorithms derives the host key algorithms to negotiate. x/crypto would otherwise let the server pick
// a key type that known_hosts does not cover, failing for hosts that are in fact known.
func (h hostKeys) algorithms() []string {
	var out []string
	if slices.ContainsFunc(h.authorities, h.notRevoked) {
		out = append(out, certAlgorithms...)
	}
	for _, keyType := range plainKeyTypes {
		if !slices.ContainsFunc(h.trusted, func(key xssh.PublicKey) bool {
			return key.Type() == keyType && h.notRevoked(key)
		}) {
			continue
		}
		if keyType == xssh.KeyAlgoRSA {
			// "ssh-rsa" names both the key type and the SHA-1 signature; prefer SHA-2 signatures.
			out = append(out, xssh.KeyAlgoRSASHA512, xssh.KeyAlgoRSASHA256)
		}
		out = append(out, keyType)
	}
	return out
}

func (h hostKeys) notRevoked(key xssh.PublicKey) bool { return !containsKey(h.revoked, key) }

// verify is the HostKeyCallback for a host whose entries were collected by lookup.
func (h hostKeys) verify(address string, remote net.Addr, key xssh.PublicKey) error {
	checker := xssh.CertChecker{
		IsHostAuthority: func(authority xssh.PublicKey, _ string) bool {
			return containsKey(h.authorities, authority)
		},
		IsRevoked: func(cert *xssh.Certificate) bool {
			return containsKey(h.revoked, cert.Key) || containsKey(h.revoked, cert.SignatureKey)
		},
		HostKeyFallback: func(_ string, _ net.Addr, key xssh.PublicKey) error {
			switch {
			case containsKey(h.revoked, key):
				return errors.New("host key is revoked")
			case !containsKey(h.trusted, key):
				return errors.New("host key does not match known_hosts")
			}
			return nil
		},
	}
	return checker.CheckHostKey(address, remote, key)
}

func containsKey(keys []xssh.PublicKey, key xssh.PublicKey) bool {
	blob := key.Marshal()
	return slices.ContainsFunc(keys, func(other xssh.PublicKey) bool { return bytes.Equal(other.Marshal(), blob) })
}
