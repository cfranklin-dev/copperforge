package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// Prod conflicts (issue #166). When Promote stops because the prod branch
// has changes of its own that conflict with dev, the Dev and prod card
// offers two ways out, both on the dev side: resolving by hand on the
// prod conflict page (a choice per file: dev's version, prod's, or an
// edited merge), or a run of the internal resolver workflow, as for a run
// branch (issue #102). Either merges prod into dev, after which Promote
// is a fast-forward; prod itself still moves only by a confirmed Promote,
// which neither path starts.

// prodConflictView is the prod conflict page.
type prodConflictView struct {
	Project store.Project
	Prod    string
	Report  gitrepo.ConflictReport
	ProdLog []string // prod's commit subjects since the split, newest first
	State   string   // "conflict", "clean", "busy" or "error"
	Error   string
	// Picks and Texts hold a refused form's entries, by file path.
	Picks map[string]string
	Texts map[string]string
	Bad   string // why the form was refused
}

// Pick returns the side chosen for a file in a refused form.
func (v prodConflictView) Pick(path string) string { return v.Picks[path] }

// Text returns a file's text for the edit box: the refused form's, else
// the line-by-line merge with markers.
func (v prodConflictView) Text(f gitrepo.ConflictFile) string {
	if t, ok := v.Texts[f.Path]; ok {
		return t
	}
	return f.Merged
}

// prodConflictPaths lists the files that stop prod from merging into dev,
// for the Dev and prod card. The string is why they could not be read (a
// busy repository is not an error: the next page load shows them).
func (s *Server) prodConflictPaths(ctx context.Context, projectID int64, prod string) ([]string, string) {
	rep, err := s.repos.ProdConflicts(ctx, projectID, prod)
	switch {
	case errors.Is(err, gitrepo.ErrNoConflict), errors.Is(err, gitrepo.ErrBusy):
		return nil, ""
	case err != nil:
		return nil, err.Error()
	}
	out := make([]string, 0, len(rep.Files))
	for _, f := range rep.Files {
		out = append(out, f.Path)
	}
	return out, ""
}

// loadProdConflict reads the project, its prod branch name and the current
// conflict.
func (s *Server) loadProdConflict(w http.ResponseWriter, r *http.Request) (prodConflictView, bool) {
	var v prodConflictView
	id, ok := pathID(r, "id")
	if !ok {
		s.notFound(w, r)
		return v, false
	}
	p, err := s.store.GetProject(r.Context(), id)
	if err != nil {
		s.storeError(w, r, err)
		return v, false
	}
	cfg, err := s.store.GetDeployConfig(r.Context(), p.ID)
	if err != nil {
		s.storeError(w, r, err)
		return v, false
	}
	v.Project, v.Prod = p, cfg.ProdBranch
	v.Report, err = s.repos.ProdConflicts(r.Context(), p.ID, cfg.ProdBranch)
	switch {
	case err == nil:
		v.State = "conflict"
		v.ProdLog, _ = s.repos.Manager().BranchLog(p.ID, cfg.ProdBranch, v.Report.Base, 20)
	case errors.Is(err, gitrepo.ErrNoConflict):
		v.State = "clean"
	case errors.Is(err, gitrepo.ErrBusy):
		v.State = "busy"
	default:
		v.State, v.Error = "error", err.Error()
	}
	return v, true
}

func (s *Server) renderProdConflict(w http.ResponseWriter, r *http.Request, status int, v prodConflictView) {
	s.page(w, r, status, "prod_conflict", "projects", "Prod conflict · "+v.Project.Name, v)
}

// handleProdConflict shows the files prod and dev changed differently,
// each side's diff and the form to resolve them by hand.
func (s *Server) handleProdConflict(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadProdConflict(w, r)
	if !ok {
		return
	}
	s.renderProdConflict(w, r, http.StatusOK, v)
}

