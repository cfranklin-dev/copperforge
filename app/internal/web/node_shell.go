package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/nodeproto"
	"copperforge/internal/store"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"golang.org/x/crypto/bcrypt"
)

// Node shells (issue #126 phase 3). Opening a terminal asks for the
// administrator's own password again (unless entered in the last five
// minutes in this session, or the proxy authenticates users), then hands
// the browser a single-use ticket for the WebSocket at
// /nodes/{id}/shell/ws. Copperforge relays keystrokes and output between
// that WebSocket and the agent, which runs a login shell as the
// unprivileged coppersmith user. Every session is audit-logged and its
// output recorded (store.NodeShell); a shell closes after 15 minutes
// without input.

// Shell timings.
const (
	shellGrace     = 5 * time.Minute
	shellTicketTTL = time.Minute
)

// shellOutQueue is how many output chunks may wait for a slow browser
// before the shell is closed.
const shellOutQueue = 256

// shellIdle closes a shell without input (a variable so tests can shorten
// it, with shellIdleTick, which also re-checks the session).
var (
	shellIdle     = 15 * time.Minute
	shellIdleTick = 30 * time.Second
)

// shellTicket lets one WebSocket open one shell.
type shellTicket struct {
	nodeID int64
	sess   string // the session's ID hash
	actor  store.Actor
	proxy  bool // the proxy authenticated the user (AUTH_DISABLED)
	exp    time.Time
}

// shellConn is an open shell.
type shellConn struct {
	id      string
	dbID    int64
	nodeID  int64
	actor   store.Actor
	sess    string // the session's ID hash, re-checked while the shell is open
	ws      *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	started time.Time
	// out queues output for the browser; its own goroutine writes it, so a
	// slow browser never stalls the agent's connection.
	out chan []byte

	mu        sync.Mutex
	buf       []byte // the transcript's tail
	total     int64
	lastInput time.Time
	once      sync.Once
}

// nodeShells tracks tickets, open shells and recent re-authentications.
type nodeShells struct {
	mu      sync.Mutex
	tickets map[string]shellTicket
	conns   map[string]*shellConn
	reauth  map[string]time.Time // session ID hash -> last password check
}

func (n *nodeShells) countFor(nodeID int64) int {
	c := 0
	for _, sc := range n.conns {
		if sc.nodeID == nodeID {
			c++
		}
	}
	return c
}

// shellTabView is the Shell tab.
type shellTabView struct {
	CanOpen     bool   // approved and connected
	NeedsPass   bool   // the password must be entered
	Error       string // a failed open
	Open        int    // shells open on this node
	Past        []store.NodeShell
	TerminalWS  string // set once a ticket is issued: the WebSocket path
	AssetXterm  string
	AssetWebgl  string
	AssetFit    string
	AssetCSS    string
	Max         int
	IdleMinutes int
}

func (s *Server) shellTab(r *http.Request, n store.Node) (shellTabView, error) {
	v := shellTabView{CanOpen: n.Status == store.NodeActive && s.nodeHub.Connected(n.ID), Max: nodeproto.MaxShells,
		IdleMinutes: int(shellIdle / time.Minute)}
	v.NeedsPass = s.needsPassword(sessionFrom(r.Context()))
	s.shells.mu.Lock()
	v.Open = s.shells.countFor(n.ID)
	s.shells.mu.Unlock()
	var err error
	v.Past, err = s.store.ListNodeShells(r.Context(), n.ID)
	return v, err
}

// renderShellTab renders the Shell tab or, for htmx, its card.
func (s *Server) renderShellTab(w http.ResponseWriter, r *http.Request, status int, n store.Node, v shellTabView) {
	nv := s.nodeViewOf(r, n, "shell")
	nv.Shell = v
	if wantsFragment(r) {
		s.fragment(w, r, status, "node", "node-shell", nv)
		return
	}
	s.page(w, r, status, "node", "nodes", n.Name, nv)
}

