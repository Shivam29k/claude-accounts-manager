// Package claude knows Claude Code's own files: which keys of its credentials belong to the
// signed-in account, the profile it shows from ~/.claude.json, and the usage lines in its
// transcripts. Both the hub and the agent use it.
package claude

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// AccountKeys are the keys of Claude Code's credentials that belong to the signed-in account.
// Everything else there (MCP server tokens and so on) is machine-wide and is left alone on a switch.
var AccountKeys = []string{"claudeAiOauth", "trustedDeviceToken", "trustedDeviceEnrolledAfterRefusalAtMs"}

// AccountPart is the account's share of a credentials object.
func AccountPart(raw *jsonx.Obj) *jsonx.Obj {
	out := &jsonx.Obj{}
	for _, k := range AccountKeys {
		if v := raw.Get(k); v != nil {
			out.Set(k, v)
		}
	}
	return out
}

// TokenHash is the token fingerprint agents and the hub compare to see whether a machine has the
// right login ("" for no token).
func TokenHash(t string) string {
	if t == "" {
		return ""
	}
	s := sha256.Sum256([]byte(t))
	return hex.EncodeToString(s[:])[:16]
}

// SetOauthAccount points ~/.claude.json "oauthAccount" at this account, keeping everything else in
// the file as it was. Returns true if the file changed.
func SetOauthAccount(claudeJSON string, oauthAccount json.RawMessage) bool {
	if len(oauthAccount) == 0 || string(oauthAccount) == "null" {
		return false
	}
	b, err := os.ReadFile(claudeJSON)
	if err != nil {
		return false
	}
	cfg, err := jsonx.ParseObj(b)
	if err != nil {
		return false
	}
	var cur, next struct {
		AccountUUID      any `json:"accountUuid"`
		OrganizationUUID any `json:"organizationUuid"`
	}
	_ = json.Unmarshal(cfg.Get("oauthAccount"), &cur)
	_ = json.Unmarshal(oauthAccount, &next)
	if cur.AccountUUID == next.AccountUUID && cur.OrganizationUUID == next.OrganizationUUID {
		return false
	}
	cfg.Set("oauthAccount", oauthAccount)
	mode := os.FileMode(0o600)
	if st, err := os.Stat(claudeJSON); err == nil {
		mode = st.Mode().Perm()
	}
	return jsonx.WriteJSONAtomic(claudeJSON, cfg, mode) == nil
}

// ---------- transcripts ----------
// Claude Code writes one line per content block of an assistant message to
// <claude dir>/projects/**/*.jsonl; each carries message.usage. The lines of one message share a
// key (message id + request id) but not always the same usage: lines written while the reply is
// still streaming carry a partial output count. Seen counts each message at its largest total.

// UsageLine is what a transcript line says about tokens.
type UsageLine struct {
	Key       string // de-duplication key
	Ts        int64  // ms
	Model     string
	Tokens    int64 // input + output + cache writes
	CacheRead int64
}

