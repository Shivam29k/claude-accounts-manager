package claude

import "testing"

func TestSeen(t *testing.T) {
	s := NewSeen(SeenState{})
	add := func(key string, out, cacheRead int64) Usage {
		return s.Add(UsageLine{Key: key, U: Usage{UIn: 2, UOut: out, UCW1: 500, UCR: cacheRead}})
	}
	// A streamed reply: the first lines carry a partial output count, the last one the final count.
	for _, c := range []struct {
		key        string
		out, cache int64
		want       Usage
	}{
		{"a", 30, 1000, Usage{2, 30, 0, 500, 1000}},
		{"a", 30, 1000, Usage{}},
		{"a", 227, 1000, Usage{UOut: 197}},
		{"a", 227, 1000, Usage{}},
		{"a", 30, 1000, Usage{}}, // never goes back down
		{"b", 5, 0, Usage{2, 5, 0, 500, 0}},
	} {
		if got := add(c.key, c.out, c.cache); got != c.want {
			t.Fatalf("%s %d: got %v, want %v", c.key, c.out, got, c.want)
		}
	}
	s = NewSeen(s.State())
	if got := add("a", 300, 1000); got != (Usage{UOut: 73}) {
		t.Fatal("after reopening:", got)
	}
	if s.Len() != 2 {
		t.Fatal("len", s.Len())
	}
}

func TestParseUsageLine(t *testing.T) {
	line := func(model, usage string) string {
		return `{"type":"assistant","timestamp":"2026-11-01T10:00:00.000Z","requestId":"req_1","message":{"id":"msg_1","model":"` + model + `","usage":` + usage + `}}`
	}
	for _, c := range []struct {
		name, model, usage, wantModel string
		want                          Usage
	}{
		{"split by lifetime", "claude-opus-5-5",
			`{"input_tokens":3,"output_tokens":40,"cache_creation_input_tokens":700,"cache_read_input_tokens":9000,"cache_creation":{"ephemeral_5m_input_tokens":200,"ephemeral_1h_input_tokens":500},"speed":"standard"}`,
			"claude-opus-5-5", Usage{3, 40, 200, 500, 9000}},
		{"no breakdown: 5-minute writes", "claude-opus-5",
			`{"input_tokens":3,"output_tokens":40,"cache_creation_input_tokens":700,"cache_read_input_tokens":0}`,
			"claude-opus-5", Usage{3, 40, 700, 0, 0}},
		{"fast mode", "claude-opus-5-5",
			`{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"speed":"fast"}`,
			"claude-opus-5-5@fast", Usage{1, 1, 0, 0, 0}},
		{"long Haiku prompt", "claude-haiku-5-5",
			`{"input_tokens":10,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":100000}`,
			"claude-haiku-5-5@long", Usage{10, 1, 0, 0, 100000}},
		{"short Haiku prompt", "claude-haiku-5-5",
			`{"input_tokens":10,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":99990}`,
			"claude-haiku-5-5", Usage{10, 1, 0, 0, 99990}},
	} {
		u, ok := ParseUsageLine([]byte(line(c.model, c.usage)))
		if !ok || u.U != c.want || u.Model != c.wantModel || u.Ts != 1793527200000 {
			t.Errorf("%s: got %+v %v", c.name, u, ok)
		}
	}
}
