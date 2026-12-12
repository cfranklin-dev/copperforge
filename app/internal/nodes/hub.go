package nodes

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"copperforge/internal/nodeproto"
	"copperforge/internal/store"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// ErrOffline means the node's agent is not connected.
var ErrOffline = errors.New("the node's agent is not connected")

// Store is what the hub needs from the database.
type Store interface {
	GetNode(ctx context.Context, id int64) (store.Node, error)
	NodeSeen(ctx context.Context, id int64, version string, facts any) error
}

// Timings of a connection.
const (
	helloTimeout = 15 * time.Second
	pingInterval = 30 * time.Second
	writeTimeout = 30 * time.Second
	maxMessage   = 1 << 20
)

// Events receives what happens on agent connections (the web package
// starts setups and records their progress). Calls come from the
// connection's goroutine and must not block for long.
type Events interface {
	// Connected is called for every new connection; Updating tells
	// whether the agent is about to restart for an update.
	Connected(nodeID int64)
	// UpdateFailed: an offered update failed or was deferred; the agent
	// stays on this connection.
	UpdateFailed(nodeID int64)
	Disconnected(nodeID int64)
	SetupLog(nodeID int64, m nodeproto.SetupLog)
	SetupStep(nodeID int64, m nodeproto.SetupStep)
	SetupDone(nodeID int64, m nodeproto.SetupDone)
	// ShellOutput and ShellExit carry a shell's output and end (phase 3).
	ShellOutput(nodeID int64, m nodeproto.ShellData)
	ShellExit(nodeID int64, m nodeproto.ShellExit)
	// LogLines carries new lines of a monitored log (phase 4).
	LogLines(nodeID int64, m nodeproto.LogLines)
}

// Hub keeps the connected agents, one connection per node.
type Hub struct {
	Store   Store
	Builder *Builder // nil = no updates offered
	Log     *slog.Logger
	Events  Events // nil = none
	// Busy reports a node whose agent must not restart now (a setup or a
	// deployment is running); updates wait. nil = never busy.
	Busy func(nodeID int64) bool

	mu      sync.Mutex
	conns   map[int64]*conn
	offers  map[int64]offer // last update offered per node, across reconnects
	pending map[string]pendingReply
	sinks   map[string]execSink // running app execs by exec ID
}

// execSink receives an exec's output.
type execSink struct {
	nodeID int64
	out    io.Writer
}

// typeDisconnected is delivered to requests of a node whose agent went away.
const typeDisconnected = "_disconnected"

// ErrDisconnected means the agent disconnected before answering.
var ErrDisconnected = errors.New("the node's agent disconnected before it answered")

// pendingReply waits for an agent's answer to a Request.
type pendingReply struct {
	nodeID int64
	ch     chan nodeproto.Msg
}

// Request sends a request to a node's agent and waits for the reply with
// the same message ID (or ctx's end).
func (h *Hub) Request(ctx context.Context, nodeID int64, typ string, v any) (nodeproto.Msg, error) {
	m, err := nodeproto.NewMsg(typ, v)
	if err != nil {
		return m, err
	}
	m.ID = newNonce()[:22]
	ch := make(chan nodeproto.Msg, 1)
	h.mu.Lock()
	if h.pending == nil {
		h.pending = map[string]pendingReply{}
	}
	h.pending[m.ID] = pendingReply{nodeID: nodeID, ch: ch}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.pending, m.ID)
		h.mu.Unlock()
	}()
	if err := h.Send(ctx, nodeID, m); err != nil {
		if ctx.Err() == nil && !errors.Is(err, ErrOffline) {
			err = fmt.Errorf("%w: %w", ErrDisconnected, err) // the connection broke while sending
		}
		return nodeproto.Msg{}, err
	}
	select {
	case r := <-ch:
		if r.Type == typeDisconnected {
			return r, ErrDisconnected
		}
		return r, nil
	case <-ctx.Done():
		return nodeproto.Msg{}, ctx.Err()
	}
}

