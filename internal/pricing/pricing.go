// Package pricing says what Claude Code's tokens would cost at Anthropic's API list prices
// (https://platform.claude.com/docs/en/about-claude/pricing, read 12 Nov 2026). Subscriptions
// don't bill per token; this is for comparison.
package pricing

import (
	"regexp"
	"strings"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
)

// model is a model's prices in USD per million tokens. Cache writes cost 1.25x input (5-minute
// lifetime) or 2x input (1 hour); cache reads cost cacheRead x input.
type model struct {
	in, out, cacheRead float64
	fastIn, fastOut    float64 // fast mode; 0 if the model has none
}

var models = map[string]model{
	"claude-fable-5-2":  {8, 40, 0.025, 16, 80},
	"claude-mythos-5-2": {8, 40, 0.025, 16, 80},
	"claude-fable-5-1":  {10, 50, 0.025, 0, 0},
	"claude-mythos-5-1": {10, 50, 0.025, 0, 0},
	"claude-fable-5":    {10, 50, 0.1, 0, 0},
	"claude-mythos-5":   {10, 50, 0.1, 0, 0},
	"claude-opus-5-5":   {4, 20, 0.05, 8, 40},
	"claude-opus-5":     {5, 25, 0.1, 10, 50},
	"claude-opus-4-8":   {5, 25, 0.1, 10, 50},
	"claude-opus-4-7":   {5, 25, 0.1, 0, 0},
	"claude-opus-4-6":   {5, 25, 0.1, 0, 0},
	"claude-opus-4-5":   {5, 25, 0.1, 0, 0},
	"claude-opus-4-1":   {15, 75, 0.1, 0, 0},
	"claude-opus-4":     {15, 75, 0.1, 0, 0},
	"claude-sonnet-5-5": {2, 10, 0.05, 0, 0},
	"claude-sonnet-5":   {2, 10, 0.1, 0, 0},
	"claude-sonnet-4-6": {3, 15, 0.1, 0, 0},
	"claude-sonnet-4-5": {3, 15, 0.1, 0, 0},
	"claude-sonnet-4":   {3, 15, 0.1, 0, 0},
	"claude-haiku-5-5":  {0.10, 0.50, 0.1, 0, 0},
	"claude-haiku-4-5":  {1, 5, 0.1, 0, 0},
}

// Haiku 5.5 with a prompt over 100K tokens.
var haikuLong = model{0.50, 2.50, 0.1, 0, 0}

var dated = regexp.MustCompile(`-\d{8}$`)

// Rates is what each kind of token (claude.Usage order) costs for a model id as the transcripts
// name it (claude.UsageLine.Model), in USD per million tokens. ok is false for unknown models.
func Rates(id string) (r [5]float64, ok bool) {
	base, mods, _ := strings.Cut(id, "@")
	base = dated.ReplaceAllString(base, "")
	m, ok := models[base]
	if !ok {
		return r, false
	}
	if strings.Contains(mods, "long") && base == "claude-haiku-5-5" {
		m = haikuLong
	}
	in, out := m.in, m.out
	if strings.Contains(mods, "fast") && m.fastIn > 0 {
		in, out = m.fastIn, m.fastOut
	}
	r[claude.UIn], r[claude.UOut] = in, out
	r[claude.UCW5], r[claude.UCW1], r[claude.UCR] = in*1.25, in*2, in*m.cacheRead
	return r, true
}

// Cost is what u costs at a model's rates, in USD. ok is false for unknown models.
func Cost(id string, u claude.Usage) (usd float64, ok bool) {
	r, ok := Rates(id)
	if !ok {
		return 0, false
	}
	for i, n := range u {
		usd += float64(n) * r[i] / 1e6
	}
	return usd, true
}
