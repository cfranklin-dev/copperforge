package web

import (
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/store"
)

// TestWizardPorts checks issue #164: the wizard's public ports have no
// default, a port another project (or SSH) uses on the picked node is
// refused as soon as it is entered, and Random picks a free one.
func TestWizardPorts(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := deployProject(t, e, a)
	setTemplate(t, e, pid, compose.FromLegacy(store.DeployStaticDocker, 0, 8443, 0, false, 0))
	cfg, _ := e.store.GetDeployConfig(ctx, pid)
	prod := itoa(cfg.ProdNodeID)

	page := a.get("/projects/new").Body.String()
	for _, id := range []string{"wz-dev-port", "wz-prod-port"} {
		m := regexp.MustCompile(`id="` + id + `"[^>]*value="([^"]*)"`).FindStringSubmatch(page)
		if m == nil || m[1] != "" {
			t.Fatalf("%s has a default: %v", id, m)
		}
	}
	if !strings.Contains(page, `hx-vals='{"random_port": "prod_port"}'`) {
		t.Fatal("no Random button for the prod port")
	}

	form := func(v url.Values) string {
		t.Helper()
		base := url.Values{"name": {"Site"}, "description": {"A site."}, "containers": {"static"}, "prod_node": {prod}}
		for k, vs := range v {
			base[k] = vs
		}
		return htmxPost(a, "/projects/new/form", base).Body.String()
	}
	if body := form(url.Values{"prod_port": {"8443"}}); !strings.Contains(body, "Port 8443 is not available on node prod-1: project Shop uses it") {
		t.Fatalf("clash not reported:\n%s", body)
	}
	if body := form(url.Values{"prod_port": {"22"}}); !strings.Contains(body, "Port 22 is the SSH port of node prod-1") {
		t.Fatal("SSH port not refused")
	}
	if body := form(url.Values{"prod_port": {"8444"}}); strings.Contains(body, "not available") {
		t.Fatal("a free port refused")
	}
	body := form(url.Values{"random_port": {"prod_port"}})
	m := regexp.MustCompile(`id="wz-prod-port"[^>]*value="(\d+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("Random set no port")
	}
	if n, _ := strconv.Atoi(m[1]); n < randomPortMin || n > randomPortMax || strings.Contains(body, "not available") {
		t.Fatalf("random port %d", n)
	}

	// The deploy settings refuse the SSH port too (store.CheckDeployNodes).
	cfg.StaticPort = 22
	if err := e.store.CheckDeployNodes(ctx, "Shop", store.TemplateConfig(cfg, compose.FromLegacy(store.DeployStaticDocker, 0, 22, 0, false, 0))); err == nil ||
		!strings.Contains(err.Error(), "SSH port") {
		t.Fatalf("SSH port accepted: %v", err)
	}
}

// TestDockerRandomPort checks issue #164 on the Docker tab: each host port
// has a Random button, which fills that port and saves nothing.
func TestDockerRandomPort(t *testing.T) {
	e := newTestEnv(t, withPassword)
	a := e.authed()
	ctx := context.Background()
	pid, _ := e.store.CreateProject(ctx, store.Project{Name: "Shop", DefaultBranch: "main"})
	commitToMain(t, e, pid, "agentflow/run-1", "Dockerfile", "FROM scratch\n")
	base := "/projects/" + itoa(pid) + "/docker"
	a.post(base+"/services", url.Values{"preset": {compose.PresetApp}})
	tmpl, _ := e.store.GetContainerTemplate(ctx, pid)
	app := tmpl.Spec.Services[0].Name
	form := a.get(base + "?edit=" + app).Body.String()
	if !strings.Contains(form, `hx-vals='{"random_port": "p0_prod"}'`) || !strings.Contains(form, `hx-vals='{"random_port": "p0_dev"}'`) {
		t.Fatal("no Random buttons on the host ports")
	}
	v := url.Values{"name": {app}, "p0_container": {"8080"}, "p0_proto": {"tcp"}, "p0_public": {"on"}, "p0_prod": {"80"}, "rows_p": {"2"}, "random_port": {"p0_prod"}}
	body := a.post(base+"/services/"+app, v).Body.String()
	m := regexp.MustCompile(`name="p0_prod"[^>]*value="(\d+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no port in the form:\n%s", body)
	}
	if n, _ := strconv.Atoi(m[1]); n < randomPortMin || n > randomPortMax {
		t.Fatalf("random port %d", n)
	}
	if after, _ := e.store.GetContainerTemplate(ctx, pid); after.CompiledCommit != tmpl.CompiledCommit || !after.UpdatedAt.Equal(tmpl.UpdatedAt) {
		t.Fatal("Random saved the template")
	}
}