// Exec runs an app exec on a node as coppersmith and waits for it; output
// goes to out as it comes (out must not block). When ctx ends the exec is
// canceled on the node.
func (h *Hub) Exec(ctx context.Context, nodeID int64, req nodeproto.AppExec, out io.Writer) (nodeproto.AppExecDone, error) {
	h.mu.Lock()
	if h.sinks == nil {
		h.sinks = map[string]execSink{}
	}
	h.sinks[req.ID] = execSink{nodeID: nodeID, out: out}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.sinks, req.ID)
		h.mu.Unlock()
	}()
	m, err := h.Request(ctx, nodeID, nodeproto.TypeAppExec, req)
	if err != nil {
		if ctx.Err() != nil {
			if c, e := nodeproto.NewMsg(nodeproto.TypeAppExecCancel, nodeproto.AppExecCancel{ID: req.ID}); e == nil {
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				_ = h.Send(cctx, nodeID, c)
				cancel()
			}
		}
		return nodeproto.AppExecDone{}, err
	}
	var d nodeproto.AppExecDone
	err = m.Decode(&d)
	return d, err
}

// Firewall applies a node's firewall configuration (only that step).
func (h *Hub) Firewall(ctx context.Context, nodeID int64, cfg nodeproto.SetupConfig) (nodeproto.FirewallDone, error) {
	m, err := h.Request(ctx, nodeID, nodeproto.TypeFirewall, cfg)
	if err != nil {
		return nodeproto.FirewallDone{}, err
	}
	var d nodeproto.FirewallDone
	err = m.Decode(&d)
	return d, err
}

// ExecRunning reports whether a node has an app exec running (a
// deployment step or a check).
func (h *Hub) ExecRunning(nodeID int64) bool { return h.execRunning(nodeID) }

// execRunning reports whether a node has an app exec running.
func (h *Hub) execRunning(nodeID int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range h.sinks {
		if s.nodeID == nodeID {
			return true
		}
	}
	return false
}

// reply delivers an agent's answer to its Request; false when none waits.
func (h *Hub) reply(nodeID int64, m nodeproto.Msg) bool {
	if m.ID == "" {
		return false
	}
	h.mu.Lock()
	p, ok := h.pending[m.ID]
	h.mu.Unlock()
	if !ok || p.nodeID != nodeID {
		return false
	}
	select {
	case p.ch <- m:
	default:
	}
	return true
}

// offer is an update sent to a node.
type offer struct {
	version string
	at      time.Time
}

// reofferAfter is how long a node that came back on its old version (the
// update failed and systemd rolled it back) waits before the same version
// is offered again.
const reofferAfter = time.Hour

type conn struct {
	nodeID  int64
	version string
	arch    string
	ws      *websocket.Conn
	cancel  context.CancelFunc

	offered  string // the version last offered as an update, or "skipped" once the guard was logged (under Hub.mu)
	updating bool   // an update was sent and the agent has not refused it (under Hub.mu)
}

// Updating reports whether a node's agent was just sent an update it may
// be installing (it restarts soon).
func (h *Hub) Updating(id int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.conns[id]
	return c != nil && c.updating
}

// Connected reports whether a node's agent is connected.
func (h *Hub) Connected(id int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.conns[id]
	return ok
}

// Send sends a message to a node's agent.
func (h *Hub) Send(ctx context.Context, id int64, m nodeproto.Msg) error {
	h.mu.Lock()
	c := h.conns[id]
	h.mu.Unlock()
	if c == nil {
		return ErrOffline
	}
	return c.write(ctx, m)
}

func (c *conn) write(ctx context.Context, m nodeproto.Msg) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return wsjson.Write(ctx, c.ws, m)
}

// Disconnect closes a node's connection, if any.
func (h *Hub) Disconnect(id int64) {
	h.mu.Lock()
	c := h.conns[id]
	h.mu.Unlock()
	if c != nil {
		c.cancel()
	}
}

// Uninstall tells a connected agent to remove itself (the node was
// deleted). An offline agent is refused on its next connect instead.
func (h *Hub) Uninstall(ctx context.Context, id int64) {
	m, _ := nodeproto.NewMsg(nodeproto.TypeUninstall, nil)
	if err := h.Send(ctx, id, m); err == nil {
		h.Log.Info("asked a node agent to uninstall", "node", id)
	}
	h.Disconnect(id)
}

func newNonce() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func send(ctx context.Context, ws *websocket.Conn, typ string, v any) error {
	m, err := nodeproto.NewMsg(typ, v)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return wsjson.Write(ctx, ws, m)
}

