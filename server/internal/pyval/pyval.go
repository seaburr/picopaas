// Package pyval validates request bodies the way FastAPI and pydantic v2 do, down to the 422 entries the frontend reads.
package pyval

import (
	_ "embed"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/seaburr/picopaas/server/internal/pyjson"
)

// Error is one entry of a 422 body's `detail` array.
type Error struct {
	Type  string
	Loc   []any
	Msg   string
	Input any
	Ctx   pyjson.Obj
}

// Errors is a failed validation.
type Errors []Error

func (e Errors) Error() string { return fmt.Sprintf("%d validation errors", len(e)) }

// Detail is the JSON form.
func (e Errors) Detail() []pyjson.Obj {
	out := make([]pyjson.Obj, len(e))
	for i, x := range e {
		out[i] = pyjson.Obj{{K: "type", V: x.Type}, {K: "loc", V: x.Loc}, {K: "msg", V: x.Msg}, {K: "input", V: x.Input}}
		if x.Ctx != nil {
			out[i] = append(out[i], pyjson.KV{K: "ctx", V: x.Ctx})
		}
	}
	return out
}

// Model reads the fields of one body object. Read every field in declaration order, then call Done.
type Model struct {
	in   pyjson.Obj
	seen map[string]bool
	errs Errors
}

// Body starts a model. sent is false when the request had no body; a JSON null was sent, but isn't an object.
func Body(v any, sent bool) (*Model, error) {
	if !sent {
		return nil, Errors{{Type: "missing", Loc: []any{"body"}, Msg: "Field required"}}
	}
	o, ok := v.(pyjson.Obj)
	if !ok {
		return nil, Errors{{Type: "model_attributes_type", Loc: []any{"body"},
			Msg: "Input should be a valid dictionary or object to extract fields from", Input: v}}
	}
	return &Model{in: o, seen: map[string]bool{}}, nil
}

func (m *Model) fail(field, typ, msg string, input any, ctx pyjson.Obj) {
	m.errs = append(m.errs, Error{typ, []any{"body", field}, msg, input, ctx})
}

// Refuse records a validator's own ValueError on a field.
func (m *Model) Refuse(field, msg string) {
	v, _ := m.in.Get(field)
	m.fail(field, "value_error", "Value error, "+msg, v, pyjson.Obj{{K: "error", V: pyjson.Obj{}}})
}

// Has reports whether the field was sent, null included.
func (m *Model) Has(field string) bool { _, ok := m.in.Get(field); return ok }

func (m *Model) get(field string, required bool) (any, bool) {
	m.seen[field] = true
	v, ok := m.in.Get(field)
	if !ok && required {
		m.fail(field, "missing", "Field required", m.in, nil)
	}
	return v, ok
}

// Str is a string field with optional length bounds in characters (max 0 = none).
type Str struct {
	Required, Nullable bool
	Min, Max           int
}

// Str reads a string; ok is false when it is absent, null or refused.
func (m *Model) Str(field string, o Str) (s string, ok bool) {
	v, sent := m.get(field, o.Required)
	if !sent || (v == nil && o.Nullable) {
		return "", false
	}
	s, ok = v.(string)
	if !ok {
		m.fail(field, "string_type", "Input should be a valid string", v, nil)
		return "", false
	}
	n := utf8.RuneCountInString(s)
	if n < o.Min {
		m.fail(field, "string_too_short", "String should have at least "+count(o.Min), v, pyjson.Obj{{K: "min_length", V: o.Min}})
		return "", false
	}
	if o.Max > 0 && n > o.Max {
		m.fail(field, "string_too_long", "String should have at most "+count(o.Max), v, pyjson.Obj{{K: "max_length", V: o.Max}})
		return "", false
	}
	return s, true
}

func count(n int) string {
	if n == 1 {
		return "1 character"
	}
	return strconv.Itoa(n) + " characters"
}

// Email reads a required address and returns its normalized form.
func (m *Model) Email(field string) string {
	s, ok := m.Str(field, Str{Required: true})
	if !ok {
		return ""
	}
	out, err := Email(s)
	if err != nil {
		m.fail(field, "value_error", "value is not a valid email address: "+err.Error(), s, pyjson.Obj{{K: "reason", V: err.Error()}})
	}
	return out
}

