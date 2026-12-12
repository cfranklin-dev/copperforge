package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"copperforge/internal/store"
)

// ---- Project spend cap (issue #92) --------------------------------------

type projectSpend struct {
	ProjectID int64
	Cap       float64
	Period    string
	Spent     float64 // this period, at list price
	Form      formData
	Message   string
}

func (s *Server) projectSpend(ctx context.Context, p store.Project) (projectSpend, error) {
	v := projectSpend{ProjectID: p.ID, Cap: p.CostCapUSD, Period: p.CostCapPeriod,
		Form: formData{Values: url.Values{"cost_cap": {usdValue(p.CostCapUSD)}, "period": {p.CostCapPeriod}}, Errors: formErrors{}}}
	var err error
	v.Spent, _, err = s.usageCost(s.store.ProjectUsageSince(ctx, p.ID, store.CostCapStart(p.CostCapPeriod, time.Now())))
	return v, err
}

// handleProjectCostCap saves a project's spend cap.
func (s *Server) handleProjectCostCap(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r)
	if !ok {
		return
	}
	f := newForm(r)
	usd := f.usd("cost_cap", "The cap")
	period := store.CostCapMonth
	if f.Get("period") == store.CostCapDay {
		period = store.CostCapDay
	}
	if f.Errors.any() {
		v, err := s.projectSpend(r.Context(), p)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		v.Form = f
		s.fragment(w, r, http.StatusUnprocessableEntity, "project", "project-spend", v)
		return
	}
	if err := s.store.SetProjectCostCap(r.Context(), p.ID, usd, period); err != nil {
		s.storeError(w, r, err)
		return
	}
	msg := "Spend cap removed for " + p.Name
	if usd > 0 {
		msg = fmt.Sprintf("Spend cap for %s set to %s per %s", p.Name, money(usd), period)
	}
	_ = s.store.AddProjectEvent(r.Context(), p.ID, "info", "project.cost_cap", msg)
	p.CostCapUSD, p.CostCapPeriod = usd, period
	v, err := s.projectSpend(r.Context(), p)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v.Message = "Spend cap saved."
	w.Header().Set("HX-Trigger", "spend-saved") // the Cost tab's totals reload (issue #135)
	s.fragment(w, r, http.StatusOK, "project", "project-spend", v)
}
