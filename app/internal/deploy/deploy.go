// Package deploy deploys a project's commits to its nodes (issues #111 and
// #126): a Fable security review of the commit, then the node's agent
// unpacks the commit's files and runs the deployment type's fixed script
// as the unprivileged coppersmith user (node.go), and a verification that
// the node now runs that commit. The SSH and cloud targets of #111 were
// replaced by nodes; their settings stay stored but cannot deploy. Every
// network dependency sits behind an interface (NodeRunner, the HTTP
// client, llm.Client) so tests use fakes only.
package deploy

import (
	"errors"
	"net/url"
	"regexp"
	"strings"

	"copperforge/internal/compose"
	"copperforge/internal/store"
)

// StaticImage is the nginx image static sites are served with.
const StaticImage = compose.StaticImage

// ValidKind checks a deployment type.
func ValidKind(v string) bool {
	switch v {
	case store.DeployStatic, store.DeployStaticDocker, store.DeployContainer, store.DeployCustom, store.DeployCompose:
		return true
	}
	return false
}

// KindName is a deployment type's name for people.
func KindName(kind string) string {
	switch kind {
	case store.DeployStatic:
		return "Static site (nginx on the server)"
	case store.DeployStaticDocker:
		return "Static site (nginx container)"
	case store.DeployContainer:
		return "App in one Docker container"
	case store.DeployCompose:
		return "Container template (Docker tab)"
	}
	return "Custom deploy command"
}

// ReleaseFile is written into the app directory with the deployed commit
// ID; verification reads it back.
const ReleaseFile = ".copperforge-release"

// ValidHealthURL checks the optional health-check URL.
func ValidHealthURL(v string) error {
	if v == "" {
		return nil
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return errors.New("the health check must be an http:// or https:// URL without credentials")
	}
	return nil
}

// ValidBlockOn checks a review blocking policy.
func ValidBlockOn(v string) bool {
	switch v {
	case store.BlockCritical, store.BlockHigh, store.BlockMedium, store.BlockNone:
		return true
	}
	return false
}

// shQuote quotes s for a POSIX shell.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Scrub replaces each secret in msg with a placeholder. A secret is also
// matched without surrounding whitespace (a PEM key ends with a newline
// that trimmed text no longer has). Database passwords, which Copperforge
// never knows (issue #127: they exist only on the node), are matched by
// shape instead: the password of a postgres:// URL and the value of
// PGPASSWORD or POSTGRES_PASSWORD, in case an app logs its environment.
func Scrub(msg string, secrets ...string) string {
	for _, s := range secrets {
		for _, v := range []string{s, strings.TrimSpace(s)} {
			if len(v) >= 6 {
				msg = strings.ReplaceAll(msg, v, "[secret]")
			}
		}
	}
	msg = dbURLPassword.ReplaceAllString(msg, "${1}[secret]@")
	return dbEnvPassword.ReplaceAllString(msg, "${1}[secret]")
}

// Shapes of database passwords Scrub hides.
var (
	// postgres://, postgresql:// and driver forms such as
	// postgresql+asyncpg://.
	dbURLPassword = regexp.MustCompile(`(?i)(postgres(?:ql)?(?:\+[a-z0-9]+)?://[^:/?#@\s]*:)[^@\s]+@`)
	// NAME=value, NAME: value, NAME='value' and "NAME":"value" (JSON).
	dbEnvPassword = regexp.MustCompile(`\b((?:PGPASSWORD|POSTGRES_PASSWORD)["']?\s*[=:]\s*["']?)[^\s'"]+`)
)
