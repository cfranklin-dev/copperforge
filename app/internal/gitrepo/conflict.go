package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/utils/merkletrie"
)

// Merge conflicts (issue #102). A refused merge (ConflictError) can be
// shown (Conflicts: a read-only report with each side's diff against the
// merge base) and resolved: PrepareResolution writes a merge commit of the
// branch into the local default branch whose conflicting files hold both
// versions between git-style conflict markers. A resolver run starts from
// that commit (runs.repo_base), edits the files, commits and merges, which
// is then a fast-forward. Merges refuse files that still hold markers.

// MaxEditBytes and MaxEditTotal cap the merged text offered for editing by
// hand per file and per conflict (issue #166), so the form fits the 2 MiB
// request body cap even with CRLF line ends.
const (
	MaxEditBytes = 128 << 10
	MaxEditTotal = 512 << 10
)

// ErrNoConflict is returned when a branch merges cleanly.
var ErrNoConflict = errors.New("the branch merges without conflicts")

// ErrBinaryConflict is returned when a conflicting file is not text, so it
// cannot be resolved with conflict markers.
var ErrBinaryConflict = errors.New("a conflicting file is binary or too large to resolve here")

// MarkerError lists files a merge would bring in that still contain
// conflict markers.
type MarkerError struct{ Paths []string }

func (e *MarkerError) Error() string {
	return "unresolved conflict markers in " + strings.Join(e.Paths, ", ") + "; nothing was merged"
}

// SideDiff is one side's change to a conflicting file since the merge base.
type SideDiff struct {
	Deleted   bool
	Lines     []DiffLine
	Adds      int
	Dels      int
	Truncated bool
	Note      string // why there is no diff (binary, too large)
}

// ConflictFile is a file both sides changed differently.
type ConflictFile struct {
	Path   string
	Target SideDiff // the default branch's change since the merge base
	Branch SideDiff // the branch's change
	// Merged is the line-by-line merge with conflict markers, and Editable
	// is set when both sides keep the file as text, so a person can edit it
	// by hand (issue #166; filled only for the prod conflict).
	Merged   string
	Editable bool
}

// ConflictReport describes why a branch cannot be merged.
type ConflictReport struct {
	Branch       string
	Target       string // the default branch name
	TargetCommit string
	BranchCommit string
	Base         string   // merge base commit
	TargetLog    []string // subjects of the default branch's commits since the base, newest first
	Files        []ConflictFile
}

// conflictPlan is a three-way comparison of two commits.
type conflictPlan struct {
	base, ours, theirs *object.Tree
	baseHash           plumbing.Hash
	oc, tc             map[string]entryChange
	conflicts          []string
}

func planConflicts(ours, theirs *object.Commit) (*conflictPlan, error) {
	bases, err := ours.MergeBase(theirs)
	if err != nil {
		return nil, fmt.Errorf("find merge base: %w", err)
	}
	if len(bases) == 0 {
		return nil, ErrUnrelated
	}
	p := &conflictPlan{baseHash: bases[0].Hash}
	if p.base, err = bases[0].Tree(); err != nil {
		return nil, err
	}
	if p.ours, err = ours.Tree(); err != nil {
		return nil, err
	}
	if p.theirs, err = theirs.Tree(); err != nil {
		return nil, err
	}
	if p.oc, err = changesSince(p.base, p.ours); err != nil {
		return nil, err
	}
	if p.tc, err = changesSince(p.base, p.theirs); err != nil {
		return nil, err
	}
	for path, c := range p.tc {
		if o, ok := p.oc[path]; ok && !sameChange(o, c) {
			p.conflicts = append(p.conflicts, path)
		}
	}
	sort.Strings(p.conflicts)
	return p, nil
}

