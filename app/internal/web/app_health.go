package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"copperforge/internal/store"
)

// The background health check (issue #194): about once a minute every
// deployed app that is meant to run is asked whether it answers. Its health
// check URL decides when it has one (2xx); otherwise any of its addresses
// answering below 500 does. Each address is also asked on its own, so the
// Projects list shows only those that work. Nothing is checked while a
// deployment runs or the app is stopped on purpose.

const (
	healthTick    = time.Minute
	healthTimeout = 10 * time.Second
	// healthFailures checks must fail in a row before an app counts as
	// down, so one slow answer raises no alarm.
	healthFailures = 2
	// healthFresh is how old a check may be and still be shown.
	healthFresh = 5 * time.Minute
	// healthParallel bounds the projects checked at the same time.
	healthParallel = 8
)

// checkHealthSoon asks the health loop for a check now, without waiting.
func (s *Server) checkHealthSoon() {
	select {
	case s.healthNow <- struct{}{}:
	default: // one is already asked for
	}
}

func (s *Server) appHealthLoop(ctx context.Context) {
	t := time.NewTicker(healthTick)
	defer t.Stop()
	for {
		s.checkApps(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.healthNow:
		}
	}
}

// checkApps checks every project's apps once.
func (s *Server) checkApps(ctx context.Context) {
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("app health: list projects", "err", err)
		}
		return
	}
	slots := make(chan struct{}, healthParallel)
	var wg sync.WaitGroup
	for _, p := range projects {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			s.checkProjectApps(ctx, p)
		}()
	}
	wg.Wait()
}

func (s *Server) checkProjectApps(ctx context.Context, p store.Project) {
	cfg, err := s.store.GetDeployConfig(ctx, p.ID)
	if err != nil {
		return
	}
	on := cfg.Target == store.TargetNode && s.deploymentsOn(ctx, cfg)
	for _, env := range []string{store.EnvProd, store.EnvDev} {
		nodeID := cfg.NodeFor(env)
		deployed := false
		if on && nodeID != 0 && !cfg.Stopped(env) {
			if deployed, err = s.store.DeployedTo(ctx, p.ID, env, nodeID); err != nil {
				continue
			}
		}
		prev, err := s.store.GetAppHealth(ctx, p.ID, env)
		known := err == nil
		if !deployed {
			if known {
				_ = s.store.DeleteAppHealth(ctx, p.ID, env)
			}
			continue
		}
		if active, err := s.store.DeploymentActive(ctx, p.ID); err != nil || active {
			return
		}
		h, checkable := s.probeApp(ctx, p.ID, env, cfg.HealthFor(env))
		if !checkable || ctx.Err() != nil {
			continue
		}
		s.saveHealth(ctx, p, prev, h)
	}
}

// probeApp asks an environment's app once. It is not checkable without a
// health check URL or an address.
func (s *Server) probeApp(ctx context.Context, projectID int64, env, healthURL string) (store.AppHealth, bool) {
	h := store.AppHealth{ProjectID: projectID, Env: env, State: store.HealthUp}
	addrs := s.store.EnvAddresses(ctx, projectID, env)
	if healthURL == "" && len(addrs) == 0 {
		return h, false
	}
	var problem error
	for _, a := range addrs {
		if err := s.probe(ctx, a.URL, false); err == nil {
			h.Online = append(h.Online, a.URL)
		} else if problem == nil {
			problem = fmt.Errorf("%s: %w", a.Label, err)
		}
	}
	if healthURL != "" {
		problem = s.probe(ctx, healthURL, true)
	} else if len(h.Online) > 0 {
		problem = nil
	}
	if problem != nil {
		h.State, h.Detail = store.HealthDown, clipText(problem.Error(), 300)
	}
	return h, true
}

// probe GETs a URL. A strict one is a health check and must answer 2xx;
// otherwise any answer below 500 shows that something serves the address
// (a login redirect, a 404 at the root, or a server that is not HTTP).
func (s *Server) probe(ctx context.Context, url string, strict bool) error {
	ctx, cancel := context.WithTimeout(ctx, healthTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Copperforge-health-check")
	client := *s.deployer.HTTP
	if !strict {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	resp, err := client.Do(req)
	if err != nil {
		if !strict && strings.Contains(err.Error(), "malformed HTTP") {
			return nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return errors.New("no answer in time")
		}
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if strict && resp.StatusCode/100 != 2 || resp.StatusCode >= 500 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// saveHealth records a check after the previous one (zero = none) and logs
// when an app goes down or comes back.
func (s *Server) saveHealth(ctx context.Context, p store.Project, prev, h store.AppHealth) {
	now := time.Now().UTC()
	h.CheckedAt, h.ChangedAt = now, now
	if h.State == store.HealthDown {
		if h.Failures = prev.Failures + 1; h.Failures < healthFailures {
			h.State = prev.State // not yet: keep what was known
			if len(h.Online) == 0 {
				h.Online = prev.Online
			}
		}
	}
	if h.State == prev.State && !prev.ChangedAt.IsZero() {
		h.ChangedAt = prev.ChangedAt
	}
	saved, err := s.store.SaveAppHealth(ctx, h)
	if err != nil || !saved {
		if err != nil && ctx.Err() == nil {
			s.log.Warn("app health: save", "project", p.ID, "env", h.Env, "err", err)
		}
		return
	}
	switch {
	case h.State == store.HealthDown && prev.State != store.HealthDown:
		level := "warn"
		if h.Env == store.EnvProd {
			level = "error"
		}
		_ = s.store.AddProjectEvent(ctx, p.ID, level, "app.down", envTitle(h.Env)+" does not answer: "+h.Detail)
	case h.State == store.HealthUp && prev.State == store.HealthDown:
		_ = s.store.AddProjectEvent(ctx, p.ID, "info", "app.up", envTitle(h.Env)+" answers again")
	}
}

// onlineURLs are the addresses of an environment that answered the last
// check, as long as that check still counts.
func onlineURLs(h store.AppHealth, addrs []store.AppURL, now time.Time) (tunnel, local []store.AppURL) {
	if now.Sub(h.CheckedAt) > healthFresh {
		return nil, nil
	}
	for _, a := range addrs {
		switch {
		case !slices.Contains(h.Online, a.URL):
		case a.Tunnel:
			tunnel = append(tunnel, a)
		default:
			local = append(local, a)
		}
	}
	return tunnel, local
}
