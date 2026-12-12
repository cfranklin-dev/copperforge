// Package cloudflare is the small part of the Cloudflare API that
// Copperforge's node tunnels need (issue #142): remotely managed tunnels
// (create, ingress configuration, connector token, status, delete), the
// account's zones, and the DNS records of tunnel routes.
//
// Copperforge only changes DNS records it created: each carries
// RecordComment, and OwnedBy checks it before a record is updated or
// deleted. The API token and the tunnel's connector token never appear in
// an error or a log line.
package cloudflare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is the Cloudflare API v4.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

// RecordComment marks the DNS records Copperforge created.
const RecordComment = "Managed by Copperforge (tunnel route)"

// Client calls the API for one account with one token.
type Client struct {
	BaseURL   string // "" = DefaultBaseURL
	AccountID string
	Token     string
	HTTP      *http.Client // nil = a client with a 30s timeout
}

var (
	accountRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	idRe      = regexp.MustCompile(`^[0-9A-Za-z-]{1,64}$`)
)

// ValidAccountID reports whether s looks like a Cloudflare account ID.
func ValidAccountID(s string) bool { return accountRe.MatchString(s) }

// APIError is an error answer of the API.
type APIError struct {
	Status   int
	Messages []string
}

func (e *APIError) Error() string {
	if len(e.Messages) == 0 {
		return "Cloudflare API: HTTP " + strconv.Itoa(e.Status)
	}
	return "Cloudflare API: " + strings.Join(e.Messages, "; ")
}

// NotFound reports whether err is an HTTP 404 answer.
func NotFound(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

type envelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// do sends a request and decodes the result into out (nil = ignore it).
func (c *Client) do(ctx context.Context, method, path string, body, out any) (envelope, error) {
	var env envelope
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return env, err
		}
		rd = bytes.NewReader(b)
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(base, "/")+path, rd)
	if err != nil {
		return env, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		// The URL holds no secret; the token is only in the header.
		return env, fmt.Errorf("Cloudflare API: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return env, fmt.Errorf("Cloudflare API: %w", err)
	}
	jerr := json.Unmarshal(data, &env)
	if resp.StatusCode/100 != 2 || jerr != nil || !env.Success {
		ae := &APIError{Status: resp.StatusCode}
		for _, e := range env.Errors {
			ae.Messages = append(ae.Messages, fmt.Sprintf("%s (code %d)", e.Message, e.Code))
		}
		if ae.Status/100 == 2 && len(ae.Messages) == 0 {
			ae.Messages = []string{"unexpected answer"}
		}
		return env, ae
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return env, fmt.Errorf("Cloudflare API: unexpected answer: %w", err)
		}
	}
	return env, nil
}

func (c *Client) account() (string, error) {
	if !ValidAccountID(c.AccountID) {
		return "", errors.New("the Cloudflare account ID is not set or invalid")
	}
	return "/accounts/" + c.AccountID, nil
}

func checkID(id string) error {
	if !idRe.MatchString(id) {
		return fmt.Errorf("invalid Cloudflare ID %q", id)
	}
	return nil
}

// Tunnel is a Cloudflare tunnel.
type Tunnel struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Status      string       `json:"status"` // inactive | degraded | healthy | down
	Connections []Connection `json:"connections"`
}

// Connection is one cloudflared connection to Cloudflare's edge.
type Connection struct {
	Colo          string    `json:"colo_name"`
	OriginIP      string    `json:"origin_ip"`
	OpenedAt      time.Time `json:"opened_at"`
	ClientVersion string    `json:"client_version"`
	Pending       bool      `json:"is_pending_reconnect"`
}

// Healthy reports whether cloudflared is connected (degraded counts: some
// connections are up).
func (t Tunnel) Healthy() bool { return t.Status == "healthy" || t.Status == "degraded" }

