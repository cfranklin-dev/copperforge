package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"

	"copperforge/internal/engine"
	"copperforge/internal/llm"
	"copperforge/internal/seed"
	"copperforge/internal/store"
)

// Saving ticket images (issue #196): view_ticket_image only shows an image
// to the model, and write_file takes text, so a ticket like "use this logo"
// could not be done. The Coder's write steps in a run started by a ticket
// with images also get save_ticket_image, which stages the image's bytes as
// a pending change like a write. The input is a position and a path; the
// ticket is the run's own (store.RunTicketID, never the ticket_id variable).

const (
	saveImageTool = "save_ticket_image"
	// maxStepImageSaves bounds one step.
	maxStepImageSaves = 20
)

// ticketImageExts are the file extensions each image type may be saved
// with. Others are refused, so that an upload that is also valid as
// something else (a script, a page) cannot land under such a name.
var ticketImageExts = map[string][]string{
	"image/png":  {".png"},
	"image/jpeg": {".jpg", ".jpeg"},
	"image/gif":  {".gif"},
	"image/webp": {".webp"},
}

// isCoder reports whether a step runs the built-in Coder. Runs snapshot
// only the name; agent names are unique.
func isCoder(st store.RunStep) bool {
	for _, a := range seed.BuiltinAgents() {
		if a.Builtin == store.BuiltinCoder {
			return st.AgentName == a.Name
		}
	}
	return false
}

// imageSaveSession is one step's tool for saving its ticket's images.
type imageSaveSession struct {
	s        *Server
	run      store.Run
	st       store.RunStep
	ticketID int64
	images   int

	mu    sync.Mutex
	count int
}

// openImageSaves returns the step's image saving tool, or nil when the step
// cannot have it or the run's ticket has no images.
func (s *Server) openImageSaves(ctx context.Context, run store.Run, st store.RunStep) engine.ToolSession {
	if st.RepoAccess != store.RepoWrite || !isCoder(st) {
		return nil
	}
	ticketID, err := s.store.RunTicketID(ctx, run)
	if err != nil || ticketID <= 0 {
		return nil
	}
	n, err := s.store.CountTicketImages(ctx, ticketID)
	if err != nil || n == 0 {
		return nil
	}
	return &imageSaveSession{s: s, run: run, st: st, ticketID: ticketID, images: n}
}

// Tools implements engine.ToolSession.
func (d *imageSaveSession) Tools() []llm.Tool {
	return []llm.Tool{{
		Name: saveImageTool,
		Description: "Save an image the ticket's submitter attached as a file in the project repository, unchanged. " +
			"The file is staged like a write_file change. The path's extension must match the image's type (.png, .jpg, .jpeg, .gif or .webp).",
		Properties: map[string]any{
			"number": map[string]any{"type": "integer", "minimum": 1, "maximum": d.images, "description": "Image number, 1 to " + fmt.Sprint(d.images)},
			"path":   map[string]any{"type": "string", "description": "Where to save it, relative to the repository root."},
		},
		Required: []string{"number", "path"},
	}}
}

// Instructions implements engine.ToolSession.
func (d *imageSaveSession) Instructions() string {
	return fmt.Sprintf("\n\n<ticket_images>\n%s saves an attached ticket image as a file in the repository. "+
		"Use it only when the ticket asks for the image itself to be part of the project, such as a logo, icon, photo or background, and look at the image with %s first. "+
		"Never save screenshots of a problem, mock-ups or other images that only explain the request: "+
		"they may show private data, and files in the repository can become public.\n</ticket_images>", saveImageTool, engine.TicketImageTool)
}

// IsTool implements engine.ToolSession.
func (d *imageSaveSession) IsTool(name string) bool { return name == saveImageTool }

// Run implements engine.ToolSession.
func (d *imageSaveSession) Run(ctx context.Context, call llm.ToolCall) llm.ToolResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	fail := func(msg string) llm.ToolResult {
		return llm.ToolResult{Content: "error: " + msg, IsError: true, Summary: "saving a ticket image failed"}
	}
	var in struct {
		Number int    `json:"number"`
		Path   string `json:"path"`
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return fail("invalid input: " + err.Error())
	}
	if in.Number < 1 || in.Path == "" {
		return fail("number and path are required")
	}
	if d.count >= maxStepImageSaves {
		return fail(fmt.Sprintf("this step has saved its %d images", maxStepImageSaves))
	}
	im, err := d.s.store.GetTicketImage(ctx, d.ticketID, in.Number)
	if errors.Is(err, store.ErrNotFound) {
		return fail(fmt.Sprintf("the ticket has no image %d", in.Number))
	}
	if err != nil {
		return fail("could not load the image")
	}
	if exts := ticketImageExts[im.ContentType]; !slices.Contains(exts, strings.ToLower(path.Ext(in.Path))) {
		return fail(fmt.Sprintf("image %d is %s; the path must end in %s", in.Number, im.ContentType, strings.Join(exts, " or ")))
	}
	ws, err := d.s.repos.ForStep(ctx, d.run, d.st.ID)
	if err != nil {
		return fail(err.Error())
	}
	if err := ws.Write(ctx, in.Path, string(im.Data)); err != nil {
		return fail(err.Error())
	}
	d.count++
	_ = d.s.store.AddEvent(context.WithoutCancel(ctx), d.run.ID, "info", "run.ticket_image",
		fmt.Sprintf("Run #%d, step %q: saved image %d of ticket #%d as %s (%d bytes)", d.run.ID, d.st.Name, im.Position, d.ticketID, in.Path, len(im.Data)))
	return llm.ToolResult{
		Content: fmt.Sprintf("saved ticket image %d as %s (%d bytes, %s)", im.Position, in.Path, len(im.Data), im.ContentType),
		Summary: fmt.Sprintf("saved ticket image %d as %s", im.Position, in.Path),
	}
}
