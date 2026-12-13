package dotenv

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestEditKeepsOtherLines(t *testing.T) {
	text := "# mail\nexport SMTP_HOST=mail # relay\nPEM=\"a\nA=1\nb\"\nA=2\n\nA=3"
	got, err := Parse(text)
	if err != nil || !reflect.DeepEqual(Names(got), []string{"SMTP_HOST", "PEM", "A"}) {
		t.Fatalf("%v %v", Names(got), err)
	}
	if got[0].Value() != "mail" || got[1].Value() != "a\nA=1\nb" {
		t.Fatalf("values: %+v", got)
	}
	out, err := Set(text, "A", "x y")
	if err != nil || out != "# mail\nexport SMTP_HOST=mail # relay\nPEM=\"a\nA=1\nb\"\n\nA='x y'\n" {
		t.Fatalf("%q %v", out, err)
	}
	out, ok, err := Delete(out, "PEM")
	if err != nil || !ok || out != "# mail\nexport SMTP_HOST=mail # relay\n\nA='x y'\n" {
		t.Fatalf("%q %v %v", out, ok, err)
	}
	if _, ok, _ := Delete(out, "NOPE"); ok {
		t.Fatal("deleted a missing variable")
	}
	if out, _ = Set("X=1", "Y", ""); out != "X=1\nY=\n" {
		t.Fatalf("append: %q", out)
	}
}

func TestParseRefuses(t *testing.T) {
	for text, want := range map[string]string{
		"A=1\nhunter2 is it":                "line 2 is not NAME=value",
		"A=\"hunter2\n":                     "line 1 opens a quote",
		"A=\x00":                            "not plain text",
		"A=" + strings.Repeat("x", MaxSize): "larger than",
	} {
		_, err := Parse(text)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%.20q: %v", text, err)
		}
	}
	for _, name := range []string{"", "1A", "A-B", "A B", "A=B", "A\nB"} {
		if _, err := Set("", name, "x"); err == nil {
			t.Errorf("name %q accepted", name)
		}
	}
}

var awkward = []string{"plain", "", "two words", "a#b", "a #b", `$HOME ${X}`, `it's $5`, `say "hi"`, `back\slash`, `it's\`, `\n literal`,
	"line1\nline2\n", "tab\there", `it's a \$ and "q" \\ end\`,
	"postgres://u:p@h:5/db?x=y&z=1", // pragma: allowlist secret
	" spaced ", "é ü", "`cmd` !x", `'`, `"`}

func TestQuoteRoundTrip(t *testing.T) {
	for _, v := range awkward {
		text, err := Set("", "V", v)
		if err != nil {
			t.Fatal(err)
		}
		got, err := Parse(text)
		if err != nil || len(got) != 1 || got[0].Value() != v || strings.Count(text, "\n") != 1 {
			t.Errorf("%q: %q %v", v, text, err)
		}
	}
}

// TestComposeReadsQuotes asks the real docker compose, where there is one
// (no daemon needed), to read what Set writes.
func TestComposeReadsQuotes(t *testing.T) {
	if exec.Command("docker", "compose", "version").Run() != nil {
		t.Skip("no docker compose")
	}
	dir := t.TempDir()
	text, want := "", map[string]string{}
	for i, v := range awkward {
		name := "V_" + string(rune('A'+i))
		text, _ = Set(text, name, v)
		want[name] = v
	}
	_ = os.WriteFile(filepath.Join(dir, ".env"), []byte(text), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services:\n  a:\n    image: x\n    env_file: [.env]\n"), 0o600)
	cmd := exec.Command("docker", "compose", "--env-file", "/dev/null", "-f", "compose.yaml", "config", "--format", "json")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	var cfg struct {
		Services map[string]struct{ Environment map[string]string }
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	for name, v := range want {
		// compose prints every $ doubled.
		if got := strings.ReplaceAll(cfg.Services["a"].Environment[name], "$$", "$"); got != v {
			t.Errorf("%s: compose reads %q, want %q", name, got, v)
		}
	}
}

func TestSecrets(t *testing.T) {
	got := Secrets("NODE_ENV=production\nPORT=80808080\nSITE=https://shop.example.com\nAPI_KEY=abcdef\nDB='mysql://u:pw@h/x'\nOTHER=x7Gh29sKq\nPIN_KEY=123\n")
	if want := []string{"abcdef", "mysql://u:pw@h/x", "x7Gh29sKq"}; !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}
}
