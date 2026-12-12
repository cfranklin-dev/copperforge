package store

import (
	"context"
	"testing"
)

func TestEventActorContext(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	pid, _ := fixture(t, s)
	_ = s.AddProjectEvent(ctx, pid, "info", "auto", "no actor")
	admin := WithActor(ctx, Actor{Name: BuiltinAdminName})
	_ = s.AddProjectEvent(admin, pid, "info", "builtin", "built-in admin")
	user := WithActor(ctx, Actor{UserID: 7, Name: "Sam"})
	_ = s.AddEvent(context.WithoutCancel(user), 0, "info", "user", "kept through WithoutCancel")
	evs, err := s.ListEvents(ctx, EventFilter{})
	if err != nil || len(evs) != 3 {
		t.Fatalf("events %+v %v", evs, err)
	}
	want := map[string][2]any{"auto": {int64(0), ""}, "builtin": {int64(0), BuiltinAdminName}, "user": {int64(7), "Sam"}}
	for _, ev := range evs {
		if w := want[ev.Kind]; ev.ActorID != w[0] || ev.Actor != w[1] {
			t.Errorf("%s: actor %d %q", ev.Kind, ev.ActorID, ev.Actor)
		}
	}
	if evs[0].ActorKey() != "user:7" || evs[1].ActorKey() != ActorBuiltinAdmin || evs[2].ActorKey() != ActorSystem {
		t.Errorf("keys %s %s %s", evs[0].ActorKey(), evs[1].ActorKey(), evs[2].ActorKey())
	}
	actors, _ := s.EventActors(ctx, 0)
	if len(actors) != 2 || actors[0].Label != "Administrator (built-in)" || actors[1].Key != "user:7" {
		t.Fatalf("actors %+v", actors)
	}
	if a, _ := s.EventActors(ctx, pid); len(a) != 1 { // the user event has no project
		t.Fatalf("project actors %+v", a)
	}
}
