// Package forgejo talks to the optional global Forgejo (or Gitea) instance
// configured on the Settings page (issue #27). It is used only by
// administrator actions and ticket mirroring, never by model tools: the
// read-only issue and pull request tools for agents live in package forge.
//
// The instance token is sent only to the configured instance: every request
// URL is built from the configured base URL, and repository names come from
// the instance's own API or from project URLs whose host matches it
// (SameHost).
package forgejo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport"
)

const (
	timeout = 15 * time.Second
	maxBody = 5 << 20
)

// Client is an authenticated client for one Forgejo/Gitea instance.
type Client struct {
	Base  string // e.g. https://git.example.com (no trailing slash)
	token string
	http  *http.Client
}

// ParseBase validates an instance URL and returns it normalised (scheme,
// host and optional sub-path, no trailing slash, no credentials).
func ParseBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", errors.New("enter the instance's http(s) address, e.g. https://git.example.com")
	}
	if u.User != nil {
		return "", errors.New("do not put credentials in the URL; use the token field")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("the instance address must not have a query or fragment")
	}
	return u.Scheme + "://" + strings.ToLower(u.Host) + strings.TrimRight(u.Path, "/"), nil
}

// New returns a client for the instance at base (see ParseBase).
func New(base, token string) (*Client, error) {
	b, err := ParseBase(base)
	if err != nil {
		return nil, err
	}
	return &Client{Base: b, token: token, http: &http.Client{Timeout: timeout}}, nil
}

// SameHost reports whether repoURL (https, ssh:// or scp-style) is on the
// instance at base. For http(s) remotes the scheme, host and port must
// match; for SSH remotes the host name must match (the SSH port says
// nothing about the web port).
func SameHost(base, repoURL string) bool {
	b, err := url.Parse(base)
	if err != nil || b.Host == "" || strings.TrimSpace(repoURL) == "" {
		return false
	}
	ep, err := transport.NewEndpoint(strings.TrimSpace(repoURL))
	if err != nil || ep.Host == "" {
		return false
	}
	switch ep.Protocol {
	case "http", "https":
		if ep.Protocol != b.Scheme || !strings.EqualFold(ep.Host, b.Hostname()) {
			return false
		}
		return portOf(ep.Protocol, ep.Port) == portOf(b.Scheme, atoi(b.Port()))
	case "ssh":
		return strings.EqualFold(ep.Host, b.Hostname())
	}
	return false
}

// TokenFor reports whether the instance token may be used as repoURL's
// access token. Beyond SameHost, an SSH remote qualifies only when the
// instance is plain https://host: the issue tools derive the API address
// https://<host>/api/v1 from an SSH remote, and the token must not go to
// another port or path than the configured instance.
func TokenFor(base, repoURL string) bool {
	if !SameHost(base, repoURL) {
		return false
	}
	ep, err := transport.NewEndpoint(strings.TrimSpace(repoURL))
	if err != nil {
		return false
	}
	if ep.Protocol == "ssh" {
		return base == "https://"+strings.ToLower(ep.Host)
	}
	// An instance below a sub-path only covers repositories under it.
	bu, err := url.Parse(base)
	if err != nil {
		return false
	}
	return bu.Path == "" || strings.HasPrefix(ep.Path, bu.Path+"/")
}

func portOf(scheme string, port int) int {
	if port != 0 {
		return port
	}
	if scheme == "http" {
		return 80
	}
	return 443
}

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

// RepoName returns owner and repository of repoURL, which must be on the
// instance (SameHost). A sub-path of the instance base is stripped.
func (c *Client) RepoName(repoURL string) (owner, repo string, ok bool) {
	if !SameHost(c.Base, repoURL) {
		return "", "", false
	}
	ep, err := transport.NewEndpoint(strings.TrimSpace(repoURL))
	if err != nil {
		return "", "", false
	}
	p := strings.TrimSuffix(strings.TrimSuffix(ep.Path, "/"), ".git")
	if ep.Protocol != "ssh" {
		if bu, err := url.Parse(c.Base); err == nil && bu.Path != "" {
			p = strings.TrimPrefix(p, bu.Path)
		}
	}
	segs := strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
	if len(segs) != 2 {
		return "", "", false
	}
	return segs[0], segs[1], true
}

// User is the account the token belongs to.
type User struct {
	Login string `json:"login"`
}

// Repo is a repository on the instance.
type Repo struct {
	Name          string `json:"name"`
	FullName      string `json:"full_name"`
	Description   string `json:"description"`
	Private       bool   `json:"private"`
	Archived      bool   `json:"archived"`
	Empty         bool   `json:"empty"`
	DefaultBranch string `json:"default_branch"`
	CloneURL      string `json:"clone_url"`
	HTMLURL       string `json:"html_url"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

// Issue is a created or fetched issue.
type Issue struct {
	Number  int    `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
}

// Hook is a repository webhook.
type Hook struct {
	ID     int64             `json:"id"`
	Type   string            `json:"type"`
	Active bool              `json:"active"`
	Events []string          `json:"events"`
	Config map[string]string `json:"config"`
}

// Me returns the token's user (a connection test).
func (c *Client) Me(ctx context.Context) (User, error) {
	var u User
	err := c.do(ctx, http.MethodGet, "/user", nil, nil, &u)
	return u, err
}

