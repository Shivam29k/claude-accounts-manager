package hub_test

import (
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub/fake"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

func TestMeters(t *testing.T) {
	ms := hub.Meters(jsonx.MustMarshal(map[string]any{
		"five_hour": map[string]any{"utilization": 40, "resets_at": "x"},
		"seven_day": map[string]any{"utilization": 10, "resets_at": "y"},
		"limits": []any{
			map[string]any{"kind": "session", "group": "session", "percent": 40, "is_active": true}, // same as five_hour
			map[string]any{"kind": "weekly_scoped", "group": "weekly", "percent": 70, "scope": map[string]any{"model": map[string]any{"display_name": "Opus"}}, "is_active": true},
			map[string]any{"kind": "weekly_scoped", "group": "weekly", "percent": 0, "scope": map[string]any{"model": map[string]any{"display_name": "Fable"}}, "is_active": false},
		},
	}))
	var got [][3]any
	for _, m := range ms {
		got = append(got, [3]any{m.Label, m.Cat, m.Active})
	}
	jsonEq(t, got, [][3]any{
		{"Session (5 hours)", "session", true},
		{"Weekly, all models", "weekly", true},
		{"Weekly, Opus", "scoped", true},
		{"Weekly, Fable", "scoped", false},
	})
	eq(t, *hub.LoadPct(ms, hub.Watch{Session: true, Weekly: true, Scoped: true}), 70)
	eq(t, *hub.LoadPct(ms, hub.Watch{Session: true, Weekly: true}), 40)
	eq(t, hub.LoadPct(nil, hub.Watch{Session: true}) == nil, true)
	eq(t, hub.ExtraUsageOn([]byte(`{"extra_usage":{"is_enabled":true}}`)), true)
}

func TestSessionIdle(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC).UnixMilli()
	iso := func(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano) }
	eq(t, hub.SessionIdle([]byte(`{"five_hour":null}`), now), true)
	eq(t, hub.SessionIdle([]byte(`{}`), now), true)
	eq(t, hub.SessionIdle([]byte(`{"five_hour":{"utilization":0,"resets_at":null}}`), now), true)
	eq(t, hub.SessionIdle(jsonx.MustMarshal(map[string]any{"five_hour": map[string]any{"utilization": 40, "resets_at": iso(now - 1000)}}), now), true)
	eq(t, hub.SessionIdle(jsonx.MustMarshal(map[string]any{"five_hour": map[string]any{"utilization": 0, "resets_at": iso(now + 3600_000)}}), now), false)
}

