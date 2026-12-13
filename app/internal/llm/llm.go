package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Message is one turn of a multi-turn conversation.
type Message struct {
	Role string // "user" or "assistant"
	Text string
	// Compaction is the raw JSON of a compaction block an assistant turn
	// started with (server-side compaction, issue #58). It is sent back
	// before Text so the API can replace the history it summarises.
	Compaction string
}

// Request is a generation request: a single-turn prompt for a workflow step,
// or a conversation when Messages is set (Prompt is then ignored).
type Request struct {
	Model    Model
	System   string
	Prompt   string
	Messages []Message
	// SystemPrefix, when System starts with it, is sent as a separate first
	// system block with its own cache breakpoint (issue #51): the static base
	// prompt, shared by every agent with the same modules, is then cached
	// once however the per-agent and per-project rest varies. Every request
	// also uses automatic prompt caching (issue #50).
	SystemPrefix string
	Effort       string
	MaxTokens    int64
	Fallbacks    bool // use server-side refusal fallbacks when the model supports them
	// OutputSchema, when set, asks for structured output (issue #106): the
	// reply text is JSON matching this JSON Schema object. Callers must still
	// validate the reply; the schema only shapes it.
	OutputSchema map[string]any

	// Tools the model may call (issue #23). When set, Generate runs the
	// tool-use loop: each tool call is executed with RunTool and its result
	// sent back, until the model stops asking for tools or MaxToolTurns
	// requests have been made.
	Tools        []Tool
	RunTool      ToolFunc
	MaxToolTurns int // 0 = DefaultMaxToolTurns
	// TaskBudget is a token budget for the whole tool loop (issue #59), sent
	// only to models that support it and only when at least MinTaskBudget.
	TaskBudget int64
	// ClearToolUses turns on context editing in tool loops (issue #58): once
	// the input passes ClearTrigger tokens, old tool results are cleared in
	// batches of at least ClearAtLeast tokens.
	ClearToolUses bool
	// Compact turns on server-side compaction (issue #58): the API
	// summarises earlier turns when a conversation grows long.
	Compact bool
	// OnProgress receives each progress update the model wrote between
	// tool calls (issue #62), before that turn's tools run. On models with
	// ProgressUpdates, setting it in a tool loop asks for thinking display
	// "updates"; elsewhere such text arrives as ordinary text. Each update
	// is passed on as soon as its block ends, not when the turn does
	// (issue #156).
	OnProgress func(text string)
	// OnBlockStart, if set, is called as the model starts a thinking or
	// tool-use block (issue #156): the stretches that stream no visible
	// text, so callers can show that something is happening. tool is the
	// tool's name for BlockToolUse.
	OnBlockStart func(kind BlockKind, tool string)
	// Continue, if set, is called in a tool loop after each turn that asks
	// for tools, before they run, with the usage so far. A non-nil error
	// stops the loop and is returned (spend caps, issue #92).
	Continue func(sofar Result) error

	// Batch sends a single-turn request through the Message Batches API at
	// half the price (issue #61); it is ignored when Tools are set. BatchID
	// resumes polling a batch submitted earlier; OnBatch is called with the
	// ID as soon as a batch is created, so it can be saved before polling.
	// When the context ends, the batch is canceled unless KeepBatch says to
	// keep it (a shutdown resumes it later).
	Batch     bool
	BatchID   string
	OnBatch   func(id string)
	KeepBatch func() bool
}

// Context-management settings (issue #58). Clearing works against prompt
// caching, so it starts late and clears in large batches.
const (
	ClearTrigger  = 100_000 // input tokens before tool results are cleared
	ClearAtLeast  = 30_000  // minimum tokens a clear must free
	ClearKeep     = 4       // most recent tool uses always kept
	MinTaskBudget = 20_000  // the API's minimum task budget
)

// BlockKind is the kind of content block reported to OnBlockStart.
type BlockKind string

// Block kinds reported to OnBlockStart.
const (
	BlockThinking BlockKind = "thinking"
	BlockToolUse  BlockKind = "tool_use"
)

