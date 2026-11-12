package agent

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub"
	"github.com/Shivam29k/claude-accounts-manager/internal/hub/fake"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// The test binary doubles as a stand-in for macOS `security`, backed by a JSON file. Like the real
// one, `-i` cuts lines at 4 KB and echoes what it can't run to stderr (secrets included).
func TestMain(m *testing.M) {
	if db := os.Getenv("CAM_FAKE_SECURITY_DB"); db != "" {
		os.Exit(fakeSecurity(db, os.Args[1:]))
	}
	os.Exit(m.Run())
}

var tokenRe = regexp.MustCompile(`"[^"]*"|\S+`)

func fakeSecurity(db string, a []string) int {
	kc := map[string]string{}
	b, _ := os.ReadFile(db)
	json.Unmarshal(b, &kc)
	opt := func(args []string, f string) string {
		for i, x := range args {
			if x == f && i+1 < len(args) {
				return args[i+1]
			}
		}
		return ""
	}
	add := func(args []string) int {
		v, err := hex.DecodeString(opt(args, "-X"))
		if err != nil {
			return 1
		}
		kc[opt(args, "-s")] = string(v)
		os.WriteFile(db, jsonx.MustMarshal(kc), 0o600)
		return 0
	}
	switch {
	case len(a) > 0 && a[0] == "find-generic-password":
		v, ok := kc[opt(a, "-s")]
		if !ok {
			return 44
		}
		fmt.Println(v)
		return 0
	case len(a) > 0 && a[0] == "add-generic-password":
		return add(a)
	case len(a) > 0 && a[0] == "-i":
		in, _ := io.ReadAll(os.Stdin)
		line := strings.TrimSpace(string(in))
		if len(line) > 4096 {
			fmt.Fprintf(os.Stderr, "security: unknown command %q: returned 1\n", line[4096:])
			return 1
		}
		var args []string
		for _, t := range tokenRe.FindAllString(line, -1) {
			args = append(args, strings.Trim(t, `"`))
		}
		return add(args)
	}
	return 1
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

func eq[T comparable](t *testing.T, got, want T, msg ...any) {
	t.Helper()
	if got != want {
		t.Fatalf("got %v, want %v %v", got, want, msg)
	}
}

func jsonEq(t *testing.T, got, want any, msg ...any) {
	t.Helper()
	norm := func(v any) string { return string(jsonx.MustMarshal(jsonx.Decode(jsonx.MustMarshal(v)))) }
	if norm(got) != norm(want) {
		t.Fatalf("got  %s\nwant %s %v", norm(got), norm(want), msg)
	}
}

func TestKeychainNames(t *testing.T) {
	eq(t, KeychainService(""), "Claude Code-credentials")
	// Claude Code 2.1.x: "-" + the first 8 hex characters of sha256(CLAUDE_CONFIG_DIR), checked on a real Mac.
	eq(t, KeychainService("/Users/me/claude"), "Claude Code-credentials-41769e1b")
}

func TestKeychain(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "kc.json")
	os.WriteFile(db, []byte("{}"), 0o600)
	t.Setenv("CAM_FAKE_SECURITY_DB", db)
	self, _ := os.Executable()
	p := Paths{"", dir, filepath.Join(dir, ".claude.json")}
	store := NewCredStore("darwin", p, self)
	cur, err := store.Read()
	eq(t, cur == nil && err == nil, true, "no item yet")

	// An existing login with lots of MCP tokens: well past security's 4 KB line limit.
	mcp := &jsonx.Obj{}
	for i := 0; i < 30; i++ {
		mcp.SetValue(fmt.Sprintf("server-%d", i), map[string]any{"accessToken": fmt.Sprintf("mcp-secret-%d-%s", i, strings.Repeat("x", 60))})
	}
	if err := store.Write(jsonx.ObjOf("claudeAiOauth", fake.OAuth(1, 1), "mcpOAuth", mcp)); err != nil {
		t.Fatal(err)
	}
	if err := WriteLogin(store, json.RawMessage(`{"accessToken":"at-2-1","expiresAt":1}`), filepath.Join(dir, "backups")); err != nil {
		t.Fatal(err)
	}
	items := readJSON(t, db)
	var saved map[string]any
	json.Unmarshal([]byte(items["Claude Code-credentials"].(string)), &saved)
	jsonEq(t, saved["mcpOAuth"], mcp)
	jsonEq(t, saved["claudeAiOauth"], map[string]any{"accessToken": "at-2-1", "expiresAt": 1})
	jsonEq(t, readJSON(t, filepath.Join(dir, "backups", "original.json"))["mcpOAuth"], mcp)

	// An item that isn't JSON is never overwritten.
	os.WriteFile(db, jsonx.MustMarshal(map[string]string{"Claude Code-credentials": `{"claudeAiOauth": trunc`}), 0o600)
	err = WriteLogin(store, json.RawMessage(`{"accessToken":"at-3-1"}`), "")
	if err == nil || !strings.Contains(err.Error(), "isn't readable JSON") {
		t.Fatal("unreadable item not refused:", err)
	}
	eq(t, readJSON(t, db)["Claude Code-credentials"], any(`{"claudeAiOauth": trunc`))

	// A failing `security -i` (which echoes the secret) produces an error without it.
	failing := NewCredStore("darwin", p, "/bin/false")
	err = failing.Write(jsonx.ObjOf("claudeAiOauth", map[string]any{"accessToken": "secret-at"}))
	if err == nil || regexp.MustCompile(`secret|[0-9a-f]{40}`).MatchString(err.Error()) {
		t.Fatal("bad error:", err)
	}
}