// fileText returns a file's content in tree t; ok is false when it does not
// exist, and err is ErrBinaryConflict when it is not text or too large.
func fileText(t *object.Tree, path string) (string, bool, error) {
	f, err := t.File(path)
	if errors.Is(err, object.ErrFileNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if f.Size > MaxDiffBytes {
		return "", true, ErrBinaryConflict
	}
	r, err := f.Reader()
	if err != nil {
		return "", true, err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return "", true, err
	}
	if !isText(b) {
		return "", true, ErrBinaryConflict
	}
	return string(b), true, nil
}

func sideDiff(base, side *object.Tree, path string) SideDiff {
	old, _, err1 := fileText(base, path)
	cur, exists, err2 := fileText(side, path)
	var d SideDiff
	if err1 != nil || err2 != nil {
		d.Note = "binary or too large to show"
		return d
	}
	d.Deleted = !exists
	d.Lines, d.Adds, d.Dels, d.Truncated = Unified(old, cur)
	return d
}

// conflictTips returns the default branch tip a merge would build on,
// without changing any reference (the local branch, else origin's), and
// the branch tip.
func (m *Manager) conflictTips(repo *git.Repository, p Project, branch string) (*object.Commit, *object.Commit, error) {
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return nil, nil, fmt.Errorf("%w: %s", ErrBranchNotFound, branch)
	}
	if err != nil {
		return nil, nil, err
	}
	theirs, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return nil, nil, err
	}
	tip, err := m.localTip(repo, p)
	if err != nil {
		return nil, nil, err
	}
	if tip.IsZero() {
		if r, err := repo.Reference(plumbing.NewRemoteReferenceName(remoteName, p.DefaultBranch), true); err == nil {
			tip = r.Hash()
		}
	}
	if tip.IsZero() {
		return nil, nil, ErrNoConflict
	}
	ours, err := repo.CommitObject(tip)
	return ours, theirs, err
}

// Conflicts reports the files that stop branch from merging into the
// default branch. It reads only, never fetches and never waits for the
// repository lock (ErrBusy). A branch that merges cleanly is ErrNoConflict;
// one already merged is ErrAlreadyMerged.
func (m *Manager) Conflicts(p Project, branch string) (ConflictReport, error) {
	rep := ConflictReport{Branch: branch, Target: p.DefaultBranch}
	if err := validBranch(branch); err != nil {
		return rep, err
	}
	unlock, ok := m.tryLock(p.ID)
	if !ok {
		return rep, ErrBusy
	}
	defer unlock()
	repo, err := git.PlainOpen(m.Path(p.ID))
	if err != nil {
		return rep, err
	}
	ours, theirs, err := m.conflictTips(repo, p, branch)
	if err != nil {
		return rep, err
	}
	return rep, fillReport(repo, &rep, ours, theirs, false)
}

// fillReport fills rep with the conflicts of merging theirs into ours: the
// files, each side's diff and ours' first-parent log since the merge base.
// withMerged also fills ConflictFile.Merged for the hand-resolution form.
func fillReport(repo *git.Repository, rep *ConflictReport, ours, theirs *object.Commit, withMerged bool) error {
	rep.TargetCommit, rep.BranchCommit = ours.Hash.String(), theirs.Hash.String()
	if done, err := theirs.IsAncestor(ours); err != nil || done || ours.Hash == theirs.Hash {
		if err == nil {
			err = ErrAlreadyMerged
		}
		return err
	}
	plan, err := planConflicts(ours, theirs)
	if err != nil {
		return err
	}
	if len(plan.conflicts) == 0 {
		return ErrNoConflict
	}
	rep.Base = plan.baseHash.String()
	editable := 0 // bytes of merged text offered for editing so far
	for _, path := range plan.conflicts {
		f := ConflictFile{Path: path,
			Target: sideDiff(plan.base, plan.ours, path), Branch: sideDiff(plan.base, plan.theirs, path)}
		if withMerged {
			b, _, err1 := fileText(plan.base, path)
			o, oOK, err2 := fileText(plan.ours, path)
			t, tOK, err3 := fileText(plan.theirs, path)
			if errors.Join(err1, err2, err3) == nil && oOK && tOK {
				merged, _ := merge3(b, o, t, rep.Target, rep.Branch)
				// The edit boxes are posted back in one form under the
				// request body cap: larger files offer only a whole side.
				if len(merged) <= MaxEditBytes && editable+len(merged) <= MaxEditTotal {
					f.Merged, f.Editable = merged, true
					editable += len(merged)
				}
			}
		}
		rep.Files = append(rep.Files, f)
	}
	// What the default branch did meanwhile, first parents only.
	h := ours.Hash
	for i := 0; i < 20 && h != plan.baseHash; i++ {
		c, err := repo.CommitObject(h)
		if err != nil {
			break
		}
		rep.TargetLog = append(rep.TargetLog, firstLine(c.Message))
		if len(c.ParentHashes) == 0 {
			break
		}
		h = c.ParentHashes[0]
	}
	return nil
}

// Resolution is a prepared merge commit for a resolver run.
type Resolution struct {
	Commit string   // merge commit with conflict markers (parents: default branch tip, branch tip)
	Target string   // default branch name
	Paths  []string // files holding conflict markers
	// AutoMerged are conflicting files whose changes merged line by line
	// without overlapping; they hold no markers but deserve a look.
	AutoMerged []string
}

