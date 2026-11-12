package hub_test

// The real manager, token index and HTTP server against temp directories and a fake Anthropic.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub/fake"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

func TestFirstStartAddAndSwitch(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	s := e.state()
	eq(t, len(s.Accounts), 1)
	a1 := s.Accounts[0]
	eq(t, string(s.ActiveID), a1.ID)
	eq(t, a1.Email, "user1@example.com")

	id2 := e.addAccount(t, 2)
	eq(t, len(e.state().Accounts), 2)
	eq(t, string(e.state().ActiveID), a1.ID, "adding does not switch")

	if _, err := e.m.SwitchTo(id2, "manual", nil); err != nil {
		t.Fatal(err)
	}
	creds := e.creds(t)
	if !strings.HasPrefix(creds["claudeAiOauth"].(map[string]any)["accessToken"].(string), "at-2-") {
		t.Fatal("not switched", creds)
	}
	jsonEq(t, creds["mcpOAuth"], map[string]any{"server": "keep-me"}, "machine-wide keys survive a switch")
	cfg := readJSON(t, e.claudeJSON)
	eq(t, cfg["oauthAccount"].(map[string]any)["accountUuid"], "acct-2")
	jsonEq(t, cfg["projects"], map[string]any{"keep": true})
	eq(t, string(e.state().ActiveID), id2)
	backups, _ := os.ReadDir(filepath.Join(e.dir, "backups"))
	eq(t, len(backups) >= 1, true, "live file backed up before the switch")
	eq(t, lastEvent(e.state()).Data["to"], any(id2))
}

func TestAutoSwitchMostRoom(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	id2 := e.addAccount(t, 2)
	id3 := e.addAccount(t, 3)
	e.api.SetUsage(1, fake.UsageAt(96))
	e.api.SetUsage(2, fake.UsageAt(60))
	e.api.SetUsage(3, fake.UsageAt(20))
	e.m.RefreshUsage("")
	eq(t, string(e.state().ActiveID), id3)
	eq(t, lastEvent(e.state()).Data["auto"], any(true))
	eq(t, string(e.state().ActiveID) != id2, true)
}

func ptr[T any](v T) *T { return &v }

func TestPerAccountLimits(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	a1 := e.state().Accounts[0]
	id2 := e.addAccount(t, 2)
	id3 := e.addAccount(t, 3)
	e.m.UpdateAccount(hub.AccountPatch{ID: a1.ID, Threshold: ptr(70.0)})
	e.m.UpdateAccount(hub.AccountPatch{ID: id2, Threshold: ptr(50.0)})
	e.api.SetUsage(1, fake.UsageAt(75)) // past its own 70% (global is 90%)
	e.api.SetUsage(2, fake.UsageAt(60)) // least used, but past its own 50%
	e.api.SetUsage(3, fake.UsageAt(80)) // 10 points of room under the global 90%
	e.m.RefreshUsage("")
	eq(t, string(e.state().ActiveID), id3)
	eq(t, lastEvent(e.state()).Data["limit"], any(70.0))

	pub := e.m.PublicState()["accounts"]
	var got [][2]any
	for _, a := range jsonx.Decode(jsonx.MustMarshal(pub)).([]any) {
		m := a.(map[string]any)
		got = append(got, [2]any{m["threshold"], m["limit"]})
	}
	jsonEq(t, got, [][2]any{{70, 70}, {50, 50}, {nil, 90}})
	e.m.UpdateAccount(hub.AccountPatch{ID: id2, ResetThreshold: true})
	eq(t, e.acc(id2).Threshold == nil, true)
	e.m.UpdateAccount(hub.AccountPatch{ID: id2, Threshold: ptr(3.0)})
	eq(t, *e.acc(id2).Threshold, 10, "clamped to 10-100")
}

func TestAutoSwitchStuck(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	before := e.state().ActiveID
	e.addAccount(t, 2)
	e.api.SetUsage(1, fake.UsageAt(97))
	e.api.SetUsage(2, fake.UsageAt(99))
	e.m.RefreshUsage("")
	eq(t, e.state().ActiveID, before)
	eq(t, lastEvent(e.state()).Data["kind"], any("stuck"))
	eq(t, lastEvent(e.state()).Msg, "user1@example.com is at 97% and every other account is past its limit")
}

