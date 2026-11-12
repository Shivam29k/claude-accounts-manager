package hub

// The account manager: keeps saved logins fresh, reads their usage, and swaps the one Claude Code
// uses, by hand or automatically when the active account nears its limit. It does that for this
// machine directly, and for other machines through their agents (see "other machines").
//
// Locking: mu guards all state. Methods with lowercase names expect it held. Network calls and
// other slow waits run with mu released (m.unlocked), so the page stays responsive; anything
// read before such a call may have changed after it, as with an await in JavaScript. op
// serialises the operations that must not interleave (switches, sign-ins, edits): m.withOp.

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

const (
	onlineMs = int64(90_000) // agents check in at least every ~30 seconds
	pairTTL  = 15 * minute
	// warmupGap: never message the same account more often than this.
	warmupGap = 15 * minute
)

// Platform is this machine's OS, named as Node.js names it (agents and the page use these names).
func Platform() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

type flight struct {
	done  chan struct{}
	token string
	err   error
}

type Manager struct {
	mu    sync.Mutex
	op    sync.Mutex
	store *Store
	state *State
	files *ClaudeFiles
	api   Anthropic
	// Warmup sends one message as an account (nil: feature unavailable).
	warmup Warmup
	// CheckHealth lists reasons a switch might not reach Claude Code here.
	checkHealth func() []string
	// RemoteTokens receives token counts reported by agents (with a lookup of the account that
	// machine used at a time; it must not take the manager's lock).
	remoteTokens func(machineID string, slots []Slot, accountAt func(int64) string)

	health     []string
	healthAt   int64
	identified struct {
		token, key string
		profile    Profile
		at         int64
	}
	refreshing  map[string]*flight
	lastStuck   map[string]string
	signinBlock struct {
		until   int64
		strikes int
	}
	pairFails struct {
		n     int
		since int64
	}
	foreignSeen map[string]struct {
		token string
		at    int64
	}
	ticking  bool
	hostname string
	bg       sync.WaitGroup // background work started by operations (usage checks, delayed ticks)
	// noDelayedTicks: edits don't schedule a background check (tests run them by hand).
	noDelayedTicks bool
}

type ManagerOptions struct {
	Store        *Store
	Files        *ClaudeFiles
	Anthropic    Anthropic
	Warmup       Warmup
	CheckHealth  func() []string
	RemoteTokens func(machineID string, slots []Slot, accountAt func(int64) string)
}

func NewManager(o ManagerOptions) *Manager {
	m := &Manager{
		store:        o.Store,
		state:        o.Store.State,
		files:        o.Files,
		api:          o.Anthropic,
		warmup:       o.Warmup,
		checkHealth:  o.CheckHealth,
		remoteTokens: o.RemoteTokens,
		refreshing:   map[string]*flight{},
		lastStuck:    map[string]string{},
		foreignSeen: map[string]struct {
			token string
			at    int64
		}{},
	}
	if m.checkHealth == nil {
		m.checkHealth = func() []string { return nil }
	}
	if m.remoteTokens == nil {
		m.remoteTokens = func(string, []Slot, func(int64) string) {}
	}
	m.hostname, _ = os.Hostname()
	return m
}

// unlocked runs fn with mu released (an "await").
func (m *Manager) unlocked(fn func()) {
	m.mu.Unlock()
	defer m.mu.Lock()
	fn()
}

// withOp runs fn after every operation queued before it, with mu held. Must not be nested.
func (m *Manager) withOp(fn func() error) error {
	m.mu.Unlock()
	m.op.Lock()
	m.mu.Lock()
	defer m.op.Unlock()
	return fn()
}

// locked runs fn with mu held: the entry point of every public method.
func (m *Manager) locked(fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return fn()
}

func (m *Manager) name(a *Account) string { return nameOf(a) }

func (m *Manager) accLoad(a *Account) *float64 {
	var raw json.RawMessage
	if a.Usage != nil {
		raw = a.Usage.Data
	}
	return loadPct(meters(raw), m.state.Settings.Watch)
}

// limitOf: each account can have its own switch-away limit; otherwise the global threshold applies.
func (m *Manager) limitOf(a *Account) float64 {
	if a != nil && a.Threshold != nil {
		return *a.Threshold
	}
	return m.state.Settings.Threshold
}

func (m *Manager) machineOf(id string) *Machine {
	for _, x := range m.state.Machines {
		if x.ID == id {
			return x
		}
	}
	return nil
}

func (m *Manager) machineName(id string) string {
	if id == LocalMachine {
		if m.state.LocalName != "" {
			return m.state.LocalName
		}
		return m.hostname
	}
	if x := m.machineOf(id); x != nil {
		return x.Name
	}
	return "removed machine"
}

func online(x *Machine) bool { return nowMs()-x.LastSeen < onlineMs }

func (m *Manager) activeOn(mid string) NullStr {
	if mid == LocalMachine {
		return m.state.ActiveID
	}
	if x := m.machineOf(mid); x != nil {
		return x.ActiveID
	}
	return ""
}

func (m *Manager) usedRemotely(a *Account) bool {
	for _, x := range m.state.Machines {
		if string(x.ActiveID) == a.ID {
			return true
		}
	}
	return false
}

// inUse: live here, or on another machine that's checking in.
func (m *Manager) inUse(a *Account) bool {
	if string(m.state.ActiveID) == a.ID {
		return true
	}
	for _, x := range m.state.Machines {
		if string(x.ActiveID) == a.ID && online(x) {
			return true
		}
	}
	return false
}

// onMachine is " on MacBook" in messages, once there is more than one machine.
func (m *Manager) onMachine(mid string) string {
	if len(m.state.Machines) > 0 {
		return " on " + m.machineName(mid)
	}
	return ""
}

func (m *Manager) applyProfile(a *Account, p Profile) {
	s := profileSummary(p)
	a.Key, a.Email, a.DisplayName, a.OrgName, a.OrgType, a.Plan, a.RateLimitTier, a.SubscriptionStatus =
		s.Key, s.Email, s.DisplayName, s.OrgName, s.OrgType, s.Plan, s.RateLimitTier, s.SubscriptionStatus
	a.OAuthAccount = oauthAccountFromProfile(p, nowMs())
	a.ProfileAt = nowMs()
}

func (m *Manager) pointClaudeJSONAt(a *Account) {
	if a != nil && m.files.SetOauthAccount(a.OAuthAccount) {
		log.Printf(".claude.json now points at %s", m.name(a))
	}
}

func (m *Manager) accountByKey(key string) *Account {
	for _, a := range m.state.Accounts {
		if a.Key == key {
			return a
		}
	}
	return nil
}

func credsEqual(a, b *Creds) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, _ := a.MarshalJSON()
	y, _ := b.MarshalJSON()
	return string(x) == string(y)
}

// ---------- following Claude Code's live login ----------

