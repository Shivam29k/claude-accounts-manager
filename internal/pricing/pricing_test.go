package pricing

import (
	"math"
	"testing"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
)

func TestRates(t *testing.T) {
	// The model pricing table, column by column: input, 5m writes, 1h writes, cache reads, output.
	for id, want := range map[string][5]float64{
		"claude-opus-5-6":           {4, 5, 8, 0.20, 20},
		"claude-opus-5-6@fast":      {4, 5, 8, 0.20, 20}, // no fast mode: standard rates
		"claude-sonnet-5-6":         {2, 2.5, 4, 0.10, 10},
		"claude-opus-5-7":           {4, 5, 8, 0.20, 20}, // newer than the table: newest Opus prices
		"claude-sonnet-6":           {2, 2.5, 4, 0.10, 10},
		"claude-opus-5-5":           {4, 5, 8, 0.20, 20},
		"claude-opus-5-5@fast":      {8, 10, 16, 0.40, 40},
		"claude-fable-5-1":          {10, 12.5, 20, 0.25, 50},
		"claude-fable-5-2":          {8, 10, 16, 0.20, 40},
		"claude-fable-5":            {10, 12.5, 20, 1, 50},
		"claude-opus-5":             {5, 6.25, 10, 0.50, 25},
		"claude-opus-4-1":           {15, 18.75, 30, 1.50, 75},
		"claude-sonnet-5-5":         {2, 2.5, 4, 0.10, 10},
		"claude-sonnet-5":           {2, 2.5, 4, 0.20, 10},
		"claude-haiku-5-5":          {0.10, 0.125, 0.20, 0.01, 0.50},
		"claude-haiku-5-5@long":     {0.50, 0.625, 1, 0.05, 2.50},
		"claude-haiku-4-5-20251001": {1, 1.25, 2, 0.10, 5},
	} {
		r, ok := Rates(id)
		got := [5]float64{r[claude.UIn], r[claude.UCW5], r[claude.UCW1], r[claude.UCR], r[claude.UOut]}
		for i := range got {
			if !ok || math.Abs(got[i]-want[i]) > 1e-9 {
				t.Errorf("%s: got %v, want %v", id, got, want)
				break
			}
		}
	}
	for _, id := range []string{"<synthetic>", "claude-opus-3", "claude-sonnet-4-1", "claude-newfamily-1"} {
		if _, ok := Rates(id); ok {
			t.Error(id, "has a price")
		}
	}
	// 1M of each kind on Opus 5.5: 4 + 20 + 5 + 8 + 0.2.
	usd, _ := Cost("claude-opus-5-5", claude.Usage{1e6, 1e6, 1e6, 1e6, 1e6})
	if math.Abs(usd-37.2) > 1e-9 {
		t.Error("cost", usd)
	}
}
