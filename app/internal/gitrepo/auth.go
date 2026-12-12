package gitrepo

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"golang.org/x/crypto/ssh"
)

// IsSSH reports whether a remote URL uses SSH (ssh:// or user@host:path).
func IsSSH(url string) bool {
	ep, err := transport.NewEndpoint(url)
	return err == nil && ep.Protocol == "ssh"
}

// IsHTTP reports whether a remote URL uses HTTP or HTTPS.
func IsHTTP(url string) bool {
	ep, err := transport.NewEndpoint(url)
	return err == nil && (ep.Protocol == "http" || ep.Protocol == "https")
}

// GenerateDeployKey creates an Ed25519 key pair. It returns the private key
// in OpenSSH PEM form and the public key in authorized_keys form.
func GenerateDeployKey(comment string) (private, public string, err error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", "", err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	if comment != "" {
		line += " " + comment
	}
	return string(pem.EncodeToMemory(block)), line, nil
}

// HostKeyFingerprint returns the SHA256 fingerprint and host of a pinned key.
func HostKeyFingerprint(pinned string) (host, fingerprint string) {
	h, key, err := parsePinned(pinned)
	if err != nil {
		return "", ""
	}
	return h, ssh.FingerprintSHA256(key)
}

func parsePinned(pinned string) (string, ssh.PublicKey, error) {
	host, rest, ok := strings.Cut(strings.TrimSpace(pinned), " ")
	if !ok {
		return "", nil, errors.New("malformed pinned host key")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(rest))
	return host, key, err
}

// authState builds the transport auth for one operation and remembers an SSH
// host key learned on first contact (trust on first use).
type authState struct {
	remote  Remote
	learned string
	built   transport.AuthMethod
	done    bool
}

func newAuthState(r Remote) *authState { return &authState{remote: r} }

func (a *authState) method() (transport.AuthMethod, error) {
	if a.done {
		return a.built, nil
	}
	a.done = true
	switch {
	case IsSSH(a.remote.URL):
		if a.remote.SSHKey == "" {
			return nil, errors.New("no deploy key for this SSH remote; save the project to generate one")
		}
		ep, _ := transport.NewEndpoint(a.remote.URL)
		user := ep.User
		if user == "" {
			user = "git"
		}
		keys, err := gitssh.NewPublicKeys(user, []byte(a.remote.SSHKey), "")
		if err != nil {
			return nil, fmt.Errorf("deploy key: %w", err)
		}
		keys.HostKeyCallback = a.hostKeyCallback
		a.built = keys
	case IsHTTP(a.remote.URL) && a.remote.Token != "":
		user := a.remote.Username
		if user == "" {
			user = "agentflow" // forges accept any user name with a token
		}
		a.built = &githttp.BasicAuth{Username: user, Password: a.remote.Token}
	}
	return a.built, nil
}

// hostKeyCallback accepts the pinned key for the host, pins the first key
// seen for a new host, and rejects a changed key.
func (a *authState) hostKeyCallback(hostname string, _ net.Addr, key ssh.PublicKey) error {
	if a.remote.HostKey != "" {
		host, pinned, err := parsePinned(a.remote.HostKey)
		if err == nil && host == hostname {
			if bytes.Equal(pinned.Marshal(), key.Marshal()) {
				return nil
			}
			return fmt.Errorf("the SSH host key for %s changed (now %s); if the server was legitimately re-keyed, clear the pinned key on the project page", hostname, ssh.FingerprintSHA256(key))
		}
		// A different host (the URL changed): pin the new one.
	}
	a.learned = hostname + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
	a.remote.HostKey = a.learned // later connections in this operation must match
	return nil
}

// scrub removes credentials from messages that may echo them back.
func (a *authState) scrub(msg string) string {
	if a.remote.Token != "" {
		msg = strings.ReplaceAll(msg, a.remote.Token, "[token]")
	}
	return msg
}