// Timing is when a generation's output began (issue #156), measured from
// the start of Generate. A zero value means it never happened. FirstEvent
// includes connection setup and any SDK retries of the first request.
type Timing struct {
	FirstEvent time.Duration // the first stream event of the first request
	FirstBlock time.Duration // the first content block of any kind (thinking, text, tool use)
	FirstText  time.Duration // the first visible text delta
	Requests   int           // API requests made (tool-loop turns)
}

// BatchPollInterval is how often a batch's status is checked.
var BatchPollInterval = 30 * time.Second

// Tool is a client-side tool offered to the model.
type Tool struct {
	Name        string
	Description string
	Properties  map[string]any // JSON Schema properties of the input object
	Required    []string
}

// ToolCall is one tool invocation requested by the model.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult is what a tool returns to the model. Summary, when set, is a
// one-line description of the call that is streamed and kept in the result
// text, so people can see what the model did.
type ToolResult struct {
	Content string
	IsError bool
	Summary string
	// Images are sent to the model after Content (issue #99: ticket
	// images). MediaType must be one the API accepts (png, jpeg, gif, webp).
	Images []Image
}

// Image is an image in a tool result.
type Image struct {
	MediaType string
	Data      []byte
}

// ToolFunc executes a tool call.
type ToolFunc func(ctx context.Context, call ToolCall) ToolResult

// DefaultMaxToolTurns bounds the requests made for one tool-using generation.
// One request can carry several tool calls.
const DefaultMaxToolTurns = 60

// turnNotes are the numbers of requests left at which the tool loop tells the
// model to wrap up (issue #182): once with time to finish, once at the end.
var turnNotes = [...]int{10, 3}

// unfinishedMark starts the line in which a model told to wrap up says what
// it left undone (issue #182).
const unfinishedMark = "[unfinished]"

// unfinished returns what a wrapped-up reply says it left undone, or "".
func unfinished(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), unfinishedMark); ok {
			if rest = strings.TrimSpace(rest); rest == "" {
				rest = "no details given"
			}
			return rest
		}
	}
	return ""
}

// turnNote is the note sent after a turn's tool results when left requests
// remain, or "". It goes with the results, never into the system prompt,
// which would change the cached prefix.
func turnNote(left int) string {
	const mark = " If any required work is then still missing, add a line to your final reply that starts with " + unfinishedMark + " and says what is missing; never present unfinished work as done."
	switch left {
	case turnNotes[0]:
		return fmt.Sprintf("[Copperforge] %d requests left, including your final reply. Finish the essential work now: send independent tool calls together in one message and start nothing optional."+mark, left)
	case turnNotes[1]:
		return fmt.Sprintf("[Copperforge] Only %d requests left, including your final reply. Make only the calls you cannot do without, then write your final reply without calling tools."+mark, left)
	}
	return ""
}

// ErrToolTurns is returned when a generation keeps calling tools past its
// request limit.
var ErrToolTurns = errors.New("the model kept calling tools past the request limit")

// ActivityLine formats a tool call summary the way it appears in streamed
// and stored output: one line, no surrounding blank lines (issue #158).
// Generate separates it from the text around it with an Output.
func ActivityLine(summary string) string { return "> [tool] " + summary + "\n" }

// Output assembles a generation's text and tool activity lines the way it is
// streamed and stored (issue #158): consecutive tool lines follow each other
// directly, one blank line separates them from the model's text, runs of
// blank lines collapse to one and leading newlines are dropped. Writing the
// same text in any chunking gives the same result, so the live stream and
// the stored output match.
type Output struct {
	// Emit, when set, receives everything written, as it is written.
	Emit func(string)

	b        strings.Builder
	newlines int  // trailing newlines written
	started  bool // anything but newlines written
	tool     bool // the last thing written was a tool line
}

// Text adds model text.
func (o *Output) Text(s string) {
	if s == "" {
		return
	}
	if o.tool {
		o.tool = false
		o.write("\n\n")
	}
	o.write(s)
}

// Tool adds a tool activity line for summary.
func (o *Output) Tool(summary string) {
	if o.started && !o.tool {
		o.write("\n\n")
	}
	o.write(ActivityLine(summary))
	o.tool = true
}

// String returns everything written so far.
func (o *Output) String() string { return o.b.String() }

