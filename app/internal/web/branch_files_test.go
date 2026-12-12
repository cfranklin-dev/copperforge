package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"copperforge/internal/store"
)

// upload posts files (name, content pairs) to the file browser's form as
// htmx does, with the CSRF token as a header.
func (a *authed) upload(path, dir, confirm string, files ...string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("confirm", confirm)
	_ = mw.WriteField("dir", dir)
	for i := 0; i+1 < len(files); i += 2 {
		w, _ := mw.CreateFormFile("files", files[i])
		_, _ = w.Write([]byte(files[i+1]))
	}
	_ = mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-CSRF-Token", a.csrf)
	req.AddCookie(a.cookie)
	return a.e.do(req)
}

// TestBranchFilesDev covers browsing and uploading to the dev branch
// (issue #172): content is escaped, downloads never render, refused uploads
// change nothing, files over the usual 2 MiB body cap are accepted, and the
// change starts what a merge starts (a docs run here).
func TestBranchFilesDev(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	if _, err := e.srv.ensureDocsWorkflow(ctx, pid); err != nil {
		t.Fatal(err)
	}
	if err := e.store.SetProjectDocsAuto(ctx, pid, true); err != nil { // issue #180
		t.Fatal(err)
	}
	tab := "/projects/" + itoa(pid) + "/branches"
	files := tab + "/dev/files"
	if body := a.get(files).Body.String(); !strings.Contains(body, "has no commits yet") || !strings.Contains(body, `id="branch-upload"`) {
		t.Fatalf("empty repository: %s", body)
	}
	if body := a.get(tab + "/prod/files").Body.String(); !strings.Contains(body, "does not exist yet") || strings.Contains(body, `id="branch-upload"`) {
		t.Fatalf("missing prod: %s", body)
	}
	if rec := a.get(tab + "/main/files"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown environment: %d", rec.Code)
	}

	if rec := a.upload(files, "", "", "a.txt", "x"); rec.Code != http.StatusBadRequest {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	for _, c := range []struct{ dir, name, data, want string }{
		{"../..", "a.txt", "x", "folder is not valid"},
		{".agentflow/runs", "a.txt", "x", "managed by Copperforge"},
		{"", ".git", "x", "cannot be uploaded"},
		{"", "big.bin", strings.Repeat("x", maxBranchUpload+1), "at most 25 MB"},
		{"", "huge.bin", strings.Repeat("x", maxBranchUpload+2<<20), "at most 25 MB"},
	} {
		if f := flashOf(a.upload(files, c.dir, "yes", c.name, c.data)); !strings.HasPrefix(f, "error|") || !strings.Contains(f, c.want) {
			t.Errorf("%s/%s: %q", c.dir, c.name, f)
		}
	}
	if f := flashOf(a.upload(files, "", "yes")); !strings.Contains(f, "Choose at least one file") {
		t.Errorf("no file: %q", f)
	}
	if tip, _ := e.srv.repos.Manager().DefaultTip(pid, "main"); tip != "" {
		t.Fatal("a refused upload committed something")
	}

	big := strings.Repeat("\x00", 3<<20)
	rec := a.upload(files, "web/new", "yes", "page.html", "<script>alert(1)</script>", "big.bin", big)
	if f := flashOf(rec); !strings.HasPrefix(f, "ok|Committed 2 uploaded files to main") || rec.Header().Get("Location") != files+"?path=web%2Fnew" {
		t.Fatalf("upload: %q %q", f, rec.Header().Get("Location"))
	}
	runs, _ := e.store.ListRuns(ctx, store.RunFilter{ProjectID: pid, Limit: 5})
	if len(runs) != 1 || runs[0].Trigger != store.TriggerDocs {
		t.Fatalf("the upload started no docs run: %+v", runs)
	}
	if f := flashOf(a.upload(files, "web/new", "yes", "page.html", "<script>alert(1)</script>")); !strings.Contains(f, "Nothing to commit") {
		t.Fatalf("same content: %q", f)
	}
	if f := flashOf(a.upload(files, "", "yes", "web", "x")); !strings.Contains(f, "web is a directory") {
		t.Fatalf("over a directory: %q", f)
	}

	if body := a.get(files + "?path=web/new").Body.String(); !strings.Contains(body, "page.html") || !strings.Contains(body, "big.bin") || !strings.Contains(body, `value="web/new"`) {
		t.Fatalf("listing: %s", body)
	}
	body := a.get(files + "?path=web/new/page.html").Body.String()
	if strings.Contains(body, "<script>alert(1)") || !strings.Contains(body, "&lt;script&gt;alert(1)") {
		t.Fatal("file content is not escaped")
	}
	if body := a.get(files + "?path=web/new/big.bin").Body.String(); !strings.Contains(body, "3145728 bytes") {
		t.Fatal("binary file page")
	}
	raw := a.get(tab + "/dev/raw?path=web/new/page.html")
	if raw.Body.String() != "<script>alert(1)</script>" || raw.Header().Get("Content-Type") != "application/octet-stream" ||
		!strings.HasPrefix(raw.Header().Get("Content-Disposition"), "attachment") || !strings.Contains(raw.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("raw: %v", raw.Header())
	}
	for _, p := range []string{"/dev/files?path=nope", "/dev/raw?path=nope", "/dev/raw?path=web", "/dev/raw?path=../x"} {
		if rec := a.get(tab + p); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if body := a.get(tab).Body.String(); !strings.Contains(body, `href="`+files+`"`) || strings.Contains(body, `href="`+tab+`/prod/files"`) {
		t.Fatal("Branches tab links")
	}

	// A project still being imported takes no uploads (issue #170).
	if err := e.store.CreateImport(ctx, pid); err != nil {
		t.Fatal(err)
	}
	tip, _ := e.srv.repos.Manager().DefaultTip(pid, "main")
	if f := flashOf(a.upload(files, "", "yes", "c.txt", "x")); !strings.Contains(f, "still being imported") {
		t.Fatalf("locked: %q", f)
	}
	if now, _ := e.srv.repos.Manager().DefaultTip(pid, "main"); now != tip {
		t.Fatal("an upload reached a project being imported")
	}
	if body := a.get(files).Body.String(); strings.Contains(body, `id="branch-upload"`) {
		t.Fatal("upload form shown while importing")
	}
}

// TestBranchUploadProd covers an upload to prod (issue #172): only prod
// moves, and the new commit is reviewed and deployed when deployments are
// on.
func TestBranchUploadProd(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	e.fake.Respond = reviewReply(`{"summary":"Looks sound.","findings":[]}`)
	tab := "/projects/" + itoa(pid)
	files := tab + "/branches/prod/files"

	if f := flashOf(a.upload(files, "", "yes", "a.txt", "x")); !strings.Contains(f, "does not exist yet") {
		t.Fatalf("before promotion: %q", f)
	}
	_ = e.store.SetSetting(ctx, store.SettingDeployments, "false")
	a.post(tab+"/deploy/promote", url.Values{"confirm": {"yes"}})
	main := readMain(t, e, pid, "compose.yaml")
	if f := flashOf(a.upload(files, "", "yes", "a.txt", "x")); !strings.HasPrefix(f, "ok|Committed the uploaded file a.txt to prod") || !strings.Contains(f, "nothing was deployed") {
		t.Fatalf("deployments off: %q", f)
	}
	if list, _ := e.store.ListDeployments(ctx, pid, 5); len(list) != 0 {
		t.Fatal("deployed while off")
	}

	_ = e.store.SetSetting(ctx, store.SettingDeployments, "true")
	if body := a.get(files).Body.String(); !strings.Contains(body, "deployed to production") || !strings.Contains(body, "a.txt") {
		t.Fatal("the form does not say that it deploys")
	}
	rec := a.upload(files, "", "yes", "a.txt", "y")
	loc := rec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/deployments/") || !strings.Contains(flashOf(rec), "Deploying it now") {
		t.Fatalf("upload: %q %q", loc, flashOf(rec))
	}
	d := e.waitDeployment(deploymentIDFrom(loc))
	st, _ := e.srv.repos.ProdStatus(ctx, pid, "prod")
	if d.Status != store.DeploySucceeded || d.Env != store.EnvProd || d.Commit != st.ProdTip || d.ReviewStatus != store.ReviewPassed {
		t.Fatalf("deployment: %+v", d)
	}
	if st.DevTip == st.ProdTip || readMain(t, e, pid, "compose.yaml") != main {
		t.Fatal("main moved")
	}
	if b, _ := e.srv.repos.Manager().ReadFile(pid, "main", "a.txt"); b != nil {
		t.Fatal("the upload reached main")
	}
}