// Bool reads a bool with pydantic's lax rules; ok is false when it is absent, null (if nullable) or refused.
func (m *Model) Bool(field string, required, nullable bool) (b, ok bool) {
	v, sent := m.get(field, required)
	if !sent || (v == nil && nullable) {
		return false, false
	}
	const parsing = "Input should be a valid boolean, unable to interpret input"
	switch x := v.(type) {
	case bool:
		return x, true
	case int64:
		if x == 0 || x == 1 {
			return x == 1, true
		}
		m.fail(field, "bool_parsing", parsing, v, nil)
		return false, false
	case float64:
		if x == 0 || x == 1 {
			return x == 1, true
		}
		if x == math.Trunc(x) && math.Abs(x) < 1<<63 {
			m.fail(field, "bool_parsing", parsing, v, nil)
			return false, false
		}
	case string:
		switch strings.ToLower(x) {
		case "0", "off", "f", "false", "n", "no":
			return false, true
		case "1", "on", "t", "true", "y", "yes":
			return true, true
		}
		m.fail(field, "bool_parsing", parsing, v, nil)
		return false, false
	}
	m.fail(field, "bool_type", "Input should be a valid boolean", v, nil)
	return false, false
}

// OneOf reads a Literal; ok is false when it is absent, null (if nullable) or refused.
func (m *Model) OneOf(field string, required, nullable bool, values ...string) (string, bool) {
	v, sent := m.get(field, required)
	if !sent || (v == nil && nullable) {
		return "", false
	}
	if s, isStr := v.(string); isStr {
		for _, w := range values {
			if s == w {
				return s, true
			}
		}
	}
	quoted := make([]string, len(values))
	for i, w := range values {
		quoted[i] = "'" + w + "'"
	}
	want := quoted[0]
	if n := len(quoted); n > 1 {
		want = strings.Join(quoted[:n-1], ", ") + " or " + quoted[n-1]
	}
	m.fail(field, "literal_error", "Input should be "+want, v, pyjson.Obj{{K: "expected", V: want}})
	return "", false
}

// Dict reads a required object with any values.
func (m *Model) Dict(field string) pyjson.Obj {
	v, sent := m.get(field, true)
	o, ok := v.(pyjson.Obj)
	if sent && !ok {
		m.fail(field, "dict_type", "Input should be a valid dictionary", v, nil)
	}
	return o
}

// Join merges validation errors in order (FastAPI reports path parameters and body together). Any other error wins.
func Join(errs ...error) error {
	var all Errors
	for _, err := range errs {
		if err == nil {
			continue
		}
		e, ok := err.(Errors)
		if !ok {
			return err
		}
		all = append(all, e...)
	}
	if all == nil {
		return nil
	}
	return all
}

// Done reports unknown fields (every model here is extra=forbid) and returns the errors, if any. A whole-model validator
// runs only on a body that passed so far; it returns a message, or "" when it is satisfied.
func (m *Model) Done(whole ...func() string) error {
	for _, kv := range m.in {
		if !m.seen[kv.K] {
			m.fail(kv.K, "extra_forbidden", "Extra inputs are not permitted", kv.V, nil)
		}
	}
	for _, f := range whole {
		if len(m.errs) > 0 {
			break
		}
		if msg := f(); msg != "" {
			m.errs = append(m.errs, Error{"value_error", []any{"body"}, "Value error, " + msg, m.in, pyjson.Obj{{K: "error", V: pyjson.Obj{}}}})
		}
	}
	if len(m.errs) > 0 {
		return m.errs
	}
	return nil
}

// PathInt parses an int path parameter. Ids that don't fit 64 bits match nothing, so they come back as -1.
func PathInt(name, raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if whole, frac, ok := strings.Cut(s, "."); ok && frac != "" && strings.Trim(frac, "0") == "" {
		s = whole
	}
	digits := strings.TrimLeft(s, "+-")
	clean := strings.ReplaceAll(digits, "_", "")
	valid := clean != "" && len(s)-len(digits) <= 1 && !strings.HasPrefix(digits, "_") && !strings.HasSuffix(digits, "_") && !strings.Contains(digits, "__")
	for _, c := range clean {
		valid = valid && c >= '0' && c <= '9'
	}
	if !valid {
		return 0, Errors{{Type: "int_parsing", Loc: []any{"path", name},
			Msg: "Input should be a valid integer, unable to parse string as an integer", Input: raw}}
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(s[:len(s)-len(digits)], "+")+clean, 10, 64)
	if err != nil || n > math.MaxInt32 || n < math.MinInt32 { // every id column is 32 bits, and PostgreSQL refuses to compare more
		return -1, nil
	}
	return n, nil
}

// Strip is Python's str.strip(): Unicode whitespace plus the four ASCII separators.
func Strip(s string) string {
	return strings.TrimFunc(s, Space)
}

// Space reports whether r is whitespace to Python's \s and str.strip().
func Space(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// Printable is Python's str.isprintable().
func Printable(s string) bool {
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

//go:embed timezones.txt
var timezones string

var zones = sync.OnceValue(func() map[string]bool {
	m := map[string]bool{}
	for z := range strings.Lines(timezones) {
		m[strings.TrimSpace(z)] = true
	}
	return m
})

// Timezone reports whether s is a known IANA name.
func Timezone(s string) bool { return zones()[s] && s != "" }
