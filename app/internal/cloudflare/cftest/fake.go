// Package cftest is an in-memory fake of the parts of the Cloudflare API
// package cloudflare uses, for tests.
package cftest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// Token is the API token the fake accepts.
const Token = "cf-test-token-0123456789"

// Account is the account ID the fake serves.
const Account = "0123456789abcdef0123456789abcdef"

// Fake is a fake Cloudflare API.
type Fake struct {
	URL string

	mu      sync.Mutex
	seq     int
	Zones   map[string]string // zone ID -> name
	Tunnels map[string]*Tunnel
	Records map[string]*Record // record ID -> record
	Calls   []string           // "METHOD path"
	// Fail makes requests whose "METHOD path" contains the key fail with
	// the value as the error message.
	Fail map[string]string
}

// Tunnel is a fake tunnel.
type Tunnel struct {
	ID, Name, Status string
	Ingress          []map[string]any
	Deleted          bool
	Connections      []map[string]any
}

// Record is a fake DNS record.
type Record struct {
	ID, Zone, Type, Name, Content, Comment string
	Proxied                                bool
}

// New starts a fake with the zones example.com and example.net.
func New(t *testing.T) *Fake {
	f := &Fake{Zones: map[string]string{"zone1": "example.com", "zone2": "example.net"}, Tunnels: map[string]*Tunnel{},
		Records: map[string]*Record{}, Fail: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// AddRecord adds a record (not made by Copperforge unless comment says so).
func (f *Fake) AddRecord(zone, typ, name, content, comment string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	id := fmt.Sprintf("rec%d", f.seq)
	f.Records[id] = &Record{ID: id, Zone: zone, Type: typ, Name: name, Content: content, Comment: comment}
	return id
}

// Tunnel returns a copy of a tunnel by name.
func (f *Fake) Tunnel(name string) (Tunnel, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.Tunnels {
		if t.Name == name && !t.Deleted {
			return *t, true
		}
	}
	return Tunnel{}, false
}

// SetStatus sets a tunnel's status and gives it connections when healthy.
func (f *Fake) SetStatus(id, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.Tunnels[id]; t != nil {
		t.Status = status
		t.Connections = nil
		if status == "healthy" {
			t.Connections = []map[string]any{{"colo_name": "fra06", "origin_ip": "203.0.113.10", "opened_at": "2026-12-03T10:00:00Z", "client_version": "2026.11.2"}}
		}
	}
}

// RecordByName returns a copy of the record of a name.
func (f *Fake) RecordByName(name string) (Record, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.Records {
		if r.Name == name {
			return *r, true
		}
	}
	return Record{}, false
}

// Ingress returns a tunnel's ingress rules.
func (f *Fake) Ingress(id string) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t := f.Tunnels[id]; t != nil {
		return append([]map[string]any(nil), t.Ingress...)
	}
	return nil
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + r.URL.Path
	f.Calls = append(f.Calls, call)
	reply := func(code int, result any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		env := map[string]any{"success": code/100 == 2, "errors": []any{}, "result": result,
			"result_info": map[string]any{"page": 1, "total_pages": 1}}
		_ = json.NewEncoder(w).Encode(env)
	}
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 1000, "message": msg}}})
	}
	if r.Header.Get("Authorization") != "Bearer "+Token {
		fail(http.StatusForbidden, "Invalid API Token")
		return
	}
	for k, msg := range f.Fail {
		if strings.Contains(call, k) {
			fail(http.StatusBadRequest, msg)
			return
		}
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && len(parts) == 1 && parts[0] == "zones":
		if r.URL.Query().Get("account.id") != Account {
			reply(http.StatusOK, []any{})
			return
		}
		out := []any{}
		for _, id := range []string{"zone1", "zone2"} {
			out = append(out, map[string]any{"id": id, "name": f.Zones[id]})
		}
		reply(http.StatusOK, out)
	case len(parts) >= 3 && parts[0] == "accounts" && parts[2] == "cfd_tunnel":
		if parts[1] != Account {
			fail(http.StatusForbidden, "not your account")
			return
		}
		f.tunnels(r, parts[3:], body, reply, fail)
	case len(parts) >= 3 && parts[0] == "zones" && parts[2] == "dns_records":
		f.records(r, parts[1], parts[3:], body, reply, fail)
	default:
		fail(http.StatusNotFound, "no route "+call)
	}
}