func (o *Output) write(s string) {
	var out strings.Builder
	for _, r := range s {
		if r == '\n' {
			if !o.started || o.newlines >= 2 {
				continue
			}
			o.newlines++
		} else {
			o.started = true
			o.newlines = 0
		}
		out.WriteRune(r)
	}
	if out.Len() == 0 {
		return
	}
	o.b.WriteString(out.String())
	if o.Emit != nil {
		o.Emit(out.String())
	}
}

// CollapseBlankLines applies Output's blank-line rules to finished text.
func CollapseBlankLines(s string) string {
	var o Output
	o.Text(s)
	return o.String()
}

// Result is the outcome of a generation.
type Result struct {
	// Unfinished is what the model said it left undone after it was told to
	// wrap up near the request limit (issue #182); "" = nothing. Callers
	// that act on the work must not treat such a reply as a success.
	Unfinished string
	Text       string // every turn's text plus tool activity lines
	// FinalText is the text of the last turn alone (issue #57): what later
	// workflow steps receive.
	FinalText   string
	StopReason  string
	ServedModel string
	ToolCalls   int
	// Token usage, kept apart so cache efficiency is visible (issue #49):
	// InputTokens is uncached input only.
	InputTokens      int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	OutputTokens     int64
	// Compaction is the raw JSON of a compaction block the reply started
	// with, to be stored and sent back with it (issue #58).
	Compaction         string
	RefusalCategory    string
	RefusalExplanation string
	// Timing says how long the output took to begin (issue #156).
	Timing Timing
}

// TotalInput is all input tokens: uncached, cache reads and cache writes.
func (r Result) TotalInput() int64 { return r.InputTokens + r.CacheReadTokens + r.CacheWriteTokens }

// addUsage adds a response's usage, including compaction iterations, which
// the top-level counts leave out.
func (r *Result) addUsage(u anthropic.BetaUsage) {
	r.InputTokens += u.InputTokens
	r.CacheReadTokens += u.CacheReadInputTokens
	r.CacheWriteTokens += u.CacheCreationInputTokens
	r.OutputTokens += u.OutputTokens
	for _, it := range u.Iterations {
		if it.Type == "compaction" {
			r.InputTokens += it.InputTokens
			r.CacheReadTokens += it.CacheReadInputTokens
			r.CacheWriteTokens += it.CacheCreationInputTokens
			r.OutputTokens += it.OutputTokens
		}
	}
}

// Client generates text. The run engine depends on this interface so it can
// be tested with a fake.
type Client interface {
	// Generate streams a response, calling onDelta for each text fragment.
	Generate(ctx context.Context, req Request, onDelta func(string)) (Result, error)
	// ListModels returns the models available to the configured key.
	ListModels(ctx context.Context) ([]Model, error)
	// CountTokens returns the input tokens req would use: system prompt,
	// messages and tool definitions (issue #45). It generates nothing.
	CountTokens(ctx context.Context, req Request) (int64, error)
}

// ErrNoAPIKey is returned when no Anthropic API key is configured.
var ErrNoAPIKey = errors.New("no Anthropic API key configured (set ANTHROPIC_API_KEY or add one on the Settings page)")

// KeyFunc returns the API key to use for a request.
type KeyFunc func(ctx context.Context) (string, error)

// Anthropic implements Client with the official Anthropic Go SDK.
type Anthropic struct {
	key  KeyFunc
	opts []option.RequestOption
}

// NewAnthropic returns a client that resolves its API key per request, so a
// key changed on the Settings page takes effect without a restart.
func NewAnthropic(key KeyFunc, opts ...option.RequestOption) *Anthropic {
	return &Anthropic{key: key, opts: opts}
}

func (a *Anthropic) client(ctx context.Context) (anthropic.Client, error) {
	key, err := a.key(ctx)
	if err != nil {
		return anthropic.Client{}, err
	}
	if key == "" {
		return anthropic.Client{}, ErrNoAPIKey
	}
	opts := append([]option.RequestOption{option.WithAPIKey(key), option.WithMaxRetries(3)}, a.opts...)
	return anthropic.NewClient(opts...), nil
}

