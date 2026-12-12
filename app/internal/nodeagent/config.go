// Package nodeagent is the coppersmith node agent (issue #126), the program
// cmd/coppersmith runs on a remote server as root under systemd. It
// enrolls the server with Copperforge, keeps one outbound WebSocket open,
// reports facts and installs updates. Copperforge may only ask it for a
// fixed set of validated actions; it never runs a command line Copperforge
// sends as root.
//
// The package imports only the standard library, nodeproto and the
// WebSocket client, because Copperforge builds it on demand (in a
// container on the sandbox runner) from the source embedded in its own
// binary.
package nodeagent

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Paths on the node.
const (
	ConfigDir  = "/etc/coppersmith"
	BinaryPath = "/usr/local/bin/coppersmith"
	UnitPath   = "/etc/systemd/system/coppersmith.service"
	UnitName   = "coppersmith.service"
)

// Config is the agent's configuration file (ConfigDir/config.json).
type Config struct {
	URL      string `json:"url"` // Copperforge, e.g. https://forge.example.com
	NodeID   int64  `json:"node_id"`
	NodeName string `json:"node_name"`
}

// Dir holds the agent's files; tests point it at a temporary directory.
type Dir string

func (d Dir) configPath() string { return filepath.Join(string(d), "config.json") }
func (d Dir) keyPath() string    { return filepath.Join(string(d), "key") }

// LoadConfig reads the configuration.
func (d Dir) LoadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(d.configPath())
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", d.configPath(), err)
	}
	if err := ValidURL(c.URL); err != nil {
		return c, err
	}
	if c.NodeID <= 0 {
		return c, errors.New("the configuration has no node ID; enroll first")
	}
	return c, nil
}

// SaveConfig writes the configuration (mode 0600, directory 0700).
func (d Dir) SaveConfig(c Config) error {
	if err := os.MkdirAll(string(d), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(d.configPath(), append(b, '\n'), 0o600)
}

// Key returns the node's private key, creating it on first use.
func (d Dir) Key() (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(d.keyPath())
	if err == nil {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s: not a coppersmith key", d.keyPath())
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(string(d), 0o700); err != nil {
		return nil, err
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	enc := base64.StdEncoding.EncodeToString(priv.Seed()) + "\n"
	if err := writeFileAtomic(d.keyPath(), []byte(enc), 0o600); err != nil {
		return nil, err
	}
	return priv, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ValidURL checks a Copperforge URL: http or https, a host, no
// credentials, query or fragment.
func ValidURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid Copperforge URL %q", s)
	}
	return nil
}
