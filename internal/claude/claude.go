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
// still streaming carry a partial output count. Seen counts each message at its largest usage.

// Usage is one message's tokens by kind, in the order of the U* indexes.
type Usage [5]int64

const (
	UIn  = iota // input tokens not read from or written to the cache
	UOut        // output tokens (thinking included)
	UCW5        // cache writes with the 5-minute lifetime
	UCW1        // cache writes with the 1-hour lifetime
	UCR         // cache reads
)

// Counted is input + output + cache writes: the tokens the model took in or wrote fresh.
func (u Usage) Counted() int64 { return u[UIn] + u[UOut] + u[UCW5] + u[UCW1] }

func (u Usage) Total() int64 { return u.Counted() + u[UCR] }

func (u Usage) IsZero() bool { return u == Usage{} }

func (u *Usage) Add(v Usage) {
	for i := range u {
		u[i] += v[i]
	}
}

// UsageLine is what a transcript line says about tokens.
type UsageLine struct {
	Key   string // de-duplication key
	Ts    int64  // ms
	Model string // model id, plus "@fast" for fast mode and "@long" for a Haiku 5 prompt over 100K tokens
	U     Usage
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
			ByLifetime    *struct {
				M5 float64 `json:"ephemeral_5m_input_tokens"`
				H1 float64 `json:"ephemeral_1h_input_tokens"`
			} `json:"cache_creation"`
			Speed string `json:"speed"`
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
	us := m.Usage
	u.U[UIn], u.U[UOut], u.U[UCR] = int64(us.Input), int64(us.Output), int64(us.CacheRead)
	if l := us.ByLifetime; l != nil {
		u.U[UCW5], u.U[UCW1] = int64(l.M5), int64(l.H1)
	}
	// Writes the breakdown doesn't account for (older transcripts have none) count as 5-minute ones.
	if rest := int64(us.CacheCreation) - u.U[UCW5] - u.U[UCW1]; rest > 0 {
		u.U[UCW5] += rest
	}
	u.Model = m.Model
	if us.Speed == "fast" {
		u.Model += "@fast"
	}
	// Haiku 5 bills a request whose prompt (cache included) is over 100K tokens at higher rates.
	if strings.HasPrefix(m.Model, "claude-haiku-5") && u.U[UIn]+u.U[UCW5]+u.U[UCW1]+u.U[UCR] > 100_000 {
		u.Model += "@long"
	}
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
	counted map[string]Usage
}

// SeenState is Seen as stored in a file.
type SeenState struct {
	Msgs map[string]Usage `json:"msgs"`
}

func NewSeen(st SeenState) *Seen {
	s := &Seen{counted: st.Msgs}
	if s.counted == nil {
		s.counted = map[string]Usage{}
	}
	return s
}

func (s *Seen) State() SeenState { return SeenState{Msgs: s.counted} }

func (s *Seen) Len() int { return len(s.counted) }

// Add takes one line and returns what it adds to what was already counted for its message: each
// kind of token is counted at the largest value any line of the message showed.
func (s *Seen) Add(u UsageLine) (d Usage) {
	c, ok := s.counted[u.Key]
	if !ok {
		s.counted[u.Key] = u.U
		return u.U
	}
	for i := range d {
		d[i] = max(0, u.U[i]-c[i])
	}
	if !d.IsZero() {
		c.Add(d)
		s.counted[u.Key] = c
	}
	return d
}
