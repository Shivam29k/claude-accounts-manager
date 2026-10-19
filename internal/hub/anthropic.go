package hub

// Talks to Anthropic the way the Claude Code CLI does: same OAuth client, endpoints, scopes and
// request headers. None of this is a documented public API; it mirrors Claude Code 2.1.x and may
// change with future Claude Code releases.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

const (
	oauthClientID     = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	oauthAuthorizeURL = "https://claude.com/cai/oauth/authorize"
	oauthTokenURL     = "https://platform.claude.com/v1/oauth/token"
	oauthRedirectURI  = "https://platform.claude.com/oauth/code/callback"
	apiBase           = "https://api.anthropic.com"
	oauthBeta         = "oauth-2025-04-20"
)

var (
	loginScopes   = []string{"org:create_api_key", "user:profile", "user:inference", "user:sessions:claude_code", "user:mcp_servers", "user:file_upload", "user:plugins"}
	refreshScopes = []string{"user:profile", "user:inference", "user:sessions:claude_code", "user:mcp_servers", "user:file_upload", "user:plugins"}
	planByOrgType = map[string]string{"claude_max": "max", "claude_pro": "pro", "claude_enterprise": "enterprise", "claude_team": "team"}
)

// Versions used in request headers, read from the installed CLI so they follow its updates.
// Claude Code calls the token endpoint through axios without a custom User-Agent, so those
// requests say "axios/<version>"; its other API calls say "claude-code/<version>".
type Versions struct{ CLI, Axios string }

var (
	semverRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	axiosRe  = regexp.MustCompile(`axios/(\d+\.\d+\.\d+)`)
)

func DetectClientVersions(claudeBin string) Versions {
	v := Versions{CLI: "2.1.302", Axios: "1.15.2"}
	real, err := filepath.EvalSymlinks(claudeBin)
	if err != nil {
		return v
	}
	if base := filepath.Base(real); semverRe.MatchString(base) {
		v.CLI = base // native installer: .../versions/2.1.302
	} else {
		var pkg struct{ Version string }
		if jsonx.ReadJSON(filepath.Join(filepath.Dir(real), "package.json"), &pkg) && pkg.Version != "" {
			v.CLI = pkg.Version // npm install
		}
	}
	f, err := os.Open(real)
	if err != nil {
		return v
	}
	defer f.Close()
	counts := map[string]int{}
	r := bufio.NewReaderSize(f, 4<<20)
	buf := make([]byte, 4<<20)
	var tail []byte
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			text := append(tail, buf[:n]...)
			for _, m := range axiosRe.FindAllSubmatch(text, -1) {
				counts[string(m[1])]++
			}
			tail = append([]byte(nil), text[max(0, len(text)-32):]...)
		}
		if err != nil {
			break
		}
	}
	best, bestN := "", 0
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if counts[k] > bestN {
			best, bestN = k, counts[k]
		}
	}
	if best != "" {
		v.Axios = best
	}
	return v
}

func buildAuthorizeURL(challenge, state, email string) string {
	q := []string{
		"code=true",
		"client_id=" + url.QueryEscape(oauthClientID),
		"response_type=code",
		"redirect_uri=" + url.QueryEscape(oauthRedirectURI),
		"scope=" + url.QueryEscape(strings.Join(loginScopes, " ")),
		"code_challenge=" + url.QueryEscape(challenge),
		"code_challenge_method=S256",
		"state=" + url.QueryEscape(state),
	}
	if email != "" {
		q = append(q, "login_hint="+url.QueryEscape(email))
	}
	return oauthAuthorizeURL + "?" + strings.Join(q, "&")
}

var spaceRe = regexp.MustCompile(`\s+`)

// parsePastedCode reads what Claude's callback page shows: "<code>#<state>", the bare code, or the
// whole URL.
func parsePastedCode(text string) (code, state string) {
	raw := strings.TrimSpace(text)
	if u, err := url.Parse(raw); err == nil && u.Scheme != "" && u.Host != "" {
		raw = u.Query().Get("code") + "#" + u.Query().Get("state")
	}
	parts := strings.SplitN(spaceRe.ReplaceAllString(raw, ""), "#", 3)
	code = parts[0]
	if len(parts) > 1 {
		state = parts[1]
	}
	return
}

// Profile is the answer of /api/oauth/profile, kept loose: fields are passed on as they come.
type Profile map[string]any

func (p Profile) account() map[string]any { m, _ := p["account"].(map[string]any); return m }
func (p Profile) org() map[string]any     { m, _ := p["organization"].(map[string]any); return m }
func (p Profile) Email() string           { return jsonx.Str(p.account()["email"]) }

