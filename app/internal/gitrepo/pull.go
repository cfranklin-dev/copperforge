package gitrepo

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-git/go-git/v5/plumbing"
)

// PullResult is what Pull did to a local branch.
type PullResult struct {
	Branch  string
	Before  string // the local tip before ("" = the branch did not exist)
	After   string // the local tip after
	Changed bool   // the local branch moved
	Merged  bool   // local and remote had diverged and a merge commit joined them
	Pushed  bool   // that merge commit was pushed back
	Warning string // a failed push of the merge commit (the branch still moved)
	HostKey string
}

// ErrUnrelatedHistory is returned when a local branch and its remote
// counterpart share no commit. Pull never resets a branch to the remote's.
var ErrUnrelatedHistory = errors.New("the local and remote branches have no history in common")

// Pull brings commits pushed to the remote's branch into Copperforge's copy
// of it (issue #141, automatic sync). It fast-forwards when it can; when
// both sides have new commits it writes a merge commit, which it pushes back
// (never forced) when the project allows pushing. A conflict, conflict
// markers or unrelated histories change nothing and return an error. Unlike
// targetTip it never resets a branch, because nobody confirms this.
func (m *Manager) Pull(ctx context.Context, p Project, branch string) (PullResult, error) {
	res := PullResult{Branch: branch}
	if p.Remote.URL == "" {
		return res, ErrNoRemote
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()
	pp := p
	pp.DefaultBranch = branch
	if w, reached := fetch(ctx, repo, pp, a); !reached {
		return res, errors.New(w)
	}
	local := plumbing.NewBranchReferenceName(branch)
	lh, err := m.localTip(repo, pp)
	if err != nil {
		return res, err
	}
	var oh plumbing.Hash
	if ref, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, branch), true); err == nil {
		oh = ref.Hash()
	} else if !errors.Is(err, plumbing.ErrReferenceNotFound) {
		return res, err
	}
	if !lh.IsZero() {
		res.Before = lh.String()
	}
	res.After = res.Before
	if oh.IsZero() {
		return res, nil // the remote has no such branch
	}
	head := oh
	if !lh.IsZero() {
		if done, err := isAncestor(repo, oh, lh); err != nil || done {
			return res, err // nothing new on the remote
		}
		ff, err := isAncestor(repo, lh, oh)
		if err != nil {
			return res, err
		}
		if !ff {
			related, err := haveCommonHistory(repo, lh, oh)
			if err != nil {
				return res, err
			}
			if !related {
				return res, ErrUnrelatedHistory
			}
			if head, err = m.mergeCommits(repo, lh, oh, fmt.Sprintf("Merge %s/%s into %s", remoteName, branch, branch)); err != nil {
				return res, err
			}
			if marked, err := markerPaths(repo, lh, head); err != nil {
				return res, err
			} else if len(marked) > 0 {
				return res, &MarkerError{Paths: marked}
			}
			res.Merged = true
		}
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(local, head)); err != nil {
		return res, err
	}
	res.After, res.Changed = head.String(), true
	if res.Merged && p.AllowPush {
		if w := push(ctx, repo, p.Remote.URL, local, a); w != "" {
			res.Warning = w
		} else {
			res.Pushed = true
			_ = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewRemoteReferenceName(remoteName, branch), head))
		}
	}
	return res, nil
}

// Pull is Manager.Pull for a stored project, with the repository timeout,
// host key pinning and an event on the project's log.
func (r *Recorder) Pull(ctx context.Context, projectID int64, branch string) (PullResult, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return PullResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := r.repos.Pull(tctx, proj, branch)
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	switch {
	case err != nil:
		_ = r.store.AddProjectEvent(bg, proj.ID, "warn", "git.pull_failed",
			fmt.Sprintf("Automatic sync could not pull %s from the remote, so nothing was deployed: %s", branch, err))
	case res.Changed:
		msg := fmt.Sprintf("Pulled %s from the remote: %s", branch, short(res.After))
		if res.Merged {
			msg += " (a merge commit joined local and remote commits"
			if res.Pushed {
				msg += "; pushed back"
			}
			msg += ")"
		}
		if res.Warning != "" {
			msg += "; pushing the merge commit failed: " + res.Warning
		}
		_ = r.store.AddProjectEvent(bg, proj.ID, "info", "git.pulled", msg)
	}
	return res, err
}
