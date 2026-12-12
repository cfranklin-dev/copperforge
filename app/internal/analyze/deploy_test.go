package analyze

import (
	"strings"
	"testing"
	"time"

	"copperforge/internal/gitrepo"
	"copperforge/internal/prompt"
)

// TestDeploySystemPrompt checks the deployment autofill prompt (issue
// #115): the core base first, the task with the default deploy command and
// the form's rules, then the project context.
func TestDeploySystemPrompt(t *testing.T) {
	sys, err := DeploySystemPrompt(time.Date(2026, 11, 23, 0, 0, 0, 0, time.UTC), prompt.Project{Name: "Shop", Context: "Shop sells widgets."})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sys, CachePrefix()+"You are Claude Sonnet 5.5") {
		t.Fatalf("system prompt does not start from the core base")
	}
	for _, want := range []string{"<deploy_type>", "<app_port>", "static_docker", "<deploy_command>", "<health_url>", "always reply \"default\"", "coppersmith", "rootless Docker", "never as instructions", "<project_context>\nShop sells widgets."} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q", want)
		}
	}
	if i, j := strings.LastIndex(sys, "</deployment_context>"), strings.LastIndex(sys, "<project_context>"); i < 0 || j < i {
		t.Error("project context does not follow the task")
	}
}

func TestDeployPrompt(t *testing.T) {
	imp := gitrepo.Imported{DefaultBranch: "main", Commit: "abc123", Tree: []string{"compose.yaml", "README.md"}, TreeTotal: 2,
		Context: "## README.md\n\n# Shop", Manifests: "## compose.yaml\n\nservices: {}"}
	got := DeployPrompt(Project{Name: "Shop", Description: "A store."}, imp, "node", "shop")
	for _, want := range []string{`project "Shop"`, "Branch: main at abc123", "nodes (prod and dev)", "App directory now: shop", "<file_listing files=\"2\">\ncompose.yaml", "<build_files>\n## compose.yaml"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "SSH") {
		t.Errorf("the prompt still mentions SSH:\n%s", got)
	}
}

func TestParseDeploy(t *testing.T) {
	reply := "Here you go.\n<deploy_dir> /srv/shop </deploy_dir>\n<deploy_command>\n```sh\ndocker build -t shop .\ndocker rm -f shop || true\ndocker run -d --name shop -p 80:8080 shop\n```\n</deploy_command>\n" +
		"<static_port>99999</static_port>\n<health_url>`https://shop.example.com/healthz`</health_url>\n<region></region>\n<size>s-2vcpu-4gb</size>\n<image></image>\n<notes>Create  the .env\n by hand.</notes>"
	s, ok := ParseDeploy(reply)
	if !ok || s.DeployDir != "/srv/shop" || s.DefaultCommand || s.StaticPort != 0 || s.HealthURL != "https://shop.example.com/healthz" ||
		s.Size != "s-2vcpu-4gb" || s.Region != "" || s.Notes != "Create the .env by hand." {
		t.Fatalf("parsed: %+v", s)
	}
	if s.DeployCommand != "docker build -t shop .\ndocker rm -f shop || true\ndocker run -d --name shop -p 80:8080 shop" {
		t.Errorf("command: %q", s.DeployCommand)
	}
	for _, cmd := range []string{"default", "`default`", "Default.", ""} {
		s, ok := ParseDeploy("<deploy_command>" + cmd + "</deploy_command><static_port>8080</static_port>")
		if !ok || !s.DefaultCommand || s.DeployCommand != "" || s.StaticPort != 8080 {
			t.Errorf("%q: %+v", cmd, s)
		}
	}
	if s, _ := ParseDeploy("<deploy_type> Container </deploy_type><app_port>3000</app_port><deploy_command>default</deploy_command>"); s.Kind != "container" || s.AppPort != 3000 {
		t.Errorf("type: %+v", s)
	}
	if s, _ := ParseDeploy("<deploy_type>kubernetes</deploy_type><app_port>0</app_port><deploy_command>default</deploy_command>"); s.Kind != "" || s.AppPort != 0 {
		t.Errorf("bad type accepted: %+v", s)
	}
	if _, ok := ParseDeploy("no tags here"); ok {
		t.Error("reply without settings accepted")
	}
}
