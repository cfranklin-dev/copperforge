package download

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestPublic(t *testing.T) {
	for addr, want := range map[string]bool{
		"1.1.1.1": true, "140.82.112.3": true, "2606:4700:4700::1111": true, "::ffff:8.8.8.8": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.17.0.1": false, "192.168.1.1": false, "100.64.0.1": false,
		"169.254.169.254": false, "0.0.0.0": false, "224.0.0.1": false, "255.255.255.255": false, "198.18.0.1": false,
		"::1": false, "::": false, "fe80::1": false, "fd00::1": false, "ff02::1": false, "::ffff:127.0.0.1": false,
		"::ffff:192.168.0.1": false, "64:ff9b::7f00:1": false, "2002:7f00:1::": false, "2001:0:1::1": false, "::7f00:1": false,
	} {
		if got := Public(netip.MustParseAddr(addr)); got != want {
			t.Errorf("Public(%s) = %v, want %v", addr, got, want)
		}
	}
	if err := guard("tcp", "1.1.1.1:443", nil); err != nil {
		t.Errorf("public address refused: %v", err)
	}
	if err := guard("tcp", "1.1.1.1:22", nil); !errors.Is(err, ErrBlocked) {
		t.Errorf("port 22: %v", err)
	}
}

// The real fetcher never connects to this machine, by address or by name.
func TestFetchRefusesLoopback(t *testing.T) {
	for _, u := range []string{"https://127.0.0.1/x", "https://localhost/x", "https://[::1]/x", "https://169.254.169.254/latest", "https://2130706433/x"} {
		if _, err := New().Fetch(context.Background(), u); err == nil {
			t.Errorf("%s was fetched", u)
		} else if !strings.Contains(u, "2130706433") && !errors.Is(err, ErrBlocked) {
			t.Errorf("%s: %v, want ErrBlocked", u, err)
		}
	}
}

func TestFetchRefusesURLs(t *testing.T) {
	for _, u := range []string{"http://example.com/", "ftp://example.com/", "file:///etc/passwd", "https://", "https://u:p@example.com/", // pragma: allowlist secret
		"https://example.com:8443/", "https://example.com/" + strings.Repeat("a", maxURL), "::"} {
		if _, err := New().Fetch(context.Background(), u); err == nil || errors.Is(err, ErrBlocked) {
			t.Errorf("%.40q: err = %v, want a URL error", u, err)
		}
	}
}

// testFetcher sends example.com to srv; every other host goes through the
// real guard.
func testFetcher(t *testing.T, h http.Handler) *Fetcher {
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == "example.com:443" {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		return (&net.Dialer{Control: guard}).DialContext(ctx, network, addr)
	}
	return newFetcher(tr)
}

func TestFetch(t *testing.T) {
	body := "\x89PNG\x00\xff"
	mux := http.NewServeMux()
	mux.HandleFunc("/a.png", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Referer") != "" {
			t.Errorf("unexpected headers: %v", r.Header)
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/a.png", http.StatusFound) })
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", http.StatusFound) })
	mux.HandleFunc("/lan", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://192.168.1.1/", http.StatusFound)
	})
	mux.HandleFunc("/plain", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.com/a.png", http.StatusFound)
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		for range 20 { // no Content-Length
			_, _ = w.Write(make([]byte, 100))
			w.(http.Flusher).Flush()
		}
	})
	f := testFetcher(t, mux)
	f.max = 1000
	for _, p := range []string{"/a.png", "/moved"} {
		got, err := f.Fetch(context.Background(), "https://example.com"+p)
		if err != nil || string(got.Data) != body || got.Type != "image/png" || got.URL != "https://example.com/a.png" {
			t.Errorf("%s: %+v, %v", p, got, err)
		}
	}
	if _, err := f.Fetch(context.Background(), "https://example.com/lan"); !errors.Is(err, ErrBlocked) {
		t.Errorf("redirect to the LAN: %v", err)
	}
	if _, err := f.Fetch(context.Background(), "https://example.com/big"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversize: %v", err)
	}
	for _, p := range []string{"/loop", "/plain", "/missing"} {
		if _, err := f.Fetch(context.Background(), "https://example.com"+p); err == nil {
			t.Errorf("%s was fetched", p)
		}
	}
}