// syncLive works out which saved account the live credentials belong to; it also picks up token
// refreshes Claude Code did itself, so the stored copy always has the newest refresh token.
func (m *Manager) syncLive() {
	live := m.files.ReadLive()
	var o *OAuth
	if live != nil {
		o = live.OAuth
	}
	if o == nil || o.AccessToken == "" {
		if m.state.ActiveID != "" {
			m.store.Log("live", "Claude Code was signed out on this machine", nil)
		}
		m.state.ActiveID = ""
		m.state.LiveUnknown = nil
		return
	}
	var acc *Account
	for _, a := range m.state.Accounts {
		if ao := a.Creds.oauth(); ao != nil && ((ao.RefreshToken != "" && ao.RefreshToken == o.RefreshToken) || ao.AccessToken == o.AccessToken) {
			acc = a
			break
		}
	}
	if acc == nil {
		// Unknown tokens: Claude Code refreshed them, or someone ran `claude /login`. Ask who it is.
		id := &m.identified
		if id.token != o.AccessToken || (id.key == "" && nowMs()-id.at > minute) {
			id.token, id.key, id.profile, id.at = o.AccessToken, "", nil, nowMs()
			var p Profile
			var err error
			m.unlocked(func() { p, err = m.api.FetchProfile(o.AccessToken) })
			if err != nil {
				log.Printf("could not identify the live login: %v", err)
			} else if id.token == o.AccessToken {
				id.profile, id.key = p, accountKey(p)
			}
		}
		if id.key == "" {
			return // can't tell yet; keep the previous view
		}
		acc = m.accountByKey(id.key)
		if acc == nil {
			p := id.profile
			m.state.LiveUnknown = &LiveUnknown{Email: p.Email(), OrgName: jsonx.Str(p.org()["name"]), Key: id.key}
			if m.state.ActiveID != "" {
				m.store.Log("live", fmt.Sprintf("Claude Code was signed in to %s, which isn't saved here", p.Email()), nil)
			}
			m.state.ActiveID = ""
			return
		}
	}
	part := CredsFromObj(claude.AccountPart(live.Raw))
	if part != nil && !credsEqual(part, acc.Creds) {
		acc.Creds = part
		acc.AuthError = ""
	}
	if string(m.state.ActiveID) != acc.ID {
		if m.state.ActiveID != "" {
			m.store.Log("live", fmt.Sprintf("Claude Code was signed in to %s outside the app", m.name(acc)), map[string]any{"kind": "external", "id": acc.ID, "name": m.name(acc)})
		}
		m.state.ActiveID = NullStr(acc.ID)
	}
	m.state.LiveUnknown = nil
	m.pointClaudeJSONAt(acc)
}

// ---------- tokens ----------

// refreshMargin is how long before expiry to refresh. Claude Code refreshes this machine's live
// account itself, so normally we refresh that one only once it has expired (nothing is using it
// then) and write the result back. Other machines get access tokens only and can't refresh, so an
// account they use is renewed well ahead of time, and if it is also live here, still before Claude
// Code's own refresh window (its last 5 minutes).
func (m *Manager) refreshMargin(a *Account) int64 {
	remote := m.usedRemotely(a)
	if a.ID == string(m.state.ActiveID) {
		if remote {
			return 10 * minute
		}
		return -minute
	}
	if remote {
		return 30 * minute
	}
	return 5 * minute
}

// validToken is a usable access token, refreshed first if needed.
func (m *Manager) validToken(a *Account) (string, error) {
	o := a.Creds.oauth()
	if o == nil || o.RefreshToken == "" {
		return "", fatalError{fmt.Errorf("no refresh token")}
	}
	if o.ExpiresAt != 0 && o.ExpiresAt > nowMs()+m.refreshMargin(a) {
		return o.AccessToken, nil
	}
	return m.refreshAccount(a)
}

// refreshAccount runs one refresh per account at a time: refresh tokens rotate, so a second
// concurrent refresh with the same token would be rejected and look like a sign-out.
func (m *Manager) refreshAccount(a *Account) (string, error) {
	if f := m.refreshing[a.ID]; f != nil {
		m.unlocked(func() { <-f.done })
		return f.token, f.err
	}
	f := &flight{done: make(chan struct{})}
	m.refreshing[a.ID] = f
	f.token, f.err = m.doRefresh(a)
	delete(m.refreshing, a.ID)
	close(f.done)
	return f.token, f.err
}

func (m *Manager) doRefresh(a *Account) (string, error) {
	o := a.Creds.oauth()
	if o == nil || o.RefreshToken == "" {
		return "", fatalError{fmt.Errorf("no refresh token")}
	}
	old := *o
	var t TokenResponse
	var err error
	m.unlocked(func() { t, err = m.api.Refresh(old.RefreshToken, old.Scopes) })
	if err != nil {
		if oe, ok := err.(*OAuthError); ok && oe.Code == "invalid_grant" {
			a.AuthError = "Signed out by Claude. Sign in again."
			m.store.Log("auth", "Claude signed out "+m.name(a), map[string]any{"kind": "signedout", "id": a.ID, "name": m.name(a)})
			oe.Fatal = true
		}
		return "", err
	}
	next := oauthFromTokenResponse(t, &old, nil, nowMs())
	next.extra = old.extra
	c := Creds{OAuth: next}
	if a.Creds != nil {
		c.rest = a.Creds.rest
	}
	a.Creds = &c
	a.AuthError = ""
	if a.ID == string(m.state.ActiveID) {
		// Only write back if Claude Code hasn't replaced the file in the meantime.
		if live := m.files.ReadLive(); live != nil && live.OAuth != nil && live.OAuth.RefreshToken == old.RefreshToken {
			if err := m.files.WriteAccount(a.Creds); err != nil {
				log.Printf("could not write the refreshed login: %v", err)
			}
		}
	}
	m.store.Save()
	return next.AccessToken, nil
}

// ---------- usage ----------

func (m *Manager) pollUsage(a *Account, quiet bool) {
	if a.AuthError != "" {
		return
	}
	defer func() {
		// Accounts in use are checked more often, and every minute once they near their limit.
		live := m.inUse(a)
		pct := m.accLoad(a)
		near := live && pct != nil && *pct >= m.limitOf(a)-15
		every := m.state.Settings.PollIdleSec
		if near {
			every = 60
		} else if live {
			every = m.state.Settings.PollActiveSec
		}
		a.NextUsageAt = max(a.NextUsageAt, nowMs()+int64(every*1000))
		m.store.Save()
	}()
	fail := func(err error) {
		if !isFatal(err) {
			a.UsageError = NullStr(err.Error())
		}
		if !quiet {
			log.Printf("usage check for %s failed: %v", m.name(a), err)
		}
	}
	token, err := m.validToken(a)
	if err != nil {
		fail(err)
		return
	}
	var r UsageResult
	m.unlocked(func() { r, err = m.api.FetchUsage(token) })
	if err == nil && r.Status == 401 && a.ID != string(m.state.ActiveID) {
		if token, err = m.refreshAccount(a); err == nil {
			m.unlocked(func() { r, err = m.api.FetchUsage(token) })
		}
	}
	if err != nil {
		fail(err)
		return
	}
	switch {
	case r.Status == 200 && r.Body != nil:
		a.Usage = &Usage{Data: r.Body, FetchedAt: nowMs()}
		a.UsageError = ""
	case r.Status == 429:
		a.UsageError = "Usage API rate-limited; retrying later"
		a.NextUsageAt = nowMs() + max(int64(r.RetryAfter*1000), 5*minute)
		return
	default:
		a.UsageError = NullStr(fmt.Sprintf("Usage API answered %d", r.Status))
	}
	if a.ProfileAt == 0 || nowMs()-a.ProfileAt > 12*60*minute {
		var p Profile
		var perr error
		m.unlocked(func() { p, perr = m.api.FetchProfile(token) })
		if perr == nil {
			m.applyProfile(a, p)
		}
	}
}