// handleProdConflictManual merges prod into dev with each conflicting file
// resolved as the person chose. The form names the dev and prod commits it
// was made for; if either moved, nothing is written.
func (s *Server) handleProdConflictManual(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadProdConflict(w, r)
	if !ok || !s.confirmed(w, r, "Resolving") {
		return
	}
	ctx := r.Context()
	p := v.Project
	self := "/projects/" + itoa64(p.ID) + "/deploy/conflict"
	picks := map[string]gitrepo.Pick{}
	v.Picks, v.Texts = map[string]string{}, map[string]string{}
	n, _ := strconv.Atoi(r.PostFormValue("files"))
	for i := 0; i < n && i < 1000; i++ {
		k := strconv.Itoa(i)
		path := r.PostFormValue("path-" + k)
		pick := gitrepo.Pick{Side: r.PostFormValue("pick-" + k)}
		if pick.Side == gitrepo.PickEdit {
			pick.Text = r.PostFormValue("text-" + k)
		}
		if _, ok := r.PostForm["text-"+k]; ok {
			v.Texts[path] = r.PostFormValue("text-" + k)
		}
		v.Picks[path] = pick.Side
		picks[path] = pick
	}
	res, err := s.repos.ResolveProdByHand(ctx, p.ID, v.Prod, r.PostFormValue("dev"), r.PostFormValue("prod"), picks)
	var marker *gitrepo.MarkerError
	switch {
	case errors.Is(err, gitrepo.ErrNoConflict):
		s.setFlash(w, r, "ok", v.Prod+" merges into "+p.DefaultBranch+" without conflicts now: promote from the Branches tab.")
		s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/branches")
		return
	case errors.Is(err, gitrepo.ErrTipsMoved):
		s.setFlash(w, r, "warn", "Nothing was merged: "+err.Error()+".")
		s.redirect(w, r, self)
		return
	case errors.As(err, &marker):
		v.Bad = "Remove the conflict markers (<<<<<<<, =======, >>>>>>>) from " + strings.Join(marker.Paths, ", ") + ", or keep one side. Nothing was merged."
		s.renderProdConflict(w, r, http.StatusUnprocessableEntity, v)
		return
	case err != nil:
		v.Bad = "Nothing was merged: " + err.Error() + "."
		s.renderProdConflict(w, r, http.StatusUnprocessableEntity, v)
		return
	}
	note, err := s.mergeResolution(ctx, p, v.Prod, res)
	if err != nil {
		s.setFlash(w, r, "error", "Could not merge the resolution into "+p.DefaultBranch+": "+err.Error())
		s.redirect(w, r, self)
		return
	}
	_ = s.store.AddProjectEvent(ctx, p.ID, "info", "git.prod_resolved",
		fmt.Sprintf("%s merged into %s with its conflicts resolved by hand (%s)", v.Prod, p.DefaultBranch, strings.Join(res.AutoMerged, ", ")))
	msg := fmt.Sprintf("Merged %s into %s with the conflicts resolved as you chose. Promoting is now a fast-forward; nothing was promoted yet.", v.Prod, p.DefaultBranch)
	if note != "" {
		msg += " " + note
	}
	s.setFlash(w, r, "ok", msg)
	s.redirect(w, r, "/projects/"+itoa64(p.ID)+"/branches")
}

// handleProdConflictResolve starts a resolver run that merges prod into dev,
// as the Resolve button does for a run branch.
func (s *Server) handleProdConflictResolve(w http.ResponseWriter, r *http.Request) {
	v, ok := s.loadProdConflict(w, r)
	if !ok || !s.confirmed(w, r, "Resolving") {
		return
	}
	ctx := r.Context()
	p := v.Project
	back := "/projects/" + itoa64(p.ID) + "/branches"
	fail := func(kind, msg string) {
		s.setFlash(w, r, kind, msg)
		s.redirect(w, r, back)
	}
	switch v.State {
	case "clean":
		fail("ok", v.Prod+" merges into "+p.DefaultBranch+" without conflicts now: promote it.")
		return
	case "busy":
		fail("warn", "The repository is busy; try again in a moment.")
		return
	case "error":
		fail("error", "Could not read the conflict: "+v.Error)
		return
	}
	res, err := s.repos.PrepareProdResolution(ctx, p.ID, v.Prod)
	switch {
	case errors.Is(err, gitrepo.ErrNoConflict):
		fail("ok", v.Prod+" merges into "+p.DefaultBranch+" without conflicts now: promote it.")
		return
	case err != nil:
		fail("error", "Could not prepare the merge: "+err.Error()+".")
		return
	}
	if len(res.Paths) == 0 {
		s.adoptResolution(w, r, p, v.Prod, res)
		return
	}
	s.startResolverRun(w, r, p, v.Prod, res, v.Report, v.ProdLog)
}
