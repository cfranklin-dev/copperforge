package web

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"copperforge/internal/dotenv"
	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// panelOf cuts one environment's card out of the .env tab.
func panelOf(body, env string) string {
	_, after, _ := strings.Cut(body, `id="env-`+env+`"`)
	card, _, _ := strings.Cut(after, "</section>")
	return card
}

func envValues(t *testing.T, e *testEnv, pid int64, env string) map[string]string {
	t.Helper()
	f, err := e.store.GetEnvFile(context.Background(), pid, env)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := dotenv.Parse(f.Content)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, en := range entries {
		m[en.Name] = en.Value()
	}
	return m
}

// TestEnvExampleForm (issue #185): the form follows .env.example, one save
// writes the filled-in variables, and blank ones never change anything.
func TestEnvExampleForm(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	pid, _ := e.store.CreateProject(t.Context(), store.Project{Name: "Shop", DefaultBranch: "main"})
	tab := "/projects/" + itoa(pid) + "/env"
	if body := a.get(tab).Body.String(); !strings.Contains(body, "has no <code>.env.example</code>") {
		t.Fatal("no note about the missing file")
	}
	commitToMain(t, e, pid, "agentflow/chat-1", ".env.example",
		"# Mail server\nSMTP_HOST=mail.example.com\nDEBUG=false\nAPI_KEY=\nCOPPERFORGE_ENV=dev\nthis line is broken\n")
	body := a.get(tab).Body.String()
	for _, want := range []string{`name="v_SMTP_HOST"`, "Mail server", "e.g. mail.example.com", `name="v_DEBUG">`, `name="v_API_KEY"`} {
		if !strings.Contains(panelOf(body, "dev"), want) || !strings.Contains(panelOf(body, "prod"), want) {
			t.Errorf("the forms lack %q", want)
		}
	}
	if strings.Contains(body, "COPPERFORGE_ENV") {
		t.Error("asks for a variable Copperforge sets")
	}

	if rec := a.post(tab+"/prod/form", url.Values{"v_SMTP_HOST": {" "}}); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty form: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/form", url.Values{"v_SMTP_HOST": {"smtp.shop.test"}, "v_BAD-NAME": {"typed"}}); rec.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(rec.Body.String(), `value="smtp.shop.test"`) || !strings.Contains(rec.Body.String(), `value="typed"`) {
		t.Fatalf("bad name: %d", rec.Code)
	}
	if rec := a.post(tab+"/prod/form", url.Values{"v_SMTP_HOST": {"smtp.shop.test"}, "v_API_KEY": {envSecret}, "v_DEBUG": {""}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("save: %d %s", rec.Code, rec.Body)
	}
	body = a.get(tab).Body.String()
	if prod := panelOf(body, "prod"); strings.Contains(prod, envSecret) || !strings.Contains(prod, "Change saved values (2)") || !strings.Contains(prod, "saved; blank keeps it") {
		t.Error("prod after the save")
	}
	if strings.Contains(panelOf(body, "dev"), "Change saved values") {
		t.Error("dev got prod's values")
	}
	// Blank keeps the saved secret; a ticked box cannot replace it.
	if rec := a.post(tab+"/prod/form", url.Values{"v_SMTP_HOST": {"other.test"}, "v_API_KEY": {""}, "g_API_KEY": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("second save: %d", rec.Code)
	}
	if got := envValues(t, e, pid, store.EnvProd); len(got) != 2 || got["API_KEY"] != envSecret || got["SMTP_HOST"] != "other.test" {
		t.Fatal("the second save changed other variables")
	}
	if f, _ := e.store.GetEnvFile(t.Context(), pid, store.EnvProd); f.Version != 2 {
		t.Fatalf("%d versions for two saves", f.Version)
	}
}

// TestEnvAutofill: nothing is saved or sent that should not be, secrets are
// generated per environment on save, and the suggestion survives saving
// one environment.
func TestEnvAutofill(t *testing.T) {
	e := newTestEnv(t, withPassword, withAPIKey)
	a := e.authed()
	pid, _ := e.store.CreateProject(t.Context(), store.Project{Name: "Shop", DefaultBranch: "main"})
	tab := "/projects/" + itoa(pid) + "/env"
	commitToMain(t, e, pid, "agentflow/chat-1", ".env.example", "MODE=debug\nSESSION_SECRET=changeme\nAPI_KEY=\n")
	commitToMain(t, e, pid, "agentflow/chat-2", "main.go", "package main\n\nvar q = os.Getenv(\"QUEUE_URL\")\n")
	a.post(tab+"/prod/vars", url.Values{"name": {"API_KEY"}, "value": {envSecret}})

	if rec := a.post(tab+"/autofill", nil); rec.Code != http.StatusBadRequest || len(e.fake.Calls()) != 0 {
		t.Fatalf("unconfirmed: %d", rec.Code)
	}
	e.fake.Respond = func(_ context.Context, req llm.Request) (llm.Result, error) {
		if strings.Contains(req.Prompt+req.System, envSecret) {
			t.Error("a saved value was sent")
		}
		if !strings.Contains(req.Prompt, `main.go: var q = os.Getenv("QUEUE_URL")`) || !strings.Contains(req.Prompt, "SESSION_SECRET=changeme") || req.OutputSchema == nil {
			t.Errorf("request: %s", req.Prompt)
		}
		return llm.Result{StopReason: "end_turn", Text: `{"variables":[
			{"name":"MODE","description":"Run mode.","kind":"value","dev":"debug","prod":"release"},
			{"name":"SESSION_SECRET","description":"Signs <b>sessions</b>.","kind":"generate","dev":"","prod":""},
			{"name":"API_KEY","description":"From the shop's account page.","kind":"external","dev":"","prod":""},
			{"name":"QUEUE_URL","description":"The queue.","kind":"external","dev":"","prod":""}],"notes":"Create an API key."}`}, nil
	}
	if rec := a.post(tab+"/autofill", url.Values{"confirm": {"yes"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", rec.Code)
	}
	waitUntil(t, "the autofill", func() bool { return !e.srv.envAutofills.running(pid) })
	body := a.get(tab + "/autofill").Body.String()
	prod, dev := panelOf(body, "prod"), panelOf(body, "dev")
	for _, c := range []struct{ in, want string }{
		{body, "not saved yet"}, {body, "Create an API key."}, {body, "Missing from the example files: <code>QUEUE_URL</code>"},
		{prod, `value="release"`}, {dev, `value="debug"`}, {prod, `name="g_SESSION_SECRET" value="yes" checked`}, {prod, "Signs &lt;b&gt;"},
	} {
		if !strings.Contains(c.in, c.want) {
			t.Errorf("the tab lacks %q", c.want)
		}
	}
	if _, err := e.store.GetEnvFile(t.Context(), pid, store.EnvDev); err == nil {
		t.Fatal("the autofill saved something")
	}

	form := url.Values{"v_MODE": {"release"}, "v_SESSION_SECRET": {""}, "g_SESSION_SECRET": {"yes"}, "v_QUEUE_URL": {""}}
	if rec := a.post(tab+"/prod/form", form); rec.Code != http.StatusSeeOther {
		t.Fatalf("prod: %d", rec.Code)
	}
	if body := a.get(tab).Body.String(); !strings.Contains(panelOf(body, "dev"), `value="debug"`) {
		t.Fatal("saving prod lost dev's suggestions")
	}
	form.Set("v_MODE", "debug")
	a.post(tab+"/dev/form", form)
	p, d := envValues(t, e, pid, store.EnvProd), envValues(t, e, pid, store.EnvDev)
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	if !hex64.MatchString(p["SESSION_SECRET"]) || !hex64.MatchString(d["SESSION_SECRET"]) || p["SESSION_SECRET"] == d["SESSION_SECRET"] {
		t.Fatal("the secrets were not generated per environment")
	}
	if p["MODE"] != "release" || d["MODE"] != "debug" || p["API_KEY"] != envSecret || len(d) != 2 {
		t.Fatal("wrong values saved")
	}
	evs, _ := e.store.ListEvents(t.Context(), store.EventFilter{ProjectID: pid, Limit: 100})
	for _, ev := range evs {
		if strings.Contains(ev.Message, p["SESSION_SECRET"]) {
			t.Fatal("an event holds a generated secret")
		}
	}

	a.post(tab+"/autofill/discard", nil)
	if body := a.get(tab).Body.String(); strings.Contains(body, "not saved yet") || strings.Contains(body, "QUEUE_URL") {
		t.Fatal("discarded suggestions are still shown")
	}
	// A refusal is a failure, not a suggestion.
	e.fake.Respond = func(context.Context, llm.Request) (llm.Result, error) { return llm.Result{StopReason: "refusal"}, nil }
	a.post(tab+"/autofill", url.Values{"confirm": {"yes"}})
	waitUntil(t, "the autofill", func() bool { return !e.srv.envAutofills.running(pid) })
	if body := a.get(tab).Body.String(); !strings.Contains(body, "Autofill failed") {
		t.Fatal("no failure shown")
	}
}

// TestEnvAfterMerge: a merge names the variables it added, once, and calls
// no model for it.
func TestEnvAfterMerge(t *testing.T) {
	e := newTestEnv(t, withPassword)
	ctx := t.Context()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/chat-1", ".env.example", "A=1\nB=2\n")
	for _, env := range []string{store.EnvDev, store.EnvProd} {
		if err := e.store.UpdateEnvFile(ctx, pid, env, func(store.EnvFile) (string, error) { return "A=x\n", nil }); err != nil {
			t.Fatal(err)
		}
	}
	if note := e.srv.afterMerge(ctx, pid, "x", ""); !strings.Contains(note, ".env tab: B.") {
		t.Fatalf("first merge: %q", note)
	}
	if note := e.srv.envAfterMerge(ctx, pid); note != "" {
		t.Fatalf("nothing new: %q", note)
	}
	commitToMain(t, e, pid, "agentflow/chat-2", "api/.env.example", "B=2\nC=3\n")
	if note := e.srv.envAfterMerge(ctx, pid); !strings.Contains(note, ".env tab: C.") {
		t.Fatalf("second merge: %q", note)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatal("a model was called")
	}
}
