package web

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/engine"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Server setup of nodes (issue #126 phase 2). A node is set up after it is
// approved and whenever its settings are saved (store: setup_wanted); the
// setup starts once its agent is connected (nodeEvents.Connected). The
// agent's progress streams on Server.nodeBroker (keyed by node ID, step ID
// 1) and is saved on the node every two seconds and at the end.

// nodeSetupSaveEvery is how often a running setup's log is saved.
const nodeSetupSaveEvery = 2 * time.Second

// nodeStepState is one step's state, as stored in nodes.setup_steps.
type nodeStepState struct {
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
}

// nodeSetupRun is a setup in progress.
type nodeSetupRun struct {
	id    string
	steps map[string]nodeStepState
	log   strings.Builder
	saved time.Time
}

// nodeSetups tracks the running setups by node.
type nodeSetups struct {
	mu   sync.Mutex
	runs map[int64]*nodeSetupRun
}

func (n *nodeSetups) get(nodeID int64, reqID string) *nodeSetupRun {
	run := n.runs[nodeID]
	if run == nil || run.id != reqID {
		return nil
	}
	return run
}

func (r *nodeSetupRun) stepsJSON() string {
	b, _ := json.Marshal(r.steps)
	return string(b)
}

// setupConfigOf is the configuration the agent applies for a node.
func setupConfigOf(n store.Node) nodeproto.SetupConfig {
	ports, _ := nodeproto.ParsePorts(n.ExtraPorts) // validated when saved
	return nodeproto.SetupConfig{Docker: n.Docker, Firewall: n.Firewall, ExtraPorts: ports, AutoUpgrades: n.AutoUpgrades}
}

// startNodeSetup starts a wanted setup if the node's agent is connected
// and none is running. Safe to call at any time.
func (s *Server) startNodeSetup(id int64) {
	if !s.nodeHub.Connected(id) {
		return
	}
	ctx := context.WithoutCancel(s.chatCtx)
	n, ok, err := s.store.ClaimNodeSetup(ctx, id)
	if err != nil {
		s.log.Warn("start node setup", "node", id, "err", err)
		return
	}
	if !ok {
		return
	}
	run := &nodeSetupRun{id: randomToken(12), steps: map[string]nodeStepState{}, saved: time.Now()}
	for _, st := range nodeproto.SetupSteps {
		run.steps[st] = nodeStepState{State: "pending"}
	}
	s.setups.mu.Lock()
	if s.setups.runs == nil {
		s.setups.runs = map[int64]*nodeSetupRun{}
	}
	s.setups.runs[id] = run
	s.setups.mu.Unlock()
	s.nodeBroker.StartLive(id, 1)
	s.nodeBroker.Publish(id, engine.Event{Type: engine.EventStatus})
	_ = s.store.AddEvent(ctx, 0, "info", "node.setup", "Setup of node "+n.Name+" started")
	msg, _ := nodeproto.NewMsg(nodeproto.TypeSetup, nodeproto.SetupRequest{ID: run.id, Config: s.nodeSetupConfig(ctx, n)})
	if err := s.nodeHub.Send(ctx, id, msg); err != nil {
		s.endNodeSetup(id, run.id, false, "could not reach the agent: "+err.Error(), true)
	}
}

// endNodeSetup finishes a running setup and starts the next one if the
// settings changed meanwhile. retry marks it wanted again.
func (s *Server) endNodeSetup(id int64, reqID string, ok bool, errMsg string, retry bool) {
	s.setups.mu.Lock()
	run := s.setups.get(id, reqID)
	if run == nil {
		s.setups.mu.Unlock()
		return
	}
	delete(s.setups.runs, id)
	steps, log := run.stepsJSON(), run.log.String()
	s.setups.mu.Unlock()
	status := store.NodeSetupSucceeded
	if !ok {
		status = store.NodeSetupFailed
	}
	ctx := context.WithoutCancel(s.chatCtx)
	if err := s.store.FinishNodeSetup(ctx, id, status, steps, log, errMsg, retry); err != nil {
		s.log.Warn("finish node setup", "node", id, "err", err)
	}
	level, text := "info", "Setup of node "+strconv.FormatInt(id, 10)+" succeeded"
	if !ok {
		level, text = "warn", "Setup of node "+strconv.FormatInt(id, 10)+" failed: "+errMsg
	}
	_ = s.store.AddEvent(ctx, 0, level, "node.setup", text)
	s.nodeBroker.EndLive(id)
	s.nodeBroker.Publish(id, engine.Event{Type: engine.EventStatus})
	s.nodeBroker.Publish(id, engine.Event{Type: engine.EventDone})
	if !retry {
		go func() {
			s.startNodeSetup(id)
			// Updates wait for setups (Hub.Busy); offer any that waited.
			s.nodeHub.OfferUpdates(context.WithoutCancel(s.chatCtx))
		}()
	}
}

