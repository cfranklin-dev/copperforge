package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"copperforge/internal/engine"
	"copperforge/internal/gitrepo"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// ---- Starting runs ------------------------------------------------------

type workflowRuns struct {
	Recent   []store.Run
	Webhook  webhookPanel
	Schedule schedulePanel
}

func (s *Server) handleRunStart(w http.ResponseWriter, r *http.Request) {
	wf, ok := s.loadWorkflow(w, r)
	if !ok {
		return
	}
	input := strings.TrimSpace(r.PostFormValue("input"))
	if len([]rune(input)) > 200000 {
		s.setFlash(w, r, "error", "Run input is too long (200,000 characters max).")
		s.redirect(w, r, fmt.Sprintf("/workflows/%d", wf.ID))
		return
	}
	runID, err := s.startRun(r, wf, "manual", input, runVariables(r.PostForm))
	if msg, ok := disabledMessage(err); ok {
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, fmt.Sprintf("/workflows/%d", wf.ID))
		return
	}
	if errors.Is(err, store.ErrNoSteps) {
		s.setFlash(w, r, "error", "Add at least one step before running this workflow.")
		s.redirect(w, r, fmt.Sprintf("/workflows/%d", wf.ID))
		return
	}
	if errors.Is(err, store.ErrInvalidVariable) {
		s.setFlash(w, r, "error", "Run not started: "+strings.TrimPrefix(err.Error(), store.ErrInvalidVariable.Error()+": ")+".")
		s.redirect(w, r, fmt.Sprintf("/workflows/%d", wf.ID))
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.redirect(w, r, fmt.Sprintf("/runs/%d", runID))
}

// startRun queues a run and wakes the engine. vars override the workflow's
// variable defaults.
func (s *Server) startRun(r *http.Request, wf store.Workflow, trigger, input string, vars map[string]string) (int64, error) {
	runID, err := s.store.CreateRunWithVars(r.Context(), wf.ID, trigger, input, vars)
	if err != nil {
		return 0, err
	}
	s.runQueued(r.Context(), runID, wf, trigger)
	return runID, nil
}

// runQueued logs a newly created run and wakes the engine.
func (s *Server) runQueued(ctx context.Context, runID int64, wf store.Workflow, trigger string) {
	_ = s.store.AddEvent(ctx, runID, "info", "run.created",
		fmt.Sprintf("Run #%d of %s queued (%s)", runID, wf.Name, trigger))
	s.engine.Notify()
}

// ---- Run list -----------------------------------------------------------

var runFilters = []struct{ Key, Label string }{
	{"", "All"}, {"active", "Active"}, {store.RunAwaitingApproval, "Awaiting approval"},
	{store.RunFailed, "Failed"}, {store.RunSucceeded, "Succeeded"}, {store.RunCanceled, "Canceled"},
}

type runsPage struct {
	Runs      []store.Run
	Filter    string
	Filters   any
	Offset    int
	NextPage  int
	AnyActive bool
}

const runsPerPage = 50

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter := q.Get("status")
	valid := false
	for _, f := range runFilters {
		if f.Key == filter {
			valid = true
		}
	}
	if !valid {
		filter = ""
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	if offset < 0 {
		offset = 0
	}
	runs, err := s.store.ListRuns(r.Context(), store.RunFilter{Status: filter, Limit: runsPerPage + 1, Offset: offset})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := runsPage{Filter: filter, Filters: runFilters, Offset: offset}
	if len(runs) > runsPerPage {
		runs = runs[:runsPerPage]
		d.NextPage = offset + runsPerPage
	}
	d.Runs = runs
	for _, run := range runs {
		if run.Active() {
			d.AnyActive = true
		}
	}
	if wantsFragment(r) {
		s.fragment(w, r, http.StatusOK, "runs", "runs-table", d)
		return
	}
	s.page(w, r, http.StatusOK, "runs", "runs", "Runs", d)
}

// ---- Run detail ---------------------------------------------------------