// verifyOwnPassword checks the signed-in administrator's own password: the
// built-in administrator's, or the user's.
func (s *Server) verifyOwnPassword(r *http.Request, sess *session, pw string) bool {
	if sess.UserID == 0 {
		return s.checkPassword(pw)
	}
	if pw == "" || len(pw) > maxPasswordBytes {
		return false
	}
	hash, err := s.store.UserPasswordHash(r.Context(), sess.UserID)
	if err != nil {
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(pw))
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)) == nil
}

// needsPassword reports whether the session must enter its password again
// before a sensitive action (a shell, showing a .env): not within
// shellGrace of the last time, nor when the proxy authenticates users.
func (s *Server) needsPassword(sess *session) bool {
	s.shells.mu.Lock()
	defer s.shells.mu.Unlock()
	return !s.cfg.AuthDisabled && (sess == nil || time.Since(s.shells.reauth[sess.IDHash]) > shellGrace)
}

// checkPasswordAgain checks the submitted password (throttled) for a
// sensitive action named in the log, and remembers the success for
// shellGrace. A failure returns its status and message.
func (s *Server) checkPasswordAgain(r *http.Request, sess *session, what string) (int, string) {
	key := clientIP(r) + "|shell|" + strconv.FormatInt(sess.UserID, 10)
	if wait := s.throttle.blocked(key); wait > 0 {
		return http.StatusTooManyRequests, "Too many wrong passwords. Try again in " + wait.Round(time.Minute).String() + "."
	}
	if !s.verifyOwnPassword(r, sess, r.PostFormValue("password")) {
		s.throttle.fail(key)
		s.log.Warn("wrong password for "+what, "path", r.URL.Path, "ip", clientIP(r))
		return http.StatusUnauthorized, "Wrong password."
	}
	s.throttle.reset(key)
	s.shells.mu.Lock()
	defer s.shells.mu.Unlock()
	if s.shells.reauth == nil {
		s.shells.reauth = map[string]time.Time{}
	}
	s.shells.reauth[sess.IDHash] = time.Now()
	return 0, ""
}

