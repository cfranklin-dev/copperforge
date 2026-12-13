package web

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// The project's Branches tab (issue #35): Copperforge branches the default
// branch does not contain yet, a confirmed Merge button for each, and for
// projects with a remote a confirmed push of the merged default branch.

// branchRow is one unmerged branch with its run, if any.
type branchRow struct {
	gitrepo.BranchInfo
	Run       *store.Run
	RunActive bool
	Wizard    string // why only an import or reconcile page may merge it ("" = it may be merged here)
}

// branchesTab is the Branches tab's data.
type branchesTab struct {
	List        gitrepo.BranchList
	Rows        []branchRow
	Hidden      int // branches that only hold run records (shown with ?all=1)
	ShowAll     bool
	Error       string
	CanPush     bool // pushing is allowed and the remote lacks local commits
	PushAllowed bool
}

func (s *Server) handleProjectBranches(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "branches")
	if !ok {
		return
	}
	bt := branchesTab{ShowAll: r.URL.Query().Get("all") == "1", PushAllowed: d.Project.GitPush}
	list, err := s.repos.Branches(r.Context(), d.Project.ID)
	if err != nil {
		bt.Error = err.Error()
	}
	bt.List = list
	locked := s.store.ImportLocked(r.Context(), d.Project.ID)
	for _, b := range list.Unmerged {
		if b.RecordsOnly && !bt.ShowAll {
			bt.Hidden++
			continue
		}
		row := branchRow{BranchInfo: b}
		if b.RunID > 0 {
			if run, err := s.store.GetRun(r.Context(), b.RunID); err == nil && run.ProjectID == d.Project.ID {
				row.Run, row.RunActive = &run, run.Active()
				row.Wizard = wizardBranch(run, locked)
			}
		}
		bt.Rows = append(bt.Rows, row)
	}
	bt.CanPush = d.Project.GitPush && list.Remote && list.Unpushed > 0
	d.Branches = bt
	// Dev and prod with Promote live here (issue #139).
	if d.Deploy, err = s.loadDeployTab(r.Context(), d.Project, nil); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderProjectTab(w, r, d)
}

// wizardBranch says why the branch of an import or reconcile run is not
// merged from the Branches tab ("" for any other run). Those branches are
// merged only by their wizard, once verified. One that is still unmerged
// when the project is unlocked was superseded by a later attempt or
// discarded, and merging it would put its older files back over the accepted
// ones (issue #193).
func wizardBranch(run store.Run, locked bool) string {
	what := ""
	switch run.Trigger {
	case store.TriggerImport:
		what = "import"
	case store.TriggerReconcile:
		what = "reconcile"
	default:
		return ""
	}
	if locked {
		return "merged from the " + what + " page"
	}
	return "superseded " + what + " attempt"
}

// refuseWizardBranch answers a merge or resolve request for a run branch
// that only an import or reconcile page may merge, and reports whether it
// did.
func (s *Server) refuseWizardBranch(w http.ResponseWriter, r *http.Request, projectID int64, branch string) bool {
	var runID int64
	if _, err := fmt.Sscanf(branch, "agentflow/run-%d", &runID); err != nil || runID <= 0 {
		return false
	}
	run, err := s.store.GetRun(r.Context(), runID)
	if err != nil || run.ProjectID != projectID {
		return false
	}
	why := wizardBranch(run, s.store.ImportLocked(r.Context(), projectID))
	if why == "" {
		return false
	}
	s.setFlash(w, r, "error", fmt.Sprintf("%s was not merged: %s (run #%d). Merging it here could undo what was accepted.", branch, why, runID))
	s.redirect(w, r, "/projects/"+itoa64(projectID)+"/branches")
	return true
}

// postedBranch validates the branch named in a merge request.
func postedBranch(r *http.Request) (string, bool) {
	b := strings.TrimSpace(r.PostFormValue("branch"))
	if !strings.HasPrefix("refs/heads/"+b, gitrepo.BranchRefPrefix) || strings.Contains(b, "..") || len(b) > 200 {
		return "", false
	}
	return b, true
}

