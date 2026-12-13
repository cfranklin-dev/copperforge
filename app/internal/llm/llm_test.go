package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

const sseBody = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":12,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":7}}

event: message_stop
data: {"type":"message_stop"}

`

type captured struct {
	headers http.Header
	body    map[string]any
}

func fakeAPI(t *testing.T, status int, body string) (*httptest.Server, *captured) {
	t.Helper()
	c := &captured{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.headers = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		c.body = map[string]any{}
		_ = json.Unmarshal(b, &c.body)
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts, c
}

func staticKey(k string) KeyFunc {
	return func(context.Context) (string, error) { return k, nil }
}

func TestGenerateStreamsAndSendsSupportedParams(t *testing.T) {
	ts, got := fakeAPI(t, http.StatusOK, sseBody)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))

	var deltas []string
	res, err := c.Generate(context.Background(), Request{
		Model:     Lookup(Catalog(nil), "claude-opus-5-5"),
		System:    "be brief",
		Prompt:    "hi",
		Effort:    "high",
		MaxTokens: 1000,
		Fallbacks: true,
	}, func(s string) { deltas = append(deltas, s) })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "Hello world" || strings.Join(deltas, "") != "Hello world" {
		t.Fatalf("text %q deltas %q", res.Text, deltas)
	}
	if res.StopReason != "end_turn" || res.InputTokens != 12 || res.OutputTokens != 7 || res.ServedModel != "claude-opus-5-5" {
		t.Fatalf("unexpected result %+v", res)
	}
	// SDK v2 sends the key as a bearer token (older versions used x-api-key).
	if got.headers.Get("Authorization") != "Bearer sk-test" && got.headers.Get("X-Api-Key") != "sk-test" {
		t.Errorf("API key header not sent: %v", got.headers)
	}
	if !strings.Contains(got.headers.Get("Anthropic-Beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("beta header %q", got.headers.Get("Anthropic-Beta"))
	}
	if got.body["fallbacks"] != "default" {
		t.Errorf("fallbacks = %v", got.body["fallbacks"])
	}
	oc, _ := got.body["output_config"].(map[string]any)
	if oc["effort"] != "high" {
		t.Errorf("output_config = %v", got.body["output_config"])
	}
	if got.body["stream"] != true {
		t.Error("expected streaming request")
	}
	if _, ok := got.body["thinking"]; ok {
		t.Error("thinking must be left unset")
	}
}

func TestUnsupportedParamsAreOmitted(t *testing.T) {
	ts, got := fakeAPI(t, http.StatusOK, sseBody)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	// Haiku: effort yes, fallbacks no. Unknown model: neither.
	if _, err := c.Generate(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-haiku-5-5"), Prompt: "x", Effort: "low", Fallbacks: true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.body["fallbacks"]; ok {
		t.Error("fallbacks sent to a model without support")
	}
	if _, err := c.Generate(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-custom-1"), Prompt: "x", Effort: "low", Fallbacks: true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.body["output_config"]; ok {
		t.Error("effort sent to an unknown model")
	}
	// Unknown model: no task budget or context editing either.
	if _, err := c.Generate(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-custom-1"), Prompt: "x",
		Tools: []Tool{{Name: "t"}}, TaskBudget: 50_000, ClearToolUses: true, Compact: true}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.body["context_management"]; ok {
		t.Error("context management sent to an unknown model")
	}
	if _, ok := got.body["output_config"]; ok {
		t.Error("task budget sent to an unknown model")
	}
	// Claude Sonnet 5 has no task budgets; budgets below the minimum are never sent.
	for _, req := range []Request{
		{Model: Lookup(Catalog(nil), "claude-sonnet-5"), TaskBudget: 50_000},
		{Model: Lookup(Catalog(nil), "claude-opus-5-5"), TaskBudget: MinTaskBudget - 1},
	} {
		req.Prompt, req.Tools = "x", []Tool{{Name: "t"}}
		if _, err := c.Generate(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
		if _, ok := got.body["output_config"]; ok {
			t.Errorf("%s: task budget %d sent", req.Model.ID, req.TaskBudget)
		}
	}
}

func TestErrorsAreDescribed(t *testing.T) {
	ts, _ := fakeAPI(t, http.StatusUnauthorized, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	c := NewAnthropic(staticKey("sk-bad"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	_, err := c.Generate(context.Background(), Request{Model: Model{ID: "claude-opus-5-5"}, Prompt: "x"}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	d := Describe(err)
	if !strings.Contains(d, "401") || !strings.Contains(d, "API key was rejected") {
		t.Fatalf("Describe = %q", d)
	}
}

func TestNoKey(t *testing.T) {
	c := NewAnthropic(staticKey(""))
	if _, err := c.Generate(context.Background(), Request{Model: Model{ID: "claude-opus-5-5"}}, nil); err != ErrNoAPIKey {
		t.Fatalf("err = %v", err)
	}
}

func TestCatalogAndValidation(t *testing.T) {
	cat := Catalog([]Model{{ID: "claude-opus-5-5", DisplayName: "Live Opus", Efforts: []string{"low"}}, {ID: "claude-new-9", DisplayName: "New"}})
	if m := Lookup(cat, "claude-opus-5-5"); m.DisplayName != "Live Opus" || !m.Fallbacks || m.SupportsEffort("high") {
		t.Fatalf("live data not merged: %+v", m)
	}
	// A live entry without effort data keeps the built-in effort list.
	if m := Lookup(Catalog([]Model{{ID: "claude-sonnet-5-5", DisplayName: "Sonnet"}}), "claude-sonnet-5-5"); !m.SupportsEffort("high") {
		t.Fatalf("effort support lost after refresh: %+v", m)
	}
	if m := Lookup(cat, "claude-new-9"); m.ID == "" || m.Fallbacks {
		t.Fatalf("discovered model wrong: %+v", m)
	}
	for id, want := range map[string]bool{"claude-opus-5-5": true, "gpt-4": false, "claude-x y": false, "": false} {
		if ValidModelID(id) != want {
			t.Errorf("ValidModelID(%q) != %v", id, want)
		}
	}
}

func TestConversationAndCachedSystem(t *testing.T) {
	ts, got := fakeAPI(t, http.StatusOK, sseBody)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	req := Request{
		Model:        Lookup(Catalog(nil), "claude-opus-5-5"),
		System:       "BASE\nbe brief",
		SystemPrefix: "BASE\n",
		Prompt:       "ignored",
		Compact:      true,
		Messages: []Message{{Role: "user", Text: "hi"}, {Role: "assistant", Text: "hello", Compaction: `{"type":"compaction","content":"summary"}`},
			{Role: "user", Text: "again"}},
	}
	if _, err := c.Generate(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got.body["messages"])
	var msgs []struct {
		Role    string `json:"role"`
		Content []struct {
			Type    string `json:"type"`
			Text    string `json:"text"`
			Content string `json:"content"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b, &msgs); err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 || msgs[0].Role != "user" || msgs[1].Role != "assistant" || len(msgs[1].Content) != 2 ||
		msgs[1].Content[0].Type != "compaction" || msgs[1].Content[0].Content != "summary" ||
		msgs[1].Content[1].Text != "hello" || msgs[2].Content[0].Text != "again" {
		t.Fatalf("messages = %s", b)
	}
	// Issue #51: the static prefix and the rest are separate cached blocks.
	sys, _ := json.Marshal(got.body["system"])
	var blocks []struct {
		Text         string         `json:"text"`
		CacheControl map[string]any `json:"cache_control"`
	}
	_ = json.Unmarshal(sys, &blocks)
	if len(blocks) != 2 || blocks[0].Text != "BASE\n" || blocks[1].Text != "be brief" || blocks[0].CacheControl == nil || blocks[1].CacheControl == nil {
		t.Fatalf("system = %s", sys)
	}
	// Issue #50: automatic caching on every request.
	if cc, _ := got.body["cache_control"].(map[string]any); cc["type"] != "ephemeral" {
		t.Fatalf("top-level cache_control = %v", got.body["cache_control"])
	}
	// Issue #58: compaction for conversations.
	cm, _ := json.Marshal(got.body["context_management"])
	if !strings.Contains(string(cm), `"compact_20260112"`) || !strings.Contains(got.headers.Get("Anthropic-Beta"), "compact-2026-01-12") {
		t.Fatalf("context_management = %s, betas %q", cm, got.headers.Get("Anthropic-Beta"))
	}
}

