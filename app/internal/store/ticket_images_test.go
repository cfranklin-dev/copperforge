package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestTicketImages(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	p, _ := s.CreateProject(ctx, Project{Name: "P", DefaultBranch: "main"})
	tid, err := s.CreateTicket(ctx, Ticket{ProjectID: p, Title: "Broken", Type: "bug", Priority: "normal"})
	if err != nil {
		t.Fatal(err)
	}
	gif := testGIF()
	if err := s.AddTicketImages(ctx, tid, [][]byte{testPNG(4, 3, 0), gif}); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListTicketImages(ctx, tid)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if list[0].Position != 1 || list[0].ContentType != "image/png" || list[1].ContentType != "image/gif" || list[0].Data != nil {
		t.Fatalf("metadata: %+v", list)
	}
	im, err := s.GetTicketImage(ctx, tid, 2)
	if err != nil || !bytes.Equal(im.Data, gif) {
		t.Fatalf("get: %+v %v", im, err)
	}
	if _, err := s.GetTicketImage(ctx, tid, 3); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing position: %v", err)
	}
	if n, _ := s.CountTicketImages(ctx, tid); n != 2 {
		t.Fatalf("count %d", n)
	}

	// Rejected: not an image (HTML sniffs as text/html), too large, too many.
	for name, imgs := range map[string][][]byte{
		"html":     {[]byte("<html><script>alert(1)</script>")},
		"svg":      {[]byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)},
		"large":    {testPNG(2, 2, MaxTicketImageBytes)},
		"corrupt":  {[]byte("\x89PNG\r\n\x1a\n" + "garbage after the magic bytes")},
		"huge":     {testPNG(MaxTicketImageSide+1, 1, 0)},
		"bad webp": {[]byte("RIFF\x00\x00\x00\x00WEBPVP8 junk")},
		"too many": {gif, gif, gif, gif},
		"empty":    {{}},
	} {
		if err := s.AddTicketImages(ctx, tid, imgs); !errors.Is(err, ErrInvalidImage) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n, _ := s.CountTicketImages(ctx, tid); n != 2 {
		t.Fatalf("rejected batch was partly stored: %d", n)
	}

	// Deleting the ticket deletes its images.
	if err := s.DeleteTicket(ctx, tid); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CountTicketImages(ctx, tid); n != 0 {
		t.Fatalf("images left after delete: %d", n)
	}
}
