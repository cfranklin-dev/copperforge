package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// latestSavedRun returns the project's newest succeeded run that was saved
// to a branch, or nil. It is what the Download button serves (issue #33).
func (s *Server) latestSavedRun(ctx context.Context, projectID int64) (*store.Run, error) {
	runs, err := s.store.ListRuns(ctx, store.RunFilter{ProjectID: projectID, Status: store.RunSucceeded, Limit: 50})
	if err != nil {
		return nil, err
	}
	for i := range runs {
		if runs[i].GitBranch != "" {
			return &runs[i], nil
		}
	}
	return nil, nil
}

// handleProjectDownload serves the files of the project's repository as a
// zip (issue #33): ?run=N a saved run's branch, ?ref=base the default
// branch, and neither the latest succeeded run's branch, falling back to
// the default branch. It never fetches, so a remote's default branch is as
// of the last fetch.
func (s *Server) handleProjectDownload(w http.ResponseWriter, r *http.Request) {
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
	q := r.URL.Query()
	var run *store.Run
	switch {
	case q.Get("run") != "":
		n, err := strconv.ParseInt(q.Get("run"), 10, 64)
		if err != nil {
			s.notFound(w, r)
			return
		}
		got, err := s.store.GetRun(ctx, n)
		if errors.Is(err, store.ErrNotFound) || (err == nil && got.ProjectID != p.ID) {
			s.notFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		if got.GitBranch == "" {
			s.errorPage(w, r, http.StatusNotFound, fmt.Sprintf("Run #%d was not saved to the repository, so there is nothing to download.", n))
			return
		}
		run = &got
	case q.Get("ref") == "base":
	default:
		if run, err = s.latestSavedRun(ctx, p.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	branch, what := "", "branch "+p.DefaultBranch
	if run != nil {
		branch, what = run.GitBranch, fmt.Sprintf("run #%d (%s)", run.ID, run.GitBranch)
	}
	ref := branch
	if ref == "" {
		ref = p.DefaultBranch
	}
	name := gitrepo.ArchiveName(p.Name, ref)
	a, err := s.repos.Manager().Archive(ctx, gitrepo.ProjectRepo(p, store.ProjectSecrets{}), branch, name)
	switch {
	case errors.Is(err, gitrepo.ErrNothingToDownload):
		s.errorPage(w, r, http.StatusNotFound, "There is nothing to download for "+what+" yet. "+
			"Use Check connection (or Prepare repository) on the Git configuration tab, or finish a run first.")
		return
	case errors.Is(err, gitrepo.ErrBusy):
		w.Header().Set("Retry-After", "5")
		s.errorPage(w, r, http.StatusServiceUnavailable, "The repository is busy saving or fetching. Try again in a moment.")
		return
	case errors.Is(err, gitrepo.ErrArchiveTooLarge):
		s.errorPage(w, r, http.StatusRequestEntityTooLarge, err.Error()+". Clone the repository instead.")
		return
	case err != nil:
		s.serverError(w, r, err)
		return
	}
	_ = s.store.AddProjectEvent(context.WithoutCancel(ctx), p.ID, "info", "git.download",
		fmt.Sprintf("Downloaded %s at %s as a zip", what, shortSHA(a.Commit)))
	h := w.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+name+"-"+a.Commit[:7]+`.zip"`)
	h.Set("Content-Length", strconv.Itoa(len(a.Data)))
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(a.Data)
}