// TestSystemWithoutPrefix checks that a prompt without a matching prefix is
// sent as one cached block.
func TestSystemWithoutPrefix(t *testing.T) {
	for _, prefix := range []string{"", "OTHER", "be brief"} {
		b := systemBlocks("be brief", prefix)
		if len(b) != 1 || b[0].Text != "be brief" {
			t.Fatalf("prefix %q: %+v", prefix, b)
		}
	}
	if systemBlocks("  ", "x") != nil {
		t.Fatal("empty system must send no blocks")
	}
}

const cachedSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_c","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":5,"cache_read_input_tokens":900,"cache_creation_input_tokens":100,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"compaction","content":"","encrypted_content":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"compaction_delta","content":"earlier turns, summarised"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3,"iterations":[{"type":"compaction","input_tokens":40,"output_tokens":20,"cache_read_input_tokens":0,"cache_creation_input_tokens":0},{"type":"message","input_tokens":5,"output_tokens":3,"cache_read_input_tokens":900,"cache_creation_input_tokens":100,"model":"claude-opus-5-5"}]}}

event: message_stop
data: {"type":"message_stop"}

`

// TestUsageSplitAndCompaction checks issue #49 (cache reads and writes are
// counted apart from uncached input, compaction iterations included) and
// that a compaction block is returned for storage (issue #58).
func TestUsageSplitAndCompaction(t *testing.T) {
	ts, _ := fakeAPI(t, http.StatusOK, cachedSSE)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	res, err := c.Generate(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-opus-5-5"), Prompt: "x", Compact: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.InputTokens != 45 || res.CacheReadTokens != 900 || res.CacheWriteTokens != 100 || res.OutputTokens != 23 || res.TotalInput() != 1045 {
		t.Fatalf("usage %+v", res)
	}
	if res.Text != "Hi" || res.FinalText != "Hi" || !strings.Contains(res.Compaction, "earlier turns, summarised") {
		t.Fatalf("result %+v", res)
	}
}

const toolUseSSE = `event: message_start
data: {"type":"message_start","message":{"id":"msg_t","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":20,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig123"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"path\":\"README.md\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`

// TestGenerateToolLoop checks the tool-use round trip: the tool runs, the
// assistant turn goes back whole (thinking block included) with the tool
// result in one user message, and usage is summed across requests.
func TestGenerateToolLoop(t *testing.T) {
	var bodies []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "text/event-stream")
		if len(bodies) == 1 {
			_, _ = io.WriteString(w, toolUseSSE)
		} else {
			_, _ = io.WriteString(w, sseBody)
		}
	}))
	t.Cleanup(ts.Close)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))

	var got ToolCall
	var deltas strings.Builder
	res, err := c.Generate(context.Background(), Request{
		Model:         Lookup(Catalog(nil), "claude-opus-5-5"),
		Prompt:        "summarise the readme",
		TaskBudget:    80_000,
		ClearToolUses: true,
		Tools: []Tool{{Name: "read_file", Description: "Read a file", Required: []string{"path"},
			Properties: map[string]any{"path": map[string]any{"type": "string"}}}},
		RunTool: func(ctx context.Context, call ToolCall) ToolResult {
			got = call
			return ToolResult{Content: "# Shop", Summary: "read README.md"}
		},
	}, func(s string) { deltas.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "read_file" || got.ID != "toolu_1" || !strings.Contains(string(got.Input), `"README.md"`) {
		t.Fatalf("tool call = %+v", got)
	}
	if len(bodies) != 2 {
		t.Fatalf("%d requests", len(bodies))
	}
	// Issues #58 and #59: context editing and a task budget in tool loops.
	cm, _ := json.Marshal(bodies[0]["context_management"])
	if !strings.Contains(string(cm), `"clear_tool_uses_20250919"`) || !strings.Contains(string(cm), `"clear_at_least":{"type":"input_tokens","value":30000}`) {
		t.Fatalf("context_management = %s", cm)
	}
	oc, _ := json.Marshal(bodies[0]["output_config"])
	if !strings.Contains(string(oc), `"task_budget":{"total":80000,"type":"tokens"}`) {
		t.Fatalf("output_config = %s", oc)
	}
	tools, _ := bodies[0]["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "read_file" {
		t.Fatalf("tools = %v", bodies[0]["tools"])
	}
	msgs := bodies[1]["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("second request has %d messages", len(msgs))
	}
	asst := msgs[1].(map[string]any)
	blocks := asst["content"].([]any)
	if asst["role"] != "assistant" || len(blocks) != 2 || blocks[0].(map[string]any)["type"] != "thinking" ||
		blocks[0].(map[string]any)["signature"] != "sig123" || blocks[1].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("assistant turn not sent back whole: %v", asst)
	}
	result := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if result["type"] != "tool_result" || result["tool_use_id"] != "toolu_1" {
		t.Fatalf("tool result = %v", result)
	}
	want := "> [tool] read README.md\n\nHello world"
	if res.Text != want || deltas.String() != want || res.FinalText != "Hello world" {
		t.Fatalf("text %q deltas %q", res.Text, deltas.String())
	}
	if res.ToolCalls != 1 || res.InputTokens != 32 || res.OutputTokens != 16 || res.StopReason != "end_turn" {
		t.Fatalf("result %+v", res)
	}
}

