package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"copperforge/internal/store"
)

// Ticket images (issue #99): a portal user may attach up to
// store.MaxTicketImages screenshots to a new ticket. The bytes are sniffed
// (png, jpeg, gif or webp only), the file name is dropped, and the images
// are served back only to the submitter (portal) and administrators, with
// the stored type, nosniff and a CSP that runs nothing. Agents of a run the
// ticket started look at them with the view_ticket_image tool (engine).

// maxTicketUpload caps the body of a ticket submission: every image at its
// limit plus room for the text fields. limitBody applies it to
// ticketUploadPath instead of its usual 2 MiB.
const maxTicketUpload = store.MaxTicketImages*store.MaxTicketImageBytes + 1<<20

// ticketUploadPath is the portal's ticket submission endpoint.
const ticketUploadPath = "/portal/tickets"

// ticketImagesField is the file input of the portal ticket form.
const ticketImagesField = "images"

// readTicketImages reads the images of a multipart ticket submission. It
// returns a message for the form when a file is not an accepted image, is
// too large, or there are too many.
func readTicketImages(r *http.Request) ([][]byte, string) {
	if r.MultipartForm == nil {
		return nil, ""
	}
	var out [][]byte
	for _, fh := range r.MultipartForm.File[ticketImagesField] {
		if fh.Filename == "" && fh.Size == 0 {
			continue // the empty part browsers send when no file is chosen
		}
		if len(out) == store.MaxTicketImages {
			return nil, fmt.Sprintf("Attach at most %d images.", store.MaxTicketImages)
		}
		if fh.Size > store.MaxTicketImageBytes {
			return nil, fmt.Sprintf("Each image must be at most %.2g MB.", float64(store.MaxTicketImageBytes)/1e6)
		}
		f, err := fh.Open()
		if err != nil {
			return nil, "An image could not be read."
		}
		data, err := io.ReadAll(io.LimitReader(f, store.MaxTicketImageBytes+1))
		f.Close()
		switch {
		case err != nil:
			return nil, "An image could not be read."
		case len(data) > store.MaxTicketImageBytes:
			return nil, fmt.Sprintf("Each image must be at most %.2g MB.", float64(store.MaxTicketImageBytes)/1e6)
		case len(data) == 0:
			continue
		}
		if _, ok := store.SniffTicketImage(data); !ok {
			return nil, "Images must be PNG, JPEG, GIF or WebP files."
		}
		out = append(out, data)
	}
	return out, ""
}

// serveTicketImage writes image n of ticket t. The caller has checked that
// the viewer may see the ticket.
func (s *Server) serveTicketImage(w http.ResponseWriter, r *http.Request, t store.Ticket) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		s.notFound(w, r)
		return
	}
	im, err := s.store.GetTicketImage(r.Context(), t.ID, n)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", im.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(im.Data)))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cache-Control", "private, max-age=3600")
	h.Set("Content-Disposition", fmt.Sprintf(`inline; filename="ticket-%d-image-%d"`, t.ID, im.Position))
	_, _ = w.Write(im.Data)
}

func (s *Server) handleTicketImage(w http.ResponseWriter, r *http.Request) {
	t, ok := s.ticketFromPath(w, r)
	if !ok {
		return
	}
	s.serveTicketImage(w, r, t)
}

func (s *Server) handlePortalTicketImage(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	t, ok := s.portalTicket(w, r, sess) // its submitter only, while they may use the project
	if !ok {
		return
	}
	s.serveTicketImage(w, r, t)
}
