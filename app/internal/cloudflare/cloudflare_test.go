package cloudflare_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"copperforge/internal/cloudflare"
	"copperforge/internal/cloudflare/cftest"
)

func client(f *cftest.Fake) *cloudflare.Client {
	return &cloudflare.Client{BaseURL: f.URL, AccountID: cftest.Account, Token: cftest.Token}
}

func TestTunnelLifecycle(t *testing.T) {
	ctx := context.Background()
	f := cftest.New(t)
	c := client(f)
	tun, err := c.CreateTunnel(ctx, "copperforge-prod-1")
	if err != nil || tun.ID == "" {
		t.Fatalf("create: %+v %v", tun, err)
	}
	if err := c.PutIngress(ctx, tun.ID, []cloudflare.Ingress{{Hostname: "shop.example.com", Service: "http://localhost:8080"},
		{Hostname: "grafana.example.net", Service: "https://localhost:3000", NoVerify: true}}); err != nil {
		t.Fatal(err)
	}
	ing := f.Ingress(tun.ID)
	if len(ing) != 3 || ing[2]["service"] != "http_status:404" || ing[1]["originRequest"] == nil || ing[0]["originRequest"] != nil {
		t.Fatalf("ingress = %v", ing)
	}
	tok, err := c.TunnelToken(ctx, tun.ID)
	if err != nil || tok == "" {
		t.Fatalf("token: %q %v", tok, err)
	}
	f.SetStatus(tun.ID, "healthy")
	got, err := c.GetTunnel(ctx, tun.ID)
	if err != nil || !got.Healthy() || len(got.Connections) != 1 || got.Connections[0].Colo != "fra06" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if err := c.DeleteTunnel(ctx, tun.ID); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteTunnel(ctx, tun.ID); err != nil {
		t.Fatalf("deleting a gone tunnel: %v", err)
	}
}

func TestEnsureCNAMEOwnership(t *testing.T) {
	ctx := context.Background()
	f := cftest.New(t)
	c := client(f)
	f.AddRecord("zone1", "A", "shop.example.com", "198.51.100.7", "")
	_, err := c.EnsureCNAME(ctx, "zone1", "example.com", "shop.example.com", "6f2c")
	var re *cloudflare.RecordExistsError
	if !errors.As(err, &re) || re.Type != "A" || !strings.Contains(err.Error(), "did not create") {
		t.Fatalf("foreign record: %v", err)
	}
	id, err := c.EnsureCNAME(ctx, "zone1", "example.com", "app.example.com", "6f2c")
	if err != nil {
		t.Fatal(err)
	}
	rec, _ := f.RecordByName("app.example.com")
	if rec.Type != "CNAME" || rec.Content != "6f2c.cfargotunnel.com" || !rec.Proxied || rec.Comment != cloudflare.RecordComment {
		t.Fatalf("record = %+v", rec)
	}
	// Moving to another tunnel updates Copperforge's own record in place.
	id2, err := c.EnsureCNAME(ctx, "zone1", "example.com", "app.example.com", "7a3d")
	if err != nil || id2 != id {
		t.Fatalf("move: %q %v", id2, err)
	}
	if rec, _ = f.RecordByName("app.example.com"); rec.Content != "7a3d.cfargotunnel.com" {
		t.Fatalf("moved record = %+v", rec)
	}
	if err := c.DeleteRecord(ctx, "zone1", id); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.RecordByName("app.example.com"); ok {
		t.Fatal("record not deleted")
	}
	// Someone else's record is never deleted.
	foreign := f.AddRecord("zone1", "TXT", "x.example.com", "hello", "")
	if err := c.DeleteRecord(ctx, "zone1", foreign); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.RecordByName("x.example.com"); !ok {
		t.Fatal("a record Copperforge did not create was deleted")
	}
}

// A route at the zone apex (issue #151) may sit beside the domain's mail
// and verification records, but not beside an address or another CNAME.
func TestEnsureCNAMEApex(t *testing.T) {
	ctx := context.Background()
	f := cftest.New(t)
	c := client(f)
	f.AddRecord("zone1", "MX", "example.com", "mail.example.net", "")
	f.AddRecord("zone1", "TXT", "example.com", "v=spf1 -all", "")
	id, err := c.EnsureCNAME(ctx, "zone1", "example.com", "example.com", "6f2c")
	if err != nil {
		t.Fatalf("apex beside MX/TXT: %v", err)
	}
	if id2, err := c.EnsureCNAME(ctx, "zone1", "example.com", "example.com", "7a3d"); err != nil || id2 != id {
		t.Fatalf("apex move: %q %v", id2, err)
	}
	// A TXT record below the apex still blocks: no flattening there.
	f.AddRecord("zone1", "TXT", "shop.example.com", "hello", "")
	if _, err := c.EnsureCNAME(ctx, "zone1", "example.com", "shop.example.com", "6f2c"); err == nil {
		t.Fatal("a CNAME was put beside a foreign TXT record below the apex")
	}
	f.AddRecord("zone2", "A", "example.org", "198.51.100.7", "")
	var re *cloudflare.RecordExistsError
	if _, err := c.EnsureCNAME(ctx, "zone2", "example.org", "example.org", "6f2c"); !errors.As(err, &re) || re.Type != "A" {
		t.Fatalf("apex beside a foreign A record: %v", err)
	}
}

func TestZonesAndErrors(t *testing.T) {
	ctx := context.Background()
	f := cftest.New(t)
	zs, err := client(f).Zones(ctx)
	if err != nil || len(zs) != 2 || zs[0].Name != "example.com" {
		t.Fatalf("zones: %+v %v", zs, err)
	}
	bad := &cloudflare.Client{BaseURL: f.URL, AccountID: cftest.Account, Token: "wrong"}
	_, err = bad.Zones(ctx)
	if err == nil || !strings.Contains(err.Error(), "Invalid API Token") || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("bad token error: %v", err)
	}
	if _, err := (&cloudflare.Client{BaseURL: f.URL, Token: cftest.Token}).CreateTunnel(ctx, "x"); err == nil {
		t.Fatal("no account ID accepted")
	}
	if _, err := client(f).GetTunnel(ctx, "../../zones"); err == nil {
		t.Fatal("path in a tunnel ID accepted")
	}
}