// Serve runs one agent connection until it ends: the challenge, the
// signed hello, then heartbeats and facts. It closes ws.
func (h *Hub) Serve(ctx context.Context, ws *websocket.Conn) {
	defer ws.CloseNow()
	ws.SetReadLimit(maxMessage)
	nonce := newNonce()
	if send(ctx, ws, nodeproto.TypeChallenge, nodeproto.Challenge{Nonce: nonce}) != nil {
		return
	}
	hctx, cancel := context.WithTimeout(ctx, helloTimeout)
	var m nodeproto.Msg
	err := wsjson.Read(hctx, ws, &m)
	cancel()
	if err != nil {
		return
	}
	var hello nodeproto.Hello
	if m.Type != nodeproto.TypeHello || m.Decode(&hello) != nil {
		_ = send(ctx, ws, nodeproto.TypeError, nodeproto.Error{Message: "expected hello"})
		return
	}
	hello.Version = nodeproto.CleanVersion(hello.Version)
	node, verdict := h.authenticate(ctx, hello, nonce)
	switch verdict {
	case authRevoked:
		_ = send(ctx, ws, nodeproto.TypeRevoked, nil)
		ws.Close(websocket.StatusPolicyViolation, "revoked")
		return
	case authRetry:
		// A database problem must never stop an agent for good: it is
		// told to try again later.
		_ = send(ctx, ws, nodeproto.TypeError, nodeproto.Error{Message: "Copperforge could not check this node; retrying"})
		ws.Close(websocket.StatusTryAgainLater, "try again later")
		return
	}
	switch node.Status {
	case store.NodePending:
		_ = h.Store.NodeSeen(ctx, node.ID, hello.Version, nil)
		_ = send(ctx, ws, nodeproto.TypePending, nil)
		ws.Close(websocket.StatusNormalClosure, "pending approval")
		return
	case store.NodeActive:
	default:
		_ = send(ctx, ws, nodeproto.TypeRevoked, nil)
		ws.Close(websocket.StatusPolicyViolation, "revoked")
		return
	}
	if send(ctx, ws, nodeproto.TypeWelcome, nodeproto.Welcome{NodeName: node.Name}) != nil {
		return
	}

	cctx, stop := context.WithCancel(ctx)
	defer stop()
	c := &conn{nodeID: node.ID, version: hello.Version, arch: hello.Arch, ws: ws, cancel: stop}
	if h.Events != nil {
		// Deferred first so it runs last, after unregister: a handler can
		// tell from Connected whether a newer connection replaced this one.
		defer h.Events.Disconnected(node.ID)
	}
	h.register(c)
	defer h.unregister(c)
	_ = h.Store.NodeSeen(ctx, node.ID, hello.Version, nil)
	h.Log.Info("node agent connected", "node", node.ID, "name", node.Name, "version", short(hello.Version))
	h.offerUpdate(cctx, c)
	if h.Events != nil {
		h.Events.Connected(node.ID)
	}

	go func() {
		t := time.NewTicker(pingInterval)
		defer t.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case <-t.C:
				pctx, cancel := context.WithTimeout(cctx, writeTimeout)
				err := ws.Ping(pctx)
				cancel()
				if err != nil {
					stop()
					return
				}
				_ = h.Store.NodeSeen(context.WithoutCancel(cctx), node.ID, hello.Version, nil)
			}
		}
	}()
	for {
		var m nodeproto.Msg
		if err := wsjson.Read(cctx, ws, &m); err != nil {
			h.Log.Info("node agent disconnected", "node", node.ID)
			return
		}
		if m.Type == nodeproto.TypeLogsSnapshotOK || m.Type == nodeproto.TypeInventoryOK ||
			m.Type == nodeproto.TypeAppExecDone || m.Type == nodeproto.TypeFirewallDone {
			h.reply(node.ID, m)
			continue
		}
		switch m.Type {
		case nodeproto.TypeFacts:
			var f nodeproto.Facts
			if m.Decode(&f) == nil {
				_ = h.Store.NodeSeen(context.WithoutCancel(cctx), node.ID, hello.Version, f.Clip())
			}
		case nodeproto.TypeSetupLog:
			var v nodeproto.SetupLog
			if m.Decode(&v) == nil && h.Events != nil {
				h.Events.SetupLog(node.ID, v)
			}
		case nodeproto.TypeSetupStep:
			var v nodeproto.SetupStep
			if m.Decode(&v) == nil && h.Events != nil {
				h.Events.SetupStep(node.ID, v)
			}
		case nodeproto.TypeSetupDone:
			var v nodeproto.SetupDone
			if m.Decode(&v) == nil && h.Events != nil {
				h.Events.SetupDone(node.ID, v)
			}
		case nodeproto.TypeShellOutput:
			var v nodeproto.ShellData
			if m.Decode(&v) == nil && h.Events != nil {
				h.Events.ShellOutput(node.ID, v)
			}
		case nodeproto.TypeShellExit:
			var v nodeproto.ShellExit
			if m.Decode(&v) == nil && h.Events != nil {
				h.Events.ShellExit(node.ID, v)
			}
		case nodeproto.TypeAppExecLog:
			var v nodeproto.AppExecLog
			if m.Decode(&v) == nil {
				h.mu.Lock()
				sink, ok := h.sinks[v.ID]
				h.mu.Unlock()
				if ok && sink.nodeID == node.ID {
					_, _ = io.WriteString(sink.out, v.Text)
				}
			}
		case nodeproto.TypeLogLines:
			var v nodeproto.LogLines
			if m.Decode(&v) == nil && h.Events != nil {
				h.Events.LogLines(node.ID, v)
			}
		case nodeproto.TypeError:
			var e nodeproto.Error
			_ = m.Decode(&e)
			h.Log.Warn("node agent reported an error", "node", node.ID, "err", e.Message)
			if strings.HasPrefix(e.Message, "update ") {
				h.mu.Lock()
				was := c.updating
				c.updating = false
				if strings.HasPrefix(e.Message, "update deferred") {
					// Nothing was installed, so this is no rollback: the
					// update is offered again when the setup or
					// deployment ends, not an hour later.
					delete(h.offers, node.ID)
				}
				h.mu.Unlock()
				if was && h.Events != nil {
					h.Events.UpdateFailed(node.ID)
				}
			}
		}
	}
}

