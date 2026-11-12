package hub

// Token usage from Claude Code transcripts (<claude dir>/projects/**/*.jsonl), which every Claude
// Code session on this machine writes, including ones started through the Agent SDK (IDE
// extensions, T3 Code and similar). Lines are read once (per-file byte offsets), each message is
// counted at its final usage (claude.Seen), and kept per half hour, account, machine and model,
// split into input, output, cache writes (5-minute and 1-hour) and cache reads.
//
// Other machines' agents count their own transcripts the same way and send half-hour usage per
// model (AddRemote); that is attributed to the account that machine was using at the time.
//
// Before version 6 only totals were kept (input + output + cache writes, and this machine's cache
// reads). Those totals stay as "old" rows for the half hours whose transcripts Claude Code has
// since deleted; a half hour of a machine that has split usage at least as large drops them.

import (
	"encoding/json"
	"log"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Shivam29k/claude-accounts-manager/internal/claude"
	"github.com/Shivam29k/claude-accounts-manager/internal/jsonx"
	"github.com/Shivam29k/claude-accounts-manager/internal/pricing"
)

// Half-hour slots, so the browser can regroup them into local hours/days in half-hour time zones
// such as UTC+5:30.
const slotMs = int64(1800_000)

// LocalMachine is this machine's id in machine lists.
const LocalMachine = "local"

type fileRec struct {
	Off int64 `json:"off"`
}

// Rows are keyed "account|machine|model".
type tokenFile struct {
	V     int                                `json:"v"`
	Files map[string]*fileRec                `json:"files"`
	Usage map[string]map[string]claude.Usage `json:"usage"`
	Old   map[string]map[string][2]int64     `json:"old,omitempty"` // [input + output + cache writes, cache reads]
	claude.SeenState
	// Versions 3 to 5.
	Hours    map[string]map[string][2]int64 `json:"hours,omitempty"`
	Models   map[string]map[string]int64    `json:"models,omitempty"`
	Machines map[string]map[string]int64    `json:"machines,omitempty"`
}

// Slot is one half hour of a machine's usage as its agent reports it: per model, split usage
// (current agents) or a total of input + output + cache writes (agents before the split).
type Slot struct {
	T     int64
	Usage map[string]claude.Usage
	Old   map[string]int64
}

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
	return tokenFile{V: 6, Files: map[string]*fileRec{}, Usage: map[string]map[string]claude.Usage{}, Old: map[string]map[string][2]int64{}}
}

func rowKey(acc, machine, model string) string { return acc + "|" + machine + "|" + model }

func splitKey(k string) (acc, machine, model string) {
	acc, rest, _ := strings.Cut(k, "|")
	machine, model, _ = strings.Cut(rest, "|")
	return
}

func OpenTokenIndex(projectsDir, file string) *TokenIndex {
	t := &TokenIndex{projectsDir: projectsDir, file: file, idx: newTokenFile()}
	if b, err := os.ReadFile(file); err == nil {
		var head struct{ V int }
		_ = json.Unmarshal(b, &head)
		saved := tokenFile{}
		switch {
		case head.V == 6 && json.Unmarshal(b, &saved) == nil:
			if saved.Files == nil {
				saved.Files = map[string]*fileRec{}
			}
			if saved.Usage == nil {
				saved.Usage = map[string]map[string]claude.Usage{}
			}
			if saved.Old == nil {
				saved.Old = map[string]map[string][2]int64{}
			}
			t.idx = saved
		case head.V >= 3 && head.V <= 5 && json.Unmarshal(b, &saved) == nil:
			// Keep the totals as old rows and read every transcript again for the split.
			t.idx.Old = oldRows(saved)
			t.dirty = true
		}
	}
	t.idx.Hours, t.idx.Models, t.idx.Machines = nil, nil, nil
	t.seen = claude.NewSeen(t.idx.SeenState)
	t.idx.SeenState = claude.SeenState{}
	t.ready = len(t.idx.Files) > 0
	return t
}

// oldRows turns a version 3-5 index (totals per half hour by account, by model and by machine,
// and this machine's cache reads by account) into rows. Within a half hour each machine's total
// is shared out over the accounts and models in proportion, which is exact whenever the half hour
// had one account or one model.
func oldRows(f tokenFile) map[string]map[string][2]int64 {
	out := map[string]map[string][2]int64{}
	for h, accs := range f.Hours {
		machines := f.Machines[h]
		if f.V == 3 {
			// Before machines existed everything came from this one.
			var n int64
			for _, v := range accs {
				n += v[0]
			}
			machines = map[string]int64{LocalMachine: n}
		}
		models := f.Models[h]
		if len(models) == 0 {
			models = map[string]int64{"": 1}
		}
		row := map[string][2]int64{}
		for machine, total := range machines {
			for which, n := range []int64{total, 0} {
				if which == 1 && machine == LocalMachine {
					// Cache reads were kept for this machine only, per account.
					for _, v := range accs {
						n += v[1]
					}
				}
				if n <= 0 {
					continue
				}
				accWeight := map[string]int64{}
				for acc, v := range accs {
					accWeight[acc] = v[which]
				}
				for k, v := range share(n, accWeight, models) {
					r := row[rowKey(k[0], machine, k[1])]
					r[which] += v
					row[rowKey(k[0], machine, k[1])] = r
				}
			}
		}
		if len(row) > 0 {
			out[h] = row
		}
	}
	return out
}

