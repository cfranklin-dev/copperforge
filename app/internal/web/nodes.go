package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/nodeproto"
	"copperforge/internal/nodes"
	"copperforge/internal/store"
)

// Nodes (issue #126): remote servers running the coppersmith agent. The
// pages are administrator-only (default deny); the agent's own routes are
// in node_agent.go.

// nodeTabs are the tabs of a node's page, in order.
var nodeTabs = []struct{ Key, Label string }{
	{"info", "Info"}, {"settings", "Settings"}, {"tunnels", "Tunnels"}, {"shell", "Shell"}, {"logs", "Logs"},
}

var nodeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)

// nodeRow is a node in the list.
type nodeRow struct {
	store.Node
	Connected bool
	Outdated  bool
}

type nodesData struct {
	Nodes []nodeRow
	Build nodes.BuildStatus
}

// nodeView is a node's page.
type nodeView struct {
	Node        store.Node
	Tab         string
	Tabs        []struct{ Key, Label string }
	Connected   bool
	Outdated    bool
	Updating    bool // an update was sent on the current connection (issue #131)
	Facts       nodeproto.Facts
	HasFacts    bool
	Fingerprint string
	Install     string // the install command, shown once right after a join token is made
	Insecure    bool   // the install command uses plain http
	JoinValid   bool
	Build       nodes.BuildStatus
	URLProblem  string // the node URL cannot be put in an install command

	// Settings tab (phase 2).
	Form  formData
	Setup nodeSetupView
	Plan  []string // what approval sets up, for the Approve card

	Shell shellTabView // Shell tab (phase 3)

	Apps    []store.NodeApp // projects deploying here (phase 5)
	Logs    logsTabView     // Logs tab (phase 4)
	LogsRec *logsRecView    // Recommend with Claude, on the Settings tab

	Tunnel tunnelTabView // Tunnels tab (issue #142); the Info tab uses its routes
}

// setupPlan describes, in words, what a setup with the node's settings
// does on the server.
func setupPlan(n store.Node) []string {
	plan := []string{"Create the unprivileged coppersmith user (no password) with ~/apps"}
	if n.Docker {
		plan = append(plan, "Install Docker from Docker's repository and run it rootless for coppersmith; turn the root Docker daemon off unless it still runs containers")
	}
	if n.Firewall {
		ports := "SSH, 80 and 443"
		if n.ExtraPorts != "" {
			ports = "SSH, 80, 443 and " + n.ExtraPorts
		}
		plan = append(plan, "Turn the ufw firewall on, allowing only "+ports)
	}
	if n.AutoUpgrades {
		plan = append(plan, "Install daily unattended security upgrades (never rebooting by itself)")
	}
	return plan
}

// nodeSetupView is the setup card: the steps' states and the log.
type nodeSetupView struct {
	Running bool
	Wanted  bool // settings not applied yet (waiting for the agent)
	Status  string
	Error   string
	Steps   []nodeStepView
	Log     string
	Started *time.Time
	Ended   *time.Time
}

// nodeStepView is one step of the checklist.
type nodeStepView struct {
	Key, Label, State, Detail string
	Badge                     string // the status badge's s-* class
}

var nodeStepBadges = map[string]string{
	"pending": "pending", nodeproto.StateRunning: "running", nodeproto.StateOK: "succeeded",
	nodeproto.StateSkipped: "skipped", nodeproto.StateFailed: "failed",
}

var nodeStepLabels = map[string]string{
	nodeproto.StepUser:     "coppersmith user",
	nodeproto.StepDocker:   "Rootless Docker",
	nodeproto.StepFirewall: "Firewall (ufw)",
	nodeproto.StepUpgrades: "Unattended upgrades",
}

