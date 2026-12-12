package gitrepo

import (
	"context"
	"errors"
	"fmt"
)

// Promote merges a project's dev branch into its prod branch for a
// person's confirmed request (issue #111), pushing prod when the project
// allows pushing and has a remote. Besides Push, PushDefault and CommitProd this
// is the only remote write a person starts, and like them it is never called automatically.
func (r *Recorder) Promote(ctx context.Context, projectID int64, prod string) (PromoteResult, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return PromoteResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.Promote(tctx, proj, prod, true)
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	switch {
	case errors.Is(err, ErrNothingToPromote), errors.Is(err, ErrNoDevCommit):
	case err != nil:
		_ = r.store.AddProjectEvent(bg, proj.ID, "warn", "git.promote_failed",
			fmt.Sprintf("Promoting %s to %s failed: %s", proj.DefaultBranch, prod, err))
	default:
		how := "merged into"
		switch {
		case res.Created:
			how = "promoted to a new"
		case res.FastForward:
			how = "fast-forwarded into"
		}
		msg := fmt.Sprintf("%s %s %s (%s)", proj.DefaultBranch, how, prod, short(res.Commit))
		switch {
		case res.Pushed:
			msg += "; pushed to the remote (confirmed by a person)"
		case proj.Remote.URL != "" && !proj.AllowPush:
			msg += "; not pushed (pushing is off)"
		}
		_ = r.store.AddProjectEvent(bg, proj.ID, "info", "git.promoted", msg)
		if res.Warning != "" {
			_ = r.store.AddProjectEvent(bg, proj.ID, "warn", "git.promote_warning", res.Warning)
		}
	}
	return res, err
}

// ProdStatus compares a project's dev and prod branches (no network, no
// waiting for the lock).
func (r *Recorder) ProdStatus(ctx context.Context, projectID int64, prod string) (ProdStatus, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return ProdStatus{}, err
	}
	return r.repos.ProdStatus(proj, prod)
}

// ProdStatusWait is ProdStatus waiting for the repository lock.
func (r *Recorder) ProdStatusWait(ctx context.Context, projectID int64, prod string) (ProdStatus, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return ProdStatus{}, err
	}
	return r.repos.ProdStatusWait(proj, prod)
}