// buildParams converts a Request into SDK parameters, sending effort,
// fallbacks, task budgets and context management only where the model
// supports them.
func buildParams(req Request) anthropic.BetaMessageNewParams {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 64000
	}
	p := anthropic.BetaMessageNewParams{
		Model:     req.Model.ID,
		MaxTokens: maxTokens,
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(req.Prompt)),
		},
		// Automatic prompt caching (issue #50): the breakpoint moves to the
		// last cacheable block, so tool loops and chats read their growing
		// history from the cache instead of resending it uncached.
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
	}
	if len(req.Messages) > 0 {
		p.Messages = make([]anthropic.BetaMessageParam, 0, len(req.Messages))
		for _, m := range req.Messages {
			block := anthropic.NewBetaTextBlock(m.Text)
			if m.Role != "assistant" {
				p.Messages = append(p.Messages, anthropic.NewBetaUserMessage(block))
				continue
			}
			var content []anthropic.BetaContentBlockParamUnion
			if m.Compaction != "" {
				var c anthropic.BetaCompactionBlockParam
				if err := json.Unmarshal([]byte(m.Compaction), &c); err == nil {
					if compacting(req) {
						content = append(content, anthropic.BetaContentBlockParamUnion{OfCompaction: &c})
					} else if c.Content.Valid() && strings.TrimSpace(c.Content.Value) != "" {
						// Without the compaction beta (a model that lacks it), the
						// summary of the dropped turns goes along as plain text.
						block = anthropic.NewBetaTextBlock("[Summary of the earlier conversation]\n" + c.Content.Value + "\n\n" + m.Text)
					}
				}
			}
			content = append(content, block)
			p.Messages = append(p.Messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: content}})
		}
	}
	p.System = systemBlocks(req.System, req.SystemPrefix)
	// Thinking is otherwise left unset: current models run adaptive thinking
	// by default and some reject explicit disabled/budget configurations.
	// Adaptive with display "updates" changes only what comes back: the
	// reasoning stays hidden and the between-tool progress notes, where the
	// model writes its action summaries, return as text (issue #62).
	if req.OnProgress != nil && len(req.Tools) > 0 && req.Model.ProgressUpdates {
		p.Thinking = anthropic.BetaThinkingConfigParamUnion{OfAdaptive: &anthropic.BetaThinkingConfigAdaptiveParam{
			Display: anthropic.BetaThinkingConfigAdaptiveDisplayUpdates}}
		p.Betas = append(p.Betas, anthropic.AnthropicBetaThinkingDisplayUpdates2026_08_18)
	}
	if req.Effort != "" && req.Model.SupportsEffort(req.Effort) {
		p.OutputConfig.Effort = anthropic.BetaOutputConfigEffort(req.Effort)
	}
	if req.OutputSchema != nil {
		p.OutputConfig.Format = anthropic.BetaJSONOutputFormatParam{Schema: req.OutputSchema}
	}
	if req.TaskBudget >= MinTaskBudget && req.Model.TaskBudget && len(req.Tools) > 0 {
		p.OutputConfig.TaskBudget = anthropic.BetaTokenTaskBudgetParam{Total: req.TaskBudget}
		p.Betas = append(p.Betas, anthropic.AnthropicBetaTaskBudgets2026_03_13)
	}
	if req.Fallbacks && req.Model.Fallbacks {
		// On a safety-classifier refusal the API re-serves the request on a
		// suitable fallback model within the same call.
		p.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		p.Betas = append(p.Betas, anthropic.AnthropicBetaServerSideFallback2026_07_01)
	}
	if req.Model.ContextEditing {
		if req.ClearToolUses && len(req.Tools) > 0 {
			p.ContextManagement.Edits = append(p.ContextManagement.Edits, anthropic.BetaContextManagementConfigEditUnionParam{
				OfClearToolUses20250919: &anthropic.BetaClearToolUses20250919EditParam{
					Trigger:      anthropic.BetaClearToolUses20250919EditTriggerUnionParam{OfInputTokens: &anthropic.BetaInputTokensTriggerParam{Value: ClearTrigger}},
					ClearAtLeast: anthropic.BetaInputTokensClearAtLeastParam{Value: ClearAtLeast},
					Keep:         anthropic.BetaToolUsesKeepParam{Value: ClearKeep},
				},
			})
			p.Betas = append(p.Betas, anthropic.AnthropicBetaContextManagement2025_06_27)
		}
		if compacting(req) {
			p.ContextManagement.Edits = append(p.ContextManagement.Edits, anthropic.BetaContextManagementConfigEditUnionParam{
				OfCompact20260112: &anthropic.BetaCompact20260112EditParam{},
			})
			p.Betas = append(p.Betas, anthropic.AnthropicBetaCompact2026_01_12)
		}
	}
	for _, t := range req.Tools {
		tp := anthropic.BetaToolParam{
			Name:        t.Name,
			Description: anthropic.String(t.Description),
			InputSchema: anthropic.BetaToolInputSchemaParam{Properties: t.Properties, Required: t.Required},
		}
		p.Tools = append(p.Tools, anthropic.BetaToolUnionParam{OfTool: &tp})
	}
	return p
}