func (s *Server) handleBranchMerge(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	back := "/projects/" + itoa64(p.ID) + "/branches"
	if s.store.ImportLocked(r.Context(), p.ID) {
		// Issue #170: an import's rework is merged only through the import
		// page, once a verification of it passed.
		s.setFlash(w, r, "error", "The project is still being imported: merge from the import page once the rework is verified.")
		s.redirect(w, r, importURL(p.ID))
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Merging needs confirmation: use the Merge button on the Branches tab.")
		return
	}
	branch, ok := postedBranch(r)
	if !ok {
		s.errorPage(w, r, http.StatusUnprocessableEntity, "Only Copperforge branches (agentflow/…) can be merged.")
		return
	}
	if s.refuseWizardBranch(w, r, p.ID, branch) {
		return
	}
	// A running run may still commit to its branch; merge it once it ends.
	var runID int64
	if _, err := fmt.Sscanf(branch, "agentflow/run-%d", &runID); err == nil && runID > 0 {
		if run, err := s.store.GetRun(r.Context(), runID); err == nil && run.Active() {
			s.setFlash(w, r, "warn", fmt.Sprintf("Run #%d is still active; merge %s when it has finished.", runID, branch))
			s.redirect(w, r, back)
			return
		}
	}
	res, err := s.repos.MergeBranch(r.Context(), p.ID, branch, "")
	var conflict *gitrepo.ConflictError
	switch {
	case errors.Is(err, gitrepo.ErrAlreadyMerged):
		s.setFlash(w, r, "ok", branch+" is already merged into "+p.DefaultBranch+".")
	case errors.Is(err, gitrepo.ErrBranchNotFound):
		s.setFlash(w, r, "error", "Branch "+branch+" does not exist.")
	case errors.As(err, &conflict):
		s.setFlash(w, r, "error", "Could not merge "+branch+": "+conflict.Error()+". Resolve it in a new run or outside Copperforge.")
	case errors.Is(err, gitrepo.ErrBusy):
		s.setFlash(w, r, "warn", "The repository is busy; try again in a moment.")
	case err != nil:
		s.setFlash(w, r, "error", "Merging "+branch+" failed: "+err.Error())
	default:
		how := "Merged"
		if res.FastForward {
			how = "Fast-forwarded"
		}
		msg := how + " " + branch + " into " + p.DefaultBranch + "."
		if p.RepoURL != "" {
			msg += " The merge is only in Copperforge's copy until you push " + p.DefaultBranch + "."
		}
		if note := s.afterMerge(r.Context(), p.ID, branch, branch); note != "" {
			msg += " " + note
		}
		kind := "ok"
		if res.Warning != "" {
			kind, msg = "warn", msg+" Warning: "+res.Warning
		}
		s.setFlash(w, r, kind, msg)
	}
	s.redirect(w, r, back)
}

func (s *Server) handleBranchPush(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Pushing needs confirmation: use the Push button on the Branches tab.")
		return
	}
	back := "/projects/" + itoa64(p.ID) + "/branches"
	res, err := s.repos.PushDefault(r.Context(), p.ID)
	var conflict *gitrepo.ConflictError
	switch {
	case errors.Is(err, gitrepo.ErrNothingToPush):
		s.setFlash(w, r, "ok", "The remote already has every commit of "+p.DefaultBranch+".")
	case errors.Is(err, gitrepo.ErrPushNotAllowed), errors.Is(err, gitrepo.ErrNoRemote):
		s.setFlash(w, r, "error", "Push refused: "+err.Error()+".")
	case errors.As(err, &conflict):
		s.setFlash(w, r, "error", "The remote's "+p.DefaultBranch+" has new commits that conflict with the local merges ("+conflict.Error()+"). Nothing was pushed.")
	case err != nil:
		s.setFlash(w, r, "error", "Push failed: "+err.Error())
	default:
		msg := "Pushed " + p.DefaultBranch + " to the remote."
		if res.Changed {
			msg = "Merged the remote's new commits, then pushed " + p.DefaultBranch + " to the remote."
		}
		s.setFlash(w, r, "ok", msg)
	}
	s.redirect(w, r, back)
}

// handleBranchRevert undoes a commit of the default branch with a new commit
// on Copperforge's copy of it (issue #100), after the person confirmed. It
// never pushes.
func (s *Server) handleBranchRevert(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		s.errorPage(w, r, http.StatusBadRequest, "Reverting needs confirmation: use the Revert button on the Branches tab.")
		return
	}
	back := "/projects/" + itoa64(p.ID) + "/branches"
	commit := strings.TrimSpace(r.PostFormValue("commit"))
	res, err := s.repos.RevertCommit(r.Context(), p.ID, commit)
	var conflict *gitrepo.ConflictError
	sh := commit[:min(len(commit), 10)]
	switch {
	case errors.Is(err, gitrepo.ErrNotCommitID), errors.Is(err, gitrepo.ErrNotOnBranch):
		s.setFlash(w, r, "error", "Commit "+sh+" is not on "+p.DefaultBranch+"; nothing was reverted.")
	case errors.Is(err, gitrepo.ErrRootCommit), errors.Is(err, gitrepo.ErrNothingToRevert):
		s.setFlash(w, r, "warn", "Nothing was reverted: "+err.Error()+".")
	case errors.As(err, &conflict):
		s.setFlash(w, r, "error", "Could not revert "+sh+": files it changed were changed again later ("+
			strings.TrimSuffix(conflict.Error(), "; nothing was merged")+"). Nothing was reverted.")
	case errors.Is(err, gitrepo.ErrBusy):
		s.setFlash(w, r, "warn", "The repository is busy; try again in a moment.")
	case err != nil:
		s.setFlash(w, r, "error", "Reverting "+sh+" failed: "+err.Error())
	default:
		msg := "Reverted " + sh + " on " + p.DefaultBranch + " with commit " + res.Commit[:10] + "."
		if p.RepoURL != "" {
			msg += " The revert is only in Copperforge's copy until you push " + p.DefaultBranch + "."
		}
		if note := s.afterMerge(r.Context(), p.ID, "the revert of "+sh, ""); note != "" {
			msg += " " + note
		}
		kind := "ok"
		if res.Warning != "" {
			kind, msg = "warn", msg+" Warning: "+res.Warning
		}
		s.setFlash(w, r, kind, msg)
	}
	s.redirect(w, r, back)
}
