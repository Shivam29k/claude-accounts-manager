package claude

import "testing"

func TestSeen(t *testing.T) {
	s := NewSeen(SeenState{})
	add := func(key string, tokens, cacheRead int64) [2]int64 {
		a, b := s.Add(UsageLine{Key: key, Tokens: tokens, CacheRead: cacheRead})
		return [2]int64{a, b}
	}
	// A streamed reply: the first lines carry a partial output count, the last one the final count.
	for _, c := range []struct {
		key           string
		tokens, cache int64
		want          [2]int64
	}{
		{"a", 30, 1000, [2]int64{30, 1000}},
		{"a", 30, 1000, [2]int64{0, 0}},
		{"a", 227, 1000, [2]int64{197, 0}},
		{"a", 227, 1000, [2]int64{0, 0}},
		{"a", 30, 1000, [2]int64{0, 0}}, // never goes back down
		{"b", 5, 0, [2]int64{5, 0}},
	} {
		if got := add(c.key, c.tokens, c.cache); got != c.want {
			t.Fatalf("%s %d: got %v, want %v", c.key, c.tokens, got, c.want)
		}
	}

	// Read back from a file, then from a keys-only index: the first line read again is what was
	// counted, later lines add the rest.
	s = NewSeen(s.State())
	if got := add("a", 300, 1000); got != [2]int64{73, 0} {
		t.Fatal("after reopening:", got)
	}
	s = FromLegacy([]string{"old"})
	if got := add("old", 30, 1000); got != [2]int64{0, 0} {
		t.Fatal("legacy first line:", got)
	}
	if got := add("old", 227, 1000); got != [2]int64{197, 0} {
		t.Fatal("legacy final line:", got)
	}
	if s.Len() != 1 || len(s.State().Legacy) != 0 {
		t.Fatal("legacy key not moved:", s.State())
	}
}
