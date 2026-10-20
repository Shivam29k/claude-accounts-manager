package hub

// Token usage from Claude Code transcripts (<claude dir>/projects/**/*.jsonl), which every Claude
// Code session on this machine writes, including ones started through the Agent SDK (IDE
// extensions, T3 Code and similar). Lines are read once (per-file byte offsets), each message is
// counted at its final usage (claude.Seen), bucketed per half hour, and attributed to whichever
// account was live at that moment.
//
// Counted tokens = input + output + cache writes. Cache reads are kept separately: they are ~40x
// larger and mostly re-reads of the same context.
//
// Other machines' agents count their own transcripts the same way and send half-hour totals per
// model (AddRemote); those are attributed to the account that machine was using at the time.

import (
	"encoding/json"
	"log"
	"os"
	"sort"
	"strconv"
	"sync"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
)

// Half-hour slots, so the browser can regroup them into local hours/days in half-hour time zones
// such as UTC+5:30.
const slotMs = int64(1800_000)

// LocalMachine is this machine's id in machine lists.
const LocalMachine = "local"

type fileRec struct {
	Off int64 `json:"off"`
}

type tokenFile struct {
	V        int                            `json:"v"`
	Files    map[string]*fileRec            `json:"files"`
	Hours    map[string]map[string][2]int64 `json:"hours"`
	Models   map[string]map[string]int64    `json:"models"`
	Machines map[string]map[string]int64    `json:"machines"`
	claude.SeenState
	Seen []string `json:"seen,omitempty"` // v3 and v4: keys only
}

// Slot is one half hour of counts: [slot start ms, {key: tokens}].
type Slot struct {
	T   int64
	Row map[string]int64
}

func (s Slot) MarshalJSON() ([]byte, error) { return jsonx.Marshal([]any{s.T, s.Row}) }

type TokenIndex struct {
	mu          sync.Mutex
	scanMu      sync.Mutex
	projectsDir string
	file        string
	idx         tokenFile
	seen        *claude.Seen
	ready       bool
	dirty       bool
}

func newTokenFile() tokenFile {
	return tokenFile{V: 5, Files: map[string]*fileRec{}, Hours: map[string]map[string][2]int64{}, Models: map[string]map[string]int64{}, Machines: map[string]map[string]int64{}}
}

func OpenTokenIndex(projectsDir, file string) *TokenIndex {
	t := &TokenIndex{projectsDir: projectsDir, file: file, idx: newTokenFile()}
	if b, err := os.ReadFile(file); err == nil {
		var head struct{ V int }
		_ = json.Unmarshal(b, &head)
		saved := newTokenFile()
		if head.V >= 3 && head.V <= 5 && json.Unmarshal(b, &saved) == nil {
			if head.V == 3 {
				// Before machines existed everything came from this one.
				saved.Machines = map[string]map[string]int64{}
				for h, row := range saved.Hours {
					var n int64
					for _, v := range row {
						n += v[0]
					}
					saved.Machines[h] = map[string]int64{LocalMachine: n}
				}
			}
			if head.V < 5 {
				// v3 and v4 counted only a message's first line, which can carry a partial output
				// count. Read every transcript again; Seen adds what those first lines missed.
				saved.SeenState = claude.SeenState{Legacy: saved.Seen}
				saved.Files = nil
				saved.V = 5
			}
			if saved.Files == nil {
				saved.Files = map[string]*fileRec{}
			}
			for _, m := range []*map[string]map[string]int64{&saved.Models, &saved.Machines} {
				if *m == nil {
					*m = map[string]map[string]int64{}
				}
			}
			if saved.Hours == nil {
				saved.Hours = map[string]map[string][2]int64{}
			}
			t.idx = saved
		}
	}
	t.seen = claude.NewSeen(t.idx.SeenState)
	t.idx.SeenState, t.idx.Seen = claude.SeenState{}, nil
	t.ready = len(t.idx.Files) > 0
	return t
}

func slotKey(h int64) string { return strconv.FormatInt(h, 10) }

func floorSlot(ts int64) int64 {
	h := ts / slotMs * slotMs
	if ts < 0 && ts%slotMs != 0 {
		h -= slotMs
	}
	return h
}

func addTo(m map[string]map[string]int64, h, key string, n int64) {
	row := m[h]
	if row == nil {
		row = map[string]int64{}
		m[h] = row
	}
	row[key] += n
}

