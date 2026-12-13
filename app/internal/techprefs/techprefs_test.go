package techprefs

import "testing"

func TestPrefs(t *testing.T) {
	global := Parse(`{"language":" Go ","css":"No framework\nDark mode","bogus":"x","other":" "}`)
	if len(global) != 2 || global["language"] != "Go" {
		t.Fatalf("parsed %v", global)
	}
	got := Parse(`{"language":"Rust"}`).Over(global)
	if want := "- Language: Rust\n- CSS and design:\n  No framework\n  Dark mode"; got.Note() != want {
		t.Fatalf("note %q", got.Note())
	}
	if global["language"] != "Go" {
		t.Fatal("the override changed the global preferences")
	}
	for _, s := range []string{"", "{", "{}"} {
		if p := Parse(s); p.String() != "" || p.Note() != "" {
			t.Fatalf("%q gave %v", s, p)
		}
	}
	if Parse(got.String()).Note() != got.Note() {
		t.Fatal("does not survive storing")
	}
}