// ---------- switching ----------

// SwitchTo switches this machine's Claude Code to account id.
func (m *Manager) SwitchTo(id, reason string, meta map[string]any) (map[string]any, error) {
	var out map[string]any
	err := m.locked(func() (err error) { out, err = m.switchTo(id, reason, meta); return })
	return out, err
}

func (m *Manager) switchTo(id, reason string, meta map[string]any) (map[string]any, error) {
	var out map[string]any
	err := m.withOp(func() error {
		m.syncLive()
		target := m.store.ByID(NullStr(id))
		if target == nil {
			return appErr("Unknown account")
		}
		if target.ID == string(m.state.ActiveID) {
			out = map[string]any{"ok": true, "already": true}
			return nil
		}
		if target.AuthError != "" {
			return appErr(m.name(target) + " needs to sign in again first")
		}
		// Give the target plenty of token life. It isn't in use, so this can't race Claude Code.
		if o := target.Creds.oauth(); o == nil || o.ExpiresAt == 0 || o.ExpiresAt < nowMs()+15*minute {
			if _, err := m.refreshAccount(target); err != nil {
				return err
			}
		}
		// Claude Code may have just refreshed the outgoing account: capture that before overwriting.
		m.syncLive()
		if m.store.ByID(NullStr(id)) == nil {
			return appErr("Unknown account")
		}
		from := m.store.ByID(m.state.ActiveID)
		m.files.Backup("before-switch")
		if err := m.files.WriteAccount(target.Creds); err != nil {
			return err
		}
		m.state.ActiveID = NullStr(target.ID)
		m.state.LiveUnknown = nil
		m.pointClaudeJSONAt(target)
		m.logSwitch(LocalMachine, from, target, reason, meta)
		target.NextUsageAt = 0
		m.store.Save()
		out = map[string]any{"ok": true}
		return nil
	})
	return out, err
}

func (m *Manager) logSwitch(mid string, from, target *Account, reason string, meta map[string]any) {
	msg := "Switched" + m.onMachine(mid) + " "
	if from != nil {
		msg += "from " + m.name(from) + " "
	}
	msg += "to " + m.name(target)
	if reason != "" && reason != "manual" {
		msg += ". " + reason
	}
	data := map[string]any{
		"from":        nil,
		"fromName":    nil,
		"to":          target.ID,
		"toName":      m.name(target),
		"machine":     mid,
		"machineName": m.machineName(mid),
	}
	if from != nil {
		data["from"], data["fromName"] = from.ID, m.name(from)
	}
	for k, v := range meta {
		data[k] = v
	}
	m.store.Log("switch", msg, data)
}

func (m *Manager) setMachineAccount(x *Machine, id NullStr) {
	x.ActiveID = id
	x.Timeline = append(x.Timeline, TimelineEntry{nowMs(), id})
}

// SwitchMachine switches another machine: its agent picks up the new login at its next check-in
// (within seconds). machine "" or "local" is this one.
func (m *Manager) SwitchMachine(mid, id string) (map[string]any, error) {
	var out map[string]any
	err := m.locked(func() (err error) { out, err = m.switchMachine(mid, id, "manual", nil); return })
	return out, err
}

func (m *Manager) switchMachine(mid, id, reason string, meta map[string]any) (map[string]any, error) {
	if mid == "" || mid == LocalMachine {
		return m.switchTo(id, reason, meta)
	}
	var out map[string]any
	err := m.withOp(func() error {
		x := m.machineOf(mid)
		if x == nil {
			return appErr("Unknown machine")
		}
		target := m.store.ByID(NullStr(id))
		if target == nil {
			return appErr("Unknown account")
		}
		if target.ID == string(x.ActiveID) {
			out = map[string]any{"ok": true, "already": true}
			return nil
		}
		if target.AuthError != "" {
			return appErr(m.name(target) + " needs to sign in again first")
		}
		from := m.store.ByID(x.ActiveID)
		m.setMachineAccount(x, NullStr(target.ID))
		m.validToken(target) // fresh token ready for the agent
		m.logSwitch(mid, from, target, reason, meta)
		target.NextUsageAt = 0
		m.store.Save()
		out = map[string]any{"ok": true}
		return nil
	})
	return out, err
}

// Each machine leaves its account at that account's limit. Machines on the same account share its
// limits, so when there is a choice, accounts no other machine is using come first.
func (m *Manager) maybeAutoSwitch() {
	if !m.state.Settings.AutoSwitch {
		return
	}
	ids := []string{LocalMachine}
	for _, x := range m.state.Machines {
		ids = append(ids, x.ID)
	}
	for _, mid := range ids {
		m.autoSwitchMachine(mid)
	}
}

func fmtPct(p float64) string {
	if p == math.Trunc(p) {
		return fmt.Sprintf("%d", int64(p))
	}
	return fmt.Sprint(p)
}

func (m *Manager) autoSwitchMachine(mid string) {
	s := m.state.Settings
	active := m.store.ByID(m.activeOn(mid))
	if active == nil {
		return
	}
	pctP := m.accLoad(active)
	limit := m.limitOf(active)
	if pctP == nil || *pctP < limit {
		delete(m.lastStuck, mid)
		return
	}
	pct := *pctP
	var lastAuto *int64
	if mid == LocalMachine {
		lastAuto = &m.state.LastAutoSwitchAt
	} else if x := m.machineOf(mid); x != nil {
		lastAuto = &x.LastAutoSwitchAt
	} else {
		return
	}
	if nowMs()-*lastAuto < int64(s.CooldownSec*1000) {
		return
	}
	var pool []*Account
	for _, a := range m.state.Accounts {
		if a.ID != active.ID && !a.Excluded && a.AuthError == "" {
			pool = append(pool, a)
		}
	}
	for _, a := range pool {
		if a.Usage == nil || nowMs()-a.Usage.FetchedAt > 5*minute {
			m.pollUsage(a, true)
		}
	}
	// A candidate must be under its own limit; "most room" means the most headroom below it.
	type cand struct {
		a    *Account
		room float64
	}
	var candidates []cand
	for _, a := range pool {
		if p := m.accLoad(a); p != nil && m.limitOf(a)-*p > 0 {
			candidates = append(candidates, cand{a, m.limitOf(a) - *p})
		}
	}
	if len(candidates) == 0 {
		key := active.ID + ":" + fmtPct(pct)
		if key != m.lastStuck[mid] {
			m.store.Log("auto", fmt.Sprintf("%s is at %s%%%s and every other account is past its limit", m.name(active), fmtPct(pct), m.onMachine(mid)),
				map[string]any{"kind": "stuck", "id": active.ID, "name": m.name(active), "pct": pct, "machine": mid, "machineName": m.machineName(mid)})
		}
		m.lastStuck[mid] = key
		return
	}
	taken := map[string]bool{string(m.state.ActiveID): true}
	for _, x := range m.state.Machines {
		if online(x) {
			taken[string(x.ActiveID)] = true
		}
	}
	var free []cand
	for _, c := range candidates {
		if !taken[c.a.ID] {
			free = append(free, c)
		}
	}
	choices := candidates
	if len(free) > 0 {
		choices = free
	}
	var pick *cand
	if s.Strategy == "priority" {
		order := m.state.Accounts
		start := -1
		for i, a := range order {
			if a == active {
				start = i
			}
		}
		for i := 1; i <= len(order) && pick == nil; i++ {
			next := order[((start+i)%len(order)+len(order))%len(order)]
			for j := range choices {
				if choices[j].a == next {
					pick = &choices[j]
					break
				}
			}
		}
	} else {
		sort.SliceStable(choices, func(i, j int) bool { return choices[i].room > choices[j].room })
		pick = &choices[0]
	}
	if pick == nil {
		return
	}
	*lastAuto = nowMs()
	reason := fmt.Sprintf("Automatic: %s reached %s%%, past its %s%% limit", m.name(active), fmtPct(pct), fmtPct(limit))
	if _, err := m.switchMachine(mid, pick.a.ID, reason, map[string]any{"auto": true, "pct": pct, "limit": limit}); err != nil {
		log.Printf("automatic switch failed: %v", err)
	}
}

