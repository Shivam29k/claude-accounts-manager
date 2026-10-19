package hub

// Warnings about anything that would make Claude Code bypass the subscription login, so that
// switching accounts wouldn't affect it (or it would bill API credits instead).

import (
	"path/filepath"

	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

var authEnv = []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}

// SettingsWarnings checks Claude Code's settings files and ~/.claude.json.
func SettingsWarnings(claudeDir, claudeJSON string) []string {
	var out []string
	for _, f := range []string{"settings.json", "settings.local.json"} {
		var s struct {
			APIKeyHelper any            `json:"apiKeyHelper"`
			Env          map[string]any `json:"env"`
		}
		if !jsonx.ReadJSON(filepath.Join(claudeDir, f), &s) {
			continue
		}
		if jsonx.Truthy(s.APIKeyHelper) {
			out = append(out, f+" sets apiKeyHelper, which overrides the subscription login.")
		}
		for _, v := range authEnv {
			if jsonx.Truthy(s.Env[v]) {
				out = append(out, f+" sets "+v+", which overrides the subscription login.")
			}
		}
	}
	var cj struct {
		PrimaryAPIKey any `json:"primaryApiKey"`
	}
	if jsonx.ReadJSON(claudeJSON, &cj) && jsonx.Truthy(cj.PrimaryAPIKey) {
		out = append(out, ".claude.json holds an API-key login (primaryApiKey); Claude Code may use it instead of a subscription.")
	}
	return out
}

// CheckHealth also looks at running Claude processes of this user (Linux only). ignore: Claude
// processes this app started itself (they set CLAUDE_CODE_OAUTH_TOKEN on purpose).
func CheckHealth(claudeDir, claudeJSON string, ignore func(pid int) bool) []string {
	out := processWarnings(ignore)
	return append(out, SettingsWarnings(claudeDir, claudeJSON)...)
}
