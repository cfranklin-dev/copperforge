package store

import (
	"context"
	"slices"
	"testing"
)

func TestKnownSecrets(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	if err := st.SetSetting(ctx, SettingAPIKey, "sk-ant-secret-key"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetSetting(ctx, SettingCloudflareToken, "cf-token-value"); err != nil {
		t.Fatal(err)
	}
	pid, err := st.CreateProject(ctx, Project{Name: "Shop", DefaultBranch: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetProjectToken(ctx, pid, "git-token-value"); err != nil {
		t.Fatal(err)
	}
	got, err := st.KnownSecrets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"sk-ant-secret-key", "cf-token-value", "git-token-value"} {
		if !slices.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if slices.Contains(got, "") {
		t.Error("empty value listed")
	}
}
