package hub

import (
	"encoding/json"
	"log"
	"os"
	"sort"

	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// NullStr is a string that is null in JSON when empty (ids that may be "none").
type NullStr string

func (s NullStr) MarshalJSON() ([]byte, error) {
	if s == "" {
		return []byte("null"), nil
	}
	return jsonx.Marshal(string(s))
}

func (s *NullStr) UnmarshalJSON(b []byte) error {
	var v *string
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	*s = ""
	if v != nil {
		*s = NullStr(*v)
	}
	return nil
}

type Watch struct {
	Session bool `json:"session"`
	Weekly  bool `json:"weekly"`
	Scoped  bool `json:"scoped"`
}

func (w Watch) has(cat string) bool {
	switch cat {
	case "session":
		return w.Session
	case "weekly":
		return w.Weekly
	case "scoped":
		return w.Scoped
	}
	return false
}

type Settings struct {
	AutoSwitch    bool    `json:"autoSwitch"`
	Threshold     float64 `json:"threshold"` // switch away when the active account reaches this % on a watched limit
	Watch         Watch   `json:"watch"`
	Strategy      string  `json:"strategy"` // "lowest": account with the most room; "priority": next account in list order
	PollActiveSec float64 `json:"pollActiveSec"`
	PollIdleSec   float64 `json:"pollIdleSec"`
	CooldownSec   float64 `json:"cooldownSec"` // minimum time between two automatic switches
	Warmup        string  `json:"warmup"`      // auto-start idle 5-hour windows: "off", "all" accounts, or "some" (accounts with warmup: true)
}

func DefaultSettings() Settings {
	return Settings{
		AutoSwitch:    true,
		Threshold:     90,
		Watch:         Watch{true, true, true},
		Strategy:      "lowest",
		PollActiveSec: 120,
		PollIdleSec:   600,
		CooldownSec:   180,
		Warmup:        "off",
	}
}

// OAuth is the "claudeAiOauth" object Claude Code keeps in its credentials. Keys this app doesn't
// know are kept as they were.
type OAuth struct {
	AccessToken           string
	RefreshToken          string
	ExpiresAt             int64
	RefreshTokenExpiresAt int64
	Scopes                []string
	SubscriptionType      json.RawMessage
	RateLimitTier         json.RawMessage
	extra                 *jsonx.Obj
}

var oauthKnown = map[string]bool{"accessToken": true, "refreshToken": true, "expiresAt": true, "refreshTokenExpiresAt": true, "scopes": true, "subscriptionType": true, "rateLimitTier": true}

func (o OAuth) obj(withRefresh bool) *jsonx.Obj {
	out := &jsonx.Obj{}
	out.SetValue("accessToken", o.AccessToken)
	if withRefresh && o.RefreshToken != "" {
		out.SetValue("refreshToken", o.RefreshToken)
	}
	out.SetValue("expiresAt", o.ExpiresAt)
	if withRefresh && o.RefreshTokenExpiresAt != 0 {
		out.SetValue("refreshTokenExpiresAt", o.RefreshTokenExpiresAt)
	}
	if o.Scopes != nil {
		out.SetValue("scopes", o.Scopes)
	}
	out.Set("subscriptionType", rawOrNull(o.SubscriptionType))
	out.Set("rateLimitTier", rawOrNull(o.RateLimitTier))
	for _, k := range o.extra.Keys() {
		out.Set(k, o.extra.Get(k))
	}
	return out
}

// WithoutRefresh is the login other machines get: no refresh token.
func (o OAuth) WithoutRefresh() *jsonx.Obj { return o.obj(false) }

func (o OAuth) MarshalJSON() ([]byte, error) { return o.obj(true).MarshalJSON() }

func (o *OAuth) UnmarshalJSON(b []byte) error {
	src, err := jsonx.ParseObj(b)
	if err != nil {
		return err
	}
	*o = OAuth{extra: &jsonx.Obj{}}
	json.Unmarshal(src.Get("accessToken"), &o.AccessToken)
	json.Unmarshal(src.Get("refreshToken"), &o.RefreshToken)
	var n float64
	if json.Unmarshal(src.Get("expiresAt"), &n) == nil {
		o.ExpiresAt = int64(n)
	}
	n = 0
	if json.Unmarshal(src.Get("refreshTokenExpiresAt"), &n) == nil {
		o.RefreshTokenExpiresAt = int64(n)
	}
	json.Unmarshal(src.Get("scopes"), &o.Scopes)
	o.SubscriptionType = src.Get("subscriptionType")
	o.RateLimitTier = src.Get("rateLimitTier")
	for _, k := range src.Keys() {
		if !oauthKnown[k] {
			o.extra.Set(k, src.Get(k))
		}
	}
	return nil
}

func rawOrNull(r json.RawMessage) json.RawMessage {
	if len(r) == 0 {
		return json.RawMessage("null")
	}
	return r
}

// Creds is the account part of Claude Code's credentials (see claude.AccountKeys).
type Creds struct {
	OAuth *OAuth
	rest  *jsonx.Obj // trustedDeviceToken and the like, kept as they were
}

func (c Creds) Obj() *jsonx.Obj {
	out := &jsonx.Obj{}
	if c.OAuth != nil {
		out.SetValue("claudeAiOauth", c.OAuth)
	}
	for _, k := range c.rest.Keys() {
		out.Set(k, c.rest.Get(k))
	}
	return out
}

func (c Creds) MarshalJSON() ([]byte, error) { return c.Obj().MarshalJSON() }

func (c *Creds) UnmarshalJSON(b []byte) error {
	src, err := jsonx.ParseObj(b)
	if err != nil {
		return err
	}
	return c.fromObj(src)
}

func (c *Creds) fromObj(src *jsonx.Obj) error {
	*c = Creds{rest: &jsonx.Obj{}}
	for _, k := range src.Keys() {
		if k == "claudeAiOauth" {
			v := src.Get(k)
			if string(v) == "null" {
				continue
			}
			c.OAuth = &OAuth{}
			if err := json.Unmarshal(v, c.OAuth); err != nil {
				return err
			}
		} else {
			c.rest.Set(k, src.Get(k))
		}
	}
	return nil
}

// CredsFromObj reads the account part of a credentials object.
func CredsFromObj(o *jsonx.Obj) *Creds {
	c := &Creds{}
	if c.fromObj(o) != nil {
		return nil
	}
	return c
}

func (c *Creds) oauth() *OAuth {
	if c == nil {
		return nil
	}
	return c.OAuth
}

type Usage struct {
	Data      json.RawMessage `json:"data"`
	FetchedAt int64           `json:"fetchedAt"`
}

type Account struct {
	ID                 string          `json:"id"`
	Label              string          `json:"label"`
	Excluded           bool            `json:"excluded"`
	AddedAt            int64           `json:"addedAt,omitempty"`
	ColorIdx           *int            `json:"colorIdx,omitempty"`
	Key                string          `json:"key,omitempty"`
	Email              string          `json:"email,omitempty"`
	DisplayName        string          `json:"displayName"`
	OrgName            string          `json:"orgName"`
	OrgType            string          `json:"orgType"`
	Plan               string          `json:"plan"`
	RateLimitTier      string          `json:"rateLimitTier"`
	SubscriptionStatus string          `json:"subscriptionStatus"`
	OAuthAccount       json.RawMessage `json:"oauthAccount,omitempty"`
	ProfileAt          int64           `json:"profileAt,omitempty"`
	Creds              *Creds          `json:"creds,omitempty"`
	AuthError          NullStr         `json:"authError"`
	Usage              *Usage          `json:"usage,omitempty"`
	UsageError         NullStr         `json:"usageError"`
	NextUsageAt        int64           `json:"nextUsageAt"`
	Threshold          *float64        `json:"threshold,omitempty"` // own switch-away limit; nil: the global one
	Warmup             bool            `json:"warmup,omitempty"`
	LastWarmupAt       int64           `json:"lastWarmupAt,omitempty"`
	WarmupError        NullStr         `json:"warmupError"`
}

type TimelineEntry struct {
	Ts int64   `json:"ts"`
	ID NullStr `json:"id"`
}

type Event struct {
	Ts   int64          `json:"ts"`
	Type string         `json:"type"`
	Msg  string         `json:"msg"`
	Data map[string]any `json:"data,omitempty"`
}

type LiveUnknown struct {
	Email   string `json:"email"`
	OrgName string `json:"orgName"`
	Key     string `json:"key"`
}

type Pending struct {
	Verifier string `json:"verifier"`
	Label    string `json:"label"`
	At       int64  `json:"at"`
}

type PairCode struct {
	Hash string `json:"hash"`
	At   int64  `json:"at"`
}

// Machine is another machine running the agent.
type Machine struct {
	ID               string          `json:"id"`
	Name             string          `json:"name"`
	OS               string          `json:"os"`
	Hostname         string          `json:"hostname"`
	TokenHash        string          `json:"tokenHash"`
	PairedAt         int64           `json:"pairedAt"`
	LastSeen         int64           `json:"lastSeen"`
	ActiveID         NullStr         `json:"activeId"`
	Timeline         []TimelineEntry `json:"timeline"`
	TokenSeq         int64           `json:"tokenSeq"`
	LastAutoSwitchAt int64           `json:"lastAutoSwitchAt,omitempty"`
	AgentVersion     string          `json:"agentVersion,omitempty"`
	ClaudeVersion    string          `json:"claudeVersion,omitempty"`
	Warnings         []string        `json:"warnings,omitempty"`
	SignedIn         *bool           `json:"signedIn,omitempty"`
}

type State struct {
	Version          int                `json:"version"`
	Settings         Settings           `json:"settings"`
	Accounts         []*Account         `json:"accounts"`
	ActiveID         NullStr            `json:"activeId"`    // account whose login Claude Code is using
	LiveUnknown      *LiveUnknown       `json:"liveUnknown"` // set when Claude Code uses a login that isn't saved here
	Events           []Event            `json:"events"`
	LastAutoSwitchAt int64              `json:"lastAutoSwitchAt"`
	Timeline         []TimelineEntry    `json:"timeline"` // which account was live from when, for token attribution
	Pending          map[string]Pending `json:"pending"`  // sign-in links in flight: state -> verifier, label, at
	LocalName        string             `json:"localName"`
	Machines         []*Machine         `json:"machines"`
	PairCodes        []PairCode         `json:"pairCodes"` // one-time codes for adding a machine
}

const (
	maxEvents  = 200
	pendingTTL = 30 * minute
)

// Store is everything the app remembers, in one JSON file (mode 600: it holds OAuth tokens).
// It is not safe for concurrent use; the manager guards it.
type Store struct {
	State *State
	file  string
}

func OpenStore(file string) *Store {
	st := &State{Version: 1, Settings: DefaultSettings()}
	if b, err := os.ReadFile(file); err == nil {
		if err := json.Unmarshal(b, st); err != nil {
			log.Printf("could not read %s: %v", file, err)
		}
	}
	if st.Accounts == nil {
		st.Accounts = []*Account{}
	}
	if st.Events == nil {
		st.Events = []Event{}
	}
	if st.Timeline == nil {
		st.Timeline = []TimelineEntry{}
	}
	if st.Pending == nil {
		st.Pending = map[string]Pending{}
	}
	if st.Machines == nil {
		st.Machines = []*Machine{}
	}
	if st.PairCodes == nil {
		st.PairCodes = []PairCode{}
	}
	s := &Store{State: st, file: file}
	for _, a := range st.Accounts {
		s.assignColor(a)
	}
	return s
}

func (s *Store) Save() {
	st := s.State
	if n := len(st.Timeline); n == 0 || st.Timeline[n-1].ID != st.ActiveID {
		st.Timeline = append(st.Timeline, TimelineEntry{nowMs(), st.ActiveID})
	}
	if err := jsonx.WriteJSONAtomic(s.file, st, 0o600); err != nil {
		log.Printf("could not save %s: %v", s.file, err)
	}
}

func (s *Store) Log(typ, msg string, data map[string]any) {
	ev := Event{Ts: nowMs(), Type: typ, Msg: msg, Data: data}
	s.State.Events = append([]Event{ev}, s.State.Events...)
	if len(s.State.Events) > maxEvents {
		s.State.Events = s.State.Events[:maxEvents]
	}
	log.Printf("%s: %s", typ, msg)
}

func (s *Store) ByID(id NullStr) *Account {
	if id == "" {
		return nil
	}
	for _, a := range s.State.Accounts {
		if a.ID == string(id) {
			return a
		}
	}
	return nil
}

func nameOf(a *Account) string {
	switch {
	case a == nil:
		return "?"
	case a.Label != "":
		return a.Label
	case a.Email != "":
		return a.Email
	}
	return a.ID
}

func findAt(t []TimelineEntry, ts int64) string {
	i := sort.Search(len(t), func(i int) bool { return t[i].Ts > ts })
	if i == 0 || t[i-1].ID == "" {
		return "other"
	}
	return string(t[i-1].ID)
}

// AccountAt is the account that was live on this machine at ts ("other" before tracking began or
// while none was).
func (s *Store) AccountAt(ts int64) string { return findAt(s.State.Timeline, ts) }

// AccountAtOn is the same for another machine.
func (s *Store) AccountAtOn(machineID string, ts int64) string {
	for _, m := range s.State.Machines {
		if m.ID == machineID {
			return findAt(m.Timeline, ts)
		}
	}
	return "other"
}

// Each account keeps one chart colour for life: the lowest index not used by another.
func (s *Store) assignColor(a *Account) {
	if a.ColorIdx != nil {
		return
	}
	used := map[int]bool{}
	for _, x := range s.State.Accounts {
		if x.ColorIdx != nil {
			used[*x.ColorIdx] = true
		}
	}
	i := 0
	for used[i] {
		i++
	}
	a.ColorIdx = &i
}

func (s *Store) prunePending() {
	type kv struct {
		k string
		v Pending
	}
	var keep []kv
	for k, v := range s.State.Pending {
		if nowMs()-v.At < pendingTTL {
			keep = append(keep, kv{k, v})
		}
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].v.At > keep[j].v.At })
	if len(keep) > 8 {
		keep = keep[:8]
	}
	s.State.Pending = map[string]Pending{}
	for _, x := range keep {
		s.State.Pending[x.k] = x.v
	}
}

// FindAt is the account a timeline names for time ts ("other" if none).
func FindAt(t []TimelineEntry, ts int64) string { return findAt(t, ts) }