func jsVal(v any) string {
	switch x := v.(type) {
	case nil:
		return "undefined"
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func accountKey(p Profile) string {
	return jsVal(p.account()["uuid"]) + ":" + jsVal(p.org()["uuid"])
}

func firstStr(vals ...any) string {
	for _, v := range vals {
		if s := jsonx.Str(v); s != "" {
			return s
		}
	}
	return ""
}

type profileInfo struct {
	Key, Email, DisplayName, OrgName, OrgType, Plan, RateLimitTier, SubscriptionStatus string
}

func profileSummary(p Profile) profileInfo {
	a, o := p.account(), p.org()
	ot := jsonx.Str(o["organization_type"])
	plan := planByOrgType[ot]
	if plan == "" {
		plan = ot
	}
	return profileInfo{
		Key:                accountKey(p),
		Email:              jsonx.Str(a["email"]),
		DisplayName:        firstStr(a["display_name"], a["full_name"]),
		OrgName:            jsonx.Str(o["name"]),
		OrgType:            ot,
		Plan:               plan,
		RateLimitTier:      jsonx.Str(o["rate_limit_tier"]),
		SubscriptionStatus: jsonx.Str(o["subscription_status"]),
	}
}

// undef turns a missing or null value into jsonx.Omit (JavaScript's "?? undefined").
func undef(v any) any {
	if v == nil {
		return jsonx.Omit
	}
	return v
}

// oauthAccountFromProfile is the shape Claude Code itself writes to ~/.claude.json "oauthAccount".
func oauthAccountFromProfile(p Profile, at int64) json.RawMessage {
	a, o := p.account(), p.org()
	if o == nil {
		o = map[string]any{}
	}
	acc := jsonx.ObjOf(
		"accountUuid", undef(a["uuid"]),
		"emailAddress", undef(a["email"]),
		"organizationUuid", undef(o["uuid"]),
		"hasExtraUsageEnabled", jsonx.Or(o["has_extra_usage_enabled"], false),
		"billingType", undef(o["billing_type"]),
		"accountCreatedAt", undef(a["created_at"]),
		"subscriptionCreatedAt", undef(o["subscription_created_at"]),
		"ccOnboardingFlags", jsonx.Or(o["cc_onboarding_flags"], map[string]any{}),
		"claudeCodeTrialEndsAt", o["claude_code_trial_ends_at"],
		"claudeCodeTrialDurationDays", o["claude_code_trial_duration_days"],
		"seatTier", o["seat_tier"],
		"profileFetchedAt", at,
	)
	for _, kv := range [][2]any{
		{"displayName", a["display_name"]},
		{"fullName", a["full_name"]},
		{"organizationName", o["name"]},
		{"organizationType", o["organization_type"]},
		{"organizationRateLimitTier", o["rate_limit_tier"]},
	} {
		if jsonx.Truthy(kv[1]) {
			acc.SetValue(kv[0].(string), kv[1])
		}
	}
	return jsonx.MustMarshal(acc)
}

// TokenResponse is the answer of the token endpoint.
type TokenResponse struct {
	AccessToken           string   `json:"access_token"`
	RefreshToken          string   `json:"refresh_token"`
	ExpiresIn             float64  `json:"expires_in"`
	RefreshTokenExpiresIn *float64 `json:"refresh_token_expires_in"`
	Scope                 *string  `json:"scope"`
}

// oauthFromTokenResponse builds the "claudeAiOauth" object Claude Code keeps.
func oauthFromTokenResponse(t TokenResponse, prev *OAuth, profile Profile, at int64) *OAuth {
	if prev == nil {
		prev = &OAuth{}
	}
	o := &OAuth{AccessToken: t.AccessToken, RefreshToken: t.RefreshToken}
	if o.RefreshToken == "" {
		o.RefreshToken = prev.RefreshToken
	}
	exp := t.ExpiresIn
	if exp == 0 {
		exp = 3600
	}
	o.ExpiresAt = at + int64(exp*1000)
	if t.RefreshTokenExpiresIn != nil {
		o.RefreshTokenExpiresAt = at + int64(*t.RefreshTokenExpiresIn*1000)
	} else {
		o.RefreshTokenExpiresAt = prev.RefreshTokenExpiresAt
	}
	switch {
	case t.Scope != nil:
		o.Scopes = []string{}
		for _, s := range strings.Split(*t.Scope, " ") {
			if s != "" {
				o.Scopes = append(o.Scopes, s)
			}
		}
	case prev.Scopes != nil:
		o.Scopes = prev.Scopes
	default:
		o.Scopes = refreshScopes
	}
	var org map[string]any
	if profile != nil {
		org = profile.org()
	}
	o.SubscriptionType = json.RawMessage("null")
	if plan, ok := planByOrgType[jsonx.Str(org["organization_type"])]; org != nil && ok {
		o.SubscriptionType = jsonx.MustMarshal(plan)
	} else if len(prev.SubscriptionType) > 0 && string(prev.SubscriptionType) != "null" {
		o.SubscriptionType = prev.SubscriptionType
	}
	o.RateLimitTier = json.RawMessage("null")
	if org != nil && org["rate_limit_tier"] != nil {
		o.RateLimitTier = jsonx.MustMarshal(org["rate_limit_tier"])
	} else if len(prev.RateLimitTier) > 0 && string(prev.RateLimitTier) != "null" {
		o.RateLimitTier = prev.RateLimitTier
	}
	return o
}

// OAuthError is a failed sign-in or refresh.
type OAuthError struct {
	Msg    string
	Status int
	Code   string // OAuth "error", e.g. invalid_grant
	Fatal  bool
}

func (e *OAuthError) Error() string { return e.Msg }

// UsageResult is the answer of /api/oauth/usage.
type UsageResult struct {
	Status     int
	Body       json.RawMessage // nil unless the answer was JSON other than null
	RetryAfter float64
}

// Anthropic is everything the manager asks Anthropic (a fake in tests).
type Anthropic interface {
	FetchProfile(token string) (Profile, error)
	FetchUsage(token string) (UsageResult, error)
	ExchangeCode(code, verifier, state string) (TokenResponse, error)
	Refresh(refreshToken string, scopes []string) (TokenResponse, error)
}

type anthropicClient struct {
	v    Versions
	http *http.Client
}

func NewAnthropic(v Versions) Anthropic {
	return &anthropicClient{v: v, http: &http.Client{}}
}

func (c *anthropicClient) getJSON(path, token string) (UsageResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", apiBase+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", oauthBeta)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-code/"+c.v.CLI)
	res, err := c.http.Do(req)
	if err != nil {
		return UsageResult{}, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	out := UsageResult{Status: res.StatusCode}
	if json.Valid(b) && string(bytes.TrimSpace(b)) != "null" {
		out.Body = b
	}
	out.RetryAfter, _ = strconv.ParseFloat(res.Header.Get("Retry-After"), 64)
	return out, nil
}

func (c *anthropicClient) FetchProfile(token string) (Profile, error) {
	r, err := c.getJSON("/api/oauth/profile", token)
	if err != nil {
		return nil, err
	}
	var p Profile
	_ = json.Unmarshal(r.Body, &p)
	if r.Status != 200 || p == nil || p.account() == nil {
		return nil, fmt.Errorf("profile request answered %d", r.Status)
	}
	return p, nil
}

func (c *anthropicClient) FetchUsage(token string) (UsageResult, error) {
	return c.getJSON("/api/oauth/usage", token)
}

// Same headers as the CLI's axios request (captured from Claude Code 2.1.302). Requests that look
// different have been reported to get 429s from this endpoint.
func (c *anthropicClient) tokenPost(payload any) (int, []byte, error) {
	data := jsonx.MustMarshal(payload)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "POST", oauthTokenURL, bytes.NewReader(data))
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "axios/"+c.v.Axios)
	req.Header.Set("Accept-Encoding", "gzip, compress, deflate, br")
	req.Close = true // one connection per request, so it says "Connection: close" like the CLI
	res, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	var body io.Reader = res.Body
	switch res.Header.Get("Content-Encoding") {
	case "gzip":
		if body, err = gzip.NewReader(res.Body); err != nil {
			return 0, nil, err
		}
	case "deflate": // zlib-wrapped, as Node's createInflate expects
		if zr, err := zlib.NewReader(res.Body); err == nil {
			body = zr
		} else {
			return 0, nil, err
		}
	case "br":
		body = brotli.NewReader(res.Body)
	}
	b, err := io.ReadAll(io.LimitReader(body, 4<<20))
	if err != nil {
		return 0, nil, err
	}
	return res.StatusCode, b, nil
}

