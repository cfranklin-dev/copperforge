package compose

import (
	"errors"
	"strings"
	"testing"
)

func mustClean(t *testing.T, tp Template) Template {
	t.Helper()
	out, err := Clean(tp)
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	return out
}

func TestFromLegacyContainer(t *testing.T) {
	tp := FromLegacy("container", 3000, 8081, 9081, true, 18)
	if tp.Postgres != 18 || len(tp.Services) != 1 {
		t.Fatalf("template = %+v", tp)
	}
	s := tp.Services[0]
	if s.Name != "app" || s.Source != SourceBuild || !s.Database || !s.EnvFile || s.Preset != PresetApp {
		t.Fatalf("service = %+v", s)
	}
	_, p, ok := tp.Primary()
	if !ok || p.Container != 3000 || p.Prod != 8081 || p.Dev != 9081 {
		t.Fatalf("primary = %+v %v", p, ok)
	}
	f, err := Compile(tp, "shop")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`name: "cf_shop"`, `container_name: "copperforge-shop_app"`, `name: "copperforge-shop-data"`,
		`name: "copperforge_db-shop"`, "external: true", `"${COPPERFORGE_DB_ENV:?`, `target: "/data"`,
	} {
		if !strings.Contains(f.Base, want) {
			t.Errorf("base lacks %s:\n%s", want, f.Base)
		}
	}
	if !strings.Contains(f.Prod, `"8081:3000/tcp"`) || !strings.Contains(f.Dev, `"9081:3000/tcp"`) {
		t.Errorf("ports:\n%s\n%s", f.Prod, f.Dev)
	}
}

func TestFromLegacyStatic(t *testing.T) {
	tp := FromLegacy("static_docker", 0, 80, 0, true, 18)
	if tp.Postgres != 0 || tp.Services[0].Image != StaticImage {
		t.Fatalf("template = %+v", tp)
	}
	f, err := Compile(tp, "site")
	if err != nil {
		t.Fatal(err)
	}
	// nginx's $uri is escaped for compose; the repository is mounted read-only.
	if !strings.Contains(f.Base, "$$uri") || strings.Contains(f.Base, " $uri") {
		t.Errorf("$ not escaped:\n%s", f.Base)
	}
	if !strings.Contains(f.Base, "read_only: true") || !strings.Contains(f.Base, "create_host_path: false") {
		t.Errorf("repo mount:\n%s", f.Base)
	}
	if got := tp.PublicPorts(ScopeDev); len(got) != 1 || got[0] != 80 {
		t.Errorf("dev ports = %v", got)
	}
}

func TestCompileEscapesValues(t *testing.T) {
	tp := FromLegacy("container", 8080, 80, 0, false, 0)
	tp.Services[0].Env = []EnvVar{{Key: "SECRET_LOOKUP", Value: "${HOME} and $PATH\nline2"}}
	tp.Services[0].Command = []string{"sh", "-c", "echo $USER"}
	f, err := Compile(mustClean(t, tp), "a")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.Base, `"$${HOME} and $$PATH\nline2"`) || !strings.Contains(f.Base, `"echo $$USER"`) {
		t.Errorf("not escaped:\n%s", f.Base)
	}
}

// TestCompileEnvironmentVariables checks issue #169: each override file
// gives every service its environment's name, the address variables to
// interpolate from the deploy script, and the template's scoped values.
func TestCompileEnvironmentVariables(t *testing.T) {
	tp := FromLegacy("container", 8080, 80, 0, false, 0)
	tp, _ = AddPreset(tp, PresetRedis, PresetOptions{})
	tp.Services[0].Env = []EnvVar{{Scope: ScopeDev, Key: "SITE_HOST", Value: "pwdev.example.com"}, {Scope: ScopeProd, Key: "SITE_HOST", Value: "pw.example.com"}}
	f, err := Compile(mustClean(t, tp), "a")
	if err != nil {
		t.Fatal(err)
	}
	for env, file := range map[string]string{ScopeDev: f.Dev, ScopeProd: f.Prod} {
		if n := strings.Count(file, `"COPPERFORGE_ENV": "`+env+`"`); n != len(tp.Services) {
			t.Errorf("%s: COPPERFORGE_ENV set for %d of %d services:\n%s", env, n, len(tp.Services), file)
		}
		if !strings.Contains(file, `"COPPERFORGE_PUBLIC_URL": "${COPPERFORGE_PUBLIC_URL:-}"`) || !strings.Contains(file, `"COPPERFORGE_HOSTNAMES": "${COPPERFORGE_HOSTNAMES:-}"`) {
			t.Errorf("%s: address variables missing:\n%s", env, file)
		}
	}
	if !strings.Contains(f.Dev, `"SITE_HOST": "pwdev.example.com"`) || !strings.Contains(f.Prod, `"SITE_HOST": "pw.example.com"`) || strings.Contains(f.Base, "SITE_HOST") {
		t.Errorf("scoped values:\nbase:\n%s\ndev:\n%s\nprod:\n%s", f.Base, f.Dev, f.Prod)
	}
}

