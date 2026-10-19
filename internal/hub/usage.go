package hub

// Turns the answer of GET /api/oauth/usage (what Claude Code's /usage shows) into meters.

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

var meterKeys = []struct{ key, label string }{
	{"five_hour", "Session (5 hours)"},
	{"seven_day", "Weekly, all models"},
	{"seven_day_opus", "Weekly, Opus"},
	{"seven_day_sonnet", "Weekly, Sonnet"},
}

// Meter is one usage limit. Cat is what auto-switch can watch: "session" (5-hour), "weekly" (all
// models) or "scoped" (per-model weekly limits).
type Meter struct {
	ID       string  `json:"id"`
	Label    string  `json:"label"`
	Pct      float64 `json:"pct"`
	ResetsAt any     `json:"resetsAt"`
	Cat      string  `json:"cat"`
	Active   bool    `json:"active"`
}

func meters(raw json.RawMessage) []Meter {
	out := []Meter{}
	u, ok := jsonx.Decode(raw).(map[string]any)
	if !ok {
		return out
	}
	for _, mk := range meterKeys {
		v, _ := u[mk.key].(map[string]any)
		pct, isNum := jsonx.Num(v["utilization"])
		if v == nil || !isNum {
			continue
		}
		cat := "scoped"
		if mk.key == "five_hour" {
			cat = "session"
		} else if mk.key == "seven_day" {
			cat = "weekly"
		}
		out = append(out, Meter{ID: mk.key, Label: mk.label, Pct: pct, ResetsAt: v["resets_at"], Cat: cat, Active: true})
	}
	// Newer answers also list limits[]; add the ones not already covered above.
	limits, _ := u["limits"].([]any)
	for _, item := range limits {
		l, _ := item.(map[string]any)
		pct, isNum := jsonx.Num(l["percent"])
		if !isNum {
			continue
		}
		model := jsonx.Str(jsonx.Path(l, "scope", "model", "display_name"))
		surface := jsonx.Str(jsonx.Path(l, "scope", "surface", "display_name"))
		if surface == "" {
			surface = jsonx.Str(jsonx.Path(l, "scope", "surface"))
		}
		group := jsonx.Str(l["group"])
		if group == "session" && model == "" && jsonx.Truthy(u["five_hour"]) {
			continue
		}
		if group == "weekly" && model == "" && surface == "" && jsonx.Truthy(u["seven_day"]) {
			continue
		}
		var g string
		switch {
		case group == "weekly":
			g = "Weekly"
		case group == "session":
			g = "Session"
		case jsonx.Truthy(l["group"]):
			g = jsVal(l["group"])
		case jsonx.Truthy(l["kind"]):
			g = jsVal(l["kind"])
		default:
			g = "Limit"
		}
		var parts []string
		for _, p := range []string{g, model, surface} {
			if p != "" {
				parts = append(parts, p)
			}
		}
		label := strings.Join(parts, ", ")
		dup := false
		for _, m := range out {
			if m.Label == label {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		cat := "scoped"
		if group == "session" && model == "" {
			cat = "session"
		} else if group == "weekly" && model == "" && surface == "" {
			cat = "weekly"
		}
		active := true
		if b, ok := l["is_active"].(bool); ok && !b {
			active = false
		}
		out = append(out, Meter{
			ID:       "limit:" + jsVal(l["kind"]) + ":" + model + ":" + surface,
			Label:    label,
			Pct:      pct,
			ResetsAt: l["resets_at"],
			Cat:      cat,
			Active:   active,
		})
	}
	return out
}

// loadPct is the number auto-switch compares with the threshold: the fullest watched, active meter.
func loadPct(ms []Meter, w Watch) *float64 {
	var best *float64
	for _, m := range ms {
		if w.has(m.Cat) && m.Active && (best == nil || m.Pct > *best) {
			p := m.Pct
			best = &p
		}
	}
	return best
}

// extraUsageOn: extra usage bills past the plan limit instead of stopping there.
func extraUsageOn(raw json.RawMessage) bool {
	u := jsonx.Decode(raw)
	return jsonx.Truthy(jsonx.Path(u, "extra_usage", "is_enabled")) || jsonx.Truthy(jsonx.Path(u, "spend", "enabled"))
}

// sessionIdle is true when the account's 5-hour window isn't running: no window in the usage
// answer, no reset time, or the reset time has passed (the old window ended and nothing started a
// new one).
func sessionIdle(raw json.RawMessage, now int64) bool {
	w, _ := jsonx.Path(jsonx.Decode(raw), "five_hour").(map[string]any)
	if w == nil {
		return true
	}
	s := jsonx.Str(w["resets_at"])
	if s == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	return err != nil || t.UnixMilli() <= now
}
