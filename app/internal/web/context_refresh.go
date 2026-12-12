package web

import (
	"context"
	"errors"
	"fmt"

	"copperforge/internal/analyze"
	"copperforge/internal/gitrepo"
	"copperforge/internal/store"
)

// Context refresh after merges (issue #78): whenever something is merged
// into a project's default branch, by a merge step or on the Branches tab,
// the project context is recalculated from the merged branch, and the
// project's queued runs wait until that analysis is over (store.ClaimNextRun
// skips projects with a running analysis), so later work sees the new code.
// A failed analysis keeps the old context and releases the queue.

// mergeRefresher is the engine's Merger: the Recorder's merge, followed by a
// context refresh and a docs run (issue #105) when the step really merged
// something.
type mergeRefresher struct{ s *Server }

// MergeRun implements engine.Merger.
func (m mergeRefresher) MergeRun(ctx context.Context, runID int64, message string) (string, error) {
	out, err := m.s.repos.MergeRun(ctx, runID, message)
	if err != nil {
		return out, err
	}
	run, err := m.s.store.GetRun(ctx, runID)
	if err != nil || run.MergeCommit == "" { // nothing merged: no branch yet, or already merged
		return out, nil
	}
	if note := m.s.afterMerge(ctx, run.ProjectID, fmt.Sprintf("run #%d", runID), gitrepo.RunBranch(runID)); note != "" {
		out += "\n\n" + note
	}
	return out, nil
}

// refreshContextAfterMerge starts the analysis that recalculates a project's
// context after a merge described by what, and returns a note for the step
// output or flash ("" when nothing was started). It never fails the merge.
func (s *Server) refreshContextAfterMerge(ctx context.Context, projectID int64, what string) string {
	bg := context.WithoutCancel(ctx)
	p, err := s.store.GetProject(bg, projectID)
	if err != nil {
		s.log.Error("context refresh: load project", "project", projectID, "err", err)
		return ""
	}
	if key, _ := s.APIKey(bg); key == "" {
		_ = s.store.AddProjectEvent(bg, projectID, "warn", "project.analysis_skipped",
			fmt.Sprintf("The context of project %q was not recalculated after the merge of %s: no API key is set", p.Name, what))
		return ""
	}
	switch err := s.startAnalysis(bg, projectID, true); {
	case errors.Is(err, store.ErrConflict):
		return "An analysis of this project is already running; the project context is not recalculated again for this merge."
	case err != nil:
		s.log.Error("context refresh: start analysis", "project", projectID, "err", err)
		return ""
	}
	_ = s.store.AddProjectEvent(bg, projectID, "info", "project.analysis_started",
		fmt.Sprintf("%s is recalculating the context of project %q after the merge of %s", analyze.ModelName, p.Name, what))
	return analyze.ModelName + " is recalculating the project context from the merged branch; queued runs of this project start when it is done."
}
