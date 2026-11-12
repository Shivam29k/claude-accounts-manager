package hub

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// Files the browser may load, by exact path. Nothing else is served.
var static = map[string][2]string{
	"/":                     {"index.html", "text/html; charset=utf-8"},
	"/index.html":           {"index.html", "text/html; charset=utf-8"},
	"/app.css":              {"app.css", "text/css; charset=utf-8"},
	"/app.js":               {"app.js", "text/javascript; charset=utf-8"},
	"/lib.js":               {"lib.js", "text/javascript; charset=utf-8"},
	"/favicon.svg":          {"favicon.svg", "image/svg+xml"},
	"/apple-touch-icon.png": {"apple-touch-icon.png", "image/png"},
	"/icon-192.png":         {"icon-192.png", "image/png"},
	"/icon-512.png":         {"icon-512.png", "image/png"},
	"/manifest.webmanifest": {"manifest.webmanifest", "application/manifest+json"},
}

//go:embed install.sh
var installScript []byte

// Browsers can't send this header cross-site without a CORS preflight, which we never answer, so
// requiring it on every POST stops other web pages from driving the API.
const csrfHeader = "X-Cam"

var ranges = map[string]int64{"24h": 86400_000, "7d": 7 * 86400_000, "30d": 30 * 86400_000}

// Repo is where release binaries are downloaded from when the hub doesn't have one at hand.
const Repo = "Shivam29k/claude-accounts-manager"

type ServerOptions struct {
	Manager       *Manager
	Tokens        *TokenIndex
	Public        fs.FS // the web page
	AllowedLogins []string
	AgentWait     time.Duration // longest a check-in may wait for a change (long poll)
	Version       string        // this build's version; "dev" for local builds
	Executable    string        // this binary, served to machines of the same platform
}

type server struct {
	ServerOptions
}

func NewHandler(o ServerOptions) http.Handler {
	if o.AgentWait == 0 {
		o.AgentWait = 25 * time.Second
	}
	return &server{o}
}

func sendJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	b, err := jsonx.Marshal(body)
	if err != nil {
		b = []byte(`{"error":"could not encode the answer"}`)
	}
	w.Write(b)
}

func sendError(w http.ResponseWriter, err error) {
	out := map[string]any{}
	var ae *AppError
	if errors.As(err, &ae) {
		for k, v := range ae.Data {
			out[k] = v
		}
	}
	out["error"] = err.Error()
	sendJSON(w, 400, out)
}

func readBody(r *http.Request, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, errors.New("body too large")
	}
	return b, nil
}

func parseBody(raw []byte) (map[string]any, error) {
	b := map[string]any{}
	if len(raw) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, err
	}
	return b, nil
}

func optBool(v any) *bool {
	if b, ok := v.(bool); ok {
		return &b
	}
	return nil
}

func optNum(v any) *float64 {
	if f, ok := v.(float64); ok {
		return &f
	}
	return nil
}

func optStr(v any) *string {
	if s, ok := v.(string); ok {
		return &s
	}
	return nil
}

var ok = map[string]any{"ok": true}