// compacting reports whether a request uses server-side compaction.
func compacting(req Request) bool { return req.Compact && req.Model.ContextEditing }

// systemBlocks returns the system prompt as text blocks: the static prefix
// and the rest, each with a cache breakpoint (issue #51), or one cached block
// when there is no usable prefix.
func systemBlocks(system, prefix string) []anthropic.BetaTextBlockParam {
	if strings.TrimSpace(system) == "" {
		return nil
	}
	cached := func(text string) anthropic.BetaTextBlockParam {
		return anthropic.BetaTextBlockParam{Text: text, CacheControl: anthropic.NewBetaCacheControlEphemeralParam()}
	}
	rest, ok := strings.CutPrefix(system, prefix)
	if prefix == "" || !ok || strings.TrimSpace(rest) == "" || strings.TrimSpace(prefix) == "" {
		return []anthropic.BetaTextBlockParam{cached(system)}
	}
	return []anthropic.BetaTextBlockParam{cached(prefix), cached(rest)}
}

// Generate streams a response. Streaming avoids HTTP timeouts on long
// outputs and lets the UI show progress live. With tools, it runs the
// tool-use loop: the assistant turn is sent back whole (including thinking
// and compaction blocks), all tool results of a turn go back in one user
// message, and the stop reason of every turn is checked before tools run.
// Near the request limit a note with the results tells the model to finish.
// A Batch request without tools goes through the Message Batches API.
func (a *Anthropic) Generate(ctx context.Context, req Request, onDelta func(string)) (Result, error) {
	c, err := a.client(ctx)
	if err != nil {
		return Result{}, err
	}
	params := buildParams(req)
	emit := func(s string) {
		if onDelta != nil && s != "" {
			onDelta(s)
		}
	}
	if req.Batch && len(req.Tools) == 0 {
		return a.generateBatch(ctx, c, req, params, emit)
	}
	maxTurns := req.MaxToolTurns
	if maxTurns <= 0 {
		maxTurns = DefaultMaxToolTurns
	}
	var res Result
	// all is the stored text of every turn plus tool activity lines; live
	// is the same text as streamed (issue #158: blank lines collapsed).
	var all Output
	live := Output{Emit: emit}
	noted := false // the model was told to wrap up
	t := streamTimer{start: time.Now(), timing: &res.Timing}
	for turn := 1; ; turn++ {
		res.Timing.Requests++
		msg, streamed, err := a.stream(ctx, c, params, live.Text, req, &t)
		res.addUsage(msg.Usage)
		if err != nil {
			all.Text(streamed)
			res.Text = all.String()
			return res, err
		}
		text, calls := readTurn(msg, &res)
		if text == "" {
			text = streamed
		}
		all.Text(text)
		res.FinalText = text
		if msg.StopReason != anthropic.BetaStopReasonToolUse || req.RunTool == nil || len(calls) == 0 {
			break
		}
		if turn >= maxTurns {
			res.Text = all.String()
			return res, fmt.Errorf("%w (%d requests)", ErrToolTurns, turn)
		}
		if req.Continue != nil {
			if err := req.Continue(res); err != nil {
				res.Text = all.String()
				return res, err
			}
		}
		results := make([]anthropic.BetaContentBlockParamUnion, 0, len(calls))
		for _, call := range calls {
			out := req.RunTool(ctx, call)
			res.ToolCalls++
			if out.Summary != "" {
				live.Tool(out.Summary)
				all.Tool(out.Summary)
			}
			content := out.Content
			if content == "" {
				content = "(empty)"
			}
			results = append(results, toolResultBlock(call.ID, content, out))
		}
		if err := ctx.Err(); err != nil {
			res.Text = all.String()
			return res, err
		}
		if note := turnNote(maxTurns - turn); note != "" {
			noted = true
			results = append(results, anthropic.NewBetaTextBlock(note))
		}
		params.Messages = append(params.Messages, msg.ToParam(), anthropic.NewBetaUserMessage(results...))
	}
	if noted {
		res.Unfinished = unfinished(res.FinalText)
	}
	res.Text = all.String()
	return res, nil
}