// ---------- auto-start 5-hour windows ----------

func (m *Manager) warmupWanted(a *Account) bool {
	w := m.state.Settings.Warmup
	return w == "all" || (w == "some" && a.Warmup)
}

func (m *Manager) maybeWarmup() {
	if m.warmup == nil || m.state.Settings.Warmup == "off" {
		return
	}
	for _, a := range append([]*Account(nil), m.state.Accounts...) {
		if !m.warmupWanted(a) || a.AuthError != "" || a.Usage == nil {
			continue
		}
		if nowMs()-a.Usage.FetchedAt > 15*minute {
			continue // only act on recent numbers
		}
		if !sessionIdle(a.Usage.Data, nowMs()) || nowMs()-a.LastWarmupAt < warmupGap {
			continue
		}
		a.LastWarmupAt = nowMs()
		token, err := m.validToken(a)
		if err != nil {
			continue
		}
		var r WarmupResult
		m.unlocked(func() { r = m.warmup.Run(token) })
		if r.OK {
			a.WarmupError = ""
			a.NextUsageAt = nowMs() + 20_000 // confirm the window started
			m.store.Log("warmup", "Started the 5-hour window of "+m.name(a), map[string]any{"kind": "warmup", "id": a.ID, "name": m.name(a)})
		} else {
			if string(a.WarmupError) != r.Error {
				m.store.Log("warmup", fmt.Sprintf("Couldn't start the 5-hour window of %s: %s", m.name(a), r.Error), map[string]any{"kind": "warmupFailed", "id": a.ID, "name": m.name(a), "error": r.Error})
			}
			a.WarmupError = NullStr(r.Error)
		}
		m.store.Save()
	}
}

// ---------- adding accounts ----------

// Claude's token endpoint rate-limits code exchanges, and attempts made while limited seem to
// extend the block. After a 429 we stop trying for 5, 10, 20, then 30 minutes.
func (m *Manager) blockedError() error {
	mins := int64(math.Ceil(float64(m.signinBlock.until-nowMs()) / float64(minute)))
	return &AppError{
		Msg:  fmt.Sprintf("Claude is rate-limiting sign-ins from this machine. Try again in %d min with a fresh link; retrying sooner can extend the block.", mins),
		Data: map[string]any{"blockedUntil": m.signinBlock.until},
	}
}

// StartLogin makes a sign-in link.
func (m *Manager) StartLogin(email, label string) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store.prunePending()
	verifier := b64url(randBytes(32))
	ch := sha256Sum([]byte(verifier))
	challenge := b64url(ch[:])
	st := b64url(randBytes(32))
	// Saved (mode 600) so a restart between opening the link and pasting the code doesn't lose it.
	m.state.Pending[st] = Pending{Verifier: verifier, Label: truncate(label, 60), At: nowMs()}
	m.store.Save()
	return map[string]any{"url": buildAuthorizeURL(challenge, st, email)}
}

func (m *Manager) upsertAccount(c *Creds, p Profile, label, via string) *Account {
	acc := m.accountByKey(accountKey(p))
	isNew := acc == nil
	if isNew {
		acc = &Account{ID: randHex(6), AddedAt: nowMs()}
		m.state.Accounts = append(m.state.Accounts, acc)
		m.store.assignColor(acc)
	}
	m.applyProfile(acc, p)
	if label != "" {
		acc.Label = label
	}
	acc.Creds = c
	acc.AuthError = ""
	acc.NextUsageAt = 0
	data := map[string]any{"kind": "relogin", "id": acc.ID, "name": m.name(acc)}
	msg := "Signed in again to " + m.name(acc)
	if isNew {
		data["kind"] = "added"
		msg = "Added " + m.name(acc)
		if acc.OrgName != "" {
			msg += " from " + acc.OrgName
		}
		if via != "" {
			msg += ", signed in on " + m.machineName(via)
		}
	}
	if via != "" {
		data["machine"], data["machineName"] = via, m.machineName(via)
	}
	m.store.Log("account", msg, data)
	return acc
}

// pollSoon checks a new account's usage in the background.
func (m *Manager) pollSoon(a *Account) {
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		m.mu.Lock()
		defer m.mu.Unlock()
		m.pollUsage(a, false)
	}()
}

// FinishLogin takes the pasted code and saves the account.
func (m *Manager) FinishLogin(pasted string) (map[string]any, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	code, st := parsePastedCode(pasted)
	m.store.prunePending()
	if st == "" {
		// Bare code: newest link.
		var newest int64 = -1
		for k, v := range m.state.Pending {
			if v.At > newest {
				st, newest = k, v.At
			}
		}
	}
	pend, ok := m.state.Pending[st]
	if code == "" || st == "" || !ok {
		return nil, &AppError{Msg: "That code came from an older sign-in link. Use the new link and paste its code.", Data: map[string]any{"staleLink": true}}
	}
	if nowMs() < m.signinBlock.until {
		return nil, m.blockedError()
	}
	var t TokenResponse
	var err error
	m.unlocked(func() { t, err = m.api.ExchangeCode(code, pend.Verifier, st) })
	if err != nil {
		if oe, ok := err.(*OAuthError); ok && oe.Status == 429 {
			m.signinBlock.strikes++
			m.signinBlock.until = nowMs() + min(30, 5*int64(1)<<(m.signinBlock.strikes-1))*minute
			m.store.Log("signin", "Claude rate-limited a sign-in", map[string]any{"kind": "limited", "until": m.signinBlock.until})
			return nil, m.blockedError()
		}
		m.store.Log("signin", err.Error(), map[string]any{"kind": "failed"})
		return nil, appErr(err.Error())
	}
	m.signinBlock.strikes = 0
	delete(m.state.Pending, st)
	m.store.Save()
	var p Profile
	m.unlocked(func() { p, err = m.api.FetchProfile(t.AccessToken) })
	if err != nil {
		return nil, err
	}
	c := &Creds{OAuth: oauthFromTokenResponse(t, nil, p, nowMs())}
	var out map[string]any
	err = m.withOp(func() error {
		acc := m.upsertAccount(c, p, pend.Label, "")
		if acc.ID == string(m.state.ActiveID) {
			m.files.WriteAccount(acc.Creds) // re-signed into the live account
		}
		m.store.Save()
		m.pollSoon(acc)
		out = map[string]any{"ok": true, "id": acc.ID}
		return nil
	})
	return out, err
}