func (s *server) routes(key string, b map[string]any, q map[string][]string) (any, error) {
	m := s.Manager
	switch key {
	case "GET /api/state":
		return m.PublicState(), nil
	case "GET /api/tokens":
		var from int64
		if span, found := ranges[first(q["range"])]; found {
			// One extra day so the browser can cut day boundaries in its own time zone.
			from = nowMs() - span - 86400_000
		}
		// Days start at the browser's midnight: tz is its offset from UTC in minutes (east positive).
		bucket, offset := slotMs, int64(0)
		if first(q["bucket"]) == "day" {
			tz, _ := strconv.ParseInt(first(q["tz"]), 10, 64)
			bucket, offset = 86400_000, ((-tz*60_000)%86400_000+86400_000)%86400_000
		}
		series := s.Tokens.Series(from, bucket, offset)
		return jsonx.ObjOf("now", nowMs(), "rows", series.Rows, "prices", series.Prices, "first", series.First, "ready", series.Ready), nil
	case "POST /api/switch":
		return m.SwitchMachine(strOrEmpty(b["machine"]), strOrEmpty(b["id"]))
	case "POST /api/login/start":
		return m.StartLogin(strOrEmpty(b["email"]), strOrEmpty(b["label"])), nil
	case "POST /api/login/finish":
		return m.FinishLogin(strOrEmpty(b["code"]))
	case "POST /api/import-live":
		return m.ImportLive(strOrEmpty(b["label"]))
	case "POST /api/account":
		p := AccountPatch{ID: strOrEmpty(b["id"]), Label: optStr(b["label"]), Excluded: optBool(b["excluded"]), Warmup: optBool(b["warmup"]), Threshold: optNum(b["threshold"])}
		if v, has := b["threshold"]; has && v == nil {
			p.ResetThreshold = true
		}
		return ok, m.UpdateAccount(p)
	case "POST /api/account/remove":
		return ok, m.RemoveAccount(strOrEmpty(b["id"]))
	case "POST /api/order":
		list, isList := b["ids"].([]any)
		if !isList {
			return nil, appErr("ids must be a list")
		}
		ids := make([]string, len(list))
		for i, v := range list {
			ids[i] = strOrEmpty(v)
		}
		return ok, m.Reorder(ids)
	case "POST /api/refresh":
		m.RefreshUsage(strOrEmpty(b["id"]))
		return ok, nil
	case "POST /api/settings":
		p := SettingsPatch{AutoSwitch: optBool(b["autoSwitch"]), Threshold: optNum(b["threshold"]), Strategy: optStr(b["strategy"]),
			PollActiveSec: optNum(b["pollActiveSec"]), PollIdleSec: optNum(b["pollIdleSec"]), Warmup: optStr(b["warmup"])}
		if w, isObj := b["watch"].(map[string]any); isObj {
			p.Watch = map[string]bool{}
			for k, v := range w {
				if bv, isBool := v.(bool); isBool {
					p.Watch[k] = bv
				}
			}
		}
		return ok, m.UpdateSettings(p)
	case "POST /api/machines/code":
		return m.CreatePairCode(), nil
	case "POST /api/machine":
		return ok, m.RenameMachine(strOrEmpty(b["id"]), strOrEmpty(b["name"]))
	case "POST /api/machine/remove":
		return ok, m.RemoveMachine(strOrEmpty(b["id"]))
	}
	return nil, errNotFound
}

var errNotFound = errors.New("Not found")

func first(v []string) string {
	if len(v) > 0 {
		return v[0]
	}
	return ""
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			sendJSON(w, 400, map[string]any{"error": fmt.Sprint(p)})
		}
	}()
	// Behind `tailscale serve`, this header names the tailnet user making the request.
	if len(s.AllowedLogins) > 0 {
		who := strings.ToLower(r.Header.Get("Tailscale-User-Login"))
		allowed := false
		for _, l := range s.AllowedLogins {
			if l == who {
				allowed = true
			}
		}
		if !allowed {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(403)
			w.Write([]byte("Forbidden"))
			return
		}
	}
	path := r.URL.Path
	if asset, found := static[path]; found && r.Method == "GET" {
		b, err := fs.ReadFile(s.Public, asset[0])
		if err != nil {
			sendJSON(w, 404, map[string]any{"error": "Not found"})
			return
		}
		cache := "no-cache"
		if asset[0] == "index.html" {
			cache = "no-store"
		}
		w.Header().Set("Content-Type", asset[1])
		w.Header().Set("Cache-Control", cache)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(b)
		return
	}
	if r.Method == "GET" && path == "/install.sh" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Write(installScript)
		return
	}
	if r.Method == "GET" && strings.HasPrefix(path, "/download/") {
		s.download(w, r, strings.TrimPrefix(path, "/download/"))
		return
	}
	if r.Method == "POST" && (path == "/agent/pair" || path == "/agent/sync") {
		s.agentRoute(w, r)
		return
	}
	if r.Method == "GET" && path == "/favicon.ico" {
		w.Header().Set("Location", "/favicon.svg")
		w.WriteHeader(301)
		return
	}
	key := r.Method + " " + path
	if !knownRoute(key) {
		sendJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	if r.Method == "POST" && r.Header.Get(csrfHeader) != "1" {
		sendJSON(w, 403, map[string]any{"error": "Missing request header"})
		return
	}
	b := map[string]any{}
	if r.Method == "POST" {
		raw, err := readBody(r, 100_000)
		if err == nil {
			b, err = parseBody(raw)
		}
		if err != nil {
			sendError(w, err)
			return
		}
	}
	out, err := s.routes(key, b, r.URL.Query())
	if err != nil {
		sendError(w, err)
		return
	}
	sendJSON(w, 200, out)
}

var routeKeys = map[string]bool{}

