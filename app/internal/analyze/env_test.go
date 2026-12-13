package analyze

import (
	"strings"
	"testing"

	"copperforge/internal/gitrepo"
)

func TestEnvReads(t *testing.T) {
	code := strings.Join([]string{
		`a := os.Getenv("GO_VAR")`, `b = os.environ["PY_A"], os.environ.get('PY_B', "x")`, `c = process.env.NODE_VAR || import.meta.env.VITE_URL`,
		`d = env::var("RUST_VAR")`, `e = ENV.fetch("RUBY_VAR")`, `f := envInt("HELPER", 3)`, `g = process.env["IDX"]`, `h = env!("BUILT")`,
		`environment := "NOT_THIS"`, `x.envelope(y)`, `os.Getenv("GO_VAR")`, `os.Getenv("GO_VAR") // third`,
	}, "\n")
	var names []string
	for _, r := range EnvReads([]gitrepo.TreeFile{
		{Path: "main.go", Content: code}, {Path: "README.md", Content: `os.Getenv("DOC")`}, {Path: "node_modules/a.js", Content: "process.env.DEP"},
		{Path: "app/main_test.go", Content: `os.Getenv("TESTING")`},
	}) {
		names = append(names, r.Name)
	}
	if got := strings.Join(names, " "); got != "GO_VAR PY_A PY_B NODE_VAR VITE_URL RUST_VAR RUBY_VAR HELPER IDX BUILT GO_VAR" {
		t.Fatal(got)
	}
}

func TestParseEnv(t *testing.T) {
	got, err := ParseEnv(`{"variables":[
		{"name":"MODE","description":" The\n mode. ","kind":"value","dev":"debug","prod":"release"},
		{"name":"MODE","description":"again","kind":"value","dev":"x","prod":"x"},
		{"name":"1BAD","description":"","kind":"value","dev":"x","prod":"x"},
		{"name":"SESSION_SECRET","description":"","kind":"generate","dev":"made-up","prod":""},
		{"name":"API_KEY","description":"","kind":"value","dev":"sk-123456","prod":"changeme"},
		{"name":"MULTI","description":"","kind":"value","dev":"a\nB=1","prod":"ok"},
		{"name":"DATABASE_URL","description":"","kind":"value","dev":"postgres://app:pw@db/app","prod":""},
		{"name":"ODD","description":"","kind":"bogus","dev":"x","prod":"x"}],"notes":"Check  it."}`)
	if err != nil {
		t.Fatal(err)
	}
	want := []EnvVariable{{"MODE", "The mode.", EnvValue, "debug", "release"}, {"SESSION_SECRET", "", EnvGenerate, "", ""},
		{"API_KEY", "", EnvExternal, "", ""}, {"MULTI", "", EnvValue, "", "ok"}, {"DATABASE_URL", "", EnvExternal, "", ""}, {"ODD", "", EnvExternal, "", ""}}
	if len(got.Variables) != len(want) || got.Notes != "Check it." {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got.Variables[i] != want[i] {
			t.Errorf("%+v, want %+v", got.Variables[i], want[i])
		}
	}
	if _, err := ParseEnv("sorry"); err == nil {
		t.Fatal("prose was accepted")
	}
}