// CreateTunnel creates a remotely managed tunnel (its configuration lives
// in Cloudflare and is set with PutIngress).
func (c *Client) CreateTunnel(ctx context.Context, name string) (Tunnel, error) {
	var t Tunnel
	acc, err := c.account()
	if err != nil {
		return t, err
	}
	_, err = c.do(ctx, http.MethodPost, acc+"/cfd_tunnel", map[string]any{"name": name, "config_src": "cloudflare"}, &t)
	if err == nil && checkID(t.ID) != nil {
		err = errors.New("Cloudflare API: the new tunnel has no valid ID")
	}
	return t, err
}

// CheckTunnels reports whether the token may read the account's tunnels.
func (c *Client) CheckTunnels(ctx context.Context) error {
	acc, err := c.account()
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodGet, acc+"/cfd_tunnel?per_page=1&is_deleted=false", nil, nil)
	return err
}

// GetTunnel returns a tunnel with its connections.
func (c *Client) GetTunnel(ctx context.Context, id string) (Tunnel, error) {
	var t Tunnel
	acc, err := c.account()
	if err == nil {
		err = checkID(id)
	}
	if err != nil {
		return t, err
	}
	_, err = c.do(ctx, http.MethodGet, acc+"/cfd_tunnel/"+id, nil, &t)
	return t, err
}

// TunnelToken returns the connector token cloudflared runs the tunnel
// with. It is a secret: callers pass it on without storing or logging it.
func (c *Client) TunnelToken(ctx context.Context, id string) (string, error) {
	var tok string
	acc, err := c.account()
	if err == nil {
		err = checkID(id)
	}
	if err != nil {
		return "", err
	}
	if _, err = c.do(ctx, http.MethodGet, acc+"/cfd_tunnel/"+id+"/token", nil, &tok); err != nil {
		return "", err
	}
	if tok == "" {
		return "", errors.New("Cloudflare API: empty tunnel token")
	}
	return tok, nil
}

// Ingress is one rule of a tunnel's configuration.
type Ingress struct {
	Hostname string `json:"hostname"`
	Service  string `json:"service"`
	NoVerify bool   `json:"-"`
}

// PutIngress replaces a tunnel's routes. A catch-all rule answering 404
// ends the list, as cloudflared requires.
func (c *Client) PutIngress(ctx context.Context, id string, rules []Ingress) error {
	acc, err := c.account()
	if err == nil {
		err = checkID(id)
	}
	if err != nil {
		return err
	}
	ingress := make([]map[string]any, 0, len(rules)+1)
	for _, r := range rules {
		rule := map[string]any{"hostname": r.Hostname, "service": r.Service}
		if r.NoVerify {
			rule["originRequest"] = map[string]any{"noTLSVerify": true}
		}
		ingress = append(ingress, rule)
	}
	ingress = append(ingress, map[string]any{"service": "http_status:404"})
	_, err = c.do(ctx, http.MethodPut, acc+"/cfd_tunnel/"+id+"/configurations", map[string]any{"config": map[string]any{"ingress": ingress}}, nil)
	return err
}

// DeleteTunnel removes a tunnel's connections, then the tunnel. A tunnel
// that is already gone is not an error.
func (c *Client) DeleteTunnel(ctx context.Context, id string) error {
	acc, err := c.account()
	if err == nil {
		err = checkID(id)
	}
	if err != nil {
		return err
	}
	if _, err := c.do(ctx, http.MethodDelete, acc+"/cfd_tunnel/"+id+"/connections", nil, nil); err != nil && !NotFound(err) {
		return err
	}
	if _, err := c.do(ctx, http.MethodDelete, acc+"/cfd_tunnel/"+id, nil, nil); err != nil && !NotFound(err) {
		return err
	}
	return nil
}

// Zone is a DNS zone of the account.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Zones lists the account's active zones the token can read.
func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	if _, err := c.account(); err != nil {
		return nil, err
	}
	var out []Zone
	for page := 1; page <= 20; page++ {
		var zs []Zone
		q := url.Values{"account.id": {c.AccountID}, "status": {"active"}, "per_page": {"50"}, "page": {strconv.Itoa(page)}}
		env, err := c.do(ctx, http.MethodGet, "/zones?"+q.Encode(), nil, &zs)
		if err != nil {
			return nil, err
		}
		out = append(out, zs...)
		if env.ResultInfo.TotalPages <= page {
			break
		}
	}
	return out, nil
}