func TestPicksUpClaudeCodeRefresh(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	a1 := e.state().Accounts[0]
	e.api.Own("at-1-9", 1)
	o := fake.OAuth(1, 9)
	e.files.WriteAccount(hub.CredsFromObj(jsonx.ObjOf("claudeAiOauth", o)))
	e.m.Tick()
	eq(t, a1.Creds.OAuth.RefreshToken, "rt-1-9")
	eq(t, string(e.state().ActiveID), a1.ID)
}

func TestSignInStaleAnd429(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	_, err := e.m.FinishLogin("code#not-a-link")
	var ae *hub.AppError
	if !errors.As(err, &ae) || ae.Data["staleLink"] != true {
		t.Fatal("stale link not rejected", err)
	}
	e.m.StartLogin("", "")
	e.api.FailExchangeWith(429)
	_, err = e.m.FinishLogin("code")
	if !errors.As(err, &ae) || ae.Data["blockedUntil"].(int64) <= time.Now().UnixMilli() {
		t.Fatal("429 not turned into a pause", err)
	}
	e.m.StartLogin("", "")
	_, err = e.m.FinishLogin("code")
	if err == nil || !strings.Contains(err.Error(), "rate-limiting") {
		t.Fatal(err)
	}
	eq(t, e.api.Exchanges, 1, "no second request while blocked")
	eq(t, e.m.PublicState()["signinBlockedUntil"].(int64) > time.Now().UnixMilli(), true)
}

type recordWarmup struct {
	mu   sync.Mutex
	sent []string
}

func (r *recordWarmup) Run(token string) hub.WarmupResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, strings.Split(token, "-")[1])
	return hub.WarmupResult{OK: true}
}

func TestWarmup(t *testing.T) {
	w := &recordWarmup{}
	e := newEnv(t, w)
	e.m.Start()
	id2 := e.addAccount(t, 2)
	e.addAccount(t, 3)
	e.api.SetUsage(1, fake.UsageAt(30))                                                    // window running
	e.api.SetUsage(2, json.RawMessage(`{"five_hour":null}`))                               // idle
	e.api.SetUsage(3, json.RawMessage(`{"five_hour":{"utilization":0,"resets_at":null}}`)) // idle
	e.m.RefreshUsage("")

	e.m.Tick() // feature is off by default
	eq(t, len(w.sent), 0)

	e.m.UpdateAccount(hub.AccountPatch{ID: id2, Warmup: ptr(true)}) // one account on -> mode "some"
	eq(t, e.state().Settings.Warmup, "some")
	e.m.Tick()
	jsonEq(t, w.sent, []string{"2"})

	e.m.UpdateSettings(hub.SettingsPatch{Warmup: ptr("all")})
	e.m.Tick()
	jsonEq(t, w.sent, []string{"2", "3"}, "account 2 waits out its 15 minutes, account 1 is running")
	n := 0
	for _, ev := range e.state().Events {
		if ev.Data["kind"] == "warmup" {
			n++
		}
	}
	eq(t, n, 2)
	pub := jsonx.Decode(jsonx.MustMarshal(e.m.PublicState()["accounts"])).([]any)
	for _, a := range pub {
		if a.(map[string]any)["id"] == id2 {
			eq(t, a.(map[string]any)["warmupOn"], any(true))
		}
	}
}

var tokenRe = regexp.MustCompile(`at-\d|rt-\d|verifier`)

func TestPublicStateHasNoTokens(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	e.addAccount(t, 2)
	if text := string(jsonx.MustMarshal(e.m.PublicState())); tokenRe.MatchString(text) {
		t.Fatal("tokens in public state:", text)
	}
}

// sums adds up a series by account, machine and model, and by kind of token.
func sums(s hub.Series) map[string]int64 {
	out := map[string]int64{}
	for _, r := range s.Rows {
		n := r.In + r.Out + r.CacheW5 + r.CacheW1 + r.Old
		out["acc:"+r.Account] += n
		out["machine:"+r.Machine] += n
		out["model:"+r.Model] += n
		out["in"] += r.In
		out["out"] += r.Out
		out["cw"] += r.CacheW5 + r.CacheW1
		out["cr"] += r.CacheR
		out["old"] += r.Old
	}
	for k, v := range out {
		if v == 0 {
			delete(out, k)
		}
	}
	return out
}

func usd(s hub.Series) (total float64) {
	for _, r := range s.Rows {
		if r.USD != nil {
			total += *r.USD
		}
	}
	return math.Round(total*1e6) / 1e6
}

