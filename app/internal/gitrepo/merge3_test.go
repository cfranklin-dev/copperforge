package gitrepo

import (
	"strings"
	"testing"
)

func TestMerge3(t *testing.T) {
	base := "a\nb\nc\nd\ne\n"
	for name, c := range map[string]struct {
		ours, theirs, want string
		conflicts          int
	}{
		"separate hunks":  {"A\nb\nc\nd\ne\n", "a\nb\nc\nd\nE\n", "A\nb\nc\nd\nE\n", 0},
		"same change":     {"a\nB\nc\nd\ne\n", "a\nB\nc\nd\ne\n", "a\nB\nc\nd\ne\n", 0},
		"insert and edit": {"a\nb\nnew\nc\nd\ne\n", "a\nb\nc\nd\nE\n", "a\nb\nnew\nc\nd\nE\n", 0},
		"deletion":        {"a\nc\nd\ne\n", "a\nb\nc\nd\nE\n", "a\nc\nd\nE\n", 0},
		"overlap": {"a\nB1\nc\nd\ne\n", "a\nB2\nc\nd\nE\n",
			"a\n<<<<<<< main\nB1\n||||||| merge base\nb\n=======\nB2\n>>>>>>> br\nc\nd\nE\n", 1},
		"no final newline": {"a\nb\nc\nd\ne\nf", "a\nb\nc\nd\ne\ng",
			"a\nb\nc\nd\ne\n<<<<<<< main\nf\n||||||| merge base\n=======\ng\n>>>>>>> br\n", 1},
	} {
		got, n := merge3(base, c.ours, c.theirs, "main", "br")
		if got != c.want || n != c.conflicts {
			t.Errorf("%s: got %d conflicts\n%s\nwant %d\n%s", name, n, got, c.conflicts, c.want)
		}
	}
	if got, n := merge3("", "x\n", "y\n", "main", "br"); n != 1 || !strings.Contains(got, "x\n") || !strings.Contains(got, "y\n") {
		t.Errorf("empty base: %d %q", n, got)
	}
}
