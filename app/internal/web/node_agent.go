package web

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/nodeproto"
	"copperforge/internal/store"

	"github.com/coder/websocket"
)

// The routes node agents use (issue #126), all under /agent/: public (no
// session, no CSRF token) because a fresh server has neither. Each
// authenticates on its own: the install script and first download with
// the node's single-use join token, enrollment by consuming it, the
// WebSocket and self-update downloads with the node's ed25519 key.

// nodeURLRe is what a node URL may look like: it is pasted into a shell
// script, so only plain URL characters are allowed.
var nodeURLRe = regexp.MustCompile(`^https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[A-Za-z0-9._~/-]*)?$`)

// validNodeURL checks a URL nodes use to reach Copperforge.
func validNodeURL(s string) bool { return nodeURLRe.MatchString(s) }

// nodeURL is the URL nodes use to reach Copperforge: the Node connection
// URL setting, or the URL the administrator is browsing on.
func (s *Server) nodeURL(r *http.Request) string {
	if v, _, err := s.store.GetSetting(r.Context(), store.SettingNodeURL); err == nil && v != "" {
		return v
	}
	return strings.TrimRight(s.baseURL(r), "/")
}

// installCommand is the line an administrator pastes on the server.
func installCommand(base, token string) string {
	return "curl -fsSL '" + base + nodeproto.InstallPath + "?t=" + token + "' | sudo sh"
}

// installScript is served by GET /agent/install.sh. @URL@ and @TOKEN@ are
// replaced with checked values (validNodeURL, a base64url token).
const installScript = `#!/bin/sh
# Copperforge: installs the coppersmith node agent (issue #126).
set -eu
URL='@URL@'
TOKEN='@TOKEN@'
fail() { echo "coppersmith: $*" >&2; exit 1; }
[ "$(id -u)" -eq 0 ] || fail "run this as root (... | sudo sh)"
[ -r /etc/os-release ] || fail "cannot read /etc/os-release"
. /etc/os-release
case " ${ID:-} ${ID_LIKE:-} " in
  *" debian "*|*" ubuntu "*) ;;
  *) fail "only Debian and Ubuntu are supported (this is ${PRETTY_NAME:-an unknown system})" ;;
esac
command -v systemctl >/dev/null 2>&1 || fail "systemd is required"
command -v curl >/dev/null 2>&1 || fail "curl is required"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) fail "unsupported architecture $(uname -m)" ;;
esac
[ ! -e /etc/coppersmith/config.json ] || fail "this server is already enrolled; run 'coppersmith uninstall' first to enroll it again"
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
echo "Downloading the coppersmith agent ($ARCH)..."
tries=0
while :; do
  code=$(curl -sS -o "$tmp" -w '%{http_code}' "$URL/agent/download/$ARCH?t=$TOKEN") || fail "download failed"
  [ "$code" = 200 ] && break
  if [ "$code" = 503 ] && [ "$tries" -lt 90 ]; then
    tries=$((tries + 1))
    echo "  Copperforge is building the agent; retrying in 10 seconds..."
    sleep 10
    continue
  fi
  fail "download refused (HTTP $code): $(head -c 300 "$tmp")"
done
install -m 0755 "$tmp" /usr/local/bin/coppersmith
/usr/local/bin/coppersmith enroll "$URL" "$TOKEN"
/usr/local/bin/coppersmith install-service
echo "Installed. Approve this server in Copperforge after checking that the fingerprint above matches."
`

var joinTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{20,100}$`)

func agentError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

// handleAgentInstall serves the install script for a valid join token.
func (s *Server) handleAgentInstall(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("t")
	if !joinTokenRe.MatchString(tok) {
		agentError(w, http.StatusForbidden, "invalid join token")
		return
	}
	if _, err := s.store.NodeByJoinToken(r.Context(), tok); err != nil {
		agentError(w, http.StatusForbidden, "this install command is invalid, used or expired: create a new one on the node's page in Copperforge")
		return
	}
	base := s.nodeURL(r)
	if !validNodeURL(base) {
		agentError(w, http.StatusInternalServerError, "Copperforge's node connection URL is not valid; set it under Settings → Nodes")
		return
	}
	script := strings.NewReplacer("@URL@", base, "@TOKEN@", tok).Replace(installScript)
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, script)
}

// handleAgentDownload serves an agent binary to the install script (join
// token) or to an approved agent updating itself (signed request). While
// the binary is still being built it answers 503 so the script retries.
func (s *Server) handleAgentDownload(w http.ResponseWriter, r *http.Request) {
	arch := r.PathValue("arch")
	if !nodeproto.ValidArch(arch) {
		agentError(w, http.StatusNotFound, "unsupported architecture")
		return
	}
	node, allowed := s.agentDownloadAllowed(r, arch)
	if !allowed {
		agentError(w, http.StatusForbidden, "not allowed")
		return
	}
	path, sum, ok := s.nodeBuilder.Binary(arch)
	if !ok {
		if err := s.nodeBuilder.Ensure(s.chatCtx); err != nil {
			agentError(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		w.Header().Set("Retry-After", "10")
		agentError(w, http.StatusServiceUnavailable, "the agent is being built; retry shortly")
		return
	}
	f, err := os.Open(path)
	if err != nil {
		agentError(w, http.StatusServiceUnavailable, "the agent binary is not available")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set(nodeproto.HeaderSHA256, sum)
	w.Header().Set(nodeproto.HeaderVersion, s.nodeBuilder.Version())
	if node > 0 && (s.nodeBusy(node) || s.nodeHub.ExecRunning(node)) {
		// `coppersmith update` (issue #145) restarts the agent itself; it
		// refuses while this is set unless forced. Self-updates are
		// already held back by the hub.
		w.Header().Set(nodeproto.HeaderBusy, "1")
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+nodeproto.BinaryName(arch)+`"`)
	_, _ = io.Copy(w, f)
}

// agentDownloadAllowed checks a download: a join token (node 0) or a
// request signed by an approved node (its ID).
func (s *Server) agentDownloadAllowed(r *http.Request, arch string) (int64, bool) {
	if tok := r.URL.Query().Get("t"); tok != "" {
		if !joinTokenRe.MatchString(tok) {
			return 0, false
		}
		_, err := s.store.NodeByJoinToken(r.Context(), tok)
		return 0, err == nil
	}
	id, err1 := strconv.ParseInt(r.Header.Get(nodeproto.HeaderNode), 10, 64)
	ts, err2 := strconv.ParseInt(r.Header.Get(nodeproto.HeaderTime), 10, 64)
	if err1 != nil || err2 != nil || id <= 0 || !nodeproto.FreshTime(ts, time.Now()) {
		return 0, false
	}
	n, err := s.store.GetNode(r.Context(), id)
	if err != nil || n.Status != store.NodeActive {
		return 0, false
	}
	pub, err := nodeproto.ParsePublicKey(n.PublicKey)
	if err != nil || !nodeproto.Verify(pub, nodeproto.DownloadMessage(id, arch, ts), r.Header.Get(nodeproto.HeaderSig)) {
		return 0, false
	}
	return id, true
}

// handleAgentEnroll consumes a join token: the node records the agent's
// public key and waits for approval.
func (s *Server) handleAgentEnroll(w http.ResponseWriter, r *http.Request) {
	var req nodeproto.EnrollRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
		agentError(w, http.StatusBadRequest, "invalid request")
		return
	}
	if err := req.Validate(); err != nil {
		agentError(w, http.StatusBadRequest, err.Error())
		return
	}
	n, err := s.store.EnrollNode(r.Context(), store.Enrollment{
		Token: req.Token, PublicKey: req.PublicKey, Hostname: req.Hostname, IP: clientIP(r),
		OSID: req.OSID, OSVersion: req.OSVersion, Arch: req.Arch,
	})
	switch {
	case errors.Is(err, store.ErrJoinToken):
		agentError(w, http.StatusForbidden, err.Error())
		return
	case errors.Is(err, store.ErrConflict):
		agentError(w, http.StatusConflict, "this key already belongs to another node")
		return
	case err != nil:
		s.log.Error("enroll node", "err", err)
		agentError(w, http.StatusInternalServerError, "enrollment failed")
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.enrolled",
		"Node "+n.Name+" enrolled from "+n.EnrollIP+" ("+n.Hostname+"); waiting for approval")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(nodeproto.EnrollResponse{NodeID: n.ID, NodeName: n.Name})
}

// handleAgentConnect upgrades to the agent's WebSocket and hands it to the
// hub, which authenticates it with the node's key.
func (s *Server) handleAgentConnect(w http.ResponseWriter, r *http.Request) {
	// The server's ReadTimeout set a deadline on the connection; the
	// WebSocket lives for days.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	ws, err := websocket.Accept(w, r, nil) // agents send no Origin; browsers from other origins are refused
	if err != nil {
		return
	}
	s.nodeHub.Serve(r.Context(), ws)
}
