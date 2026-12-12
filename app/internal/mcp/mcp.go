// Package mcp is a small Model Context Protocol server over HTTP (issue
// #174): stateless, JSON responses only (no event stream), with tools,
// prompts and resources. The caller authenticates requests first; tools
// come from the caller too, so this package knows nothing of Copperforge.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
)

// versions are the protocol revisions served, newest first. Newer ones
// without the initialize handshake are declined; clients fall back.
var versions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

// Annotations tell the client what a tool does to the world, so it can
// decide when to ask its user.
type Annotations struct {
	ReadOnly    bool `json:"readOnlyHint"`
	Destructive bool `json:"destructiveHint"`
	Idempotent  bool `json:"idempotentHint"`
	OpenWorld   bool `json:"openWorldHint"`
}

// Tool is one tool. Run gets the raw arguments ("{}" when absent).
type Tool struct {
	Name        string
	Title       string
	Description string
	Properties  map[string]any
	Required    []string
	Annotations Annotations
	Run         func(ctx context.Context, args json.RawMessage) Result
}

// Result is a tool's answer. Errors are shown to the model, which can
// correct itself.
type Result struct {
	Text    string
	IsError bool
}

// Argument is a prompt's argument.
type Argument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
}

// Prompt is a prompt template; Claude Code offers it as a slash command.
type Prompt struct {
	Name        string     `json:"name"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Arguments   []Argument `json:"arguments"`
	// Render returns the user message.
	Render func(ctx context.Context, args map[string]string) (string, error) `json:"-"`
}

// Resource is a document the client's user can attach.
type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	MIMEType    string `json:"mimeType"`
}

// Server answers MCP requests.
type Server struct {
	Name, Title, Version string
	Instructions         string
	Tools                []Tool
	Prompts              []Prompt
	// Resources lists the resources; ReadResource returns one's text, or
	// ErrNoResource.
	Resources    func(ctx context.Context) ([]Resource, error)
	ReadResource func(ctx context.Context, uri string) (string, error)
}

// ErrNoResource is returned by ReadResource for an unknown URI.
var ErrNoResource = errors.New("resource not found")

// JSON-RPC error codes.
const (
	codeParse    = -32700
	codeRequest  = -32600
	codeMethod   = -32601
	codeParams   = -32602
	codeInternal = -32603
	codeResource = -32002
)

type request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func reply(w http.ResponseWriter, status int, res response) {
	res.JSONRPC = "2.0"
	if len(res.ID) == 0 {
		res.ID = json.RawMessage("null")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(res)
}

// ServeHTTP handles one message. There are no sessions and no server
// messages, so only POST is supported.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "this MCP server has no event stream or sessions: use POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		reply(w, http.StatusRequestEntityTooLarge, response{Error: &rpcError{codeRequest, "the request is too large"}})
		return
	}
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		code, msg := codeParse, "the body is not a JSON-RPC message"
		if json.Valid(body) {
			code, msg = codeRequest, "send one JSON-RPC message per request"
		}
		reply(w, http.StatusBadRequest, response{Error: &rpcError{code, msg}})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		reply(w, http.StatusBadRequest, response{ID: req.ID, Error: &rpcError{codeRequest, "not a JSON-RPC 2.0 request"}})
		return
	}
	if len(req.ID) == 0 { // a notification: nothing to do
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rerr := s.call(r.Context(), req)
	if rerr != nil {
		status := http.StatusOK
		if rerr.Code == codeMethod {
			status = http.StatusNotFound
		}
		reply(w, status, response{ID: req.ID, Error: rerr})
		return
	}
	reply(w, http.StatusOK, response{ID: req.ID, Result: result})
}

func (s *Server) call(ctx context.Context, req request) (any, *rpcError) {
	var p struct {
		ProtocolVersion string          `json:"protocolVersion"`
		Name            string          `json:"name"`
		Arguments       json.RawMessage `json:"arguments"`
		URI             string          `json:"uri"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &rpcError{codeParams, "invalid params: " + err.Error()}
		}
	}
	switch req.Method {
	case "initialize":
		v := p.ProtocolVersion
		if !slices.Contains(versions, v) {
			v = versions[0]
		}
		caps := map[string]any{"tools": map[string]any{}}
		if len(s.Prompts) > 0 {
			caps["prompts"] = map[string]any{}
		}
		if s.Resources != nil {
			caps["resources"] = map[string]any{}
		}
		return map[string]any{"protocolVersion": v, "capabilities": caps,
			"serverInfo":   map[string]any{"name": s.Name, "title": s.Title, "version": s.Version},
			"instructions": s.Instructions}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := make([]map[string]any, 0, len(s.Tools))
		for _, t := range s.Tools {
			props, required := t.Properties, t.Required
			if props == nil {
				props = map[string]any{}
			}
			if required == nil {
				required = []string{}
			}
			tools = append(tools, map[string]any{"name": t.Name, "title": t.Title, "description": t.Description, "annotations": t.Annotations,
				"inputSchema": map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}})
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		for _, t := range s.Tools {
			if t.Name == p.Name {
				args := p.Arguments
				if len(args) == 0 || string(args) == "null" {
					args = json.RawMessage("{}")
				}
				res := t.Run(ctx, args)
				return map[string]any{"content": []map[string]any{{"type": "text", "text": res.Text}}, "isError": res.IsError}, nil
			}
		}
		return nil, &rpcError{codeParams, "unknown tool: " + p.Name}
	case "prompts/list":
		list := s.Prompts
		if list == nil {
			list = []Prompt{}
		}
		return map[string]any{"prompts": list}, nil
	case "prompts/get":
		for _, pr := range s.Prompts {
			if pr.Name != p.Name {
				continue
			}
			args := map[string]string{}
			if len(p.Arguments) > 0 {
				if err := json.Unmarshal(p.Arguments, &args); err != nil {
					return nil, &rpcError{codeParams, "prompt arguments must be strings"}
				}
			}
			text, err := pr.Render(ctx, args)
			if err != nil {
				return nil, &rpcError{codeParams, err.Error()}
			}
			return map[string]any{"description": pr.Description, "messages": []map[string]any{
				{"role": "user", "content": map[string]any{"type": "text", "text": text}}}}, nil
		}
		return nil, &rpcError{codeParams, "unknown prompt: " + p.Name}
	case "resources/list":
		if s.Resources == nil {
			return map[string]any{"resources": []Resource{}}, nil
		}
		list, err := s.Resources(ctx)
		if err != nil {
			return nil, &rpcError{codeInternal, "the resources could not be listed"}
		}
		if list == nil {
			list = []Resource{}
		}
		return map[string]any{"resources": list}, nil
	case "resources/templates/list":
		return map[string]any{"resourceTemplates": []any{}}, nil
	case "resources/read":
		if s.ReadResource == nil {
			return nil, &rpcError{codeResource, ErrNoResource.Error()}
		}
		text, err := s.ReadResource(ctx, p.URI)
		if errors.Is(err, ErrNoResource) {
			return nil, &rpcError{codeResource, err.Error()}
		}
		if err != nil {
			return nil, &rpcError{codeInternal, "the resource could not be read"}
		}
		return map[string]any{"contents": []map[string]any{{"uri": p.URI, "mimeType": "text/markdown", "text": text}}}, nil
	}
	return nil, &rpcError{codeMethod, "method not found: " + req.Method}
}