func (s *Server) nodeSetupViewOf(n store.Node) nodeSetupView {
	v := nodeSetupView{Wanted: n.SetupWanted, Status: n.SetupStatus, Error: n.SetupError, Log: n.SetupLog, Started: n.SetupStartedAt, Ended: n.SetupFinishedAt}
	steps := map[string]nodeStepState{}
	_ = json.Unmarshal([]byte(n.SetupSteps), &steps)
	s.setups.mu.Lock()
	if run := s.setups.runs[n.ID]; run != nil {
		v.Running = true
		steps = map[string]nodeStepState{}
		for k, st := range run.steps {
			steps[k] = st
		}
	}
	s.setups.mu.Unlock()
	if v.Running {
		if text, ok := s.nodeBroker.LiveText(n.ID, 1); ok {
			v.Log = text
		}
	}
	for _, k := range nodeproto.SetupSteps {
		st := steps[k]
		if st.State == "" {
			st.State = "pending"
		}
		badge := nodeStepBadges[st.State]
		if badge == "" {
			badge = "pending"
		}
		v.Steps = append(v.Steps, nodeStepView{Key: k, Label: nodeStepLabels[k], State: st.State, Detail: st.Detail, Badge: badge})
	}
	return v
}

// nodeSettingsForm fills the settings form from a node.
func nodeSettingsForm(n store.Node) formData {
	v := url.Values{"name": {n.Name}, "role": {n.Role}, "extra_ports": {n.ExtraPorts}, "log_sources": {n.LogSources}}
	for k, on := range map[string]bool{"docker": n.Docker, "firewall": n.Firewall, "auto_upgrades": n.AutoUpgrades} {
		if on {
			v.Set(k, "on")
		}
	}
	return formData{Values: v, Errors: formErrors{}}
}

func (s *Server) nodeRows(r *http.Request) ([]nodeRow, error) {
	list, err := s.store.ListNodes(r.Context())
	if err != nil {
		return nil, err
	}
	version := s.nodeBuilder.Version()
	out := make([]nodeRow, len(list))
	for i, n := range list {
		out[i] = nodeRow{Node: n, Connected: s.nodeHub.Connected(n.ID), Outdated: n.AgentVersion != "" && n.AgentVersion != version}
	}
	return out, nil
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	rows, err := s.nodeRows(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "nodes", "nodes", "Nodes", nodesData{Nodes: rows, Build: s.nodeBuilder.Status()})
}

type nodeFormExtra struct {
	Build      nodes.BuildStatus
	RunnerOK   bool
	URL        string
	URLProblem string
	Insecure   bool // the node URL is plain http
}

func (s *Server) nodeForm(r *http.Request, v url.Values) formData {
	x := nodeFormExtra{Build: s.nodeBuilder.Status(), RunnerOK: s.runner != nil, URL: s.nodeURL(r)}
	x.Insecure = strings.HasPrefix(x.URL, "http://")
	if !validNodeURL(x.URL) {
		x.URLProblem = "Nodes would reach Copperforge at " + x.URL + ", which cannot be used in an install command. Set the node connection URL under Settings."
	}
	return formData{Values: v, Errors: formErrors{}, Extra: x}
}

func (s *Server) handleNodeNew(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, http.StatusOK, "node_form", "nodes", "Add node",
		s.nodeForm(r, url.Values{"role": {store.NodeDev}, "docker": {"on"}, "firewall": {"on"}, "auto_upgrades": {"on"}}))
}

