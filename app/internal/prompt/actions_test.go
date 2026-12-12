package prompt

import (
	"strings"
	"testing"
)

func TestParseAction(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"[action] Reading the router to find the handler.", "Reading the router to find the handler.", true},
		{"  > [action]  Writing tests.  ", "Writing tests.", true},
		{"[action]", "", false},
		{"Some text [action] inline", "", false},
		{"plain line", "", false},
	}
	for _, c := range cases {
		got, ok := ParseAction(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("ParseAction(%q) = %q, %v", c.in, got, ok)
		}
	}
	long, _ := ParseAction("[action] " + strings.Repeat("x", 500))
	if n := len([]rune(long)); n != MaxActionLen {
		t.Errorf("long summary has %d runes", n)
	}
}

func TestActionScannerAcrossDeltas(t *testing.T) {
	var got []string
	sc := ActionScanner{On: func(s string) { got = append(got, s) }}
	for _, d := range []string{"[act", "ion] Plan the change.\nSome ", "text\n[action] Edit", " main.go."} {
		sc.Write(d)
	}
	sc.Flush()
	if len(got) != 2 || got[0] != "Plan the change." || got[1] != "Edit main.go." {
		t.Fatalf("got %q", got)
	}
}

func TestStripActions(t *testing.T) {
	in := "[action] Summarise the result.\nThe report.\n[action] Done.\nEnd."
	if got := StripActions(in); got != "The report.\nEnd." {
		t.Fatalf("got %q", got)
	}
	if got := StripActions("no actions"); got != "no actions" {
		t.Fatalf("got %q", got)
	}
}
