package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// Merge conflict resolution (issue #102): the Resolve button on the
// Branches tab, and the popup on a run whose merge step hit a conflict. The
// resolver run is an ordinary run of the project's internal "Resolve merge
// conflict" workflow (created on first use; its step runs the built-in
// resolver profile, issue #122), so spend caps, approval gates, the base
// prompt and the audit log all apply; it starts from a merge commit
// gitrepo.PrepareResolution writes, and nothing is pushed.

// resolveWorkflow returns the project's internal resolver workflow
// (issue #122), creating it when it does not exist yet. A disabled one
// gives store.ErrWorkflowDisabled.
func (s *Server) resolveWorkflow(ctx context.Context, projectID int64) (store.Workflow, error) {
	wf, _, _, err := s.ensureInternal(ctx, projectID, store.GlobalResolve, true)
	if err != nil {
		return wf, err
	}
	if wf.Disabled {
		return store.Workflow{}, store.ErrWorkflowDisabled
	}
	return wf, nil
}

// resolveRunInput is the resolver's request: which branch, which files,
// and what each side did, from commit subjects only (never a run's input,
// which may be ticket text).
func resolveRunInput(res gitrepo.Resolution, branch string, rep gitrepo.ConflictReport, branchLog []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Resolve the merge conflicts between the branch %s and the default branch %s.\n\n", branch, res.Target)
	b.WriteString("The repository is already the merge of the two. These files hold conflict markers and must be resolved:\n")
	for _, p := range res.Paths {
		fmt.Fprintf(&b, "- %s\n", p)
	}
	if len(res.AutoMerged) > 0 {
		b.WriteString("\nThese files also changed on both sides but merged line by line without markers; check that they still make sense:\n")
		for _, p := range res.AutoMerged {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	if len(rep.TargetLog) > 0 {
		fmt.Fprintf(&b, "\nWhat %s did since the branch started (newest first):\n", res.Target)
		for _, l := range rep.TargetLog {
			fmt.Fprintf(&b, "- %s\n", l)
		}
	}
	if len(branchLog) > 0 {
		fmt.Fprintf(&b, "\nWhat %s did (newest first):\n", branch)
		for _, l := range branchLog {
			fmt.Fprintf(&b, "- %s\n", l)
		}
	}
	b.WriteString("\nKeep both sides' changes wherever they are compatible.")
	return b.String()
}

// handleBranchResolve starts a resolver run for a branch that conflicts
// with the default branch, after the person confirmed.
func (s *Server) handleBranchResolve(w http.ResponseWriter, r *http.Request) {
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
	back := "/projects/" + itoa64(p.ID) + "/branches"
	if s.store.ImportLocked(ctx, p.ID) { // as for Merge: only the import page merges
		s.setFlash(w, r, "error", "The project is still being imported: merge from the import page once the rework is verified.")
		s.redirect(w, r, importURL(p.ID))
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Resolving needs confirmation: use the Resolve button.")
		return
	}
	branch, ok := postedBranch(r)
	if !ok {
		s.errorPage(w, r, http.StatusUnprocessableEntity, "Only Copperforge branches (agentflow/…) can be resolved.")
		return
	}
	if s.refuseWizardBranch(w, r, p.ID, branch) {
		return
	}
	fail := func(kind, msg string) {
		s.setFlash(w, r, kind, msg)
		s.redirect(w, r, back)
	}
	var runID int64
	if _, err := fmt.Sscanf(branch, "agentflow/run-%d", &runID); err == nil && runID > 0 {
		if run, err := s.store.GetRun(ctx, runID); err == nil && run.Active() {
			fail("warn", fmt.Sprintf("Run #%d is still active; resolve %s when it has finished.", runID, branch))
			return
		}
	}
	rep, err := s.repos.Conflicts(ctx, p.ID, branch)
	switch {
	case errors.Is(err, gitrepo.ErrNoConflict):
		fail("ok", branch+" merges into "+p.DefaultBranch+" without conflicts now: use Merge.")
		return
	case errors.Is(err, gitrepo.ErrAlreadyMerged):
		fail("ok", branch+" is already merged into "+p.DefaultBranch+".")
		return
	case errors.Is(err, gitrepo.ErrBusy):
		fail("warn", "The repository is busy; try again in a moment.")
		return
	case err != nil:
		fail("error", "Could not read the conflict: "+err.Error())
		return
	}
	res, err := s.repos.PrepareResolution(ctx, p.ID, branch)
	switch {
	case errors.Is(err, gitrepo.ErrNoConflict):
		fail("ok", branch+" merges into "+p.DefaultBranch+" without conflicts now: use Merge.")
		return
	case errors.Is(err, gitrepo.ErrAlreadyMerged):
		fail("ok", branch+" is already merged into "+p.DefaultBranch+".")
		return
	case err != nil:
		fail("error", "Could not prepare the merge: "+err.Error()+".")
		return
	}
	if len(res.Paths) == 0 {
		// Every hunk merged line by line: nothing for a resolver to do, so
		// the prepared merge is merged as it is (a fast-forward).
		s.adoptResolution(w, r, p, branch, res)
		return
	}
	branchLog, _ := s.repos.Manager().BranchLog(p.ID, branch, rep.Base, 20)
	s.startResolverRun(w, r, p, branch, res, rep, branchLog)
}

// startResolverRun queues a run of the project's internal resolver workflow
// from a prepared resolution with conflict markers (issues #102, #166) and
// sends the person to it.
func (s *Server) startResolverRun(w http.ResponseWriter, r *http.Request, p store.Project, branch string, res gitrepo.Resolution, rep gitrepo.ConflictReport, branchLog []string) {
	ctx := r.Context()
	back := "/projects/" + itoa64(p.ID) + "/branches"
	fail := func(kind, msg string) {
		s.setFlash(w, r, kind, msg)
		s.redirect(w, r, back)
	}
	wf, err := s.resolveWorkflow(ctx, p.ID)
	if err != nil {
		fail("error", "Could not start resolving: "+err.Error()+".")
		return
	}
	if queued, err := s.store.CountQueuedRuns(ctx, wf.ID); err == nil && queued >= store.MaxQueuedPerWorkflow {
		fail("warn", fmt.Sprintf("The %s workflow already has %d queued runs; try again when they have run.", wf.Name, queued))
		return
	}
	rid, err := s.store.CreateResolveRun(ctx, wf.ID, resolveRunInput(res, branch, rep, branchLog), nil, res.Commit)
	if err != nil {
		fail("error", "Could not start the resolver run: "+err.Error())
		return
	}
	s.runQueued(ctx, rid, wf, store.TriggerResolve)
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "git.resolve_started",
		fmt.Sprintf("Run #%d started to resolve the merge conflicts of %s with %s (%s)", rid, branch, p.DefaultBranch, strings.Join(res.Paths, ", ")))
	s.setFlash(w, r, "ok", fmt.Sprintf("Started run #%d to resolve %d conflicting file(s). Approve its commit step after reviewing the diff; the merge follows. Nothing is pushed.", rid, len(res.Paths)))
	s.redirect(w, r, "/runs/"+itoa64(rid))
}

// adoptResolution merges a prepared resolution without markers through a
// branch of its own, agentflow/resolved-<name>, so the merge is logged and
// checked like any other.
func (s *Server) adoptResolution(w http.ResponseWriter, r *http.Request, p store.Project, branch string, res gitrepo.Resolution) {
	back := "/projects/" + itoa64(p.ID) + "/branches"
	note, err := s.mergeResolution(r.Context(), p, branch, res)
	if err != nil {
		s.setFlash(w, r, "error", "Could not merge the line-by-line resolution: "+err.Error())
		s.redirect(w, r, back)
		return
	}
	msg := fmt.Sprintf("%s merged into %s line by line: the conflicting files (%s) changed different parts on each side, so no resolver was needed. Review them on the Git tab.",
		branch, p.DefaultBranch, strings.Join(res.AutoMerged, ", "))
	if p.RepoURL != "" {
		msg += " Nothing is pushed until you push " + p.DefaultBranch + "."
	}
	if note != "" {
		msg += " " + note
	}
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "git.resolved",
		fmt.Sprintf("%s merged into %s line by line (%s)", branch, p.DefaultBranch, strings.Join(res.AutoMerged, ", ")))
	s.setFlash(w, r, "ok", msg)
	s.redirect(w, r, back)
}

