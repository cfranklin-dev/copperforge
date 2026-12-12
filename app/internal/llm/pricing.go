package llm

// Price is a model's Anthropic list price in US dollars per million tokens
// (issue #67). CacheWrite is the 5-minute cache write price, the TTL that
// automatic caching uses.
type Price struct {
	Input, Output, CacheRead, CacheWrite float64
}

// prices are first-party API list prices (Anthropic pricing, November 2026).
// Cache writes cost 1.25x input; cache reads 0.1x input unless the model has
// a lower published cache-read price. Batches cost half (BatchDiscount).
var prices = map[string]Price{
	"claude-fable-5-2":  {Input: 8, Output: 40, CacheRead: 0.20, CacheWrite: 10},
	"claude-opus-5-5":   {Input: 4, Output: 20, CacheRead: 0.20, CacheWrite: 5},
	"claude-sonnet-5-5": {Input: 2, Output: 10, CacheRead: 0.10, CacheWrite: 2.5},
	"claude-haiku-5-5":  {Input: 0.10, Output: 0.50, CacheRead: 0.01, CacheWrite: 0.125},
	"claude-opus-5":     {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
	"claude-sonnet-5":   {Input: 2, Output: 10, CacheRead: 0.20, CacheWrite: 2.5},
	"claude-opus-4-8":   {Input: 5, Output: 25, CacheRead: 0.50, CacheWrite: 6.25},
}

// BatchDiscount is the price factor of the Message Batches API.
const BatchDiscount = 0.5

// PriceFor returns the list price of a model, or false when it is unknown
// (a hand-typed or newer model ID); unknown usage is reported as unpriced,
// never as free.
func PriceFor(model string) (Price, bool) {
	p, ok := prices[model]
	return p, ok
}

// Usage is a token count to price.
type Usage struct {
	Model                                string
	Input, CacheRead, CacheWrite, Output int64
	Batch                                bool
}

// Cost estimates what u cost at list price, in US dollars. It reports false
// for models without a known price.
func Cost(u Usage) (float64, bool) {
	p, ok := PriceFor(u.Model)
	if !ok {
		return 0, false
	}
	c := (float64(u.Input)*p.Input + float64(u.CacheRead)*p.CacheRead +
		float64(u.CacheWrite)*p.CacheWrite + float64(u.Output)*p.Output) / 1e6
	if u.Batch {
		c *= BatchDiscount
	}
	return c, true
}

// TotalCost prices several usages. Usage of models without a known price is
// left out of the cost and its token count returned as unpriced.
func TotalCost(us []Usage) (cost float64, unpriced int64) {
	for _, u := range us {
		if c, ok := Cost(u); ok {
			cost += c
		} else {
			unpriced += u.Input + u.CacheRead + u.CacheWrite + u.Output
		}
	}
	return cost, unpriced
}
