package agent

// Token counts from Claude Code transcripts, counted the same way as on the hub: input + output +
// cache writes per assistant message at its final usage (claude.Seen), in half-hour slots, per
// model. Only totals leave this machine.

import (
	"encoding/json"
	"os"
	"sort"
	"strconv"
	"sync"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

const slotMs = int64(1800_000)

// Batch is one set of half-hour counts sent to the hub, re-sent with the same seq until the hub
// acknowledges it.
type Batch struct {
	Seq   int64       `json:"seq"`
	Slots []BatchSlot `json:"slots"`
}

// BatchSlot is [slot start ms, {model: tokens}].
type BatchSlot struct {
	T   int64
	Row map[string]int64
}

func (s BatchSlot) MarshalJSON() ([]byte, error) { return jsonx.Marshal([]any{s.T, s.Row}) }

func (s *BatchSlot) UnmarshalJSON(b []byte) error {
	var pair []json.RawMessage
	if err := json.Unmarshal(b, &pair); err != nil || len(pair) != 2 {
		return err
	}
	var t float64
	if err := json.Unmarshal(pair[0], &t); err != nil {
		return err
	}
	s.T = int64(t)
	return json.Unmarshal(pair[1], &s.Row)
}

type counterFile struct {
	Files map[string]int64 `json:"files"`
	claude.SeenState
	Seen    []string                    `json:"seen,omitempty"` // before counted: keys only
	Pending map[string]map[string]int64 `json:"pending"`
	Batch   *Batch                      `json:"batch"`
	Seq     int64                       `json:"seq"`
}

type Counter struct {
	mu          sync.Mutex
	projectsDir string
	file        string
	st          counterFile
	seen        *claude.Seen
}

func OpenCounter(projectsDir, file string) *Counter {
	c := &Counter{projectsDir: projectsDir, file: file}
	jsonx.ReadJSON(file, &c.st)
	if c.st.Files == nil {
		c.st.Files = map[string]int64{}
	}
	if c.st.Pending == nil {
		c.st.Pending = map[string]map[string]int64{}
	}
	if c.st.Counted == nil && len(c.st.Seen) > 0 {
		// Older agents counted only a message's first line, which can carry a partial output count.
		// Read every transcript again; Seen adds what those first lines missed.
		c.st.SeenState = claude.SeenState{Legacy: c.st.Seen}
		c.st.Files = map[string]int64{}
	}
	c.seen = claude.NewSeen(c.st.SeenState)
	c.st.SeenState, c.st.Seen = claude.SeenState{}, nil
	return c
}

func (c *Counter) onLine(line []byte) {
	u, ok := claude.ParseUsageLine(line)
	if !ok {
		return
	}
	tokens, _ := c.seen.Add(u)
	if u.Ts == 0 || tokens == 0 {
		return
	}
	h := strconv.FormatInt(u.Ts/slotMs*slotMs, 10)
	row := c.st.Pending[h]
	if row == nil {
		row = map[string]int64{}
		c.st.Pending[h] = row
	}
	model := u.Model
	if model == "" {
		model = "unknown"
	}
	row[model] += tokens
}

// Scan reads what's new in the transcripts.
func (c *Counter) Scan() error {
	files := claude.ListTranscripts(c.projectsDir)
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		c.mu.Lock()
		off := c.st.Files[f]
		if st.Size() < off {
			off = 0
		}
		if st.Size() > off {
			off, err = claude.ReadLines(f, off, st.Size(), c.onLine)
		}
		c.st.Files[f] = off
		c.mu.Unlock()
		if err != nil {
			logf("token count failed for %s: %v", f, err)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for f := range c.st.Files {
		if _, err := os.Stat(f); err != nil {
			delete(c.st.Files, f)
		}
	}
	return c.save()
}

// save writes the state; caller holds mu.
func (c *Counter) save() error {
	c.st.SeenState = c.seen.State()
	err := jsonx.WriteJSONAtomic(c.file, c.st, 0o600)
	c.st.SeenState = claude.SeenState{}
	return err
}

// Batch is the batch to send (nil if there's nothing to send).
func (c *Counter) Batch() *Batch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.Batch == nil {
		var slots []int64
		for k := range c.st.Pending {
			if t, err := strconv.ParseInt(k, 10, 64); err == nil {
				slots = append(slots, t)
			}
		}
		if len(slots) == 0 {
			return nil
		}
		sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
		if len(slots) > 1500 {
			slots = slots[:1500]
		}
		c.st.Seq++
		b := &Batch{Seq: c.st.Seq}
		for _, t := range slots {
			k := strconv.FormatInt(t, 10)
			b.Slots = append(b.Slots, BatchSlot{t, c.st.Pending[k]})
			delete(c.st.Pending, k)
		}
		c.st.Batch = b
		c.save()
	}
	cp := *c.st.Batch
	return &cp
}

// Ack takes the last batch number the hub has applied.
func (c *Counter) Ack(seq int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.Batch == nil {
		if seq > c.st.Seq {
			c.st.Seq = seq
		}
		return
	}
	switch {
	case seq == c.st.Batch.Seq:
		c.st.Batch = nil
	case seq > c.st.Batch.Seq:
		// The hub is ahead (this file was reset): resend under a new number.
		c.st.Seq = seq + 1
		c.st.Batch.Seq = c.st.Seq
	default:
		return
	}
	c.save()
}