// ImportLive saves the login Claude Code is using right now (e.g. after `claude /login`).
func (m *Manager) ImportLive(label string) (map[string]any, error) {
	var out map[string]any
	err := m.locked(func() (err error) { out, err = m.importLive(label); return })
	return out, err
}

func (m *Manager) importLive(label string) (map[string]any, error) {
	var out map[string]any
	err := m.withOp(func() error {
		live := m.files.ReadLive()
		if live == nil || live.OAuth == nil || live.OAuth.AccessToken == "" {
			return appErr("Claude Code is not signed in on this machine")
		}
		var p Profile
		var err error
		token := live.OAuth.AccessToken
		m.unlocked(func() { p, err = m.api.FetchProfile(token) })
		if err != nil {
			return err
		}
		acc := m.upsertAccount(CredsFromObj(claude.AccountPart(live.Raw)), p, label, "")
		m.state.ActiveID = NullStr(acc.ID)
		m.state.LiveUnknown = nil
		m.pointClaudeJSONAt(acc)
		m.store.Save()
		m.pollSoon(acc)
		out = map[string]any{"ok": true, "id": acc.ID}
		return nil
	})
	return out, err
}

// ---------- other machines ----------
// Each other machine runs the agent. It checks in with POST /agent/sync, gets the access token of
// the account it should use, and writes it where Claude Code reads it there. Refresh tokens never
// leave this hub: machines get access tokens only, so their Claude Code can't refresh (and rotate)
// a login behind the hub's back. The hub renews them ahead of expiry.

// CreatePairCode makes a one-time code for adding a machine, valid for 15 minutes.
func (m *Manager) CreatePairCode() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	const abc = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	var raw strings.Builder
	for _, b := range randBytes(8) {
		raw.WriteByte(abc[int(b)%len(abc)])
	}
	r := raw.String()
	var keep []PairCode
	for _, c := range m.state.PairCodes {
		if nowMs()-c.At < pairTTL {
			keep = append(keep, c)
		}
	}
	keep = append(keep, PairCode{Hash: sha(r), At: nowMs()})
	if len(keep) > 5 {
		keep = keep[len(keep)-5:]
	}
	m.state.PairCodes = keep
	m.store.Save()
	return map[string]any{"code": r[:4] + "-" + r[4:], "expiresAt": nowMs() + pairTTL}
}

// PairResult is what a newly added machine gets.
type PairResult struct {
	MachineID string `json:"machineId"`
	Name      string `json:"name"`
	Token     string `json:"token"`
}

func (m *Manager) PairMachine(code, wanted, osName, hostname string) (*PairResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out *PairResult
	err := m.withOp(func() error {
		if nowMs()-m.pairFails.since > 10*minute {
			m.pairFails.n, m.pairFails.since = 0, nowMs()
		}
		if m.pairFails.n >= 20 {
			return appErr("Too many wrong codes. Wait a few minutes.")
		}
		raw := strings.Map(func(r rune) rune {
			if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
				return r
			}
			return -1
		}, strings.ToUpper(code))
		hit := -1
		for i, c := range m.state.PairCodes {
			if c.Hash == sha(raw) && nowMs()-c.At < pairTTL {
				hit = i
				break
			}
		}
		if hit < 0 {
			m.pairFails.n++
			return appErr(`That code is wrong or expired. Get a new one from "Add machine".`)
		}
		m.state.PairCodes = append(m.state.PairCodes[:hit:hit], m.state.PairCodes[hit+1:]...)
		token := b64url(randBytes(32))
		x := &Machine{
			ID:        randHex(6),
			Name:      or(clean(wanted, 40), clean(hostname, 40), "Machine"),
			OS:        clean(osName, 20),
			Hostname:  clean(hostname, 100),
			TokenHash: sha(token),
			PairedAt:  nowMs(),
			Timeline:  []TimelineEntry{},
		}
		m.state.Machines = append(m.state.Machines, x)
		m.store.Log("machine", "Added machine "+x.Name, map[string]any{"kind": "machineAdded", "machine": x.ID, "machineName": x.Name})
		m.store.Save()
		out = &PairResult{MachineID: x.ID, Name: x.Name, Token: token}
		return nil
	})
	return out, err
}

// MachineByToken finds the machine a token belongs to (nil if none).
func (m *Manager) MachineByToken(token string) *Machine {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.machineByToken(token)
}

func (m *Manager) machineByToken(token string) *Machine {
	if token == "" {
		return nil
	}
	h := sha(token)
	for _, x := range m.state.Machines {
		if x.TokenHash == h {
			return x
		}
	}
	return nil
}

// MachineLogin is what a machine should be signed in with: the account's access token and profile,
// never its refresh token. Creds is nil when the machine has no account or it is signed out.
type MachineLogin struct {
	Account      *LoginAccount   `json:"account"`
	Creds        *jsonx.Obj      `json:"creds"`
	OAuthAccount json.RawMessage `json:"oauthAccount,omitempty"`
	Hash         *string         `json:"hash"`
}

type LoginAccount struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Email string `json:"email,omitempty"`
}

func (m *Manager) machineLogin(x *Machine) MachineLogin {
	acc := m.store.ByID(x.ActiveID)
	if acc == nil {
		return MachineLogin{}
	}
	who := &LoginAccount{ID: acc.ID, Name: m.name(acc), Email: acc.Email}
	o := acc.Creds.oauth()
	if acc.AuthError != "" || o == nil || o.AccessToken == "" {
		return MachineLogin{Account: who}
	}
	creds := &jsonx.Obj{}
	creds.SetValue("claudeAiOauth", o.WithoutRefresh())
	h := claude.TokenHash(o.AccessToken)
	oa := acc.OAuthAccount
	if len(oa) == 0 {
		oa = json.RawMessage("null")
	}
	return MachineLogin{Account: who, Creds: creds, OAuthAccount: oa, Hash: &h}
}

// MachineLoginFor is machineLogin for a machine looked up by token; ok is false if it was removed.
func (m *Manager) MachineLoginFor(token string) (MachineLogin, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	x := m.machineByToken(token)
	if x == nil {
		return MachineLogin{}, false
	}
	return m.machineLogin(x), true
}