func TestGenerateToolTurnLimit(t *testing.T) {
	ts, _ := fakeAPI(t, http.StatusOK, toolUseSSE)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	n := 0
	_, err := c.Generate(context.Background(), Request{
		Model: Lookup(Catalog(nil), "claude-opus-5-5"), Prompt: "x", MaxToolTurns: 3,
		Tools:   []Tool{{Name: "read_file"}},
		RunTool: func(context.Context, ToolCall) ToolResult { n++; return ToolResult{Content: "x"} },
	}, nil)
	if !errors.Is(err, ErrToolTurns) || !strings.Contains(err.Error(), "3 requests") || n != 2 {
		t.Fatalf("err = %v after %d tool calls", err, n)
	}
}

// Issue #182: near the request limit the model is told to finish, after the
// tool results and without touching the system prompt.
func TestGenerateTurnNotes(t *testing.T) {
	var bodies []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		bodies = append(bodies, m)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, toolUseSSE)
	}))
	t.Cleanup(ts.Close)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	_, err := c.Generate(context.Background(), Request{
		Model: Lookup(Catalog(nil), "claude-opus-5-5"), System: "sys", Prompt: "x", MaxToolTurns: 12,
		Tools:   []Tool{{Name: "read_file"}},
		RunTool: func(context.Context, ToolCall) ToolResult { return ToolResult{Content: "x"} },
	}, nil)
	if !errors.Is(err, ErrToolTurns) || len(bodies) != 12 {
		t.Fatalf("err = %v after %d requests", err, len(bodies))
	}
	for i, body := range bodies {
		if i > 0 && !reflect.DeepEqual(body["system"], bodies[0]["system"]) {
			t.Fatalf("request %d changed the system prompt", i+1)
		}
		msgs := body["messages"].([]any)
		content := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
		left := len(bodies) - i // requests left, this one included
		last := content[len(content)-1].(map[string]any)
		if left != 10 && left != 3 {
			if i > 0 && len(content) != 1 {
				t.Fatalf("%d left: unexpected content %v", left, content)
			}
			continue
		}
		text, _ := last["text"].(string)
		if len(content) != 2 || content[0].(map[string]any)["type"] != "tool_result" || !strings.Contains(text, fmt.Sprintf("%d requests left", left)) {
			t.Fatalf("%d left: content %v", left, content)
		}
	}
}