type runStepView struct {
	store.RunStep
	Live    bool
	Preview bool // the succeeded output holds a web page prototype (issue #46)
	// SiteURL is the design site address of a prototype (issue #68), and
	// SiteFiles its file paths, index first.
	SiteURL   string
	SiteFiles []string
	Runs      []store.Run // sub-workflow runs of a workflows step (issue #48)
	CanRerun  bool        // "Rerun from here" is offered (issue #94)
}

type runView struct {
	Run   store.Run
	Steps []runStepView
	// BlockedBy is the run of the same project that this queued run waits
	// for (one run per project at a time); 0 when nothing blocks it.
	BlockedBy int64
	// AwaitingContext: this queued run waits for the project context to be
	// recalculated (issue #78).
	AwaitingContext bool
	// AwaitingImport: this queued run waits for the project's import to be
	// confirmed (issue #170).
	AwaitingImport string // its kind: store.KindImport or KindReconcile (issue #178)
	// Repository changes made by the run's tools (issue #23).
	Pending   []store.RunChange
	Committed []store.RunChange
	// At an approval gate, a diff per pending change and the paths whose
	// changes the reviewer dropped (issue #93).
	Diffs   []gitrepo.FileDiff
	DiffErr string
	Dropped []string
	CanDrop bool
	// Push (issue #20): the project allows pushing and has a remote; the
	// run page then offers a confirmed Push button.
	CanPush bool
	Remote  string
	// HasPreview: some step's output has a design preview (issue #46).
	HasPreview bool
	// MergeConflict: the run's merge step failed on a conflict (issue
	// #102); the page then opens the conflict popup.
	MergeConflict bool
	// Spend at list price (issue #92): this run and its sub-workflow runs,
	// against the run's cap (0 = none); Unpriced counts tokens of models
	// without a known price, which caps do not count.
	Cost     float64
	CostCap  float64
	Unpriced int64
	// The project's cap for the current period, if it has one.
	ProjectCap    float64
	ProjectSpent  float64
	ProjectPeriod string
}

func (s *Server) runView(r *http.Request, id int64) (runView, error) {
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		return runView{}, err
	}
	steps, err := s.store.ListRunSteps(r.Context(), id)
	if err != nil {
		return runView{}, err
	}
	v := runView{Run: run}
	if run.Status == store.RunQueued {
		if v.BlockedBy, err = s.store.BlockingRun(r.Context(), id); err != nil {
			return runView{}, err
		}
	}
	if p, err := s.store.GetProject(r.Context(), run.ProjectID); err == nil {
		v.CanPush, v.Remote = p.GitPush && p.RepoURL != "", p.RepoURL
		v.AwaitingContext = run.Status == store.RunQueued && p.AnalysisStatus == store.AnalysisRunning
		if run.Status == store.RunQueued && run.Trigger != store.TriggerImport && run.Trigger != store.TriggerReconcile {
			if imp, err := s.store.GetImport(r.Context(), p.ID); err == nil && imp.Locked {
				v.AwaitingImport = imp.Kind
			}
		}
		if p.CostCapUSD > 0 {
			v.ProjectCap, v.ProjectPeriod = p.CostCapUSD, p.CostCapPeriod
			if v.ProjectSpent, _, err = s.usageCost(s.store.ProjectUsageSince(r.Context(), p.ID, store.CostCapStart(p.CostCapPeriod, time.Now()))); err != nil {
				return runView{}, err
			}
		}
	}
	v.CostCap = run.CostCapUSD
	if run.ParentRunID != 0 {
		if parent, err := s.store.GetRun(r.Context(), run.ParentRunID); err == nil {
			v.CostCap = parent.CostCapUSD // sub-workflow spend counts against the parent's cap
		}
	}
	if v.Cost, v.Unpriced, err = s.usageCost(s.store.RunUsage(r.Context(), id)); err != nil {
		return runView{}, err
	}
	if v.Pending, err = s.store.PendingChanges(r.Context(), id); err != nil {
		return runView{}, err
	}
	if v.Committed, err = s.store.CommittedChanges(r.Context(), id); err != nil {
		return runView{}, err
	}
	if v.Dropped, err = s.store.DroppedChanges(r.Context(), id); err != nil {
		return runView{}, err
	}
	if run.Status == store.RunAwaitingApproval && len(v.Pending) > 0 {
		v.CanDrop = true
		if v.Diffs, err = s.repos.PendingDiffs(r.Context(), id); err != nil {
			v.DiffErr = err.Error()
		}
	}
	for i, st := range steps {
		sv := runStepView{RunStep: st, CanRerun: store.RerunProblem(run, steps, i) == ""}
		if st.Status == store.StepRunning {
			if text, ok := s.engine.Broker().LiveText(run.ID, st.ID); ok {
				sv.Output = text // live text is fresher than the last periodic save
				sv.Live = true
			}
		}
		if st.Status == store.StepSucceeded {
			if site := s.stepSite(run.ID, st.ID, st.Output); site.ok {
				sv.Preview, sv.SiteFiles = true, site.paths
				if sv.SiteURL, err = s.designSiteURL(r.Context(), run.ID, st.ID); err != nil {
					return runView{}, err
				}
			}
		}
		if st.IsWorkflows() {
			if sv.Runs, err = s.store.ListChildRuns(r.Context(), id, st.ID); err != nil {
				return runView{}, err
			}
		}
		v.HasPreview = v.HasPreview || sv.Preview
		v.Steps = append(v.Steps, sv)
	}
	_, v.MergeConflict = mergeConflictStep(steps)
	return v, nil
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	v, err := s.runView(r, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "run", "runs", fmt.Sprintf("Run #%d", id), v)
}