func TestCompileNeverEmitsHostAccess(t *testing.T) {
	tp := FromLegacy("container", 8080, 80, 0, true, 17)
	tp, _ = AddPreset(tp, PresetRedis, PresetOptions{})
	tp, _ = AddPreset(tp, PresetStatic, PresetOptions{})
	f, err := Compile(tp, "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"privileged", "cap_add", "devices", "network_mode", "pid:", "ipc:", "security_opt", "userns", "docker.sock", "sysctls", "extra_hosts"} {
		if strings.Contains(f.Base+f.Dev+f.Prod, bad) {
			t.Errorf("compiled files contain %q", bad)
		}
	}
}

func TestValidateRefuses(t *testing.T) {
	base := func() Template { return FromLegacy("container", 8080, 80, 0, false, 0) }
	cases := map[string]func(*Template){
		"bad service name":  func(tp *Template) { tp.Services[0].Name = "App-1" },
		"escaping context":  func(tp *Template) { tp.Services[0].Context = "../other" },
		"absolute context":  func(tp *Template) { tp.Services[0].Context = "/etc" },
		"bad image":         func(tp *Template) { tp.Services[0].Source, tp.Services[0].Image = SourceImage, "Bad Image" },
		"repo mount escape": func(tp *Template) { tp.Services[0].Mounts = []Mount{{Kind: MountRepo, Source: "../..", Target: "/x"}} },
		"host path mount": func(tp *Template) {
			tp.Services[0].Mounts = []Mount{{Kind: "bind", Source: "/var/run/docker.sock", Target: "/s"}}
		},
		"undeclared volume":  func(tp *Template) { tp.Services[0].Mounts = []Mount{{Kind: MountVolume, Source: "nope", Target: "/x"}} },
		"mount at root":      func(tp *Template) { tp.Services[0].Mounts = []Mount{{Kind: MountTmpfs, Target: "/"}} },
		"dotdot target":      func(tp *Template) { tp.Services[0].Mounts = []Mount{{Kind: MountTmpfs, Target: "/a/../b"}} },
		"port out of range":  func(tp *Template) { tp.Services[0].Ports[0].Prod = 70000 },
		"reserved network":   func(tp *Template) { tp.Networks = []Network{{Name: "cfdb"}} },
		"undeclared network": func(tp *Template) { tp.Services[0].Networks = []string{"x"} },
		"db without preset":  func(tp *Template) { tp.Services[0].Database = true },
		"bad env key":        func(tp *Template) { tp.Services[0].Env = []EnvVar{{Key: "1A", Value: "x"}} },
		"reserved env key":   func(tp *Template) { tp.Services[0].Env = []EnvVar{{Key: "COPPERFORGE_PUBLIC_URL", Value: "x"}} },
		"db env override": func(tp *Template) {
			tp.Postgres, tp.Services[0].Database = 18, true
			tp.Services[0].Env = []EnvVar{{Key: "DATABASE_URL", Value: "x"}}
		},
		"bad depends":       func(tp *Template) { tp.Services[0].DependsOn = []string{"app"} },
		"memory too small":  func(tp *Template) { tp.Services[0].MemoryMB = 1 },
		"bad restart":       func(tp *Template) { tp.Services[0].Restart = "sometimes" },
		"legacy other name": func(tp *Template) { tp.Volumes = append(tp.Volumes, Volume{Name: "x", Legacy: true}) },
		"no services":       func(tp *Template) { tp.Services = nil },
		"same host port": func(tp *Template) {
			tp.Services = append(tp.Services, Service{Name: "two", Source: SourceImage, Image: "nginx", Ports: []Port{{Container: 80, Public: true, Prod: 80}}})
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			tp := base()
			mutate(&tp)
			if _, err := Clean(tp); err == nil || !errors.Is(err, ErrInvalid) {
				t.Fatalf("Clean = %v, want invalid", err)
			}
			if _, err := Compile(tp, "a"); err == nil {
				t.Fatal("Compile accepted an invalid template")
			}
		})
	}
}