func TestTokenIndex(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects", "p")
	os.MkdirAll(projects, 0o700)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	line := func(id string, ts int64, model string) string {
		return string(jsonx.MustMarshal(map[string]any{"type": "assistant", "timestamp": time.UnixMilli(ts).UTC().Format("2006-01-02T15:04:05.000Z"), "requestId": "req-" + id,
			"message": map[string]any{"id": "msg-" + id, "model": model, "usage": map[string]any{"input_tokens": 1, "output_tokens": 9, "cache_creation_input_tokens": 90, "cache_read_input_tokens": 1000,
				"cache_creation": map[string]any{"ephemeral_5m_input_tokens": 30, "ephemeral_1h_input_tokens": 60}}}}))
	}
	file := filepath.Join(projects, "s.jsonl")
	// Claude writes one line per content block; the second line repeats the same usage.
	os.WriteFile(file, []byte(line("1", t0, "claude-opus-5-5")+"\n"+line("1", t0, "claude-opus-5-5")+"\n"+line("2", t0+3600_000, "claude-sonnet-5-5")+"\n"), 0o600)
	idx := hub.OpenTokenIndex(filepath.Join(dir, "projects"), filepath.Join(dir, "tokens.json"))
	accountAt := func(ts int64) string {
		if ts < t0+1800_000 {
			return "acc-a"
		}
		return "acc-b"
	}
	idx.Scan(accountAt)
	s := idx.Series(0, 1800_000, 0)
	// Opus 5.5: 1 x $4 + 9 x $20 + 30 x $5 + 60 x $8 + 1000 x $0.20 per million = $0.001014.
	// Sonnet 5.5: 1 x $2 + 9 x $10 + 30 x $2.50 + 60 x $4 + 1000 x $0.10 per million = $0.000507.
	jsonEq(t, s.Rows, []any{
		// time, account, machine, model, input, output, cache writes 5m and 1h, cache reads, old, USD
		[]any{t0, "acc-a", hub.LocalMachine, "claude-opus-5-5", 1, 9, 30, 60, 1000, 0, 0.001014},
		[]any{t0 + 3600_000, "acc-b", hub.LocalMachine, "claude-sonnet-5-5", 1, 9, 30, 60, 1000, 0, 0.000507},
	})
	jsonEq(t, s.Prices["claude-sonnet-5-5"], []float64{2, 10, 2.5, 4, 0.1})

	f, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(line("3", t0+3600_000, "claude-opus-5-5") + "\n" + line("2", t0+3600_000, "claude-sonnet-5-5") + "\n")
	f.Close()
	idx.Scan(accountAt)
	s = idx.Series(0, 1800_000, 0)
	jsonEq(t, sums(s), map[string]int64{"acc:acc-a": 100, "acc:acc-b": 200, "machine:" + hub.LocalMachine: 300,
		"model:claude-opus-5-5": 200, "model:claude-sonnet-5-5": 100, "in": 3, "out": 27, "cw": 270, "cr": 3000})

	// Days that start at 05:30 UTC hold all three replies.
	day := idx.Series(0, 86400_000, 5*3600_000+1800_000)
	eq(t, len(day.Rows), 3)
	eq(t, day.Rows[0].T, time.Date(2026, 10, 1, 5, 30, 0, 0, time.UTC).UnixMilli())
	eq(t, usd(day), usd(s))

	// The saved index is read back the same.
	again := hub.OpenTokenIndex(filepath.Join(dir, "projects"), filepath.Join(dir, "tokens.json"))
	jsonEq(t, again.Series(0, 1800_000, 0), s)
}

