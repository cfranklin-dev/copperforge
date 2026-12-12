package web

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// The API balance tracker (issue #67). Anthropic has no endpoint that
// returns an organisation's remaining credit to a normal API key, so the
// navbar shows an estimate: the balance an admin entered on the Settings
// page minus the list-price cost of every token Copperforge has recorded
// since (workflow steps and chat replies). Spend outside Copperforge, other
// discounts and calls that do not store usage (repository analysis, token
// estimates, which are free) are not included.

// balanceView is the navbar's balance estimate.
type balanceView struct {
	Set       bool      // a starting balance was entered
	Start     float64   // the balance entered, US dollars
	Since     time.Time // when it was entered
	Spent     float64   // estimated spend since then
	Remaining float64
	Unpriced  []string // models used since then without a known price
	Low       bool     // under 10% of the starting balance
}

// Label is the short navbar text.
func (b balanceView) Label() string {
	if !b.Set {
		return "Balance"
	}
	s := money(b.Remaining)
	if len(b.Unpriced) > 0 {
		s += "*"
	}
	return s
}

// Title is the navbar tooltip.
func (b balanceView) Title() string {
	if !b.Set {
		return "API balance: not set. Enter your Anthropic credit balance on the Settings page to track an estimate."
	}
	t := fmt.Sprintf("Estimated API balance: %s of %s left (%s spent at list prices since %s). An estimate from Copperforge's own usage; check the Anthropic Console for the real figure.",
		money(b.Remaining), money(b.Start), money(b.Spent), b.Since.Format("2 Jan 2006 15:04 MST"))
	if len(b.Unpriced) > 0 {
		t += " * Not included (no known price): " + strings.Join(b.Unpriced, ", ") + "."
	}
	return t
}

func money(v float64) string {
	if v < 0 {
		return "-$" + strconv.FormatFloat(-v, 'f', 2, 64)
	}
	return "$" + strconv.FormatFloat(v, 'f', 2, 64)
}

// balanceTTL is how long a computed estimate is reused across page views.
const balanceTTL = 30 * time.Second

// balanceCache keeps the navbar from querying usage on every page render.
type balanceCache struct {
	mu   sync.Mutex
	view balanceView
	at   time.Time
}

func (c *balanceCache) reset() {
	c.mu.Lock()
	c.at = time.Time{}
	c.mu.Unlock()
}

// navBalance returns the cached balance estimate, recomputing it when stale.
func (s *Server) navBalance(ctx context.Context) *balanceView {
	c := &s.balance
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < balanceTTL {
		v := c.view
		return &v
	}
	v, err := s.computeBalance(ctx)
	if err != nil {
		s.log.Warn("estimate api balance", "err", err)
		return nil
	}
	c.view, c.at = v, time.Now()
	return &v
}

// computeBalance prices the usage recorded since the balance was entered.
func (s *Server) computeBalance(ctx context.Context) (balanceView, error) {
	var b balanceView
	raw, ok, err := s.store.GetSetting(ctx, store.SettingCreditBalance)
	if err != nil || !ok {
		return b, err
	}
	at, _, err := s.store.GetSetting(ctx, store.SettingCreditBalanceAt)
	if err != nil {
		return b, err
	}
	start, perr := strconv.ParseFloat(raw, 64)
	since, terr := time.Parse(time.RFC3339Nano, at)
	if perr != nil || terr != nil {
		return b, nil // treat a damaged setting as unset
	}
	b.Set, b.Start, b.Since = true, start, since
	usage, err := s.store.UsageSince(ctx, since)
	if err != nil {
		return b, err
	}
	seen := map[string]bool{}
	for _, u := range usage {
		c, ok := llm.Cost(llm.Usage{Model: u.Model, Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output, Batch: u.Batch})
		if !ok {
			name := u.Model
			if name == "" {
				name = "unknown model"
			}
			if !seen[name] {
				seen[name] = true
				b.Unpriced = append(b.Unpriced, name)
			}
			continue
		}
		b.Spent += c
	}
	b.Remaining = b.Start - b.Spent
	b.Low = b.Remaining < b.Start*0.1
	return b, nil
}

// handleBalanceSave stores (or clears) the starting credit balance.
func (s *Server) handleBalanceSave(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("credit_balance")), "$"))
	if raw == "" {
		if err := s.store.DeleteSetting(ctx, store.SettingCreditBalance); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.balance.reset()
		_ = s.store.AddEvent(ctx, 0, "info", "settings.balance", "API balance tracking turned off")
		s.setFlash(w, r, "ok", "Balance tracking turned off.")
		s.redirect(w, r, "/settings#balance")
		return
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(raw, ",", ""), 64)
	if err != nil || v < 0 || v > 10_000_000 || math.IsNaN(v) {
		d, derr := s.settingsData(ctx)
		if derr != nil {
			s.serverError(w, r, derr)
			return
		}
		d.BalanceError = "Enter the balance in US dollars, for example 25 or 112.50."
		s.page(w, r, http.StatusUnprocessableEntity, "settings", "settings", "Settings", d)
		return
	}
	v = math.Round(v*100) / 100
	if err := s.store.SetSetting(ctx, store.SettingCreditBalance, strconv.FormatFloat(v, 'f', 2, 64)); err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.store.SetSetting(ctx, store.SettingCreditBalanceAt, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.balance.reset()
	_ = s.store.AddEvent(ctx, 0, "info", "settings.balance", "API balance set to "+money(v))
	s.setFlash(w, r, "ok", "Balance saved. Spend is counted from now on.")
	s.redirect(w, r, "/settings#balance")
}
