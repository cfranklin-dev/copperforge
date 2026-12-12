package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Reverting commits (issue #100): a revert undoes one commit of the default
// branch with a new commit on the local default branch, like git revert. It
// is the same file-level three-way merge as MergeBranch (base: the reverted
// commit, theirs: its first parent, ours: the branch tip), so a path that
// changed again since the reverted commit is a conflict and nothing is
// written. It never pushes and never rewrites history.

// RecentLimit is how many commits of the default branch the Branches tab
// lists for reverting.
const RecentLimit = 15

// RecentCommit is one commit on the default branch's first-parent history.
type RecentCommit struct {
	Hash    string
	Subject string
	Author  string
	When    time.Time
	Merge   bool // reverting it undoes everything it brought in (relative to its first parent)
	Root    bool // the first commit; it cannot be reverted
}

// fullHash is a full commit ID; reverts name the commit exactly.
var fullHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

// ErrNotOnBranch is returned for a commit the default branch does not contain.
var ErrNotOnBranch = errors.New("the commit is not on the default branch")

// ErrRootCommit is returned when asked to revert the first commit.
var ErrRootCommit = errors.New("the first commit of the branch cannot be reverted")

// ErrNothingToRevert is returned when the branch already lacks the commit's
// changes (for example it was reverted before).
var ErrNothingToRevert = errors.New("the default branch already lacks this commit's changes")

// RevertMessage is the message of a revert commit, in git's format.
func RevertMessage(c *object.Commit) string {
	return fmt.Sprintf("Revert %q\n\nThis reverts commit %s.\n", firstLine(c.Message), c.Hash)
}

// recentCommits returns up to n commits of tip's first-parent history.
func recentCommits(repo *git.Repository, tip plumbing.Hash, n int) ([]RecentCommit, error) {
	var out []RecentCommit
	h := tip
	for !h.IsZero() && len(out) < n {
		c, err := repo.CommitObject(h)
		if err != nil {
			return out, err
		}
		out = append(out, RecentCommit{
			Hash: c.Hash.String(), Subject: firstLine(c.Message), Author: c.Author.Name, When: c.Committer.When,
			Merge: len(c.ParentHashes) > 1, Root: len(c.ParentHashes) == 0,
		})
		if len(c.ParentHashes) == 0 {
			break
		}
		h = c.ParentHashes[0]
	}
	return out, nil
}

// RevertCommit undoes commit (a full hash) on the project's local default
// branch with a new commit, and returns it in MergeResult.Commit. It fetches
// first (a failed fetch is only a warning), builds on the same tip a merge
// would, and never pushes.
func (m *Manager) RevertCommit(ctx context.Context, p Project, commit string) (MergeResult, error) {
	res := MergeResult{Target: p.DefaultBranch}
	commit = strings.ToLower(strings.TrimSpace(commit))
	if !fullHash.MatchString(commit) {
		return res, ErrNotCommitID
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	a := newAuthState(p.Remote)
	defer func() { res.HostKey = a.learned }()
	res.Warning, _ = fetch(ctx, repo, p, a)

	before, err := m.localTip(repo, p)
	if err != nil {
		return res, err
	}
	ours, err := m.targetTip(repo, p)
	if err != nil {
		return res, fmt.Errorf("prepare %s: %w", p.DefaultBranch, err)
	}
	local := plumbing.NewBranchReferenceName(p.DefaultBranch)
	restore := func() {
		// Undo a fast-forward or origin merge targetTip made.
		if !before.IsZero() && before != ours {
			_ = repo.Storer.SetReference(plumbing.NewHashReference(local, before))
		}
	}
	target := plumbing.NewHash(commit)
	if ours.IsZero() {
		return res, ErrNotOnBranch
	}
	if on, err := isAncestor(repo, target, ours); err != nil || !on {
		restore()
		if err != nil && !errors.Is(err, plumbing.ErrObjectNotFound) {
			return res, err
		}
		return res, ErrNotOnBranch
	}
	c, err := repo.CommitObject(target)
	if err != nil {
		restore()
		return res, err
	}
	if len(c.ParentHashes) == 0 {
		restore()
		return res, ErrRootCommit
	}
	parent, err := repo.CommitObject(c.ParentHashes[0])
	if err != nil {
		restore()
		return res, err
	}
	tip, err := repo.CommitObject(ours)
	if err != nil {
		restore()
		return res, err
	}
	base, err := c.Tree()
	if err != nil {
		restore()
		return res, err
	}
	tree, err := m.mergeTrees(repo, base, tip, parent)
	if err != nil {
		restore()
		return res, err
	}
	if tree == tip.TreeHash {
		restore()
		return res, ErrNothingToRevert
	}
	head, err := m.writeCommit(repo, tree, []plumbing.Hash{ours}, RevertMessage(c))
	if err != nil {
		restore()
		return res, err
	}
	if err := repo.Storer.SetReference(plumbing.NewHashReference(local, head)); err != nil {
		return res, err
	}
	res.Commit, res.Changed = head.String(), true
	return res, nil
}