// toolResultBlock is a tool result: its text, then any images, base64.
func toolResultBlock(id, content string, out ToolResult) anthropic.BetaContentBlockParamUnion {
	block := anthropic.NewBetaToolResultBlock(id, content, out.IsError)
	for _, im := range out.Images {
		img := anthropic.BetaImageBlockParam{}
		img.Source.OfBase64 = &anthropic.BetaBase64ImageSourceParam{
			Data:      base64.StdEncoding.EncodeToString(im.Data),
			MediaType: anthropic.BetaBase64ImageSourceMediaType(im.MediaType),
		}
		block.OfToolResult.Content = append(block.OfToolResult.Content,
			anthropic.BetaToolResultBlockParamContentUnion{OfImage: &img})
	}
	return block
}

// interruptedProgress is the text of a progress block standing in for work
// cut off by a stop reason; it is not a real update.
const interruptedProgress = "This part of the response was interrupted before it finished."

// progressUpdate returns the text of a finished thinking block, or "" when
// it is not one: under display "updates" these are the model's progress
// notes (reasoning comes back empty).
func progressUpdate(b anthropic.BetaContentBlockUnion) string {
	v, ok := b.AsAny().(anthropic.BetaThinkingBlock)
	if !ok {
		return ""
	}
	if t := strings.TrimSpace(v.Thinking); t != interruptedProgress {
		return t
	}
	return ""
}

// readTurn records a finished message's stop reason, model, refusal details
// and compaction block in res, and returns its text and tool calls. The
// accumulated message content is authoritative.
func readTurn(msg anthropic.BetaMessage, res *Result) (string, []ToolCall) {
	res.StopReason = string(msg.StopReason)
	res.ServedModel = string(msg.Model)
	var text strings.Builder
	var calls []ToolCall
	for _, b := range msg.Content {
		switch v := b.AsAny().(type) {
		case anthropic.BetaTextBlock:
			text.WriteString(v.Text)
		case anthropic.BetaToolUseBlock:
			calls = append(calls, ToolCall{ID: v.ID, Name: v.Name, Input: json.RawMessage(v.JSON.Input.Raw())})
		case anthropic.BetaCompactionBlock:
			res.Compaction = v.RawJSON()
		}
	}
	if msg.StopReason == anthropic.BetaStopReasonRefusal {
		res.RefusalCategory = string(msg.StopDetails.Category)
		res.RefusalExplanation = msg.StopDetails.Explanation
	}
	return text.String(), calls
}

