package repotools

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"copperforge/internal/llm"
)

type memWS map[string]string

func (m memWS) List(_ context.Context, dir string) ([]string, error) {
	var out []string
	for p := range m {
		if dir == "" || strings.HasPrefix(p, strings.Trim(dir, "/")+"/") {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out, nil
}
func (m memWS) Read(_ context.Context, p string) (string, error) {
	if t, ok := m[p]; ok {
		return t, nil
	}
	return "", ErrNotFound
}
func (m memWS) Write(_ context.Context, p, c string) error { m[p] = c; return nil }
func (m memWS) Delete(_ context.Context, p string) error {
	if _, ok := m[p]; !ok {
		return ErrNotFound
	}
	delete(m, p)
	return nil
}

func call(name string, in map[string]any) llm.ToolCall {
	b, _ := json.Marshal(in)
	return llm.ToolCall{ID: "t", Name: name, Input: b}
}

func TestToolsByAccess(t *testing.T) {
	if n := len(Tools(false)); n != 3 {
		t.Fatalf("read tools = %d", n)
	}
	names := map[string]bool{}
	for _, tl := range Tools(true) {
		names[tl.Name] = true
	}
	if !names[WriteFile] || !names[DeleteFile] || !names[ReadFile] || !names[EditFile] {
		t.Fatalf("write tools = %v", names)
	}
}

func TestRunTools(t *testing.T) {
	ctx := context.Background()
	ws := memWS{"main.go": "package main\nfunc main() {}\n", "pkg/a.go": "package pkg\n// TODO: fix\n"}

	r := Run(ctx, ws, false, call(ListFiles, map[string]any{}))
	if r.IsError || r.Content != "main.go\npkg/a.go" || !strings.Contains(r.Summary, "2 files") {
		t.Fatalf("list = %+v", r)
	}
	r = Run(ctx, ws, false, call(ReadFile, map[string]any{"path": "main.go", "offset": 2}))
	if r.IsError || r.Content != "func main() {}\n" {
		t.Fatalf("read offset = %+v", r)
	}
	r = Run(ctx, ws, false, call(ReadFile, map[string]any{"path": "nope"}))
	if !r.IsError || !strings.Contains(r.Content, "not found") {
		t.Fatalf("read missing = %+v", r)
	}
	r = Run(ctx, ws, false, call(SearchFiles, map[string]any{"pattern": "TODO"}))
	if r.IsError || r.Content != "pkg/a.go:2: // TODO: fix\n" {
		t.Fatalf("search = %+v", r)
	}
	r = Run(ctx, ws, false, call(SearchFiles, map[string]any{"pattern": "("}))
	if !r.IsError {
		t.Fatalf("bad regexp accepted: %+v", r)
	}
	// Writes need write access.
	r = Run(ctx, ws, false, call(WriteFile, map[string]any{"path": "x.go", "content": "x"}))
	if !r.IsError || ws["x.go"] != "" {
		t.Fatalf("read-only write = %+v", r)
	}
	r = Run(ctx, ws, true, call(WriteFile, map[string]any{"path": "x.go", "content": "package x\n"}))
	if r.IsError || ws["x.go"] != "package x\n" || !strings.Contains(r.Summary, "wrote x.go") {
		t.Fatalf("write = %+v", r)
	}
	r = Run(ctx, ws, true, call(DeleteFile, map[string]any{"path": "x.go"}))
	if _, ok := ws["x.go"]; r.IsError || ok {
		t.Fatalf("delete = %+v", r)
	}
	r = Run(ctx, ws, true, llm.ToolCall{Name: WriteFile, Input: json.RawMessage(`{bad`)})
	if !r.IsError {
		t.Fatalf("bad json accepted")
	}
	r = Run(ctx, ws, true, call("rm_rf", map[string]any{}))
	if !r.IsError {
		t.Fatalf("unknown tool accepted")
	}
}

func TestReadPagesLongFiles(t *testing.T) {
	line := strings.Repeat("x", 999) + "\n"
	text := strings.Repeat(line, 250) // 250,000 characters
	out := page(text, 1, 0)
	if len(out) > maxRead+200 || !strings.Contains(out, "continue with offset 31") {
		t.Fatalf("first page len %d, tail %q", len(out), out[len(out)-80:])
	}
	if out := page(text, 300, 0); !strings.Contains(out, "250 lines") {
		t.Fatalf("past end = %q", out)
	}
}

// TestLineRangesAndGlobs checks issue #56: read_file takes a line range and
// list_files and search_files a glob.
func TestLineRangesAndGlobs(t *testing.T) {
	ctx := context.Background()
	ws := memWS{"a.go": "1\n2\n3\n4\n5\n", "web/b.go": "x TODO\n", "web/c.html": "TODO\n", "README.md": "TODO\n"}
	r := Run(ctx, ws, false, call(ReadFile, map[string]any{"path": "a.go", "offset": 2, "limit": 2}))
	if r.IsError || r.Content != "2\n3\n\n… (lines 2-3 of 5)" || r.Summary != "read a.go (lines 2-3)" {
		t.Fatalf("range = %+v", r)
	}
	r = Run(ctx, ws, false, call(ListFiles, map[string]any{"glob": "*.go"}))
	if r.IsError || r.Content != "a.go\nweb/b.go" || !strings.Contains(r.Summary, "matching *.go") {
		t.Fatalf("list glob = %+v", r)
	}
	r = Run(ctx, ws, false, call(SearchFiles, map[string]any{"pattern": "TODO", "glob": "web/*.go"}))
	if r.IsError || r.Content != "web/b.go:1: x TODO\n" {
		t.Fatalf("search glob = %+v", r)
	}
	if r = Run(ctx, ws, false, call(ListFiles, map[string]any{"glob": "["})); !r.IsError {
		t.Fatal("bad glob accepted")
	}
}

// TestEditFile checks issue #55: edit_file replaces an exact, unique snippet.
func TestEditFile(t *testing.T) {
	ctx := context.Background()
	ws := memWS{"a.go": "x := 1\ny := 1\n"}
	edit := func(write bool, in map[string]any) llm.ToolResult { return Run(ctx, ws, write, call(EditFile, in)) }
	if r := edit(false, map[string]any{"path": "a.go", "old_string": "x := 1", "new_string": "x := 2"}); !r.IsError {
		t.Fatal("read-only edit accepted")
	}
	if r := edit(true, map[string]any{"path": "a.go", "old_string": ":= 1", "new_string": ":= 2"}); !r.IsError || !strings.Contains(r.Content, "2 times") {
		t.Fatalf("ambiguous edit = %+v", r)
	}
	if r := edit(true, map[string]any{"path": "a.go", "old_string": "z", "new_string": "w"}); !r.IsError || !strings.Contains(r.Content, "not found") {
		t.Fatalf("missing snippet = %+v", r)
	}
	if r := edit(true, map[string]any{"path": "a.go", "old_string": "x := 1", "new_string": "x := 2"}); r.IsError || ws["a.go"] != "x := 2\ny := 1\n" {
		t.Fatalf("edit = %+v, file %q", r, ws["a.go"])
	}
	if r := edit(true, map[string]any{"path": "a.go", "old_string": ":= ", "new_string": "= ", "replace_all": true}); r.IsError ||
		ws["a.go"] != "x = 2\ny = 1\n" || r.Summary != "edited a.go (2 replacements)" {
		t.Fatalf("replace all = %+v, file %q", r, ws["a.go"])
	}
	if r := edit(true, map[string]any{"path": "nope.go", "old_string": "a", "new_string": "b"}); !r.IsError {
		t.Fatal("edit of a missing file accepted")
	}
}