type transcriptLine struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	RequestID json.RawMessage `json:"requestId"`
	Message   *struct {
		ID    json.RawMessage `json:"id"`
		Model string          `json:"model"`
		Usage *struct {
			Input         float64 `json:"input_tokens"`
			Output        float64 `json:"output_tokens"`
			CacheCreation float64 `json:"cache_creation_input_tokens"`
			CacheRead     float64 `json:"cache_read_input_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// jsString is how JavaScript prints a JSON value in a template string (strings bare, missing as "undefined").
func jsString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "undefined"
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}

// ParseUsageLine reads one transcript line. ok is false for lines that aren't assistant messages with usage.
func ParseUsageLine(line []byte) (u UsageLine, ok bool) {
	if !bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
		return u, false
	}
	var d transcriptLine
	if json.Unmarshal(line, &d) != nil || d.Type != "assistant" || d.Message == nil || d.Message.Usage == nil {
		return u, false
	}
	m := d.Message
	sum := sha1.Sum([]byte(jsString(m.ID) + ":" + jsString(d.RequestID)))
	u.Key = base64.StdEncoding.EncodeToString(sum[:])[:14]
	if t, err := time.Parse(time.RFC3339Nano, d.Timestamp); err == nil {
		u.Ts = t.UnixMilli()
	}
	u.Model = m.Model
	u.Tokens = int64(m.Usage.Input + m.Usage.Output + m.Usage.CacheCreation)
	u.CacheRead = int64(m.Usage.CacheRead)
	return u, true
}

// ListTranscripts finds every .jsonl file under dir.
func ListTranscripts(dir string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == dir {
				return err
			}
			return nil
		}
		if d.Type().IsRegular() && strings.HasSuffix(d.Name(), ".jsonl") {
			out = append(out, p)
		}
		return nil
	})
	return out
}

const chunk = 1 << 20

// ReadLines calls onLine for each complete line of file between off and size, and returns the
// offset just past the last complete line (a half-written last line is read again next time).
func ReadLines(file string, off, size int64, onLine func([]byte)) (int64, error) {
	f, err := os.Open(file)
	if err != nil {
		return off, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return off, err
	}
	consumed := off
	pos := off
	var carry []byte
	buf := make([]byte, chunk)
	for pos < size {
		want := min(int64(chunk), size-pos)
		n, err := io.ReadFull(f, buf[:want])
		if n == 0 {
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return consumed, err
			}
			break
		}
		pos += int64(n)
		data := append(carry, buf[:n]...)
		start := 0
		for {
			nl := bytes.IndexByte(data[start:], '\n')
			if nl < 0 {
				break
			}
			onLine(data[start : start+nl])
			consumed += int64(nl + 1)
			start += nl + 1
		}
		carry = append([]byte(nil), data[start:]...)
	}
	return consumed, nil
}

// Seen remembers what was counted for each message, so a message's later lines add only what's
// new (usually the rest of the output) and repeats add nothing.
type Seen struct {
	counted map[string][2]int64 // key -> tokens, cache reads
	// Keys from an index that only recorded that a message was counted, not how much: the first line
	// read again sets what was counted (the old rule counted a message's first line).
	legacy map[string]bool
}

// SeenState is Seen as stored in a file.
type SeenState struct {
	Counted map[string][2]int64 `json:"counted"`
	Legacy  []string            `json:"legacy,omitempty"`
}

func NewSeen(st SeenState) *Seen {
	s := &Seen{counted: st.Counted, legacy: make(map[string]bool, len(st.Legacy))}
	if s.counted == nil {
		s.counted = map[string][2]int64{}
	}
	for _, k := range st.Legacy {
		s.legacy[k] = true
	}
	return s
}

// FromLegacy is the Seen of an old index that kept only the keys. The transcripts must be read
// again from the start so each message's later lines get counted.
func FromLegacy(keys []string) *Seen { return NewSeen(SeenState{Legacy: keys}) }

func (s *Seen) State() SeenState {
	st := SeenState{Counted: s.counted, Legacy: make([]string, 0, len(s.legacy))}
	for k := range s.legacy {
		st.Legacy = append(st.Legacy, k)
	}
	sort.Strings(st.Legacy)
	return st
}

func (s *Seen) Len() int { return len(s.counted) + len(s.legacy) }

// Add takes one line and returns the tokens and cache reads it adds to what was already counted.
func (s *Seen) Add(u UsageLine) (tokens, cacheRead int64) {
	if s.legacy[u.Key] {
		delete(s.legacy, u.Key)
		s.counted[u.Key] = [2]int64{u.Tokens, u.CacheRead}
		return 0, 0
	}
	c, ok := s.counted[u.Key]
	if !ok {
		s.counted[u.Key] = [2]int64{u.Tokens, u.CacheRead}
		return u.Tokens, u.CacheRead
	}
	tokens, cacheRead = max(0, u.Tokens-c[0]), max(0, u.CacheRead-c[1])
	if tokens > 0 || cacheRead > 0 {
		s.counted[u.Key] = [2]int64{c[0] + tokens, c[1] + cacheRead}
	}
	return tokens, cacheRead
}
