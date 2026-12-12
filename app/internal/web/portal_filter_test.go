package web

import (
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestPortalTicketFilter checks the portal list's filters (issue #177): open
// and in-progress tickets by default, others on request, and never another
// user's tickets or projects.
func TestPortalTicketFilter(t *testing.T) {
	e := newTestEnv(t, withPassword)
	ctx := t.Context()
	pid, _, alice, _ := interpretFixture(t, e)
	_ = e.store.SetTicketTriggers(ctx, pid, nil)
	other, _ := e.store.CreateProject(ctx, store.Project{Name: "Hidden", DefaultBranch: "main"})
	aliceID, _, _, _ := e.store.UserLogin(ctx, "alice")
	bobID, _, _, _ := e.store.UserLogin(ctx, "bob")
	if list := alice.get("/portal").Body.String(); !strings.Contains(list, "You have no open tickets.") {
		t.Fatal("empty list text")
	}
	for _, tk := range []store.Ticket{
		{ProjectID: pid, UserID: aliceID, Title: "T-open", Type: "bug", Status: "open"},
		{ProjectID: pid, UserID: aliceID, Title: "T-working", Type: "feature", Status: "in_progress"},
		{ProjectID: pid, UserID: aliceID, Title: "T-resolved", Type: "bug", Status: "resolved"},
		{ProjectID: pid, UserID: aliceID, Title: "T-closed", Type: "bug", Status: "closed"},
		{ProjectID: pid, UserID: bobID, Title: "T-bob", Type: "bug", Status: "open"},
		{ProjectID: other, UserID: aliceID, Title: "T-hidden", Type: "bug", Status: "open"},
	} {
		tk.Priority = "normal"
		if _, err := e.store.CreateTicket(ctx, tk); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"":                                 "open working",
		"?type=bug":                        "open",
		"?status=":                         "open working resolved closed",
		"?status=resolved":                 "resolved",
		"?status=closed&type=bug":          "closed",
		"?project_id=" + itoa(pid):         "open working",
		"?project_id=" + itoa(other):       "",
		"?status=bogus":                    "open working resolved closed",
		"?status=active&priority=low":      "open working",
		"?status=&project_id=" + itoa(pid): "open working resolved closed",
	} {
		body := alice.get("/portal" + query).Body.String()
		for _, name := range []string{"open", "working", "resolved", "closed", "bob", "hidden"} {
			if got, want := strings.Contains(body, ">T-"+name+"<"), strings.Contains(" "+want+" ", " "+name+" "); got != want {
				t.Errorf("/portal%s: T-%s shown %v, want %v", query, name, got, want)
			}
		}
		if strings.Contains(body, "Hidden") || strings.Contains(body, `name="age"`) || strings.Contains(body, `name="priority"`) {
			t.Errorf("/portal%s: unexpected filter or project", query)
		}
	}
	// Resolved tickets wait for the submitter, so the default list says so.
	if body := alice.get("/portal").Body.String(); !strings.Contains(body, "1 resolved ticket waits for you") || strings.Contains(body, ">Clear<") {
		t.Fatal("default list misses the confirmation note or offers Clear")
	}
	if body := alice.get("/portal?status=resolved").Body.String(); strings.Contains(body, "portal-confirm") || !strings.Contains(body, ">Clear<") {
		t.Fatal("resolved list")
	}
}