func init() {
	for _, k := range []string{"GET /api/state", "GET /api/tokens", "POST /api/switch", "POST /api/login/start", "POST /api/login/finish",
		"POST /api/import-live", "POST /api/account", "POST /api/account/remove", "POST /api/order", "POST /api/refresh",
		"POST /api/settings", "POST /api/machines/code", "POST /api/machine", "POST /api/machine/remove"} {
		routeKeys[k] = true
	}
}

func knownRoute(k string) bool { return routeKeys[k] }

const removedMsg = "This machine was removed from the hub. Add it again."

// Agents on other machines. They authenticate with the token they got when pairing, sent as
// "Authorization: Bearer <token>" (a header web pages can't send cross-site either).
func (s *server) agentRoute(w http.ResponseWriter, r *http.Request) {
	raw, err := readBody(r, 2_000_000)
	if err != nil {
		sendError(w, err)
		return
	}
	if r.URL.Path == "/agent/pair" {
		b, err := parseBody(raw)
		if err != nil {
			sendError(w, err)
			return
		}
		res, err := s.Manager.PairMachine(strOrEmpty(b["code"]), strOrEmpty(b["name"]), strOrEmpty(b["os"]), strOrEmpty(b["hostname"]))
		if err != nil {
			sendError(w, err)
			return
		}
		sendJSON(w, 200, res)
		return
	}
	token := bearerRe.ReplaceAllString(r.Header.Get("Authorization"), "")
	out, found, err := s.Manager.AgentSync(token, raw)
	if !found {
		sendJSON(w, 401, map[string]any{"error": removedMsg})
		return
	}
	if err != nil {
		sendError(w, err)
		return
	}
	var have struct {
		Have *string `json:"have"`
	}
	_ = json.Unmarshal(raw, &have)
	same := func() bool { return out.Hash == nil || (have.Have != nil && *out.Hash == *have.Have) }
	// Long poll: if the machine already has the right login, hold the answer until that changes, so a
	// switch reaches it within a second or two.
	secs, _ := strconv.ParseFloat(r.URL.Query().Get("wait"), 64)
	wait := min(s.AgentWait, max(0, time.Duration(secs*float64(time.Second))))
	until := time.Now().Add(wait)
	for time.Now().Before(until) && (out.Creds == nil || same()) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(min(time.Second, time.Until(until))):
		}
		login, found := s.Manager.MachineLoginFor(token)
		if !found {
			sendJSON(w, 401, map[string]any{"error": removedMsg})
			return
		}
		out.MachineLogin = login
	}
	sendJSON(w, 200, out)
}

var (
	platformRe = regexp.MustCompile(`^(linux|darwin|windows)-(amd64|arm64)$`)
	releaseRe  = regexp.MustCompile(`^\d+\.\d+\.\d+`)
	bearerRe   = regexp.MustCompile(`(?i)^Bearer\s+`)
)

// BinaryName is the release file name of the binary for a platform.
func BinaryName(goos, arch string) string {
	n := "claude-accounts-manager-" + goos + "-" + arch
	if goos == "windows" {
		n += ".exe"
	}
	return n
}

// download hands out the binary for another machine: this one if the platform matches, a release
// file next to it if there is one, otherwise the matching GitHub release.
func (s *server) download(w http.ResponseWriter, r *http.Request, platform string) {
	m := platformRe.FindStringSubmatch(platform)
	if m == nil {
		sendJSON(w, 404, map[string]any{"error": "Unknown platform"})
		return
	}
	goos, arch := m[1], m[2]
	name := BinaryName(goos, arch)
	var candidates []string
	if s.Executable != "" {
		if goos == runtime.GOOS && arch == runtime.GOARCH {
			candidates = append(candidates, s.Executable)
		}
		dir := filepath.Dir(s.Executable)
		candidates = append(candidates, filepath.Join(dir, name), filepath.Join(dir, "dist", name))
	}
	for _, f := range candidates {
		if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
			file, err := os.Open(f)
			if err != nil {
				continue
			}
			defer file.Close()
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, name, st.ModTime(), file)
			return
		}
	}
	if releaseRe.MatchString(s.Version) {
		http.Redirect(w, r, fmt.Sprintf("https://github.com/%s/releases/download/v%s/%s", Repo, s.Version, name), http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(404)
	fmt.Fprintf(w, "This hub has no %s build. Put %s next to the hub's binary, or run a release build.\n", platform, name)
}
