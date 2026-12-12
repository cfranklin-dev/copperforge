package store

import (
	"context"
	"testing"
)

func TestThemes(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	uid, err := s.CreateUser(ctx, User{Username: "ana"}, "hash")
	if err != nil {
		t.Fatal(err)
	}
	if replaced, err := s.SaveTheme(ctx, "Dusk", "a"); err != nil || replaced {
		t.Fatal(replaced, err)
	}
	if replaced, err := s.SaveTheme(ctx, "DUSK", "b"); err != nil || !replaced {
		t.Fatal(replaced, err)
	}
	list, _ := s.ListThemes(ctx)
	if len(list) != 1 || list[0].Spec != "b" || list[0].Name != "DUSK" {
		t.Fatalf("themes: %+v", list)
	}
	key := list[0].Key()
	for _, u := range []int64{0, uid} {
		if k, err := s.UserTheme(ctx, u); err != nil || k != "" {
			t.Fatalf("default of user %d: %q %v", u, k, err)
		}
		if err := s.SetUserTheme(ctx, u, key); err != nil {
			t.Fatal(err)
		}
		if k, _ := s.UserTheme(ctx, u); k != key {
			t.Fatalf("theme of user %d: %q", u, k)
		}
	}
	if err := s.UpdateUser(ctx, User{ID: uid, Username: "ana"}, ""); err != nil {
		t.Fatal(err)
	}
	if k, _ := s.UserTheme(ctx, uid); k != key {
		t.Error("editing a user lost their theme")
	}
	for _, k := range []string{"", "ember", "custom-", "custom-99", "1"} {
		if _, err := s.ThemeByKey(ctx, k); err != ErrNotFound {
			t.Errorf("key %q: %v", k, err)
		}
	}
	if err := s.DeleteTheme(ctx, list[0]); err != nil {
		t.Fatal(err)
	}
	for _, u := range []int64{0, uid} {
		if k, _ := s.UserTheme(ctx, u); k != "" {
			t.Errorf("user %d keeps the deleted theme: %q", u, k)
		}
	}
}
