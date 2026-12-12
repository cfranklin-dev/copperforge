package nodeproto

import "testing"

func TestParseLogSources(t *testing.T) {
	got, err := ParseLogSources("/var/log/nginx/error.log\n\njournal:nginx.service\ndocker:web-1\nfile:/var/log/syslog\n/var/log/nginx/error.log\n")
	if err != nil || len(got) != 4 || got[0] != (LogSource{LogFile, "/var/log/nginx/error.log"}) || got[2] != (LogSource{LogDocker, "web-1"}) {
		t.Fatalf("%+v %v", got, err)
	}
	if FormatLogSources(got) != "/var/log/nginx/error.log\njournal:nginx.service\ndocker:web-1\n/var/log/syslog" {
		t.Fatalf("format %q", FormatLogSources(got))
	}
	if ValidLogSources(got) != nil {
		t.Fatal("valid sources refused")
	}
	for _, bad := range []string{"var/log/x", "/var/log/../etc/shadow", "/var/log/a b", "journal:$(id)", "docker:-x", "http://x", "/x;rm", "/var//log"} {
		if _, err := ParseLogSource(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if ValidLogSources([]LogSource{{Kind: "file", Target: "relative"}}) == nil {
		t.Fatal("invalid source accepted")
	}
}
