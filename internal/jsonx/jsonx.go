// Package jsonx holds the JSON helpers shared by the hub and the agent: an object type that keeps
// key order and unknown values as they were, atomic file writes, and loose readers for JSON
// whose shape isn't ours (Anthropic's answers, Claude Code's files).
package jsonx

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Marshal is json.Marshal without HTML escaping, so "<" and "&" stay as they are, like JSON.stringify.
func Marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// MustMarshal is Marshal for values that always encode.
func MustMarshal(v any) []byte {
	b, err := Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// Indent formats JSON like JSON.stringify(v, null, 2).
func Indent(raw []byte) []byte {
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", "  "); err != nil {
		return raw
	}
	return b.Bytes()
}

// Compact returns raw without insignificant whitespace (raw itself if it isn't valid JSON).
func Compact(raw []byte) []byte {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return raw
	}
	return b.Bytes()
}

// Equal reports whether two JSON texts are the same apart from whitespace.
func Equal(a, b []byte) bool { return bytes.Equal(Compact(a), Compact(b)) }

// WriteFileAtomic writes to a temp file in the same directory, then renames it over file, so
// readers never see a half-written file.
func WriteFileAtomic(file string, data []byte, mode os.FileMode) error {
	var r [4]byte
	_, _ = rand.Read(r[:])
	tmp := fmt.Sprintf("%s.cam-tmp.%d.%s", file, os.Getpid(), hex.EncodeToString(r[:]))
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// WriteJSONAtomic writes v indented (like JSON.stringify(v, null, 2)), atomically.
func WriteJSONAtomic(file string, v any, mode os.FileMode) error {
	raw, err := Marshal(v)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return WriteFileAtomic(file, Indent(raw), mode)
}

// ReadJSON decodes file into v. It returns false when the file is missing or isn't valid JSON.
func ReadJSON(file string, v any) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	return json.Unmarshal(b, v) == nil
}

// ---------- ordered objects ----------

type field struct {
	Key   string
	Value json.RawMessage
}

// Obj is a JSON object that keeps its keys in order and its values as raw JSON, so files written
// by other programs come back out with nothing lost or reordered.
type Obj struct{ fields []field }

func (o *Obj) index(k string) int {
	for i, f := range o.fields {
		if f.Key == k {
			return i
		}
	}
	return -1
}

// Get returns the raw value of k, or nil.
func (o *Obj) Get(k string) json.RawMessage {
	if o == nil {
		return nil
	}
	if i := o.index(k); i >= 0 {
		return o.fields[i].Value
	}
	return nil
}

// Has reports whether k is present.
func (o *Obj) Has(k string) bool { return o != nil && o.index(k) >= 0 }

// Set replaces k's value in place, or appends k at the end.
func (o *Obj) Set(k string, raw json.RawMessage) {
	if i := o.index(k); i >= 0 {
		o.fields[i].Value = raw
		return
	}
	o.fields = append(o.fields, field{k, raw})
}

// SetValue is Set with a Go value.
func (o *Obj) SetValue(k string, v any) { o.Set(k, MustMarshal(v)) }

// Delete removes k.
func (o *Obj) Delete(k string) {
	if i := o.index(k); i >= 0 {
		o.fields = append(o.fields[:i], o.fields[i+1:]...)
	}
}

// Keys in order.
func (o *Obj) Keys() []string {
	if o == nil {
		return nil
	}
	out := make([]string, len(o.fields))
	for i, f := range o.fields {
		out[i] = f.Key
	}
	return out
}

// Len is the number of keys.
func (o *Obj) Len() int {
	if o == nil {
		return 0
	}
	return len(o.fields)
}

// Clone copies the key list (values are shared; they're never modified in place).
func (o *Obj) Clone() *Obj {
	c := &Obj{}
	if o != nil {
		c.fields = append([]field(nil), o.fields...)
	}
	return c
}

func (o Obj) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range o.fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := Marshal(f.Key)
		b.Write(k)
		b.WriteByte(':')
		if len(f.Value) == 0 {
			b.WriteString("null")
		} else {
			b.Write(Compact(f.Value))
		}
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func (o *Obj) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	t, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return fmt.Errorf("not a JSON object")
	}
	o.fields = nil
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		k, _ := t.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return err
		}
		o.Set(k, append(json.RawMessage(nil), v...))
	}
	_, err = dec.Token()
	return err
}

// ParseObj parses a JSON object.
func ParseObj(raw []byte) (*Obj, error) {
	o := &Obj{}
	if err := o.UnmarshalJSON(raw); err != nil {
		return nil, err
	}
	return o, nil
}

// ObjOf builds an object from alternating keys and values; values that are Omit are left out.
func ObjOf(kv ...any) *Obj {
	o := &Obj{}
	for i := 0; i+1 < len(kv); i += 2 {
		if _, skip := kv[i+1].(omit); skip {
			continue
		}
		o.SetValue(kv[i].(string), kv[i+1])
	}
	return o
}

type omit struct{}

// Omit marks a value ObjOf leaves out (JavaScript's undefined).
var Omit = omit{}

// ---------- loose readers for decoded JSON (map[string]any, []any, float64, string, bool, nil) ----------

// Decode parses raw into plain Go values; nil if it isn't valid JSON.
func Decode(raw []byte) any {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

// Path follows object keys, returning nil when any step is missing or not an object.
func Path(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

// Str is v if it is a string, else "".
func Str(v any) string {
	s, _ := v.(string)
	return s
}

// Num is v if it is a number.
func Num(v any) (float64, bool) {
	f, ok := v.(float64)
	return f, ok
}

// Truthy is JavaScript truthiness for decoded JSON.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0
	case string:
		return x != ""
	}
	return true
}

// Or returns v unless it is nil (JavaScript's ??), else def.
func Or(v any, def any) any {
	if v == nil {
		return def
	}
	return v
}