// onLine counts one transcript line; accountAt names the account live at a time. Caller holds mu.
func (t *TokenIndex) onLine(line []byte, accountAt func(int64) string) {
	u, ok := claude.ParseUsageLine(line)
	if !ok {
		return
	}
	tokens, cacheRead := t.seen.Add(u)
	t.dirty = t.dirty || tokens != 0 || cacheRead != 0
	if u.Ts == 0 || (tokens == 0 && cacheRead == 0) {
		return
	}
	h := slotKey(floorSlot(u.Ts))
	row := t.idx.Hours[h]
	if row == nil {
		row = map[string][2]int64{}
		t.idx.Hours[h] = row
	}
	acc := accountAt(u.Ts)
	v := row[acc]
	v[0] += tokens
	v[1] += cacheRead
	row[acc] = v
	if tokens != 0 {
		addTo(t.idx.Machines, h, LocalMachine, tokens)
	}
	if tokens != 0 && u.Model != "" && u.Model != "<synthetic>" {
		addTo(t.idx.Models, h, u.Model, tokens)
	}
}

func (t *TokenIndex) persist() {
	if !t.dirty {
		return
	}
	t.idx.SeenState = t.seen.State()
	b, err := jsonx.Marshal(t.idx)
	t.idx.SeenState = claude.SeenState{}
	if err == nil {
		err = jsonx.WriteFileAtomic(t.file, b, 0o600)
	}
	if err != nil {
		log.Printf("could not save %s: %v", t.file, err)
		return
	}
	t.dirty = false
}

// Scan reads what's new in this machine's transcripts. accountAt must not need the manager's lock.
func (t *TokenIndex) Scan(accountAt func(int64) string) {
	t.scanMu.Lock()
	defer t.scanMu.Unlock()
	files := claude.ListTranscripts(t.projectsDir)
	present := make(map[string]bool, len(files))
	for _, f := range files {
		present[f] = true
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		t.mu.Lock()
		rec := t.idx.Files[f]
		isNew := rec == nil
		if isNew {
			rec = &fileRec{}
		}
		off := rec.Off
		t.mu.Unlock()
		if st.Size() < off {
			off = 0 // rewritten: re-read; de-dup keeps totals right
		}
		if st.Size() > off {
			// Lines are counted under the lock, a file at a time, so Series never sees half a file.
			t.mu.Lock()
			n, err := claude.ReadLines(f, off, st.Size(), func(line []byte) { t.onLine(line, accountAt) })
			t.mu.Unlock()
			if err != nil {
				log.Printf("token scan failed for %s: %v", f, err)
			}
			off = n
		}
		t.mu.Lock()
		rec.Off = off
		if isNew {
			t.dirty = true
		}
		t.idx.Files[f] = rec
		t.mu.Unlock()
	}
	t.mu.Lock()
	for f := range t.idx.Files {
		if !present[f] {
			delete(t.idx.Files, f)
		}
	}
	t.ready = true
	t.persist()
	t.mu.Unlock()
}

// AddRemote adds a machine's half-hour counts per model; accountAtOn names the account that
// machine used at a time.
func (t *TokenIndex) AddRemote(machineID string, slots []Slot, accountAtOn func(int64) string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range slots {
		hs := floorSlot(s.T)
		h := slotKey(hs)
		var total int64
		for model, n := range s.Row {
			total += n
			if model != "" && model != "<synthetic>" {
				addTo(t.idx.Models, h, model, n)
			}
		}
		if total == 0 {
			continue
		}
		row := t.idx.Hours[h]
		if row == nil {
			row = map[string][2]int64{}
			t.idx.Hours[h] = row
		}
		acc := accountAtOn(hs + slotMs/2)
		v := row[acc]
		v[0] += total
		row[acc] = v
		addTo(t.idx.Machines, h, machineID, total)
		t.dirty = true
	}
	t.persist()
}

// Series is the half-hour buckets from `from` on, by account, model id and machine, plus the first
// slot on record.
type Series struct {
	Hours    []Slot `json:"hours"`
	Models   []Slot `json:"models"`
	Machines []Slot `json:"machines"`
	First    *int64 `json:"first"`
	Ready    bool   `json:"ready"`
}

func (t *TokenIndex) Series(from int64) Series {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := Series{Hours: []Slot{}, Ready: t.ready}
	for k, v := range t.idx.Hours {
		ts, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			continue
		}
		if out.First == nil || ts < *out.First {
			first := ts
			out.First = &first
		}
		if ts < from {
			continue
		}
		row := map[string]int64{}
		for acc, n := range v {
			if n[0] != 0 {
				row[acc] = n[0]
			}
		}
		out.Hours = append(out.Hours, Slot{ts, row})
	}
	sortSlots(out.Hours)
	rows := func(m map[string]map[string]int64) []Slot {
		res := []Slot{}
		for k, v := range m {
			ts, err := strconv.ParseInt(k, 10, 64)
			if err != nil || ts < from {
				continue
			}
			row := make(map[string]int64, len(v))
			for kk, n := range v {
				row[kk] = n
			}
			res = append(res, Slot{ts, row})
		}
		sortSlots(res)
		return res
	}
	out.Models = rows(t.idx.Models)
	out.Machines = rows(t.idx.Machines)
	return out
}

func sortSlots(s []Slot) { sort.Slice(s, func(i, j int) bool { return s[i].T < s[j].T }) }
