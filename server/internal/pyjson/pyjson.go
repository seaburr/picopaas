// Package pyjson reads and writes JSON the way Python's json module does.
//
// Three things depend on the exact bytes: apps.rendered_hash (HMAC over json.dumps(..., sort_keys=True)), ETags, and
// the `input` echo and error positions in FastAPI's 422 bodies. encoding/json escapes, orders and reports differently.
package pyjson

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// KV is one object member; Obj is an object that keeps its key order, as a Python dict does.
type KV struct {
	K string
	V any
}
type Obj []KV

// Get returns the value of key k.
func (o Obj) Get(k string) (any, bool) {
	for _, kv := range o {
		if kv.K == k {
			return kv.V, true
		}
	}
	return nil, false
}

func (o *Obj) set(k string, v any) {
	for i := range *o {
		if (*o)[i].K == k { // a repeated key keeps its first position and takes the last value
			(*o)[i].V = v
			return
		}
	}
	*o = append(*o, KV{k, v})
}

// Options select json.dumps arguments.
type Options struct {
	Sort    bool // sort_keys=True
	Compact bool // separators=(",", ":"), else the default ", " and ": "
	ASCII   bool // ensure_ascii=True (the Python default)
	Strict  bool // allow_nan=False: NaN and infinities are errors
}

var (
	Default  = Options{ASCII: true}
	Sorted   = Options{ASCII: true, Sort: true}
	Response = Options{Compact: true, Strict: true} // FastAPI's JSON responses
	ETagged  = Options{Compact: true, Sort: true}   // app/http_cache.py
)

// Marshal renders v. Supported: nil, bool, ints, float64, json.Number, *big.Int, string, []any, []string, Obj, []Obj,
// map[string]any (always sorted: a Go map has no order to keep). Any other type is an error.
func Marshal(v any, o Options) ([]byte, error) {
	var b strings.Builder
	if err := write(&b, v, o); err != nil {
		return nil, err
	}
	return []byte(b.String()), nil
}

func write(b *strings.Builder, v any, o Options) error {
	comma, colon := ", ", ": "
	if o.Compact {
		comma, colon = ",", ":"
	}
	list := func(n int, at func(int) any) error {
		b.WriteByte('[')
		for i := range n {
			if i > 0 {
				b.WriteString(comma)
			}
			if err := write(b, at(i), o); err != nil {
				return err
			}
		}
		b.WriteByte(']')
		return nil
	}
	switch x := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(x))
	case int:
		b.WriteString(strconv.Itoa(x))
	case int64:
		b.WriteString(strconv.FormatInt(x, 10))
	case *big.Int:
		b.WriteString(x.String())
	case float64:
		if o.Strict && (math.IsNaN(x) || math.IsInf(x, 0)) {
			return fmt.Errorf("pyjson: %v has no JSON form", x)
		}
		b.WriteString(Float(x))
	case json.Number:
		b.WriteString(string(x))
	case string:
		writeString(b, x, o.ASCII)
	case []any:
		return list(len(x), func(i int) any { return x[i] })
	case []string:
		return list(len(x), func(i int) any { return x[i] })
	case []Obj:
		return list(len(x), func(i int) any { return x[i] })
	case map[string]any:
		m := make(Obj, 0, len(x))
		for k, val := range x {
			m = append(m, KV{k, val})
		}
		o.Sort = true
		return write(b, m, o)
	case Obj:
		if o.Sort {
			x = append(Obj(nil), x...)
			// Byte order of valid UTF-8 is code point order, which is how Python compares strings.
			sort.SliceStable(x, func(i, j int) bool { return x[i].K < x[j].K })
		}
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteString(comma)
			}
			writeString(b, kv.K, o.ASCII)
			b.WriteString(colon)
			if err := write(b, kv.V, o); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	default:
		return fmt.Errorf("pyjson: unsupported type %T", v)
	}
	return nil
}

