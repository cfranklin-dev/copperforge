package gitrepo

import (
	"context"
	"errors"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// maxReachWalk bounds the commits Reachable visits per branch (a variable
// for tests).
var maxReachWalk = 20000

// Reach says which commits are in the dev and prod branches' histories
// (issue #120: the portal's change status for tickets).
type Reach struct {
	Dev, Prod  map[string]bool // commit ID -> in that branch
	ProdExists bool            // the prod branch exists (it is created by the first promotion)
}

// Reachable reports which of commits are in the history of the dev branch
// (the local default branch, else origin's) and of the prod branch (local,
// else origin's). It never touches the network and does not wait for the
// repository lock (ErrBusy). A missing repository or branch reaches
// nothing.
func (m *Manager) Reachable(p Project, prod string, commits []string) (Reach, error) {
	rc := Reach{Dev: map[string]bool{}, Prod: map[string]bool{}}
	if len(commits) == 0 {
		return rc, nil
	}
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		return rc, ErrBusy
	}
	defer unlock()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return rc, nil
	}
	if err != nil {
		return rc, err
	}
	tip := func(branch string) (plumbing.Hash, bool) {
		for _, n := range []plumbing.ReferenceName{plumbing.NewBranchReferenceName(branch), plumbing.NewRemoteReferenceName(remoteName, branch)} {
			if ref, err := repo.Reference(n, true); err == nil {
				return ref.Hash(), true
			}
		}
		return plumbing.ZeroHash, false
	}
	if h, ok := tip(p.DefaultBranch); ok {
		if err := reachFrom(repo, h, commits, rc.Dev); err != nil {
			return rc, err
		}
	}
	if prod != "" && prod != p.DefaultBranch {
		if h, ok := tip(prod); ok {
			rc.ProdExists = true
			if err := reachFrom(repo, h, commits, rc.Prod); err != nil {
				return rc, err
			}
		}
	}
	return rc, nil
}

// reachFrom marks in found each of want that is tip or one of its
// ancestors. The walk is breadth-first, so the second parent of a recent
// merge (a run branch merged after the default branch moved on) is reached
// within a few steps, and it does not go past commits older than the
// oldest wanted commit (less a day for clock skew). It visits at most
// maxReachWalk commits. Wanted commits missing from the repository are
// never reached.
func reachFrom(repo *git.Repository, tip plumbing.Hash, want []string, found map[string]bool) error {
	left := map[plumbing.Hash]bool{}
	var cutoff time.Time
	for _, w := range want {
		h := plumbing.NewHash(w)
		c, err := repo.CommitObject(h)
		if err != nil || h.String() != w {
			continue
		}
		left[h] = true
		if when := c.Committer.When; cutoff.IsZero() || when.Before(cutoff) {
			cutoff = when
		}
	}
	if len(left) == 0 {
		return nil
	}
	cutoff = cutoff.Add(-24 * time.Hour)
	queue := []plumbing.Hash{tip}
	seen := map[plumbing.Hash]bool{tip: true}
	for n := 0; len(queue) > 0 && len(left) > 0 && n < maxReachWalk; n++ {
		h := queue[0]
		queue = queue[1:]
		if left[h] {
			found[h.String()] = true
			delete(left, h)
		}
		c, err := repo.CommitObject(h)
		if err != nil {
			continue // a dangling ref or a shallow history: nothing behind it
		}
		if c.Committer.When.Before(cutoff) {
			continue
		}
		for _, ph := range c.ParentHashes {
			if !seen[ph] {
				seen[ph] = true
				queue = append(queue, ph)
			}
		}
	}
	return nil
}

// TicketReach is Reachable for a project, with its deployment settings'
// prod branch.
func (r *Recorder) TicketReach(ctx context.Context, projectID int64, commits []string) (Reach, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return Reach{Dev: map[string]bool{}, Prod: map[string]bool{}}, err
	}
	cfg, err := r.store.GetDeployConfig(ctx, projectID)
	if err != nil {
		return Reach{Dev: map[string]bool{}, Prod: map[string]bool{}}, err
	}
	return r.repos.Reachable(proj, cfg.ProdBranch, commits)
}