// A reply written after the note can say that work is missing; the same line
// means nothing when the model was not told to wrap up (issue #182).
func TestGenerateUnfinished(t *testing.T) {
	for _, c := range []struct {
		max  int
		want string
	}{{4, "the tests"}, {30, ""}} {
		n := 0
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n++
			w.Header().Set("Content-Type", "text/event-stream")
			if n == 1 {
				_, _ = io.WriteString(w, toolUseSSE)
				return
			}
			_, _ = io.WriteString(w, strings.Replace(sseBody, `"text":" world"`, `"text":"\n[unfinished] the tests"`, 1))
		}))
		t.Cleanup(ts.Close)
		cl := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
		res, err := cl.Generate(context.Background(), Request{
			Model: Lookup(Catalog(nil), "claude-opus-5-5"), Prompt: "x", MaxToolTurns: c.max,
			Tools:   []Tool{{Name: "read_file"}},
			RunTool: func(context.Context, ToolCall) ToolResult { return ToolResult{Content: "x"} },
		}, nil)
		if err != nil || !strings.Contains(res.FinalText, "[unfinished] the tests") || res.Unfinished != c.want {
			t.Errorf("limit %d: unfinished %q, text %q, err %v", c.max, res.Unfinished, res.FinalText, err)
		}
	}
}

