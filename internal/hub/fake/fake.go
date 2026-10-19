// Package fake is a stand-in for Anthropic in tests: who owns which token, and each account's usage.
package fake

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// Profile is the /api/oauth/profile answer for account n.
func Profile(n int) hub.Profile {
	return hub.Profile{
		"account": map[string]any{"uuid": fmt.Sprintf("acct-%d", n), "email": fmt.Sprintf("user%d@example.com", n), "display_name": fmt.Sprintf("User %d", n), "created_at": "2026-01-01T00:00:00Z"},
		"organization": map[string]any{"uuid": fmt.Sprintf("org-%d", n), "name": fmt.Sprintf("Org %d", n), "organization_type": "claude_max",
			"rate_limit_tier": "default_claude_max_5x", "billing_type": "stripe_subscription"},
	}
}

// OAuth is a claudeAiOauth object for account n, generation gen.
func OAuth(n, gen int) map[string]any {
	return map[string]any{
		"accessToken":      fmt.Sprintf("at-%d-%d", n, gen),
		"refreshToken":     fmt.Sprintf("rt-%d-%d", n, gen),
		"expiresAt":        time.Now().UnixMilli() + 8*3600_000,
		"scopes":           []string{"user:inference", "user:profile"},
		"subscriptionType": "max",
	}
}

// UsageAt is a usage answer with the 5-hour window at pct.
func UsageAt(pct float64) json.RawMessage {
	return jsonx.MustMarshal(map[string]any{
		"five_hour": map[string]any{"utilization": pct, "resets_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)},
		"seven_day": nil,
		"limits":    []any{},
	})
}

type Anthropic struct {
	mu             sync.Mutex
	owners         map[string]int // access token -> account number
	usage          map[int]json.RawMessage
	Exchanges      int
	Refreshes      int
	NextAccount    int // the account the next code exchange signs in to
	exchangeStatus int
	gen            int
}

func New() *Anthropic {
	return &Anthropic{owners: map[string]int{}, usage: map[int]json.RawMessage{}, NextAccount: 2, exchangeStatus: 200, gen: 100}
}

// Own says that access token belongs to account n.
func (a *Anthropic) Own(token string, n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.owners[token] = n
}

func (a *Anthropic) SetUsage(n int, body json.RawMessage) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.usage[n] = body
}

func (a *Anthropic) FailExchangeWith(status int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.exchangeStatus = status
}

func (a *Anthropic) tokensFor(n int) hub.TokenResponse {
	a.gen++
	at := fmt.Sprintf("at-%d-%d", n, a.gen)
	a.owners[at] = n
	scope := "user:inference user:profile"
	return hub.TokenResponse{AccessToken: at, RefreshToken: fmt.Sprintf("rt-%d-%d", n, a.gen), ExpiresIn: 3600, Scope: &scope}
}

func (a *Anthropic) FetchProfile(token string) (hub.Profile, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, ok := a.owners[token]
	if !ok {
		return nil, fmt.Errorf("profile request answered 401")
	}
	return Profile(n), nil
}

func (a *Anthropic) FetchUsage(token string) (hub.UsageResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n, ok := a.owners[token]
	if !ok {
		return hub.UsageResult{Status: 401}, nil
	}
	body := a.usage[n]
	if body == nil {
		body = UsageAt(0)
	}
	return hub.UsageResult{Status: 200, Body: body}, nil
}

func (a *Anthropic) ExchangeCode(code, verifier, state string) (hub.TokenResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Exchanges++
	if a.exchangeStatus != 200 {
		return hub.TokenResponse{}, &hub.OAuthError{Msg: "rate limited", Status: a.exchangeStatus}
	}
	return a.tokensFor(a.NextAccount), nil
}

func (a *Anthropic) Refresh(refreshToken string, scopes []string) (hub.TokenResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Refreshes++
	n, _ := strconv.Atoi(strings.Split(refreshToken, "-")[1])
	return a.tokensFor(n), nil
}