// adoptForeign handles a login on that machine the hub didn't put there (an existing login when the
// agent starts, or `claude /login` run there): the machine now uses that account, saved here if
// it's new.
func (m *Manager) adoptForeign(x *Machine, o *OAuth) {
	if o == nil || o.AccessToken == "" {
		return
	}
	if seen, ok := m.foreignSeen[x.ID]; ok && seen.token == o.AccessToken && nowMs()-seen.at < minute {
		return // asked recently
	}
	m.foreignSeen[x.ID] = struct {
		token string
		at    int64
	}{o.AccessToken, nowMs()}
	var p Profile
	var err error
	m.unlocked(func() { p, err = m.api.FetchProfile(o.AccessToken) })
	if err != nil {
		log.Printf("could not identify the login on %s: %v", x.Name, err)
		return
	}
	m.withOp(func() error {
		acc := m.accountByKey(accountKey(p))
		if acc == nil {
			if o.RefreshToken == "" {
				return nil // can't be kept alive here; leave it alone
			}
			acc = m.upsertAccount(&Creds{OAuth: o}, p, "", x.ID)
			m.pollSoon(acc)
		} else if acc.AuthError != "" && o.RefreshToken != "" {
			acc.Creds = &Creds{OAuth: o} // the hub's copy was signed out; this one works
			acc.AuthError = ""
			acc.NextUsageAt = 0
			m.store.Log("account", fmt.Sprintf("Signed in again to %s on %s", m.name(acc), x.Name), map[string]any{"kind": "relogin", "id": acc.ID, "name": m.name(acc), "machine": x.ID, "machineName": x.Name})
		}
		if string(x.ActiveID) != acc.ID {
			if x.ActiveID != "" {
				m.store.Log("live", fmt.Sprintf("%s was signed in to %s outside the app", x.Name, m.name(acc)), map[string]any{"kind": "external", "id": acc.ID, "name": m.name(acc), "machine": x.ID, "machineName": x.Name})
			}
			m.setMachineAccount(x, NullStr(acc.ID))
		}
		delete(m.foreignSeen, x.ID)
		m.store.Save()
		return nil
	})
}

func validSlots(v any) []Slot {
	list, _ := v.([]any)
	out := []Slot{}
	if len(list) > 2000 {
		list = list[:2000]
	}
	count := func(v any) (int64, bool) {
		n, ok := v.(float64)
		if !ok || !(n >= 0 && n < 1e12) {
			return 0, false
		}
		return int64(math.Round(n)), true
	}
	for _, item := range list {
		pair, _ := item.([]any)
		if len(pair) < 2 {
			continue
		}
		t, ok := pair[0].(float64)
		row, isObj := pair[1].(map[string]any)
		if !ok || math.IsInf(t, 0) || math.IsNaN(t) || !isObj {
			continue
		}
		keys := make([]string, 0, len(row))
		for k := range row {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if len(keys) > 20 {
			keys = keys[:20]
		}
		s := Slot{T: int64(t), Usage: map[string]claude.Usage{}, Old: map[string]int64{}}
		for _, k := range keys {
			model := clean(k, 100)
			switch v := row[k].(type) {
			case float64: // agents before the split send input + output + cache writes
				if n, ok := count(v); ok && n > 0 {
					s.Old[model] = n
				}
			case []any: // claude.Usage
				var u claude.Usage
				valid := len(v) == len(u)
				for i := 0; valid && i < len(u); i++ {
					u[i], valid = count(v[i])
				}
				if valid && !u.IsZero() {
					s.Usage[model] = u
				}
			}
		}
		out = append(out, s)
	}
	return out
}

// SyncResult is the answer to an agent's check-in.
type SyncResult struct {
	MachineLogin
	Machine struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"machine"`
	AckSeq int64 `json:"ackSeq"`
}

func (r SyncResult) MarshalJSON() ([]byte, error) {
	o := jsonx.ObjOf(
		"account", r.Account,
		"creds", r.Creds,
		"hash", r.Hash,
		"machine", r.Machine,
		"ackSeq", r.AckSeq,
	)
	if len(r.OAuthAccount) > 0 {
		o.Set("oauthAccount", r.OAuthAccount)
	}
	return o.MarshalJSON()
}

// AgentSync is one check-in from a machine's agent (the request body). It returns the login the
// machine should have; ok is false if the token belongs to no machine.
func (m *Manager) AgentSync(token string, body []byte) (res *SyncResult, ok bool, err error) {
	b := map[string]any{}
	var foreign struct {
		Foreign *struct {
			OAuth *OAuth `json:"claudeAiOauth"`
		} `json:"foreign"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &b); err != nil {
			return nil, true, err
		}
		_ = json.Unmarshal(body, &foreign)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	x := m.machineByToken(token)
	if x == nil {
		return nil, false, nil
	}
	var o *OAuth
	if foreign.Foreign != nil {
		o = foreign.Foreign.OAuth
	}
	return m.agentSync(x, b, o), true, nil
}

func (m *Manager) agentSync(x *Machine, b map[string]any, foreign *OAuth) *SyncResult {
	x.LastSeen = nowMs()
	if s := jsVal(b["os"]); jsonx.Truthy(b["os"]) {
		x.OS = clean(s, 20)
	}
	if s := jsVal(b["hostname"]); jsonx.Truthy(b["hostname"]) {
		x.Hostname = clean(s, 100)
	}
	x.AgentVersion = clean(strOrEmpty(b["agentVersion"]), 20)
	x.ClaudeVersion = clean(strOrEmpty(b["claudeVersion"]), 40)
	x.Warnings = []string{}
	if ws, ok := b["warnings"].([]any); ok {
		for i, w := range ws {
			if i >= 10 {
				break
			}
			x.Warnings = append(x.Warnings, clean(strOrEmpty(w), 300))
		}
	}
	signedIn := jsonx.Str(b["live"]) != "none"
	x.SignedIn = &signedIn
	if foreign != nil {
		m.adoptForeign(x, foreign)
	}
	if t, ok := b["tokens"].(map[string]any); ok {
		seq, isNum := t["seq"].(float64)
		if isNum && seq == math.Trunc(seq) && int64(seq) > x.TokenSeq {
			slots := validSlots(t["slots"])
			tl := append([]TimelineEntry(nil), x.Timeline...)
			m.remoteTokens(x.ID, slots, func(ts int64) string { return findAt(tl, ts) })
			x.TokenSeq = int64(seq)
		}
	}
	if acc := m.store.ByID(x.ActiveID); acc != nil && acc.AuthError == "" {
		m.validToken(acc)
	}
	m.store.Save()
	r := &SyncResult{MachineLogin: m.machineLogin(x), AckSeq: x.TokenSeq}
	r.Machine.ID, r.Machine.Name = x.ID, x.Name
	return r
}

// strOrEmpty is String(v ?? "") for decoded JSON.
func strOrEmpty(v any) string {
	if v == nil {
		return ""
	}
	return jsVal(v)
}

