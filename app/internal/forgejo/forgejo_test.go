package forgejo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseBase(t *testing.T) {
	for in, want := range map[string]string{
		"https://Git.Example.com/":     "https://git.example.com",
		"http://10.0.0.5:3000":         "http://10.0.0.5:3000",
		" https://example.com/forgejo": "https://example.com/forgejo",
	} {
		if got, err := ParseBase(in); err != nil || got != want {
			t.Errorf("ParseBase(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "git.example.com", "ftp://x", "https://user:pw@x.com", "https://x.com/?a=1"} { // pragma: allowlist secret
		if _, err := ParseBase(bad); err == nil {
			t.Errorf("ParseBase(%q) accepted", bad)
		}
	}
}

func TestSameHostAndRepoName(t *testing.T) {
	base := "https://git.example.com"
	for repo, want := range map[string]bool{
		"https://git.example.com/acme/shop.git":       true,
		"https://GIT.example.com:443/acme/shop":       true,
		"ssh://git@git.example.com:222/acme/shop.git": true,
		"git@git.example.com:acme/shop.git":           true,
		"http://git.example.com/acme/shop.git":        false, // scheme differs
		"https://git.example.com:8443/acme/shop.git":  false, // port differs
		"https://git.example.com.evil.io/acme/shop":   false,
		"https://evil.io/git.example.com/shop":        false,
		"":                                            false,
	} {
		if got := SameHost(base, repo); got != want {
			t.Errorf("SameHost(%q) = %v, want %v", repo, got, want)
		}
	}
	for base, want := range map[string]bool{
		"https://git.example.com":      true,
		"https://git.example.com/sub":  false,
		"http://git.example.com":       false,
		"https://git.example.com:3000": false,
	} {
		if got := TokenFor(base, "git@git.example.com:acme/shop.git"); got != want {
			t.Errorf("TokenFor(%q, ssh) = %v, want %v", base, got, want)
		}
	}
	if !TokenFor("https://git.example.com/sub", "https://git.example.com/sub/acme/shop.git") {
		t.Error("TokenFor refused an https remote on a sub-path instance")
	}
	if TokenFor("https://git.example.com/sub", "https://git.example.com/other/acme/shop.git") {
		t.Error("TokenFor accepted a remote outside the instance's sub-path")
	}
	c, _ := New("https://example.com/forgejo", "t")
	if o, r, ok := c.RepoName("https://example.com/forgejo/acme/shop.git"); !ok || o != "acme" || r != "shop" {
		t.Errorf("sub-path RepoName = %q %q %v", o, r, ok)
	}
	if _, _, ok := c.RepoName("https://example.com/forgejo/a/b/c"); ok {
		t.Error("RepoName accepted a nested path")
	}
	if _, _, ok := c.RepoName("https://other.com/acme/shop"); ok {
		t.Error("RepoName accepted another host")
	}
}

func TestClientSendsTokenAndScrubsErrors(t *testing.T) {
	var auth, path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth, path = r.Header.Get("Authorization"), r.URL.Path
		if r.URL.Path == "/api/v1/user" {
			_, _ = w.Write([]byte(`{"login":"bot"}`))
			return
		}
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"token does not have scope write:issue"}`))
	}))
	defer srv.Close()
	c, err := New(srv.URL, "secret-token")
	if err != nil {
		t.Fatal(err)
	}
	u, err := c.Me(context.Background())
	if err != nil || u.Login != "bot" || auth != "token secret-token" || path != "/api/v1/user" {
		t.Fatalf("Me = %+v %v (auth %q path %q)", u, err, auth, path)
	}
	_, err = c.CreateIssue(context.Background(), "a b", "shop", "t", "b")
	if err == nil || !strings.Contains(err.Error(), "write:issue") || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("CreateIssue error = %v", err)
	}
	if path != "/api/v1/repos/a b/shop/issues" { // escaped on the wire, decoded by the server
		t.Fatalf("path = %q", path)
	}
	if err := c.SetIssueState(context.Background(), "a", "b", 1, "reopened"); err == nil {
		t.Fatal("invalid state accepted")
	}
	if got := c.scrub(errScrub("dial secret-token failed")); strings.Contains(got.Error(), "secret-token") {
		t.Fatalf("scrub left the token: %v", got)
	}
}

type errScrub string

func (e errScrub) Error() string { return string(e) }
