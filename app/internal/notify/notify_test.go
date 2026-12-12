package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type captured struct {
	path   string
	header http.Header
	body   string
}

func receiver(t *testing.T, status int) (*httptest.Server, *[]captured) {
	var got []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, captured{r.URL.Path, r.Header.Clone(), string(b)})
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

var msg = Message{Event: EventAwaitingApproval, Status: "awaiting_approval", RunID: 7, RunURL: "https://cf.example/runs/7",
	RunPath: "/runs/7", Workflow: "Deliver", WorkflowID: 2, Project: "Shop", ProjectID: 1, Trigger: "webhook"}

func TestSendWebhook(t *testing.T) {
	srv, got := receiver(t, http.StatusOK)
	if err := New().Send(context.Background(), Target{Kind: KindWebhook, URL: srv.URL + "/hook", Token: "s3cret"}, msg); err != nil {
		t.Fatal(err)
	}
	c := (*got)[0]
	var body map[string]any
	if err := json.Unmarshal([]byte(c.body), &body); err != nil {
		t.Fatal(err)
	}
	want := "Run #7 of Deliver (Shop) is waiting for approval\nhttps://cf.example/runs/7"
	if body["text"] != want || body["content"] != want || body["event"] != EventAwaitingApproval || body["run_url"] != msg.RunURL ||
		body["project"] != "Shop" || body["workflow"] != "Deliver" || body["run_id"] != float64(7) {
		t.Fatalf("body %s", c.body)
	}
	if c.header.Get("Authorization") != "Bearer s3cret" || c.header.Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", c.header)
	}
}

func TestSendNtfy(t *testing.T) {
	srv, got := receiver(t, http.StatusOK)
	if err := New().Send(context.Background(), Target{Kind: KindNtfy, URL: srv.URL + "/topic"}, msg); err != nil {
		t.Fatal(err)
	}
	c := (*got)[0]
	if c.path != "/topic" || c.body != msg.Title() || c.header.Get("Click") != msg.RunURL || c.header.Get("Priority") != "high" ||
		c.header.Get("Authorization") != "" {
		t.Fatalf("ntfy request %+v", c)
	}
}

func TestSendGotify(t *testing.T) {
	srv, got := receiver(t, http.StatusOK)
	if err := New().Send(context.Background(), Target{Kind: KindGotify, URL: srv.URL + "/", Token: "apptoken"}, msg); err != nil {
		t.Fatal(err)
	}
	c := (*got)[0]
	if c.path != "/message" || c.header.Get("X-Gotify-Key") != "apptoken" || !strings.Contains(c.body, `"priority":5`) ||
		!strings.Contains(c.body, msg.RunURL) {
		t.Fatalf("gotify request %+v", c)
	}
}

func TestSendErrorsHideSecrets(t *testing.T) {
	srv, _ := receiver(t, http.StatusForbidden)
	err := New().Send(context.Background(), Target{Kind: KindNtfy, URL: srv.URL + "/secret-topic", Token: "tok"}, msg)
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "secret-topic") {
		t.Fatalf("error %v", err)
	}
	err = New().Send(context.Background(), Target{Kind: KindWebhook, URL: "http://127.0.0.1:1/secret-path"}, msg)
	if err == nil || strings.Contains(err.Error(), "secret-path") {
		t.Fatalf("connection error leaks the URL: %v", err)
	}
}

func TestValidateURL(t *testing.T) {
	for _, ok := range []string{"https://ntfy.sh/x", "http://gotify.lan:8080"} {
		if err := ValidateURL(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "ftp://x", "https://user:pw@host/x", "/relative", "https://"} {
		if err := ValidateURL(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
