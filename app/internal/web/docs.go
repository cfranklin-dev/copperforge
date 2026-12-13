package web

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// Project documentation (issue #105). Each project has an "Update docs"
// workflow (seed.DocsBlueprint): the Coder keeps seed.DocPages in
// seed.DocsDir of the project repository, and its last steps publish them on
// the default branch (issue #180). The Docs tab's Regenerate button queues a
// docs run; with the project's automatic updates on (store.Project.DocsAuto,
// off by default) so does every merge into the default branch (afterMerge),
// except the merge of a docs run itself (the loop guard). The Docs tab shows
// the files from Copperforge's copy of the default branch, rendered by
// renderMarkdown.

// afterMerge runs everything a change of the project's default branch
// starts: the context refresh (issue #78), a docs run (issue #105), the look
// for new .env variables (issue #185), the dev deployment (issue #126) and,
// with automatic sync, the push (issue #141).
// branch is the merged branch ("" when there is none, e.g. a revert) and
// what describes the change for notes and logs. It returns a note for the
// step output or flash, and never fails the merge.
func (s *Server) afterMerge(ctx context.Context, projectID int64, what, branch string) string {
	if id := branchRunID(branch); id > 0 {
		// A docs run published only documentation (issue #180): no new
		// analysis, docs run or deployment for that.
		if run, err := s.store.GetRun(context.WithoutCancel(ctx), id); err == nil && isDocsRun(run) && run.MergeCommit != "" {
			return s.autoPushAfterMerge(ctx, projectID)
		}
	}
	var notes []string
	if note := s.refreshContextAfterMerge(ctx, projectID, what); note != "" {
		notes = append(notes, note)
	}
	if note := s.docsAfterMerge(ctx, projectID, what, branch); note != "" {
		notes = append(notes, note)
	}
	if note := s.envAfterMerge(ctx, projectID); note != "" { // issue #185
		notes = append(notes, note)
	}
	if note := s.devAfterMerge(ctx, projectID); note != "" { // issue #126
		notes = append(notes, note)
	}
	if note := s.autoPushAfterMerge(ctx, projectID); note != "" { // issue #141
		notes = append(notes, note)
	}
	return strings.Join(notes, " ")
}

// branchRunID returns the run a Copperforge branch belongs to: agentflow/run-N
// or a line-by-line resolution of it, agentflow/resolved-run-N (0 = none).
func branchRunID(branch string) int64 {
	name := strings.TrimPrefix(strings.TrimPrefix(branch, "agentflow/"), "resolved-")
	var id int64
	if _, err := fmt.Sscanf(name, "run-%d", &id); err != nil || id <= 0 {
		return 0
	}
	return id
}

// isDocsRun reports whether run is a docs run: started as one, or a run of
// the docs workflow started any other way (from the workflow page, a
// webhook, a rerun).
func isDocsRun(run store.Run) bool {
	return run.Trigger == store.TriggerDocs || run.WorkflowName == seed.DocsWorkflowName
}