func TestTokenCounter(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects", "p")
	os.MkdirAll(projects, 0o700)
	line := func(id int, ts int64, model string) string {
		return string(jsonx.MustMarshal(map[string]any{"type": "assistant", "timestamp": time.UnixMilli(ts).UTC().Format("2006-01-02T15:04:05.000Z"), "requestId": fmt.Sprintf("r%d", id),
			"message": map[string]any{"id": fmt.Sprintf("m%d", id), "model": model, "usage": map[string]any{"input_tokens": 1, "output_tokens": 9, "cache_creation_input_tokens": 90, "cache_read_input_tokens": 5000}}}))
	}
	t0 := time.Date(2026, 10, 1, 10, 5, 0, 0, time.UTC).UnixMilli()
	f := filepath.Join(projects, "s.jsonl")
	os.WriteFile(f, []byte(line(1, t0, "claude-opus-5-5")+"\n"+line(1, t0, "claude-opus-5-5")+"\n"+line(2, t0, "claude-haiku-5-5")+"\n{\"partial"), 0o600)
	file := filepath.Join(dir, "tokens.json")
	c := OpenCounter(filepath.Join(dir, "projects"), file)
	c.Scan()
	b := c.Batch()
	slot := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	jsonEq(t, b, map[string]any{"seq": 1, "slots": []any{[]any{slot, map[string]any{"claude-opus-5-5": []int{1, 9, 90, 0, 5000}, "claude-haiku-5-5": []int{1, 9, 90, 0, 5000}}}}})
	c.Ack(0) // not applied yet
	eq(t, c.Batch().Seq, 1, "same batch again")

	// A restart reads the rest of the half-written line, and keeps the unacknowledged batch.
	fh, _ := os.OpenFile(f, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString("x\":1}\n" + line(3, t0+3600_000, "claude-opus-5-5") + "\n")
	fh.Close()
	c = OpenCounter(filepath.Join(dir, "projects"), file)
	c.Scan()
	eq(t, c.Batch().Seq, 1)
	c.Ack(7) // the hub is ahead: resend as 8
	eq(t, c.Batch().Seq, 8)
	c.Ack(8)
	next := c.Batch()
	eq(t, next.Seq, 9)
	jsonEq(t, next.Slots, []any{[]any{time.Date(2026, 10, 1, 11, 0, 0, 0, time.UTC).UnixMilli(), map[string]any{"claude-opus-5-5": []int{1, 9, 90, 0, 5000}}}})
}

// A reply's earlier lines carry a partial output count; the counter sends the final one. A counter
// file from before the split starts again and sends everything, split.
func TestTokenCounterFinalUsage(t *testing.T) {
	dir := t.TempDir()
	projects := filepath.Join(dir, "projects", "p")
	os.MkdirAll(projects, 0o700)
	t0 := time.Date(2026, 10, 1, 10, 5, 0, 0, time.UTC).UnixMilli()
	slot := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC).UnixMilli()
	line := func(output int) string {
		return string(jsonx.MustMarshal(map[string]any{"type": "assistant", "timestamp": time.UnixMilli(t0).UTC().Format("2006-01-02T15:04:05.000Z"), "requestId": "r1",
			"message": map[string]any{"id": "m1", "model": "claude-opus-5-5", "usage": map[string]any{"input_tokens": 2, "output_tokens": output, "cache_creation_input_tokens": 98}}}))
	}
	f := filepath.Join(projects, "s.jsonl")
	file := filepath.Join(dir, "tokens.json")
	sent := func(c *Counter) int64 {
		var n int64
		for b := c.Batch(); b != nil; b = c.Batch() {
			for _, s := range b.Slots {
				eq(t, s.T, slot)
				for _, v := range s.Row {
					n += v.Counted()
				}
			}
			c.Ack(b.Seq)
		}
		return n
	}

	os.WriteFile(f, []byte(line(8)+"\n"), 0o600)
	c := OpenCounter(filepath.Join(dir, "projects"), file)
	c.Scan()
	eq(t, sent(c), 108)
	fh, _ := os.OpenFile(f, os.O_APPEND|os.O_WRONLY, 0)
	fh.WriteString(line(8) + "\n" + line(300) + "\n")
	fh.Close()
	c.Scan()
	eq(t, sent(c), 292, "the rest of the output")

	os.WriteFile(file, jsonx.MustMarshal(map[string]any{"files": map[string]any{f: 1 << 20}, "counted": map[string]any{"k": []int{1, 2}}, "pending": map[string]any{}, "batch": nil, "seq": 3}), 0o600)
	c = OpenCounter(filepath.Join(dir, "projects"), file)
	c.Scan()
	b := c.Batch()
	eq(t, b.Seq, 4, "numbering goes on")
	jsonEq(t, b.Slots, []any{[]any{slot, map[string]any{"claude-opus-5-5": []int{2, 300, 98, 0, 0}}}}, "an old counter sends everything again, split")
	c.Ack(b.Seq)
	c = OpenCounter(filepath.Join(dir, "projects"), file)
	c.Scan()
	eq(t, sent(c), 0, "once")
}