// Float formats f like Python's repr: shortest digits, exponent form below 1e-4 and from 1e16.
func Float(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	}
	if a := math.Abs(f); a != 0 && (a < 1e-4 || a >= 1e16) {
		return strconv.FormatFloat(f, 'e', -1, 64) // two exponent digits at least, as in Python
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

const hexdigits = "0123456789abcdef"

func writeString(b *strings.Builder, s string, ascii bool) {
	u := func(r rune) {
		b.WriteString(`\u`)
		for shift := 12; shift >= 0; shift -= 4 {
			b.WriteByte(hexdigits[(r>>shift)&0xf])
		}
	}
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20:
			u(r)
		case ascii && r > 0xffff:
			r -= 0x10000
			u(0xd800 + r>>10)
			u(0xdc00 + r&0x3ff)
		case ascii && r > 0x7e: // DEL included
			u(r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
}

// SyntaxError is Python's json.JSONDecodeError: Pos counts code points, not bytes.
type SyntaxError struct {
	Msg string
	Pos int
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("%s: char %d", e.Msg, e.Pos) }

// ErrTooDeep and ErrEncoding are failures Python reports as something other than a JSONDecodeError.
var (
	ErrTooDeep  = fmt.Errorf("pyjson: nesting too deep")
	ErrEncoding = fmt.Errorf("pyjson: text is not valid Unicode")
)

const maxDepth = 900 // Python's recursion limit stops at about this depth; it also bounds our stack

// Unmarshal parses doc like json.loads. Numbers become int64, *big.Int or float64; objects become Obj.
func Unmarshal(doc []byte) (any, error) { return unmarshal(doc, false) }

// UnmarshalAll is Unmarshal, but a name that is in an object more than once stays there every time.
func UnmarshalAll(doc []byte) (any, error) { return unmarshal(doc, true) }

// UnmarshalText is json.loads of a str, which is pickier about a byte order mark than json.loads of bytes and takes half a
// surrogate pair. Go's strings can't hold one, so it becomes U+FFFD.
func UnmarshalText(doc string) (any, error) {
	if strings.HasPrefix(doc, "\ufeff") {
		return nil, &SyntaxError{"Unexpected UTF-8 BOM (decode using utf-8-sig)", 0}
	}
	return (&decoder{s: []rune(doc)}).document()
}

func (d *decoder) document() (any, error) {
	i := d.ws(0)
	v, end, err := d.value(i, 0)
	if err != nil {
		return nil, err
	}
	if end = d.ws(end); end != len(d.s) {
		return nil, &SyntaxError{"Extra data", end}
	}
	return v, nil
}

func unmarshal(doc []byte, all bool) (any, error) {
	if !utf8.Valid(doc) {
		return nil, ErrEncoding
	}
	d := &decoder{s: []rune(strings.TrimPrefix(string(doc), "\ufeff")), all: all}
	v, err := d.document()
	if err != nil {
		return nil, err
	}
	if d.lone {
		return nil, ErrEncoding
	}
	return v, nil
}

type decoder struct {
	s    []rune
	lone bool
	all  bool // keep repeated names
}

func (d *decoder) at(i int) rune {
	if i < len(d.s) {
		return d.s[i]
	}
	return -1
}

func (d *decoder) ws(i int) int {
	for i < len(d.s) && (d.s[i] == ' ' || d.s[i] == '\t' || d.s[i] == '\n' || d.s[i] == '\r') {
		i++
	}
	return i
}

func (d *decoder) lit(i int, w string) bool {
	return i+len(w) <= len(d.s) && string(d.s[i:i+len(w)]) == w
}

func (d *decoder) value(i, depth int) (any, int, error) {
	if depth > maxDepth {
		return nil, 0, ErrTooDeep
	}
	switch c := d.at(i); {
	case c == '"':
		return d.str(i + 1)
	case c == '{':
		return d.object(i+1, depth)
	case c == '[':
		return d.array(i+1, depth)
	case d.lit(i, "null"):
		return nil, i + 4, nil
	case d.lit(i, "true"):
		return true, i + 4, nil
	case d.lit(i, "false"):
		return false, i + 5, nil
	case d.lit(i, "NaN"):
		return math.NaN(), i + 3, nil
	case d.lit(i, "Infinity"):
		return math.Inf(1), i + 8, nil
	case d.lit(i, "-Infinity"):
		return math.Inf(-1), i + 9, nil
	}
	return d.number(i)
}

func digit(r rune) bool { return r >= '0' && r <= '9' }

func (d *decoder) number(i int) (any, int, error) {
	j := i
	if d.at(j) == '-' {
		j++
	}
	switch {
	case d.at(j) == '0':
		j++
	case digit(d.at(j)):
		for digit(d.at(j)) {
			j++
		}
	default:
		return nil, 0, &SyntaxError{"Expecting value", i}
	}
	isFloat := false
	if d.at(j) == '.' && digit(d.at(j+1)) {
		isFloat = true
		for j++; digit(d.at(j)); j++ {
		}
	}
	if c := d.at(j); c == 'e' || c == 'E' {
		k := j + 1
		if d.at(k) == '+' || d.at(k) == '-' {
			k++
		}
		if digit(d.at(k)) {
			isFloat = true
			for j = k; digit(d.at(j)); j++ {
			}
		}
	}
	text := string(d.s[i:j])
	if isFloat {
		f, _ := strconv.ParseFloat(text, 64) // out of range gives Inf, as in Python
		return f, j, nil
	}
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		return n, j, nil
	}
	if len(text) > 4300 { // Python refuses longer integers (ValueError, not a JSONDecodeError)
		return nil, 0, ErrTooDeep
	}
	n, _ := new(big.Int).SetString(text, 10)
	return n, j, nil
}

func (d *decoder) object(i, depth int) (any, int, error) {
	const wantKey = "Expecting property name enclosed in double quotes"
	out := Obj{}
	if i = d.ws(i); d.at(i) == '}' {
		return out, i + 1, nil
	}
	if d.at(i) != '"' {
		return nil, 0, &SyntaxError{wantKey, i}
	}
	seen := map[string]bool{}
	for {
		kv, end, err := d.str(i + 1)
		if err != nil {
			return nil, 0, err
		}
		k := kv.(string)
		if i = d.ws(end); d.at(i) != ':' {
			return nil, 0, &SyntaxError{"Expecting ':' delimiter", i}
		}
		v, end, err := d.value(d.ws(i+1), depth+1)
		if err != nil {
			return nil, 0, err
		}
		if seen[k] && !d.all {
			out.set(k, v)
		} else {
			seen[k] = true
			out = append(out, KV{k, v})
		}
		switch i = d.ws(end); d.at(i) {
		case '}':
			return out, i + 1, nil
		case ',':
		default:
			return nil, 0, &SyntaxError{"Expecting ',' delimiter", i}
		}
		comma := i
		if i = d.ws(i + 1); d.at(i) != '"' {
			if d.at(i) == '}' {
				return nil, 0, &SyntaxError{"Illegal trailing comma before end of object", comma}
			}
			return nil, 0, &SyntaxError{wantKey, i}
		}
	}
}

func (d *decoder) array(i, depth int) (any, int, error) {
	out := []any{}
	if i = d.ws(i); d.at(i) == ']' {
		return out, i + 1, nil
	}
	for {
		v, end, err := d.value(i, depth+1)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, v)
		switch i = d.ws(end); d.at(i) {
		case ']':
			return out, i + 1, nil
		case ',':
		default:
			return nil, 0, &SyntaxError{"Expecting ',' delimiter", i}
		}
		comma := i
		if i = d.ws(i + 1); d.at(i) == ']' {
			return nil, 0, &SyntaxError{"Illegal trailing comma before end of array", comma}
		}
	}
}

