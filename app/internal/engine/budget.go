package engine

import (
	"context"
	"fmt"

	"copperforge/internal/llm"
	"copperforge/internal/prompt"
	"copperforge/internal/store"
)

// BudgetError stops a step because a spend cap was reached (issue #92).
type BudgetError struct{ Msg string }

func (e *BudgetError) Error() string { return e.Msg }

// budget is what a step may still spend: the run's cap (a sub-workflow run
// counts against its parent's) and the project's cap for the current period,
// with what each has already spent at list price. Usage of models without a
// known price is not counted.
type budget struct {
	runCap, runSpent   float64
	projCap, projSpent float64
	period, project    string
}

func (b budget) active() bool { return b.runCap > 0 || b.projCap > 0 }

func periodWord(p string) string {
	if p == store.CostCapDay {
		return "daily"
	}
	return "monthly"
}

// exceeded returns why spending step more would break a cap, or "". Before a
// step starts (starting), its estimate may not push the total past a cap;
// while it runs, reaching a cap is enough.
func (b budget) exceeded(step float64, starting bool) string {
	over := func(spent, limit float64) bool {
		if starting {
			return spent >= limit || spent+step > limit
		}
		return spent+step >= limit
	}
	suffix := ""
	if starting && step > 0 {
		suffix = fmt.Sprintf(", and this step's input alone is estimated at $%.2f", step)
	}
	spent := func(v float64) float64 {
		if starting {
			return v
		}
		return v + step
	}
	switch {
	case b.runCap > 0 && over(b.runSpent, b.runCap):
		return fmt.Sprintf("budget exceeded: this run has cost $%.2f of its $%.2f cap%s", spent(b.runSpent), b.runCap, suffix)
	case b.projCap > 0 && over(b.projSpent, b.projCap):
		return fmt.Sprintf("budget exceeded: project %s has spent $%.2f of its $%.2f %s cap%s", b.project, spent(b.projSpent),
			b.projCap, periodWord(b.period), suffix)
	}
	return ""
}

func usageCost(us []store.ModelUsage) float64 {
	list := make([]llm.Usage, len(us))
	for i, u := range us {
		list[i] = llm.Usage{Model: u.Model, Input: u.Input, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output, Batch: u.Batch}
	}
	c, _ := llm.TotalCost(list)
	return c
}

// loadBudget reads the caps that apply to run and what they have spent.
func (e *Engine) loadBudget(ctx context.Context, run store.Run) (budget, error) {
	var b budget
	root := run
	if run.ParentRunID != 0 {
		var err error
		if root, err = e.store.GetRun(ctx, run.ParentRunID); err != nil {
			return b, err
		}
	}
	if b.runCap = root.CostCapUSD; b.runCap > 0 {
		us, err := e.store.RunUsage(ctx, root.ID)
		if err != nil {
			return b, err
		}
		b.runSpent = usageCost(us)
	}
	p, err := e.store.GetProject(ctx, run.ProjectID)
	if err != nil {
		return b, err
	}
	b.project, b.period = p.Name, p.CostCapPeriod
	if b.projCap = p.CostCapUSD; b.projCap > 0 {
		us, err := e.store.ProjectUsageSince(ctx, p.ID, store.CostCapStart(p.CostCapPeriod, e.opts.Now()))
		if err != nil {
			return b, err
		}
		b.projSpent = usageCost(us)
	}
	return b, nil
}

// estimateStep is the least a step will cost: its first request's input,
// counted by the token-counting API, at the uncached input price. It is 0
// when the count fails or the model has no known price.
func (e *Engine) estimateStep(ctx context.Context, st store.RunStep, model llm.Model, rendered string, project prompt.Project, dn, tp ToolSession, fallbacks bool, ticketImages int) float64 {
	req := StepRequest(st, model, rendered, project, nil, dn, tp, fallbacks, ticketImages)
	n, err := e.llm.CountTokens(ctx, req)
	if err != nil {
		e.log.Warn("budget: count tokens", "step", st.Name, "err", llm.Describe(err))
		return 0
	}
	c, _ := llm.Cost(llm.Usage{Model: st.Model, Input: n, Batch: req.Batch})
	return c
}

// resultCost prices a step's usage so far.
func resultCost(st store.RunStep, res llm.Result) float64 {
	model := res.ServedModel
	if model == "" {
		model = st.Model
	}
	c, _ := llm.Cost(llm.Usage{Model: model, Input: res.InputTokens, CacheRead: res.CacheReadTokens,
		CacheWrite: res.CacheWriteTokens, Output: res.OutputTokens})
	return c
}
