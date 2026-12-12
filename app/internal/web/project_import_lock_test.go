package web

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// TestImportLockUI checks issue #170's lock: an importing project shows a
// banner on its tabs, refuses promotion and its queued runs say they wait.
func TestImportLockUI(t *testing.T) {
	ctx := context.Background()
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, _ := deployProject(t, e, a)
	page := "/projects/" + itoa(pid)
	if strings.Contains(a.get(page).Body.String(), `id="import-banner"`) {
		t.Fatal("banner without an import")
	}
	if err := e.store.CreateImport(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if body := a.get(page + "/branches").Body.String(); !strings.Contains(body, `id="import-banner"`) || !strings.Contains(body, page+"/import") {
		t.Fatal("no import banner on the tabs")
	}
	rec := a.post(page+"/deploy/promote", url.Values{"confirm": {"yes"}})
	if rec.Code != http.StatusSeeOther || !strings.Contains(flashOf(rec), "still being imported") {
		t.Fatalf("promote while importing: %d %q", rec.Code, flashOf(rec))
	}
	wid, _ := e.store.CreateWorkflow(ctx, store.Workflow{ProjectID: pid, Name: "W"}, []store.Step{{Name: "C", Kind: store.StepCommit}})
	run, err := e.store.CreateRun(ctx, wid, "manual", "x")
	if err != nil {
		t.Fatal(err)
	}
	if body := a.get("/runs/" + itoa64(run)).Body.String(); !strings.Contains(body, "import</a> to be confirmed") {
		t.Fatal("queued run does not say it waits for the import")
	}
	i, _ := e.store.GetImport(ctx, pid)
	i.Locked, i.Phase = false, store.ImportDone
	_ = e.store.SaveImport(ctx, i)
	if strings.Contains(a.get(page).Body.String(), `id="import-banner"`) {
		t.Fatal("banner after the import was confirmed")
	}
}