// handleNodeShellOpen re-authenticates and issues a ticket for a terminal.
func (s *Server) handleNodeShellOpen(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	sess := sessionFrom(r.Context())
	v, err := s.shellTab(r, n)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	fail := func(status int, msg string) {
		v.Error = msg
		s.renderShellTab(w, r, status, n, v)
	}
	switch {
	case sess == nil:
		fail(http.StatusForbidden, "Sign in again.")
		return
	case !v.CanOpen:
		fail(http.StatusConflict, "The node's agent is not connected.")
		return
	case v.Open >= nodeproto.MaxShells:
		fail(http.StatusConflict, "This node already has "+strconv.Itoa(nodeproto.MaxShells)+" shells open.")
		return
	}
	if v.NeedsPass {
		if status, msg := s.checkPasswordAgain(r, sess, "a node shell"); msg != "" {
			fail(status, msg)
			return
		}
	}
	actor, _ := store.ActorFrom(r.Context())
	tok := randomToken(24)
	s.shells.mu.Lock()
	if s.shells.tickets == nil {
		s.shells.tickets = map[string]shellTicket{}
	}
	for k, t := range s.shells.tickets {
		if time.Now().After(t.exp) {
			delete(s.shells.tickets, k)
		}
	}
	s.shells.tickets[tok] = shellTicket{nodeID: n.ID, sess: sess.IDHash, actor: actor, proxy: s.cfg.AuthDisabled, exp: time.Now().Add(shellTicketTTL)}
	s.shells.mu.Unlock()
	v.NeedsPass, v.Error = false, ""
	v.TerminalWS = "/nodes/" + strconv.FormatInt(n.ID, 10) + "/shell/ws?t=" + tok
	for dst, p := range map[*string]string{&v.AssetXterm: "js/vendor/xterm.js", &v.AssetWebgl: "js/vendor/xterm-addon-webgl.js",
		&v.AssetFit: "js/vendor/xterm-addon-fit.js", &v.AssetCSS: "css/xterm.css"} {
		*dst = s.tmpl.assets[p]
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderShellTab(w, r, http.StatusOK, n, v)
}

// browserMsg is a message from the terminal page: input or a resize.
type browserMsg struct {
	T string `json:"t"` // "i" input, "r" resize
	D string `json:"d,omitempty"`
	C int    `json:"c,omitempty"`
	R int    `json:"r,omitempty"`
}

var shellTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{20,64}$`)

// sameOrigin reports whether a WebSocket request comes from a page of this
// host (browsers always send Origin on WebSockets). It runs before the
// ticket is used, so another site cannot spend it; websocket.Accept checks
// the same again.
func (s *Server) sameOrigin(r *http.Request) bool {
	o, err := url.Parse(r.Header.Get("Origin"))
	if err != nil || o.Host == "" {
		return false
	}
	return strings.EqualFold(o.Host, r.Host) || strings.EqualFold(o.Host, s.publicHost())
}

// publicHost is the host of AGENTFLOW_BASE_URL ("" when unset): a proxy
// that does not forward Host still serves pages from that origin.
func (s *Server) publicHost() string {
	if u, err := url.Parse(s.cfg.BaseURL); err == nil {
		return u.Host
	}
	return ""
}

// handleNodeShellWS bridges the browser's WebSocket and the agent's shell.
func (s *Server) handleNodeShellWS(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	tok := r.URL.Query().Get("t")
	sess := sessionFrom(r.Context())
	if !ok || sess == nil || !shellTokenRe.MatchString(tok) || !s.sameOrigin(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	s.shells.mu.Lock()
	t, found := s.shells.tickets[tok]
	delete(s.shells.tickets, tok) // single use
	full := s.shells.countFor(id) >= nodeproto.MaxShells
	s.shells.mu.Unlock()
	if !found || t.nodeID != id || t.sess != sess.IDHash || time.Now().After(t.exp) {
		http.Error(w, "the terminal ticket is invalid or expired; open the shell again", http.StatusForbidden)
		return
	}
	if full {
		http.Error(w, "too many shells open on this node", http.StatusConflict)
		return
	}
	n, err := s.store.GetNode(r.Context(), id)
	if err != nil || n.Status != store.NodeActive {
		http.Error(w, "node not found", http.StatusNotFound)
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	// The library's origin check stays on too (this host, or the public
	// host when the proxy does not forward Host).
	var opts *websocket.AcceptOptions
	if h := s.publicHost(); h != "" {
		opts = &websocket.AcceptOptions{OriginPatterns: []string{h}}
	}
	ws, err := websocket.Accept(w, r, opts)
	if err != nil {
		return
	}
	ws.SetReadLimit(nodeproto.MaxShellChunk * 2)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	actx := store.WithActor(context.WithoutCancel(s.chatCtx), t.actor)
	dbID, err := s.store.OpenNodeShell(actx, n.ID, t.actor.Name)
	if err != nil {
		ws.Close(websocket.StatusInternalError, "could not record the session")
		return
	}
	sc := &shellConn{id: randomToken(16), dbID: dbID, nodeID: n.ID, actor: t.actor, sess: sess.IDHash, ws: ws, ctx: ctx, cancel: cancel,
		started: time.Now(), lastInput: time.Now(), out: make(chan []byte, shellOutQueue)}
	go s.shellWriter(sc)
	s.shells.mu.Lock()
	if s.shells.conns == nil {
		s.shells.conns = map[string]*shellConn{}
	}
	s.shells.conns[sc.id] = sc
	s.shells.mu.Unlock()
	how := ""
	if t.proxy {
		how = " (proxy-authenticated)"
	}
	_ = s.store.AddEvent(actx, 0, "warn", "node.shell", "Shell opened on node "+n.Name+how)

	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	cols, rows = nodeproto.ClampSize(cols, rows)
	open, _ := nodeproto.NewMsg(nodeproto.TypeShellOpen, nodeproto.ShellOpen{ID: sc.id, Cols: cols, Rows: rows})
	if err := s.nodeHub.Send(ctx, n.ID, open); err != nil {
		s.endShell(sc, "the agent is not connected")
		return
	}
	go s.shellIdleWatch(ctx, sc)
	for {
		var m browserMsg
		if err := wsjson.Read(ctx, ws, &m); err != nil {
			s.endShell(sc, "closed by the user")
			return
		}
		var msg nodeproto.Msg
		switch m.T {
		case "i":
			if len(m.D) == 0 || len(m.D) > nodeproto.MaxShellChunk {
				continue
			}
			sc.mu.Lock()
			sc.lastInput = time.Now()
			sc.mu.Unlock()
			msg, _ = nodeproto.NewMsg(nodeproto.TypeShellInput, nodeproto.ShellData{ID: sc.id, Data: []byte(m.D)})
		case "r":
			c, rr := nodeproto.ClampSize(m.C, m.R)
			msg, _ = nodeproto.NewMsg(nodeproto.TypeShellResize, nodeproto.ShellResize{ID: sc.id, Cols: c, Rows: rr})
		default:
			continue
		}
		if err := s.nodeHub.Send(ctx, n.ID, msg); err != nil {
			s.endShell(sc, "the agent disconnected")
			return
		}
	}
}

// shellWriter sends queued output to the browser.
func (s *Server) shellWriter(sc *shellConn) {
	for {
		select {
		case <-sc.ctx.Done():
			return
		case b := <-sc.out:
			wctx, cancel := context.WithTimeout(sc.ctx, 30*time.Second)
			err := sc.ws.Write(wctx, websocket.MessageBinary, b)
			cancel()
			if err != nil {
				// The read loop then fails too and ends the shell; ending it
				// here would race a browser's own close.
				_ = sc.ws.CloseNow()
				return
			}
		}
	}
}

// shellSessionValid reports whether the session that opened a shell may
// still use it: not logged out or expired, and still an administrator.
func (s *Server) shellSessionValid(ctx context.Context, sc *shellConn) bool {
	sess, err := s.store.GetSession(ctx, sc.sess)
	if err != nil {
		return false
	}
	if sess.UserID == 0 {
		return true
	}
	u, err := s.store.GetUser(ctx, sess.UserID)
	return err == nil && u.Admin
}

// shellIdleWatch closes a shell nobody typed in for shellIdle, or whose
// session ended.
func (s *Server) shellIdleWatch(ctx context.Context, sc *shellConn) {
	t := time.NewTicker(shellIdleTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sc.mu.Lock()
			idle := time.Since(sc.lastInput)
			sc.mu.Unlock()
			if idle > shellIdle {
				s.endShell(sc, "closed after "+shellIdle.String()+" without input")
				return
			}
			if !s.shellSessionValid(ctx, sc) {
				s.endShell(sc, "the session that opened it ended (logged out, expired or no longer an administrator)")
				return
			}
		}
	}
}

// endShell closes a shell once: tells the agent and the browser, records
// the transcript and logs it.
func (s *Server) endShell(sc *shellConn, reason string) {
	sc.once.Do(func() {
		s.shells.mu.Lock()
		delete(s.shells.conns, sc.id)
		s.shells.mu.Unlock()
		ctx := store.WithActor(context.WithoutCancel(s.chatCtx), sc.actor)
		if msg, err := nodeproto.NewMsg(nodeproto.TypeShellClose, nodeproto.ShellClose{ID: sc.id}); err == nil {
			_ = s.nodeHub.Send(ctx, sc.nodeID, msg)
		}
		b, _ := json.Marshal(map[string]string{"t": "x", "reason": reason})
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_ = sc.ws.Write(wctx, websocket.MessageText, b)
		cancel()
		sc.ws.Close(websocket.StatusNormalClosure, "")
		sc.cancel()
		sc.mu.Lock()
		buf, total := append([]byte(nil), sc.buf...), sc.total
		sc.mu.Unlock()
		if err := s.store.CloseNodeShell(ctx, sc.dbID, reason, buf, total); err != nil {
			s.log.Warn("record a node shell", "node", sc.nodeID, "err", err)
		}
		_ = s.store.AddEvent(ctx, 0, "info", "node.shell", "Shell on node "+strconv.FormatInt(sc.nodeID, 10)+" ended after "+
			time.Since(sc.started).Round(time.Second).String()+": "+reason)
	})
}

// shellOutput relays agent output to the browser and the transcript.
func (s *Server) shellOutput(nodeID int64, d nodeproto.ShellData) {
	s.shells.mu.Lock()
	sc := s.shells.conns[d.ID]
	s.shells.mu.Unlock()
	if sc == nil || sc.nodeID != nodeID {
		return
	}
	sc.mu.Lock()
	sc.total += int64(len(d.Data))
	sc.buf = append(sc.buf, d.Data...)
	if over := len(sc.buf) - store.MaxShellTranscript; over > 64<<10 {
		sc.buf = append([]byte(nil), sc.buf[over:]...)
	}
	sc.mu.Unlock()
	select {
	case sc.out <- d.Data:
	case <-sc.ctx.Done():
	default:
		go s.endShell(sc, "the browser could not keep up with the output")
	}
}

// shellExit ends a shell the agent reports as ended.
func (s *Server) shellExit(nodeID int64, e nodeproto.ShellExit) {
	s.shells.mu.Lock()
	sc := s.shells.conns[e.ID]
	s.shells.mu.Unlock()
	if sc != nil && sc.nodeID == nodeID {
		// Off the hub's read loop: ending waits for the browser.
		go s.endShell(sc, truncateRunes(e.Reason, 300))
	}
}

// closeNodeShells ends a node's shells (its agent disconnected: the agent
// kills them with the connection).
func (s *Server) closeNodeShells(nodeID int64, reason string) {
	s.shells.mu.Lock()
	var list []*shellConn
	for _, sc := range s.shells.conns {
		if sc.nodeID == nodeID {
			list = append(list, sc)
		}
	}
	s.shells.mu.Unlock()
	for _, sc := range list {
		go s.endShell(sc, reason)
	}
}

// ansiRe matches terminal escape sequences (CSI, OSC and two-byte ones).
var ansiRe = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)|\x1b[()][0-9A-Za-z]|\x1b[=>78NOMc]|\r")

// plainTranscript turns recorded terminal output into readable text.
func plainTranscript(b []byte) string {
	return ansiRe.ReplaceAllString(string(b), "")
}

// handleNodeShellView shows a recorded session.
func (s *Server) handleNodeShellView(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	sid, ok := pathID(r, "sid")
	if !ok {
		s.notFound(w, r)
		return
	}
	sh, err := s.store.GetNodeShell(r.Context(), n.ID, sid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "node_shell", "nodes", n.Name+" shell #"+strconv.FormatInt(sh.ID, 10),
		struct {
			Node  store.Node
			Shell store.NodeShell
			Text  string
		}{n, sh, plainTranscript(sh.Transcript)})
}

// handleNodeShellDelete deletes a recorded session (its output may hold
// secrets that were printed); the deletion is logged.
func (s *Server) handleNodeShellDelete(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	sid, ok := pathID(r, "sid")
	if !ok {
		s.notFound(w, r)
		return
	}
	sh, err := s.store.GetNodeShell(r.Context(), n.ID, sid)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if sh.ClosedAt == nil {
		s.errorPage(w, r, http.StatusConflict, "This shell is still open.")
		return
	}
	if err := s.store.DeleteNodeShell(r.Context(), n.ID, sid); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "warn", "node.shell", "Recorded shell #"+strconv.FormatInt(sid, 10)+" of node "+n.Name+
		" (opened by "+sh.Actor+") deleted")
	s.setFlash(w, r, "ok", "Recorded shell deleted.")
	s.redirect(w, r, "/nodes/"+strconv.FormatInt(n.ID, 10)+"/shell")
}
