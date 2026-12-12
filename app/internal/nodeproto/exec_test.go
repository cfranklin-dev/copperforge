package nodeproto

import (
	"strings"
	"testing"
)

func TestAppExecValidate(t *testing.T) {
	ok := AppExec{ID: "exec-0001", Script: "echo hi", Args: []string{"web", "abc123"}, Env: []string{"COPPERFORGE_STATIC_PORT=80"},
		Dir: "web", Release: &Release{DeploymentID: 3, SHA256: strings.Repeat("a", 64), Size: 10}, Timeout: 60}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*AppExec){
		"dir":      func(e *AppExec) { e.Dir = "../etc" },
		"dir dots": func(e *AppExec) { e.Dir = "a..b" },
		"arg":      func(e *AppExec) { e.Args = []string{"$(id)"} },
		"env":      func(e *AppExec) { e.Env = []string{"PATH=/tmp"} },
		"env val":  func(e *AppExec) { e.Env = []string{"COPPERFORGE_X=a b"} },
		"timeout":  func(e *AppExec) { e.Timeout = 0 },
		"release":  func(e *AppExec) { e.Release.SHA256 = "x" },
		"no dir":   func(e *AppExec) { e.Dir = "" },
		"script":   func(e *AppExec) { e.Script = "" },
	} {
		e := ok
		r := *ok.Release
		e.Release = &r
		mut(&e)
		if e.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
