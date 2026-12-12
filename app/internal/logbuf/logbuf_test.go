package logbuf

import (
	"strings"
	"testing"
)

func TestRing(t *testing.T) {
	r := New(3)
	_, _ = r.Write([]byte("a\nb\n"))
	if got := string(r.Lines()); got != "a\nb\n" {
		t.Fatalf("got %q", got)
	}
	_, _ = r.Write([]byte("c\nd"))
	_, _ = r.Write([]byte("e\nf\n"))
	if got := string(r.Lines()); got != "c\nde\nf\n" {
		t.Fatalf("after wrap: %q", got)
	}
	r.Write([]byte(strings.Repeat("x", MaxLine+10) + "\n"))
	ls := strings.Split(strings.TrimSuffix(string(r.Lines()), "\n"), "\n")
	if len(ls[len(ls)-1]) != MaxLine {
		t.Fatalf("long line kept %d bytes", len(ls[len(ls)-1]))
	}
	var nilRing *Ring
	if n, err := nilRing.Write([]byte("x\n")); n != 2 || err != nil || nilRing.Lines() != nil {
		t.Fatal("nil ring")
	}
}