func (s *Server) handleRunPanel(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	v, err := s.runView(r, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.fragment(w, r, http.StatusOK, "run", "run-panel", v)
}

// ---- Server-Sent Events -------------------------------------------------

// sseWriter formats events for the htmx SSE extension.
type sseWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
	id int
	// refreshTicks is set when a "status" event is written: the browser
	// then re-fetches the run panel, and deltas arriving while it does are
	// lost with the old DOM, so the run stream snapshots on its next two
	// ticks (the first may land before the new panel is in place).
	refreshTicks int
}

// event writes one SSE message. data is sent verbatim (callers escape HTML);
// each line becomes its own data: field and CRs are normalised so they cannot
// terminate the message early.
func (sw *sseWriter) event(name, data string) error {
	sw.id++
	if name == "status" {
		sw.refreshTicks = 2
	}
	var b strings.Builder
	fmt.Fprintf(&b, "id: %d\nevent: %s\n", sw.id, name)
	data = strings.ReplaceAll(strings.ReplaceAll(data, "\r\n", "\n"), "\r", "\n")
	for _, line := range strings.Split(data, "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	if _, err := sw.w.Write([]byte(b.String())); err != nil {
		return err
	}
	return sw.rc.Flush()
}

func (sw *sseWriter) comment(c string) error {
	if _, err := fmt.Fprintf(sw.w, ": %s\n\n", c); err != nil {
		return err
	}
	return sw.rc.Flush()
}

// sseSnapshotInterval is the SSE keep-alive period. Chat streams send a
// snapshot every interval; run streams send one only on the tick after
// dropped events, the two ticks after a status event (panel refresh), and every
// sseBackstopTicks intervals (issue #83). A variable for tests.
var sseSnapshotInterval = 5 * time.Second

// sseBackstopTicks is how many keep-alive intervals pass between unconditional
// snapshots of a run's live step (a backstop; drops are detected directly).
const sseBackstopTicks = 12

// handleRunEvents streams live output and status changes for a run.
func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	run, err := s.store.GetRun(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	s.streamBroker(w, r, s.engine.Broker(), id, run.Active(), func(ctx context.Context) bool {
		cur, err := s.store.GetRun(ctx, id)
		return err == nil && cur.Active()
	})
}