// handleNodeCreate adds an invited node and shows its install command. The
// first node added to a Copperforge version starts the agent build.
func (s *Server) handleNodeCreate(w http.ResponseWriter, r *http.Request) {
	f := newForm(r)
	name := f.text("name", "Name", true, 63)
	if name != "" && !nodeNameRe.MatchString(name) {
		f.Errors["name"] = "Use letters, digits, dots, dashes and underscores, starting with a letter or digit."
	}
	role := f.Get("role")
	if role != store.NodeDev && role != store.NodeProd {
		f.Errors["role"] = "Choose dev or prod."
	}
	ns := store.NodeSettings{Name: name, Role: role, Docker: f.checked("docker"), Firewall: f.checked("firewall"), AutoUpgrades: f.checked("auto_upgrades")}
	base := s.nodeURL(r)
	if !validNodeURL(base) {
		f.Errors["url"] = "Set a valid node connection URL under Settings first."
	}
	if len(f.Errors) == 0 {
		if err := s.nodeBuilder.Ensure(s.chatCtx); err != nil {
			f.Errors["build"] = err.Error()
		}
	}
	if len(f.Errors) > 0 {
		ff := s.nodeForm(r, f.Values)
		ff.Errors = f.Errors
		s.page(w, r, http.StatusUnprocessableEntity, "node_form", "nodes", "Add node", ff)
		return
	}
	tok := randomToken(32)
	n, err := s.store.CreateNode(r.Context(), ns, tok)
	if errors.Is(err, store.ErrConflict) {
		ff := s.nodeForm(r, f.Values)
		ff.Errors = formErrors{"name": "A node with that name already exists."}
		s.page(w, r, http.StatusUnprocessableEntity, "node_form", "nodes", "Add node", ff)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.created", "Node "+n.Name+" added ("+n.Role+")")
	s.showInstall(w, r, n, installCommand(base, tok))
}

// showInstall renders the node page with its install command. The token is
// stored hashed, so this response is the only place it appears.
func (s *Server) showInstall(w http.ResponseWriter, r *http.Request, n store.Node, cmd string) {
	v := s.nodeViewOf(r, n, "info")
	v.Install = cmd
	v.Insecure = strings.Contains(cmd, "'http://")
	w.Header().Set("HX-Push-Url", "/nodes/"+strconv.FormatInt(n.ID, 10))
	w.Header().Set("Cache-Control", "no-store")
	s.page(w, r, http.StatusOK, "node", "nodes", n.Name, v)
}

func (s *Server) nodeViewOf(r *http.Request, n store.Node, tab string) nodeView {
	v := nodeView{
		Node: n, Tab: tab, Tabs: nodeTabs, Connected: s.nodeHub.Connected(n.ID), Build: s.nodeBuilder.Status(),
		JoinValid: n.JoinValid(time.Now()),
	}
	v.Outdated = n.AgentVersion != "" && n.AgentVersion != v.Build.Version
	v.Updating = s.nodeHub.Updating(n.ID)
	if pub, err := nodeproto.ParsePublicKey(n.PublicKey); err == nil {
		v.Fingerprint = nodeproto.Fingerprint(pub)
	}
	if n.Facts != "" && n.Facts != "{}" && json.Unmarshal([]byte(n.Facts), &v.Facts) == nil {
		v.HasFacts = true
	}
	if base := s.nodeURL(r); !validNodeURL(base) {
		v.URLProblem = base
	}
	v.Apps, _ = s.store.NodeApps(r.Context(), n.ID)
	v.Form = nodeSettingsForm(n)
	v.Setup = s.nodeSetupViewOf(n)
	v.Plan = setupPlan(n)
	return v
}

func (s *Server) loadNode(w http.ResponseWriter, r *http.Request) (store.Node, bool) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return store.Node{}, false
	}
	n, err := s.store.GetNode(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return n, false
	}
	return n, true
}

// handleNode renders a node's tab: /nodes/{id} (Info) or /nodes/{id}/{tab}.
func (s *Server) handleNode(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	tab := r.PathValue("tab")
	if tab == "" {
		tab = "info"
	}
	known := false
	for _, t := range nodeTabs {
		known = known || t.Key == tab
	}
	if !known {
		s.notFound(w, r)
		return
	}
	v := s.nodeViewOf(r, n, tab)
	switch tab {
	case "shell":
		var err error
		if v.Shell, err = s.shellTab(r, n); err != nil {
			s.serverError(w, r, err)
			return
		}
	case "logs":
		v.Logs = s.logsTab(r.Context(), n)
	case "settings":
		s.applyLogsRec(&v)
	case "info":
		v.Tunnel = s.tunnelTab(r, n, v.Apps, false)
	case "tunnels":
		v.Tunnel = s.tunnelTab(r, n, v.Apps, true)
		if rid, err := strconv.ParseInt(r.URL.Query().Get("edit"), 10, 64); err == nil && v.Tunnel.On() {
			if rt, err := s.store.GetRoute(r.Context(), rid); err == nil && rt.NodeID == n.ID {
				c, _ := s.cfClient(r.Context())
				v.Tunnel.Form = s.routeForm(r.Context(), c, v.Apps, routeFormValues(rt))
				v.Tunnel.Form.Edit, v.Tunnel.FormOpen = rt.ID, true
			}
		}
	}
	s.page(w, r, http.StatusOK, "node", "nodes", n.Name, v)
}

// handleNodeStatus is the polled status card of a node's Info tab.
func (s *Server) handleNodeStatus(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	s.fragment(w, r, http.StatusOK, "node", "node-status", s.nodeViewOf(r, n, "info"))
}