func TestCountTokens(t *testing.T) {
	var path string
	var body map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"input_tokens": 321, "context_management": null}`)
	}))
	t.Cleanup(ts.Close)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	n, err := c.CountTokens(context.Background(), Request{
		Model:     Lookup(Catalog(nil), "claude-opus-5-5"),
		System:    "be brief",
		Messages:  []Message{{Role: "user", Text: "hi"}, {Role: "assistant", Text: ""}, {Role: "user", Text: "more"}},
		Effort:    "high",
		MaxTokens: 1000,
		Fallbacks: true,
		Tools:     []Tool{{Name: "read_file", Description: "Read", Properties: map[string]any{"path": map[string]any{"type": "string"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n != 321 || path != "/v1/messages/count_tokens" {
		t.Fatalf("n = %d, path = %q", n, path)
	}
	if body["model"] != "claude-opus-5-5" || body["max_tokens"] != nil || body["fallbacks"] != nil || body["stream"] != nil {
		t.Errorf("body: %v", body)
	}
	sys, _ := body["system"].([]any)
	tools, _ := body["tools"].([]any)
	msgs, _ := body["messages"].([]any)
	if len(sys) != 1 || len(tools) != 1 || len(msgs) != 3 {
		t.Fatalf("system %v tools %v messages %v", sys, tools, msgs)
	}
	// Empty text blocks are rejected by the API, so they are replaced.
	if b, _ := json.Marshal(msgs[1]); !strings.Contains(string(b), `"text":"."`) {
		t.Errorf("empty message sent as %s", b)
	}
	// A blank single-turn prompt is replaced too.
	if _, err := c.CountTokens(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-opus-5-5")}); err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(body["messages"]); !strings.Contains(string(b), `"text":"."`) {
		t.Errorf("blank prompt sent as %s", b)
	}
}

// TestGenerateBatch checks issue #61: a tool-less Batch request is submitted
// to the Message Batches API, its ID reported before polling, and the result
// read when the batch ends; a resumed request polls the saved ID instead of
// submitting again.
func TestGenerateBatch(t *testing.T) {
	old := BatchPollInterval
	BatchPollInterval = time.Millisecond
	t.Cleanup(func() { BatchPollInterval = old })
	var created, polls int
	var submitted map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages/batches"):
			created++
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &submitted)
			_, _ = io.WriteString(w, `{"id":"msgbatch_1","type":"message_batch","processing_status":"in_progress"}`)
		case strings.HasSuffix(r.URL.Path, "/results"):
			w.Header().Set("Content-Type", "application/x-jsonl")
			_, _ = io.WriteString(w, `{"custom_id":"step","result":{"type":"succeeded","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"batched answer"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"cache_read_input_tokens":7,"output_tokens":4}}}}`+"\n")
		case strings.HasSuffix(r.URL.Path, "/messages/batches/msgbatch_1"):
			polls++
			status := "in_progress"
			if polls >= 2 {
				status = "ended"
			}
			_, _ = io.WriteString(w, `{"id":"msgbatch_1","type":"message_batch","processing_status":"`+status+`"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	var saved string
	var deltas strings.Builder
	res, err := c.Generate(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-opus-5-5"), System: "sys", Prompt: "x",
		Batch: true, OnBatch: func(id string) { saved = id }}, func(s string) { deltas.WriteString(s) })
	if err != nil {
		t.Fatal(err)
	}
	if created != 1 || saved != "msgbatch_1" || res.Text != "batched answer" || res.FinalText != "batched answer" ||
		deltas.String() != "batched answer" || res.InputTokens != 3 || res.CacheReadTokens != 7 || res.OutputTokens != 4 {
		t.Fatalf("created %d saved %q res %+v", created, saved, res)
	}
	reqs, _ := submitted["requests"].([]any)
	if len(reqs) != 1 {
		t.Fatalf("submitted %v", submitted)
	}
	params := reqs[0].(map[string]any)["params"].(map[string]any)
	if params["model"] != "claude-opus-5-5" || params["system"] == nil {
		t.Fatalf("batch params %v", params)
	}
	if _, err := c.Generate(context.Background(), Request{Model: Lookup(Catalog(nil), "claude-opus-5-5"), Prompt: "x",
		Batch: true, BatchID: "msgbatch_1"}, nil); err != nil || created != 1 {
		t.Fatalf("resume: err %v, created %d", err, created)
	}
}

// TestCompactionNeedsSupport checks that a stored compaction block is sent
// as a compaction block only with the compaction beta: models without it
// get the summary as text, and token counting sends the beta along.
func TestCompactionNeedsSupport(t *testing.T) {
	msgs := []Message{{Role: "user", Text: "two"}, {Role: "assistant", Text: "r2", Compaction: `{"type":"compaction","content":"earlier"}`},
		{Role: "user", Text: "three"}}
	p := buildParams(Request{Model: Lookup(Catalog(nil), "claude-custom-1"), Messages: msgs, Compact: true})
	b, _ := json.Marshal(p.Messages[1])
	if strings.Contains(string(b), `"compaction"`) || !strings.Contains(string(b), `[Summary of the earlier conversation]\nearlier\n\nr2`) ||
		len(p.ContextManagement.Edits) != 0 {
		t.Fatalf("unsupported model got %s", b)
	}
	c := countParams(Request{Model: Lookup(Catalog(nil), "claude-opus-5-5"), Messages: msgs, Compact: true})
	if len(c.Betas) != 1 || c.Betas[0] != "compact-2026-01-12" || len(c.ContextManagement.Edits) != 1 {
		t.Fatalf("count params betas %v edits %d", c.Betas, len(c.ContextManagement.Edits))
	}
}

// TestProgressUpdates checks issue #62: tool loops with an OnProgress
// callback ask models that support it for thinking display "updates", and
// non-empty thinking blocks are read back as progress updates.
func TestProgressUpdates(t *testing.T) {
	cat := Catalog(nil)
	tools := []Tool{{Name: "read_file", Properties: map[string]any{}}}
	on := func(string) {}
	raw := func(p any) string { b, _ := json.Marshal(p); return string(b) }

	got := raw(buildParams(Request{Model: Lookup(cat, "claude-opus-5-5"), Prompt: "x", Tools: tools, OnProgress: on}))
	if !strings.Contains(got, `"thinking":{"display":"updates","type":"adaptive"}`) && !strings.Contains(got, `"thinking":{"type":"adaptive","display":"updates"}`) {
		t.Fatalf("no updates display: %s", got)
	}
	if p := buildParams(Request{Model: Lookup(cat, "claude-opus-5-5"), Prompt: "x", Tools: tools, OnProgress: on}); !slices.Contains(p.Betas, anthropic.AnthropicBetaThinkingDisplayUpdates2026_08_18) {
		t.Fatal("beta missing")
	}
	for name, req := range map[string]Request{
		"no callback": {Model: Lookup(cat, "claude-opus-5-5"), Prompt: "x", Tools: tools},
		"no tools":    {Model: Lookup(cat, "claude-opus-5-5"), Prompt: "x", OnProgress: on},
		"haiku":       {Model: Lookup(cat, "claude-haiku-5-5"), Prompt: "x", Tools: tools, OnProgress: on},
	} {
		if s := raw(buildParams(req)); strings.Contains(s, `"thinking"`) {
			t.Errorf("%s: thinking sent: %s", name, s)
		}
	}

	var msg anthropic.BetaMessage
	if err := json.Unmarshal([]byte(`{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use","content":[
		{"type":"thinking","thinking":"","signature":"a"},
		{"type":"thinking","thinking":"[action] Reading main.go.","signature":"b"},
		{"type":"thinking","thinking":"This part of the response was interrupted before it finished.","signature":"c"},
		{"type":"tool_use","id":"t","name":"read_file","input":{}}],"usage":{"input_tokens":1,"output_tokens":1}}`), &msg); err != nil {
		t.Fatal(err)
	}
	var u []string
	for _, b := range msg.Content {
		if s := progressUpdate(b); s != "" {
			u = append(u, s)
		}
	}
	if len(u) != 1 || u[0] != "[action] Reading main.go." {
		t.Fatalf("updates %q", u)
	}
}

// TestGenerateReportsBlocksAsTheyHappen covers issue #156: a progress note
// is passed on when its thinking block ends and block starts are reported
// as they arrive, while the rest of the turn is still streaming, and the
// result records when the output began.
func TestGenerateReportsBlocksAsTheyHappen(t *testing.T) {
	cut := strings.Index(toolUseSSE, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1")
	first := strings.Replace(toolUseSSE[:cut], `"signature":"sig123"}}`,
		`"signature":"sig123"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"[action] Reading the README."}}`, 1)
	rest := toolUseSSE[cut:]
	release := make(chan struct{})
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "text/event-stream")
		if calls > 1 {
			_, _ = io.WriteString(w, sseBody)
			return
		}
		_, _ = io.WriteString(w, first)
		w.(http.Flusher).Flush()
		select { // the turn stays open until the test has seen the note
		case <-release:
		case <-time.After(30 * time.Second):
			t.Error("the progress note was held back until the turn ended")
		}
		_, _ = io.WriteString(w, rest)
	}))
	t.Cleanup(ts.Close)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))

	var seen []string
	res, err := c.Generate(context.Background(), Request{
		Model: Lookup(Catalog(nil), "claude-opus-5-5"), Prompt: "x",
		Tools: []Tool{{Name: "read_file"}},
		RunTool: func(context.Context, ToolCall) ToolResult {
			seen = append(seen, "ran")
			return ToolResult{Content: "x"}
		},
		OnBlockStart: func(kind BlockKind, tool string) {
			seen = append(seen, "start "+string(kind)+" "+tool)
		},
		OnProgress: func(text string) {
			seen = append(seen, "note "+text)
			close(release) // panics if the note were reported twice
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"start thinking ", "note [action] Reading the README.", "start tool_use read_file", "ran"}
	if !slices.Equal(seen, want) {
		t.Fatalf("seen %q, want %q", seen, want)
	}
	tm := res.Timing
	if tm.Requests != 2 || tm.FirstEvent <= 0 || tm.FirstBlock < tm.FirstEvent || tm.FirstText < tm.FirstBlock {
		t.Fatalf("timing %+v", tm)
	}
}

// TestGenerateContinueStopsToolLoop covers issue #92: Continue sees the
// usage so far after a tool-use turn and can stop the loop before its tools
// run.
func TestGenerateContinueStopsToolLoop(t *testing.T) {
	ts, _ := fakeAPI(t, http.StatusOK, toolUseSSE)
	c := NewAnthropic(staticKey("sk-test"), option.WithBaseURL(ts.URL), option.WithMaxRetries(0))
	stop := errors.New("over budget")
	ran, checks := 0, 0
	res, err := c.Generate(context.Background(), Request{
		Model: Lookup(Catalog(nil), "claude-opus-5-5"), Prompt: "x",
		Tools:   []Tool{{Name: "read_file"}},
		RunTool: func(context.Context, ToolCall) ToolResult { ran++; return ToolResult{Content: "x"} },
		Continue: func(sofar Result) error {
			checks++
			if sofar.TotalInput()+sofar.OutputTokens == 0 {
				t.Error("Continue got no usage")
			}
			if checks == 2 {
				return stop
			}
			return nil
		},
	}, nil)
	if err != stop || ran != 1 || checks != 2 || res.OutputTokens == 0 {
		t.Fatalf("err = %v, %d tool runs, %d checks, result %+v", err, ran, checks, res)
	}
}

func TestTotalCost(t *testing.T) {
	c, unpriced := TotalCost([]Usage{
		{Model: "claude-opus-5-5", Input: 1_000_000, Output: 100_000}, // 4 + 2
		{Model: "claude-opus-5-5", CacheRead: 1_000_000, Batch: true}, // 0.2 / 2
		{Model: "my-custom-model", Input: 500, Output: 20},
	})
	if c < 6.0999 || c > 6.1001 || unpriced != 520 {
		t.Fatalf("cost %v unpriced %d", c, unpriced)
	}
}

func TestToolResultImages(t *testing.T) {
	b := toolResultBlock("tu1", "Image 1 of 1", ToolResult{Images: []Image{{MediaType: "image/png", Data: []byte("abc")}}})
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	got := string(raw)
	for _, want := range []string{`"tool_use_id":"tu1"`, `"text":"Image 1 of 1"`, `"type":"image"`, `"media_type":"image/png"`, `"data":"YWJj"`, `"type":"base64"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
}

