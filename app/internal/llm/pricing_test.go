package llm

import (
	"math"
	"testing"
)

func TestCost(t *testing.T) {
	c, ok := Cost(Usage{Model: "claude-opus-5-5", Input: 1_000_000, CacheRead: 1_000_000, CacheWrite: 1_000_000, Output: 1_000_000})
	if !ok || math.Abs(c-(4+0.20+5+20)) > 1e-9 {
		t.Fatalf("opus cost %v %v", c, ok)
	}
	b, _ := Cost(Usage{Model: "claude-sonnet-5-5", Output: 1_000_000, Batch: true})
	if math.Abs(b-5) > 1e-9 {
		t.Fatalf("batch cost %v", b)
	}
	if _, ok := Cost(Usage{Model: "claude-made-up", Output: 10}); ok {
		t.Fatal("unknown model priced")
	}
	for _, m := range builtinModels {
		if _, ok := PriceFor(m.ID); !ok {
			t.Errorf("built-in model %s has no price", m.ID)
		}
	}
}