func (m *Manager) RenameMachine(id, newName string) error {
	return m.locked(func() error {
		return m.withOp(func() error {
			if id == LocalMachine {
				m.state.LocalName = clean(newName, 40)
			} else {
				x := m.machineOf(id)
				if x == nil {
					return appErr("Unknown machine")
				}
				x.Name = or(clean(newName, 40), x.Hostname, x.Name)
			}
			m.store.Save()
			return nil
		})
	})
}

// RemoveMachine forgets a machine: its agent is locked out. Its current login keeps working there
// until it expires.
func (m *Manager) RemoveMachine(id string) error {
	return m.locked(func() error {
		return m.withOp(func() error {
			x := m.machineOf(id)
			if x == nil {
				return appErr("Unknown machine")
			}
			var keep []*Machine
			for _, y := range m.state.Machines {
				if y != x {
					keep = append(keep, y)
				}
			}
			m.state.Machines = append([]*Machine{}, keep...)
			m.store.Log("machine", "Removed machine "+x.Name, map[string]any{"kind": "machineRemoved", "machine": x.ID, "machineName": x.Name})
			m.store.Save()
			return nil
		})
	})
}

// ---------- small edits ----------

// AccountPatch is a partial account update; nil fields are left alone.
type AccountPatch struct {
	ID             string
	Label          *string
	Excluded       *bool
	Warmup         *bool
	Threshold      *float64
	ResetThreshold bool // back to the global threshold
}

func (m *Manager) UpdateAccount(p AccountPatch) error {
	return m.locked(func() error {
		return m.withOp(func() error {
			a := m.store.ByID(NullStr(p.ID))
			if a == nil {
				return appErr("Unknown account")
			}
			if p.Label != nil {
				a.Label = truncate(strings.TrimSpace(*p.Label), 60)
			}
			if p.Excluded != nil {
				a.Excluded = *p.Excluded
			}
			if p.ResetThreshold {
				a.Threshold = nil
			} else if p.Threshold != nil {
				t := math.Min(100, math.Max(10, math.Round(*p.Threshold)))
				a.Threshold = &t
			}
			if p.ResetThreshold || p.Threshold != nil {
				m.tickSoon()
			}
			if p.Warmup != nil {
				a.Warmup = *p.Warmup
				// Turning it on for one account while the feature is off means "just the chosen ones".
				if *p.Warmup && m.state.Settings.Warmup == "off" {
					m.state.Settings.Warmup = "some"
				}
				m.tickSoon()
			}
			m.store.Save()
			return nil
		})
	})
}

func (m *Manager) Reorder(ids []string) error {
	return m.locked(func() error {
		return m.withOp(func() error {
			pos := map[string]int{}
			for i, id := range ids {
				pos[id] = i
			}
			at := func(a *Account) int {
				if p, ok := pos[a.ID]; ok {
					return p
				}
				return 1e9
			}
			sort.SliceStable(m.state.Accounts, func(i, j int) bool { return at(m.state.Accounts[i]) < at(m.state.Accounts[j]) })
			m.store.Save()
			return nil
		})
	})
}

// RemoveAccount forgets an account. Claude Code's current login is not touched.
func (m *Manager) RemoveAccount(id string) error {
	return m.locked(func() error {
		return m.withOp(func() error {
			a := m.store.ByID(NullStr(id))
			if a == nil {
				return appErr("Unknown account")
			}
			keep := []*Account{}
			for _, x := range m.state.Accounts {
				if x != a {
					keep = append(keep, x)
				}
			}
			m.state.Accounts = keep
			if string(m.state.ActiveID) == a.ID {
				m.state.ActiveID = ""
			}
			for _, x := range m.state.Machines {
				if string(x.ActiveID) == a.ID {
					m.setMachineAccount(x, "")
				}
			}
			m.store.Log("account", "Removed "+m.name(a), map[string]any{"kind": "removed", "id": a.ID, "name": m.name(a)})
			m.store.Save()
			return nil
		})
	})
}

// RefreshUsage checks usage now (one account, or all with id ""), then auto-switches if needed.
func (m *Manager) RefreshUsage(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []*Account
	if id != "" {
		if a := m.store.ByID(NullStr(id)); a != nil {
			list = []*Account{a}
		}
	} else {
		list = append(list, m.state.Accounts...)
	}
	for _, a := range list {
		a.NextUsageAt = 0
		m.pollUsage(a, false)
	}
	m.maybeAutoSwitch()
}

// SettingsPatch is a partial settings update; nil fields are left alone.
type SettingsPatch struct {
	AutoSwitch    *bool
	Threshold     *float64
	Strategy      *string
	Watch         map[string]bool
	PollActiveSec *float64
	PollIdleSec   *float64
	Warmup        *string
}

func (m *Manager) UpdateSettings(p SettingsPatch) error {
	return m.locked(func() error {
		return m.withOp(func() error {
			s := &m.state.Settings
			if p.AutoSwitch != nil {
				s.AutoSwitch = *p.AutoSwitch
			}
			if p.Threshold != nil {
				s.Threshold = math.Min(100, math.Max(10, math.Round(*p.Threshold)))
			}
			if p.Strategy != nil && (*p.Strategy == "lowest" || *p.Strategy == "priority") {
				s.Strategy = *p.Strategy
			}
			for k, v := range p.Watch {
				switch k {
				case "session":
					s.Watch.Session = v
				case "weekly":
					s.Watch.Weekly = v
				case "scoped":
					s.Watch.Scoped = v
				}
			}
			if p.PollActiveSec != nil {
				s.PollActiveSec = math.Min(1800, math.Max(60, math.Round(*p.PollActiveSec)))
			}
			if p.PollIdleSec != nil {
				s.PollIdleSec = math.Min(7200, math.Max(120, math.Round(*p.PollIdleSec)))
			}
			if p.Warmup != nil && (*p.Warmup == "off" || *p.Warmup == "all" || *p.Warmup == "some") {
				s.Warmup = *p.Warmup
			}
			m.store.Save()
			m.tickSoon()
			return nil
		})
	})
}

// ---------- background loop ----------

func (m *Manager) tickSoon() {
	if m.noDelayedTicks {
		return
	}
	m.bg.Add(1)
	time.AfterFunc(100*time.Millisecond, func() {
		defer m.bg.Done()
		m.Tick()
	})
}

// Tick is the background check: follow the live login, poll usage that's due, keep logins alive,
// auto-switch, auto-start windows.
func (m *Manager) Tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ticking {
		return
	}
	m.ticking = true
	defer func() {
		m.ticking = false
		if r := recover(); r != nil {
			log.Printf("background check failed: %v", r)
		}
	}()
	m.withOp(func() error { m.syncLive(); return nil })
	active := m.store.ByID(m.state.ActiveID)
	if active != nil && nowMs() >= active.NextUsageAt {
		m.pollUsage(active, false)
	}
	for _, a := range append([]*Account(nil), m.state.Accounts...) {
		if a != active && a.AuthError == "" && nowMs() >= a.NextUsageAt {
			m.pollUsage(a, false)
		}
	}
	// Keep idle logins alive even if usage checks fail: refresh when the refresh token has a week left.
	for _, a := range append([]*Account(nil), m.state.Accounts...) {
		o := a.Creds.oauth()
		if a.ID != string(m.state.ActiveID) && a.AuthError == "" && o != nil && o.RefreshTokenExpiresAt != 0 && o.RefreshTokenExpiresAt-nowMs() < 7*24*60*minute {
			m.refreshAccount(a)
		}
	}
	// Other machines can't refresh their logins, so keep every account they use ahead of expiry.
	for _, a := range append([]*Account(nil), m.state.Accounts...) {
		if m.usedRemotely(a) && a.AuthError == "" {
			m.validToken(a)
		}
	}
	m.maybeAutoSwitch()
	m.maybeWarmup()
	if nowMs()-m.healthAt > minute {
		m.refreshHealth()
	}
	m.store.Save()
}

