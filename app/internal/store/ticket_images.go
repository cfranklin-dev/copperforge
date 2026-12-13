package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif" // decoders for SniffTicketImage
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"slices"
	"time"
)

// Ticket image limits (issue #99). MaxTicketImageBytes keeps the base64 form
// of an image under the Anthropic API's 5 MB per-image limit.
const (
	MaxTicketImages     = 5
	MaxTicketImageBytes = 3_750_000
)

// TicketImageTypes are the image media types a ticket accepts: the ones the
// Anthropic API reads.
var TicketImageTypes = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// MaxTicketImageSide is the largest width or height a ticket image may
// have (the Anthropic API rejects larger images).
const MaxTicketImageSide = 8000

// SniffTicketImage returns the media type of data when it is an accepted
// image, judged by its bytes alone (never by a client-supplied type or
// name). PNG, JPEG and GIF headers must decode with sides of at most
// MaxTicketImageSide; WebP needs a well-formed RIFF/WEBP container header
// (the standard library has no WebP decoder).
func SniffTicketImage(data []byte) (string, bool) {
	ct := http.DetectContentType(data)
	if !slices.Contains(TicketImageTypes, ct) {
		return ct, false
	}
	if ct == "image/webp" {
		ok := len(data) >= 16 && binary.LittleEndian.Uint32(data[4:8]) == uint32(len(data)-8) &&
			slices.Contains([]string{"VP8 ", "VP8L", "VP8X"}, string(data[12:16]))
		return ct, ok
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > MaxTicketImageSide || cfg.Height > MaxTicketImageSide {
		return ct, false
	}
	return ct, true
}

// TicketImage is an image attached to a ticket (issue #99). Data is only
// filled by GetTicketImage.
type TicketImage struct {
	ID          int64
	TicketID    int64
	Position    int // 1-based
	ContentType string
	Size        int64
	CreatedAt   time.Time
	Data        []byte
}

// ErrInvalidImage is returned for an image that is not an accepted type,
// too large, or one too many.
var ErrInvalidImage = errors.New("invalid ticket image")

// AddTicketImages appends images to a ticket in one transaction. Each must
// be an accepted type within MaxTicketImageBytes, and the ticket may hold
// at most MaxTicketImages.
func (s *Store) AddTicketImages(ctx context.Context, ticketID int64, images [][]byte) error {
	if len(images) == 0 {
		return nil
	}
	types := make([]string, len(images))
	for i, data := range images {
		ct, ok := SniffTicketImage(data)
		if !ok || len(data) == 0 || len(data) > MaxTicketImageBytes {
			return ErrInvalidImage
		}
		types[i] = ct
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ticket_images WHERE ticket_id = ?`, ticketID).Scan(&n); err != nil {
			return err
		}
		if n+len(images) > MaxTicketImages {
			return ErrInvalidImage
		}
		now := s.now()
		for i, data := range images {
			if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_images (ticket_id, position, content_type, size, data, created_at)
				VALUES (?, ?, ?, ?, ?, ?)`, ticketID, n+i+1, types[i], len(data), data, now); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

// ListTicketImages returns a ticket's images without their bytes, in order.
func (s *Store) ListTicketImages(ctx context.Context, ticketID int64) ([]TicketImage, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, ticket_id, position, content_type, size, created_at
		FROM ticket_images WHERE ticket_id = ? ORDER BY position`, ticketID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TicketImage
	for rows.Next() {
		var im TicketImage
		if err := rows.Scan(&im.ID, &im.TicketID, &im.Position, &im.ContentType, &im.Size, &im.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, im)
	}
	return out, rows.Err()
}

// RunTicketID returns the ticket that started a run, or for a sub-workflow
// run the one that started its parent; 0 = none. The child's own ticket_id
// stays empty, so ticket work, commits and costs count once.
func (s *Store) RunTicketID(ctx context.Context, run Run) (int64, error) {
	if run.TicketID > 0 || run.ParentRunID <= 0 {
		return run.TicketID, nil
	}
	parent, err := s.GetRun(ctx, run.ParentRunID)
	if err != nil {
		return 0, err
	}
	return parent.TicketID, nil
}

// CountTicketImages returns how many images a ticket has.
func (s *Store) CountTicketImages(ctx context.Context, ticketID int64) (int, error) {
	var n int
	err := s.db.R.QueryRowContext(ctx, `SELECT COUNT(*) FROM ticket_images WHERE ticket_id = ?`, ticketID).Scan(&n)
	return n, err
}

// GetTicketImage returns a ticket's image at a 1-based position, with its
// bytes.
func (s *Store) GetTicketImage(ctx context.Context, ticketID int64, position int) (TicketImage, error) {
	var im TicketImage
	err := s.db.R.QueryRowContext(ctx, `SELECT id, ticket_id, position, content_type, size, created_at, data
		FROM ticket_images WHERE ticket_id = ? AND position = ?`, ticketID, position).
		Scan(&im.ID, &im.TicketID, &im.Position, &im.ContentType, &im.Size, &im.CreatedAt, &im.Data)
	return im, mapErr(err)
}
