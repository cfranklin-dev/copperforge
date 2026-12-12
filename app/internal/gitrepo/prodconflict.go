package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Prod conflicts (issue #166). Promote refuses when the prod branch has
// changes of its own that conflict with dev. They are resolved on the dev
// side: prod is merged into dev (by the resolver run, or by hand with a
// choice per file), after which promoting is a fast-forward. Prod itself
// is not changed by any of this.

// ErrTipsMoved is returned when dev or prod moved after the person looked
// at the conflict, so their choices may not fit any more.
var ErrTipsMoved = errors.New("dev or prod changed since the conflict was shown; look at it again")

// ProdConflicts reports the files that stop prod from merging into dev,
// with each file's line-by-line merge for editing by hand. Like Conflicts
// it reads only, never fetches and never waits for the lock (ErrBusy).
// ErrNoConflict means Promote merges cleanly (or prod does not exist yet).
func (m *Manager) ProdConflicts(p Project, prod string) (ConflictReport, error) {
	rep := ConflictReport{Branch: prod, Target: p.DefaultBranch}
	if err := ValidProdBranch(prod, p.DefaultBranch); err != nil {
		return rep, err
	}
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		return rep, ErrBusy
	}
	defer unlock()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if errors.Is(err, git.ErrRepositoryNotExists) {
		return rep, ErrNoConflict
	}
	if err != nil {
		return rep, err
	}
	tip := func(branch string) (*object.Commit, error) {
		for _, n := range []plumbing.ReferenceName{plumbing.NewBranchReferenceName(branch), plumbing.NewRemoteReferenceName(remoteName, branch)} {
			if ref, err := repo.Reference(n, true); err == nil {
				return repo.CommitObject(ref.Hash())
			}
		}
		return nil, nil
	}
	dev, err := tip(p.DefaultBranch)
	if err != nil {
		return rep, err
	}
	prd, err := tip(prod)
	if err != nil {
		return rep, err
	}
	if dev == nil || prd == nil {
		return rep, ErrNoConflict
	}
	// Prod still inside dev is a fast-forward for Promote.
	if err := fillReport(repo, &rep, dev, prd, true); err != nil {
		if errors.Is(err, ErrAlreadyMerged) || errors.Is(err, ErrUnrelated) {
			return rep, ErrNoConflict
		}
		return rep, err
	}
	return rep, nil
}

// prodTips fetches and returns the dev and prod tips Promote would use
// (each local branch synced with origin's). The caller holds the lock.
func (m *Manager) prodTips(ctx context.Context, repo *git.Repository, p Project, prod string) (*object.Commit, *object.Commit, error) {
	a := newAuthState(p.Remote)
	_, _ = fetch(ctx, repo, p, a)
	pp := p
	pp.DefaultBranch = prod
	if p.Remote.URL != "" {
		_, _ = fetch(ctx, repo, pp, a)
	}
	dev, err := m.targetTip(repo, p)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare %s: %w", p.DefaultBranch, err)
	}
	var prd plumbing.Hash
	if p.Remote.URL != "" {
		prd, err = m.targetTip(repo, pp)
	} else {
		prd, err = m.localTip(repo, pp)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("prepare %s: %w", prod, err)
	}
	if dev.IsZero() || prd.IsZero() {
		return nil, nil, ErrNoConflict
	}
	dc, err := repo.CommitObject(dev)
	if err != nil {
		return nil, nil, err
	}
	pc, err := repo.CommitObject(prd)
	return dc, pc, err
}

// PrepareProdResolution writes the merge commit of prod into dev with
// conflict markers, as PrepareResolution does for a branch, for a resolver
// run to start from. Nothing points at it and nothing is pushed.
func (m *Manager) PrepareProdResolution(ctx context.Context, p Project, prod string) (Resolution, error) {
	if err := ValidProdBranch(prod, p.DefaultBranch); err != nil {
		return Resolution{Target: p.DefaultBranch}, err
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return Resolution{Target: p.DefaultBranch}, err
	}
	dev, prd, err := m.prodTips(ctx, repo, p, prod)
	if err != nil {
		return Resolution{Target: p.DefaultBranch}, err
	}
	res, err := m.prepareMerge(repo, p.DefaultBranch, prod, dev, prd)
	if errors.Is(err, ErrAlreadyMerged) {
		err = ErrNoConflict
	}
	return res, err
}

// Pick is a person's resolution of one conflicting file.
type Pick struct {
	Side string // PickDev, PickProd or PickEdit
	Text string // the edited content, for PickEdit
}

// The sides of a Pick.
const (
	PickDev  = "dev"  // keep dev's version (or its deletion)
	PickProd = "prod" // take prod's version (or its deletion)
	PickEdit = "edit" // the person's own text
)