// docsAfterMerge queues a docs run after a merge into the default branch, in
// projects that turned that on (issue #180). The merge of a docs run's own
// branch starts none, so docs runs never start each other.
func (s *Server) docsAfterMerge(ctx context.Context, projectID int64, what, branch string) string {
	bg := context.WithoutCancel(ctx)
	if id := branchRunID(branch); id > 0 {
		if run, err := s.store.GetRun(bg, id); err == nil && isDocsRun(run) {
			return ""
		}
	}
	p, err := s.store.GetProject(bg, projectID)
	if err != nil {
		s.log.Error("docs after merge: load project", "project", projectID, "err", err)
		return ""
	}
	if !p.DocsAuto {
		return ""
	}
	wf, ok, err := s.findDocsWorkflow(bg, projectID)
	if err != nil {
		s.log.Error("docs after merge: find workflow", "project", projectID, "err", err)
		return ""
	}
	if !ok || wf.Disabled {
		return ""
	}
	if key, _ := s.APIKey(bg); key == "" {
		_ = s.store.AddProjectEvent(bg, projectID, "warn", "docs.skipped",
			fmt.Sprintf("No docs run was queued for project %q after the merge of %s: no API key is set", p.Name, what))
		return ""
	}
	runID, created, err := s.queueDocsRun(bg, p, wf, "Copperforge queued this run after "+what+" was merged into "+p.DefaultBranch+".")
	if err != nil {
		s.log.Error("docs after merge: queue run", "project", projectID, "err", err)
		_ = s.store.AddProjectEvent(bg, projectID, "warn", "docs.skipped",
			fmt.Sprintf("No docs run was queued for project %q after the merge of %s: %v", p.Name, what, err))
		return ""
	}
	if !created {
		return fmt.Sprintf("Docs run #%d, already waiting, will document this merge too.", runID)
	}
	return fmt.Sprintf("Queued docs run #%d to update the documentation.", runID)
}

// queueDocsRun queues a run of the docs workflow wf pinned to the tip of
// the project's local default branch, folding into a docs run that is
// still waiting (store.QueueDocsRun).
func (s *Server) queueDocsRun(ctx context.Context, p store.Project, wf store.Workflow, why string) (int64, bool, error) {
	tip, err := s.repos.Manager().DefaultTip(p.ID, p.DefaultBranch)
	if err != nil {
		return 0, false, fmt.Errorf("read the default branch: %w", err)
	}
	input := why
	if tip != "" {
		input += fmt.Sprintf(" The repository tools read %s at commit %s, including merges not yet pushed.", p.DefaultBranch, tip[:12])
	}
	runID, created, err := s.store.QueueDocsRun(ctx, wf.ID, input, tip)
	if err != nil {
		return 0, false, err
	}
	if created {
		s.runQueued(ctx, runID, wf, store.TriggerDocs)
	}
	return runID, created, nil
}

// findDocsWorkflow returns the project's internal docs workflow (issue
// #122), if it has one.
func (s *Server) findDocsWorkflow(ctx context.Context, projectID int64) (store.Workflow, bool, error) {
	wf, err := s.store.GlobalWorkflow(ctx, projectID, store.GlobalDocs)
	if errors.Is(err, store.ErrNotFound) {
		return wf, false, nil
	}
	return wf, err == nil, err
}

// ensureDocsWorkflow returns the project's docs workflow, creating it from
// seed.DocsBlueprint when it is missing (new projects, and existing ones on
// their first Regenerate).
func (s *Server) ensureDocsWorkflow(ctx context.Context, projectID int64) (store.Workflow, error) {
	wf, _, _, err := s.ensureInternal(ctx, projectID, store.GlobalDocs, true)
	return wf, err
}

// seedProjectWorkflows gives a newly created project its default workflows:
// the ticket workflows (issue #74) and the docs workflow (issue #105). Every
// project-creation site calls it; it never fails project creation.
func (s *Server) seedProjectWorkflows(ctx context.Context, projectID int64) {
	s.seedTicketWorkflows(ctx, projectID)
	if _, err := s.ensureDocsWorkflow(ctx, projectID); err != nil {
		_ = s.store.AddProjectEvent(ctx, projectID, "warn", "workflow.seed_failed",
			fmt.Sprintf("Workflow %q was not created: %v", seed.DocsWorkflowName, err))
	}
}

// ---- Docs tab -----------------------------------------------------------

// docsTab is the project's Docs tab.
type docsTab struct {
	Pages    []docPageView
	Current  docPageView
	Commit   string // the default branch commit the files were read from
	Busy     bool
	Error    string
	Workflow *store.Workflow
	Runs     []store.Run // the docs workflow's latest runs
}

// docPageView is one documentation file on the Docs tab.
type docPageView struct {
	seed.DocPage
	Exists    bool
	Truncated bool
	HTML      template.HTML
}