// mergeResolution points a new agentflow/resolved-<name> branch at a
// resolution commit without markers and merges it into the default branch,
// then runs what a merge starts (afterMerge), whose note it returns.
func (s *Server) mergeResolution(ctx context.Context, p store.Project, branch string, res gitrepo.Resolution) (string, error) {
	gp := gitrepo.Project{ID: p.ID, Name: p.Name, DefaultBranch: p.DefaultBranch}
	name := "agentflow/resolved-" + strings.ReplaceAll(strings.TrimPrefix(branch, "agentflow/"), "/", "-")
	if !strings.HasPrefix(branch, "agentflow/") {
		// The prod branch (issue #166) is resolved again and again: name
		// each resolution after its commit so the names never run out.
		name += "-" + shortSHA(res.Commit)
	}
	err := s.repos.Manager().AdoptResolution(gp, name, res.Commit)
	for i := 2; err != nil && strings.Contains(err.Error(), "already exists") && i < 20; i++ {
		alt := fmt.Sprintf("%s-%d", name, i)
		if err = s.repos.Manager().AdoptResolution(gp, alt, res.Commit); err == nil {
			name = alt
		}
	}
	if err != nil {
		return "", err
	}
	if _, err := s.repos.MergeBranch(ctx, p.ID, name, gitrepo.MergeMessage(branch, p.DefaultBranch)); err != nil {
		return "", err
	}
	return s.afterMerge(ctx, p.ID, branch, branch), nil
}

