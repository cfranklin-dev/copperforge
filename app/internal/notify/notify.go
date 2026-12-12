// Package notify sends outbound notifications about runs that need
// attention (issue #91): a generic JSON webhook (Slack, Discord, Matrix
// bridges and anything else that accepts a JSON POST), ntfy and Gotify.
//
// Messages carry only the run link, workflow, project, trigger and status:
// never run input, step output, error text or ticket text, all of which may
// hold model output or text from portal users.
package notify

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
	"time"
)

// Target kinds.
const (
	KindWebhook = "webhook"
	KindNtfy    = "ntfy"
	KindGotify  = "gotify"
	KindOff     = "off" // a project override that silences notifications
)

// Run events a target can subscribe to.
const (
	EventAwaitingApproval = "run.awaiting_approval"
	EventFailed           = "run.failed"
	EventSucceeded        = "run.succeeded"
)

// Events lists the subscribable events in display order.
var Events = []string{EventAwaitingApproval, EventFailed, EventSucceeded}

// Message describes one run event.
type Message struct {
	Event      string `json:"event"`
	Status     string `json:"status"`
	RunID      int64  `json:"run_id"`
	RunURL     string `json:"run_url,omitempty"` // absolute when a base URL is known
	RunPath    string `json:"run_path"`
	Workflow   string `json:"workflow"`
	WorkflowID int64  `json:"workflow_id"`
	Project    string `json:"project"`
	ProjectID  int64  `json:"project_id"`
	Trigger    string `json:"trigger"`
	Test       bool   `json:"test,omitempty"`
}

// Title is a one-line summary of the message.
func (m Message) Title() string {
	what := map[string]string{
		EventAwaitingApproval: "is waiting for approval",
		EventFailed:           "failed",
		EventSucceeded:        "succeeded",
	}[m.Event]
	if what == "" {
		what = m.Status
	}
	t := fmt.Sprintf("Run #%d of %s (%s) %s", m.RunID, m.Workflow, m.Project, what)
	if m.Test {
		t = "Test: " + t
	}
	return t
}

// Text is the title plus the link, for chat-style receivers.
func (m Message) Text() string {
	if m.RunURL != "" {
		return m.Title() + "\n" + m.RunURL
	}
	return m.Title()
}

// Target is where notifications go.
type Target struct {
	Kind  string
	URL   string // webhook URL, ntfy topic URL, or Gotify server URL
	Token string // ntfy access token (optional) or Gotify application token
}

// ValidateURL checks a target URL: absolute http(s), no credentials.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an http:// or https:// URL")
	}
	if u.User != nil {
		return errors.New("must not contain a user name or password; use the token field")
	}
	return nil
}

// Client sends notifications.
type Client struct {
	HTTP *http.Client
}

// New returns a client with a 10-second timeout.
func New() *Client {
	return &Client{HTTP: &http.Client{Timeout: 10 * time.Second}}
}

// Send delivers m to t. Errors never include the target URL or token.
func (c *Client) Send(ctx context.Context, t Target, m Message) error {
	var req *http.Request
	var err error
	switch t.Kind {
	case KindWebhook:
		// "text" suits Slack and Matrix hookshot, "content" Discord.
		body := struct {
			Message
			Title   string `json:"title"`
			Text    string `json:"text"`
			Content string `json:"content"`
		}{m, m.Title(), m.Text(), m.Text()}
		req, err = jsonRequest(ctx, t.URL, body)
		if err == nil && t.Token != "" {
			req.Header.Set("Authorization", "Bearer "+t.Token)
		}
	case KindNtfy:
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, t.URL, strings.NewReader(m.Title()))
		if err == nil {
			req.Header.Set("Content-Type", "text/plain; charset=utf-8")
			req.Header.Set("Title", "Copperforge: "+m.Status)
			req.Header.Set("Tags", ntfyTag(m.Event))
			if m.Event != EventSucceeded {
				req.Header.Set("Priority", "high")
			}
			if m.RunURL != "" {
				req.Header.Set("Click", m.RunURL)
			}
			if t.Token != "" {
				req.Header.Set("Authorization", "Bearer "+t.Token)
			}
		}
	case KindGotify:
		priority := 5
		if m.Event == EventSucceeded {
			priority = 2
		}
		body := map[string]any{"title": "Copperforge: " + m.Status, "message": m.Text(), "priority": priority}
		if m.RunURL != "" {
			body["extras"] = map[string]any{"client::notification": map[string]any{"click": map[string]string{"url": m.RunURL}}}
		}
		req, err = jsonRequest(ctx, strings.TrimRight(t.URL, "/")+"/message", body)
		if err == nil {
			req.Header.Set("X-Gotify-Key", t.Token)
		}
	default:
		return fmt.Errorf("unknown notification kind %q", t.Kind)
	}
	if err != nil {
		return errors.New("could not build the request")
	}
	req.Header.Set("User-Agent", "Copperforge")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // drop the URL, which may embed a secret
		}
		return fmt.Errorf("send failed: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("receiver answered HTTP %d", resp.StatusCode)
	}
	return nil
}

func jsonRequest(ctx context.Context, u string, body any) (*http.Request, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

func ntfyTag(event string) string {
	switch event {
	case EventAwaitingApproval:
		return "hourglass"
	case EventFailed:
		return "x"
	}
	return "white_check_mark"
}
