package deploy

import (
	"errors"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
)

func TestDockerfileBases(t *testing.T) {
	df := "# syntax=docker/dockerfile:1\nARG V=1\nFROM --platform=$BUILDPLATFORM golang:1.27 AS build\nfrom node:22-alpine as web\n" +
		"FROM build AS test\nFROM golang:${V}\nFROM scratch\nFROM gcr.io/distroless/static\n"
	if got := strings.Join(DockerfileBases([]byte(df)), ","); got != "golang:1.27,node:22-alpine,gcr.io/distroless/static" {
		t.Fatalf("bases %q", got)
	}
}

func TestTestImages(t *testing.T) {
	tmpl := &compose.Template{Services: []compose.Service{
		{Name: "web", Source: compose.SourceBuild, Context: "app", Dockerfile: "Dockerfile.dev"},
		{Name: "cache", Source: compose.SourceImage, Image: "redis:7"},
		{Name: "dup", Source: compose.SourceImage, Image: "golang:1.27"},
		{Name: "bad", Source: compose.SourceImage, Image: "UPPER:1"},
		{Name: "gone", Source: compose.SourceBuild, Context: "."},
	}}
	read := func(name string) ([]byte, error) {
		if name == "app/Dockerfile.dev" {
			return []byte("FROM golang:1.27\n"), nil
		}
		return nil, errors.New("missing")
	}
	if got := strings.Join(TestImages(tmpl, read), ","); got != "golang:1.27,redis:7" {
		t.Fatalf("images %q", got)
	}
	if TestImages(nil, read) != nil {
		t.Fatal("images without a template")
	}
}

// The execs pass the agent's protocol checks, carry no command, and the
// scripts take the command only as a file copied into the container.
func TestTestExecs(t *testing.T) {
	dir, name, br := TestNames(12, 345)
	if dir != "cftest.r12.s345" || name != "cftest-r12-s345" || len(br) != 15 || !strings.HasPrefix(br, "cft") {
		t.Fatalf("names %q %q %q", dir, name, br)
	}
	if !nodeproto.ValidAppDir(dir) || !ReservedAppDir(dir) || ReservedAppDir("shop") {
		t.Fatal("test directory name")
	}
	rel := nodeproto.Release{DeploymentID: 1 << 52, SHA256: strings.Repeat("a", 64), Size: 10}
	run := TestRunExec("test-12-345-run-x1", 12, 345, "gcr.io/distroless/static@sha256:"+strings.Repeat("b", 64), TestMaxTimeout, rel)
	stop := TestStopExec("test-12-345-stop-x1", 12, 345)
	for _, x := range []nodeproto.AppExec{run, stop} {
		if err := x.Validate(); err != nil {
			t.Fatalf("%s: %v", x.ID, err)
		}
		if len(x.Env) != 0 {
			t.Fatalf("env %v", x.Env)
		}
	}
	if run.Dir != dir || stop.Dir != "" || run.Timeout > nodeproto.MaxExecTimeout {
		t.Fatalf("dirs/timeouts: %+v %+v", run, stop)
	}
	for _, s := range []string{TestRunScript, TestStopScript} {
		if len(s) > nodeproto.MaxScript || strings.Contains(s, "eval") || strings.Contains(s, "docker run -v") || strings.Contains(s, "--volume") || strings.Contains(s, "--mount") || strings.Contains(s, "--privileged") {
			t.Fatal("script")
		}
	}
	if !strings.Contains(TestRunScript, `docker cp command.sh "$name:/tmp/.copperforge-command.sh"`) ||
		!strings.Contains(TestRunScript, "if ! isolate; then") ||
		strings.Index(TestRunScript, "if ! isolate; then") > strings.Index(TestRunScript, "docker run -d") {
		t.Fatal("the container must start only after the isolation is in place")
	}
	for _, img := range []string{"-rm", "a b", "a/../b", "$(id)", ""} {
		if ValidTestImage(img) {
			t.Fatalf("image %q accepted", img)
		}
	}
}