// Outcomes of authenticate.
const (
	authOK      = iota
	authRevoked // unknown node, no key or a bad signature: the agent stops
	authRetry   // the node could not be loaded: the agent tries again later
)

// authenticate checks a hello's signature against the node's stored key.
// Only a missing node, a missing key or a bad signature revoke the agent;
// any other error asks it to retry, so a database problem cannot stop
// agents for good.
func (h *Hub) authenticate(ctx context.Context, hello nodeproto.Hello, nonce string) (store.Node, int) {
	if hello.NodeID <= 0 {
		return store.Node{}, authRevoked
	}
	node, err := h.Store.GetNode(ctx, hello.NodeID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return store.Node{}, authRevoked
	case err != nil:
		h.Log.Warn("load a connecting node", "node", hello.NodeID, "err", err)
		return store.Node{}, authRetry
	}
	pub, err := nodeproto.ParsePublicKey(node.PublicKey)
	if err != nil || !nodeproto.Verify(pub, nodeproto.AuthMessage(hello.NodeID, nonce), hello.Signature) {
		return store.Node{}, authRevoked
	}
	return node, authOK
}

func (h *Hub) register(c *conn) {
	h.mu.Lock()
	if h.conns == nil {
		h.conns = map[int64]*conn{}
	}
	old := h.conns[c.nodeID]
	h.conns[c.nodeID] = c
	h.mu.Unlock()
	if old != nil {
		old.cancel() // a reconnect replaces the stale connection
	}
}

func (h *Hub) unregister(c *conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[c.nodeID] != c {
		return // a newer connection replaced this one
	}
	delete(h.conns, c.nodeID)
	// Requests waiting on this node get no answer any more.
	for id, p := range h.pending {
		if p.nodeID == c.nodeID {
			select {
			case p.ch <- nodeproto.Msg{Type: typeDisconnected, ID: id}:
			default:
			}
		}
	}
}

// UpdateResult is what an attempt to update a node's agent did.
type UpdateResult int

// Outcomes of offering an update (offerUpdate, UpdateNow).
const (
	UpdateFailed      UpdateResult = iota // nothing sent; the error says why
	UpdateSent                            // sent: the agent installs it and restarts
	UpdateInFlight                        // an update was already sent on this connection
	UpdateCurrent                         // the agent already runs this version
	UpdateOffline                         // not connected: offered when it reconnects
	UpdateBusy                            // a setup or deployment runs (Busy): offered when it ends
	UpdateExecRunning                     // an app exec (a deployment step or a check) runs: not sent now
	UpdateBuilding                        // the binary is being built: offered when the build ends
	UpdateHeldBack                        // offered within reofferAfter already (a rolled-back agent)
)

