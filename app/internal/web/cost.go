package web

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strconv"
	"time"

	"copperforge/internal/llm"
	"copperforge/internal/store"
)

// The Cost tab (issue #104) estimates what a project's model calls cost at
// list price, from the token counts stored on runs and chat replies and the
// llm pricing table (the same figures the spend caps use). Nothing is asked
// of the Anthropic Admin or Cost API.

// costTopN is how many tickets and runs the Cost tab ranks.
const costTopN = 10

// costSum is an estimated cost plus the usage it could not price.
type costSum struct {
	USD            float64
	UnpricedTokens int64
	UnpricedCalls  int64    // step attempts on unpriced models (runs only)
	UnpricedModels []string // sorted, unique
}

func (c *costSum) add(u store.ModelUsage, calls int64) {
	usd, ok := llm.Cost(llm.Usage{Model: u.Model, Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output, Batch: u.Batch})
	if ok {
		c.USD += usd
		return
	}
	c.UnpricedTokens += u.Input + u.CacheRead + u.CacheWrite + u.Output
	c.UnpricedCalls += calls
	if !slices.Contains(c.UnpricedModels, u.Model) {
		c.UnpricedModels = append(c.UnpricedModels, u.Model)
		slices.Sort(c.UnpricedModels)
	}
}

func (c *costSum) merge(o costSum) {
	c.USD += o.USD
	c.UnpricedTokens += o.UnpricedTokens
	c.UnpricedCalls += o.UnpricedCalls
	for _, m := range o.UnpricedModels {
		if !slices.Contains(c.UnpricedModels, m) {
			c.UnpricedModels = append(c.UnpricedModels, m)
		}
	}
	slices.Sort(c.UnpricedModels)
}

// runCost is one top-level run (with its sub-workflow runs) on the Cost tab.
type runCost struct {
	RunID        int64
	WorkflowID   int64
	WorkflowName string
	Trigger      string
	Status       string
	CreatedAt    time.Time
	TicketID     int64
	TicketTitle  string
	Calls        int64
	Cost         costSum
}

// ticketCost is the total of the runs a portal ticket started.
type ticketCost struct {
	TicketID int64
	Title    string
	Runs     int
	Cost     costSum
}

// costTab is the Cost tab's data.
type costTab struct {
	Total costSum // runs + chat + ticket interpreter + commit summaries, all time
	Runs  costSum // all runs, all time
	Chat  costSum // project chat replies (and the former Plan tab's), all time
	// Interpreter is the ticket interpreter's questions (issue #106), all
	// time; like chat, not part of the spend cap.
	Interpreter costSum
	// Summaries is the commit popup's Claude Haiku summaries (issue #107),
	// all time; not part of the spend cap either.
	Summaries costSum
	// Reviews is the deployments' Claude Fable security reviews (issue
	// #111), likewise outside the spend cap.
	Reviews costSum
	Period  costSum // runs since the start of the cap period (or this month)
	Cap     float64
	// PeriodLabel is "today" or "this month" (UTC), the spend cap's period
	// when one is set.
	PeriodLabel string
	RunCount    int
	TicketCount int
	TopTickets  []ticketCost
	TopRuns     []runCost
}