func TestAuthorizeURL(t *testing.T) {
	u, err := url.Parse(hub.BuildAuthorizeURL("c", "s", "a@b.c"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	eq(t, u.Scheme+"://"+u.Host+u.Path, hub.OAuthAuthorizeURL)
	eq(t, q.Get("client_id"), hub.OAuthClientID)
	eq(t, q.Get("code_challenge_method"), "S256")
	eq(t, q.Get("state"), "s")
	eq(t, q.Get("login_hint"), "a@b.c")
	eq(t, q.Get("redirect_uri"), hub.OAuthRedirectURI)
	eq(t, q.Get("scope"), "org:create_api_key user:profile user:inference user:sessions:claude_code user:mcp_servers user:file_upload user:plugins")
}

func TestPastedCodes(t *testing.T) {
	for _, c := range [][3]string{
		{"abc#xyz", "abc", "xyz"},
		{"  abc \n", "abc", ""},
		{"https://platform.claude.com/oauth/code/callback?code=abc&state=xyz", "abc", "xyz"},
	} {
		code, state := hub.ParsePastedCode(c[0])
		eq(t, code, c[1])
		eq(t, state, c[2])
	}
}

func TestTokenResponseShape(t *testing.T) {
	at := int64(1_000_000)
	scope := "x y"
	o := hub.OAuthFromTokenResponse(hub.TokenResponse{AccessToken: "a", RefreshToken: "r", ExpiresIn: 60, Scope: &scope}, nil, fake.Profile(1), at)
	jsonEq(t, o, map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": at + 60_000, "scopes": []string{"x", "y"}, "subscriptionType": "max", "rateLimitTier": "default_claude_max_5x"})
	// A refresh answer without a new refresh token keeps the old one.
	eq(t, hub.OAuthFromTokenResponse(hub.TokenResponse{AccessToken: "b"}, o, nil, at).RefreshToken, "r")
	eq(t, hub.ProfileSummary(fake.Profile(3)).Key, "acct-3:org-3")
}

func TestSwitchRewritesOnlyAccountPart(t *testing.T) {
	dir := t.TempDir()
	files := hub.NewClaudeFiles(dir, filepath.Join(dir, "claude.json"), filepath.Join(dir, "b"))
	writeJSON(t, files.CredsFile, map[string]any{"claudeAiOauth": map[string]any{"accessToken": "old"}, "trustedDeviceToken": "old-device", "mcpOAuth": map[string]any{"srv": "keep"}})
	live := files.ReadLive()
	jsonEq(t, claude.AccountPart(live.Raw), map[string]any{"claudeAiOauth": map[string]any{"accessToken": "old"}, "trustedDeviceToken": "old-device"})
	if err := files.WriteAccount(hub.CredsFromObj(jsonx.ObjOf("claudeAiOauth", map[string]any{"accessToken": "new"}))); err != nil {
		t.Fatal(err)
	}
	got := readJSON(t, files.CredsFile)
	eq(t, len(got), 2)
	jsonEq(t, got["mcpOAuth"], map[string]any{"srv": "keep"})
	eq(t, got["claudeAiOauth"].(map[string]any)["accessToken"], "new")
	_, hasDevice := got["trustedDeviceToken"]
	eq(t, hasDevice, false)
	st, _ := os.Stat(files.CredsFile)
	eq(t, st.Mode().Perm(), os.FileMode(0o600))

	cj := filepath.Join(dir, "claude.json")
	os.WriteFile(cj, []byte(`{"projects":{"a":1},"oauthAccount":{"accountUuid":"x","organizationUuid":"y"}}`), 0o644)
	eq(t, files.SetOauthAccount([]byte(`{"accountUuid":"x","organizationUuid":"y"}`)), false)
	eq(t, files.SetOauthAccount([]byte(`{"accountUuid":"z","organizationUuid":"y"}`)), true)
	b, _ := os.ReadFile(cj)
	eq(t, string(jsonx.Compact(b)), `{"projects":{"a":1},"oauthAccount":{"accountUuid":"z","organizationUuid":"y"}}`, "key order and other keys kept")
	st, _ = os.Stat(cj)
	eq(t, st.Mode().Perm(), os.FileMode(0o644), "file mode kept")
}

func TestStore(t *testing.T) {
	file := filepath.Join(t.TempDir(), "state.json")
	writeJSON(t, file, map[string]any{
		"settings": map[string]any{"threshold": 80},
		"accounts": []any{map[string]any{"id": "a", "colorIdx": 1}, map[string]any{"id": "b"}},
		"timeline": []any{map[string]any{"ts": 100, "id": "a"}, map[string]any{"ts": 200, "id": nil}, map[string]any{"ts": 300, "id": "b"}},
	})
	s := hub.OpenStore(file)
	eq(t, s.State.Settings.Threshold, 80)
	eq(t, s.State.Settings.AutoSwitch, true)
	eq(t, s.State.Settings.Watch.Scoped, true)
	eq(t, *s.ByID("b").ColorIdx, 0) // lowest colour not taken
	eq(t, s.AccountAt(50), "other")
	eq(t, s.AccountAt(150), "a")
	eq(t, s.AccountAt(250), "other")
	eq(t, s.AccountAt(1e9), "b")
}

func TestConfig(t *testing.T) {
	envs := map[string]string{"CLAUDE_CONFIG_DIR": "/x/claude", "CAM_PORT": "9000", "CAM_ALLOWED_LOGINS": "A@b.c, d@e.f", "PATH": ""}
	c := hub.LoadConfig(func(k string) string { return envs[k] })
	eq(t, c.ClaudeDir, "/x/claude")
	eq(t, c.ClaudeJSON, "/x/claude/.claude.json")
	eq(t, c.Port, 9000)
	jsonEq(t, c.AllowedLogins, []string{"a@b.c", "d@e.f"})
}

func TestUnknownOAuthKeysSurvive(t *testing.T) {
	c := hub.CredsFromObj(jsonx.ObjOf("claudeAiOauth", map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": 5, "futureField": map[string]any{"x": 1}}, "trustedDeviceToken", "d"))
	jsonEq(t, c.OAuth.Extra(), []string{"futureField"})
	jsonEq(t, c, map[string]any{"claudeAiOauth": map[string]any{"accessToken": "a", "refreshToken": "r", "expiresAt": 5, "subscriptionType": nil, "rateLimitTier": nil, "futureField": map[string]any{"x": 1}}, "trustedDeviceToken": "d"})
	jsonEq(t, c.OAuth.WithoutRefresh(), map[string]any{"accessToken": "a", "expiresAt": 5, "subscriptionType": nil, "rateLimitTier": nil, "futureField": map[string]any{"x": 1}})
}
