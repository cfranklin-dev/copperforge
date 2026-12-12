package web

import (
	"bytes"
	"image"
	"image/color/palette"
	"image/gif"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// multipartPost posts fields and files (field name "images") as the
// client, with the CSRF token as a hidden form field like the real form.
func (a *authed) multipartPost(path string, fields url.Values, files ...[]byte) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("csrf_token", a.csrf)
	for k, vs := range fields {
		for _, v := range vs {
			_ = mw.WriteField(k, v)
		}
	}
	for i, f := range files {
		w, _ := mw.CreateFormFile("images", "shot"+itoa(int64(i))+".png")
		_, _ = w.Write(f)
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

// testPNG is a valid 4×4 PNG followed by n padding bytes.
func testPNG(n int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, 4, 4)))
	return append(b.Bytes(), bytes.Repeat([]byte{7}, n)...)
}

func testGIF() []byte {
	var b bytes.Buffer
	_ = gif.Encode(&b, image.NewPaletted(image.Rect(0, 0, 2, 2), palette.Plan9), nil)
	return b.Bytes()
}

// TestPortalTicketImages checks issue #99: a portal user attaches images
// to a new ticket (beyond the usual 2 MiB body cap), the images are shown
// to the submitter and administrators only, are served with safe headers,
// non-images are refused, and a ticket run's input mentions them.
func TestPortalTicketImages(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	for _, name := range []string{"alice", "bob"} {
		if rec := a.post("/users", url.Values{"username": {name}, "password": {userPassword}, "project": {itoa(pid)}}); rec.Code != http.StatusSeeOther {
			t.Fatalf("create %s: %d", name, rec.Code)
		}
	}
	u := e.userLogin("alice", userPassword)
	fields := url.Values{"project_id": {itoa(pid)}, "title": {"Checkout broken"}, "type": {"bug"}, "priority": {"high"}}

	if form := u.get("/portal/tickets/new").Body.String(); !strings.Contains(form, `enctype="multipart/form-data"`) || !strings.Contains(form, `name="images"`) {
		t.Fatal("portal form has no image upload")
	}

	// Refused: an HTML file posing as a PNG, a broken PNG, and too many images.
	if rec := u.multipartPost("/portal/tickets", fields, []byte("\x89PNG\r\n\x1a\nnot really")); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("broken png: %d", rec.Code)
	}
	if rec := u.multipartPost("/portal/tickets", fields, []byte("<html><script>alert(1)</script></html>")); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), "PNG, JPEG, GIF or WebP") {
		t.Fatalf("html upload: %d", rec.Code)
	}
	six := make([][]byte, store.MaxTicketImages+1)
	for i := range six {
		six[i] = testPNG(10)
	}
	if rec := u.multipartPost("/portal/tickets", fields, six...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("too many images: %d", rec.Code)
	}
	if ts, _ := e.store.ListTickets(ctx, store.TicketFilter{}); len(ts) != 0 {
		t.Fatalf("refused uploads created tickets: %+v", ts)
	}

	// Accepted: a 2.5 MB screenshot (over the 2 MiB default body cap) and a GIF.
	big := testPNG(2_500_000)
	gif := testGIF()
	rec := u.multipartPost("/portal/tickets", fields, big, gif)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("submit with images: %d %s", rec.Code, rec.Body)
	}
	tid := strings.TrimPrefix(rec.Header().Get("Location"), "/portal/tickets/")
	ts, _ := e.store.ListTickets(ctx, store.TicketFilter{})
	if len(ts) != 1 || ts[0].Images != 2 {
		t.Fatalf("ticket: %+v", ts)
	}

	view := u.get("/portal/tickets/" + tid).Body.String()
	if !strings.Contains(view, `src="/portal/tickets/`+tid+`/images/1"`) || !strings.Contains(view, `src="/portal/tickets/`+tid+`/images/2"`) {
		t.Fatalf("portal ticket page does not show the images")
	}
	img := u.get("/portal/tickets/" + tid + "/images/1")
	if img.Code != http.StatusOK || !bytes.Equal(img.Body.Bytes(), big) {
		t.Fatalf("portal image: %d (%d bytes)", img.Code, img.Body.Len())
	}
	h := img.Header()
	if h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("image headers: %v", h)
	}
	if rec := u.get("/portal/tickets/" + tid + "/images/3"); rec.Code != http.StatusNotFound {
		t.Fatalf("missing image: %d", rec.Code)
	}

	// Another member of the project cannot see alice's ticket images.
	b := e.userLogin("bob", userPassword)
	if rec := b.get("/portal/tickets/" + tid + "/images/1"); rec.Code != http.StatusNotFound {
		t.Fatalf("other user's image: %d", rec.Code)
	}
	// Portal users cannot use the admin image route.
	if rec := u.get("/tickets/" + tid + "/images/1"); rec.Code == http.StatusOK {
		t.Fatal("portal user reached the admin image route")
	}

	// The administrator sees them on the ticket page.
	if body := a.get("/tickets/" + tid).Body.String(); !strings.Contains(body, `src="/tickets/`+tid+`/images/2"`) {
		t.Fatal("admin ticket page does not show the images")
	}
	if rec := a.get("/tickets/" + tid + "/images/2"); rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/gif" {
		t.Fatalf("admin image: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}

	// A ticket run's input names the images outside the untrusted block.
	in := ticketRunInput(ts[0], "Shop", "")
	if i, j := strings.Index(in, "view_ticket_image"), strings.Index(in, "<ticket>"); i < 0 || i > j {
		t.Fatalf("run input: %s", in)
	}
}