func (m *Manager) refreshHealth() {
	var w []string
	m.unlocked(func() { w = m.checkHealth() })
	m.health, m.healthAt = w, nowMs()
}

// Start follows the live login and, on the first run, saves whatever Claude Code is signed in with.
func (m *Manager) Start() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.withOp(func() error { m.syncLive(); return nil })
	if len(m.state.Accounts) == 0 && m.state.LiveUnknown != nil {
		if _, err := m.importLive(""); err != nil {
			log.Printf("could not save the current login: %v", err)
		}
	}
	m.refreshHealth()
	m.store.Save()
}

// Save writes the state file (on shutdown).
func (m *Manager) Save() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store.Save()
}

// WaitBackground waits for background work started by operations (usage checks, delayed ticks).
func (m *Manager) WaitBackground() { m.bg.Wait() }

// Idle waits for running operations to finish.
func (m *Manager) Idle() {
	m.op.Lock()
	m.op.Unlock()
}

// Timeline is a copy of this machine's account timeline, for token attribution.
func (m *Manager) Timeline() []TimelineEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]TimelineEntry(nil), m.state.Timeline...)
}

// ---------- what the browser sees (never tokens) ----------

type publicMachine struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	OS            string   `json:"os"`
	Hostname      string   `json:"hostname,omitempty"`
	Local         bool     `json:"local"`
	ActiveID      NullStr  `json:"activeId"`
	Online        bool     `json:"online"`
	LastSeen      *int64   `json:"lastSeen,omitempty"`
	PairedAt      int64    `json:"pairedAt,omitempty"`
	SignedIn      *bool    `json:"signedIn"`
	AgentVersion  *string  `json:"agentVersion"`
	ClaudeVersion *string  `json:"claudeVersion"`
	Warnings      []string `json:"warnings"`
}

type publicAccount struct {
	ID                 string   `json:"id"`
	ColorIdx           *int     `json:"colorIdx"`
	Label              string   `json:"label"`
	Email              string   `json:"email,omitempty"`
	DisplayName        string   `json:"displayName,omitempty"`
	OrgName            string   `json:"orgName,omitempty"`
	OrgType            string   `json:"orgType,omitempty"`
	Plan               string   `json:"plan,omitempty"`
	RateLimitTier      string   `json:"rateLimitTier,omitempty"`
	SubscriptionStatus string   `json:"subscriptionStatus,omitempty"`
	Excluded           bool     `json:"excluded"`
	AuthError          NullStr  `json:"authError"`
	UsageError         NullStr  `json:"usageError"`
	UsageAt            *int64   `json:"usageAt"`
	Meters             []Meter  `json:"meters"`
	LoadPct            *float64 `json:"loadPct"`
	Threshold          *float64 `json:"threshold"` // custom limit, if any
	Limit              float64  `json:"limit"`     // the limit that applies
	ExtraUsage         bool     `json:"extraUsage"`
	SessionIdle        *bool    `json:"sessionIdle"`
	Warmup             bool     `json:"warmup"`
	WarmupOn           bool     `json:"warmupOn"`
	LastWarmupAt       *int64   `json:"lastWarmupAt"`
	WarmupError        NullStr  `json:"warmupError"`
	RefreshExpiresAt   *int64   `json:"refreshExpiresAt"`
}

func nz(v int64) *int64 {
	if v == 0 {
		return nil
	}
	return &v
}

func (m *Manager) PublicState() map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.state
	blocked := int64(0)
	if m.signinBlock.until > nowMs() {
		blocked = m.signinBlock.until
	}
	signedIn := st.ActiveID != "" || st.LiveUnknown != nil
	machines := []any{jsonx.ObjOf("id", LocalMachine, "name", m.machineName(LocalMachine), "os", Platform(), "local", true, "activeId", st.ActiveID, "online", true, "signedIn", signedIn)}
	for _, x := range st.Machines {
		pm := publicMachine{ID: x.ID, Name: x.Name, OS: x.OS, Hostname: x.Hostname, ActiveID: x.ActiveID, Online: online(x), LastSeen: nz(x.LastSeen), PairedAt: x.PairedAt, SignedIn: x.SignedIn, Warnings: x.Warnings}
		if pm.Warnings == nil {
			pm.Warnings = []string{}
		}
		if x.AgentVersion != "" {
			pm.AgentVersion = &x.AgentVersion
		}
		if x.ClaudeVersion != "" {
			pm.ClaudeVersion = &x.ClaudeVersion
		}
		machines = append(machines, pm)
	}
	accounts := []publicAccount{}
	for _, a := range st.Accounts {
		var data json.RawMessage
		var usageAt *int64
		var idle *bool
		if a.Usage != nil {
			data = a.Usage.Data
			usageAt = &a.Usage.FetchedAt
			b := sessionIdle(data, nowMs())
			idle = &b
		}
		ms := meters(data)
		var rexp *int64
		if o := a.Creds.oauth(); o != nil {
			rexp = nz(o.RefreshTokenExpiresAt)
		}
		accounts = append(accounts, publicAccount{
			ID: a.ID, ColorIdx: a.ColorIdx, Label: a.Label, Email: a.Email, DisplayName: a.DisplayName, OrgName: a.OrgName,
			OrgType: a.OrgType, Plan: a.Plan, RateLimitTier: a.RateLimitTier, SubscriptionStatus: a.SubscriptionStatus,
			Excluded: a.Excluded, AuthError: a.AuthError, UsageError: a.UsageError, UsageAt: usageAt, Meters: ms,
			LoadPct: loadPct(ms, st.Settings.Watch), Threshold: a.Threshold, Limit: m.limitOf(a), ExtraUsage: extraUsageOn(data),
			SessionIdle: idle, Warmup: a.Warmup, WarmupOn: m.warmupWanted(a), LastWarmupAt: nz(a.LastWarmupAt),
			WarmupError: a.WarmupError, RefreshExpiresAt: rexp,
		})
	}
	events := st.Events
	if len(events) > 60 {
		events = events[:60]
	}
	health := m.health
	if health == nil {
		health = []string{}
	}
	return map[string]any{
		"now":                nowMs(),
		"settings":           st.Settings,
		"activeId":           st.ActiveID,
		"liveUnknown":        st.LiveUnknown,
		"signinBlockedUntil": blocked,
		"health":             health,
		"events":             events,
		// This machine first, then the ones running the agent. activeId: the account each one uses.
		"machines": machines,
		"accounts": accounts,
	}
}
