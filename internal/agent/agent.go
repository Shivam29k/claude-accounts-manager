// Package agent runs on each of your other machines and keeps Claude Code there signed in to the
// account the hub (the machine running the Claude Accounts Manager app) picks.
//
//	claude-accounts-manager agent setup <hub url> <code> [--name "My laptop"]   pair, install as a service
//	claude-accounts-manager agent run                                         the loop the service runs
//	claude-accounts-manager agent status
//	claude-accounts-manager agent uninstall                                   remove the service, forget the hub
//
// The hub only ever sends access tokens. Refresh tokens stay on the hub, which renews logins before
// they expire, so Claude Code here never refreshes (and rotates) a shared login itself.
// Where the login lives:
//
//	macOS:          the login Keychain, item "Claude Code-credentials" (what Claude Code uses there)
//	Linux, Windows: <claude dir>/.credentials.json
//
// Running Claude Code sessions pick up a new login by themselves (macOS: within about 30 s).
//
// It also sends the hub token counts from this machine's Claude Code transcripts, for the chart.
package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// Version is this agent's version, reported to the hub.
var Version = "dev"

const (
	service  = "claude-accounts-agent"
	macLabel = "com.claude-accounts-manager.agent"
	winTask  = "Claude Accounts Agent"
)

func home() string {
	h, _ := os.UserHomeDir()
	return h
}

// Dir holds the agent's config, token counts, backups and its copy of the binary.
func Dir() string {
	if d := os.Getenv("CAM_AGENT_DIR"); d != "" {
		return d
	}
	return filepath.Join(home(), ".claude-accounts-agent")
}

func logf(format string, a ...any) {
	fmt.Println(time.Now().UTC().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
}

// platform is the OS as Node.js names it (what the hub and its page expect).
func platform() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

// ---------- where Claude Code keeps its login ----------

type Paths struct {
	ConfigDir  string // CLAUDE_CONFIG_DIR, if set
	ClaudeDir  string
	ClaudeJSON string
}

func ClaudePaths(configDir string) Paths {
	if configDir != "" {
		return Paths{configDir, configDir, filepath.Join(configDir, ".claude.json")}
	}
	return Paths{"", filepath.Join(home(), ".claude"), filepath.Join(home(), ".claude.json")}
}

// KeychainService is Claude Code's Keychain item name: one per config directory.
func KeychainService(configDir string) string {
	if configDir == "" {
		return "Claude Code-credentials"
	}
	h := sha256.Sum256([]byte(norm.NFC.String(configDir)))
	return "Claude Code-credentials-" + hex.EncodeToString(h[:])[:8]
}

var safeUser = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

func keychainAccount() string {
	u := os.Getenv("USER")
	if u == "" {
		if cur, err := user.Current(); err == nil {
			u = cur.Username
		}
	}
	if !safeUser.MatchString(u) {
		return "claude-code-user"
	}
	return u
}

var hexRe = regexp.MustCompile(`^[0-9a-fA-F]+$`)

func parseSecret(raw string) *jsonx.Obj {
	if raw == "" {
		return nil
	}
	if o, err := jsonx.ParseObj([]byte(raw)); err == nil {
		return o
	}
	if hexRe.MatchString(raw) {
		if b, err := hex.DecodeString(raw); err == nil {
			if o, err := jsonx.ParseObj(b); err == nil {
				return o
			}
		}
	}
	return nil
}

// runSecurity runs macOS `security`. Its output never goes into errors or logs: on failure it can
// echo back the command it was given, which holds the secret.
func runSecurity(security string, args []string, input string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, security, args...)
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() >= 0 {
			return ee.ExitCode(), ""
		}
		return -1, ""
	}
	return 0, out.String()
}

const itemNotFound = 44 // errSecItemNotFound

// CredStore is Claude Code's whole credentials blob. Read returns nil only when there is no login at
// all, and an error when there is one it can't read, so a login (with MCP tokens and the like) is
// never overwritten blind.
type CredStore interface {
	Read() (*jsonx.Obj, error)
	Write(*jsonx.Obj) error
	Where() string
}

type keychainStore struct{ security, svc, acct string }

func (k keychainStore) Where() string { return fmt.Sprintf("Keychain item %q", k.svc) }

func (k keychainStore) Read() (*jsonx.Obj, error) {
	code, out := runSecurity(k.security, []string{"find-generic-password", "-s", k.svc, "-a", k.acct, "-w"}, "")
	if code == itemNotFound {
		return nil, nil
	}
	if code != 0 {
		return nil, fmt.Errorf("couldn't read the Keychain (security exited %d)", code)
	}
	o := parseSecret(strings.TrimSpace(out))
	if o == nil {
		return nil, fmt.Errorf("the Keychain item %q isn't readable JSON; leaving it alone", k.svc)
	}
	return o, nil
}

