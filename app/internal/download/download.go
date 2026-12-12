// Package download fetches files from the public internet for agent steps
// (issue #154). URLs come from a model, so they are untrusted: only https
// on port 443 is allowed, and the address actually connected to is checked
// when the connection is made, so neither DNS tricks nor redirects can
// reach the LAN, this host or a cloud metadata service.
package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"

	"copperforge/internal/deploy"
)

const (
	// MaxBytes is the largest file Fetch returns.
	MaxBytes = 10 << 20
	// maxURL is the longest accepted URL.
	maxURL       = 2000
	maxRedirects = 5
	timeout      = 2 * time.Minute
)

var (
	// ErrBlocked is returned for addresses that are not public.
	ErrBlocked = errors.New("the address is not on the public internet")
	// ErrTooLarge is returned for files over MaxBytes.
	ErrTooLarge = fmt.Errorf("the file is larger than %d MB", MaxBytes>>20)
)

// blocked are the destinations refused besides what Public checks itself:
// the test containers' list plus special-purpose ranges and the IPv6
// ranges that embed IPv4 addresses.
var blocked = func() []netip.Prefix {
	list := append([]string{
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	}, deploy.TestBlockedNets...)
	out := make([]netip.Prefix, len(list))
	for i, p := range list {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}()

// globalV6 is the only IPv6 range with public unicast addresses.
var globalV6 = netip.MustParsePrefix("2000::/3")

// Public reports whether ip is an address on the public internet.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	if ip.Is6() && !globalV6.Contains(ip) {
		return false
	}
	for _, p := range blocked {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// guard is the dialer's Control function: it sees the resolved address of
// every connection, after DNS.
func guard(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || !Public(ap.Addr()) || ap.Port() != 443 {
		return ErrBlocked
	}
	return nil
}

// File is a downloaded file.
type File struct {
	URL  string // after redirects
	Type string // the Content-Type the server sent
	Data []byte
}

// Fetcher downloads files.
type Fetcher struct {
	client *http.Client
	max    int64
}

// New returns a Fetcher that reaches public https addresses only. It
// ignores proxy settings: through a proxy the guard would see the proxy's
// address instead of the destination's.
func New() *Fetcher {
	d := &net.Dialer{Timeout: 15 * time.Second, Control: guard}
	return newFetcher(&http.Transport{
		DialContext:           d.DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
		ForceAttemptHTTP2:     true,
	})
}

func newFetcher(rt http.RoundTripper) *Fetcher {
	return &Fetcher{max: MaxBytes, client: &http.Client{
		Transport: rt,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return errors.New("too many redirects")
			}
			req.Header.Del("Referer")
			return checkURL(req.URL)
		},
	}}
}

// checkURL refuses what the guard cannot see: the scheme and credentials.
func checkURL(u *url.URL) error {
	switch {
	case u.Scheme != "https":
		return errors.New("only https:// URLs can be downloaded")
	case u.Hostname() == "":
		return errors.New("the URL has no host")
	case u.User != nil:
		return errors.New("URLs with credentials are refused")
	case u.Port() != "" && u.Port() != "443":
		return errors.New("only port 443 can be used")
	}
	return nil
}

// Fetch downloads rawURL.
func (f *Fetcher) Fetch(ctx context.Context, rawURL string) (File, error) {
	rawURL = strings.TrimSpace(rawURL)
	if len(rawURL) > maxURL {
		return File{}, fmt.Errorf("the URL is longer than %d characters", maxURL)
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return File{}, errors.New("the URL is not valid")
	}
	if err := checkURL(u); err != nil {
		return File{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return File{}, errors.New("the URL is not valid")
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; file-download)")
	req.Header.Set("Accept", "*/*")
	res, err := f.client.Do(req)
	if err != nil {
		if errors.Is(err, ErrBlocked) {
			return File{}, ErrBlocked
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the URL the caller knows
		}
		return File{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return File{}, fmt.Errorf("the server answered %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	if res.ContentLength > f.max {
		return File{}, ErrTooLarge
	}
	// The limit counts decompressed bytes.
	data, err := io.ReadAll(io.LimitReader(res.Body, f.max+1))
	if err != nil {
		return File{}, fmt.Errorf("read the file: %w", err)
	}
	if int64(len(data)) > f.max {
		return File{}, ErrTooLarge
	}
	return File{URL: res.Request.URL.String(), Type: res.Header.Get("Content-Type"), Data: data}, nil
}
