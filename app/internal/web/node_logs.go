package web

import (
	"context"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/analyze"
	"copperforge/internal/llm"
	"copperforge/internal/nodeproto"
	"copperforge/internal/store"
)

// Monitored logs of nodes (issue #126 phase 4). The node's sources live on
// the node row (Settings → Monitored logs); its agent tails them as
// coppersmith and keeps the last lines. The Logs tab shows a snapshot of
// those lines and then streams new ones (SSE); the agent sends new lines
// only while at least one Logs tab of the node is open.

// nodeLogs fans log lines out to the open Logs tabs.
type nodeLogs struct {
	mu   sync.Mutex
	subs map[int64]map[chan nodeproto.LogLines]struct{}
	// sendMu serialises watch messages, each sending the state current
	// when it is sent, so the last one the agent gets is always right.
	sendMu sync.Mutex
}

// subscribe registers a viewer; the first one turns streaming on.
func (s *Server) logsSubscribe(nodeID int64) (chan nodeproto.LogLines, func()) {
	ch := make(chan nodeproto.LogLines, 64)
	s.logs.mu.Lock()
	if s.logs.subs == nil {
		s.logs.subs = map[int64]map[chan nodeproto.LogLines]struct{}{}
	}
	if s.logs.subs[nodeID] == nil {
		s.logs.subs[nodeID] = map[chan nodeproto.LogLines]struct{}{}
	}
	first := len(s.logs.subs[nodeID]) == 0
	s.logs.subs[nodeID][ch] = struct{}{}
	s.logs.mu.Unlock()
	if first {
		s.syncLogsWatch(nodeID)
	}
	return ch, func() {
		s.logs.mu.Lock()
		delete(s.logs.subs[nodeID], ch)
		last := len(s.logs.subs[nodeID]) == 0
		s.logs.mu.Unlock()
		if last {
			s.syncLogsWatch(nodeID)
		}
	}
}

// syncLogsWatch tells the agent whether anyone watches its logs now.
func (s *Server) syncLogsWatch(nodeID int64) {
	s.logs.sendMu.Lock()
	defer s.logs.sendMu.Unlock()
	s.sendLogsWatch(nodeID, s.logsWatched(nodeID))
}

func (s *Server) logsWatched(nodeID int64) bool {
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	return len(s.logs.subs[nodeID]) > 0
}

func (s *Server) sendLogsWatch(nodeID int64, on bool) {
	if m, err := nodeproto.NewMsg(nodeproto.TypeLogsWatch, nodeproto.LogsWatch{On: on}); err == nil {
		_ = s.nodeHub.Send(context.WithoutCancel(s.chatCtx), nodeID, m)
	}
}

// sendLogsConfig tells a connected agent which logs to tail.
func (s *Server) sendLogsConfig(nodeID int64) {
	ctx := context.WithoutCancel(s.chatCtx)
	n, err := s.store.GetNode(ctx, nodeID)
	if err != nil {
		return
	}
	srcs, _ := nodeproto.ParseLogSources(n.LogSources) // validated when saved
	if m, err := nodeproto.NewMsg(nodeproto.TypeLogsConfig, nodeproto.LogsConfig{Sources: srcs}); err == nil {
		_ = s.nodeHub.Send(ctx, nodeID, m)
	}
}

// logLines hands new lines to the node's viewers (never blocking).
func (s *Server) logLines(nodeID int64, l nodeproto.LogLines) {
	s.logs.mu.Lock()
	defer s.logs.mu.Unlock()
	for ch := range s.logs.subs[nodeID] {
		select {
		case ch <- l:
		default: // a slow viewer misses lines rather than stalling the agent
		}
	}
}

// logSourceView is one monitored log on the Logs tab.
type logSourceView struct {
	Index  int
	Source string
	Lines  string
	Status string
}

// logsTabView is the Logs tab.
type logsTabView struct {
	Sources   []logSourceView
	Connected bool
	Error     string
}