// generateBatch runs a single-turn request through the Message Batches API
// (issue #61): it submits a batch of one (or resumes req.BatchID), polls
// until the batch ends and emits the whole reply at once.
func (a *Anthropic) generateBatch(ctx context.Context, c anthropic.Client, req Request, params anthropic.BetaMessageNewParams, emit func(string)) (Result, error) {
	id := req.BatchID
	if id == "" {
		raw, err := json.Marshal(params)
		if err != nil {
			return Result{}, fmt.Errorf("encode batch request: %w", err)
		}
		var bp anthropic.BetaMessageBatchNewParamsRequestParams
		if err := json.Unmarshal(raw, &bp); err != nil {
			return Result{}, fmt.Errorf("encode batch request: %w", err)
		}
		b, err := c.Beta.Messages.Batches.New(ctx, anthropic.BetaMessageBatchNewParams{
			Requests: []anthropic.BetaMessageBatchNewParamsRequest{{CustomID: "step", Params: bp}},
			Betas:    params.Betas,
		})
		if err != nil {
			return Result{}, err
		}
		id = b.ID
		if req.OnBatch != nil {
			req.OnBatch(id)
		}
	}
	for {
		b, err := c.Beta.Messages.Batches.Get(ctx, id, anthropic.BetaMessageBatchGetParams{})
		if err == nil && b.ProcessingStatus == anthropic.BetaMessageBatchProcessingStatusEnded {
			break
		}
		if err != nil && ctx.Err() == nil {
			return Result{}, fmt.Errorf("batch %s: %w", id, err)
		}
		select {
		case <-ctx.Done():
			if req.KeepBatch == nil || !req.KeepBatch() {
				cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				_, _ = c.Beta.Messages.Batches.Cancel(cctx, id, anthropic.BetaMessageBatchCancelParams{})
				cancel()
			}
			return Result{}, ctx.Err()
		case <-time.After(BatchPollInterval):
		}
	}
	stream := c.Beta.Messages.Batches.ResultsStreaming(ctx, id, anthropic.BetaMessageBatchResultsParams{})
	defer stream.Close()
	for stream.Next() {
		r := stream.Current()
		switch r.Result.Type {
		case "succeeded":
			var res Result
			res.addUsage(r.Result.Message.Usage)
			text, _ := readTurn(r.Result.Message, &res)
			res.Text, res.FinalText = text, text
			emit(text)
			return res, nil
		case "errored":
			return Result{}, fmt.Errorf("batch %s: request failed: %s", id, r.Result.Error.Error.Message)
		default:
			return Result{}, fmt.Errorf("batch %s: request %s", id, r.Result.Type)
		}
	}
	if err := stream.Err(); err != nil {
		return Result{}, fmt.Errorf("batch %s results: %w", id, err)
	}
	return Result{}, fmt.Errorf("batch %s ended without a result", id)
}

// streamTimer records the first output of a generation into timing.
type streamTimer struct {
	start  time.Time
	timing *Timing
}

func (t *streamTimer) mark(d *time.Duration) {
	if *d == 0 {
		*d = max(time.Since(t.start), time.Nanosecond)
	}
}

// stream makes one streaming request and returns the accumulated message and
// the text that was streamed. Text deltas go to emit as they arrive; block
// starts go to req.OnBlockStart and finished progress notes to
// req.OnProgress (issue #156), so nothing waits for the end of the turn.
func (a *Anthropic) stream(ctx context.Context, c anthropic.Client, params anthropic.BetaMessageNewParams, emit func(string), req Request, t *streamTimer) (anthropic.BetaMessage, string, error) {
	stream := c.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	msg := anthropic.BetaMessage{}
	var text strings.Builder
	for stream.Next() {
		ev := stream.Current()
		t.mark(&t.timing.FirstEvent)
		if err := msg.Accumulate(ev); err != nil {
			return msg, text.String(), fmt.Errorf("accumulate stream: %w", err)
		}
		switch e := ev.AsAny().(type) {
		case anthropic.BetaRawContentBlockStartEvent:
			t.mark(&t.timing.FirstBlock)
			if req.OnBlockStart == nil {
				break
			}
			switch b := e.ContentBlock.AsAny().(type) {
			case anthropic.BetaThinkingBlock, anthropic.BetaRedactedThinkingBlock:
				req.OnBlockStart(BlockThinking, "")
			case anthropic.BetaToolUseBlock:
				req.OnBlockStart(BlockToolUse, b.Name)
			}
		case anthropic.BetaRawContentBlockDeltaEvent:
			if d, ok := e.Delta.AsAny().(anthropic.BetaTextDelta); ok && d.Text != "" {
				t.mark(&t.timing.FirstText)
				text.WriteString(d.Text)
				emit(d.Text)
			}
		case anthropic.BetaRawContentBlockStopEvent:
			if req.OnProgress != nil && e.Index >= 0 && int(e.Index) < len(msg.Content) {
				if u := progressUpdate(msg.Content[e.Index]); u != "" {
					req.OnProgress(u)
				}
			}
		}
	}
	return msg, text.String(), stream.Err()
}