// SearchRepos lists repositories the token can see, matching q (may be
// empty), 50 per page starting at page 1.
func (c *Client) SearchRepos(ctx context.Context, q string, page int) (repos []Repo, more bool, err error) {
	if page < 1 {
		page = 1
	}
	const limit = 50
	var out struct {
		Data []Repo `json:"data"`
		OK   bool   `json:"ok"`
	}
	v := url.Values{"limit": {strconv.Itoa(limit)}, "page": {strconv.Itoa(page)}, "sort": {"alpha"}, "order": {"asc"}}
	if q != "" {
		v.Set("q", q)
	}
	if err := c.do(ctx, http.MethodGet, "/repos/search", v, nil, &out); err != nil {
		return nil, false, err
	}
	return out.Data, len(out.Data) == limit, nil
}

// GetRepo returns one repository.
func (c *Client) GetRepo(ctx context.Context, owner, repo string) (Repo, error) {
	var r Repo
	err := c.do(ctx, http.MethodGet, repoPath(owner, repo), nil, nil, &r)
	return r, err
}

// CreateIssue opens an issue and returns it.
func (c *Client) CreateIssue(ctx context.Context, owner, repo, title, body string) (Issue, error) {
	var is Issue
	err := c.do(ctx, http.MethodPost, repoPath(owner, repo)+"/issues", nil,
		map[string]any{"title": title, "body": body}, &is)
	return is, err
}

// SetIssueState opens or closes an issue ("open" or "closed").
func (c *Client) SetIssueState(ctx context.Context, owner, repo string, number int, state string) error {
	if state != "open" && state != "closed" {
		return fmt.Errorf("invalid issue state %q", state)
	}
	return c.do(ctx, http.MethodPatch, repoPath(owner, repo)+"/issues/"+strconv.Itoa(number), nil,
		map[string]any{"state": state}, nil)
}

// CreateComment adds a comment to an issue.
func (c *Client) CreateComment(ctx context.Context, owner, repo string, number int, body string) error {
	return c.do(ctx, http.MethodPost, repoPath(owner, repo)+"/issues/"+strconv.Itoa(number)+"/comments", nil,
		map[string]any{"body": body}, nil)
}

// Hooks lists a repository's webhooks.
func (c *Client) Hooks(ctx context.Context, owner, repo string) ([]Hook, error) {
	var hs []Hook
	err := c.do(ctx, http.MethodGet, repoPath(owner, repo)+"/hooks", url.Values{"limit": {"50"}}, nil, &hs)
	return hs, err
}

// CreateHook registers a JSON webhook signed with secret (HMAC-SHA256).
// The "gitea" type is understood by both Gitea and Forgejo.
func (c *Client) CreateHook(ctx context.Context, owner, repo, target, secret string, events []string) (Hook, error) {
	var h Hook
	err := c.do(ctx, http.MethodPost, repoPath(owner, repo)+"/hooks", nil, map[string]any{
		"type":   "gitea",
		"active": true,
		"events": events,
		"config": map[string]string{"url": target, "content_type": "json", "secret": secret},
	}, &h)
	return h, err
}

// EditHook updates an existing webhook's target, secret and events and
// makes it active.
func (c *Client) EditHook(ctx context.Context, owner, repo string, id int64, target, secret string, events []string) (Hook, error) {
	var h Hook
	err := c.do(ctx, http.MethodPatch, repoPath(owner, repo)+"/hooks/"+strconv.FormatInt(id, 10), nil, map[string]any{
		"active": true,
		"events": events,
		"config": map[string]string{"url": target, "content_type": "json", "secret": secret},
	}, &h)
	return h, err
}

func repoPath(owner, repo string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
}

// do sends one API request to the instance and decodes a JSON response.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, in, out any) error {
	u := c.Base + "/api/v1" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Copperforge")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return c.scrub(fmt.Errorf("Forgejo request failed: %w", err))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return c.scrub(fmt.Errorf("read Forgejo's response: %w", err))
	}
	if resp.StatusCode/100 != 2 {
		return statusError(resp.StatusCode, data)
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if len(data) > maxBody {
		return errors.New("Forgejo's response is too large")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("unexpected response from Forgejo: %w", err)
	}
	return nil
}

func statusError(code int, body []byte) error {
	var msg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &msg)
	detail := strings.TrimSpace(msg.Message)
	if len(detail) > 200 {
		detail = detail[:200]
	}
	switch code {
	case http.StatusUnauthorized:
		return errors.New("Forgejo refused the token (HTTP 401): it is wrong or expired")
	case http.StatusForbidden:
		return fmt.Errorf("Forgejo denied access (HTTP 403): the token lacks the needed scope or permission%s", suffix(detail))
	case http.StatusNotFound:
		return errors.New("not found on Forgejo (HTTP 404), or the token cannot see it")
	}
	return fmt.Errorf("Forgejo returned HTTP %d%s", code, suffix(detail))
}

func suffix(detail string) string {
	if detail == "" {
		return ""
	}
	return ": " + detail
}

// scrub removes the token from an error message.
func (c *Client) scrub(err error) error {
	if c.token == "" || !strings.Contains(err.Error(), c.token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), c.token, "[token]"))
}