func (s *Server) logsTab(ctx context.Context, n store.Node) logsTabView {
	v := logsTabView{Connected: s.nodeHub.Connected(n.ID)}
	srcs, _ := nodeproto.ParseLogSources(n.LogSources)
	var snap nodeproto.LogsSnapshot
	if v.Connected && len(srcs) > 0 {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		m, err := s.nodeHub.Request(rctx, n.ID, nodeproto.TypeLogsSnapshot, nil)
		cancel()
		if err == nil {
			err = m.Decode(&snap)
		}
		if err != nil {
			v.Error = "Could not read the buffered lines from the agent: " + err.Error()
		}
	}
	for i, src := range srcs {
		key := src.String()
		sv := logSourceView{Index: i, Source: key, Status: snap.Status[key]}
		if lines := snap.Lines[key]; len(lines) > 0 {
			sv.Lines = strings.Join(lines, "\n") + "\n"
		} else if v.Connected && v.Error == "" && sv.Status == "" {
			if _, ok := snap.Lines[key]; !ok {
				sv.Status = "starting"
			}
		}
		v.Sources = append(v.Sources, sv)
	}
	return v
}

// handleNodeLogEvents streams new lines of a node's logs. Each source is
// the SSE event "log-<index>" in the order of the node's sources; lines
// are HTML-escaped (htmx swaps them in as HTML).
func (s *Server) handleNodeLogEvents(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	srcs, _ := nodeproto.ParseLogSources(n.LogSources)
	index := map[string]int{}
	for i, src := range srcs {
		index[src.String()] = i
	}
	// Without a read deadline the server notices a closed tab at once (the
	// ReadTimeout would stop its background read), so the agent stops
	// streaming when the last viewer leaves rather than at the next ping.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush() // the browser sees the stream open now, not at the first line or ping
	sw := &sseWriter{w: w, rc: rc}
	ch, unsubscribe := s.logsSubscribe(n.ID)
	defer unsubscribe()
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			_ = sw.rc.Flush()
		case l := <-ch:
			i, ok := index[l.Source]
			if !ok {
				continue
			}
			var b strings.Builder
			for _, line := range l.Lines {
				b.WriteString(html.EscapeString(line))
				b.WriteByte('\n')
			}
			if sw.event("log-"+strconv.Itoa(i), strings.TrimSuffix(b.String(), "\n")+"\n") != nil {
				return
			}
			_ = sw.rc.Flush()
		}
	}
}

// handleNodeLogSourcesSave saves the monitored logs and sends them to the
// agent.
func (s *Server) handleNodeLogSourcesSave(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	text := r.PostFormValue("log_sources")
	if extra := r.PostForm["add"]; len(extra) > 0 { // Recommend with Claude: the ticked suggestions
		text = n.LogSources + "\n" + strings.Join(extra, "\n")
	}
	srcs, err := nodeproto.ParseLogSources(text)
	if err != nil {
		v := s.nodeViewOf(r, n, "settings")
		v.Form.Values.Set("log_sources", text)
		v.Form.Errors["log_sources"] = err.Error()
		s.page(w, r, http.StatusUnprocessableEntity, "node", "nodes", n.Name, v)
		return
	}
	if err := s.store.SetNodeLogSources(r.Context(), n.ID, nodeproto.FormatLogSources(srcs)); err != nil {
		s.storeError(w, r, err)
		return
	}
	_ = s.store.AddEvent(r.Context(), 0, "info", "node.logs", "Monitored logs of node "+n.Name+" set ("+strconv.Itoa(len(srcs))+")")
	s.sendLogsConfig(n.ID)
	s.setFlash(w, r, "ok", "Monitored logs saved.")
	s.redirect(w, r, "/nodes/"+strconv.FormatInt(n.ID, 10)+"/settings#node-logs")
}

var errNoAgent = errors.New("the node's agent is not connected")

// logsRecommendTimeout bounds one recommendation.
const logsRecommendTimeout = 3 * time.Minute

// logsRecView is the recommendation part of the Monitored logs card.
type logsRecView struct {
	Running bool
	Error   string
	Reply   *analyze.LogsReply
}