// markerText is a conflicting file holding both versions and the base.
func markerText(target, branch, ours, base, theirs string, oursGone, theirsGone bool) string {
	section := func(s string) string {
		if s != "" && !strings.HasSuffix(s, "\n") {
			s += "\n"
		}
		return s
	}
	gone := func(g bool) string {
		if g {
			return " (deleted on this side)"
		}
		return ""
	}
	return "<<<<<<< " + target + gone(oursGone) + "\n" + section(ours) +
		"||||||| merge base\n" + section(base) +
		"=======\n" + section(theirs) +
		">>>>>>> " + branch + gone(theirsGone) + "\n"
}

// PrepareResolution writes the merge commit a resolver run starts from: the
// default branch (prepared as for a merge, fetching first) with the branch's
// non-conflicting changes applied and each conflicting file merged line by
// line, with conflict markers around the hunks both sides changed (a file
// deleted on one side holds both whole versions). When no markers remain,
// Paths is empty and the commit can be merged as it is (AdoptResolution). No branch or reference points at the
// commit; the run branch will. It never pushes.
func (m *Manager) PrepareResolution(ctx context.Context, p Project, branch string) (Resolution, error) {
	res := Resolution{Target: p.DefaultBranch}
	if err := validBranch(branch); err != nil {
		return res, err
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return res, err
	}
	_, _ = fetch(ctx, repo, p, newAuthState(p.Remote))
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return res, fmt.Errorf("%w: %s", ErrBranchNotFound, branch)
	}
	if err != nil {
		return res, err
	}
	tip, err := m.targetTip(repo, p)
	if err != nil {
		return res, err
	}
	if tip.IsZero() {
		return res, ErrNoConflict
	}
	ours, err := repo.CommitObject(tip)
	if err != nil {
		return res, err
	}
	theirs, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return res, err
	}
	return m.prepareMerge(repo, p.DefaultBranch, branch, ours, theirs)
}

// prepareMerge writes the resolution commit of merging theirs (named
// branch) into ours (named target); see PrepareResolution.
func (m *Manager) prepareMerge(repo *git.Repository, target, branch string, ours, theirs *object.Commit) (Resolution, error) {
	res := Resolution{Target: target}
	if done, err := theirs.IsAncestor(ours); err != nil || done {
		if err == nil {
			err = ErrAlreadyMerged
		}
		return res, err
	}
	plan, err := planConflicts(ours, theirs)
	if err != nil {
		return res, err
	}
	if len(plan.conflicts) == 0 {
		return res, ErrNoConflict
	}
	conflicting := map[string]bool{}
	tree := ours.TreeHash
	for _, path := range plan.conflicts {
		conflicting[path] = true
		b, _, err1 := fileText(plan.base, path)
		o, oOK, err2 := fileText(plan.ours, path)
		t, tOK, err3 := fileText(plan.theirs, path)
		if err := errors.Join(err1, err2, err3); err != nil {
			if errors.Is(err, ErrBinaryConflict) {
				return res, fmt.Errorf("%w: %s", ErrBinaryConflict, path)
			}
			return res, err
		}
		// Both sides kept the file: merge line by line, so markers surround
		// only the hunks both changed. A deletion on one side takes the
		// whole file.
		content := markerText(target, branch, o, b, t, !oOK, !tOK)
		marked := true
		if oOK && tOK {
			merged, n := merge3(b, o, t, target, branch)
			content, marked = merged, n > 0
		}
		if marked {
			res.Paths = append(res.Paths, path)
		} else {
			res.AutoMerged = append(res.AutoMerged, path)
		}
		blob, err := writeBlob(repo, []byte(content))
		if err != nil {
			return res, err
		}
		if tree, err = putEntry(repo, tree, strings.Split(path, "/"), &object.TreeEntry{Mode: 0o100644, Hash: blob}); err != nil {
			return res, &ConflictError{Paths: []string{path}}
		}
	}
	if tree, err = applyOtherChanges(repo, tree, plan, conflicting); err != nil {
		return res, err
	}
	msg := fmt.Sprintf("Merge %s into %s\n", branch, target)
	if len(res.Paths) > 0 {
		msg += "\nConflicts to resolve:\n- " + strings.Join(res.Paths, "\n- ") + "\n"
	}
	if len(res.AutoMerged) > 0 {
		msg += "\nMerged line by line:\n- " + strings.Join(res.AutoMerged, "\n- ") + "\n"
	}
	h, err := m.writeCommit(repo, tree, []plumbing.Hash{ours.Hash, theirs.Hash}, msg)
	if err != nil {
		return res, err
	}
	res.Commit = h.String()
	return res, nil
}