// streamBroker serves a broker's events for id as Server-Sent Events
// (runs; deployments, issue #111, on a broker of their own). active says
// whether the stream's subject is still running when the page connected;
// stillActive re-checks after dropped events.
func (s *Server) streamBroker(w http.ResponseWriter, r *http.Request, b *engine.Broker, id int64, active bool, stillActive func(context.Context) bool) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no") // tell nginx-style proxies not to buffer
	w.WriteHeader(http.StatusOK)
	sw := &sseWriter{w: w, rc: http.NewResponseController(w)}

	sub := b.Subscribe(id)
	defer sub.Close()

	// Subscribing happens after the page rendered, so resynchronise: a
	// reconnect (Last-Event-ID present) refreshes the panel, and a snapshot of
	// the live step replaces whatever partial text the browser holds.
	if r.Header.Get("Last-Event-ID") != "" {
		if sw.event("status", "refresh") != nil {
			return
		}
	}
	if !active {
		_ = sw.event("done", "done")
		return
	}
	// resync sends the live step's full text (or a ping when none is
	// streaming) and then the queued events it does not cover. After dropped
	// events it also refreshes the panel, since a status or done event may be
	// among them, and ends the stream if the run has finished.
	resync := func(dropped bool) (bool, error) {
		stepID, text, live, pending := sub.Snapshot()
		var err error
		if live {
			err = sw.event(fmt.Sprintf("snap-%d", stepID), html.EscapeString(text))
		} else {
			err = sw.comment("ping")
		}
		if err != nil {
			return false, err
		}
		for _, ev := range pending {
			if done, err := s.writeRunEvent(sw, nil, ev); err != nil || done {
				return done, err
			}
		}
		if !dropped {
			return false, nil
		}
		if err := sw.event("status", "refresh"); err != nil {
			return false, err
		}
		if !stillActive(r.Context()) {
			return true, sw.event("done", "done")
		}
		return false, nil
	}
	if done, err := resync(false); err != nil || done {
		return
	}

	ticker := time.NewTicker(sseSnapshotInterval)
	defer ticker.Stop()
	ticks := 0
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			ticks++
			var done bool
			var err error
			switch dropped := sub.Dropped(); {
			case dropped || sw.refreshTicks > 0 || ticks%sseBackstopTicks == 0:
				if sw.refreshTicks > 0 {
					sw.refreshTicks--
				}
				done, err = resync(dropped)
			default:
				err = sw.comment("ping")
			}
			if err != nil || done {
				return
			}
		case ev := <-sub.C:
			done, err := s.writeRunEvent(sw, sub.C, ev)
			if err != nil || done {
				return
			}
		}
	}
}

// writeRunEvent writes ev, coalescing any immediately queued deltas for the
// same step into one message to keep the browser's DOM work low (none when
// events is nil). It reports whether the run finished.
func (s *Server) writeRunEvent(sw *sseWriter, events <-chan engine.Event, ev engine.Event) (bool, error) {
	switch ev.Type {
	case engine.EventDelta:
		var b strings.Builder
		b.WriteString(ev.Text)
		for {
			select {
			case next := <-events:
				if next.Type == engine.EventDelta && next.StepID == ev.StepID && b.Len() < 64<<10 {
					b.WriteString(next.Text)
					continue
				}
				if err := sw.event(fmt.Sprintf("delta-%d", ev.StepID), html.EscapeString(b.String())); err != nil {
					return false, err
				}
				return s.writeRunEvent(sw, events, next)
			default:
				return false, sw.event(fmt.Sprintf("delta-%d", ev.StepID), html.EscapeString(b.String()))
			}
		}
	case engine.EventAction:
		return false, sw.event(fmt.Sprintf("act-%d", ev.StepID), html.EscapeString(ev.Text))
	case engine.EventStatus:
		return false, sw.event("status", "refresh")
	case engine.EventDone:
		return true, sw.event("done", "done")
	}
	return false, nil
}

// usageCost prices store usage at list price (issue #92).
func (s *Server) usageCost(us []store.ModelUsage, err error) (float64, int64, error) {
	if err != nil {
		return 0, 0, err
	}
	list := make([]llm.Usage, len(us))
	for i, u := range us {
		list[i] = llm.Usage{Model: u.Model, Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output, Batch: u.Batch}
	}
	c, unpriced := llm.TotalCost(list)
	return c, unpriced, nil
}
