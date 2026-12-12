package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// TokenHeader carries the shared runner token. It is not Authorization so
// that a proxied request keeps its own Authorization header; the runner
// strips TokenHeader before proxying.
const TokenHeader = "X-Runner-Token"

// MinTokenLen is the shortest runner token either side accepts.
const MinTokenLen = 32

// Client talks to a runner over HTTP. It implements Runner.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

// NewClient returns a client for the runner at baseURL (e.g.
// http://runner:8090).
func NewClient(baseURL, token string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/"))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("runner URL %q must be http(s)://host:port", baseURL)
	}
	if len(token) < MinTokenLen {
		return nil, fmt.Errorf("the runner token must be at least %d characters", MinTokenLen)
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 0 // commands run for minutes before the reply
	return &Client{base: u, token: token, http: &http.Client{Transport: t}}, nil
}

// apiError is the runner's error body.
type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

func (c *Client) url(parts ...string) string {
	u := *c.base
	esc := make([]string, len(parts))
	for i, p := range parts {
		esc[i] = url.PathEscape(p)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/" + strings.Join(esc, "/")
	return u.String()
}

func (c *Client) do(ctx context.Context, method, target string, body io.Reader, ctype string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	req.Header.Set(TokenHeader, c.token)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("sandbox runner: %w", scrub(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return readError(resp)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	if s, ok := out.(*string); ok {
		b, err := io.ReadAll(io.LimitReader(resp.Body, MaxOutput+1024))
		*s = string(b)
		return err
	}
	return json.NewDecoder(io.LimitReader(resp.Body, MaxOutput*2)).Decode(out)
}

// scrub drops the URL from transport errors (it has no secret, but the
// message reads better without it).
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func readError(resp *http.Response) error {
	var e apiError
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(b, &e) != nil || e.Error == "" {
		e.Error = strings.TrimSpace(string(b))
		if e.Error == "" {
			e.Error = resp.Status
		}
	}
	if c := resp.Header.Get(ErrorHeader); c != "" && e.Code == "" {
		e.Code = c
	}
	switch {
	case e.Code == "busy":
		return ErrBusy
	case e.Code == "publish_disabled":
		return ErrPublishDisabled
	case e.Code == "tunnel_disabled":
		return ErrTunnelDisabled
	case e.Code == "not_found" || resp.StatusCode == http.StatusNotFound && e.Code == "":
		return ErrNotFound
	case resp.StatusCode == http.StatusUnauthorized:
		return errors.New("sandbox runner: the runner token was refused (check AGENTFLOW_RUNNER_TOKEN on both services)")
	}
	return fmt.Errorf("sandbox runner: %s", e.Error)
}

func jsonBody(v any) (io.Reader, error) {
	b, err := json.Marshal(v)
	return bytes.NewReader(b), err
}
