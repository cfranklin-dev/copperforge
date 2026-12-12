package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testServer() *Server {
	return &Server{Name: "t", Version: "1", Instructions: "read me",
		Tools: []Tool{{Name: "echo", Description: "d", Annotations: Annotations{ReadOnly: true},
			Run: func(_ context.Context, args json.RawMessage) Result { return Result{Text: string(args)} }}},
		Prompts: []Prompt{{Name: "p", Render: func(_ context.Context, a map[string]string) (string, error) {
			if a["x"] == "" {
				return "", errors.New("x is required")
			}
			return "do " + a["x"], nil
		}}},
		Resources: func(context.Context) ([]Resource, error) { return []Resource{{URI: "a://1", Name: "one"}}, nil },
		ReadResource: func(_ context.Context, uri string) (string, error) {
			if uri != "a://1" {
				return "", ErrNoResource
			}
			return "text", nil
		}}
}

func TestProtocol(t *testing.T) {
	s := testServer()
	for _, c := range []struct {
		method, body string
		status       int
		want         string
	}{
		{"GET", "", 405, "use POST"},
		{"DELETE", "", 405, ""},
		{"POST", "{", 400, "-32700"},
		{"POST", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, 400, "-32600"},
		{"POST", `{"id":1,"method":"ping"}`, 400, "-32600"},
		{"POST", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, 202, ""},
		{"POST", `{"jsonrpc":"2.0","id":"a","method":"server/discover"}`, 404, `"id":"a","error":{"code":-32601`},
		{"POST", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`, 200, `"protocolVersion":"2025-06-18"`},
		{"POST", `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, 200, `"protocolVersion":"2025-11-25"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, 200, `"id":1,"result":{}`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 200, `"readOnlyHint":true`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo","arguments":{"a":1}}}`, 200, `"text":"{\"a\":1}"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"echo"}}`, 200, `"text":"{}"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"no"}}`, 200, "-32602"},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"prompts/list"}`, 200, `"name":"p"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"p","arguments":{"x":"it"}}}`, 200, `"text":"do it"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"p"}}`, 200, "x is required"},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, 200, `"uri":"a://1"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"a://1"}}`, 200, `"text":"text"`},
		{"POST", `{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"a://2"}}`, 200, "-32002"},
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(c.method, "/mcp", strings.NewReader(c.body)))
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s %s: %d %s, want %d with %q", c.method, c.body, rec.Code, rec.Body, c.status, c.want)
		}
		if rec.Code == http.StatusOK && !json.Valid(rec.Body.Bytes()) {
			t.Errorf("%s: invalid JSON", c.body)
		}
	}
}
