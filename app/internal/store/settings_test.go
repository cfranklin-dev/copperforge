package store

import (
	"context"
	"testing"
)

func TestSettings(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	if _, ok, err := s.GetSetting(ctx, "k"); err != nil || ok {
		t.Fatalf("missing setting: ok=%v err=%v", ok, err)
	}
	for _, v := range []string{"a", "b"} {
		if err := s.SetSetting(ctx, "k", v); err != nil {
			t.Fatal(err)
		}
	}
	if v, ok, _ := s.GetSetting(ctx, "k"); !ok || v != "b" {
		t.Fatalf("got %q %v", v, ok)
	}
	if err := s.DeleteSetting(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.GetSetting(ctx, "k"); ok {
		t.Fatal("setting not deleted")
	}
}