func (f *Fake) tunnels(r *http.Request, rest []string, body map[string]any, reply func(int, any), fail func(int, string)) {
	view := func(t *Tunnel) map[string]any {
		conns := t.Connections
		if conns == nil {
			conns = []map[string]any{}
		}
		return map[string]any{"id": t.ID, "name": t.Name, "status": t.Status, "connections": conns}
	}
	if len(rest) == 0 && r.Method == http.MethodPost {
		name, _ := body["name"].(string)
		for _, t := range f.Tunnels {
			if t.Name == name && !t.Deleted {
				fail(http.StatusConflict, "tunnel with name already exists")
				return
			}
		}
		f.seq++
		id := fmt.Sprintf("6f2c1a9e-0000-4000-8000-%012d", f.seq)
		t := &Tunnel{ID: id, Name: name, Status: "inactive"}
		f.Tunnels[id] = t
		reply(http.StatusOK, view(t))
		return
	}
	if len(rest) == 0 && r.Method == http.MethodGet {
		out := []any{}
		for _, t := range f.Tunnels {
			if !t.Deleted {
				out = append(out, view(t))
			}
		}
		reply(http.StatusOK, out)
		return
	}
	if len(rest) == 0 {
		fail(http.StatusNotFound, "no route")
		return
	}
	t := f.Tunnels[rest[0]]
	if t == nil || t.Deleted {
		fail(http.StatusNotFound, "tunnel not found")
		return
	}
	switch {
	case len(rest) == 1 && r.Method == http.MethodGet:
		reply(http.StatusOK, view(t))
	case len(rest) == 1 && r.Method == http.MethodDelete:
		t.Deleted = true
		reply(http.StatusOK, view(t))
	case len(rest) == 2 && rest[1] == "token" && r.Method == http.MethodGet:
		reply(http.StatusOK, "eyJhIjoiMDEyMzQ1Njc4OWFiY2RlZiIsInQiOiI2ZjJjIiwicyI6InNlY3JldCJ9")
	case len(rest) == 2 && rest[1] == "connections" && r.Method == http.MethodDelete:
		t.Connections = nil
		reply(http.StatusOK, nil)
	case len(rest) == 2 && rest[1] == "configurations" && r.Method == http.MethodPut:
		cfg, _ := body["config"].(map[string]any)
		ing, _ := cfg["ingress"].([]any)
		t.Ingress = nil
		for _, i := range ing {
			m, _ := i.(map[string]any)
			t.Ingress = append(t.Ingress, m)
		}
		reply(http.StatusOK, map[string]any{"tunnel_id": t.ID})
	default:
		fail(http.StatusNotFound, "no route")
	}
}

func (f *Fake) records(r *http.Request, zone string, rest []string, body map[string]any, reply func(int, any), fail func(int, string)) {
	if _, ok := f.Zones[zone]; !ok {
		fail(http.StatusNotFound, "zone not found")
		return
	}
	view := func(x *Record) map[string]any {
		return map[string]any{"id": x.ID, "type": x.Type, "name": x.Name, "content": x.Content, "proxied": x.Proxied, "comment": x.Comment}
	}
	set := func(x *Record) {
		x.Type, _ = body["type"].(string)
		x.Name, _ = body["name"].(string)
		x.Content, _ = body["content"].(string)
		x.Comment, _ = body["comment"].(string)
		x.Proxied, _ = body["proxied"].(bool)
	}
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		out := []any{}
		for _, x := range f.Records {
			if x.Zone == zone && x.Name == r.URL.Query().Get("name") {
				out = append(out, view(x))
			}
		}
		reply(http.StatusOK, out)
	case len(rest) == 0 && r.Method == http.MethodPost:
		f.seq++
		x := &Record{ID: fmt.Sprintf("rec%d", f.seq), Zone: zone}
		set(x)
		f.Records[x.ID] = x
		reply(http.StatusOK, view(x))
	case len(rest) == 1:
		x := f.Records[rest[0]]
		if x == nil || x.Zone != zone {
			fail(http.StatusNotFound, "record not found")
			return
		}
		switch r.Method {
		case http.MethodGet:
			reply(http.StatusOK, view(x))
		case http.MethodPut:
			set(x)
			reply(http.StatusOK, view(x))
		case http.MethodDelete:
			delete(f.Records, x.ID)
			reply(http.StatusOK, map[string]any{"id": x.ID})
		default:
			fail(http.StatusNotFound, "no route")
		}
	default:
		fail(http.StatusNotFound, "no route")
	}
}