// str parses a string whose opening quote is at i-1.
func (d *decoder) str(i int) (any, int, error) {
	begin := i - 1
	var b strings.Builder
	for {
		c := d.at(i)
		switch {
		case c == -1:
			return nil, 0, &SyntaxError{"Unterminated string starting at", begin}
		case c == '"':
			return b.String(), i + 1, nil
		case c < 0x20:
			return nil, 0, &SyntaxError{"Invalid control character at", i}
		case c != '\\':
			b.WriteRune(c)
			i++
			continue
		}
		esc := d.at(i + 1)
		if esc == -1 {
			return nil, 0, &SyntaxError{"Unterminated string starting at", begin}
		}
		if esc != 'u' {
			k := strings.IndexRune(`"\/bfnrt`, esc)
			if k < 0 {
				return nil, 0, &SyntaxError{`Invalid \escape`, i}
			}
			b.WriteByte("\"\\/\b\f\n\r\t"[k])
			i += 2
			continue
		}
		r, ok := d.hex4(i + 2)
		if !ok {
			return nil, 0, &SyntaxError{`Invalid \uXXXX escape`, i + 1}
		}
		i += 6
		if r >= 0xd800 && r < 0xdc00 && d.at(i) == '\\' && d.at(i+1) == 'u' {
			if lo, ok := d.hex4(i + 2); ok && lo >= 0xdc00 && lo < 0xe000 {
				r = 0x10000 + (r-0xd800)<<10 + (lo - 0xdc00)
				i += 6
			}
		}
		if r >= 0xd800 && r < 0xe000 {
			d.lone = true // half a surrogate pair: Go strings can't hold it (and Python crashes on it later)
		}
		b.WriteRune(r)
	}
}

func (d *decoder) hex4(i int) (rune, bool) {
	if i+4 > len(d.s) {
		return 0, false
	}
	var r rune
	for _, c := range d.s[i : i+4] {
		switch {
		case digit(c):
			r = r<<4 | (c - '0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | (c - 'a' + 10)
		case c >= 'A' && c <= 'F':
			r = r<<4 | (c - 'A' + 10)
		default:
			return 0, false
		}
	}
	return r, true
}
