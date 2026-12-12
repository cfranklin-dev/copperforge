package web

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

func zipNames(t *testing.T, body []byte) []string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	return names
}

// TestProjectDownload covers issue #33: the project page offers its
// repository as a zip, defaulting to the latest saved successful run.
func TestProjectDownload(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	p, wf := setupWorkflow(t, e, a, "plan-implement-review")
	base := "/projects/" + itoa(p.ID) + "/download"

	if rec := a.get(base); rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "nothing to download") {
		t.Fatalf("download before any run: %d %s", rec.Code, rec.Body)
	}
	if body := a.get("/projects/" + itoa(p.ID)).Body.String(); !strings.Contains(body, `href="`+base+`" hx-boost="false"`) {
		t.Fatal("project page has no download button outside htmx boosting")
	}

	e.startEngine()
	rec := a.post("/workflows/"+itoa(wf.ID)+"/runs", url.Values{"input": {"Add a search box"}})
	id := runIDFromLocation(t, rec.Header().Get("Location"))
	e.waitRun(id, store.RunSucceeded)
	run := e.waitGit(id)

	rec = a.get(base)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("download: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	dir := "shop-agentflow-run-" + itoa(id)
	want := `attachment; filename="` + dir + "-" + run.GitCommit[:7] + `.zip"`
	if got := rec.Header().Get("Content-Disposition"); got != want {
		t.Fatalf("Content-Disposition %q, want %q", got, want)
	}
	names := strings.Join(zipNames(t, rec.Body.Bytes()), "\n")
	for _, w := range []string{dir + "/README.md", dir + "/.agentflow/runs/" + itoa(id) + "/README.md"} {
		if !strings.Contains(names, w) {
			t.Errorf("zip missing %s:\n%s", w, names)
		}
	}
	if rec := a.get(base + "?run=" + itoa(id)); rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), a.get(base).Body.Bytes()) {
		t.Fatalf("?run=%d: %d", id, rec.Code)
	}

	rec = a.get(base + "?ref=base")
	names = strings.Join(zipNames(t, rec.Body.Bytes()), "\n")
	if rec.Code != http.StatusOK || names != "shop-main/README.md" {
		t.Fatalf("default branch download: %d %q", rec.Code, names)
	}

	// Runs of other projects, unknown runs and bad IDs are not found.
	other, _ := e.store.CreateProject(context.Background(), store.Project{Name: "Other", DefaultBranch: "main"})
	for _, path := range []string{"/projects/" + itoa(other) + "/download?run=" + itoa(id), base + "?run=999", base + "?run=x"} {
		if rec := a.get(path); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", path, rec.Code)
		}
	}

	git := a.get("/projects/" + itoa(p.ID) + "/git").Body.String()
	for _, w := range []string{base + "?run=" + itoa(id), base + "?ref=base", "Download as zip"} {
		if !strings.Contains(git, w) {
			t.Errorf("git tab missing %q", w)
		}
	}
	events, _ := e.store.ListEvents(context.Background(), store.EventFilter{ProjectID: p.ID})
	found := false
	for _, ev := range events {
		found = found || ev.Kind == "git.download"
	}
	if !found {
		t.Error("download not logged")
	}
}