// TestOutputSchema checks that a schema asks for structured output and that
// requests without one carry no format (issue #106).
func TestOutputSchema(t *testing.T) {
	cat := Catalog(nil)
	raw := func(p any) string { b, _ := json.Marshal(p); return string(b) }
	schema := map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}},
		"required": []string{"a"}, "additionalProperties": false}
	got := raw(buildParams(Request{Model: Lookup(cat, "claude-sonnet-5-5"), Prompt: "x", OutputSchema: schema}))
	for _, want := range []string{`"format":{"schema":{`, `"type":"json_schema"`, `"additionalProperties":false`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if got := raw(buildParams(Request{Model: Lookup(cat, "claude-sonnet-5-5"), Prompt: "x"})); strings.Contains(got, `"format"`) {
		t.Errorf("format without a schema: %s", got)
	}
}

func TestOutputBlankLines(t *testing.T) {
	// Issue #158: tool lines back to back, one blank line around text,
	// blank-line runs collapsed, the same result in any chunking.
	write := func(o *Output, chunk int) {
		text := "\n\nFirst.\n\n\n\nStill first.\n"
		for i := 0; i < len(text); i += chunk {
			o.Text(text[i:min(i+chunk, len(text))])
		}
		o.Tool("read a.go")
		o.Tool("read b.go")
		o.Text("\n\n\nDone.")
	}
	want := "First.\n\nStill first.\n\n> [tool] read a.go\n> [tool] read b.go\n\nDone."
	for _, chunk := range []int{1, 2, 5, 100} {
		var emitted strings.Builder
		o := Output{Emit: func(s string) { emitted.WriteString(s) }}
		write(&o, chunk)
		if o.String() != want || emitted.String() != want {
			t.Fatalf("chunk %d: got %q emitted %q", chunk, o.String(), emitted.String())
		}
	}
	if got := CollapseBlankLines("a\n\n\n\nb"); got != "a\n\nb" {
		t.Fatalf("CollapseBlankLines = %q", got)
	}
}
