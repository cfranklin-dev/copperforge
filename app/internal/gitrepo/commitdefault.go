package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
)

// ErrNoProdBranch is returned for an upload to a prod branch that does not
// exist yet: the first promotion creates it.
var ErrNoProdBranch = errors.New("the prod branch does not exist yet")

// CommitDefault writes files on the project's local default branch with a
// new commit (issue #143: the compose files compiled from a container
// template; issue #172: files uploaded to dev). It fetches first (a failed
// fetch is only a warning), builds on the same tip a merge would, and never
// pushes. Files whose content is already there make no commit (Changed
// false).
func (m *Manager) CommitDefault(ctx context.Context, p Project, changes []Change, msg string) (MergeResult, error) {
	return m.commitFiles(ctx, p, p.DefaultBranch, changes, msg, false)
}

// CommitProd is CommitDefault for the prod branch (issue #172), which must
// exist (ErrNoProdBranch). It builds on the tip Promote would. When pushProd
// is set (only for a person's confirmed request) and the project allows
// pushing, it pushes prod afterwards like Promote, never forced; a failed
// push is a warning.
func (m *Manager) CommitProd(ctx context.Context, p Project, prod string, changes []Change, msg string, pushProd bool) (MergeResult, error) {
	if err := ValidProdBranch(prod, p.DefaultBranch); err != nil {
		return MergeResult{Target: prod}, err
	}
	return m.commitFiles(ctx, p, prod, changes, msg, pushProd)
}

// commitFiles commits changes to the local dev (default) or prod branch.
func (m *Manager) commitFiles(ctx context.Context, p Project, branch string, changes []Change, msg string, pushAfter bool) (MergeResult, error) {
	res := MergeResult{Target: branch}
	for i, c := range changes {
		clean, err := CleanPath(c.Path)
		if err != nil {
			return res, err
		}
		changes[i].Path = clean
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	prod := branch != p.DefaultBranch
	p.DefaultBranch = branch // the helpers below work on the target branch
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()
	warning, reached := fetch(ctx, repo, p, a)
	if !prod || !reached { // a remote without prod is fine, as in Promote
		res.Warning = warning
	}
	before, err := m.localTip(repo, p)
	if err != nil {
		return res, err
	}
	ours := before
	if !prod || p.Remote.URL != "" { // targetTip would start a missing local branch
		if ours, err = m.targetTip(repo, p); err != nil {
			return res, fmt.Errorf("prepare %s: %w", branch, err)
		}
	}
	if prod && ours.IsZero() {
		return res, ErrNoProdBranch
	}
	if ours.IsZero() && !reached {
		// A commit without the remote's history would be dropped by the
		// next successful fetch (targetTip).
		return res, errors.New(warning)
	}
	local := plumbing.NewBranchReferenceName(branch)
	restore := func() {
		if !before.IsZero() && before != ours {
			_ = repo.Storer.SetReference(plumbing.NewHashReference(local, before))
		}
	}
	var tree plumbing.Hash
	var parents []plumbing.Hash
	if !ours.IsZero() {
		c, err := repo.CommitObject(ours)
		if err != nil {
			restore()
			return res, err
		}
		tree, parents = c.TreeHash, []plumbing.Hash{ours}
	}
	newTree := tree
	for _, c := range changes {
		var blob *plumbing.Hash
		if !c.Deleted {
			h, err := writeBlob(repo, c.Content)
			if err != nil {
				restore()
				return res, err
			}
			blob = &h
		}
		if newTree, err = editTree(repo, newTree, strings.Split(c.Path, "/"), blob); err != nil {
			restore()
			return res, fmt.Errorf("build tree: %w", err)
		}
	}
	if newTree == tree && !ours.IsZero() {
		restore()
		res.Commit = ours.String()
		return res, nil
	}
	if newTree.IsZero() {
		if newTree, err = writeTree(repo, nil); err != nil {
			restore()
			return res, err
		}
	}
	head, err := m.writeCommit(repo, newTree, parents, msg)
	if err != nil {
		restore()
		return res, err
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(local, head)); err != nil {
		return res, err
	}
	res.Commit, res.Changed = head.String(), true
	if pushAfter && p.AllowPush && p.Remote.URL != "" {
		if w := push(ctx, repo, p.Remote.URL, local, a); w != "" {
			res.Warning = strings.TrimSpace(res.Warning + "\n" + w)
		} else {
			res.Pushed = true
			_ = repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewRemoteReferenceName(remoteName, branch), head))
		}
	}
	return res, nil
}

// CommitDefault commits files to the project's local default branch for a
// person's request (Manager.CommitDefault) and logs it. It never pushes.
func (r *Recorder) CommitDefault(ctx context.Context, projectID int64, changes []Change, msg, what string) (MergeResult, error) {
	return r.commitFiles(ctx, projectID, what, func(ctx context.Context, p Project) (MergeResult, error) {
		return r.repos.CommitDefault(ctx, p, changes, msg)
	})
}

// CommitProd commits files a person uploaded to the prod branch and pushes
// it when the project allows pushing (issue #172): like Promote, only for a
// confirmed request, never automatically.
func (r *Recorder) CommitProd(ctx context.Context, projectID int64, prod string, changes []Change, msg, what string) (MergeResult, error) {
	return r.commitFiles(ctx, projectID, what, func(ctx context.Context, p Project) (MergeResult, error) {
		return r.repos.CommitProd(ctx, p, prod, changes, msg, true)
	})
}

// commitFiles runs commit with the repository timeout, pins a learned host
// key and logs the outcome.
func (r *Recorder) commitFiles(ctx context.Context, projectID int64, what string, commit func(context.Context, Project) (MergeResult, error)) (MergeResult, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return MergeResult{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	res, err := commit(tctx, proj)
	bg := context.WithoutCancel(ctx)
	r.PinHostKey(bg, proj.ID, res.HostKey)
	switch {
	case err != nil && !errors.Is(err, context.Canceled):
		_ = r.store.AddProjectEvent(bg, proj.ID, "warn", "git.commit_failed",
			fmt.Sprintf("Committing %s to %s failed: %s", what, res.Target, err))
	case err == nil && res.Changed:
		note := pushNote(proj)
		if res.Pushed {
			note = "; pushed to the remote (confirmed by a person)"
		}
		_ = r.store.AddProjectEvent(bg, proj.ID, "info", "git.committed",
			fmt.Sprintf("Committed %s to %s (%s)%s", what, res.Target, short(res.Commit), note))
	}
	return res, err
}
