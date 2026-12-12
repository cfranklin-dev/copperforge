// Package forge reads a project's issues and pull requests through its git
// forge's REST API (issue #24): GitHub, or Gitea and Forgejo (which share an
// API). The forge, owner and repository come from the project's repository
// URL, and the project's access token authenticates the requests. Models
// only ever choose a number, a state or a page: they never supply a URL,
// host or path, so the token only goes to the project's own forge.
package forge

import (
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

// Kind names a forge API.
type Kind string

// Supported forge APIs.
const (
	GitHub Kind = "github"
	Gitea  Kind = "gitea" // Gitea and Forgejo
)

// Limits on API traffic.
const (
	timeout     = 30 * time.Second
	maxBody     = 5 << 20 // bytes read from one JSON response
	maxDiffBody = 2 << 20 // bytes read from a diff
)

// Client reads one repository's issues and pull requests.
type Client struct {
	Kind  Kind
	Owner string
	Repo  string
	// API is the repository's API base, e.g.
	// https://git.example.com/api/v1/repos/owner/repo.
	API string

	token string
	http  *http.Client
}

// ErrUnsupported is returned by New for URLs that do not name a repository
// on a forge whose API this package speaks.
var ErrUnsupported = errors.New("no supported forge (GitHub, Gitea or Forgejo) for this repository URL")

// New returns a client for the repository at repoURL (https, ssh:// or
// scp-style), authenticated with token when it is not empty. github.com
// uses the GitHub API; any other host is assumed to run Gitea or Forgejo,
// whose API lives at /api/v1 on the web host. GitLab hosts are refused.
func New(repoURL, token string) (*Client, error) {
	ep, err := transport.NewEndpoint(strings.TrimSpace(repoURL))
	if err != nil || ep.Host == "" {
		return nil, ErrUnsupported
	}
	scheme := "https"
	host := strings.ToLower(ep.Host)
	switch ep.Protocol {
	case "http", "https":
		scheme = ep.Protocol
		if ep.Port != 0 && !(ep.Protocol == "https" && ep.Port == 443) && !(ep.Protocol == "http" && ep.Port == 80) {
			host += ":" + strconv.Itoa(ep.Port)
		}
	case "ssh":
		// The SSH port says nothing about the web port: use plain https.
	default:
		return nil, ErrUnsupported
	}
	segs := strings.FieldsFunc(strings.TrimSuffix(strings.TrimSuffix(ep.Path, "/"), ".git"), func(r rune) bool { return r == '/' })
	if len(segs) < 2 {
		return nil, ErrUnsupported
	}
	owner, repo := segs[len(segs)-2], segs[len(segs)-1]
	prefix := ""
	if ep.Protocol != "ssh" && len(segs) > 2 {
		// Gitea served below a sub-path, e.g. https://host/git/owner/repo.
		prefix = "/" + strings.Join(segs[:len(segs)-2], "/")
	}
	c := &Client{Owner: owner, Repo: repo, token: token, http: &http.Client{Timeout: timeout}}
	esc := url.PathEscape(owner) + "/" + url.PathEscape(repo)
	switch {
	case host == "github.com" || host == "www.github.com":
		c.Kind, c.API = GitHub, "https://api.github.com/repos/"+esc
	case host == "gitlab.com" || strings.HasPrefix(host, "gitlab."):
		return nil, ErrUnsupported
	default:
		c.Kind, c.API = Gitea, scheme+"://"+host+prefix+"/api/v1/repos/"+esc
	}
	return c, nil
}

// Name is the repository as owner/repo.
func (c *Client) Name() string { return c.Owner + "/" + c.Repo }

// HasToken reports whether requests are authenticated.
func (c *Client) HasToken() bool { return c.token != "" }

// User is an account on the forge.
type User struct {
	Login string `json:"login"`
}

// Label is an issue label.
type Label struct {
	Name string `json:"name"`
}

// Issue is an issue (or, on GitHub, possibly a pull request).
type Issue struct {
	Number      int              `json:"number"`
	Title       string           `json:"title"`
	Body        string           `json:"body"`
	State       string           `json:"state"`
	User        User             `json:"user"`
	Labels      []Label          `json:"labels"`
	Comments    int              `json:"comments"`
	HTMLURL     string           `json:"html_url"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
	ClosedAt    *time.Time       `json:"closed_at"`
	PullRequest *json.RawMessage `json:"pull_request"` // set when the issue is a pull request
}

// Ref is one side of a pull request.
type Ref struct {
	Ref   string `json:"ref"`
	Label string `json:"label"`
}

// Pull is a pull request.
type Pull struct {
	Number       int        `json:"number"`
	Title        string     `json:"title"`
	Body         string     `json:"body"`
	State        string     `json:"state"`
	Draft        bool       `json:"draft"`
	User         User       `json:"user"`
	Labels       []Label    `json:"labels"`
	Head         Ref        `json:"head"`
	Base         Ref        `json:"base"`
	HTMLURL      string     `json:"html_url"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	MergedAt     *time.Time `json:"merged_at"`
	Comments     int        `json:"comments"`
	Additions    int        `json:"additions"`
	Deletions    int        `json:"deletions"`
	ChangedFiles int        `json:"changed_files"`
}

// Comment is a comment on an issue or pull request.
type Comment struct {
	User      User      `json:"user"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// File is a file changed by a pull request.
type File struct {
	Filename  string `json:"filename"`
	Status    string `json:"status"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
}

// pageParams returns the query for one page of a list.
func (c *Client) pageParams(state string, page, perPage int) url.Values {
	q := url.Values{}
	if state != "" {
		q.Set("state", state)
	}
	q.Set("page", strconv.Itoa(page))
	if c.Kind == GitHub {
		q.Set("per_page", strconv.Itoa(perPage))
	} else {
		q.Set("limit", strconv.Itoa(perPage))
	}
	return q
}

// Issues lists issues (not pull requests) in state open, closed or all,
// most recently created first. more reports that the page was full, so a
// next page may exist.
func (c *Client) Issues(ctx context.Context, state string, page, perPage int) (issues []Issue, more bool, err error) {
	q := c.pageParams(state, page, perPage)
	if c.Kind == Gitea {
		q.Set("type", "issues")
	}
	var out []Issue
	if err := c.getJSON(ctx, "/issues", q, &out); err != nil {
		return nil, false, err
	}
	more = len(out) >= perPage
	// GitHub lists pull requests among issues.
	kept := out[:0]
	for _, is := range out {
		if is.PullRequest == nil {
			kept = append(kept, is)
		}
	}
	return kept, more, nil
}

// Issue returns one issue.
func (c *Client) Issue(ctx context.Context, n int) (Issue, error) {
	var out Issue
	err := c.getJSON(ctx, "/issues/"+strconv.Itoa(n), nil, &out)
	return out, err
}

// Comments returns the first perPage comments on an issue or pull request.
func (c *Client) Comments(ctx context.Context, n, perPage int) ([]Comment, error) {
	var out []Comment
	err := c.getJSON(ctx, "/issues/"+strconv.Itoa(n)+"/comments", c.pageParams("", 1, perPage), &out)
	return out, err
}

// Pulls lists pull requests in state open, closed or all.
func (c *Client) Pulls(ctx context.Context, state string, page, perPage int) ([]Pull, error) {
	var out []Pull
	err := c.getJSON(ctx, "/pulls", c.pageParams(state, page, perPage), &out)
	return out, err
}

// Pull returns one pull request.
func (c *Client) Pull(ctx context.Context, n int) (Pull, error) {
	var out Pull
	err := c.getJSON(ctx, "/pulls/"+strconv.Itoa(n), nil, &out)
	return out, err
}

// filesPerPage is the page size for changed files: Gitea caps pages at 50
// by default (GitHub at 100), so larger requests would silently shrink.
const filesPerPage = 50

// Files returns up to limit files a pull request changes, fetching as many
// pages as that takes.
func (c *Client) Files(ctx context.Context, n, limit int) ([]File, error) {
	var all []File
	for page := 1; len(all) < limit; page++ {
		var out []File
		if err := c.getJSON(ctx, "/pulls/"+strconv.Itoa(n)+"/files", c.pageParams("", page, filesPerPage), &out); err != nil {
			return nil, err
		}
		all = append(all, out...)
		if len(out) < filesPerPage {
			break
		}
	}
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// Diff returns a pull request's unified diff, cut at about 2 MB
// (truncated reports the cut).
func (c *Client) Diff(ctx context.Context, n int) (diff string, truncated bool, err error) {
	path, accept := "/pulls/"+strconv.Itoa(n)+".diff", "text/plain"
	if c.Kind == GitHub {
		path, accept = "/pulls/"+strconv.Itoa(n), "application/vnd.github.diff"
	}
	body, err := c.get(ctx, path, nil, accept, maxDiffBody+1)
	if err != nil {
		return "", false, err
	}
	if len(body) > maxDiffBody {
		return string(body[:maxDiffBody]), true, nil
	}
	return string(body), false, nil
}

func (c *Client) getJSON(ctx context.Context, path string, q url.Values, out any) error {
	accept := "application/json"
	if c.Kind == GitHub {
		accept = "application/vnd.github+json"
	}
	body, err := c.get(ctx, path, q, accept, maxBody+1)
	if err != nil {
		return err
	}
	if len(body) > maxBody {
		return errors.New("the forge's response is too large")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("unexpected response from the forge API: %w", err)
	}
	return nil
}

// get performs one GET and returns up to limit bytes of a 2xx body.
func (c *Client) get(ctx context.Context, path string, q url.Values, accept string, limit int64) ([]byte, error) {
	u := c.API + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "Copperforge")
	if c.token != "" {
		if c.Kind == GitHub {
			req.Header.Set("Authorization", "Bearer "+c.token)
		} else {
			req.Header.Set("Authorization", "token "+c.token)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.scrub(fmt.Errorf("forge API request failed: %w", err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return nil, c.scrub(fmt.Errorf("read the forge's response: %w", err))
	}
	if resp.StatusCode/100 != 2 {
		return nil, c.statusError(resp.StatusCode)
	}
	return body, nil
}

func (c *Client) statusError(code int) error {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		if c.token == "" {
			return fmt.Errorf("the forge refused access (HTTP %d): the project has no access token; add one on the project's edit page to read a private repository", code)
		}
		return fmt.Errorf("the forge refused access (HTTP %d): the project's access token is wrong, expired, rate-limited or lacks permission to read issues and pull requests", code)
	case http.StatusNotFound:
		if c.token == "" {
			return errors.New("not found (HTTP 404); if the repository is private, add an access token to the project")
		}
		return errors.New("not found (HTTP 404), or the access token cannot see it")
	}
	return fmt.Errorf("the forge API returned HTTP %d", code)
}

// scrub removes the token from an error message, in case a library echoes
// request details.
func (c *Client) scrub(err error) error {
	if c.token == "" || !strings.Contains(err.Error(), c.token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), c.token, "[token]"))
}