// applyOtherChanges applies theirs' changes outside the conflicting files
// to tree, as a merge would.
func applyOtherChanges(repo *git.Repository, tree plumbing.Hash, plan *conflictPlan, conflicting map[string]bool) (plumbing.Hash, error) {
	var paths []string
	for path := range plan.tc {
		if !conflicting[path] {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	var err error
	for _, path := range paths {
		c := plan.tc[path]
		if o, ok := plan.oc[path]; ok && sameChange(o, c) {
			continue
		}
		var entry *object.TreeEntry
		if !c.deleted {
			e := c.entry
			entry = &e
		}
		if tree, err = putEntry(repo, tree, strings.Split(path, "/"), entry); err != nil {
			return tree, &ConflictError{Paths: []string{path}}
		}
	}
	if tree.IsZero() {
		return writeTree(repo, nil)
	}
	return tree, nil
}

// hasMarkers reports whether text contains a complete conflict marker
// block: a "<<<<<<< " line, a "=======" line and a ">>>>>>> " line, in order.
func hasMarkers(b []byte) bool {
	stage := 0
	for _, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		switch {
		case stage == 0 && bytes.HasPrefix(line, []byte("<<<<<<< ")):
			stage = 1
		case stage == 1 && bytes.Equal(line, []byte("=======")):
			stage = 2
		case stage == 2 && bytes.HasPrefix(line, []byte(">>>>>>> ")):
			return true
		}
	}
	return false
}

// markerPaths returns the text files changed from commit from (zero = the
// empty tree) to commit head that contain conflict markers, run records
// aside.
func markerPaths(repo *git.Repository, from plumbing.Hash, head plumbing.Hash) ([]string, error) {
	hc, err := repo.CommitObject(head)
	if err != nil {
		return nil, err
	}
	to, err := hc.Tree()
	if err != nil {
		return nil, err
	}
	base := &object.Tree{}
	if !from.IsZero() {
		fc, err := repo.CommitObject(from)
		if err != nil {
			return nil, err
		}
		if base, err = fc.Tree(); err != nil {
			return nil, err
		}
	}
	diff, err := object.DiffTree(base, to)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range diff {
		action, err := c.Action()
		if err != nil || action == merkletrie.Delete || strings.HasPrefix(c.To.Name, RecordsDir) {
			continue // run records quote model output, which may show markers
		}
		text, _, err := fileText(to, c.To.Name)
		if err == nil && hasMarkers([]byte(text)) {
			out = append(out, c.To.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// BranchLog returns the subjects of up to n first-parent commits of branch,
// newest first, stopping at base (a commit ID, "" = no limit) and leaving
// out Copperforge's own run-record commits.
func (m *Manager) BranchLog(projectID int64, branch, base string, n int) ([]string, error) {
	repo, err := openNoLock(m, projectID)
	if err != nil {
		return nil, err
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return nil, err
	}
	stop := plumbing.NewHash(base)
	var out []string
	for h := ref.Hash(); !h.IsZero() && h != stop && len(out) < n; {
		c, err := repo.CommitObject(h)
		if err != nil {
			return out, err
		}
		if s := firstLine(c.Message); !strings.HasPrefix(s, "Run #") {
			out = append(out, s)
		}
		if len(c.ParentHashes) == 0 {
			break
		}
		h = c.ParentHashes[0]
	}
	return out, nil
}

// AdoptResolution points branch at a prepared resolution commit whose files
// merged line by line without markers, so MergeBranch can fast-forward the
// default branch to it (issue #102). The branch must not exist yet.
func (m *Manager) AdoptResolution(p Project, branch, commit string) error {
	if err := validBranch(branch); err != nil {
		return err
	}
	if !fullHash.MatchString(commit) {
		return ErrNotCommitID
	}
	defer m.lock(p.ID)()
	repo, err := m.open(p)
	if err != nil {
		return err
	}
	name := plumbing.NewBranchReferenceName(branch)
	if _, err := repo.Reference(name, true); err == nil {
		return fmt.Errorf("branch %s already exists", branch)
	}
	if _, err := repo.CommitObject(plumbing.NewHash(commit)); err != nil {
		return err
	}
	return repo.Storer.SetReference(plumbing.NewHashReference(name, plumbing.NewHash(commit)))
}
