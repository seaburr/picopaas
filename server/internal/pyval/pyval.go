// Package pyval validates request bodies the way FastAPI and pydantic v2 do, down to the 422 entries the frontend reads.
package pyval

import (
	_ "embed"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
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

// Secret are the fields whose values an error doesn't repeat, although it repeats what was wrong everywhere else.
var Secret = []string{"registry_login"}

func withoutSecrets(loc []any, in any) any {
	for _, at := range loc {
		if name, ok := at.(string); ok && slices.Contains(Secret, name) {
			return nil
		}
	}
	o, ok := in.(pyjson.Obj)
	if !ok || !slices.ContainsFunc(o, func(kv pyjson.KV) bool { return slices.Contains(Secret, kv.K) }) {
		return in
	}
	return slices.DeleteFunc(slices.Clone(o), func(kv pyjson.KV) bool { return slices.Contains(Secret, kv.K) })
}

// Hidden is err without any of what was sent, for a body that is a secret as a whole.
func Hidden(err error) error {
	var e Errors
	if errors.As(err, &e) {
		for i := range e {
			e[i].Input = nil
		}
	}
	return err
}

// Detail is the JSON form.
func (e Errors) Detail() []pyjson.Obj {
	out := make([]pyjson.Obj, len(e))
	for i, x := range e {
		x.Input = withoutSecrets(x.Loc, x.Input)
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
	loc  []any // where the object is: "body" or "query", then the fields that lead to it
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
	return &Model{in: o, loc: []any{"body"}, seen: map[string]bool{}}, nil
}

// Query starts a model of the query string: every value is text, the last of a repeated name counts, and names nobody
// reads are ignored.
func Query(raw string) *Model {
	m, last := &Model{loc: []any{"query"}, seen: map[string]bool{}}, map[string]int{}
	for part := range strings.SplitSeq(raw, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		k, v = unescape(k), unescape(v)
		m.in = append(m.in, pyjson.KV{K: k, V: v})
		last[k] = len(m.in)
		m.seen[k] = true
	}
	n := 0
	m.in = slices.DeleteFunc(m.in, func(kv pyjson.KV) bool { n++; return last[kv.K] != n })
	return m
}

// Path starts a model of the parameters in the path, which are all text.
func Path(params map[string]string) *Model {
	m := &Model{loc: []any{"path"}, seen: map[string]bool{}}
	for k, v := range params {
		m.in, m.seen[k] = append(m.in, pyjson.KV{K: k, V: v}), true
	}
	return m
}

// unescape is urllib's unquote_plus: a malformed escape stays as it is, and bytes that aren't UTF-8 become U+FFFD.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '+':
			b.WriteByte(' ')
		case s[i] == '%' && i+2 < len(s):
			if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(n))
				i += 2
				continue
			}
			b.WriteByte('%')
		default:
			b.WriteByte(s[i])
		}
	}
	return strings.ToValidUTF8(b.String(), "\uFFFD")
}

func (m *Model) at(more ...any) []any { return append(slices.Clone(m.loc), more...) }

// most is how many errors one answer has. Each repeats what was sent, so that a body with a hundred thousand unknown fields
// would be answered with many times its size.
const most = 20

func (m *Model) add(e ...Error) { m.errs = append(m.errs, e[:min(len(e), most-len(m.errs))]...) }

func (m *Model) fail(field, typ, msg string, input any, ctx pyjson.Obj) {
	m.add(Error{typ, m.at(field), msg, input, ctx})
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
		var in any = m.in
		if len(m.loc) > 0 && m.loc[0] == "query" {
			in = nil
		}
		m.fail(field, "missing", "Field required", in, nil)
	}
	return v, ok
}