func TestParseRefusesUnknownFields(t *testing.T) {
	if _, err := Parse([]byte(`{"services":[{"name":"a","source":"image","image":"nginx","privileged":true}]}`)); err == nil {
		t.Fatal("unknown field accepted")
	}
	tp, err := Parse([]byte(`{"services":[{"name":"web","image":"nginx:1.28","ports":[{"container":80,"public":true,"prod":8080}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if s := tp.Services[0]; s.Source != SourceImage || s.Restart != "unless-stopped" || !s.Ports[0].Primary {
		t.Fatalf("not normalized: %+v", s)
	}
	back, err := Parse([]byte(tp.JSON()))
	if err != nil || back.JSON() != tp.JSON() {
		t.Fatalf("round trip: %v\n%s\n%s", err, back.JSON(), tp.JSON())
	}
}

func TestPresets(t *testing.T) {
	var tp Template
	var err error
	tp, err = AddPreset(tp, PresetApp, PresetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	tp, err = AddPreset(tp, PresetApp, PresetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if tp.Services[1].Name != "app2" || tp.Services[1].Ports[0].Prod == 80 || tp.Volumes[1].Legacy {
		t.Fatalf("second app = %+v, volumes %+v", tp.Services[1], tp.Volumes)
	}
	tp, err = AddPreset(tp, PresetPostgres, PresetOptions{Postgres: 18})
	if err != nil || !tp.Services[0].Database || !tp.Services[1].Database {
		t.Fatalf("postgres: %v %+v", err, tp.Services)
	}
	if _, err := AddPreset(tp, PresetPostgres, PresetOptions{Postgres: 18}); err == nil {
		t.Fatal("second database accepted")
	}
	if _, err := AddPreset(tp, "nope", PresetOptions{}); err == nil {
		t.Fatal("unknown preset accepted")
	}
	if got := tp.Published(ScopeProd); len(got) != 2 || !got[0].Primary {
		t.Fatalf("published = %+v", got)
	}
}

func TestLineDiff(t *testing.T) {
	d := LineDiff("a\nb\nc\n", "a\nx\nc\n")
	var ops string
	for _, l := range d {
		ops += string(l.Op)
	}
	if ops != " -+ " && ops != " +- " {
		t.Fatalf("ops = %q", ops)
	}
	if Changed(LineDiff("a\n", "a\n")) || !Changed(d) {
		t.Fatal("Changed")
	}
}

func TestNames(t *testing.T) {
	if Project("my.app") != "cf_my_app" || Resource("my.app", "web") != "copperforge-my.app_web" {
		t.Fatal("names")
	}
	if _, err := Compile(FromLegacy("static_docker", 0, 80, 0, false, 0), "../x"); err == nil {
		t.Fatal("bad dir accepted")
	}
}

// TestInternalNetworkPublic: a service with public ports must be on a
// network that is not internal (Docker cannot publish from one).
func TestInternalNetworkPublic(t *testing.T) {
	tm := FromLegacy("container", 3000, 8080, 0, false, 0)
	tm.Networks = []Network{{Name: "back", Internal: true}, {Name: "front"}}
	tm.Services[0].Networks = []string{"back"}
	if _, err := Clean(tm); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "internal network cannot publish") {
		t.Fatalf("internal only: %v", err)
	}
	tm.Services[0].Networks = []string{"back", "front"}
	if _, err := Clean(tm); err != nil {
		t.Fatalf("with an open network: %v", err)
	}
}
