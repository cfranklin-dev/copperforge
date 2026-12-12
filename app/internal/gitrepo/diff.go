package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/utils/diff"
	"github.com/sergi/go-diff/diffmatchpatch"

	"copperforge/internal/store"
)

// Limits for pending-change diffs shown at approval gates (issue #93).
const (
	MaxDiffBytes  = 512 << 10 // either side larger: no diff
	MaxDiffLines  = 4000      // lines of diff output kept per file
	diffContext   = 3
	diffTimeLimit = 2 * time.Second
)

// DiffLine is one line of a unified diff: Kind is "hunk", "add", "del" or
// "ctx".
type DiffLine struct {
	Kind string
	Text string
}

// FileDiff is a pending change of a run against what its commit step would
// commit onto (issue #93).
type FileDiff struct {
	store.RunChange
	New       bool // the file does not exist at the base
	Adds      int
	Dels      int
	Lines     []DiffLine
	Truncated bool   // Lines was cut at MaxDiffLines
	Note      string // why there is no diff (binary, too large, unreadable)
}

// Unified computes a unified diff of old and new text with three lines of
// context. The result is capped at MaxDiffLines lines.
func Unified(old, new string) (lines []DiffLine, adds, dels int, truncated bool) {
	type tagged struct {
		op   diffmatchpatch.Operation
		text string
	}
	var all []tagged
	for _, d := range diff.DoWithTimeout(old, new, diffTimeLimit) {
		for _, l := range splitLines(d.Text) {
			all = append(all, tagged{d.Type, l})
		}
	}
	// Line numbers before each entry, for hunk headers.
	oldNo, newNo := make([]int, len(all)+1), make([]int, len(all)+1)
	for i, t := range all {
		oldNo[i+1], newNo[i+1] = oldNo[i], newNo[i]
		if t.op != diffmatchpatch.DiffInsert {
			oldNo[i+1]++
		}
		if t.op != diffmatchpatch.DiffDelete {
			newNo[i+1]++
		}
		switch t.op {
		case diffmatchpatch.DiffInsert:
			adds++
		case diffmatchpatch.DiffDelete:
			dels++
		}
	}
	for i := 0; i < len(all); {
		if all[i].op == diffmatchpatch.DiffEqual {
			i++
			continue
		}
		// A hunk: from diffContext lines before this change to diffContext
		// lines after the last change that is within 2*diffContext of the next.
		start := max(0, i-diffContext)
		end := i
		for j := i; j < len(all); j++ {
			if all[j].op != diffmatchpatch.DiffEqual {
				end = j
			} else if j-end > 2*diffContext {
				break
			}
		}
		stop := min(len(all), end+diffContext+1)
		oc, nc := oldNo[stop]-oldNo[start], newNo[stop]-newNo[start]
		os, ns := oldNo[start]+1, newNo[start]+1
		if oc == 0 {
			os--
		}
		if nc == 0 {
			ns--
		}
		lines = append(lines, DiffLine{"hunk", fmt.Sprintf("@@ -%d,%d +%d,%d @@", os, oc, ns, nc)})
		for _, t := range all[start:stop] {
			switch t.op {
			case diffmatchpatch.DiffInsert:
				lines = append(lines, DiffLine{"add", "+" + t.text})
			case diffmatchpatch.DiffDelete:
				lines = append(lines, DiffLine{"del", "-" + t.text})
			default:
				lines = append(lines, DiffLine{"ctx", " " + t.text})
			}
		}
		i = stop
	}
	if len(lines) > MaxDiffLines {
		lines, truncated = lines[:MaxDiffLines], true
	}
	return lines, adds, dels, truncated
}

// splitLines splits text into lines without their newlines; a final line
// without a newline is kept.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

func isText(b []byte) bool { return utf8.Valid(b) && !bytes.ContainsRune(b, 0) }

// errNoBase: the file does not exist at the base (or there is no base).
var errNoBase = errors.New("not at the base")

// readBase reads paths at the commit a run's commit step would build on:
// the run branch when it exists, else pinned. It never fetches and never
// waits for the repository lock: while another operation holds it (a fetch
// can take minutes) it returns ErrBusy, so a page render is never stalled.
// Missing files map to errNoBase.
func (m *Manager) readBase(projectID int64, branch, pinned string, paths []string) (map[string][]byte, map[string]error, error) {
	unlock, ok := m.tryLock(projectID)
	if !ok {
		return nil, nil, ErrBusy
	}
	defer unlock()
	repo, err := git.PlainOpen(m.Path(projectID))
	if err != nil {
		return nil, nil, err
	}
	commit := pinned
	if ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true); err == nil {
		commit = ref.Hash().String()
	}
	tree, err := treeAt(repo, commit)
	if err != nil {
		return nil, nil, err
	}
	data, errs := map[string][]byte{}, map[string]error{}
	for _, p := range paths {
		if tree == nil {
			errs[p] = errNoBase
			continue
		}
		f, err := tree.File(p)
		switch {
		case errors.Is(err, object.ErrFileNotFound) || errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, object.ErrEntryNotFound):
			errs[p] = errNoBase
			continue
		case err != nil:
			errs[p] = err
			continue
		case f.Size > MaxDiffBytes:
			errs[p] = errTooLarge
			continue
		}
		text, err := f.Contents()
		if err != nil {
			errs[p] = err
			continue
		}
		data[p] = []byte(text)
	}
	return data, errs, nil
}

var errTooLarge = errors.New("too large")

// PendingDiffs returns a diff for each pending change of a run against the
// commit its commit step would build on: the run branch once it exists, else
// the run's pinned base (issue #93). It never fetches and returns ErrBusy
// instead of waiting while the repository is in use.
func (r *Recorder) PendingDiffs(ctx context.Context, runID int64) ([]FileDiff, error) {
	run, err := r.store.GetRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	pend, err := r.store.PendingChanges(ctx, runID)
	if err != nil || len(pend) == 0 {
		return nil, err
	}
	paths := make([]string, len(pend))
	for i, c := range pend {
		paths[i] = c.Path
	}
	data, errs, err := r.repos.readBase(run.ProjectID, RunBranch(run.ID), run.RepoBase, paths)
	if err != nil {
		return nil, err
	}
	out := make([]FileDiff, 0, len(pend))
	for _, c := range pend {
		fd := FileDiff{RunChange: c}
		old := data[c.Path]
		switch err := errs[c.Path]; {
		case errors.Is(err, errNoBase):
			fd.New = true
		case errors.Is(err, errTooLarge):
			fd.Note = fmt.Sprintf("file is larger than %d KB; no diff shown", MaxDiffBytes>>10)
			out = append(out, fd)
			continue
		case err != nil:
			fd.Note = "base version unreadable: " + err.Error()
			out = append(out, fd)
			continue
		}
		newText := c.Content
		if c.Deleted {
			newText = ""
		}
		switch {
		case !isText(old) || !isText([]byte(newText)):
			fd.Note = "binary file; no diff shown"
		case len(old) > MaxDiffBytes || len(newText) > MaxDiffBytes:
			fd.Note = fmt.Sprintf("file is larger than %d KB; no diff shown", MaxDiffBytes>>10)
		default:
			fd.Lines, fd.Adds, fd.Dels, fd.Truncated = Unified(string(old), newText)
			if len(fd.Lines) == 0 {
				fd.Note = "no change from the base version"
			}
		}
		out = append(out, fd)
	}
	return out, nil
}