func (k keychainStore) Write(o *jsonx.Obj) error {
	// Same as Claude Code: through stdin (keeps the secret out of the process list) while the line
	// fits security's ~4 KB line buffer; longer ones as arguments, since `security -i` would cut the
	// line and run the pieces as separate commands.
	h := hex.EncodeToString(jsonx.MustMarshal(o))
	line := fmt.Sprintf("add-generic-password -U -a \"%s\" -s \"%s\" -X \"%s\"\n", k.acct, k.svc, h)
	var code int
	if len(line) <= 4000 {
		code, _ = runSecurity(k.security, []string{"-i"}, line)
	} else {
		code, _ = runSecurity(k.security, []string{"add-generic-password", "-U", "-a", k.acct, "-s", k.svc, "-X", h}, "")
	}
	if code != 0 {
		return fmt.Errorf("couldn't write the Keychain (security exited %d)", code)
	}
	return nil
}

type fileStore struct{ file string }

func (f fileStore) Where() string { return f.file }

func (f fileStore) Read() (*jsonx.Obj, error) {
	b, err := os.ReadFile(f.file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("couldn't read %s (%v)", f.file, err)
	}
	o, err := jsonx.ParseObj(b)
	if err != nil {
		return nil, fmt.Errorf("%s isn't valid JSON; leaving it alone", f.file)
	}
	return o, nil
}

func (f fileStore) Write(o *jsonx.Obj) error { return jsonx.WriteJSONAtomic(f.file, o, 0o600) }

// NewCredStore picks where Claude Code keeps its login on this platform ("darwin" uses the Keychain
// through the security command).
func NewCredStore(goos string, p Paths, security string) CredStore {
	if goos == "darwin" {
		if security == "" {
			security = "/usr/bin/security"
		}
		return keychainStore{security, KeychainService(p.ConfigDir), keychainAccount()}
	}
	return fileStore{filepath.Join(p.ClaudeDir, ".credentials.json")}
}

// WriteLogin puts this account's login in, keeping everything else in the blob (MCP server tokens
// and so on). backupDir keeps original.json (the first login this agent replaced) and last.json (the
// one before the latest write), so nothing it overwrites is lost.
func WriteLogin(store CredStore, oauth json.RawMessage, backupDir string) error {
	cur, err := store.Read()
	if err != nil {
		return err
	}
	if cur == nil {
		cur = &jsonx.Obj{}
	}
	if backupDir != "" && cur.Len() > 0 {
		if err := os.MkdirAll(backupDir, 0o700); err != nil {
			return err
		}
		original := filepath.Join(backupDir, "original.json")
		if _, err := os.Stat(original); os.IsNotExist(err) {
			if err := jsonx.WriteJSONAtomic(original, cur, 0o600); err != nil {
				return err
			}
		}
		if err := jsonx.WriteJSONAtomic(filepath.Join(backupDir, "last.json"), cur, 0o600); err != nil {
			return err
		}
	}
	next := cur.Clone()
	for _, k := range claude.AccountKeys {
		next.Delete(k)
	}
	next.Set("claudeAiOauth", oauth)
	if err := store.Write(next); err != nil {
		return err
	}
	// Check that it landed and that everything else is still there.
	after, _ := store.Read()
	for _, k := range next.Keys() {
		if !jsonx.Equal(after.Get(k), next.Get(k)) {
			msg := fmt.Sprintf("the login in %s didn't save as expected", store.Where())
			if backupDir != "" {
				msg += "; the previous one is in " + backupDir
			}
			return errors.New(msg)
		}
	}
	return nil
}

// warnings lists things that make Claude Code ignore the subscription login, so switching wouldn't
// affect it.
func warnings(p Paths) []string {
	var out []string
	for _, f := range []string{"settings.json", "settings.local.json"} {
		var s struct {
			APIKeyHelper any            `json:"apiKeyHelper"`
			Env          map[string]any `json:"env"`
		}
		if !jsonx.ReadJSON(filepath.Join(p.ClaudeDir, f), &s) {
			continue
		}
		if jsonx.Truthy(s.APIKeyHelper) {
			out = append(out, f+" sets apiKeyHelper, which overrides the subscription login.")
		}
		for _, v := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
			if jsonx.Truthy(s.Env[v]) {
				out = append(out, f+" sets "+v+", which overrides the subscription login.")
			}
		}
	}
	var cj struct {
		PrimaryAPIKey any `json:"primaryApiKey"`
	}
	if jsonx.ReadJSON(p.ClaudeJSON, &cj) && jsonx.Truthy(cj.PrimaryAPIKey) {
		out = append(out, ".claude.json holds an API-key login (primaryApiKey); Claude Code may use it instead of a subscription.")
	}
	return out
}