// Claude Code writes a reply's lines while it streams: earlier lines carry a partial output count.
func TestTokenIndexCountsFinalUsage(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects", "p")
	os.MkdirAll(projects, 0o700)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	line := func(id string, output int) string {
		return string(jsonx.MustMarshal(map[string]any{"type": "assistant", "timestamp": time.UnixMilli(t0).UTC().Format("2006-01-02T15:04:05.000Z"), "requestId": "req-" + id,
			"message": map[string]any{"id": "msg-" + id, "model": "claude-opus-5-5", "usage": map[string]any{"input_tokens": 2, "output_tokens": output, "cache_creation_input_tokens": 98, "cache_read_input_tokens": 1000}}}))
	}
	file := filepath.Join(projects, "s.jsonl")
	tokensFile := filepath.Join(dir, "tokens.json")
	total := func(idx *hub.TokenIndex) map[string]int64 { return sums(idx.Series(0, 1800_000, 0)) }
	accountAt := func(int64) string { return "acc" }

	// The reply is still streaming at the first scan; its last line comes in before the second.
	os.WriteFile(file, []byte(line("1", 8)+"\n"+line("1", 8)+"\n"), 0o600)
	idx := hub.OpenTokenIndex(filepath.Join(dir, "projects"), tokensFile)
	idx.Scan(accountAt)
	jsonEq(t, total(idx), map[string]int64{"acc:acc": 108, "model:claude-opus-5-5": 108, "machine:" + hub.LocalMachine: 108, "in": 2, "out": 8, "cw": 98, "cr": 1000})
	f, _ := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(line("1", 300) + "\n" + line("2", 50) + "\n" + line("2", 100) + "\n")
	f.Close()
	idx.Scan(accountAt)
	want := map[string]int64{"acc:acc": 600, "model:claude-opus-5-5": 600, "machine:" + hub.LocalMachine: 600, "in": 4, "out": 400, "cw": 196, "cr": 2000}
	jsonEq(t, total(idx), want)
	jsonEq(t, total(hub.OpenTokenIndex(filepath.Join(dir, "projects"), tokensFile)), want, "saved and read back")

	// An index from before the split kept totals only. It is read again from the start; where the
	// transcripts are still there the split replaces the totals.
	old := map[string]any{"v": 5, "files": map[string]any{file: map[string]any{"off": 1 << 20}},
		"hours":    map[string]any{"1790848800000": map[string]any{"acc": []int64{600, 2000}}},
		"models":   map[string]any{"1790848800000": map[string]any{"claude-opus-5-5": 600}},
		"machines": map[string]any{"1790848800000": map[string]any{hub.LocalMachine: 600}},
		"counted":  map[string]any{"x": []int64{1, 2}}}
	writeJSON(t, tokensFile, old)
	idx = hub.OpenTokenIndex(filepath.Join(dir, "projects"), tokensFile)
	idx.Scan(accountAt)
	jsonEq(t, total(idx), want)
	idx = hub.OpenTokenIndex(filepath.Join(dir, "projects"), tokensFile)
	idx.Scan(accountAt)
	jsonEq(t, total(idx), want, "migrated once")
	saved := readJSON(t, tokensFile)
	eq(t, saved["v"], any(float64(6)))
	eq(t, saved["old"], nil, "no old rows left")
}

// Totals from before the split whose transcripts are gone stay, shared out over accounts and
// models, with their cost estimated from the split usage of the same model.
func TestTokenIndexKeepsOldTotals(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects", "p")
	os.MkdirAll(projects, 0o700)
	t0 := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	os.WriteFile(filepath.Join(projects, "s.jsonl"), []byte(string(jsonx.MustMarshal(map[string]any{"type": "assistant", "timestamp": time.UnixMilli(t0).UTC().Format("2006-01-02T15:04:05.000Z"), "requestId": "r",
		"message": map[string]any{"id": "m", "model": "claude-opus-5-5", "usage": map[string]any{"input_tokens": 0, "output_tokens": 1000, "cache_creation_input_tokens": 0, "cache_read_input_tokens": 0}}}))+"\n"), 0o600)
	tokensFile := filepath.Join(dir, "tokens.json")
	h := "1790000000000" // transcripts gone from disk
	writeJSON(t, tokensFile, map[string]any{"v": 5, "files": map[string]any{},
		"hours":    map[string]any{h: map[string]any{"a": []int64{300, 9000}, "b": []int64{100, 1000}}},
		"models":   map[string]any{h: map[string]any{"claude-opus-5-5": 300, "claude-haiku-5-5": 100}},
		"machines": map[string]any{h: map[string]any{hub.LocalMachine: 350, "mac": 50}}})
	idx := hub.OpenTokenIndex(filepath.Join(dir, "projects"), tokensFile)
	idx.Scan(func(int64) string { return "a" })
	s := idx.Series(0, 1800_000, 0)
	got := sums(s)
	eq(t, got["old"], int64(400))
	eq(t, got["cr"], int64(10000), "this machine's cache reads")
	eq(t, got["machine:mac"], int64(50))
	eq(t, got["model:claude-opus-5-5"], int64(300+1000))
	eq(t, got["acc:a"], int64(300+1000))
	// Opus 5.5 split usage cost $0.02 for 1000 counted tokens; the old 300 Opus tokens are
	// estimated at the same rate, the Haiku ones (no split usage) at the average.
	eq(t, usd(s), 0.02+0.006+0.002)

	// Half of another half hour's usage is still on disk: the old total adds only the other half.
	h2 := t0 / 1800_000 * 1800_000
	writeJSON(t, tokensFile, map[string]any{"v": 5, "files": map[string]any{},
		"hours":    map[string]any{fmt.Sprint(h2): map[string]any{"a": []int64{2000, 0}}},
		"models":   map[string]any{fmt.Sprint(h2): map[string]any{"claude-opus-5-5": 2000}},
		"machines": map[string]any{fmt.Sprint(h2): map[string]any{hub.LocalMachine: 2000}}})
	idx = hub.OpenTokenIndex(filepath.Join(dir, "projects"), tokensFile)
	idx.Scan(func(int64) string { return "a" })
	jsonEq(t, sums(idx.Series(0, 1800_000, 0)), map[string]int64{"acc:a": 2000, "machine:" + hub.LocalMachine: 2000, "model:claude-opus-5-5": 2000, "out": 1000, "old": 1000})
}