// Record is a DNS record.
type Record struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied"`
	Comment string `json:"comment"`
}

// Owned reports whether Copperforge created the record.
func (r Record) Owned() bool { return r.Comment == RecordComment }

// Blocks reports whether the record stops Copperforge from putting its
// CNAME at the record's name: any record it did not create does, except
// at the zone apex, where Cloudflare's CNAME flattening lets the CNAME sit
// beside records such as MX, TXT or CAA, so only A, AAAA and CNAME
// records block there (issue #151).
func (r Record) Blocks(apex bool) bool {
	if r.Owned() {
		return false
	}
	if !apex {
		return true
	}
	switch r.Type {
	case "A", "AAAA", "CNAME":
		return true
	}
	return false
}

// Records returns the records of a name in a zone.
func (c *Client) Records(ctx context.Context, zoneID, name string) ([]Record, error) {
	if err := checkID(zoneID); err != nil {
		return nil, err
	}
	var out []Record
	q := url.Values{"name": {name}, "per_page": {"100"}}
	_, err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records?"+q.Encode(), nil, &out)
	return out, err
}

// Target is the CNAME target of a tunnel.
func Target(tunnelID string) string { return tunnelID + ".cfargotunnel.com" }

// RecordExistsError means the name has a DNS record Copperforge did not
// create; Type is its type.
type RecordExistsError struct{ Name, Type string }

func (e *RecordExistsError) Error() string {
	return fmt.Sprintf("%s already has a DNS record (%s) that Copperforge did not create. Remove it in Cloudflare first, or pick another name.", e.Name, e.Type)
}

// EnsureCNAME points name at a tunnel with a proxied CNAME record. It
// reuses a record Copperforge created and refuses (RecordExistsError) when
// the name has any other record that Blocks it; name may be the zone apex
// (zoneName itself). It returns the record's ID.
func (c *Client) EnsureCNAME(ctx context.Context, zoneID, zoneName, name, tunnelID string) (string, error) {
	if err := checkID(tunnelID); err != nil {
		return "", err
	}
	recs, err := c.Records(ctx, zoneID, name)
	if err != nil {
		return "", err
	}
	var mine *Record
	apex := strings.EqualFold(name, zoneName)
	for i := range recs {
		if recs[i].Blocks(apex) {
			return "", &RecordExistsError{Name: name, Type: recs[i].Type}
		}
		if recs[i].Owned() {
			mine = &recs[i]
		}
	}
	body := map[string]any{"type": "CNAME", "name": name, "content": Target(tunnelID), "proxied": true, "ttl": 1, "comment": RecordComment}
	var rec Record
	if mine != nil {
		if mine.Type == "CNAME" && mine.Content == Target(tunnelID) && mine.Proxied {
			return mine.ID, nil
		}
		_, err = c.do(ctx, http.MethodPut, "/zones/"+zoneID+"/dns_records/"+mine.ID, body, &rec)
	} else {
		_, err = c.do(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", body, &rec)
	}
	if err != nil {
		return "", err
	}
	return rec.ID, nil
}

// DeleteRecord deletes a record Copperforge created. A record that is gone
// is not an error; one that is not Copperforge's is left alone.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, recordID string) error {
	if recordID == "" {
		return nil
	}
	if err := checkID(zoneID); err != nil {
		return err
	}
	if err := checkID(recordID); err != nil {
		return err
	}
	var rec Record
	if _, err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records/"+recordID, nil, &rec); err != nil {
		if NotFound(err) {
			return nil
		}
		return err
	}
	if !rec.Owned() {
		return nil
	}
	if _, err := c.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+recordID, nil, nil); err != nil && !NotFound(err) {
		return err
	}
	return nil
}