// handleNodeLogsRecommend asks Claude which logs to monitor, in the
// background; the card polls handleNodeLogsRecommendPoll.
func (s *Server) handleNodeLogsRecommend(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	render := func(rec logsRecView) {
		v := s.nodeViewOf(r, n, "settings")
		v.LogsRec = &rec
		s.renderNodeLogsCard(w, r, n, v)
	}
	key, _ := s.APIKey(r.Context())
	switch {
	case r.PostFormValue("confirm") != "yes":
		render(logsRecView{Error: "confirm first."})
		return
	case key == "":
		render(logsRecView{Error: llm.ErrNoAPIKey.Error() + "."})
		return
	case !s.nodeHub.Connected(n.ID):
		render(logsRecView{Error: errNoAgent.Error() + "."})
		return
	}
	job, started := s.logRecs.start(n.ID, nil)
	if started {
		ectx := context.WithoutCancel(r.Context())
		s.chatWG.Add(1)
		go func() {
			defer s.chatWG.Done()
			ctx, cancel := context.WithTimeout(s.chatCtx, logsRecommendTimeout)
			defer cancel()
			reply, failure := s.recommendLogs(ctx, n)
			s.logRecs.finish(job, reply, failure)
			if failure != "" {
				_ = s.store.AddEvent(ectx, 0, "warn", "node.logs", "Log recommendation for node "+n.Name+" failed: "+failure)
			}
		}()
		_ = s.store.AddEvent(r.Context(), 0, "info", "node.logs", analyze.ModelName+" is recommending logs for node "+n.Name)
	}
	render(logsRecView{Running: true})
}

// handleNodeLogsRecommendPoll answers 204 while the recommendation runs,
// then the card with it.
func (s *Server) handleNodeLogsRecommendPoll(w http.ResponseWriter, r *http.Request) {
	n, ok := s.loadNode(w, r)
	if !ok {
		return
	}
	if s.logRecs.running(n.ID) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	v := s.nodeViewOf(r, n, "settings")
	s.applyLogsRec(&v)
	s.renderNodeLogsCard(w, r, n, v)
}

// applyLogsRec shows a finished recommendation once.
func (s *Server) applyLogsRec(v *nodeView) {
	job, ok := s.logRecs.take(v.Node.ID)
	if !ok {
		return
	}
	if !job.done {
		v.LogsRec = &logsRecView{Running: true}
		return
	}
	if job.failure != "" {
		v.LogsRec = &logsRecView{Error: job.failure}
		return
	}
	reply := job.sug
	v.LogsRec = &logsRecView{Reply: &reply}
}

func (s *Server) renderNodeLogsCard(w http.ResponseWriter, r *http.Request, n store.Node, v nodeView) {
	if wantsFragment(r) {
		s.fragment(w, r, http.StatusOK, "node", "node-logs-card", v)
		return
	}
	s.page(w, r, http.StatusOK, "node", "nodes", n.Name, v)
}

// recommendLogs collects the node's inventory and asks the model.
func (s *Server) recommendLogs(ctx context.Context, n store.Node) (analyze.LogsReply, string) {
	var none analyze.LogsReply
	ictx, cancel := context.WithTimeout(ctx, 45*time.Second)
	m, err := s.nodeHub.Request(ictx, n.ID, nodeproto.TypeInventory, nil)
	cancel()
	var inv nodeproto.Inventory
	if err == nil {
		err = m.Decode(&inv)
	}
	if err != nil {
		return none, "could not get the node's inventory: " + err.Error()
	}
	inv = inv.Clip()
	current, _ := nodeproto.ParseLogSources(n.LogSources)
	var facts nodeproto.Facts
	_ = json.Unmarshal([]byte(n.Facts), &facts)
	res, err := s.llm.Generate(ctx, llm.Request{
		Model:        llm.Lookup(s.catalog(ctx), analyze.Model),
		System:       analyze.LogsSystemPrompt(),
		SystemPrefix: analyze.CachePrefix(),
		Prompt: analyze.LogsPrompt(analyze.LogsNode{Name: n.Name, Role: n.Role, OS: facts.OSName, Kernel: facts.Kernel,
			Docker: n.Docker, Current: current, Inventory: inv}),
		Effort:       analyze.LogsEffort,
		MaxTokens:    analyze.LogsMaxTokens,
		OutputSchema: analyze.LogsSchema(),
		Fallbacks:    s.fallbacksEnabled(ctx),
	}, nil)
	if failure := autofillFailure(ctx, res, err, logsRecommendTimeout, analyze.LogsMaxTokens); failure != "" {
		return none, failure
	}
	reply, err := analyze.ParseLogs(res.Text, current, inv)
	if err != nil {
		return none, err.Error()
	}
	return reply, ""
}
