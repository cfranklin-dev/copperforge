package gitrepo

import (
	"context"
	"errors"
	"fmt"

	"copperforge/internal/store"
)

// Branch merging through the Recorder (issue #35): it loads the project's
// credentials, applies the repository timeout, pins learned host keys and
// logs to the project's activity log.

// MergeMessage is the default merge commit message.
func MergeMessage(branch, target string) string {
	return fmt.Sprintf("Merge branch '%s' into %s", branch, target)
}

// Branches lists a project's unmerged Copperforge branches.
func (r *Recorder) Branches(ctx context.Context, projectID int64) (BranchList, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return BranchList{}, err
	}
	return r.repos.Branches(proj)
}

// MergeBranch merges an Copperforge branch into the project's local default
// branch for a person's request. msg "" uses MergeMessage. It never pushes.
func (r *Recorder) MergeBranch(ctx context.Context, projectID int64, branch, msg string) (MergeResult, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return MergeResult{}, err
	}
	if msg == "" {
		msg = MergeMessage(branch, proj.DefaultBranch)
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.MergeBranch(tctx, proj, branch, msg)
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	switch {
	case errors.Is(err, ErrAlreadyMerged), errors.Is(err, ErrBranchNotFound):
	case err != nil:
		_ = r.store.AddProjectEvent(bg, proj.ID, "warn", "git.merge_failed",
			fmt.Sprintf("Merging %s into %s failed: %s", branch, proj.DefaultBranch, err))
	default:
		how := "merged"
		if res.FastForward {
			how = "fast-forwarded"
		}
		_ = r.store.AddProjectEvent(bg, proj.ID, "info", "git.merged",
			fmt.Sprintf("%s %s into %s (%s)%s", branch, how, proj.DefaultBranch, short(res.Commit), pushNote(proj)))
	}
	return res, err
}

// RevertCommit undoes a commit of the project's default branch with a new
// commit on the local default branch for a person's request (issue #100).
// It never pushes.
func (r *Recorder) RevertCommit(ctx context.Context, projectID int64, commit string) (MergeResult, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return MergeResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.RevertCommit(tctx, proj, commit)
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	switch {
	case errors.Is(err, ErrNotCommitID), errors.Is(err, ErrNotOnBranch), errors.Is(err, ErrNothingToRevert), errors.Is(err, ErrRootCommit):
	case err != nil:
		_ = r.store.AddProjectEvent(bg, proj.ID, "warn", "git.revert_failed",
			fmt.Sprintf("Reverting %s on %s failed: %s", short(commit), proj.DefaultBranch, err))
	default:
		_ = r.store.AddProjectEvent(bg, proj.ID, "info", "git.reverted",
			fmt.Sprintf("Reverted %s on %s with %s%s", short(commit), proj.DefaultBranch, short(res.Commit), pushNote(proj)))
	}
	return res, err
}

// Conflicts reports why branch cannot be merged into the project's default
// branch (issue #102). It only reads.
func (r *Recorder) Conflicts(ctx context.Context, projectID int64, branch string) (ConflictReport, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return ConflictReport{}, err
	}
	return r.repos.Conflicts(proj, branch)
}

// PrepareResolution writes the merge commit with conflict markers that a
// resolver run starts from (issue #102). It never pushes.
func (r *Recorder) PrepareResolution(ctx context.Context, projectID int64, branch string) (Resolution, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return Resolution{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	return r.repos.PrepareResolution(tctx, proj, branch)
}

func pushNote(p Project) string {
	if p.Remote.URL == "" {
		return ""
	}
	return "; not pushed"
}

// MergeRun merges a run's own branch for a merge step and returns a summary
// for the step output. A run without a branch yet, or one already merged,
// succeeds with a note; conflicts and other problems are errors.
func (r *Recorder) MergeRun(ctx context.Context, runID int64, message string) (string, error) {
	run, err := r.store.GetRun(ctx, runID)
	if err != nil {
		return "", err
	}
	branch := RunBranch(run.ID)
	_, proj, err := r.LoadProject(ctx, run.ProjectID)
	if err != nil {
		return "", err
	}
	res, err := r.MergeBranch(ctx, run.ProjectID, branch, message)
	switch {
	case errors.Is(err, ErrBranchNotFound):
		return fmt.Sprintf("Nothing to merge: %s has no commits yet (add a commit step before the merge step).", branch), nil
	case errors.Is(err, ErrAlreadyMerged):
		return fmt.Sprintf("%s is already merged into %s.", branch, proj.DefaultBranch), nil
	case err != nil:
		return "", err
	}
	if err := r.store.SetRunMergeCommit(context.WithoutCancel(ctx), run.ID, res.Commit); err != nil {
		return "", fmt.Errorf("record merge commit: %w", err)
	}
	if err := r.store.AddTicketCommit(context.WithoutCancel(ctx), run, res.Commit, store.TicketCommitMerge); err != nil { // issue #120: bookkeeping only
		r.log.Warn("record ticket commit", "run", run.ID, "err", err)
	}
	how := "Merged"
	if res.FastForward {
		how = "Fast-forwarded"
	}
	out := fmt.Sprintf("%s %s into %s at %s.", how, branch, proj.DefaultBranch, short(res.Commit))
	if proj.Remote.URL != "" {
		out += fmt.Sprintf(" The merge is in Copperforge's copy of the repository only: push %s from the project's Branches tab to publish it.", proj.DefaultBranch)
	}
	if res.Warning != "" {
		out += "\n\nWarning: " + res.Warning
	}
	return out, nil
}

// PushDefault pushes the project's local default branch after a person
// confirmed it on the Branches tab (issue #35).
func (r *Recorder) PushDefault(ctx context.Context, projectID int64) (MergeResult, error) {
	return r.pushDefault(ctx, projectID, "confirmed by a person")
}

// AutoPushDefault pushes the default branch after it changed, for a project
// with automatic sync on (issue #141). Like PushDefault it is never forced.
func (r *Recorder) AutoPushDefault(ctx context.Context, projectID int64) (MergeResult, error) {
	return r.pushDefault(ctx, projectID, "automatic sync")
}

func (r *Recorder) pushDefault(ctx context.Context, projectID int64, how string) (MergeResult, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return MergeResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.PushDefault(tctx, proj)
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	switch {
	case errors.Is(err, ErrNothingToPush):
	case err != nil:
		_ = r.store.AddProjectEvent(bg, proj.ID, "error", "git.push_failed",
			fmt.Sprintf("Pushing %s failed: %s", proj.DefaultBranch, err))
	default:
		_ = r.store.AddProjectEvent(bg, proj.ID, "info", "git.pushed",
			fmt.Sprintf("%s pushed to the remote at %s (%s)", proj.DefaultBranch, short(res.Commit), how))
	}
	return res, err
}
