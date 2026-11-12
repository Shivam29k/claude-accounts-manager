package hub_test

// Other machines: pairing, agent check-ins, switching and auto-switch across machines.

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub/fake"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

func hostPlatform() string { return runtime.GOOS + "-" + runtime.GOARCH }

func otherPlatform() string {
	if runtime.GOOS == "linux" {
		return "darwin-arm64"
	}
	return "linux-amd64"
}

func TestPairingCodes(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	code := e.m.CreatePairCode()["code"].(string)
	p, err := e.m.PairMachine(code, "Mac", "", "")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, p.Name, "Mac")
	eq(t, len(p.Token) > 30, true)
	eq(t, e.m.MachineByToken(p.Token).ID, p.MachineID)
	eq(t, e.m.MachineByToken("nope") == nil, true)
	if _, err := e.m.PairMachine(code, "", "", ""); err == nil || !strings.Contains(err.Error(), "wrong or expired") {
		t.Fatal("a code worked twice")
	}
	if strings.Contains(string(jsonx.MustMarshal(e.state())), p.Token) {
		t.Fatal("only a hash of the machine token is kept")
	}
	old := e.m.CreatePairCode()["code"].(string)
	pc := e.state().PairCodes
	pc[len(pc)-1].At -= 16 * 60_000
	if _, err := e.m.PairMachine(old, "", "", ""); err == nil || !strings.Contains(err.Error(), "wrong or expired") {
		t.Fatal("an expired code worked")
	}
}

func TestAdoptForeignThenAccessTokensOnly(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	p := e.pair(t, "Laptop")
	m := e.m.MachineByToken(p.Token)

	// The laptop is signed in to account 5, which the hub doesn't know yet.
	e.api.Own("at-5-1", 5)
	out := e.sync(t, p.Token, map[string]any{"live": "foreign", "foreign": map[string]any{"claudeAiOauth": fake.OAuth(5, 1)}, "have": claude.TokenHash("at-5-1")})
	var acc5 *hub.Account
	for _, a := range e.state().Accounts {
		if a.Email == "user5@example.com" {
			acc5 = a
		}
	}
	if acc5 == nil {
		t.Fatal("the new account was not saved on the hub")
	}
	eq(t, acc5.Creds.OAuth.RefreshToken, "rt-5-1", "the hub keeps the refresh token")
	eq(t, string(m.ActiveID), acc5.ID)
	sent := jsonx.Decode(jsonx.MustMarshal(out)).(map[string]any)
	o := sent["creds"].(map[string]any)["claudeAiOauth"].(map[string]any)
	eq(t, o["accessToken"], any("at-5-1"))
	_, hasRT := o["refreshToken"]
	_, hasRTE := o["refreshTokenExpiresAt"]
	eq(t, hasRT || hasRTE, false, "machines never get refresh tokens")
	eq(t, sent["hash"], any(claude.TokenHash("at-5-1")))
	found := false
	for _, ev := range e.state().Events {
		if ev.Data["kind"] == "added" && strings.Contains(ev.Msg, "signed in on Laptop") {
			found = true
		}
	}
	eq(t, found, true)

	// A login for an account the hub already has: the machine moves to it, the hub keeps its own copy.
	a1 := e.state().Accounts[0]
	before := a1.Creds.OAuth.RefreshToken
	e.api.Own("at-1-77", 1)
	o1 := fake.OAuth(1, 77)
	e.sync(t, p.Token, map[string]any{"live": "foreign", "foreign": map[string]any{"claudeAiOauth": o1}})
	eq(t, string(m.ActiveID), a1.ID)
	eq(t, a1.Creds.OAuth.RefreshToken, before)
	eq(t, len(e.state().Accounts), 2)

	pub := jsonx.Decode(jsonx.MustMarshal(e.m.PublicState())).(map[string]any)
	ms := pub["machines"].([]any)
	eq(t, len(ms), 2)
	eq(t, ms[0].(map[string]any)["local"], any(true))
	eq(t, ms[1].(map[string]any)["name"], any("Laptop"))
	eq(t, ms[1].(map[string]any)["online"], any(true))
	if text := string(jsonx.MustMarshal(pub)); tokenRe.MatchString(text) || strings.Contains(text, "tokenHash") {
		t.Fatal("secrets in public state")
	}
}

