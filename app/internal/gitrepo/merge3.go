package gitrepo

import (
	"strings"

	"github.com/go-git/go-git/v5/utils/diff"
	"github.com/sergi/go-diff/diffmatchpatch"
)

// Line-level three-way merge for resolver runs (issue #102). Merges stay
// file-level (MergeBranch); only PrepareResolution uses this, so that a
// conflicting file's hunks changed on one side only are merged and conflict
// markers surround just the hunks both sides changed, which a resolver can
// fix with small edits instead of rewriting whole files.

// keepLines splits text into lines that keep their newline.
func keepLines(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.SplitAfter(s, "\n")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// lineMatches returns, for each line of base, the index of the line of
// side it is unchanged as, or -1.
func lineMatches(base, side string) []int {
	m := make([]int, len(keepLines(base)))
	for i := range m {
		m[i] = -1
	}
	b, s := 0, 0
	for _, d := range diff.DoWithTimeout(base, side, diffTimeLimit) {
		n := len(keepLines(d.Text))
		switch d.Type {
		case diffmatchpatch.DiffEqual:
			for k := 0; k < n && b < len(m); k++ {
				m[b] = s
				b, s = b+1, s+1
			}
		case diffmatchpatch.DiffDelete:
			b += n
		case diffmatchpatch.DiffInsert:
			s += n
		}
	}
	return m
}

func sameLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// merge3 merges ours and theirs line by line against base. Hunks changed
// on one side take that side; hunks changed identically are kept once;
// hunks changed differently are written between conflict markers labelled
// with the two names. It returns the result and the number of conflicts.
func merge3(base, ours, theirs, oursName, theirsName string) (string, int) {
	bl, ol, tl := keepLines(base), keepLines(ours), keepLines(theirs)
	mo, mt := lineMatches(base, ours), lineMatches(base, theirs)
	var out strings.Builder
	conflicts := 0
	write := func(lines []string) {
		for _, l := range lines {
			out.WriteString(l)
		}
	}
	section := func(lines []string) {
		write(lines)
		if n := len(lines); n > 0 && !strings.HasSuffix(lines[n-1], "\n") {
			out.WriteString("\n")
		}
	}
	i, o, t := 0, 0, 0
	for i < len(bl) || o < len(ol) || t < len(tl) {
		if i < len(bl) && mo[i] == o && mt[i] == t {
			out.WriteString(bl[i])
			i, o, t = i+1, o+1, t+1
			continue
		}
		// The next base line both sides kept, past the current positions.
		j := i
		for j < len(bl) && !(mo[j] >= o && mt[j] >= t) {
			j++
		}
		oe, te := len(ol), len(tl)
		if j < len(bl) {
			oe, te = mo[j], mt[j]
		}
		b, oc, tc := bl[i:j], ol[o:oe], tl[t:te]
		switch {
		case sameLines(oc, b):
			write(tc)
		case sameLines(tc, b), sameLines(oc, tc):
			write(oc)
		default:
			conflicts++
			out.WriteString("<<<<<<< " + oursName + "\n")
			section(oc)
			out.WriteString("||||||| merge base\n")
			section(b)
			out.WriteString("=======\n")
			section(tc)
			out.WriteString(">>>>>>> " + theirsName + "\n")
		}
		i, o, t = j, oe, te
	}
	return out.String(), conflicts
}