func (c *anthropicClient) tokenRequest(payload any) (TokenResponse, error) {
	status, text, err := c.tokenPost(payload)
	if err != nil {
		return TokenResponse{}, err
	}
	var t TokenResponse
	var body map[string]any
	_ = json.Unmarshal(text, &body)
	_ = json.Unmarshal(text, &t)
	if status != 200 || t.AccessToken == "" {
		code := jsonx.Str(body["error"])
		if code == "" {
			code = jsonx.Str(jsonx.Path(body, "error", "type"))
		}
		detail := firstStr(body["error_description"], jsonx.Path(body, "error", "message"), code)
		if detail == "" {
			detail = "no access token"
		}
		msg := fmt.Sprintf("Sign-in failed (%d): %s", status, detail)
		if status == 429 {
			msg = "Claude is rate-limiting sign-ins from this machine"
		}
		return TokenResponse{}, &OAuthError{Msg: msg, Status: status, Code: code}
	}
	return t, nil
}

func (c *anthropicClient) ExchangeCode(code, verifier, state string) (TokenResponse, error) {
	return c.tokenRequest(jsonx.ObjOf(
		"grant_type", "authorization_code",
		"code", code,
		"redirect_uri", oauthRedirectURI,
		"client_id", oauthClientID,
		"code_verifier", verifier,
		"state", state,
	))
}

func (c *anthropicClient) Refresh(refreshToken string, scopes []string) (TokenResponse, error) {
	if len(scopes) == 0 {
		scopes = refreshScopes
	}
	return c.tokenRequest(jsonx.ObjOf(
		"grant_type", "refresh_token",
		"refresh_token", refreshToken,
		"client_id", oauthClientID,
		"scope", strings.Join(scopes, " "),
	))
}