// countParams converts a Request into token-counting parameters. They come
// from buildParams, so the system prompt, messages and tools counted are the
// ones Generate would send. Empty text blocks, which the API rejects, are
// replaced with a single character.
func countParams(req Request) anthropic.BetaMessageCountTokensParams {
	for i := range req.Messages {
		if strings.TrimSpace(req.Messages[i].Text) == "" {
			req.Messages[i].Text = "."
		}
	}
	if len(req.Messages) == 0 && strings.TrimSpace(req.Prompt) == "" {
		req.Prompt = "."
	}
	p := buildParams(req)
	c := anthropic.BetaMessageCountTokensParams{Model: p.Model, Messages: p.Messages}
	if compacting(req) {
		// Replayed compaction blocks need the compaction beta to be accepted.
		c.ContextManagement = p.ContextManagement
		c.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaCompact2026_01_12}
	}
	if len(p.System) > 0 {
		c.System = anthropic.BetaMessageCountTokensParamsSystemUnion{OfBetaTextBlockArray: p.System}
	}
	for _, t := range p.Tools {
		c.Tools = append(c.Tools, anthropic.BetaMessageCountTokensParamsToolUnion{OfTool: t.OfTool})
	}
	return c
}

// CountTokens asks the token-counting endpoint how many input tokens req
// would use. Counting is free but rate limited; it never generates output.
func (a *Anthropic) CountTokens(ctx context.Context, req Request) (int64, error) {
	c, err := a.client(ctx)
	if err != nil {
		return 0, err
	}
	res, err := c.Beta.Messages.CountTokens(ctx, countParams(req))
	if err != nil {
		return 0, err
	}
	return res.InputTokens, nil
}

// ListModels queries the Models API and records effort support per model.
func (a *Anthropic) ListModels(ctx context.Context) ([]Model, error) {
	c, err := a.client(ctx)
	if err != nil {
		return nil, err
	}
	iter := c.Models.ListAutoPaging(ctx, anthropic.ModelListParams{})
	var out []Model
	for iter.Next() {
		m := iter.Current()
		spec := Model{ID: m.ID, DisplayName: m.DisplayName}
		e := m.Capabilities.Effort
		if e.Supported {
			for _, lvl := range []struct {
				name string
				ok   bool
			}{
				{"low", e.Low.Supported}, {"medium", e.Medium.Supported}, {"high", e.High.Supported},
				{"xhigh", e.Xhigh.Supported}, {"max", e.Max.Supported},
			} {
				if lvl.ok {
					spec.Efforts = append(spec.Efforts, lvl.name)
				}
			}
		}
		out = append(out, spec)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Describe turns an API error into a short, user-facing explanation.
func Describe(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrNoAPIKey) {
		return err.Error()
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out waiting for the Anthropic API"
	}
	var apierr *anthropic.Error
	if errors.As(err, &apierr) {
		var hint string
		switch apierr.StatusCode {
		case http.StatusUnauthorized:
			hint = "the API key was rejected"
		case http.StatusForbidden:
			hint = "the API key lacks permission for this request"
		case http.StatusNotFound:
			hint = "model or resource not found — check the agent's model ID"
		case http.StatusTooManyRequests:
			hint = "rate limited — retry later or reduce concurrency (AGENTFLOW_WORKERS)"
		case http.StatusRequestEntityTooLarge:
			hint = "request too large — shorten the prompt or project context"
		case 529:
			hint = "the API is temporarily overloaded — retry later"
		case http.StatusBadRequest:
			hint = "invalid request"
		default:
			if apierr.StatusCode >= 500 {
				hint = "Anthropic API error — retry later"
			} else {
				hint = "request failed"
			}
		}
		msg := fmt.Sprintf("Anthropic API %d (%s): %s", apierr.StatusCode, apierr.Type(), hint)
		if apierr.Message != "" {
			msg += " — " + apierr.Message
		}
		if apierr.RequestID != "" {
			msg += " [request " + apierr.RequestID + "]"
		}
		return msg
	}
	return err.Error()
}