// nodeSetupRunning reports whether a node's setup is running (the hub
// holds agent updates back meanwhile).
func (s *Server) nodeSetupRunning(id int64) bool {
	s.setups.mu.Lock()
	defer s.setups.mu.Unlock()
	return s.setups.runs[id] != nil
}

// nodeEvents receives the hub's connection events.
type nodeEvents struct{ s *Server }

// Connected sends the agent its monitored logs and the watch state, and
// starts a wanted setup unless the agent is about to restart for an update
// (it is set up after it reconnects, or when it refuses the update). A run
// still open from an earlier connection is ended first and marked wanted
// again: the agent finishes or queues it on its side and the new request
// supersedes it.
func (e nodeEvents) Connected(id int64) {
	go func() {
		e.s.sendLogsConfig(id)
		e.s.syncLogsWatch(id)
		if e.s.nodeHub.Updating(id) {
			return
		}
		e.s.resumeNodeSetup(id)
		e.s.tunnelOnConnect(id)
	}()
}

// UpdateFailed: the agent stays on this connection, so it is set up now.
func (e nodeEvents) UpdateFailed(id int64) { go e.s.resumeNodeSetup(id) }

// resumeNodeSetup ends a run left open by an earlier connection (marked
// wanted again) and starts any wanted setup.
func (s *Server) resumeNodeSetup(id int64) {
	s.setups.mu.Lock()
	run := s.setups.runs[id]
	s.setups.mu.Unlock()
	if run != nil {
		s.endNodeSetup(id, run.id, false, "the agent reconnected during the setup; it runs again", true)
	}
	s.startNodeSetup(id)
}

func (e nodeEvents) Disconnected(id int64) {
	// The agent kills its shells with the connection.
	e.s.closeNodeShells(id, "the agent disconnected")
	if e.s.nodeHub.Connected(id) {
		return // a newer connection replaced this one
	}
	e.s.setups.mu.Lock()
	run := e.s.setups.runs[id]
	e.s.setups.mu.Unlock()
	if run != nil {
		e.s.endNodeSetup(id, run.id, false, "the agent disconnected during the setup; it runs again when the agent reconnects", true)
	}
}

func (e nodeEvents) SetupLog(id int64, m nodeproto.SetupLog) {
	e.s.setups.mu.Lock()
	run := e.s.setups.get(id, m.ID)
	if run == nil {
		e.s.setups.mu.Unlock()
		return
	}
	if run.log.Len() >= 4*store.MaxNodeSetupLog {
		e.s.setups.mu.Unlock()
		return // the stored log keeps only the tail anyway
	}
	run.log.WriteString(m.Text)
	save := time.Since(run.saved) > nodeSetupSaveEvery
	var steps, log string
	if save {
		run.saved = time.Now()
		steps, log = run.stepsJSON(), run.log.String()
	}
	e.s.setups.mu.Unlock()
	e.s.nodeBroker.AppendLive(id, 1, m.Text)
	if save {
		_ = e.s.store.SetNodeSetupProgress(context.WithoutCancel(e.s.chatCtx), id, steps, log)
	}
}

func (e nodeEvents) SetupStep(id int64, m nodeproto.SetupStep) {
	if !slices.Contains(nodeproto.SetupSteps, m.Step) || !nodeproto.ValidState(m.State) {
		return
	}
	e.s.setups.mu.Lock()
	run := e.s.setups.get(id, m.ID)
	if run == nil {
		e.s.setups.mu.Unlock()
		return
	}
	run.steps[m.Step] = nodeStepState{State: m.State, Detail: truncateRunes(m.Detail, 500)}
	steps, log := run.stepsJSON(), run.log.String()
	e.s.setups.mu.Unlock()
	_ = e.s.store.SetNodeSetupProgress(context.WithoutCancel(e.s.chatCtx), id, steps, log)
	e.s.nodeBroker.Publish(id, engine.Event{Type: engine.EventStatus})
}

func (e nodeEvents) SetupDone(id int64, m nodeproto.SetupDone) {
	e.s.endNodeSetup(id, m.ID, m.OK, truncateRunes(m.Error, 2000), false)
}

func (e nodeEvents) ShellOutput(id int64, m nodeproto.ShellData) { e.s.shellOutput(id, m) }
func (e nodeEvents) ShellExit(id int64, m nodeproto.ShellExit)   { e.s.shellExit(id, m) }

func (e nodeEvents) LogLines(id int64, m nodeproto.LogLines) { e.s.logLines(id, m) }