// share splits n over account x model cells in proportion to the weights, in whole tokens that
// add up to n.
func share(n int64, accs, models map[string]int64) map[[2]string]int64 {
	var accSum, modelSum float64
	for _, w := range accs {
		accSum += float64(max(w, 0))
	}
	for _, w := range models {
		modelSum += float64(max(w, 0))
	}
	if accSum == 0 {
		accs, accSum = map[string]int64{"": 1}, 1
	}
	if modelSum == 0 {
		models, modelSum = map[string]int64{"": 1}, 1
	}
	type cell struct {
		k [2]string
		f float64
	}
	var cells []cell
	for acc, aw := range accs {
		for model, mw := range models {
			if aw > 0 && mw > 0 {
				cells = append(cells, cell{[2]string{acc, model}, float64(n) * float64(aw) / accSum * float64(mw) / modelSum})
			}
		}
	}
	sort.Slice(cells, func(i, j int) bool {
		if cells[i].f != cells[j].f {
			return cells[i].f > cells[j].f
		}
		return cells[i].k[0]+cells[i].k[1] < cells[j].k[0]+cells[j].k[1]
	})
	out := map[[2]string]int64{}
	var given int64
	for _, c := range cells {
		v := int64(math.Round(c.f))
		out[c.k] = v
		given += v
	}
	if len(cells) > 0 {
		out[cells[0].k] += n - given // what rounding lost or added
	}
	return out
}

func slotKey(h int64) string { return strconv.FormatInt(h, 10) }

func floorSlot(ts int64) int64 {
	h := ts / slotMs * slotMs
	if ts < 0 && ts%slotMs != 0 {
		h -= slotMs
	}
	return h
}

func (t *TokenIndex) add(h, key string, u claude.Usage) {
	row := t.idx.Usage[h]
	if row == nil {
		row = map[string]claude.Usage{}
		t.idx.Usage[h] = row
	}
	v := row[key]
	v.Add(u)
	row[key] = v
	t.dirty = true
}

// onLine counts one transcript line; accountAt names the account live at a time. Caller holds mu.
func (t *TokenIndex) onLine(line []byte, accountAt func(int64) string) {
	u, ok := claude.ParseUsageLine(line)
	if !ok {
		return
	}
	d := t.seen.Add(u)
	if d.IsZero() {
		return
	}
	t.dirty = true
	if u.Ts == 0 {
		return
	}
	t.add(slotKey(floorSlot(u.Ts)), rowKey(accountAt(u.Ts), LocalMachine, u.Model), d)
}

// dropCoveredOld drops a machine's old rows in a half hour once its split usage there is at least
// as large. Caller holds mu.
func (t *TokenIndex) dropCoveredOld() {
	for h, old := range t.idx.Old {
		oldBy, newBy := map[string]int64{}, map[string]int64{}
		for k, v := range old {
			_, machine, _ := splitKey(k)
			oldBy[machine] += v[0]
		}
		for k, u := range t.idx.Usage[h] {
			_, machine, _ := splitKey(k)
			newBy[machine] += u.Counted()
		}
		for machine, n := range oldBy {
			if newBy[machine] >= n {
				for k := range old {
					if _, m, _ := splitKey(k); m == machine {
						delete(old, k)
						t.dirty = true
					}
				}
			}
		}
		if len(old) == 0 {
			delete(t.idx.Old, h)
		}
	}
}

