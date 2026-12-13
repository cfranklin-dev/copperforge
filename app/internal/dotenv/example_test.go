package dotenv

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseExample(t *testing.T) {
	text := "# ---- Mail ----\r\n\r\n# The SMTP server\r\n# that sends mail.\r\nSMTP_HOST=mail.example.com\r\n" +
		"SMTP_PORT=587 # TLS port\n" +
		"# SMTP_FROM=\"Shop <shop@example.com>\"\n" +
		"not a variable\n" +
		"BAD='never closed\n" +
		"export API_KEY=\n" +
		"# API_KEY=again\n" +
		"COLOR='#fff'\n"
	want := []Option{
		{Name: "SMTP_HOST", Example: "mail.example.com", Help: "The SMTP server that sends mail."},
		{Name: "SMTP_PORT", Example: "587", Help: "TLS port"},
		{Name: "SMTP_FROM", Example: "Shop <shop@example.com>", Optional: true},
		{Name: "API_KEY"},
		{Name: "COLOR", Example: "#fff"},
	}
	if got := ParseExample(text); !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if got := ParseExample("# off\n# A=1\n# on\nA=2\n"); len(got) != 1 || got[0] != (Option{Name: "A", Example: "2", Help: "on"}) {
		t.Fatalf("duplicate: %+v", got)
	}
	var many strings.Builder
	for i := range MaxOptions + 5 {
		many.WriteString("V" + strings.Repeat("X", i%100) + strings.Repeat("Y", i/100) + "=1\n")
	}
	if got := ParseExample(many.String()); len(got) != MaxOptions {
		t.Fatalf("%d options", len(got))
	}
}

func TestLooksSecret(t *testing.T) {
	for _, c := range []struct {
		name, value string
		want        bool
	}{
		{"SESSION_SECRET", "changeme", true}, {"TOKEN_TTL", "3600", false}, {"AUTH_URL", "https://auth.example.com", false},
		{"ALLOWED_HOSTS", "a.example.com,b", false}, {"API_KEY", "", false}, {"AUTH_URL", "https://u:p@example.com", true}, // pragma: allowlist secret
		{"DATABASE_URL", "postgres://app:" + "pw@db:5432/app", true}, {"REDIS_URL", "redis://cache:6379", false}, {"ADMIN_MAIL", "a@example.com", false},
	} {
		if got := LooksSecret(c.name, c.value); got != c.want {
			t.Errorf("%s=%s: %v", c.name, c.value, got)
		}
	}
}