// offerUpdate sends an out-of-date agent the current binary, or starts a
// build when there is none yet (OfferUpdates runs again once it is done).
// It never restarts an agent while its node is busy or runs an app exec,
// and offers one version once per reofferAfter per node unless the
// record in h.offers was cleared (UpdateNow).
func (h *Hub) offerUpdate(ctx context.Context, c *conn) (UpdateResult, error) {
	b := h.Builder
	if b == nil {
		return UpdateFailed, ErrNoBuilder
	}
	version := b.Version()
	if c.version == version {
		return UpdateCurrent, nil
	}
	if !nodeproto.ValidArch(c.arch) {
		return UpdateFailed, errors.New("the agent reported an unsupported architecture: " + c.arch)
	}
	if h.Busy != nil && h.Busy(c.nodeID) {
		return UpdateBusy, nil
	}
	if h.execRunning(c.nodeID) {
		return UpdateExecRunning, nil
	}
	_, sum, ok := b.Binary(c.arch)
	if !ok {
		if err := b.Ensure(context.WithoutCancel(ctx)); err != nil {
			h.Log.Warn("cannot update a node agent", "node", c.nodeID, "err", err)
			return UpdateFailed, err
		}
		return UpdateBuilding, nil
	}
	h.mu.Lock()
	if h.offers == nil {
		h.offers = map[int64]offer{}
	}
	if c.updating {
		h.mu.Unlock()
		return UpdateInFlight, nil
	}
	last, hadLast := h.offers[c.nodeID]
	if last.version == version && time.Since(last.at) < reofferAfter {
		warn := c.offered == ""
		if warn {
			c.offered = "skipped"
		}
		h.mu.Unlock()
		if warn {
			h.Log.Warn("a node agent came back on its old version after an update; not offering it again for an hour (rolled back?)",
				"node", c.nodeID, "version", short(c.version), "update", short(version))
		}
		return UpdateHeldBack, nil
	}
	// Recorded before the write, so an agent that refuses at once finds
	// updating set and a concurrent offer finds the record.
	h.offers[c.nodeID] = offer{version: version, at: time.Now()}
	c.offered, c.updating = version, true
	h.mu.Unlock()
	m, _ := nodeproto.NewMsg(nodeproto.TypeUpdate, nodeproto.Update{Version: version, SHA256: sum})
	if err := c.write(ctx, m); err != nil {
		h.mu.Lock()
		c.updating = false
		if hadLast {
			h.offers[c.nodeID] = last
		} else {
			delete(h.offers, c.nodeID)
		}
		h.mu.Unlock()
		return UpdateFailed, err
	}
	h.Log.Info("offered a node agent update", "node", c.nodeID, "from", short(c.version), "to", short(version))
	return UpdateSent, nil
}

// UpdateNow updates a node's agent to the current version at once (an
// administrator asked, issue #131). It skips only the reofferAfter guard:
// it forgets the node's last offer, so whichever offer comes next (now,
// when the build it starts ends, when a setup or deployment ends, or when
// an offline agent reconnects) is sent. A busy node is never interrupted.
// An update already in flight or an agent that is up to date is left
// alone. ctx bounds a build it starts (the server's context).
func (h *Hub) UpdateNow(ctx context.Context, nodeID int64) (UpdateResult, error) {
	b := h.Builder
	if b == nil {
		return UpdateFailed, ErrNoBuilder
	}
	version := b.Version()
	h.mu.Lock()
	c := h.conns[nodeID]
	switch {
	case c == nil:
		delete(h.offers, nodeID)
	case c.updating:
		h.mu.Unlock()
		return UpdateInFlight, nil
	case c.version == version:
		h.mu.Unlock()
		return UpdateCurrent, nil
	default:
		delete(h.offers, nodeID)
		c.offered = ""
	}
	h.mu.Unlock()
	if c == nil {
		// Build now, so the binary is ready when the agent reconnects.
		if err := b.Ensure(ctx); err != nil {
			return UpdateFailed, err
		}
		return UpdateOffline, nil
	}
	return h.offerUpdate(ctx, c)
}

// OfferUpdates offers the current binary to every out-of-date agent (after
// a build finished).
func (h *Hub) OfferUpdates(ctx context.Context) {
	h.mu.Lock()
	list := make([]*conn, 0, len(h.conns))
	for _, c := range h.conns {
		list = append(list, c)
	}
	h.mu.Unlock()
	for _, c := range list {
		h.offerUpdate(ctx, c)
	}
}

func short(v string) string { return v[:min(12, len(v))] }
