package hub_test

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub/fake"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

func writeJSON(t *testing.T, file string, v any) {
	t.Helper()
	if err := os.WriteFile(file, jsonx.MustMarshal(v), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, file string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

type env struct {
	dir, claudeDir, claudeJSON string
	api                        *fake.Anthropic
	store                      *hub.Store
	files                      *hub.ClaudeFiles
	m                          *hub.Manager
	tokens                     *hub.TokenIndex
	warmup                     hub.Warmup
}

// newEnv: Claude Code is signed in to account 1, and has an unrelated MCP token in the same file.
func newEnv(t *testing.T, warmup hub.Warmup) *env {
	t.Helper()
	e := &env{dir: t.TempDir(), warmup: warmup}
	e.claudeDir = filepath.Join(e.dir, "claude")
	os.Mkdir(e.claudeDir, 0o700)
	e.claudeJSON = filepath.Join(e.dir, "claude.json")
	writeJSON(t, filepath.Join(e.claudeDir, ".credentials.json"), map[string]any{"claudeAiOauth": fake.OAuth(1, 1), "mcpOAuth": map[string]any{"server": "keep-me"}})
	writeJSON(t, e.claudeJSON, map[string]any{"projects": map[string]any{"keep": true}, "oauthAccount": map[string]any{"accountUuid": "acct-1", "organizationUuid": "org-1"}})
	e.api = fake.New()
	e.api.Own("at-1-1", 1)
	e.store = hub.OpenStore(filepath.Join(e.dir, "state.json"))
	e.files = hub.NewClaudeFiles(e.claudeDir, e.claudeJSON, filepath.Join(e.dir, "backups"))
	e.tokens = hub.OpenTokenIndex(filepath.Join(e.dir, "projects"), filepath.Join(e.dir, "tokens.json"))
	e.m = hub.NewManager(hub.ManagerOptions{
		Store:     e.store,
		Files:     e.files,
		Anthropic: e.api,
		Warmup:    warmup,
		RemoteTokens: func(mid string, slots []hub.Slot, accountAt func(int64) string) {
			e.tokens.AddRemote(mid, slots, accountAt)
		},
	})
	e.m.NoDelayedTicks()
	t.Cleanup(e.m.WaitBackground)
	return e
}

func (e *env) state() *hub.State { e.m.WaitBackground(); return e.store.State }

func (e *env) creds(t *testing.T) map[string]any { return readJSON(t, e.files.CredsFile) }

func (e *env) addAccount(t *testing.T, n int) string {
	t.Helper()
	e.api.NextAccount = n
	u, _ := url.Parse(e.m.StartLogin("", "")["url"].(string))
	res, err := e.m.FinishLogin("code#" + u.Query().Get("state"))
	if err != nil {
		t.Fatal(err)
	}
	e.m.WaitBackground()
	return res["id"].(string)
}

func (e *env) pair(t *testing.T, name string) *hub.PairResult {
	t.Helper()
	code := e.m.CreatePairCode()["code"].(string)
	p, err := e.m.PairMachine(code, name, "darwin", "laptop.local")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *env) sync(t *testing.T, token string, body any) *hub.SyncResult {
	t.Helper()
	res, found, err := e.m.AgentSync(token, jsonx.MustMarshal(body))
	if err != nil || !found {
		t.Fatalf("sync failed: found=%v err=%v", found, err)
	}
	e.m.WaitBackground()
	return res
}

func (e *env) acc(id string) *hub.Account { return e.store.ByID(hub.NullStr(id)) }

func eq[T comparable](t *testing.T, got, want T, msg ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v %v", got, want, msg)
	}
}

func jsonEq(t *testing.T, got, want any, msg ...any) {
	t.Helper()
	g, w := string(jsonx.MustMarshal(got)), string(jsonx.MustMarshal(want))
	var gv, wv any
	json.Unmarshal([]byte(g), &gv)
	json.Unmarshal([]byte(w), &wv)
	if string(jsonx.MustMarshal(gv)) != string(jsonx.MustMarshal(wv)) {
		t.Fatalf("got  %s\nwant %s %v", g, w, msg)
	}
}

func lastEvent(s *hub.State) hub.Event { return s.Events[0] }