func TestSwitchOtherMachineAndRenew(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	id2 := e.addAccount(t, 2)
	p := e.pair(t, "Laptop")
	m := e.m.MachineByToken(p.Token)
	if _, err := e.m.SwitchMachine(m.ID, id2); err != nil {
		t.Fatal(err)
	}
	eq(t, string(m.ActiveID), id2)
	eq(t, string(e.state().ActiveID) != id2, true, "this machine is unchanged")
	eq(t, lastEvent(e.state()).Data["machine"], any(m.ID))
	eq(t, strings.Contains(lastEvent(e.state()).Msg, "Switched on Laptop"), true)

	// Close to expiry: the next check-in refreshes on the hub and hands out the new token.
	acc2 := e.acc(id2)
	acc2.Creds.OAuth.ExpiresAt = time.Now().UnixMilli() + 20*60_000 // inside the 30-minute margin
	old := acc2.Creds.OAuth.AccessToken
	out := e.sync(t, p.Token, map[string]any{})
	got := jsonx.Decode(jsonx.MustMarshal(out.Creds)).(map[string]any)["claudeAiOauth"].(map[string]any)["accessToken"]
	eq(t, got != any(old), true)
	eq(t, got, any(acc2.Creds.OAuth.AccessToken))
	eq(t, acc2.Creds.OAuth.ExpiresAt > time.Now().UnixMilli()+30*60_000, true)

	if err := e.m.RemoveMachine(m.ID); err != nil {
		t.Fatal(err)
	}
	eq(t, e.m.MachineByToken(p.Token) == nil, true)
}

func TestAutoSwitchAcrossMachines(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	a1 := e.state().Accounts[0]
	id2 := e.addAccount(t, 2)
	id3 := e.addAccount(t, 3)
	p := e.pair(t, "Laptop")
	m := e.m.MachineByToken(p.Token)
	e.m.SwitchMachine(m.ID, a1.ID)       // both machines on account 1
	e.sync(t, p.Token, map[string]any{}) // online
	e.api.SetUsage(1, fake.UsageAt(95))
	e.api.SetUsage(2, fake.UsageAt(10)) // most room
	e.api.SetUsage(3, fake.UsageAt(40))
	e.m.RefreshUsage("")
	// This machine goes first and takes account 2; the laptop then avoids it for account 3.
	eq(t, string(e.state().ActiveID), id2)
	eq(t, string(m.ActiveID), id3)
	n := 0
	for _, ev := range e.state().Events {
		if ev.Type == "switch" && ev.Data["auto"] == true {
			n++
		}
	}
	eq(t, n, 2)
}

func TestRemoteTokenAttribution(t *testing.T) {
	e := newEnv(t, nil)
	e.m.Start()
	a1 := e.state().Accounts[0]
	p := e.pair(t, "Laptop")
	m := e.m.MachineByToken(p.Token)
	t0 := time.Now().UnixMilli() - 2*3600_000
	m.Timeline = []hub.TimelineEntry{{Ts: t0 - 1, ID: hub.NullStr(a1.ID)}}
	slot := t0/1800_000*1800_000 + 1800_000
	// An agent from before the split sends totals; they are kept as old usage.
	e.sync(t, p.Token, map[string]any{"tokens": map[string]any{"seq": 1, "slots": []any{
		[]any{slot, map[string]any{"claude-opus-5-5": 300, "claude-haiku-5-5": 100}},
		[]any{slot - 86400_000*30, map[string]any{"claude-opus-5-5": 50}},
	}}})
	e.sync(t, p.Token, map[string]any{"tokens": map[string]any{"seq": 1, "slots": []any{[]any{slot, map[string]any{"claude-opus-5-5": 999}}}}}) // a resend is ignored
	s := e.tokens.Series(0, 1800_000, 0)
	jsonEq(t, sums(s), map[string]int64{"acc:other": 50, "acc:" + a1.ID: 400, "machine:" + m.ID: 450, "model:claude-opus-5-5": 350, "model:claude-haiku-5-5": 100, "old": 450})

	// The upgraded agent sends everything again, split: in the half hour it covers, that replaces
	// the old totals; the month-old half hour (transcripts gone) keeps them.
	e.sync(t, p.Token, map[string]any{"tokens": map[string]any{"seq": 2, "slots": []any{
		[]any{slot, map[string]any{"claude-opus-5-5": []any{2, 98, 200, 0, 5000}, "claude-haiku-5-5": []any{1, 9, 90, 0, 0}, "bad": []any{1, -1, 0, 0, 0}}},
	}}})
	s = e.tokens.Series(0, 1800_000, 0)
	for _, r := range s.Rows {
		if r.CacheR < 0 || r.Old < 0 {
			t.Fatal("negative", r)
		}
	}
	jsonEq(t, sums(s), map[string]int64{"acc:other": 50, "acc:" + a1.ID: 400, "machine:" + m.ID: 450, "model:claude-opus-5-5": 350, "model:claude-haiku-5-5": 100,
		"in": 3, "out": 107, "cw": 290, "cr": 5000, "old": 50})

	// Part of the month-old half hour is still on disk: the old total adds the rest, and has no
	// cache reads of its own to scale.
	e.sync(t, p.Token, map[string]any{"tokens": map[string]any{"seq": 3, "slots": []any{
		[]any{slot - 86400_000*30, map[string]any{"claude-opus-5-5": []any{0, 20, 0, 0, 700}}},
	}}})
	s = e.tokens.Series(0, 1800_000, 0)
	got := sums(s)
	eq(t, got["old"], int64(30))
	eq(t, got["cr"], int64(5700))
	eq(t, got["machine:"+m.ID], int64(450))
}