// ResolveProdByHand writes the merge commit of prod into dev with each
// conflicting file resolved as picked. devTip and prodTip are the commits
// the person saw: if either moved, nothing is written (ErrTipsMoved). Every
// conflicting file needs a pick and no other file may have one; edited
// text must hold no conflict markers and is only allowed where both sides
// keep the file as text. The commit is returned unreferenced, to be merged
// into dev like a line-by-line resolution (AdoptResolution, MergeBranch).
func (m *Manager) ResolveProdByHand(ctx context.Context, p Project, prod, devTip, prodTip string, picks map[string]Pick) (Resolution, error) {
	res := Resolution{Target: p.DefaultBranch}
	if err := ValidProdBranch(prod, p.DefaultBranch); err != nil {
		return res, err
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	dev, prd, err := m.prodTips(ctx, repo, p, prod)
	if err != nil {
		return res, err
	}
	if dev.Hash.String() != devTip || prd.Hash.String() != prodTip {
		return res, ErrTipsMoved
	}
	if done, err := prd.IsAncestor(dev); err != nil || done {
		if err == nil {
			err = ErrNoConflict
		}
		return res, err
	}
	plan, err := planConflicts(dev, prd)
	if err != nil {
		return res, err
	}
	if len(plan.conflicts) == 0 {
		return res, ErrNoConflict
	}
	if len(picks) != len(plan.conflicts) {
		return res, ErrTipsMoved
	}
	conflicting := map[string]bool{}
	tree := dev.TreeHash
	var notes []string
	for _, path := range plan.conflicts {
		conflicting[path] = true
		pick, ok := picks[path]
		if !ok {
			return res, ErrTipsMoved
		}
		var entry *object.TreeEntry
		switch pick.Side {
		case PickDev:
			notes = append(notes, path+": kept "+p.DefaultBranch)
			continue // the tree starts as dev's
		case PickProd:
			if c := plan.tc[path]; !c.deleted {
				e := c.entry
				entry = &e
			}
			notes = append(notes, path+": took "+prod)
		case PickEdit:
			_, oOK, err1 := fileText(plan.ours, path)
			_, tOK, err2 := fileText(plan.theirs, path)
			if errors.Join(err1, err2) != nil || !oOK || !tOK {
				return res, fmt.Errorf("%s cannot be edited here: keep one side", path)
			}
			text := pick.Text
			if devText, _, _ := fileText(plan.ours, path); !strings.Contains(devText, "\r\n") {
				text = strings.ReplaceAll(text, "\r\n", "\n") // browsers send CRLF
			}
			if hasMarkers([]byte(text)) {
				return res, &MarkerError{Paths: []string{path}}
			}
			blob, err := writeBlob(repo, []byte(text))
			if err != nil {
				return res, err
			}
			mode := plan.oc[path].entry.Mode
			if mode == 0 {
				mode = 0o100644
			}
			entry = &object.TreeEntry{Mode: mode, Hash: blob}
			notes = append(notes, path+": edited by hand")
		default:
			return res, fmt.Errorf("choose how to resolve %s", path)
		}
		if tree, err = putEntry(repo, tree, strings.Split(path, "/"), entry); err != nil {
			return res, &ConflictError{Paths: []string{path}}
		}
	}
	if tree, err = applyOtherChanges(repo, tree, plan, conflicting); err != nil {
		return res, err
	}
	sort.Strings(notes)
	msg := fmt.Sprintf("Merge %s into %s\n\nConflicts resolved by hand:\n- %s\n", prod, p.DefaultBranch, strings.Join(notes, "\n- "))
	h, err := m.writeCommit(repo, tree, []plumbing.Hash{dev.Hash, prd.Hash}, msg)
	if err != nil {
		return res, err
	}
	res.Commit = h.String()
	res.AutoMerged = plan.conflicts
	return res, nil
}

// ProdConflicts is Manager.ProdConflicts for a project (issue #166).
func (r *Recorder) ProdConflicts(ctx context.Context, projectID int64, prod string) (ConflictReport, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return ConflictReport{}, err
	}
	return r.repos.ProdConflicts(proj, prod)
}

// PrepareProdResolution is Manager.PrepareProdResolution for a project.
func (r *Recorder) PrepareProdResolution(ctx context.Context, projectID int64, prod string) (Resolution, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return Resolution{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	return r.repos.PrepareProdResolution(tctx, proj, prod)
}

// ResolveProdByHand is Manager.ResolveProdByHand for a project.
func (r *Recorder) ResolveProdByHand(ctx context.Context, projectID int64, prod, devTip, prodTip string, picks map[string]Pick) (Resolution, error) {
	_, proj, err := r.LoadProject(ctx, projectID)
	if err != nil {
		return Resolution{}, err
	}
	tctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	return r.repos.ResolveProdByHand(tctx, proj, prod, devTip, prodTip, picks)
}