func (s *Server) loadCostTab(ctx context.Context, p store.Project) (costTab, error) {
	v := costTab{Cap: p.CostCapUSD, PeriodLabel: "this month"}
	if p.CostCapPeriod == store.CostCapDay {
		v.PeriodLabel = "today"
	}
	rows, err := s.store.ProjectRunUsage(ctx, p.ID)
	if err != nil {
		return v, err
	}
	var runs []runCost
	idx := map[int64]int{}
	for _, u := range rows {
		i, ok := idx[u.RunID]
		if !ok {
			i = len(runs)
			idx[u.RunID] = i
			runs = append(runs, runCost{RunID: u.RunID, WorkflowID: u.WorkflowID, WorkflowName: u.WorkflowName, Trigger: u.Trigger,
				Status: u.Status, CreatedAt: u.CreatedAt, TicketID: u.TicketID, TicketTitle: u.TicketTitle})
		}
		runs[i].Calls += u.Calls
		runs[i].Cost.add(u.ModelUsage, u.Calls)
		v.Runs.add(u.ModelUsage, u.Calls)
	}
	v.RunCount = len(runs)

	var tickets []ticketCost
	tidx := map[int64]int{}
	for _, r := range runs {
		if r.TicketID == 0 {
			continue
		}
		i, ok := tidx[r.TicketID]
		if !ok {
			i = len(tickets)
			tidx[r.TicketID] = i
			tickets = append(tickets, ticketCost{TicketID: r.TicketID, Title: r.TicketTitle})
		}
		tickets[i].Runs++
		tickets[i].Cost.merge(r.Cost)
	}
	v.TicketCount = len(tickets)

	// Most expensive first; unpriced usage breaks ties, then the newest.
	slices.SortStableFunc(runs, func(a, b runCost) int {
		return cmp.Or(cmp.Compare(b.Cost.USD, a.Cost.USD), cmp.Compare(b.Cost.UnpricedTokens, a.Cost.UnpricedTokens), cmp.Compare(b.RunID, a.RunID))
	})
	slices.SortStableFunc(tickets, func(a, b ticketCost) int {
		return cmp.Or(cmp.Compare(b.Cost.USD, a.Cost.USD), cmp.Compare(b.Cost.UnpricedTokens, a.Cost.UnpricedTokens), cmp.Compare(b.TicketID, a.TicketID))
	})
	v.TopRuns = runs[:min(len(runs), costTopN)]
	v.TopTickets = tickets[:min(len(tickets), costTopN)]

	chat, err := s.store.ProjectChatUsage(ctx, p.ID)
	if err != nil {
		return v, err
	}
	for _, u := range chat {
		v.Chat.add(u, 0)
	}
	interp, err := s.store.ProjectInterpreterUsage(ctx, p.ID)
	if err != nil {
		return v, err
	}
	for _, u := range interp {
		v.Interpreter.add(u, 0)
	}
	sums, err := s.store.ProjectCommitSummaryUsage(ctx, p.ID)
	if err != nil {
		return v, err
	}
	for _, u := range sums {
		v.Summaries.add(u, 0)
	}
	reviews, err := s.store.ProjectDeploymentUsage(ctx, p.ID)
	if err != nil {
		return v, err
	}
	for _, u := range reviews {
		v.Reviews.add(u, 0)
	}
	period, err := s.store.ProjectUsageSince(ctx, p.ID, store.CostCapStart(p.CostCapPeriod, time.Now()))
	if err != nil {
		return v, err
	}
	for _, u := range period {
		v.Period.add(u, 0)
	}
	v.Total = v.Runs
	v.Total.merge(v.Chat)
	v.Total.merge(v.Interpreter)
	v.Total.merge(v.Summaries)
	v.Total.merge(v.Reviews)
	return v, nil
}

func (s *Server) handleProjectCost(w http.ResponseWriter, r *http.Request) {
	d, ok := s.loadProjectTab(w, r, "cost")
	if !ok {
		return
	}
	var err error
	if d.Cost, err = s.loadCostTab(r.Context(), d.Project); err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Spend, err = s.projectSpend(r.Context(), d.Project); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderProjectTab(w, r, d)
}

// costMoney formats an estimate in US dollars, showing "<$0.01" rather
// than "$0.00" for usage that cost something.
func costMoney(v float64) string {
	if v > 0 && v < 0.005 {
		return "<$0.01"
	}
	return money(v)
}

// costTokens formats a token count compactly (1.2M, 34k).
func costTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return strconv.FormatFloat(float64(n)/1e6, 'f', 1, 64) + "M"
	case n >= 10_000:
		return strconv.FormatInt(n/1000, 10) + "k"
	}
	return formatInt(n)
}