// Str is a string field with optional length bounds in characters (max 0 = none).
type Str struct {
	Required, Nullable bool
	Min, Max           int
	Pattern            *regexp.Regexp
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
	if o.Pattern != nil && !o.Pattern.MatchString(s) {
		m.fail(field, "string_pattern_mismatch", "String should match pattern '"+o.Pattern.String()+"'", v, pyjson.Obj{{K: "pattern", V: o.Pattern.String()}})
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

const badInt = "Input should be a valid integer, unable to parse string as an integer"

// Positive is a lower limit for Int: more than 0, which pydantic words in its own way.
const Positive = math.MinInt64 + 1

// Int reads an integer from lo up to hi (hi 0 = no maximum) with pydantic's lax rules; ok is false when it is absent, null
// (if nullable) or refused. A number beyond 64 bits comes back as the largest one.
func (m *Model) Int(field string, required, nullable bool, lo, hi int64) (int64, bool) {
	v, sent := m.get(field, required)
	if !sent || (v == nil && nullable) {
		return 0, false
	}
	var n *big.Int
	switch x := v.(type) {
	case bool:
		n = new(big.Int)
		if x {
			n.SetInt64(1)
		}
	case int64:
		n = big.NewInt(x)
	case *big.Int:
		n = x
	case float64:
		switch {
		case math.IsInf(x, 0) || math.IsNaN(x):
			m.fail(field, "finite_number", "Input should be a finite number", v, nil)
			return 0, false
		case x != math.Trunc(x):
			m.fail(field, "int_from_float", "Input should be a valid integer, got a number with a fractional part", v, nil)
			return 0, false
		case math.Abs(x) >= 1<<63:
			m.fail(field, "int_parsing_size", "Unable to parse input string as an integer, exceeded maximum size", v, nil)
			return 0, false
		}
		n = big.NewInt(int64(x))
	case string:
		if len(x) > 4300 {
			m.fail(field, "int_parsing_size", "Unable to parse input string as an integer, exceeded maximum size", v, nil)
			return 0, false
		}
		if n = parseInt(x); n == nil {
			m.fail(field, "int_parsing", badInt, v, nil)
			return 0, false
		}
	default:
		m.fail(field, "int_type", "Input should be a valid integer", v, nil)
		return 0, false
	}
	switch {
	case lo == Positive && n.Sign() <= 0:
		m.fail(field, "greater_than", "Input should be greater than 0", v, pyjson.Obj{{K: "gt", V: 0}})
		return 0, false
	case lo != Positive && n.Cmp(big.NewInt(lo)) < 0:
		m.fail(field, "greater_than_equal", fmt.Sprintf("Input should be greater than or equal to %d", lo), v, pyjson.Obj{{K: "ge", V: lo}})
		return 0, false
	case hi != 0 && hi != math.MaxInt64 && n.Cmp(big.NewInt(hi)) > 0:
		m.fail(field, "less_than_equal", fmt.Sprintf("Input should be less than or equal to %d", hi), v, pyjson.Obj{{K: "le", V: hi}})
		return 0, false
	case !n.IsInt64():
		return math.MaxInt64, true
	}
	return n.Int64(), true
}

// ID reads a row id. Like PathInt, it returns -1 for one that no row can have.
func (m *Model) ID(field string, required, nullable bool) (int64, bool) {
	n, ok := m.Int(field, required, nullable, math.MinInt64, 0)
	if n > math.MaxInt32 || n < math.MinInt32 {
		n = -1
	}
	return n, ok
}

var goFloat = regexp.MustCompile(`(?i)^[+-]?(?:inf|infinity|nan|(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:e[+-]?[0-9]+)?)$`)

// Float reads an optional number. null is the value with valid false; ok is false when it is absent or refused.
func (m *Model) Float(field string) (f float64, valid, ok bool) {
	v, sent := m.get(field, false)
	switch x := v.(type) {
	case nil:
		return 0, false, sent
	case bool:
		if x {
			f = 1
		}
		return f, true, true
	case int64:
		return float64(x), true, true
	case float64:
		return x, true, true
	case *big.Int:
		if f, _ := new(big.Float).SetInt(x).Float64(); !math.IsInf(f, 0) {
			return f, true, true
		}
	case string:
		text := strings.TrimSpace(x)
		plain := strings.ReplaceAll(text, "_", "")
		if goFloat.MatchString(plain) && !strings.HasPrefix(text, "_") && !strings.HasSuffix(text, "_") && !strings.Contains(text, "__") {
			f, _ := strconv.ParseFloat(plain, 64) // out of range is infinite, as in Python
			return f, true, true
		}
		m.fail(field, "float_parsing", "Input should be a valid number, unable to parse string as a number", v, nil)
		return 0, false, false
	}
	m.fail(field, "float_type", "Input should be a valid number", v, nil)
	return 0, false, false
}

// short refuses a list of more than most items, before anything looks at them.
func (m *Model) short(field string, list []any, most int) bool {
	if len(list) <= most {
		return true
	}
	m.fail(field, "too_long", fmt.Sprintf("List should have at most %s after validation, not %d", items(most), len(list)), list,
		pyjson.Obj{{K: "field_type", V: "List"}, {K: "max_length", V: most}, {K: "actual_length", V: len(list)}})
	return false
}

func items(n int) string {
	if n == 1 {
		return "1 item"
	}
	return fmt.Sprintf("%d items", n)
}

// Ints reads an optional list of at most `most` whole numbers. One that no row id can be comes back as -1.
func (m *Model) Ints(field string, most int) (out []int64) {
	v, sent := m.get(field, false)
	list, ok := v.([]any)
	if sent && !ok {
		m.fail(field, "list_type", "Input should be a valid list", v, nil)
	}
	if !m.short(field, list, most) {
		return nil
	}
	for i, x := range list { // each one like a field of its own
		one := &Model{in: pyjson.Obj{{K: "", V: x}}, loc: m.at(field, i), seen: map[string]bool{}}
		n, _ := one.ID("", true, false)
		for _, e := range one.errs {
			e.Loc = one.loc
			m.add(e)
		}
		out = append(out, n)
	}
	return out
}

// OneOf reads a Literal; ok is false when it is absent, null (if nullable) or refused.
func (m *Model) OneOf(field string, required, nullable bool, values ...string) (string, bool) {
	v, sent := m.get(field, required)
	if !sent || (v == nil && nullable) {
		return "", false
	}
	return m.literal(m.at(field), v, values)
}

// OneOfList reads an optional list of Literals; ok is false when it is absent, null or refused.
func (m *Model) OneOfList(field string, values ...string) (out []string, ok bool) {
	v, sent := m.get(field, false)
	if !sent || v == nil {
		return nil, false
	}
	list, ok := v.([]any)
	if !ok {
		m.fail(field, "list_type", "Input should be a valid list", v, nil)
		return nil, false
	}
	for i, x := range list {
		s, good := m.literal(m.at(field, i), x, values)
		out, ok = append(out, s), ok && good
	}
	return out, ok
}

func (m *Model) literal(loc []any, v any, values []string) (string, bool) {
	if s, isStr := v.(string); isStr && slices.Contains(values, s) {
		return s, true
	}
	quoted := make([]string, len(values))
	for i, w := range values {
		quoted[i] = "'" + w + "'"
	}
	want := quoted[0]
	if n := len(quoted); n > 1 {
		want = strings.Join(quoted[:n-1], ", ") + " or " + quoted[n-1]
	}
	m.add(Error{"literal_error", loc, "Input should be " + want, v, pyjson.Obj{{K: "expected", V: want}}})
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

// Sub reads an optional nested object with fn; ok is false when it is absent, null (if nullable) or refused.
func (m *Model) Sub(field string, nullable bool, fn func(*Model)) bool {
	v, sent := m.get(field, false)
	if !sent || v == nil && nullable {
		return false
	}
	return m.nested(m.at(field), v, fn)
}

func (m *Model) nested(loc []any, v any, fn func(*Model)) bool {
	o, ok := v.(pyjson.Obj)
	if !ok {
		m.add(Error{"model_attributes_type", loc, "Input should be a valid dictionary or object to extract fields from", v, nil})
		return false
	}
	sub := &Model{in: o, loc: loc, seen: map[string]bool{}}
	fn(sub)
	err := sub.Done()
	m.add(sub.errs...)
	return err == nil
}

// List reads an optional list of objects, each with fn; ok is false when it is absent, null (if nullable) or refused.
func (m *Model) List(field string, nullable bool, fn func(*Model)) bool {
	v, sent := m.get(field, false)
	if !sent || v == nil && nullable {
		return false
	}
	list, ok := v.([]any)
	if !ok {
		m.fail(field, "list_type", "Input should be a valid list", v, nil)
		return false
	}
	for i, x := range list {
		ok = m.nested(m.at(field, i), x, fn) && ok
	}
	return ok
}

// Strings reads an optional list of at most `most` strings; ok is false when it is absent, null or refused.
func (m *Model) Strings(field string, most int) ([]string, bool) {
	v, _ := m.in.Get(field)
	if list, _ := v.([]any); !m.short(field, list, most) {
		m.seen[field] = true
		return nil, false
	}
	return m.StrList(field, false, true, 0)
}

// StrList reads a list of at least `least` strings; ok is false when it is absent, null (if nullable) or refused.
func (m *Model) StrList(field string, required, nullable bool, least int) (out []string, ok bool) {
	v, sent := m.get(field, required)
	if !sent || v == nil && nullable {
		return nil, false
	}
	list, ok := v.([]any)
	if !ok {
		m.fail(field, "list_type", "Input should be a valid list", v, nil)
		return nil, false
	}
	out = make([]string, len(list))
	for i, x := range list {
		s, is := x.(string)
		if out[i] = s; !is {
			ok = false
			m.add(Error{"string_type", m.at(field, i), "Input should be a valid string", x, nil})
		}
	}
	if len(list) < least {
		m.fail(field, "too_short", fmt.Sprintf("List should have at least %s after validation, not %d", items(least), len(list)), v,
			pyjson.Obj{{K: "field_type", V: "List"}, {K: "min_length", V: least}, {K: "actual_length", V: len(list)}})
		return nil, false
	}
	return out, ok
}

// StrMap reads an optional object whose values are all strings.
func (m *Model) StrMap(field string) map[string]string {
	v, sent := m.get(field, false)
	if !sent {
		return nil
	}
	o, ok := v.(pyjson.Obj)
	if !ok {
		m.fail(field, "dict_type", "Input should be a valid dictionary", v, nil)
	}
	out := make(map[string]string, len(o))
	for _, kv := range o {
		if out[kv.K], ok = kv.V.(string); !ok {
			m.add(Error{"string_type", m.at(field, kv.K), "Input should be a valid string", kv.V, nil})
		}
	}
	return out
}

// StrictInt reads an optional whole number that has to be written as one. null is the value with valid false; ok is false
// when it is absent or refused. A number beyond 64 bits comes back as the nearest one.
func (m *Model) StrictInt(field string) (n int64, valid, ok bool) {
	v, sent := m.get(field, false)
	switch v := v.(type) {
	case nil:
		return 0, false, sent
	case int64:
		return v, true, true
	case *big.Int:
		if v.Sign() < 0 {
			return math.MinInt64, true, true
		}
		return math.MaxInt64, true, true
	}
	m.fail(field, "int_type", "Input should be a valid integer", v, nil)
	return 0, false, false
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
	all = all[:min(len(all), most)]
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
			m.add(Error{"value_error", []any{"body"}, "Value error, " + msg, m.in, pyjson.Obj{{K: "error", V: pyjson.Obj{}}}})
		}
	}
	if len(m.errs) > 0 {
		return m.errs
	}
	return nil
}

// parseInt reads an integer the way pydantic reads one from text, or returns nil.
func parseInt(raw string) *big.Int {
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
		return nil
	}
	n, _ := new(big.Int).SetString(s[:len(s)-len(digits)]+clean, 10)
	return n
}

// PathInt parses an int path parameter. Every id column is 32 bits and PostgreSQL refuses to compare more, so an id beyond
// that matches nothing: it comes back as -1.
func PathInt(name, raw string) (int64, error) {
	n := parseInt(raw)
	if n == nil {
		return 0, Errors{{Type: "int_parsing", Loc: []any{"path", name}, Msg: badInt, Input: raw}}
	}
	if !n.IsInt64() || n.Int64() > math.MaxInt32 || n.Int64() < math.MinInt32 {
		return -1, nil
	}
	return n.Int64(), nil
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

// Repr is Python's repr() of a string.
func Repr(s string) string {
	quote := '\''
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		quote = '"'
	}
	var b strings.Builder
	b.WriteRune(quote)
	for _, r := range s {
		switch {
		case r == quote || r == '\\':
			b.WriteRune('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteRune(quote)
	return b.String()
}