// handleNodeApprove activates a pending node; its agent connects on its
// next retry. The form carries the fingerprint the administrator saw, so a
// server that enrolled after the page was rendered is not approved by it.
func (s *Server) handleNodeApprove(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	fp := ""
	if pub, err := nodeproto.ParsePublicKey(n.PublicKey); err == nil {
		fp = nodeproto.Fingerprint(pub)
	}
	key := n.PublicKey
	if fp == "" || r.PostFormValue("fingerprint") != fp {
		key = "" // not the key on the administrator's page
	}
	err := s.store.ApproveNode(r.Context(), n.ID, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.errorPage(w, r, http.StatusConflict, "Only a node waiting for approval can be approved.")
		return
	case errors.Is(err, store.ErrNodeKeyChanged):
		s.errorPage(w, r, http.StatusConflict, "The server's key changed since the page was shown. Reload the page and check the fingerprint again.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.approved", "Node "+n.Name+" approved (key "+fp+")")
	s.setFlash(w, r, "ok", "Node approved. Its agent connects within 15 seconds.")
	s.redirect(w, r, "/nodes/"+strconv.FormatInt(n.ID, 10))
}

// handleNodeJoin makes a new install command: a fresh join token. It also
// rejects a pending enrollment (the node forgets that server's key), so it
// is how an unexpected fingerprint is refused.
func (s *Server) handleNodeJoin(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	base := s.nodeURL(r)
	if !validNodeURL(base) {
		s.errorPage(w, r, http.StatusUnprocessableEntity, "Set a valid node connection URL under Settings first.")
		return
	}
	if err := s.nodeBuilder.Ensure(s.chatCtx); err != nil {
		s.errorPage(w, r, http.StatusServiceUnavailable, err.Error())
		return
	}
	tok := randomToken(32)
	if err := s.store.ResetNodeJoin(r.Context(), n.ID, tok); err != nil {
		if errors.Is(err, store.ErrNodeActive) {
			s.errorPage(w, r, http.StatusConflict, "This node is approved. Delete it and add it again to enroll another server.")
			return
		}
		s.storeError(w, r, err)
		return
	}
	msg := "New install command for node " + n.Name
	if n.Status == store.NodePending {
		msg = "Pending enrollment of node " + n.Name + " from " + n.EnrollIP + " rejected; new install command made"
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.join", msg)
	n, err := s.store.GetNode(r.Context(), n.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.showInstall(w, r, n, installCommand(base, tok))
}

// handleNodeDelete removes a node. A connected agent uninstalls itself; an
// offline one is refused when it next connects.
func (s *Server) handleNodeDelete(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	// Its tunnel goes too (issue #142): cloudflared off the node, the
	// tunnel and its DNS records out of Cloudflare, as far as possible.
	if _, err := s.store.GetTunnel(r.Context(), n.ID); err == nil {
		tctx, cancel := context.WithTimeout(r.Context(), time.Minute)
		if err := s.removeTunnel(tctx, n.ID, true); err != nil {
			s.log.Warn("remove tunnel of deleted node", "node", n.ID, "err", err)
		}
		cancel()
	}
	if err := s.store.DeleteNode(r.Context(), n.ID); err != nil {
		s.storeError(w, r, err)
		return
	}
	s.nodeHub.Uninstall(r.Context(), n.ID)
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.deleted", "Node "+n.Name+" deleted")
	s.setFlash(w, r, "ok", "Node "+n.Name+" deleted.")
	s.redirect(w, r, "/nodes")
}

// handleNodeURLSave saves the node connection URL (Settings page).
func (s *Server) handleNodeURLSave(w http.ResponseWriter, r *http.Request) {
	v := r.PostFormValue("node_url")
	for len(v) > 0 && v[len(v)-1] == '/' {
		v = v[:len(v)-1]
	}
	if v != "" && !validNodeURL(v) {
		s.setFlash(w, r, "error", "The node connection URL must be a plain http(s) URL, such as https://forge.example.com.")
		s.redirect(w, r, "/settings#nodes")
		return
	}
	if err := s.store.SetSetting(r.Context(), store.SettingNodeURL, v); err != nil {
		s.serverError(w, r, err)
		return
	}
	shown := v
	if shown == "" {
		shown = "derived from the browser's URL"
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "settings.nodes", "Node connection URL set: "+shown)
	s.setFlash(w, r, "ok", "Node connection URL saved.")
	s.redirect(w, r, "/settings#nodes")
}

// humanSize formats a byte count with binary units.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	v, i := float64(n), -1
	for v >= unit && i < 4 {
		v /= unit
		i++
	}
	return strconv.FormatFloat(v, 'f', 1, 64) + " " + string("KMGTP"[i]) + "iB"
}

// humanSeconds formats an uptime: days and hours, or minutes when short.
func humanSeconds(sec int64) string {
	d, h, m := sec/86400, sec%86400/3600, sec%3600/60
	switch {
	case d > 0:
		return strconv.FormatInt(d, 10) + " d " + strconv.FormatInt(h, 10) + " h"
	case h > 0:
		return strconv.FormatInt(h, 10) + " h " + strconv.FormatInt(m, 10) + " min"
	}
	return strconv.FormatInt(m, 10) + " min"
}

// handleNodeSettingsSave saves a node's settings; an approved node is set
// up again with them (now, if its agent is connected).
func (s *Server) handleNodeSettingsSave(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	f := newForm(r)
	ns := store.NodeSettings{Name: f.text("name", "Name", true, 63), Role: f.Get("role"),
		Docker: f.checked("docker"), Firewall: f.checked("firewall"), AutoUpgrades: f.checked("auto_upgrades")}
	if ns.Name != "" && !nodeNameRe.MatchString(ns.Name) {
		f.Errors["name"] = "Use letters, digits, dots, dashes and underscores, starting with a letter or digit."
	}
	if ns.Role != store.NodeDev && ns.Role != store.NodeProd {
		f.Errors["role"] = "Choose dev or prod."
	}
	ports, err := nodeproto.ParsePorts(f.text("extra_ports", "Extra ports", false, 400))
	if err != nil {
		f.Errors["extra_ports"] = "List ports (1–65535) separated by commas, TCP unless followed by /udp, at most " +
			strconv.Itoa(nodeproto.MaxExtraPorts) + ": " + err.Error()
	}
	ns.ExtraPorts = nodeproto.FormatPorts(ports)
	if len(f.Errors) == 0 {
		err = s.store.UpdateNodeSettings(r.Context(), n.ID, ns)
		if errors.Is(err, store.ErrConflict) {
			f.Errors["name"] = "A node with that name already exists."
		} else if err != nil {
			s.storeError(w, r, err)
			return
		}
	}
	if len(f.Errors) > 0 {
		v := s.nodeViewOf(r, n, "settings")
		v.Form = f
		s.page(w, r, http.StatusUnprocessableEntity, "node", "nodes", n.Name, v)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.settings", "Settings of node "+ns.Name+" saved")
	msg := "Settings saved."
	switch {
	case n.Status != store.NodeActive:
		msg += " The server is set up with them once the node is approved and connected."
	case s.nodeHub.Connected(n.ID):
		msg += " Applying them on the server now."
		s.startNodeSetup(n.ID) // before the redirect, so the page shows it running
	default:
		msg += " The agent is offline; they are applied when it reconnects."
	}
	s.setFlash(w, r, "ok", msg)
	s.redirect(w, r, "/nodes/"+strconv.FormatInt(n.ID, 10)+"/settings")
}

// handleNodeSetupRerun runs the setup again with the saved settings.
func (s *Server) handleNodeSetupRerun(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	if err := s.store.RequestNodeSetup(r.Context(), n.ID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			s.errorPage(w, r, http.StatusConflict, "Approve the node first.")
			return
		}
		s.serverError(w, r, err)
		return
	}
	if s.nodeHub.Connected(n.ID) {
		s.startNodeSetup(n.ID)
		s.setFlash(w, r, "ok", "Setup started.")
	} else {
		s.setFlash(w, r, "warn", "The agent is offline; the setup runs when it reconnects.")
	}
	s.redirect(w, r, "/nodes/"+strconv.FormatInt(n.ID, 10)+"/settings")
}

// handleNodeSetupPanel renders the setup card (refreshed on status events).
func (s *Server) handleNodeSetupPanel(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	s.fragment(w, r, http.StatusOK, "node", "node-setup-panel", s.nodeViewOf(r, n, "settings"))
}

// handleNodeSetupEvents streams a running setup's log.
func (s *Server) handleNodeSetupEvents(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	running := func() bool {
		s.setups.mu.Lock()
		defer s.setups.mu.Unlock()
		return s.setups.runs[n.ID] != nil
	}
	s.streamBroker(w, r, s.nodeBroker, n.ID, running(), func(context.Context) bool { return running() })
}

// nodeBusy reports whether a node's agent must not restart now (the hub's
// Busy): a setup runs, or a deployment to the node has not ended. A
// deployment's firewall, release and verify steps are separate requests,
// so the hub's own check for a running exec misses the gaps between them.
// A database error counts as busy.
func (s *Server) nodeBusy(id int64) bool {
	if s.nodeSetupRunning(id) {
		return true
	}
	busy, err := s.store.NodeDeploying(context.WithoutCancel(s.chatCtx), id)
	return err != nil || busy
}

// handleNodeUpdate updates a node's agent to the version this Copperforge
// serves, now (issue #131): the binary is built first when needed, and the
// hour the hub otherwise waits before offering a version again (after an
// agent came back on its old one) is skipped. A setup or deployment on the
// node is never interrupted; the update follows when it ends. It changes
// only the agent, not the server's packages.
func (s *Server) handleNodeUpdate(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	if n.Status != store.NodeActive {
		s.errorPage(w, r, http.StatusConflict, "Approve the node first.")
		return
	}
	back := "/nodes/" + strconv.FormatInt(n.ID, 10) + "/settings"
	version := s.nodeBuilder.Version()
	res, err := nodes.UpdateCurrent, error(nil)
	if n.AgentVersion != version {
		res, err = s.nodeHub.UpdateNow(s.chatCtx, n.ID)
	}
	if err == nil && res == nodes.UpdateCurrent {
		s.setFlash(w, r, "ok", "The agent already runs the version this Copperforge serves; there is nothing to update.")
		s.redirect(w, r, back)
		return
	}
	level, msg, outcome := "ok", "", ""
	switch {
	case err != nil:
		level, msg, outcome = "error", "The agent could not be updated: "+err.Error(), "failed: "+err.Error()
	case res == nodes.UpdateSent:
		msg, outcome = "Update sent. The agent installs it and restarts (open shells on the node close), then reconnects on the new version.", "sent"
	case res == nodes.UpdateInFlight:
		msg, outcome = "An update is already on its way; the agent restarts and reconnects on the new version shortly.", "already in flight"
	case res == nodes.UpdateBuilding:
		msg, outcome = "Copperforge is building the agent for this version first; it is sent to the node as soon as the build finishes.", "waits for the agent build"
	case res == nodes.UpdateOffline:
		level, msg, outcome = "warn", "The agent is offline. It is updated as soon as it reconnects.", "waits for the agent to reconnect"
	case res == nodes.UpdateBusy:
		what, why := "A deployment to this node is running", "waits for a deployment to end"
		if s.nodeSetupRunning(n.ID) {
			what, why = "A setup is running on this node", "waits for the setup to end"
		}
		level, msg, outcome = "warn", what+"; the agent is updated as soon as it ends, never in the middle of it.", why
	case res == nodes.UpdateExecRunning:
		level, msg, outcome = "warn", "The node is running a command for a deployment or a check. Press Update agent again once it has finished.", "not sent: a command is running on the node"
	default:
		level, msg, outcome = "warn", "The update was not sent. Try again in a moment.", "not sent"
	}
	evLevel := "info"
	if level == "error" {
		evLevel = "warn"
	}
	_ = s.store.AddEvent(r.Context(), 0, evLevel, "node.update", "Agent update of node "+n.Name+" to "+shortSHA(version)+" requested: "+outcome)
	s.setFlash(w, r, level, msg)
	s.redirect(w, r, back)
}

// handleNodeUpdateCard renders the Agent card of a node's Settings tab
// (polled while the agent is offline, being built or updating).
func (s *Server) handleNodeUpdateCard(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	s.fragment(w, r, http.StatusOK, "node", "node-update", s.nodeViewOf(r, n, "settings"))
}