// conflictView is the merge conflict popup of a run (issue #102).
type conflictView struct {
	Run    store.Run
	Branch string
	Reason string // the merge step's error
	Report gitrepo.ConflictReport
	State  string // "conflict", "merged", "clean", "busy", "missing", "wizard" or "error"
	Error  string // or why only an import or reconcile page may merge it ("wizard")
}

// mergeConflictStep returns the run's merge step that failed on a conflict.
func mergeConflictStep(steps []store.RunStep) (store.RunStep, bool) {
	for _, st := range steps {
		if st.IsMerge() && st.Status == store.StepFailed && strings.Contains(st.Error, "merge conflict") {
			return st, true
		}
	}
	return store.RunStep{}, false
}

// handleRunConflict renders the merge conflict popup's content: the reason
// the merge failed, what the default branch did meanwhile, each side's
// diff of the conflicting files, and the Resolve button.
func (s *Server) handleRunConflict(w http.ResponseWriter, r *http.Request) {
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
	steps, err := s.store.ListRunSteps(r.Context(), id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v := conflictView{Run: run, Branch: gitrepo.RunBranch(run.ID)}
	if st, ok := mergeConflictStep(steps); ok {
		v.Reason = st.Error
	}
	if why := wizardBranch(run, s.store.ImportLocked(r.Context(), run.ProjectID)); why != "" { // issue #193
		v.State, v.Error = "wizard", why
		s.fragment(w, r, http.StatusOK, "run", "merge-conflict", v)
		return
	}
	v.Report, err = s.repos.Conflicts(r.Context(), run.ProjectID, v.Branch)
	switch {
	case err == nil:
		v.State = "conflict"
	case errors.Is(err, gitrepo.ErrAlreadyMerged):
		v.State = "merged"
	case errors.Is(err, gitrepo.ErrNoConflict):
		v.State = "clean"
	case errors.Is(err, gitrepo.ErrBusy):
		v.State = "busy"
	case errors.Is(err, gitrepo.ErrBranchNotFound):
		v.State = "missing"
	default:
		v.State, v.Error = "error", err.Error()
	}
	s.fragment(w, r, http.StatusOK, "run", "merge-conflict", v)
}