func (t *TokenIndex) persist() {
	t.dropCoveredOld()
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

// AddRemote adds a machine's half-hour usage per model; accountAtOn names the account that
// machine used at a time.
func (t *TokenIndex) AddRemote(machineID string, slots []Slot, accountAtOn func(int64) string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, s := range slots {
		hs := floorSlot(s.T)
		h := slotKey(hs)
		acc := accountAtOn(hs + slotMs/2)
		for model, u := range s.Usage {
			if !u.IsZero() {
				t.add(h, rowKey(acc, machineID, model), u)
			}
		}
		for model, n := range s.Old {
			if n <= 0 {
				continue
			}
			row := t.idx.Old[h]
			if row == nil {
				row = map[string][2]int64{}
				t.idx.Old[h] = row
			}
			k := rowKey(acc, machineID, model)
			v := row[k]
			v[0] += n
			row[k] = v
			t.dirty = true
		}
	}
	t.persist()
}

// Row is usage of one account on one machine with one model in one time bucket. Old is usage
// from before the split (input + output + cache writes, and cache reads); its cost is estimated.
type Row struct {
	T                                 int64
	Account, Machine                  string
	Model                             string
	In, Out, CacheW5, CacheW1, CacheR int64
	Old                               int64
	USD                               *float64 // nil if the model has no known price
}

func (r Row) MarshalJSON() ([]byte, error) {
	return jsonx.Marshal([]any{r.T, r.Account, r.Machine, r.Model, r.In, r.Out, r.CacheW5, r.CacheW1, r.CacheR, r.Old, r.USD})
}

// Series is usage from `from` on in buckets of `bucket` ms (a multiple of half an hour) that start
// `offset` ms after a multiple of `bucket`, plus the first half hour on record.
type Series struct {
	Rows []Row `json:"rows"`
	// Prices of the rows' models in USD per million tokens, in claude.Usage order.
	Prices map[string][5]float64 `json:"prices"`
	First  *int64                `json:"first"`
	Ready  bool                  `json:"ready"`
}

func (t *TokenIndex) Series(from, bucket, offset int64) Series {
	t.mu.Lock()
	defer t.mu.Unlock()
	if bucket < slotMs {
		bucket = slotMs
	}
	out := Series{Rows: []Row{}, Prices: map[string][5]float64{}, Ready: t.ready}
	// Old rows' cost: each model at what its split usage cost per counted token (cache reads
	// included), or at the average over all models.
	var allUSD, allCounted float64
	perModel := map[string][2]float64{}
	for _, row := range t.idx.Usage {
		for k, u := range row {
			_, _, model := splitKey(k)
			if usd, ok := pricing.Cost(model, u); ok {
				p := perModel[model]
				p[0] += usd
				p[1] += float64(u.Counted())
				perModel[model] = p
				allUSD += usd
				allCounted += float64(u.Counted())
			}
		}
	}
	estimate := func(model string, n int64) *float64 {
		var usd float64
		if p := perModel[model]; p[1] > 0 {
			usd = float64(n) * p[0] / p[1]
		} else if allCounted > 0 {
			usd = float64(n) * allUSD / allCounted
		} else {
			return nil
		}
		return &usd
	}
	type agg struct {
		Row
		usd    float64
		priced bool
	}
	rows := map[[4]string]*agg{}
	get := func(h string, k string) *agg {
		ts, err := strconv.ParseInt(h, 10, 64)
		if err != nil {
			return nil
		}
		if out.First == nil || ts < *out.First {
			first := ts
			out.First = &first
		}
		if ts < from {
			return nil
		}
		b := (ts-offset)/bucket*bucket + offset
		if ts-offset < 0 && (ts-offset)%bucket != 0 {
			b -= bucket
		}
		acc, machine, model := splitKey(k)
		key := [4]string{strconv.FormatInt(b, 10), acc, machine, model}
		r := rows[key]
		if r == nil {
			r = &agg{Row: Row{T: b, Account: acc, Machine: machine, Model: model}}
			rows[key] = r
		}
		return r
	}
	for h, row := range t.idx.Usage {
		for k, u := range row {
			r := get(h, k)
			if r == nil {
				continue
			}
			r.In += u[claude.UIn]
			r.Out += u[claude.UOut]
			r.CacheW5 += u[claude.UCW5]
			r.CacheW1 += u[claude.UCW1]
			r.CacheR += u[claude.UCR]
			if usd, ok := pricing.Cost(r.Model, u); ok {
				r.usd += usd
				r.priced = true
			}
		}
	}
	for h, row := range t.idx.Old {
		// Some of a half hour's transcripts may still be there: old rows add only what the split
		// usage of the same machine doesn't cover.
		type pair [2]int64
		oldBy, newBy := map[string]pair{}, map[string]pair{}
		for k, v := range row {
			_, machine, _ := splitKey(k)
			oldBy[machine] = pair{oldBy[machine][0] + v[0], oldBy[machine][1] + v[1]}
		}
		for k, u := range t.idx.Usage[h] {
			_, machine, _ := splitKey(k)
			newBy[machine] = pair{newBy[machine][0] + u.Counted(), newBy[machine][1] + u[claude.UCR]}
		}
		for k, v := range row {
			_, machine, _ := splitKey(k)
			o, n := oldBy[machine], newBy[machine]
			for i := range v {
				if n[i] > 0 && o[i] > 0 {
					v[i] = int64(math.Round(float64(v[i]) * float64(max(0, o[i]-n[i])) / float64(o[i])))
				}
			}
			r := get(h, k)
			if r == nil || v == [2]int64{} {
				continue
			}
			r.Old += v[0]
			r.CacheR += v[1]
			if usd := estimate(r.Model, v[0]); usd != nil {
				r.usd += *usd
				r.priced = true
			}
		}
	}
	for _, r := range rows {
		if r.priced {
			usd := math.Round(r.usd*1e6) / 1e6
			r.USD = &usd
		}
		out.Rows = append(out.Rows, r.Row)
		if rates, ok := pricing.Rates(r.Model); ok {
			out.Prices[r.Model] = rates
		}
	}
	sort.Slice(out.Rows, func(i, j int) bool {
		a, b := out.Rows[i], out.Rows[j]
		if a.T != b.T {
			return a.T < b.T
		}
		return a.Account+"|"+a.Machine+"|"+a.Model < b.Account+"|"+b.Machine+"|"+b.Model
	})
	return out
}