var claudeVer struct {
	sync.Mutex
	at int64
	v  string
}

// readClaudeVersion is the installed Claude Code's version, checked in the background every 6 hours.
func readClaudeVersion() string {
	claudeVer.Lock()
	defer claudeVer.Unlock()
	if time.Now().UnixMilli()-claudeVer.at < 6*3600_000 {
		return claudeVer.v
	}
	claudeVer.at = time.Now().UnixMilli()
	exe := "claude"
	if runtime.GOOS == "windows" {
		exe = "claude.exe"
	}
	dirs := append(filepath.SplitList(os.Getenv("PATH")), filepath.Join(home(), ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin")
	for _, d := range dirs {
		if d == "" {
			continue
		}
		p := filepath.Join(d, exe)
		if _, err := os.Stat(p); err != nil {
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			out, err := exec.CommandContext(ctx, p, "--version").Output()
			if err != nil {
				return
			}
			v := strings.Fields(string(out))
			if len(v) > 0 {
				claudeVer.Lock()
				claudeVer.v = truncate(v[0], 40)
				claudeVer.Unlock()
			}
		}()
		break
	}
	return claudeVer.v
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// ---------- talking to the hub ----------

// HubError is an answer from the hub other than 200.
type HubError struct {
	Status int
	Msg    string
}

func (e *HubError) Error() string { return e.Msg }

func post(hub, path string, body any, token string, timeout time.Duration, out any) error {
	base, err := url.Parse(hub)
	if err != nil {
		return err
	}
	ref, _ := url.Parse(path)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", base.ResolveReference(ref).String(), bytes.NewReader(jsonx.MustMarshal(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		var e struct{ Error string }
		_ = json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("hub answered %d", res.StatusCode)
		}
		return &HubError{res.StatusCode, e.Error}
	}
	if out != nil {
		_ = json.Unmarshal(b, out)
	}
	return nil
}

// Config is what pairing leaves in <agent dir>/config.json.
type Config struct {
	Hub             string `json:"hub"`
	Token           string `json:"token"`
	MachineID       string `json:"machineId,omitempty"`
	Name            string `json:"name,omitempty"`
	ClaudeConfigDir string `json:"claudeConfigDir"`
	Wrote           string `json:"wrote,omitempty"` // fingerprint of the last login written here
}

func (c Config) paths() Paths { return ClaudePaths(c.ClaudeConfigDir) }

// SyncState carries what one check-in learns into the next.
type SyncState struct {
	Wrote       string // fingerprint of the login this agent wrote
	ForeignSent struct {
		Hash string
		At   int64
	}
	Unreadable  string
	LastAccount string
}

// SyncResponse is the hub's answer to a check-in.
type SyncResponse struct {
	Account *struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"account"`
	Creds *struct {
		OAuth json.RawMessage `json:"claudeAiOauth"`
	} `json:"creds"`
	OAuthAccount json.RawMessage `json:"oauthAccount"`
	Hash         *string         `json:"hash"`
	AckSeq       *int64          `json:"ackSeq"`
}

func accessToken(raw json.RawMessage) string {
	var o struct {
		AccessToken string `json:"accessToken"`
	}
	_ = json.Unmarshal(raw, &o)
	return o.AccessToken
}

func liveToken(o *jsonx.Obj) string {
	if o == nil {
		return ""
	}
	return accessToken(o.Get("claudeAiOauth"))
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SyncOptions are the inputs of one check-in.
type SyncOptions struct {
	Config    Config
	Store     CredStore
	Paths     Paths
	Counter   *Counter // nil: don't send token counts
	Wait      time.Duration
	State     *SyncState
	BackupDir string
}

// SyncOnce is one round: report, get the login this machine should have, write it if it differs.
func SyncOnce(o SyncOptions) (*SyncResponse, error) {
	st := o.State
	// A login that can't be read is reported and left alone, never overwritten.
	cur, readErr := o.Store.Read()
	unreadable := ""
	if readErr != nil {
		unreadable = readErr.Error()
	}
	liveTok := liveToken(cur)
	have := claude.TokenHash(liveTok)
	// A login the hub didn't write: an existing one, or `claude /login` run here. Sent once so the
	// hub can tell whose it is (and save it, if the account is new to it).
	var foreign any
	if liveTok != "" && have != st.Wrote && (st.ForeignSent.Hash != have || time.Now().UnixMilli()-st.ForeignSent.At > 5*60_000) {
		f := &jsonx.Obj{}
		f.Set("claudeAiOauth", cur.Get("claudeAiOauth"))
		foreign = f
	}
	live := "foreign"
	if liveTok == "" {
		live = "none"
	} else if have == st.Wrote {
		live = "managed"
	}
	ws := warnings(o.Paths)
	if unreadable != "" {
		ws = append(ws, "The agent can't update the login here: "+unreadable)
	}
	if ws == nil {
		ws = []string{}
	}
	hostname, _ := os.Hostname()
	body := jsonx.ObjOf(
		"have", nullable(have),
		"live", live,
		"foreign", orOmit(foreign),
		"os", platform(),
		"hostname", hostname,
		"agentVersion", Version,
		"claudeVersion", readClaudeVersion(),
		"warnings", ws,
	)
	if o.Counter != nil {
		if b := o.Counter.Batch(); b != nil {
			body.SetValue("tokens", b)
		}
	}
	var res SyncResponse
	path := fmt.Sprintf("/agent/sync?wait=%d", int(o.Wait.Round(time.Second)/time.Second))
	if err := post(o.Config.Hub, path, body, o.Config.Token, o.Wait+20*time.Second, &res); err != nil {
		return nil, err
	}
	if foreign != nil {
		st.ForeignSent.Hash, st.ForeignSent.At = have, time.Now().UnixMilli()
	}
	if o.Counter != nil && res.AckSeq != nil {
		o.Counter.Ack(*res.AckSeq)
	}
	var want json.RawMessage
	if res.Creds != nil {
		want = res.Creds.OAuth
	}
	wantTok := accessToken(want)
	if unreadable != "" {
		if st.Unreadable != unreadable {
			logf("%s", unreadable)
		}
		st.Unreadable = unreadable
	} else if wantTok != "" {
		now, _ := o.Store.Read()
		if claude.TokenHash(wantTok) != claude.TokenHash(liveToken(now)) {
			if err := WriteLogin(o.Store, want, o.BackupDir); err != nil {
				return &res, err
			}
			st.Wrote = claude.TokenHash(wantTok)
			who := "the chosen account"
			id := ""
			if res.Account != nil {
				id = res.Account.ID
				if res.Account.Email != "" {
					who = res.Account.Email
				} else if res.Account.Name != "" {
					who = res.Account.Name
				}
			}
			if st.LastAccount != id {
				logf("Claude Code here now uses %s", who)
			}
			st.LastAccount = id
		} else {
			st.Wrote = claude.TokenHash(wantTok)
		}
	}
	if len(res.OAuthAccount) > 0 && claude.SetOauthAccount(o.Paths.ClaudeJSON, res.OAuthAccount) {
		logf("updated the profile in .claude.json")
	}
	return &res, nil
}

func orOmit(v any) any {
	if v == nil {
		return jsonx.Omit
	}
	return v
}

func configFile() string { return filepath.Join(Dir(), "config.json") }

func readConfig() (*Config, bool) {
	var c Config
	if !jsonx.ReadJSON(configFile(), &c) {
		return nil, false
	}
	return &c, true
}

// Run is the loop the background service runs.
func Run() error {
	cfg, found := readConfig()
	if !found || cfg.Hub == "" || cfg.Token == "" {
		return errors.New("not set up. Run: claude-accounts-manager agent setup <hub url> <code>")
	}
	p := cfg.paths()
	store := NewCredStore(runtime.GOOS, p, "")
	counter := OpenCounter(filepath.Join(p.ClaudeDir, "projects"), filepath.Join(Dir(), "tokens.json"))
	logf("agent %s for %s, login in %s", Version, cfg.Hub, store.Where())
	st := &SyncState{Wrote: cfg.Wrote}
	backoff := 5 * time.Second
	var scanning sync.Mutex
	var lastScan time.Time
	for {
		if time.Since(lastScan) > time.Minute && scanning.TryLock() {
			lastScan = time.Now()
			go func() {
				defer scanning.Unlock()
				if err := counter.Scan(); err != nil {
					logf("token count failed: %v", err)
				}
			}()
		}
		before := st.Wrote
		_, err := SyncOnce(SyncOptions{Config: *cfg, Store: store, Paths: p, Counter: counter, Wait: 25 * time.Second, State: st, BackupDir: filepath.Join(Dir(), "backups")})
		if err == nil {
			if st.Wrote != before {
				if c, ok := readConfig(); ok {
					c.Wrote = st.Wrote
					jsonx.WriteJSONAtomic(configFile(), c, 0o600)
				}
			}
			backoff = 5 * time.Second
			continue
		}
		var he *HubError
		if errors.As(err, &he) && he.Status == 401 {
			logf("%s", err)
			time.Sleep(10 * time.Minute)
		} else {
			logf("check-in failed: %v", err)
			time.Sleep(backoff)
			backoff = min(backoff*2, time.Minute)
		}
	}
}
