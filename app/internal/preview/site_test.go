package preview

import "testing"

func TestExtractSite(t *testing.T) {
	out := "Rationale.\n\n```html file=index.html\n<!DOCTYPE html><link rel=stylesheet href=styles.css><a href=\"pages/about.html\">About</a>\n```\n\n" +
		"```css file=styles.css\nbody{color:red}\n```\n\n~~~html file=\"pages/about.html\"\n<!DOCTYPE html><p>About</p>\n~~~\n\n" +
		"```sh file=run.sh\nrm -rf /\n```\n\n```html file=../escape.html\nx\n```\n"
	site, ok := ExtractSite(out)
	if !ok || len(site) != 3 || site["styles.css"] != "body{color:red}" || site["pages/about.html"] != "<!DOCTYPE html><p>About</p>" {
		t.Fatalf("site %v %v", site, ok)
	}
	if p := site.Paths(); p[0] != Index || len(p) != 3 {
		t.Fatalf("paths %v", p)
	}

	// A single-document prototype is a site of one page.
	single, ok := ExtractSite("```html\n<!DOCTYPE html><h1>x</h1>\n```")
	if !ok || len(single) != 1 || single[Index] != "<!DOCTYPE html><h1>x</h1>" {
		t.Fatalf("single %v %v", single, ok)
	}
	// A lone named page becomes the index.
	if s, ok := ExtractSite("```html file=home.html\n<p>home</p>\n```"); !ok || s[Index] != "<p>home</p>" {
		t.Fatalf("lone page %v %v", s, ok)
	}
	if _, ok := ExtractSite("No design."); ok {
		t.Fatal("prose is a site")
	}
}

func TestCleanPath(t *testing.T) {
	for in, want := range map[string]string{
		"index.html": "index.html", "./css/app.css": "css/app.css", "/etc/passwd.txt": "", "a/../b.html": "",
		".hidden.css": "", "x.exe": "", `a\b.html`: "", "a/b/c/d/e.html": "", "img/logo.svg": "img/logo.svg",
	} {
		if got := CleanPath(in); got != want {
			t.Errorf("CleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}