func TestHTTP(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	pub := os.DirFS("../../public")
	open := httptest.NewServer(hub.NewHandler(hub.ServerOptions{Manager: e.m, Tokens: e.tokens, Public: pub}))
	closed := httptest.NewServer(hub.NewHandler(hub.ServerOptions{Manager: e.m, Tokens: e.tokens, Public: pub, AllowedLogins: []string{"me@example.com"}}))
	defer open.Close()
	defer closed.Close()
	get := func(u string, h map[string]string) *http.Response {
		req, _ := http.NewRequest("GET", u, nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	postReq := func(u, body string, h map[string]string) *http.Response {
		req, _ := http.NewRequest("POST", u, strings.NewReader(body))
		for k, v := range h {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	eq(t, get(open.URL+"/", nil).StatusCode, 200)
	eq(t, get(open.URL+"/app.js", nil).StatusCode, 200)
	eq(t, get(open.URL+"/../main.go", nil).StatusCode, 404)
	eq(t, get(open.URL+"/internal/hub/manager.go", nil).StatusCode, 404)
	eq(t, get(open.URL+"/install.sh", nil).StatusCode, 200)
	eq(t, postReq(open.URL+"/api/switch", `{"id":"x"}`, nil).StatusCode, 403)
	res := postReq(open.URL+"/api/switch", `{"id":"x"}`, map[string]string{"X-CAM": "1"})
	b, _ := io.ReadAll(res.Body)
	eq(t, res.StatusCode, 400)
	eq(t, string(b), `{"error":"Unknown account"}`)
	a1 := e.state().Accounts[0].ID
	res = postReq(open.URL+"/api/switch", `{"id":"`+a1+`"}`, map[string]string{"X-CAM": "1"})
	b, _ = io.ReadAll(res.Body)
	eq(t, string(b), `{"already":true,"ok":true}`)

	eq(t, get(closed.URL+"/api/state", nil).StatusCode, 403)
	eq(t, get(closed.URL+"/api/state", map[string]string{"Tailscale-User-Login": "Me@Example.com"}).StatusCode, 200)

	res = get(open.URL+"/api/tokens?range=7d&bucket=day&tz=330", nil)
	b, _ = io.ReadAll(res.Body)
	var tk map[string]any
	json.Unmarshal(b, &tk)
	eq(t, tk["ready"], any(false))
	jsonEq(t, tk["rows"], []any{})

	// Downloads: this platform is served from the hub's own binary; others need a release.
	self := filepath.Join(t.TempDir(), "cam")
	os.WriteFile(self, []byte("binary"), 0o755)
	dl := httptest.NewServer(hub.NewHandler(hub.ServerOptions{Manager: e.m, Tokens: e.tokens, Public: pub, Executable: self, Version: "2.0.0"}))
	defer dl.Close()
	res = get(dl.URL+"/download/"+hostPlatform(), nil)
	b, _ = io.ReadAll(res.Body)
	eq(t, string(b), "binary")
	eq(t, get(dl.URL+"/download/plan9-mips", nil).StatusCode, 404)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	r, _ := noRedirect.Get(dl.URL + "/download/" + otherPlatform())
	eq(t, r.StatusCode, 302)
	eq(t, r.Header.Get("Location"), "https://github.com/Shivam29k/claude-accounts-manager/releases/download/v2.0.0/"+hub.BinaryName(strings.Split(otherPlatform(), "-")[0], strings.Split(otherPlatform(), "-")[1]))
}