// The agent against a real hub over HTTP (fake Anthropic, temp directories).
func TestAgentAgainstHub(t *testing.T) {
	dir := t.TempDir()
	claudeDir := filepath.Join(dir, "claude")
	os.Mkdir(claudeDir, 0o700)
	write := func(file string, v any) { os.WriteFile(file, jsonx.MustMarshal(v), 0o600) }
	write(filepath.Join(claudeDir, ".credentials.json"), map[string]any{"claudeAiOauth": fake.OAuth(1, 1)})
	write(filepath.Join(dir, "claude.json"), map[string]any{"oauthAccount": map[string]any{"accountUuid": "acct-1", "organizationUuid": "org-1"}})
	api := fake.New()
	api.Own("at-1-1", 1)
	store := hub.OpenStore(filepath.Join(dir, "state.json"))
	tokens := hub.OpenTokenIndex(filepath.Join(dir, "projects"), filepath.Join(dir, "tokens.json"))
	m := hub.NewManager(hub.ManagerOptions{Store: store, Files: hub.NewClaudeFiles(claudeDir, filepath.Join(dir, "claude.json"), filepath.Join(dir, "backups")), Anthropic: api})
	m.Start()
	api.NextAccount = 2
	u, _ := url.Parse(m.StartLogin("", "")["url"].(string))
	res2, err := m.FinishLogin("code#" + u.Query().Get("state"))
	if err != nil {
		t.Fatal(err)
	}
	id2 := res2["id"].(string)
	srv := httptest.NewServer(hub.NewHandler(hub.ServerOptions{Manager: m, Tokens: tokens, Public: os.DirFS("../../public"), AgentWait: 1500 * time.Millisecond}))
	defer srv.Close()

	code := m.CreatePairCode()["code"].(string)
	var pairRes struct{ Token string }
	if err := post(srv.URL, "/agent/pair", map[string]any{"code": code, "name": "Box"}, "", 5*time.Second, &pairRes); err != nil {
		t.Fatal(err)
	}
	eq(t, pairRes.Token != "", true)
	r, _ := http.Post(srv.URL+"/agent/sync", "application/json", strings.NewReader("{}"))
	eq(t, r.StatusCode, 401)

	// The machine: Claude Code signed in to account 1 already, plus an MCP token to keep.
	box := t.TempDir()
	p := Paths{box, box, filepath.Join(box, ".claude.json")}
	o150 := fake.OAuth(1, 50)
	write(filepath.Join(box, ".credentials.json"), map[string]any{"claudeAiOauth": o150, "mcpOAuth": map[string]any{"s": "keep"}})
	write(p.ClaudeJSON, map[string]any{"projects": map[string]any{}, "oauthAccount": map[string]any{"accountUuid": "acct-1", "organizationUuid": "org-1"}})
	api.Own("at-1-50", 1)
	cs := NewCredStore("linux", p, "")
	cfg := Config{Hub: srv.URL, Token: pairRes.Token}
	st := &SyncState{}
	backups := filepath.Join(box, "backups")
	sync := func(wait time.Duration) *SyncResponse {
		t.Helper()
		res, err := SyncOnce(SyncOptions{Config: cfg, Store: cs, Paths: p, State: st, BackupDir: backups, Wait: wait})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	accessOf := func() string {
		return readJSON(t, filepath.Join(box, ".credentials.json"))["claudeAiOauth"].(map[string]any)["accessToken"].(string)
	}

	sync(0)
	m.WaitBackground()
	a1 := store.State.Accounts[0]
	machine := m.MachineByToken(pairRes.Token)
	eq(t, string(machine.ActiveID), a1.ID, "adopted as account 1")
	creds := readJSON(t, filepath.Join(box, ".credentials.json"))
	eq(t, accessOf(), a1.Creds.OAuth.AccessToken, "the hub's token replaced the local one")
	_, hasRT := creds["claudeAiOauth"].(map[string]any)["refreshToken"]
	eq(t, hasRT, false)
	jsonEq(t, creds["mcpOAuth"], map[string]any{"s": "keep"})
	info, _ := os.Stat(filepath.Join(box, ".credentials.json"))
	eq(t, info.Mode().Perm(), os.FileMode(0o600))
	eq(t, st.Wrote, claude.TokenHash(accessOf()))
	eq(t, readJSON(t, filepath.Join(backups, "original.json"))["claudeAiOauth"].(map[string]any)["refreshToken"], any("rt-1-50"), "the replaced login is kept")

	// Nothing changed: the check-in waits (long poll), then answers with the same login.
	t0 := time.Now()
	sync(time.Second)
	eq(t, time.Since(t0) >= 900*time.Millisecond, true, "held until the wait ran out")

	// A switch on the dashboard ends the wait early and reaches the machine.
	done := make(chan *SyncResponse)
	go func() {
		res, err := SyncOnce(SyncOptions{Config: cfg, Store: cs, Paths: p, State: st, BackupDir: backups, Wait: time.Second})
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	time.Sleep(100 * time.Millisecond)
	if _, err := m.SwitchMachine(machine.ID, id2); err != nil {
		t.Fatal(err)
	}
	res := <-done
	eq(t, strings.HasPrefix(accessOf(), "at-2-"), true)
	eq(t, res.Account.Email, "user2@example.com")
	cj := readJSON(t, p.ClaudeJSON)
	eq(t, cj["oauthAccount"].(map[string]any)["accountUuid"], any("acct-2"))
	jsonEq(t, cj["projects"], map[string]any{})

	// A credentials file it can't parse is reported and left untouched.
	os.WriteFile(filepath.Join(box, ".credentials.json"), []byte(`{"claudeAiOauth": {"acc`), 0o600)
	m.SwitchMachine(machine.ID, a1.ID)
	sync(0)
	b, _ := os.ReadFile(filepath.Join(box, ".credentials.json"))
	eq(t, string(b), `{"claudeAiOauth": {"acc`)
	pub := string(jsonx.MustMarshal(m.PublicState()))
	eq(t, regexp.MustCompile(`can't update the login here: .*isn't valid JSON`).MatchString(pub), true, pub)
}
