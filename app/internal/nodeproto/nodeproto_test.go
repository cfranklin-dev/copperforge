package nodeproto

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	msg := AuthMessage(7, "nonce")
	sig := Sign(priv, msg)
	if !Verify(pub, msg, sig) {
		t.Fatal("valid signature rejected")
	}
	if Verify(pub, AuthMessage(8, "nonce"), sig) {
		t.Fatal("signature accepted for another node")
	}
	if Verify(pub, AuthMessage(7, "other"), sig) {
		t.Fatal("signature accepted for another challenge")
	}
	if Verify(pub, msg, "not base64!") {
		t.Fatal("garbage signature accepted")
	}
	if string(DownloadMessage(1, "amd64", 5)) == string(AuthMessage(1, "amd64")) {
		t.Fatal("download and auth messages must differ")
	}
}

func TestPublicKeyAndFingerprint(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	got, err := ParsePublicKey(EncodePublicKey(pub))
	if err != nil || !got.Equal(pub) {
		t.Fatalf("round trip: %v", err)
	}
	if _, err := ParsePublicKey("AAAA"); err == nil {
		t.Fatal("short key accepted")
	}
	if fp := Fingerprint(pub); !strings.HasPrefix(fp, "SHA256:") || len(fp) != 7+43 {
		t.Fatalf("fingerprint %q", fp)
	}
}

func TestEnrollValidate(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	ok := EnrollRequest{Token: "t", PublicKey: EncodePublicKey(pub), Hostname: "web-1.example", OSID: "debian", OSVersion: "12", Arch: "amd64"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*EnrollRequest){
		"token":    func(r *EnrollRequest) { r.Token = "" },
		"key":      func(r *EnrollRequest) { r.PublicKey = "x" },
		"hostname": func(r *EnrollRequest) { r.Hostname = "a b" },
		"os":       func(r *EnrollRequest) { r.OSID = "<script>" },
		"arch":     func(r *EnrollRequest) { r.Arch = "386" },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s: invalid request accepted", name)
		}
	}
}

func TestFreshTime(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	if !FreshTime(now.Unix()-60, now) || FreshTime(now.Unix()-600, now) || FreshTime(now.Unix()+600, now) {
		t.Fatal("skew check wrong")
	}
}

func TestMsg(t *testing.T) {
	m, err := NewMsg(TypeUpdate, Update{Version: "v", SHA256: "s"})
	if err != nil {
		t.Fatal(err)
	}
	var u Update
	if err := m.Decode(&u); err != nil || u.Version != "v" {
		t.Fatalf("decode: %v %+v", err, u)
	}
	if err := (Msg{Type: TypePending}).Decode(&u); err == nil {
		t.Fatal("decode of empty data should fail")
	}
}

func TestParsePorts(t *testing.T) {
	got, err := ParsePorts("8080, 9000/UDP\n53/udp 53/tcp")
	if err != nil || len(got) != 4 || got[1] != (FirewallPort{9000, "udp"}) || got[0].Rule() != "8080/tcp" {
		t.Fatalf("%+v %v", got, err)
	}
	if FormatPorts(got) != "8080, 9000/udp, 53/udp, 53" {
		t.Fatalf("format %q", FormatPorts(got))
	}
	for _, bad := range []string{"70000", "80/sctp", "80, 80/tcp", "eighty", "1;rm"} {
		if _, err := ParsePorts(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
