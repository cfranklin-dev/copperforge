package compose

import (
	"fmt"
	"strings"
)

// Preset keys.
const (
	PresetApp      = "app"
	PresetStatic   = "static"
	PresetRedis    = "redis"
	PresetPostgres = "postgres"
)

// StaticImage is the nginx image of the static site preset (the old
// static_docker type's).
const StaticImage = "nginx:1.28-alpine"

// RedisImage is the Redis preset's image.
const RedisImage = "redis:8-alpine"

// staticCommand writes nginx's server block (dotfiles such as the release
// marker and .copperforge/ answer 404) and starts nginx in the foreground.
var staticCommand = []string{"sh", "-c", `printf "%s\n" "server {" "listen 80;" "root /usr/share/nginx/html;" "index index.html;" "location ~ /\\. { return 404; }" "location / { try_files $uri $uri/ =404; }" "}" > /etc/nginx/conf.d/default.conf && exec nginx -g "daemon off;"`}

// Preset is a built-in starting point offered on the Docker tab.
type Preset struct {
	Key, Name, About string
}

// Presets are the built-in presets in the order offered.
var Presets = []Preset{
	{PresetApp, "App from Dockerfile", "Builds the repository's root Dockerfile; the app listens on port 8080 inside the container, published on a public port; a kept volume at /data; the app directory's .env as its environment."},
	{PresetStatic, "Static site (nginx)", "nginx serves the repository's files (an index.html at the root) read-only on a public port. For sites that need no build."},
	{PresetPostgres, "PostgreSQL (managed)", "A managed PostgreSQL database run by Copperforge's deploy script: password made on the node, no published port, nightly and pre-deploy backups, never upgraded silently. Services marked \"uses the database\" reach it as host db."},
	{PresetRedis, "Redis", "Redis on the project's private network (no published port), data in a kept volume."},
}

// PresetByKey finds a preset.
func PresetByKey(key string) (Preset, bool) {
	for _, p := range Presets {
		if p.Key == key {
			return p, true
		}
	}
	return Preset{}, false
}

// PresetOptions tune AddPreset.
type PresetOptions struct {
	Name     string // the service's name ("" = the preset's key, numbered when taken)
	AppPort  int    // container port of the app preset (0 = 8080)
	ProdPort int    // public host port (0 = the first free from 80)
	DevPort  int    // dev host port (0 = the prod port)
	Postgres int    // PostgreSQL major for the postgres preset
}

// AddPreset adds a preset to a template: a service (app, static, redis)
// with the volume it needs, or the managed database (postgres), which
// marks the app services as using it.
func AddPreset(t Template, key string, o PresetOptions) (Template, error) {
	t = Normalize(t)
	if key == PresetPostgres {
		if t.Postgres != 0 {
			return t, fmt.Errorf("the managed database is already on")
		}
		if o.Postgres <= 0 {
			return t, fmt.Errorf("choose a PostgreSQL version")
		}
		t.Postgres = o.Postgres
		for i := range t.Services {
			if t.Services[i].Preset == PresetApp {
				t.Services[i].Database = true
				t.Services[i].Env = withoutDBNames(t.Services[i].Env)
			}
		}
		return t, nil
	}
	if _, ok := PresetByKey(key); !ok {
		return t, fmt.Errorf("unknown preset %q", key)
	}
	name := o.Name
	if name == "" {
		name = freeName(t, key)
	}
	if _, taken := t.Service(name); taken {
		return t, fmt.Errorf("a service named %s already exists", name)
	}
	prod := o.ProdPort
	if prod == 0 {
		prod = freePort(t, 80)
	}
	switch key {
	case PresetApp:
		port := o.AppPort
		if port == 0 {
			port = 8080
		}
		vol := "data"
		legacy := true
		if hasVolume(t, vol) {
			vol, legacy = freeVolume(t, name+"data"), false
		}
		t.Volumes = append(t.Volumes, Volume{Name: vol, Legacy: legacy})
		t.Services = append(t.Services, Service{Name: name, Preset: key, Source: SourceBuild, Context: ".", Dockerfile: "Dockerfile",
			Ports:    []Port{{Container: port, Public: true, Prod: prod, Dev: o.DevPort}},
			Mounts:   []Mount{{Kind: MountVolume, Source: vol, Target: "/data"}},
			EnvFile:  true,
			Database: t.Postgres != 0})
	case PresetStatic:
		t.Services = append(t.Services, Service{Name: name, Preset: key, Source: SourceImage, Image: StaticImage,
			Command: append([]string(nil), staticCommand...),
			Ports:   []Port{{Container: 80, Public: true, Prod: prod, Dev: o.DevPort}},
			Mounts:  []Mount{{Kind: MountRepo, Source: ".", Target: "/usr/share/nginx/html", ReadOnly: true}}})
	case PresetRedis:
		vol := freeVolume(t, name+"data")
		t.Volumes = append(t.Volumes, Volume{Name: vol})
		t.Services = append(t.Services, Service{Name: name, Preset: key, Source: SourceImage, Image: RedisImage,
			Command: []string{"redis-server", "--appendonly", "yes"},
			Ports:   []Port{{Container: 6379}},
			Mounts:  []Mount{{Kind: MountVolume, Source: vol, Target: "/data"}}})
	}
	return Clean(t)
}

// FromLegacy converts the old deployment types (issue #123) to a
// template with the same behaviour: kind "container" is the app preset
// (its /data volume keeps its name and data, the managed database stays
// on with the same version), anything else the static site preset.
func FromLegacy(kind string, appPort, prodPort, devPort int, database bool, major int) Template {
	if prodPort < 1 || prodPort > 65535 {
		prodPort = 80
	}
	if devPort == prodPort || devPort < 0 || devPort > 65535 {
		devPort = 0
	}
	var t Template
	var err error
	if kind == "container" {
		if appPort < 1 || appPort > 65535 {
			appPort = 8080
		}
		if database && major > 0 {
			t.Postgres = major
		}
		t, err = AddPreset(t, PresetApp, PresetOptions{AppPort: appPort, ProdPort: prodPort, DevPort: devPort})
	} else {
		t, err = AddPreset(t, PresetStatic, PresetOptions{ProdPort: prodPort, DevPort: devPort})
	}
	if err != nil { // cannot happen: the presets are valid with valid ports
		panic(err)
	}
	return t
}

func withoutDBNames(env []EnvVar) []EnvVar {
	var out []EnvVar
	for _, e := range env {
		if !contains(DBEnvNames, e.Key) {
			out = append(out, e)
		}
	}
	return out
}

func freeName(t Template, base string) string {
	if _, taken := t.Service(base); !taken {
		return base
	}
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s%d", base, i)
		if _, taken := t.Service(n); !taken {
			return n
		}
	}
}

func hasVolume(t Template, name string) bool {
	for _, v := range t.Volumes {
		if v.Name == name {
			return true
		}
	}
	return false
}

func freeVolume(t Template, base string) string {
	base = strings.ToLower(base)
	if len(base) > maxNameLen-2 {
		base = base[:maxNameLen-2]
	}
	if !hasVolume(t, base) {
		return base
	}
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s%d", base, i)
		if !hasVolume(t, n) {
			return n
		}
	}
}

// freePort is the first host port from p that no public port of the
// template uses in either environment.
func freePort(t Template, p int) int {
	used := map[int]bool{}
	for _, env := range []string{ScopeProd, ScopeDev} {
		for _, hp := range t.PublicPorts(env) {
			used[hp] = true
		}
	}
	for used[p] && p < 65535 {
		if p == 80 {
			p = 8080
			continue
		}
		p++
	}
	return p
}
