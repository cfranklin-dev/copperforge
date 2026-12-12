package preview

import "testing"

func TestExtract(t *testing.T) {
	doc := "<!DOCTYPE html>\n<html><body><h1>Hi</h1></body></html>"
	cases := []struct {
		name, in, want string
		ok             bool
	}{
		{"fenced", "Rationale.\n\n```html\n" + doc + "\n```\n\nNotes.", doc, true},
		{"tilde fence", "~~~html\n" + doc + "\n~~~", doc, true},
		{"skips snippet", "```html\n<div>x</div>\n```\n\n```html\n" + doc + "\n```", doc, true},
		{"bare document", "  " + doc + "\n", doc, true},
		{"snippet only", "```html\n<div>x</div>\n```", "", false},
		{"other language", "```js\n" + doc + "\n```", "", false},
		{"prose", "No design here <html> mentioned inline.", "", false},
	}
	for _, c := range cases {
		got, ok := Extract(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("%s: got %q, %v", c.name, got, ok)
		}
	}
}
