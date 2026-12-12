package store

import (
	"context"
	"testing"

	"copperforge/internal/db"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return New(d)
}

func TestEvents(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	for _, m := range []string{"one", "two", "three"} {
		if err := s.AddEvent(ctx, 0, "info", "test", m); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := s.ListEvents(ctx, EventFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 3 || evs[0].Message != "three" {
		t.Fatalf("unexpected events: %+v", evs)
	}
	older, _ := s.ListEvents(ctx, EventFilter{BeforeID: evs[0].ID})
	if len(older) != 2 || older[0].Message != "two" {
		t.Fatalf("pagination: %+v", older)
	}
	if err := s.PruneEvents(ctx, 1); err != nil {
		t.Fatal(err)
	}
	evs, _ = s.ListEvents(ctx, EventFilter{Limit: 10})
	if len(evs) != 1 || evs[0].Message != "three" {
		t.Fatalf("prune kept wrong events: %+v", evs)
	}
}