const docsTabRuns = 5

func (s *Server) handleProjectDocs(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "docs")
	if !ok {
		return
	}
	ctx := r.Context()
	p := d.Project
	pages := seed.DocPages()
	paths := make([]string, len(pages))
	for i, pg := range pages {
		paths[i] = pg.Path
	}
	commit, files, err := s.repos.Manager().ReadDocs(p.ID, p.DefaultBranch, paths)
	switch {
	case errors.Is(err, gitrepo.ErrBusy):
		d.Docs.Busy = true
	case err != nil:
		s.log.Error("docs tab: read files", "project", p.ID, "err", err)
		d.Docs.Error = "The documentation could not be read from the repository."
	}
	d.Docs.Commit = commit
	want := r.URL.Query().Get("page")
	for i, pg := range pages {
		v := docPageView{DocPage: pg}
		if i < len(files) && files[i].Content != nil {
			v.Exists, v.Truncated = true, files[i].Truncated
		}
		d.Docs.Pages = append(d.Docs.Pages, v)
		if pg.Key == want || (i == 0 && want == "") {
			d.Docs.Current = v
			if v.Exists {
				d.Docs.Current.HTML = renderMarkdown(string(files[i].Content))
			}
		}
	}
	if d.Docs.Current.Key == "" { // unknown page
		s.notFound(w, r)
		return
	}
	wf, found, err := s.findDocsWorkflow(ctx, p.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if found {
		d.Docs.Workflow = &wf
		if d.Docs.Runs, err = s.store.ListRuns(ctx, store.RunFilter{WorkflowID: wf.ID, Limit: docsTabRuns}); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.renderProjectTab(w, r, d)
}

// handleDocsRegenerate queues a docs run from the Docs tab, creating the
// project's docs workflow first if it has none.
func (s *Server) handleDocsRegenerate(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	p, err := s.store.GetProject(ctx, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	back := "/projects/" + itoa64(p.ID) + "/docs"
	wf, err := s.ensureDocsWorkflow(ctx, p.ID)
	if err != nil {
		s.setFlash(w, r, "error", "Could not create the docs workflow: "+err.Error())
		s.redirect(w, r, back)
		return
	}
	runID, created, err := s.queueDocsRun(ctx, p, wf, "Requested from the project's Docs tab.")
	if err != nil {
		msg, ok := disabledMessage(err)
		if !ok {
			msg = "Could not queue a docs run: " + err.Error()
		}
		s.setFlash(w, r, "error", msg)
		s.redirect(w, r, back)
		return
	}
	if !created {
		s.setFlash(w, r, "ok", fmt.Sprintf("Docs run #%d is already waiting to start; it will document the current %s.", runID, p.DefaultBranch))
		s.redirect(w, r, back)
		return
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "docs.requested", fmt.Sprintf("Docs run #%d queued from the Docs tab", runID))
	s.setFlash(w, r, "ok", fmt.Sprintf("Queued docs run #%d. The Docs tab shows the new documentation when it succeeds.", runID))
	s.redirect(w, r, "/runs/"+itoa64(runID))
}

// handleDocsAuto turns documentation runs after merges on or off (issue
// #180).
func (s *Server) handleDocsAuto(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	ctx := r.Context()
	p, err := s.store.GetProject(ctx, id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	on := r.PostFormValue("on") == "1"
	if on {
		if _, err := s.ensureDocsWorkflow(ctx, p.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if err := s.store.SetProjectDocsAuto(ctx, p.ID, on); err != nil {
		s.storeError(w, r, err)
		return
	}
	state, msg := "off", "The documentation is now updated only when you regenerate it."
	if on {
		state, msg = "on", "The documentation is now updated after every merge into "+p.DefaultBranch+"."
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "docs.auto", "Automatic documentation updates turned "+state)
	s.setFlash(w, r, "ok", msg)
	s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/docs")
}
