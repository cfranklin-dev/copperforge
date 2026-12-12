// Package preview finds a web page prototype in a step's output (issue #46),
// so the run page can show it in a sandboxed frame.
package preview

import (
	"regexp"
	"strings"
)

// MaxSize bounds the prototype served from one output.
const MaxSize = 2 << 20

// fence matches a fenced code block tagged html (```html or ~~~html).
var fence = regexp.MustCompile("(?ms)^[ \t]*(?:```|~~~)[ \t]*html[^\n]*\n(.*?)\n[ \t]*(?:```|~~~)[ \t]*$")

// isDocument reports whether s looks like a complete HTML document rather
// than a snippet.
func isDocument(s string) bool {
	l := strings.ToLower(s)
	return strings.Contains(l, "<!doctype html") || strings.Contains(l, "<html")
}

// Extract returns the first complete HTML document in output: a fenced html
// code block holding a whole document, or the output itself when it is one.
// Snippets and documents over MaxSize are ignored.
func Extract(output string) (string, bool) {
	for _, m := range fence.FindAllStringSubmatch(output, -1) {
		if doc := strings.TrimSpace(m[1]); isDocument(doc) && len(doc) <= MaxSize {
			return doc, true
		}
	}
	doc := strings.TrimSpace(output)
	if strings.HasPrefix(strings.ToLower(doc), "<!doctype html") && len(doc) <= MaxSize {
		return doc, true
	}
	return "", false
}

// Has reports whether output contains a prototype Extract would return.
func Has(output string) bool {
	_, ok := Extract(output)
	return ok
}
