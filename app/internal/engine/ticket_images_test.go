package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	pngenc "image/png"
	"strings"
	"sync"
	"testing"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// TestTicketImageTool checks issue #99: a run started by a ticket with
// images offers view_ticket_image (even on a step without repository
// access), the tool returns the image bytes for the run's own ticket only,
// and runs without a ticket get no such tool.
func TestTicketImageTool(t *testing.T) {
	h := newHarness(t, []store.Step{{Name: "Triage", PromptTemplate: "triage {{.Input}}", Batch: true}})
	ctx := context.Background()
	wf, _ := h.store.GetWorkflow(ctx, h.wfID)
	var buf bytes.Buffer
	_ = pngenc.Encode(&buf, image.NewGray(image.Rect(0, 0, 3, 2)))
	png := buf.Bytes()
	ticketID, err := h.store.CreateTicket(ctx, store.Ticket{ProjectID: wf.ProjectID, Title: "Broken", Type: "bug", Priority: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.AddTicketImages(ctx, ticketID, [][]byte{png}); err != nil {
		t.Fatal(err)
	}
	// A second ticket's image must never be reachable from this run.
	other, _ := h.store.CreateTicket(ctx, store.Ticket{ProjectID: wf.ProjectID, Title: "Other", Type: "bug", Priority: "normal"})
	_ = h.store.AddTicketImages(ctx, other, [][]byte{png, png})

	var mu sync.Mutex
	var results []llm.ToolResult
	h.fake.Respond = func(ctx context.Context, req llm.Request) (llm.Result, error) {
		if req.RunTool == nil {
			return llm.Result{Text: "no tools", StopReason: "end_turn"}, nil
		}
		mu.Lock()
		defer mu.Unlock()
		results = append(results,
			req.RunTool(ctx, llm.ToolCall{Name: TicketImageTool, Input: json.RawMessage(`{"number":1}`)}),
			req.RunTool(ctx, llm.ToolCall{Name: TicketImageTool, Input: json.RawMessage(`{"number":2}`)}),
			req.RunTool(ctx, llm.ToolCall{Name: "read_file", Input: json.RawMessage(`{}`)}))
		return llm.Result{Text: "looked", StopReason: "end_turn"}, nil
	}
	h.start()
	id, err := h.store.CreateTicketRun(ctx, h.wfID, ticketID, "ticket text", nil)
	if err != nil {
		t.Fatal(err)
	}
	h.engine.Notify()
	h.waitStatus(id, store.RunSucceeded)

	calls := h.fake.Calls()
	if len(calls) != 1 || len(calls[0].Tools) != 1 || calls[0].Tools[0].Name != TicketImageTool || calls[0].Batch {
		t.Fatalf("ticket run request: %+v", calls)
	}
	if !strings.Contains(calls[0].System, "1 attached image") {
		t.Errorf("system prompt does not mention the images: %q", calls[0].System)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(results) != 3 {
		t.Fatalf("results: %+v", results)
	}
	if r := results[0]; r.IsError || len(r.Images) != 1 || r.Images[0].MediaType != "image/png" || string(r.Images[0].Data) != string(png) {
		t.Errorf("image 1: %+v", r)
	}
	if r := results[1]; !r.IsError || len(r.Images) != 0 {
		t.Errorf("image 2 (exists only on another ticket): %+v", r)
	}
	if r := results[2]; !r.IsError {
		t.Errorf("unknown tool without repo access: %+v", r)
	}

	// A run not started by a ticket gets no image tool.
	man := h.enqueue("manual")
	h.waitStatus(man, store.RunSucceeded)
	if calls := h.fake.Calls(); len(calls) != 2 || calls[1].Tools != nil || !calls[1].Batch {
		t.Fatalf("manual run request: %+v", calls[len(calls)-1])
	}
}
